package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

// #2238: a fresh DB has no UNIQUE geohash index, only the plain lookup one,
// and two top-level venues in the same cell can both be stored.
func TestLocationGeohashIndexNotUnique(t *testing.T) {
	setupDedupTestDB(t)
	var n int
	db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_locations_geohash_toplevel'").Scan(&n)
	if n != 0 {
		t.Errorf("the UNIQUE geohash index still exists")
	}
	db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_locations_geohash'").Scan(&n)
	if n != 1 {
		t.Errorf("the plain geohash index is missing")
	}
	for _, name := range []string{"Hall A", "Hall B"} {
		if _, err := db.Exec("INSERT INTO locations (location, geohash) VALUES (?, 'u1hcvc8')", name); err != nil {
			t.Fatalf("second venue in the same cell: %v", err)
		}
	}
}

// An existing DB that still has the old UNIQUE index (fresh install before
// #2238) loses it on the next start; one whose CREATE had failed (dev/test/
// prod, duplicates present) gets the plain index.
func TestLocationGeohashIndexMigration(t *testing.T) {
	setupDedupTestDB(t)
	db.Exec("DROP INDEX IF EXISTS idx_locations_geohash")
	db.Exec(`CREATE UNIQUE INDEX idx_locations_geohash_toplevel ON locations(geohash) WHERE parent_id IS NULL AND geohash IS NOT NULL`)
	migrateDB()
	var n int
	db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name IN ('idx_locations_geohash_toplevel')").Scan(&n)
	if n != 0 {
		t.Errorf("old UNIQUE index not dropped")
	}
	db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_locations_geohash'").Scan(&n)
	if n != 1 {
		t.Errorf("plain index not created")
	}
}

// The location API keeps the friendly 409 (reason "geohash") but saves with
// allow_nearby; an OSM conflict says reason "osm".
func TestCheckGeohashAllowNearby(t *testing.T) {
	setupDedupTestDB(t)
	db.Exec(`INSERT INTO locations (location, geohash) VALUES ('Existing Hall', 'u0abcde')`)
	rec := httptest.NewRecorder()
	if checkGeohashAvailable(rec, "u0abcde", nil, "0", false) {
		t.Fatal("collision without allow_nearby passed")
	}
	var body struct {
		Reason string `json:"reason"`
	}
	json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != http.StatusConflict || body.Reason != "geohash" {
		t.Errorf("409 = %d reason %q, want 409 geohash", rec.Code, body.Reason)
	}
	if !checkGeohashAvailable(httptest.NewRecorder(), "u0abcde", nil, "0", true) {
		t.Errorf("allow_nearby did not override")
	}
	osm := int64(42)
	db.Exec(`INSERT INTO locations (location, osm_type, osm_id) VALUES ('OSM Hall', 'node', 42)`)
	rec = httptest.NewRecorder()
	if checkOsmIDAvailable(rec, "node", &osm, "0") {
		t.Fatal("osm collision passed")
	}
	json.Unmarshal(rec.Body.Bytes(), &body)
	if body.Reason != "osm" {
		t.Errorf("osm 409 reason %q", body.Reason)
	}
}

// Suggestions: a venue in an occupied cell is stored as new and the venue
// check (#2204) is open -- before #2238 a fresh install answered 400 with the
// raw UNIQUE constraint error.
func TestSuggestVenueSameGeohashCell(t *testing.T) {
	setupVenueCheckDB(t)
	res, err := db.Exec(`INSERT INTO locations (location, town, latitude, longitude, geohash) VALUES ('Salle des Fêtes', 'Testville', 47.0, 3.0, ?)`, geohashEncode(47.0, 3.0, 7))
	if err != nil {
		t.Fatal(err)
	}
	existing, _ := res.LastInsertId()
	lat := 47.00005 // a few metres: same geohash-7 cell
	if geohashEncode(lat, 3.0, 7) != geohashEncode(47.0, 3.0, 7) {
		t.Fatal("test coordinates are not in one cell")
	}
	ev := suggestWithVenue(t, "Bal next door", EventLocationRequest{Location: "Petite salle", Town: "Testville", Latitude: fp(lat), Longitude: fp(3.0)})
	vc := venueCheck(t, ev)
	if !vc.NewVenue || len(vc.Candidates) == 0 || int64(vc.Candidates[0].ID) != existing {
		t.Errorf("venue check: %+v, want new venue with the existing one first", vc)
	}
}

