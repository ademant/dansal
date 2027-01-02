package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
)

// #1427: resolving a flagged possible-duplicate pair (needs_duplicate_review
// / duplicate_of_id, set by flagDuplicateReview). Before, the only way out
// was a bulk merge; a pair can just as well be two real events in different
// rooms, one event with a copy/paste date, or two parallel events in the
// same hall. The comparison page, the edit form's "check duplicate status"
// button, "Cleaned", and the automatic clearing after an edit all decide
// "do these two still collide?" through pairCollision — the same rule
// findExistingEvent applies (tiers 3–5) — so they can never disagree.

// Collision reasons, as returned to the web UI.
const (
	dupReasonTime    = "time"          // starts less than 3h apart (precondition)
	dupReasonVenue   = "venue"         // same location_id (tier 3)
	dupReasonTitle   = "title"         // identical title (tier 4)
	dupReasonSimilar = "similar_title" // same feed + fuzzy title overlap (tier 5)
	// #2365: the same event entered with another venue record.
	dupReasonNearby    = "nearby"             // other venue in the same geohash-7 cell (~150 m)
	dupReasonTownTitle = "similar_title_town" // same town + fuzzy title overlap
)

type dupEvent struct {
	ID          int
	Title       string
	Start       int64
	LocationID  int64
	SourceID    int
	Flagged     bool
	DuplicateOf int
	Cell        string // events.location_geohash (inherited coordinates)
	Town        string // the venue's town, a room's from its building
	TopID       int64  // the building: a room's parent, else the venue itself
}

// dupEventSelect reads a dupEvent; scanDupEvent scans it.
const dupEventSelect = `SELECT e.id, e.title, e.start_time, e.location_id, e.fetch_source_id,
	COALESCE(e.needs_duplicate_review,0), e.duplicate_of_id, COALESCE(e.location_geohash,''),
	COALESCE(` + evTownSQL + `,''), COALESCE(l.parent_id, e.location_id, 0) FROM events e ` + eventLocationJoins

func scanDupEvent(s interface{ Scan(...any) error }) (dupEvent, error) {
	var e dupEvent
	var loc, src, dupOf sql.NullInt64
	err := s.Scan(&e.ID, &e.Title, &e.Start, &loc, &src, &e.Flagged, &dupOf, &e.Cell, &e.Town, &e.TopID)
	e.LocationID, e.SourceID, e.DuplicateOf = loc.Int64, int(src.Int64), int(dupOf.Int64)
	return e, err
}

func getDupEventByID(q querier, id int) (dupEvent, error) {
	return scanDupEvent(q.QueryRow(dupEventSelect+` WHERE e.id = ?`, id))
}

// sameGeoCell reports whether a and b are held in the same geohash cell
// (#2365), also used for the suggestion venue buckets (#2382).
func sameGeoCell(a, b dupEvent) bool { return a.Cell != "" && a.Cell == b.Cell }

// pairCollision reports whether a and b would still be treated as possible
// duplicates, and why. They must start less than 3h apart and additionally
// share the venue, the exact title, or (same feed) a fuzzy-overlapping
// title — or (#2365) have venues in the same geohash cell, or a
// fuzzy-overlapping title in the same town. Rooms of one building never
// count as the same spot.
func pairCollision(a, b dupEvent) (bool, []string) {
	const threeHours = int64(3 * 60 * 60)
	d := a.Start - b.Start
	if d < 0 {
		d = -d
	}
	if d >= threeHours {
		return false, nil
	}
	reasons := []string{dupReasonTime}
	if a.LocationID > 0 && a.LocationID == b.LocationID {
		reasons = append(reasons, dupReasonVenue)
	} else if sameGeoCell(a, b) && (a.TopID == 0 || a.TopID != b.TopID) {
		// Another venue record at the same spot. Rooms of one building
		// share its coordinates but are different places (#1427).
		reasons = append(reasons, dupReasonNearby)
	}
	if a.Title != "" && a.Title == b.Title {
		reasons = append(reasons, dupReasonTitle)
	} else if titlesFuzzyOverlap(a.Title, b.Title) {
		if a.SourceID > 0 && a.SourceID == b.SourceID {
			reasons = append(reasons, dupReasonSimilar)
		} else if t := strings.TrimSpace(a.Town); t != "" && strings.EqualFold(t, strings.TrimSpace(b.Town)) {
			reasons = append(reasons, dupReasonTownTitle)
		}
	}
	return len(reasons) > 1, reasons
}

// DuplicateConflict is another event colliding with the checked one.
type DuplicateConflict struct {
	ID      int      `json:"id"`
	Title   string   `json:"title"`
	Reasons []string `json:"reasons"`
}

// DuplicateCheck is the result of GET /api/v1/events/{id}/duplicate-check.
type DuplicateCheck struct {
	EventID      int                 `json:"event_id"`
	Flagged      bool                `json:"flagged"`
	PartnerID    int                 `json:"partner_id,omitempty"`
	PartnerTitle string              `json:"partner_title,omitempty"`
	Collides     bool                `json:"collides"`
	Reasons      []string            `json:"reasons"`
	Others       []DuplicateConflict `json:"other_conflicts"`
}

