package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func fp(f float64) *float64 { return &f }

// #2204: nearby venues come first, closest first; then name/alias matches,
// the same town ahead; unrelated venues are not offered.
func TestRankVenueCandidates(t *testing.T) {
	ref := venueRef{Name: "Salle des fêtes de Testville", Town: "Testville", Lat: fp(47.0), Lon: fp(3.0)}
	rows := []venueRow{
		{ID: 1, Name: "Gymnase", Town: "Testville", Lat: fp(47.0018), Lon: fp(3.0)},                                 // ~200 m
		{ID: 2, Name: "Salle des Fetes", Town: "Testville", Lat: fp(47.2), Lon: fp(3.2)},                            // far, similar name, same town
		{ID: 3, Name: "Salle des Fêtes", Town: "Autreville", Lat: fp(46.5), Lon: fp(2.5)},                           // far, similar name, other town
		{ID: 4, Name: "Bibliothèque", Town: "Testville", Lat: fp(47.0009), Lon: fp(3.0)},                            // ~100 m
		{ID: 5, Name: "Stade", Town: "Testville", Lat: fp(47.01), Lon: fp(3.0)},                                     // ~1.1 km, unrelated name
		{ID: 6, Name: "Maison du Peuple", Town: "Testville", Aliases: []string{"SDF Testville", "Salle des fêtes"}}, // alias match, no coords
	}
	got := rankVenueCandidates(ref, rows)
	var ids []int
	for _, c := range got {
		ids = append(ids, c.ID)
	}
	want := []int{4, 1}
	if len(ids) < 2 || ids[0] != want[0] || ids[1] != want[1] {
		t.Fatalf("nearby first, closest first: got %v", ids)
	}
	if got[0].Match != "nearby" || got[0].DistanceM == nil || *got[0].DistanceM < 90 || *got[0].DistanceM > 110 {
		t.Errorf("first candidate = %+v", got[0])
	}
	pos := map[int]int{}
	for i, id := range ids {
		pos[id] = i
	}
	if _, ok := pos[5]; ok {
		t.Errorf("unrelated far venue offered: %v", ids)
	}
	for _, id := range []int{2, 3, 6} {
		if _, ok := pos[id]; !ok {
			t.Errorf("venue %d (similar name/alias) not offered: %v", id, ids)
		}
	}
	if pos[2] > pos[3] {
		t.Errorf("same-town match should rank ahead of the other town: %v", ids)
	}
	for _, c := range got {
		if c.ID == 6 && c.Match != "alias" {
			t.Errorf("venue 6 match = %q, want alias", c.Match)
		}
	}

	// A search by town finds venues by town, even with an unrelated name.
	got = rankVenueCandidates(venueRef{Name: "X", Query: "autreville"}, rows)
	if len(got) != 1 || got[0].ID != 3 || got[0].Match != "search" {
		t.Errorf("town search = %+v", got)
	}
}

func setupVenueCheckDB(t *testing.T) {
	t.Helper()
	old := db
	t.Cleanup(func() { db = old })
	conn, err := sql.Open("sqlite3", memDBDSN(""))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	db = conn
	if err := createTables(); err != nil {
		t.Fatalf("createTables: %v", err)
	}
	migrateDB()
	if instanceTimezone == nil {
		instanceTimezone, _ = time.LoadLocation("Europe/Berlin")
	}
	config = &Config{}
	initSuggestRateLimiters(100, 100)
}

