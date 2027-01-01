package main

import (
	"net/http"
	"time"
)

// #2381: an expired manage link no longer shows an empty wizard. For a
// published event, GET /api/v1/events/suggest/manage/{token} answers 410
// with the event's public fields, so the visitor can suggest it again on a
// new date ("clone"). POST /api/v1/events/suggest with clone_of = that
// token may then skip the email: the old event was reviewed, its link went
// to the suggester's mailbox (suggestion_token_via = 'email'), it ended at
// most suggest_clone_months ago, and no other clone of it came in during
// the last day. The clone is unpublished and reviewed like any suggestion.

const errCodeTokenExpired = "token_expired"

// SuggestClone is what an expired link hands to the wizard: the old
// event's public fields, never its dates, suggester or contact.
type SuggestClone struct {
	Title       string             `json:"title"`
	Description string             `json:"description,omitempty"`
	URL         string             `json:"url,omitempty"`
	Tags        []string           `json:"tags"`
	DanceIDs    []int              `json:"dance_ids"`
	Location    *SuggestCloneVenue `json:"location,omitempty"`
	Musicians   []string           `json:"musicians"`
	Instructors []string           `json:"instructors"`
}

// SuggestCloneVenue is the old event's venue.
type SuggestCloneVenue struct {
	Location  string   `json:"location"`
	Address   string   `json:"address,omitempty"`
	Zipcode   string   `json:"zipcode,omitempty"`
	Town      string   `json:"town,omitempty"`
	Country   string   `json:"country,omitempty"`
	Latitude  *float64 `json:"latitude,omitempty"`
	Longitude *float64 `json:"longitude,omitempty"`
}

// SuggestExpired is the 410 body of an expired manage link.
type SuggestExpired struct {
	Error     string       `json:"error"`
	ErrorCode string       `json:"error_code"`
	Clone     SuggestClone `json:"clone"`
	// EmailOptional: a clone sent now may leave the email empty.
	EmailOptional bool `json:"email_optional"`
}

// suggestCloneSource resolves a manage token of any age to its event when
// that event is published (only those can be cloned).
func suggestCloneSource(q querier, token string) (eventID int, ok bool) {
	if token == "" {
		return 0, false
	}
	var published bool
	if q.QueryRow("SELECT id, is_published FROM events WHERE suggestion_token = ?", sha256Hex(token)).Scan(&eventID, &published) != nil || !published {
		return 0, false
	}
	return eventID, true
}

// cloneSkipsEmail reports whether a clone of eventID may leave out the
// email (see the file comment). The event is published (suggestCloneSource).
func cloneSkipsEmail(q querier, eventID int, now time.Time) bool {
	var via string
	var end int64
	if q.QueryRow("SELECT COALESCE(suggestion_token_via,''), COALESCE(end_time, start_time) FROM events WHERE id = ?", eventID).Scan(&via, &end) != nil {
		return false
	}
	// Links from before suggestion_token_via existed may have been handed
	// out in the API response (#2379): not proof of the mailbox.
	if via != suggestionTokenViaEmail {
		return false
	}
	months := conf().Server.SuggestCloneMonths
	if months <= 0 {
		months = 12
	}
	if time.Unix(end, 0).Before(now.AddDate(0, -months, 0)) {
		return false
	}
	var recent int
	q.QueryRow("SELECT COUNT(*) FROM events WHERE clone_of_id = ? AND created_at >= ?",
		eventID, now.UTC().Add(-24*time.Hour).Format("2006-01-02 15:04:05")).Scan(&recent)
	return recent == 0
}

// buildSuggestClone reads the clone fields of eventID.
func buildSuggestClone(eventID int) (SuggestClone, error) {
	ev, err := getEventByID(db, eventID)
	if err != nil {
		return SuggestClone{}, err
	}
	c := SuggestClone{Title: ev.Title, Description: ev.Description, URL: ev.URL,
		Tags: ev.Tags, DanceIDs: []int{}, Musicians: []string{}, Instructors: []string{}}
	if c.Tags == nil {
		c.Tags = []string{}
	}
	if l := ev.Location; l != nil && l.Location != "" {
		c.Location = &SuggestCloneVenue{Location: l.Location, Address: l.Address, Zipcode: l.Zipcode,
			Town: l.Town, Country: l.Country, Latitude: l.Latitude, Longitude: l.Longitude}
	}
	if ms, err := fetchEventMusicians(eventID); err == nil {
		for _, m := range ms {
			c.Musicians = append(c.Musicians, m.Bandname)
		}
	}
	if is, err := fetchEventInstructors(eventID); err == nil {
		for _, i := range is {
			c.Instructors = append(c.Instructors, i.Name)
		}
	}
	rows, err := db.Query("SELECT dance_id FROM event_dances WHERE event_id = ? ORDER BY dance_id", eventID)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var id int
			if rows.Scan(&id) == nil {
				c.DanceIDs = append(c.DanceIDs, id)
			}
		}
	}
	return c, nil
}

// writeSuggestExpired answers an expired (or otherwise no longer usable)
// manage token: 410 with the clone fields for a published event, else 404.
func writeSuggestExpired(w http.ResponseWriter, token string) {
	eventID, ok := suggestCloneSource(db, token)
	if !ok {
		writeError(w, "token not found or expired", http.StatusNotFound)
		return
	}
	c, err := buildSuggestClone(eventID)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSONStatus(w, http.StatusGone, SuggestExpired{
		Error: "token expired", ErrorCode: errCodeTokenExpired, Clone: c,
		EmailOptional: smtpEnabled() && cloneSkipsEmail(db, eventID, time.Now()),
	})
}
