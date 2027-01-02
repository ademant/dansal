package main

// Venue check for suggestions (#2204). A suggestion with a venue the DB
// doesn't know creates a new location at submit (ensureLocationCreated) and
// remembers it in events.suggested_location_id. While the event still points
// there and nothing else uses that venue, the approval form says so and
// offers existing venues that are probably the same place: nearby ones, ones
// with a similar name or alias. Picking one folds the new row into it
// (mergeLocationInto) and keeps the suggested name as an alias, so the next
// suggestion or feed with that spelling finds the venue on its own.

import (
	"database/sql"
	"errors"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/ademant/dansal/internal/orgmatch"
)

// venueNearbyM: an existing venue this close to the new one's coordinates is
// offered whatever its name.
const venueNearbyM = 300

// venueNameMin is the name similarity from which a venue is offered.
const venueNameMin = 0.5

// venueMaxCandidates caps the list.
const venueMaxCandidates = 10

type VenueCandidate struct {
	ID        int    `json:"id"`
	Name      string `json:"name"`
	Town      string `json:"town,omitempty"`
	Address   string `json:"address,omitempty"`
	DistanceM *int   `json:"distance_m,omitempty"`
	// Match says why it is offered: nearby, name, alias or search.
	Match string `json:"match"`
}

type VenueCheck struct {
	// NewVenue: the event's venue was created by its suggestion and no other
	// event (and no room) uses it. Only then are candidates listed.
	NewVenue   bool             `json:"new_venue"`
	Location   *VenueCandidate  `json:"location,omitempty"`
	Candidates []VenueCandidate `json:"candidates"`
}

// venueRow is one stored location as the ranking sees it.
type venueRow struct {
	ID            int
	Name, Short   string
	Town, Address string
	Lat, Lon      *float64
	Aliases       []string
}

// venueRef is what candidates are compared with: the new venue, or what the
// admin searched for (q: name/alias/town text; lat/lon: an address found by
// geocoding).
type venueRef struct {
	Name, Town string
	Lat, Lon   *float64
	Query      string
}

// foldTokens splits a name into lower-case, accent-free words.
func foldTokens(s string) []string {
	var out []string
	for _, w := range strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if n := orgmatch.NormalizeName(w); n != "" {
			out = append(out, n)
		}
	}
	return out
}

func editDistance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	cur := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(rb)]
}

// venueNameScore is 0..1: equal after folding 1, one containing the other
// 0.8, else the better of word overlap and spelling closeness.
func venueNameScore(a, b string) float64 {
	na, nb := strings.Join(foldTokens(a), ""), strings.Join(foldTokens(b), "")
	if na == "" || nb == "" {
		return 0
	}
	if na == nb {
		return 1
	}
	if (len(na) >= 4 && strings.Contains(nb, na)) || (len(nb) >= 4 && strings.Contains(na, nb)) {
		return 0.8
	}
	// Word overlap (Jaccard) over words of three letters or more.
	set := func(s string) map[string]bool {
		m := map[string]bool{}
		for _, t := range foldTokens(s) {
			if len([]rune(t)) >= 3 {
				m[t] = true
			}
		}
		return m
	}
	sa, sb := set(a), set(b)
	inter := 0
	for t := range sa {
		if sb[t] {
			inter++
		}
	}
	jacc := 0.0
	if u := len(sa) + len(sb) - inter; u > 0 {
		jacc = float64(inter) / float64(u)
	}
	longer := max(len([]rune(na)), len([]rune(nb)))
	spell := 1 - float64(editDistance(na, nb))/float64(longer)
	// Only a near-identical spelling counts: shared endings ("…ville",
	// "…haus") make unrelated names half-similar.
	if spell < 0.75 {
		spell = 0
	}
	return math.Max(jacc, spell)
}

