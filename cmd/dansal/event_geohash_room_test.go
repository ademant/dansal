package main

import (
	"database/sql"
	"strconv"
	"testing"
)

func eventGeohash(t *testing.T, id int) string {
	t.Helper()
	var gh sql.NullString
	if err := db.QueryRow("SELECT location_geohash FROM events WHERE id=?", id).Scan(&gh); err != nil {
		t.Fatalf("read geohash: %v", err)
	}
	return gh.String
}

// TestEventGeohashInheritsRoomCoordinates covers #2187: an event in a room
// without coordinates of its own gets the building's geohash, it follows the
// building when its coordinates change, and the v68 backfill repairs events
// that were stored before the fix.
func TestEventGeohashInheritsRoomCoordinates(t *testing.T) {
	setupDedupTestDB(t)
	res, err := db.Exec(`INSERT INTO locations (location, latitude, longitude) VALUES ('Haus', 50.73, 7.10)`)
	if err != nil {
		t.Fatal(err)
	}
	building, _ := res.LastInsertId()
	res, err = db.Exec(`INSERT INTO locations (location, parent_id) VALUES ('Saal', ?)`, building)
	if err != nil {
		t.Fatal(err)
	}
	room, _ := res.LastInsertId()
	ev, _, _, err := insertEvent(db, EventInput{
		Title: "Ball", StartTime: 2000000000, EndTime: 2000003600, IsPublished: true, LocationID: room,
	})
	if err != nil {
		t.Fatal(err)
	}

	if got, want := eventGeohash(t, ev), geohashEncode(50.73, 7.10, 7); got != want {
		t.Fatalf("on insert: geohash = %q, want the building's %q", got, want)
	}

	// The building moves (location edit path): the room's event follows.
	lat, lon := 48.86, 2.35
	if err := writeLocationFields(db, strconv.FormatInt(building, 10), locationUpdateFields{Location: "Haus", Latitude: &lat, Longitude: &lon}, changeActor{Name: "test"}); err != nil {
		t.Fatalf("writeLocationFields: %v", err)
	}
	if got, want := eventGeohash(t, ev), geohashEncode(lat, lon, 7); got != want {
		t.Errorf("after building moved: geohash = %q, want %q", got, want)
	}

	// Coordinates removed: no stale geohash.
	if err := writeLocationFields(db, strconv.FormatInt(building, 10), locationUpdateFields{Location: "Haus"}, changeActor{Name: "test"}); err != nil {
		t.Fatalf("writeLocationFields: %v", err)
	}
	if got := eventGeohash(t, ev); got != "" {
		t.Errorf("without coordinates: geohash = %q, want empty", got)
	}

	// Backfill: a value stored before the fix (empty for a room event) is repaired.
	db.Exec("UPDATE locations SET latitude=50.73, longitude=7.10 WHERE id=?", building)
	db.Exec("UPDATE events SET location_geohash=NULL WHERE id=?", ev)
	if err := backfillEventLocationGeohash(db); err != nil {
		t.Fatal(err)
	}
	if got, want := eventGeohash(t, ev), geohashEncode(50.73, 7.10, 7); got != want {
		t.Errorf("after backfill: geohash = %q, want %q", got, want)
	}
}