func checkDuplicates(q querier, id int) (DuplicateCheck, error) {
	ev, err := getDupEventByID(q, id)
	if err != nil {
		return DuplicateCheck{}, err
	}
	res := DuplicateCheck{EventID: id, Flagged: ev.Flagged, PartnerID: ev.DuplicateOf, Reasons: []string{}, Others: []DuplicateConflict{}}
	if ev.DuplicateOf > 0 {
		if partner, err := getDupEventByID(q, ev.DuplicateOf); err == nil {
			res.PartnerTitle = partner.Title
			res.Collides, res.Reasons = pairCollision(ev, partner)
			if res.Reasons == nil {
				res.Reasons = []string{}
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return DuplicateCheck{}, err
		} else {
			res.PartnerID = 0 // partner deleted meanwhile
		}
	}
	// Other events this one collides with now (e.g. after moving it into an
	// occupied room) — information only.
	others, err := collidingEvents(q, ev, "", 20, id, ev.DuplicateOf)
	if err != nil {
		return DuplicateCheck{}, err
	}
	for _, o := range others {
		res.Others = append(res.Others, DuplicateConflict{ID: o.ev.ID, Title: o.ev.Title, Reasons: o.reasons})
	}
	return res, nil
}

type collision struct {
	ev      dupEvent
	reasons []string
}

// dupCandidateWindow bounds how many events starting within ±3h of the
// probe are compared; far more than a day of events ever has.
const dupCandidateWindow = 200

// collidingEvents returns up to limit events that pairCollision says collide
// with probe, the closest in time first, skipping the ids in skip. where is
// an extra SQL condition on e (no arguments), e.g. "published upcoming"
// for the suggest wizard (#2365).
func collidingEvents(q querier, probe dupEvent, where string, limit int, skip ...int) ([]collision, error) {
	query := dupEventSelect + ` WHERE ABS(e.start_time - ?) < 10800`
	if where != "" {
		query += ` AND (` + where + `)`
	}
	rows, err := q.Query(query+` ORDER BY ABS(e.start_time - ?), e.id LIMIT ?`, probe.Start, probe.Start, dupCandidateWindow)
	if err != nil {
		return nil, err
	}
	var cands []dupEvent
	for rows.Next() {
		if e, err := scanDupEvent(rows); err == nil {
			cands = append(cands, e)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []collision
	for _, c := range cands {
		if (probe.ID > 0 && c.ID == probe.ID) || slices.Contains(skip, c.ID) {
			continue
		}
		if ok, reasons := pairCollision(probe, c); ok {
			out = append(out, collision{c, reasons})
			if len(out) == limit {
				break
			}
		}
	}
	return out, nil
}

// clearDuplicatePair removes the review flag from id and from its partner —
// the partner only while it is flagged against id, since it may meanwhile be
// flagged against a third event.
func clearDuplicatePair(q querier, id, partnerID int) error {
	_, err := q.Exec(`UPDATE events SET needs_duplicate_review = 0, duplicate_of_id = NULL
		WHERE id = ? OR (id = ? AND duplicate_of_id = ?)`, id, partnerID, id)
	return err
}

// recheckDuplicatePair clears a flagged pair once it no longer collides —
// called after every event update/patch, so fixing the date, the room or the
// venue by hand resolves the flag without an extra step (#1427).
func recheckDuplicatePair(q querier, id int) {
	res, err := checkDuplicates(q, id)
	if err != nil || !res.Flagged || res.Collides {
		return
	}
	clearDuplicatePair(q, id, res.PartnerID)
}

func requireAdminCaller(w http.ResponseWriter, r *http.Request) bool {
	if _, role := callerFromRequest(r); role != RoleAdmin {
		writeError(w, "Forbidden", http.StatusForbidden)
		return false
	}
	return true
}

// GET /api/v1/events/{id}/duplicate-check — admin only.
func duplicateCheckHandler(w http.ResponseWriter, r *http.Request) {
	if !requireAdminCaller(w, r) {
		return
	}
	id, ok := requireIntPathValue(w, r, "id", "invalid id")
	if !ok {
		return
	}
	res, err := checkDuplicates(db, id)
	if !rowOr404(w, err, "event not found") {
		return
	}
	writeJSON(w, res)
}

// DuplicateResolveRequest is the body of POST /api/v1/events/{id}/duplicate-resolve.
type DuplicateResolveRequest struct {
	// Mode "accept": different events, clear the pair's flags; "resolved":
	// clear only if the pair no longer collides (409 otherwise).
	Mode string `json:"mode" enum:"accept,resolved"`
}

// POST /api/v1/events/{id}/duplicate-resolve — admin only.
// {"mode":"accept"}   — they are different events: clear the pair's flags.
// {"mode":"resolved"} — clear only if the pair no longer collides
// ("Cleaned"); 409 with the remaining check result otherwise.
func duplicateResolveHandler(w http.ResponseWriter, r *http.Request) {
	if !requireAdminCaller(w, r) {
		return
	}
	id, ok := requireIntPathValue(w, r, "id", "invalid id")
	if !ok {
		return
	}
	var req DuplicateResolveRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	res, err := checkDuplicates(db, id)
	if !rowOr404(w, err, "event not found") {
		return
	}
	switch req.Mode {
	case "accept":
	case "resolved":
		if res.Collides {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(res)
			return
		}
	default:
		writeError(w, `mode must be "accept" or "resolved"`, http.StatusBadRequest)
		return
	}
	if err := clearDuplicatePair(db, id, res.PartnerID); err != nil {
		writeInternalError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
