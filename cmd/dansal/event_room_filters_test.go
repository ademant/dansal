package main

import (
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// roomFilterFixture inserts two buildings, each with a room that has no
// coordinates, country or town of its own, and one published event in each
// room: "Near" in Bonn (DE, 50.73/7.10), "Far" in Paris (FR, 48.86/2.35).
// It returns the two event ids.
func roomFilterFixture(t *testing.T) (near, far int) {
	t.Helper()
	room := func(name, town, cc string, lat, lon float64) int64 {
		res, err := db.Exec(`INSERT INTO locations (location, town, country_code, latitude, longitude) VALUES (?, ?, ?, ?, ?)`,
			name, town, cc, lat, lon)
		if err != nil {
			t.Fatalf("insert building: %v", err)
		}
		bID, _ := res.LastInsertId()
		res, err = db.Exec(`INSERT INTO locations (location, parent_id) VALUES (?, ?)`, "Saal "+name, bID)
		if err != nil {
			t.Fatalf("insert room: %v", err)
		}
		rID, _ := res.LastInsertId()
		return rID
	}
	const start = 2000000000
	ev := func(title string, loc int64, offset int64) int {
		id, _, _, err := insertEvent(db, EventInput{
			Title: title, StartTime: start + offset, EndTime: start + offset + 3600,
			IsPublished: true, LocationID: loc,
		})
		if err != nil {
			t.Fatalf("insert event %s: %v", title, err)
		}
		return id
	}
	near = ev("Near", room("Haus Bonn", "Bonn", "DE", 50.73, 7.10), 0)
	far = ev("Far", room("Maison Paris", "Paris", "FR", 48.86, 2.35), 24*3600)
	db.Exec("UPDATE events SET email_verified = 1")
	return near, far
}

// TestEventListFiltersInheritRoomLocation covers #2175: the list filters
// compared the room's own (empty) coordinates/country, so every event held in
// a room was dropped, and X-Total-Count must count the same events.
func TestEventListFiltersInheritRoomLocation(t *testing.T) {
	setupDedupTestDB(t)
	near, far := roomFilterFixture(t)

	cases := []struct {
		name, query string
		want        []int
	}{
		{"radius inside", "lat=50.73&lon=7.10&radius_km=50", []int{near}},
		{"radius outside", "lat=40.0&lon=-3.7&radius_km=50", nil},
		{"bbox", "bbox=6.5,50.3,7.5,51.0", []int{near}},
		{"geohash", "geohash=" + geohashEncode(50.73, 7.10, 4), []int{near}},
		{"country DE", "country=DE", []int{near}},
		{"country FR", "country=FR", []int{far}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			getEvents(w, httptest.NewRequest("GET", "/api/v1/events?"+c.query, nil))
			if w.Code != 200 {
				t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
			}
			var events []Event
			if err := json.Unmarshal(w.Body.Bytes(), &events); err != nil {
				t.Fatalf("decode: %v, body=%s", err, w.Body.String())
			}
			var got []int
			for _, e := range events {
				got = append(got, e.ID)
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("events = %v, want %v", got, c.want)
			}
			// The radius count comes before the haversine post-filter, so it
			// can only be checked where the bounding box equals the result.
			if c.name != "radius inside" && c.name != "radius outside" {
				if tc := w.Header().Get("X-Total-Count"); tc != strconv.Itoa(len(c.want)) {
					t.Errorf("X-Total-Count = %q, want %d", tc, len(c.want))
				}
			}
		})
	}
}

// TestTownICSIncludesRoomEvents covers #2175 for the town feed: a room's
// events belong to the building's town.
func TestTownICSIncludesRoomEvents(t *testing.T) {
	setupDedupTestDB(t)
	roomFilterFixture(t)

	req := httptest.NewRequest("GET", "/api/v1/events/town/Bonn.ics", nil)
	req.SetPathValue("town", "Bonn")
	w := httptest.NewRecorder()
	getEventsByTownICS(w, req)
	if w.Code != 200 {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, "SUMMARY:Near") {
		t.Errorf("town feed lacks the room event; body=%s", body)
	}
	if strings.Contains(body, "SUMMARY:Far") {
		t.Errorf("town feed has the Paris event")
	}
}

// TestNearbyCountsIncludeRoomEvents covers #2175 for the nearby counts.
func TestNearbyCountsIncludeRoomEvents(t *testing.T) {
	setupDedupTestDB(t)
	roomFilterFixture(t)

	w := httptest.NewRecorder()
	getEventsNearbyCounts(w, httptest.NewRequest("GET", "/api/v1/events/nearby-counts?lat=50.73&lon=7.10&from=2033-05-18&to=2033-05-21", nil))
	if w.Code != 200 {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	var got nearbyCountsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v, body=%s", err, w.Body.String())
	}
	// Paris is ~400 km away: only in the 500 km count.
	if got.Counts["10"] != 1 || got.Counts["200"] != 1 || got.Counts["500"] != 2 {
		t.Errorf("counts = %+v, want 10/200 km = 1 (the Bonn room), 500 km = 2", got.Counts)
	}
}