// Imports: a feed's new venue in an occupied cell is stored, and every event
// of the run at that venue gets the venue check; "use the existing venue"
// on one of them moves them all and clears every flag.
func TestImportVenueSameGeohashCell(t *testing.T) {
	setupVenueCheckDB(t)
	db.Exec(`INSERT INTO fetch_sources (id, url, type, tags) VALUES (9, 'https://folk.example/cal.ics', 'ical', '[]')`)
	res, _ := db.Exec(`INSERT INTO locations (location, town, latitude, longitude, geohash) VALUES ('Kulturhaus', 'Bremen', 53.0, 8.8, ?)`, geohashEncode(53.0, 8.8, 7))
	existing64, _ := res.LastInsertId()
	existing := int(existing64)

	start := time.Now().Add(48 * time.Hour).Truncate(time.Hour)
	var all, evs []Event
	for i := range 2 {
		var counts ImportCounts
		r := *apTestEvent(fmt.Sprintf("Bal %d", i), start.Add(time.Duration(i)*24*time.Hour))
		r.Location = EventLocationRequest{Location: "KuHa Saal", Town: "Bremen", Latitude: fp(53.00002), Longitude: fp(8.8)}
		r.UID, r.FetchSourceID = fmt.Sprintf("uid-%d", i), 9
		got, err := importSingleEvent(db, r, nil, "", &counts, &all)
		if err != nil || len(got) != 1 {
			t.Fatalf("import %d: %v %v", i, got, err)
		}
		evs = append(evs, got...)
	}
	var loc0, loc1 int
	var flag0, flag1 sql.NullInt64
	db.QueryRow("SELECT location_id, suggested_location_id FROM events WHERE id=?", evs[0].ID).Scan(&loc0, &flag0)
	db.QueryRow("SELECT location_id, suggested_location_id FROM events WHERE id=?", evs[1].ID).Scan(&loc1, &flag1)
	if loc0 == existing || loc0 != loc1 {
		t.Fatalf("locations %d/%d, want one new venue (existing %d)", loc0, loc1, existing)
	}
	// The second import finds the venue by name, but its check is still
	// open, so it is flagged too.
	if !flag0.Valid || int(flag0.Int64) != loc0 || !flag1.Valid || int(flag1.Int64) != loc0 {
		t.Errorf("flags %v/%v, want both %d", flag0, flag1, loc0)
	}
	if !venueCheck(t, evs[0].ID).NewVenue {
		t.Errorf("venue check closed although the other event at the venue is only the same feed's")
	}
	if !venueCheck(t, evs[1].ID).NewVenue {
		t.Errorf("second flagged event: venue check closed")
	}

	w := postVenueCheck(evs[0].ID, `{"use_location_id":`+strconv.Itoa(existing)+`}`, RoleAdmin)
	if w.Code != http.StatusOK {
		t.Fatalf("use: %d %s", w.Code, w.Body.String())
	}
	for _, ev := range evs {
		var loc int
		var flag sql.NullInt64
		db.QueryRow("SELECT location_id, suggested_location_id FROM events WHERE id=?", ev.ID).Scan(&loc, &flag)
		if loc != existing || flag.Valid {
			t.Errorf("event %d after use: location %d flag %v, want %d NULL", ev.ID, loc, flag, existing)
		}
	}
}

// A feed venue in an empty cell is not flagged.
func TestImportVenueFreeCellNotFlagged(t *testing.T) {
	setupVenueCheckDB(t)
	db.Exec(`INSERT INTO fetch_sources (id, url, type, tags) VALUES (9, 'https://folk.example/cal.ics', 'ical', '[]')`)
	db.Exec(`INSERT INTO locations (location, town, latitude, longitude, geohash) VALUES ('Kulturhaus', 'Bremen', 53.0, 8.8, ?)`, geohashEncode(53.0, 8.8, 7))
	var counts ImportCounts
	var all []Event
	r := *apTestEvent("Bal far", time.Now().Add(48*time.Hour).Truncate(time.Hour))
	r.Location = EventLocationRequest{Location: "Other Hall", Town: "Bremen", Latitude: fp(53.1), Longitude: fp(8.9)}
	r.UID, r.FetchSourceID = "uid-far", 9
	got, err := importSingleEvent(db, r, nil, "", &counts, &all)
	if err != nil || len(got) != 1 {
		t.Fatal(err)
	}
	var flag sql.NullInt64
	db.QueryRow("SELECT suggested_location_id FROM events WHERE id=?", got[0].ID).Scan(&flag)
	if flag.Valid {
		t.Errorf("event at a venue in a free cell flagged")
	}
}
