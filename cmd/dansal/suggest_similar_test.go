package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"
)

// #2365: the new collision reasons — another venue record in the same
// geohash cell, a similar title in the same town — and rooms of one
// building, which share the cell but stay different places.
func TestPairCollisionNearbyAndTown(t *testing.T) {
	start := int64(1_800_000_000)
	a := dupEvent{ID: 1, Title: "Weihnachtstanz", Start: start, LocationID: 390, TopID: 390, Cell: "u301fnh", Town: "Weimar"}
	cases := []struct {
		name    string
		b       dupEvent
		want    bool
		reasons []string
	}{
		{"other venue, same cell", dupEvent{Title: "Weihnachts Folktanz im Bienenmuseum", Start: start, LocationID: 400, TopID: 400, Cell: "u301fnh"}, true, []string{"time", "nearby"}},
		{"other room, same building", dupEvent{Title: "Kinderdisco", Start: start, LocationID: 391, TopID: 390, Cell: "u301fnh"}, false, []string{"time"}},
		{"other cell", dupEvent{Title: "Kinderdisco", Start: start, LocationID: 401, TopID: 401, Cell: "u301fnj"}, false, []string{"time"}},
		{"similar title, same town", dupEvent{Title: "Großer Weihnachtstanz", Start: start + 3600, LocationID: 402, TopID: 402, Town: " weimar "}, true, []string{"time", "similar_title_town"}},
		{"similar title, other town", dupEvent{Title: "Großer Weihnachtstanz", Start: start, LocationID: 403, TopID: 403, Town: "Jena"}, false, []string{"time"}},
		{"same cell, next day", dupEvent{Title: "Weihnachtstanz", Start: start + 86400, LocationID: 400, TopID: 400, Cell: "u301fnh"}, false, nil},
	}
	for _, c := range cases {
		got, reasons := pairCollision(a, c.b)
		if got != c.want || !slices.Equal(reasons, c.reasons) {
			t.Errorf("%s: pairCollision = %v %v, want %v %v", c.name, got, reasons, c.want, c.reasons)
		}
	}
}

// similarFixture: the museum (id museum) and a building with a room. Events
// 48 h from now: published at the museum, unpublished at the museum,
// published in Weimar elsewhere, published at the museum a day later.
type similarFixture struct {
	start                         time.Time
	museum, room                  int64
	listed, hidden, town, nextDay int
}

func setupSimilar(t *testing.T) similarFixture {
	t.Helper()
	setupVenueCheckDB(t)
	f := similarFixture{start: time.Now().In(instanceTimezone).Add(48 * time.Hour).Truncate(time.Minute)}
	loc := func(name, town string, lat, lon float64, parent any) int64 {
		res, err := db.Exec(`INSERT INTO locations (location, town, latitude, longitude, geohash, parent_id) VALUES (?, ?, ?, ?, ?, ?)`,
			name, town, lat, lon, geohashEncode(lat, lon, 7), parent)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	f.museum = loc("Deutsches Bienenmuseum", "Weimar", 50.9795, 11.3235, nil)
	hall := loc("Kulturhaus", "Jena", 50.9271, 11.5892, nil)
	f.room = loc("Saal 2", "", 50.9271, 11.5892, hall)
	ev := func(title string, locID int64, start time.Time, published int) int {
		res, err := db.Exec(`INSERT INTO events (title, start_time, end_time, location_id, is_published) VALUES (?, ?, ?, ?, ?)`,
			title, start.Unix(), start.Add(4*time.Hour).Unix(), locID, published)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		syncEventLocationGeohash(db, int(id))
		return int(id)
	}
	f.listed = ev("Weihnachtstanz", f.museum, f.start, 1)
	f.hidden = ev("Weihnachtstanz Entwurf", f.museum, f.start, 0)
	elsewhere := loc("Mon Ami", "Weimar", 50.9800, 11.3300, nil)
	f.town = ev("Großer Folkball Weimar", elsewhere, f.start.Add(time.Hour), 1)
	f.nextDay = ev("Weihnachtstanz", f.museum, f.start.Add(24*time.Hour), 1)
	ev("Kulturhaus Ball", hall, f.start, 1)
	return f
}

func similarIDs(t *testing.T, body string) []int {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/events/suggest/similar", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	suggestSimilarHandler(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("similar: %d %s", w.Code, w.Body.String())
	}
	var out []SimilarEvent
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	var ids []int
	for _, e := range out {
		ids = append(ids, e.ID)
	}
	return ids
}

func similarBody(title string, start time.Time, loc EventLocationRequest) string {
	b, _ := json.Marshal(SimilarRequest{Title: title, StartTime: start.Format(time.RFC3339), Location: loc})
	return string(b)
}