// rankVenueCandidates picks and orders the venues to offer: nearby ones
// first (closest first), then by name similarity, a venue in the same town
// ahead of an equally similar one elsewhere.
func rankVenueCandidates(ref venueRef, rows []venueRow) []VenueCandidate {
	type scored struct {
		c     VenueCandidate
		dist  float64 // metres, +Inf when unknown
		score float64
	}
	var list []scored
	q := strings.Join(foldTokens(ref.Query), " ")
	refTown := strings.Join(foldTokens(ref.Town), "")
	for _, r := range rows {
		s := scored{c: VenueCandidate{ID: r.ID, Name: r.Name, Town: r.Town, Address: r.Address}, dist: math.Inf(1)}
		if ref.Lat != nil && ref.Lon != nil && r.Lat != nil && r.Lon != nil {
			s.dist = haversineKm(*ref.Lat, *ref.Lon, *r.Lat, *r.Lon) * 1000
		}
		name := ref.Name
		if q != "" {
			name = ref.Query
		}
		best, match := 0.0, ""
		for _, n := range append([]string{r.Name, r.Short}, r.Aliases...) {
			if n == "" {
				continue
			}
			if v := venueNameScore(name, n); v > best {
				best, match = v, "name"
				if n != r.Name && n != r.Short {
					match = "alias"
				}
			}
		}
		// A search also matches on part of the name, an alias or the town.
		if q != "" && best < venueNameMin {
			hay := strings.Join(foldTokens(strings.Join(append([]string{r.Name, r.Short, r.Town}, r.Aliases...), " ")), " ")
			if strings.Contains(hay, q) {
				best, match = venueNameMin, "search"
			}
		}
		switch {
		case s.dist <= venueNearbyM:
			s.c.Match = "nearby"
		case best >= venueNameMin:
			s.c.Match = match
		default:
			continue
		}
		if !math.IsInf(s.dist, 1) {
			d := int(math.Round(s.dist))
			s.c.DistanceM = &d
		}
		s.score = best
		if refTown != "" && strings.Join(foldTokens(r.Town), "") == refTown {
			s.score += 0.2
		}
		list = append(list, s)
	}
	slices.SortStableFunc(list, func(a, b scored) int {
		an, bn := a.c.Match == "nearby", b.c.Match == "nearby"
		switch {
		case an && !bn:
			return -1
		case bn && !an:
			return 1
		case an && bn:
			return int(math.Round(a.dist - b.dist))
		}
		if a.score != b.score {
			if a.score > b.score {
				return -1
			}
			return 1
		}
		return a.c.ID - b.c.ID
	})
	out := make([]VenueCandidate, 0, min(len(list), venueMaxCandidates))
	for i := 0; i < len(list) && i < venueMaxCandidates; i++ {
		out = append(out, list[i].c)
	}
	return out
}

// eventNewVenue reports the venue the event's suggestion created, when the
// event still points there and nothing else uses it (no other event, no
// room). ok is false otherwise. orgID is the event's organization.
func eventNewVenue(q querier, eventID int) (locID int, orgID sql.NullInt64, ok bool, err error) {
	var loc sql.NullInt64
	var isNew int
	err = q.QueryRow("SELECT e.location_id, e.organization_id, "+venueUncheckedSQL+" FROM events e WHERE e.id=?", eventID).Scan(&loc, &orgID, &isNew)
	if err != nil {
		return 0, orgID, false, err
	}
	return int(loc.Int64), orgID, isNew == 1, nil
}

// venueUncheckedSQL (on events e): 1 while the event points at the venue its
// suggestion (or feed import, #2238) created and no other event or room uses
// that venue -- the venue check is open. Other events count as "using" it
// only when they don't carry the same flag: an imported series puts several
// events at the new venue at once, and folding the venue into an existing
// one moves them all (mergeLocationInto). Shared by eventNewVenue and
// eventListSelect (Event.VenueUnchecked), so the approval form and the admin
// list agree.
const venueUncheckedSQL = `CASE WHEN e.suggested_location_id IS NOT NULL AND e.suggested_location_id = e.location_id ` +
	`THEN (NOT EXISTS (SELECT 1 FROM events ve WHERE ve.location_id = e.location_id AND ve.id != e.id ` +
	`AND ve.suggested_location_id IS NOT e.location_id) ` +
	`AND NOT EXISTS (SELECT 1 FROM locations vr WHERE vr.parent_id = e.location_id)) ELSE 0 END`

// loadVenueRows reads every location except skipID, with its aliases.
func loadVenueRows(q querier, skipID int) ([]venueRow, error) {
	rows, err := q.Query("SELECT id, location, COALESCE(short_name,''), COALESCE(town,''), COALESCE(address,''), latitude, longitude FROM locations WHERE id != ?", skipID)
	if err != nil {
		return nil, err
	}
	var out []venueRow
	idx := map[int]int{}
	for rows.Next() {
		var r venueRow
		var lat, lon sql.NullFloat64
		if err := rows.Scan(&r.ID, &r.Name, &r.Short, &r.Town, &r.Address, &lat, &lon); err != nil {
			rows.Close()
			return nil, err
		}
		if lat.Valid && lon.Valid {
			r.Lat, r.Lon = &lat.Float64, &lon.Float64
		}
		idx[r.ID] = len(out)
		out = append(out, r)
	}
	rows.Close()
	ar, err := q.Query("SELECT location_id, alias FROM location_aliases")
	if err != nil {
		return nil, err
	}
	defer ar.Close()
	for ar.Next() {
		var id int
		var a string
		if ar.Scan(&id, &a) == nil {
			if i, ok := idx[id]; ok {
				out[i].Aliases = append(out[i].Aliases, a)
			}
		}
	}
	return out, nil
}

