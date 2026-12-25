package main

import (
	"database/sql"
	"net/http"
	"strings"
	"time"
)

// #2365: the suggest wizard shows events that may already be listed, and a
// submitted suggestion matching one is flagged for duplicate review. Both
// go through similarEvents, which applies pairCollision (the rule the
// duplicate review itself uses) to published, upcoming events — so a pair
// flagged here is not cleared at once by recheckDuplicatePair.

// similarMax is how many possible matches the wizard shows.
const similarMax = 3

// SimilarRequest is the body of POST /api/v1/events/suggest/similar.
type SimilarRequest struct {
	Title     string               `json:"title"`
	StartTime string               `json:"start_time"`
	Location  EventLocationRequest `json:"location"`
}

// SimilarEvent is a published event that may be the one being suggested:
// only what its public event page shows.
type SimilarEvent struct {
	ID             int      `json:"id"`
	ShortCode      string   `json:"short_code,omitempty"`
	Title          string   `json:"title"`
	StartTime      string   `json:"start_time"`
	Location       string   `json:"location,omitempty"`
	ShortName      string   `json:"short_name,omitempty"`
	ParentLocation string   `json:"parent_location,omitempty"`
	Town           string   `json:"town,omitempty"`
	Reasons        []string `json:"reasons"`
}

// similarWhere limits the candidates to what a visitor can see.
const similarWhere = "e.is_published = 1 AND COALESCE(e.is_cancelled,0) = 0 AND e.end_time >= strftime('%s','now')"

// similarProbe describes a suggestion that is not stored yet: its venue is
// looked up read-only (findLocationID); an unknown venue still compares by
// its coordinates' geohash cell and its town.
func similarProbe(q querier, title string, start int64, loc EventLocationRequest) dupEvent {
	p := dupEvent{Title: strings.TrimSpace(title), Start: start, Town: strings.TrimSpace(loc.Town)}
	loc.Location = decodeHTMLEntities(strings.TrimSpace(loc.Location))
	loc.Address = decodeHTMLEntities(loc.Address)
	if loc.Location != "" {
		if id, _, err := findLocationID(q, loc); err == nil {
			p.LocationID = id
			var cell, town string
			if q.QueryRow(`SELECT COALESCE(NULLIF(l.geohash,''), lp.geohash, ''), COALESCE(NULLIF(l.town,''), lp.town, ''), COALESCE(l.parent_id, l.id)
				FROM locations l LEFT JOIN locations lp ON l.parent_id = lp.id WHERE l.id = ?`, id).Scan(&cell, &town, &p.TopID) == nil {
				p.Cell = cell
				if town != "" {
					p.Town = town
				}
			}
		}
	}
	if p.Cell == "" && loc.Latitude != nil && loc.Longitude != nil {
		p.Cell = geohashEncode(*loc.Latitude, *loc.Longitude, 7)
	}
	return p
}

// similarEvents returns up to limit published upcoming events colliding
// with probe, closest in time first.
func similarEvents(q querier, probe dupEvent, limit int) ([]collision, error) {
	return collidingEvents(q, probe, similarWhere, limit)
}

// flagSimilarSuggestion flags a just-stored suggestion and the closest
// published event it collides with for duplicate review (#2365). Never
// merges or refuses: one building can host different events.
func flagSimilarSuggestion(q querier, eventID int) {
	probe, err := getDupEventByID(q, eventID)
	if err != nil {
		return
	}
	if m, err := similarEvents(q, probe, 1); err == nil && len(m) == 1 {
		flagDuplicateReview(q, eventID, m[0].ev.ID, probe.Title)
	}
}

// POST /api/v1/events/suggest/similar — public: events that may already be
// listed for the wizard's date, venue and title. Advisory; any unusable
// input yields an empty list.
func suggestSimilarHandler(w http.ResponseWriter, r *http.Request) {
	var req SimilarRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	out := []SimilarEvent{}
	start, err := parseTimeToUnix(req.StartTime)
	if err != nil || start < time.Now().Add(-24*time.Hour).Unix() || len(req.Title) > 500 || len(req.Location.Location) > 500 {
		writeJSON(w, out)
		return
	}
	matches, err := similarEvents(db, similarProbe(db, req.Title, start, req.Location), similarMax)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	for _, m := range matches {
		se := SimilarEvent{ID: m.ev.ID, Title: m.ev.Title, StartTime: epochToLocal(m.ev.Start), Town: m.ev.Town, Reasons: m.reasons}
		var code, name, short, parent sql.NullString
		db.QueryRow(`SELECT e.short_code, l.location, l.short_name, lp.location FROM events e `+eventLocationJoins+` WHERE e.id = ?`, m.ev.ID).
			Scan(&code, &name, &short, &parent)
		se.ShortCode, se.Location, se.ShortName, se.ParentLocation = code.String, name.String, short.String, parent.String
		out = append(out, se)
	}
	writeJSON(w, out)
}
