package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// seedRoomEvents makes a building with two rooms, events in both rooms and
// one at a standalone venue; it returns the building's id.
func seedRoomEvents(t *testing.T, perRoom int) int {
	t.Helper()
	res, err := db.Exec(`INSERT INTO locations (location, short_name, address, zipcode, town, latitude, longitude, parking)
		VALUES ('Kulturhaus', 'KH', 'Hauptstr. 1', '04680', 'Colditz', 51.13, 12.80, 'free')`)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := res.LastInsertId()
	var rooms []int64
	for _, name := range []string{"Saal", "Studio"} {
		res, err := db.Exec(`INSERT INTO locations (location, parent_id) VALUES (?, ?)`, name, b)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		rooms = append(rooms, id)
	}
	res, err = db.Exec(`INSERT INTO locations (location, town, latitude, longitude) VALUES ('Scheune', 'Grimma', 51.2, 12.7)`)
	if err != nil {
		t.Fatal(err)
	}
	solo, _ := res.LastInsertId()
	start := int64(2000000000)
	for i := 0; i < perRoom; i++ {
		for _, loc := range append(rooms, solo) {
			start += 86400 // a day apart, own titles: no dedup merge
			if _, _, _, err := insertEvent(db, EventInput{Title: fmt.Sprintf("Ball %d", start), StartTime: start, EndTime: start + 3600, IsPublished: true, LocationID: loc}); err != nil {
				t.Fatal(err)
			}
		}
	}
	return int(b)
}

// An event in a room shows its building's address, coordinates, parking and
// name in list responses (#687), now resolved after the scan (#2295).
func TestEventListResolvesRoomBuilding(t *testing.T) {
	setupDedupTestDB(t)
	seedRoomEvents(t, 2)
	w := httptest.NewRecorder()
	getEvents(w, httptest.NewRequest("GET", "/api/v1/events?limit=100", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	var events []Event
	if err := json.Unmarshal(w.Body.Bytes(), &events); err != nil {
		t.Fatal(err)
	}
	rooms := 0
	for _, e := range events {
		l := e.Location
		if l == nil {
			t.Fatalf("event %d has no location", e.ID)
		}
		if l.ParentID == nil {
			if l.ParentName != "" {
				t.Errorf("standalone venue %q got parent name %q", l.Location, l.ParentName)
			}
			continue
		}
		rooms++
		if l.ParentName != "Kulturhaus" || l.ParentShortName != "KH" || l.Address != "Hauptstr. 1" || l.Zipcode != "04680" ||
			l.Town != "Colditz" || l.Parking != "free" || l.Latitude == nil || *l.Latitude != 51.13 || l.Geohash == "" {
			t.Errorf("room %q not resolved: %+v", l.Location, *l)
		}
	}
	if rooms != 4 {
		t.Errorf("room events = %d, want 4", rooms)
	}
}

// #2295: list handlers held one pooled connection in their rows loop and
// asked for a second per room event; parallel requests used up the pool and
// waited for each other forever. With a pool of 2, many parallel list and
// iCal requests must all finish.
func TestEventListNoPoolDeadlock(t *testing.T) {
	setupDedupTestDB(t)
	seedRoomEvents(t, 10)
	db.SetMaxOpenConns(2)
	defer db.SetMaxOpenConns(0)

	done := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			w := httptest.NewRecorder()
			if i%2 == 0 {
				getEvents(w, httptest.NewRequest("GET", "/api/v1/events?limit=100", nil))
			} else {
				getEventsICS(w, httptest.NewRequest("GET", "/api/v1/events.ics", nil))
			}
			if w.Code != http.StatusOK {
				t.Errorf("request %d: status %d", i, w.Code)
			}
		}(i)
	}
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("parallel event lists did not finish: connection pool deadlock")
	}
}