func TestSuggestSimilar(t *testing.T) {
	f := setupSimilar(t)
	cases := []struct {
		name string
		body string
		want []int
	}{
		{"known venue", similarBody("Tanzabend", f.start.Add(30*time.Minute), EventLocationRequest{Location: "Deutsches Bienenmuseum"}), []int{f.listed}},
		{"unknown venue, same cell", similarBody("Weihnachts Folktanz im Bienenmuseum Weimar", f.start, EventLocationRequest{Location: "Bienenmuseum Weimar", Town: "Weimar", Latitude: fp(50.9796), Longitude: fp(11.3236)}), []int{f.listed}},
		{"similar title, same town", similarBody("Großer Folkball", f.start, EventLocationRequest{Location: "Irgendwo", Town: "Weimar"}), []int{f.town}},
		{"other room of the building", similarBody("Anderer Ball", f.start, EventLocationRequest{Location: "Saal 2"}), nil},
		{"other day", similarBody("Tanzabend", f.start.Add(-24*time.Hour+time.Minute), EventLocationRequest{Location: "Deutsches Bienenmuseum"}), nil},
		{"no start", `{"title":"x","location":{"location":"Deutsches Bienenmuseum"}}`, nil},
	}
	for _, c := range cases {
		if got := similarIDs(t, c.body); !slices.Equal(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
	// Only public fields, the building of a room included.
	r := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(similarBody("x", f.start, EventLocationRequest{Location: "Deutsches Bienenmuseum"}))))
	w := httptest.NewRecorder()
	suggestSimilarHandler(w, r)
	var raw []map[string]any
	json.Unmarshal(w.Body.Bytes(), &raw)
	if len(raw) != 1 || raw[0]["location"] != "Deutsches Bienenmuseum" || raw[0]["town"] != "Weimar" {
		t.Fatalf("fields: %v", raw)
	}
	for k := range raw[0] {
		if !slices.Contains([]string{"id", "short_code", "title", "start_time", "location", "short_name", "parent_location", "town", "reasons"}, k) {
			t.Errorf("unexpected field %q", k)
		}
	}
}

func publishAs(id int) *httptest.ResponseRecorder {
	r := entityReq("POST", "/api/v1/events/"+strconv.Itoa(id)+"/publish", "")
	r.SetPathValue("id", strconv.Itoa(id))
	w := httptest.NewRecorder()
	publishEvent(w, r)
	return w
}

func errorCode(w *httptest.ResponseRecorder) string {
	var b map[string]string
	json.Unmarshal(w.Body.Bytes(), &b)
	return b["error_code"]
}

// #2365 submit-time flag + #2366 publish guard: a suggestion matching a
// listed event flags both (not cleared by the recheck after an edit) and
// can't be published until the pair is resolved; a suggestion with a new
// venue can't be published until the venue check is done.
func TestSuggestFlagAndPublishGuard(t *testing.T) {
	f := setupSimilar(t)
	db.Exec("UPDATE events SET start_time=?, end_time=? WHERE id=?", time.Now().Add(48*time.Hour).Unix(), time.Now().Add(52*time.Hour).Unix(), f.listed)
	syncEventLocationGeohash(db, f.listed)

	dup := suggestWithVenue(t, "Weihnachts Folktanz im Bienenmuseum Weimar", EventLocationRequest{Location: "Deutsches Bienenmuseum"})
	var flagged, dupOf, partnerFlag, partnerOf int
	db.QueryRow("SELECT needs_duplicate_review, COALESCE(duplicate_of_id,0) FROM events WHERE id=?", dup).Scan(&flagged, &dupOf)
	db.QueryRow("SELECT needs_duplicate_review, COALESCE(duplicate_of_id,0) FROM events WHERE id=?", f.listed).Scan(&partnerFlag, &partnerOf)
	if flagged != 1 || dupOf != f.listed || partnerFlag != 1 || partnerOf != dup {
		t.Fatalf("flag: new %d→%d, listed %d→%d", flagged, dupOf, partnerFlag, partnerOf)
	}
	recheckDuplicatePair(db, dup)
	db.QueryRow("SELECT needs_duplicate_review FROM events WHERE id=?", dup).Scan(&flagged)
	if flagged != 1 {
		t.Errorf("recheckDuplicatePair cleared a pair that still collides")
	}

	if w := publishAs(dup); w.Code != http.StatusConflict || errorCode(w) != publishDuplicate {
		t.Fatalf("publish with open duplicate review: %d %s", w.Code, w.Body.String())
	}
	if err := clearDuplicatePair(db, dup, f.listed); err != nil {
		t.Fatal(err)
	}
	if w := publishAs(dup); w.Code != http.StatusNoContent {
		t.Errorf("publish after resolving: %d %s", w.Code, w.Body.String())
	}

	// No match: no flag. A new venue: the venue check blocks publishing.
	other := suggestWithVenue(t, "Sommerball", EventLocationRequest{Location: "Neue Scheune", Town: "Erfurt", Latitude: fp(50.97), Longitude: fp(11.03)})
	db.QueryRow("SELECT needs_duplicate_review FROM events WHERE id=?", other).Scan(&flagged)
	if flagged != 0 {
		t.Errorf("suggestion without a match was flagged")
	}
	if w := publishAs(other); w.Code != http.StatusConflict || errorCode(w) != publishVenueUnchecked {
		t.Fatalf("publish with open venue check: %d %s", w.Code, w.Body.String())
	}
	if w := postVenueCheck(other, `{"keep":true}`, RoleAdmin); w.Code != http.StatusNoContent && w.Code != http.StatusOK {
		t.Fatalf("keep venue: %d %s", w.Code, w.Body.String())
	}
	if w := publishAs(other); w.Code != http.StatusNoContent {
		t.Errorf("publish after keeping the venue: %d %s", w.Code, w.Body.String())
	}
}