// venueCheckAccess: admin, or a member of the event's organization.
func venueCheckAccess(w http.ResponseWriter, r *http.Request, orgID sql.NullInt64) bool {
	callerID, role := callerFromRequest(r)
	if role == RoleAdmin {
		return true
	}
	return requireExistingOrgMember(w, callerID, orgID)
}

func parseOptFloat(s string) *float64 {
	if s == "" {
		return nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return nil
	}
	return &f
}

// GET /api/v1/events/{id}/venue-check[?q=&lat=&lon=] (#2204)
func getEventVenueCheck(w http.ResponseWriter, r *http.Request) {
	eventID, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		writeError(w, "invalid id", http.StatusBadRequest)
		return
	}
	locID, orgID, isNew, err := eventNewVenue(db, eventID)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, "Event not found", http.StatusNotFound)
		return
	} else if err != nil {
		writeInternalError(w, err)
		return
	}
	if !venueCheckAccess(w, r, orgID) {
		return
	}
	res := VenueCheck{NewVenue: isNew, Candidates: []VenueCandidate{}}
	if !isNew {
		writeJSON(w, res)
		return
	}
	loc, err := getLocationByID(db, locID)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	res.Location = &VenueCandidate{ID: loc.ID, Name: loc.Location, Town: loc.Town, Address: loc.Address}
	ref := venueRef{Name: loc.Location, Town: loc.Town, Lat: loc.Latitude, Lon: loc.Longitude}
	qv := r.URL.Query()
	if s := strings.TrimSpace(qv.Get("q")); s != "" {
		ref.Query = s
	}
	if lat, lon := parseOptFloat(qv.Get("lat")), parseOptFloat(qv.Get("lon")); lat != nil && lon != nil {
		ref.Lat, ref.Lon = lat, lon
	}
	rows, err := loadVenueRows(db, locID)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	res.Candidates = rankVenueCandidates(ref, rows)
	writeJSON(w, res)
}

// POST /api/v1/events/{id}/venue-check (#2204)
//
//	{"use_location_id": N}  the event moves to venue N; the new venue is
//	                        merged into it and its name kept as an alias
//	{"keep": true}          the new venue stays; the notice goes away
func postEventVenueCheck(w http.ResponseWriter, r *http.Request) {
	eventID, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		writeError(w, "invalid id", http.StatusBadRequest)
		return
	}
	var req struct {
		UseLocationID int  `json:"use_location_id"`
		Keep          bool `json:"keep"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if (req.UseLocationID == 0) == !req.Keep {
		writeError(w, "send either use_location_id or keep", http.StatusBadRequest)
		return
	}
	tx, err := db.Begin()
	if err != nil {
		writeInternalError(w, err)
		return
	}
	defer tx.Rollback()
	locID, orgID, isNew, err := eventNewVenue(tx, eventID)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, "Event not found", http.StatusNotFound)
		return
	} else if err != nil {
		writeInternalError(w, err)
		return
	}
	if !venueCheckAccess(w, r, orgID) {
		return
	}
	if !isNew {
		writeError(w, "the event's venue is not a new venue from its suggestion", http.StatusConflict)
		return
	}
	target := locID
	if req.UseLocationID != 0 {
		if req.UseLocationID == locID {
			writeError(w, "use_location_id is the new venue itself", http.StatusBadRequest)
			return
		}
		keep, err := getLocationByID(tx, req.UseLocationID)
		if err != nil {
			writeError(w, "location not found", http.StatusNotFound)
			return
		}
		merge, err := getLocationByID(tx, locID)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		callerID, _ := callerFromRequest(r)
		actor := personActor(tx, callerID)
		if err := mergeLocationInto(tx, keep, merge, actor); err != nil {
			writeInternalError(w, err)
			return
		}
		// The suggested spelling becomes an alias, so it is found next time.
		if !strings.EqualFold(strings.TrimSpace(merge.Location), strings.TrimSpace(keep.Location)) && strings.TrimSpace(merge.Location) != "" {
			if err := trackEntityChange(tx, entityLocation, keep.ID, actor, func() error {
				_, err := tx.Exec("INSERT OR IGNORE INTO location_aliases (location_id, alias) VALUES (?, ?)", keep.ID, strings.TrimSpace(merge.Location))
				return err
			}); err != nil {
				writeInternalError(w, err)
				return
			}
		}
		target = keep.ID
	}
	// Every event flagged for this venue is decided now (#2238: an imported
	// series flags several).
	if _, err := tx.Exec("UPDATE events SET suggested_location_id=NULL WHERE id=? OR suggested_location_id=?", eventID, locID); err != nil {
		writeInternalError(w, err)
		return
	}
	if err := tx.Commit(); err != nil {
		writeInternalError(w, err)
		return
	}
	if target != locID {
		syncLocationEventsGeohash(db, target) // #2187: the event moved here
	}
	writeJSON(w, map[string]int{"location_id": target})
}