func suggestWithVenue(t *testing.T, title string, loc EventLocationRequest) int {
	t.Helper()
	body, _ := json.Marshal(SuggestRequest{
		Title:     title,
		StartTime: time.Now().In(instanceTimezone).Add(48 * time.Hour).Format(time.RFC3339),
		Location:  loc,
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/events/suggest", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "203.0.113.9:1"
	rec := httptest.NewRecorder()
	suggestHandler(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("suggest %q: status %d body %s", title, rec.Code, rec.Body.String())
	}
	var id int
	if err := db.QueryRow("SELECT id FROM events WHERE title=?", title).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func venueCheck(t *testing.T, eventID int) VenueCheck {
	t.Helper()
	r := entityReq("GET", "/api/v1/events/"+strconv.Itoa(eventID)+"/venue-check", "")
	r.SetPathValue("id", strconv.Itoa(eventID))
	w := httptest.NewRecorder()
	getEventVenueCheck(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("venue-check: %d %s", w.Code, w.Body.String())
	}
	var vc VenueCheck
	json.Unmarshal(w.Body.Bytes(), &vc)
	return vc
}

func postVenueCheck(eventID int, body string, role string) *httptest.ResponseRecorder {
	r := entityReq("POST", "/api/v1/events/"+strconv.Itoa(eventID)+"/venue-check", body)
	r.Header.Set("X-User-Role", role)
	r.SetPathValue("id", strconv.Itoa(eventID))
	w := httptest.NewRecorder()
	postEventVenueCheck(w, r)
	return w
}

// #2204: detection — a venue the suggestion created vs. an existing one vs.
// one another event uses too; "use existing" folds the new row into the
// chosen venue and keeps its name as an alias; "keep" ends the check.
func TestEventVenueCheck(t *testing.T) {
	setupVenueCheckDB(t)
	res, err := db.Exec(`INSERT INTO locations (location, town, latitude, longitude) VALUES ('Salle des Fêtes', 'Testville', 47.0, 3.0)`)
	if err != nil {
		t.Fatal(err)
	}
	existing64, _ := res.LastInsertId()
	existing := int(existing64)

	// Existing venue by name: nothing new.
	evOld := suggestWithVenue(t, "Bal existing venue", EventLocationRequest{Location: "Salle des Fêtes", Town: "Testville"})
	if vc := venueCheck(t, evOld); vc.NewVenue {
		t.Errorf("a suggestion at a known venue reports a new venue")
	}

	// Unknown spelling ~100 m away: a new row, flagged.
	ev := suggestWithVenue(t, "Bal new venue", EventLocationRequest{Location: "SdF Testville", Town: "Testville", Latitude: fp(47.0009), Longitude: fp(3.0)})
	var newLoc int
	db.QueryRow("SELECT location_id FROM events WHERE id=?", ev).Scan(&newLoc)
	if newLoc == 0 || newLoc == existing {
		t.Fatalf("expected a new location, got %d", newLoc)
	}
	vc := venueCheck(t, ev)
	if !vc.NewVenue || vc.Location == nil || vc.Location.ID != newLoc {
		t.Fatalf("new venue not detected: %+v", vc)
	}
	if len(vc.Candidates) == 0 || vc.Candidates[0].ID != existing || vc.Candidates[0].Match != "nearby" {
		t.Errorf("the close existing venue should come first: %+v", vc.Candidates)
	}
	// #2221: the list column says the same as the check.
	listFlag := func(id int) bool {
		t.Helper()
		e, err := scanOneEvent(db, db.QueryRow(eventListSelect+" WHERE e.id=?", id))
		if err != nil {
			t.Fatal(err)
		}
		return e.VenueUnchecked
	}
	if !listFlag(ev) || listFlag(evOld) {
		t.Errorf("venue_unchecked: new %v (want true), known %v (want false)", listFlag(ev), listFlag(evOld))
	}

	// Another event at the new venue: no longer "only this suggestion's".
	res, _ = db.Exec(`INSERT INTO events (title, start_time, end_time, location_id) VALUES ('Other', 1, 2, ?)`, newLoc)
	other, _ := res.LastInsertId()
	if venueCheck(t, ev).NewVenue {
		t.Errorf("a venue another event uses is still reported as new")
	}
	if listFlag(ev) {
		t.Errorf("venue_unchecked still set while another event uses the venue")
	}
	if w := postVenueCheck(ev, `{"use_location_id":`+strconv.Itoa(existing)+`}`, RoleAdmin); w.Code != http.StatusConflict {
		t.Errorf("use while not new: %d, want 409", w.Code)
	}
	db.Exec("DELETE FROM events WHERE id=?", other)

	// Not allowed for a user outside the event's (missing) organization.
	if w := postVenueCheck(ev, `{"keep":true}`, RoleUser); w.Code != http.StatusForbidden {
		t.Errorf("outsider: %d, want 403", w.Code)
	}
	if w := postVenueCheck(ev, `{}`, RoleAdmin); w.Code != http.StatusBadRequest {
		t.Errorf("empty body: %d, want 400", w.Code)
	}

	// Use the existing venue.
	w := postVenueCheck(ev, `{"use_location_id":`+strconv.Itoa(existing)+`}`, RoleAdmin)
	if w.Code != http.StatusOK {
		t.Fatalf("use: %d %s", w.Code, w.Body.String())
	}
	var locNow int
	var flag sql.NullInt64
	db.QueryRow("SELECT location_id, suggested_location_id FROM events WHERE id=?", ev).Scan(&locNow, &flag)
	if locNow != existing || flag.Valid {
		t.Errorf("after use: location %d flag %v, want %d and NULL", locNow, flag, existing)
	}
	var n int
	db.QueryRow("SELECT COUNT(*) FROM locations WHERE id=?", newLoc).Scan(&n)
	if n != 0 {
		t.Errorf("the new venue row is still there")
	}
	db.QueryRow("SELECT COUNT(*) FROM location_aliases WHERE location_id=? AND alias='SdF Testville'", existing).Scan(&n)
	if n != 1 {
		t.Errorf("the suggested name is not an alias of the existing venue")
	}
	if venueCheck(t, ev).NewVenue {
		t.Errorf("still reported as new after use")
	}

	// Keep: the new venue stays, the check ends.
	ev2 := suggestWithVenue(t, "Bal kept venue", EventLocationRequest{Location: "Ferme du Bois", Town: "Elsewhere"})
	var kept int
	db.QueryRow("SELECT location_id FROM events WHERE id=?", ev2).Scan(&kept)
	if !venueCheck(t, ev2).NewVenue {
		t.Fatalf("second new venue not detected")
	}
	if w := postVenueCheck(ev2, `{"keep":true}`, RoleAdmin); w.Code != http.StatusOK {
		t.Fatalf("keep: %d %s", w.Code, w.Body.String())
	}
	db.QueryRow("SELECT COUNT(*) FROM locations WHERE id=?", kept).Scan(&n)
	if n != 1 || venueCheck(t, ev2).NewVenue {
		t.Errorf("keep: venue gone or still flagged")
	}
}
