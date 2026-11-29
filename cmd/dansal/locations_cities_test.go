package main

import (
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ademant/dansal/internal/logging/logtest"
)

// TestGetCitiesIncludeInactive covers #1506: a town whose only location has
// no upcoming published event is omitted by default (the /cities directory
// and sitemap should not advertise it), but included — with event_count=0 —
// when ?include_inactive=true, which /city/{slug} uses to resolve towns with
// only past events instead of 404ing.
func TestGetCitiesIncludeInactive(t *testing.T) {
	setupDedupTestDB(t)

	locID := insertTestLocation(t, 50.73, 7.10)
	if _, err := db.Exec(`UPDATE locations SET town = 'Erding' WHERE id = ?`, locID); err != nil {
		t.Fatalf("set town: %v", err)
	}

	past := time.Now().Add(-48 * time.Hour).Unix()
	if _, _, _, err := insertEvent(db, EventInput{
		Title: "Past Ball", StartTime: past, EndTime: past + 3600,
		IsPublished: true, LocationID: int64(locID),
	}); err != nil {
		t.Fatalf("insert past event: %v", err)
	}
	db.Exec("UPDATE events SET email_verified = 1")

	// Default: town with no upcoming event is omitted.
	req := httptest.NewRequest("GET", "/api/v1/locations/cities", nil)
	w := httptest.NewRecorder()
	getCities(w, req)
	if w.Code != 200 {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	var cities []CityInfo
	if err := json.Unmarshal(w.Body.Bytes(), &cities); err != nil {
		t.Fatalf("decode: %v, body=%s", err, w.Body.String())
	}
	for _, c := range cities {
		if c.Town == "Erding" {
			t.Fatalf("Erding present without include_inactive: %+v", c)
		}
	}

	// include_inactive=true: town is present with event_count=0.
	req = httptest.NewRequest("GET", "/api/v1/locations/cities?include_inactive=true", nil)
	w = httptest.NewRecorder()
	getCities(w, req)
	if w.Code != 200 {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	cities = nil
	if err := json.Unmarshal(w.Body.Bytes(), &cities); err != nil {
		t.Fatalf("decode: %v, body=%s", err, w.Body.String())
	}
	var found *CityInfo
	for i := range cities {
		if cities[i].Town == "Erding" {
			found = &cities[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("Erding missing with include_inactive=true")
	}
	if found.EventCount != 0 {
		t.Errorf("EventCount = %d, want 0 (past event doesn't count as upcoming)", found.EventCount)
	}
}

// TestGetCitiesNextEventQueryFailureIsLogged covers #1918: when the
// next-event enrichment query fails, the cities still come back (without
// next-event data) and the failure is logged instead of silently dropped.
func TestGetCitiesNextEventQueryFailureIsLogged(t *testing.T) {
	setupDedupTestDB(t)

	locID := insertTestLocation(t, 50.73, 7.10)
	if _, err := db.Exec(`UPDATE locations SET town = 'Erding' WHERE id = ?`, locID); err != nil {
		t.Fatalf("set town: %v", err)
	}
	start := time.Now().Add(48 * time.Hour).Unix()
	evID, _, _, err := insertEvent(db, EventInput{
		Title: "Upcoming Ball", StartTime: start, EndTime: start + 3600,
		IsPublished: true, LocationID: int64(locID),
	})
	if err != nil {
		t.Fatalf("insert event: %v", err)
	}
	db.Exec("UPDATE events SET email_verified = 1")

	get := func() []CityInfo {
		t.Helper()
		w := httptest.NewRecorder()
		getCities(w, httptest.NewRequest("GET", "/api/v1/locations/cities", nil))
		if w.Code != 200 {
			t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
		}
		var cities []CityInfo
		if err := json.Unmarshal(w.Body.Bytes(), &cities); err != nil {
			t.Fatalf("decode: %v, body=%s", err, w.Body.String())
		}
		return cities
	}
	erding := func(cities []CityInfo) *CityInfo {
		for i := range cities {
			if cities[i].Town == "Erding" {
				return &cities[i]
			}
		}
		t.Fatalf("Erding missing: %+v", cities)
		return nil
	}

	// Happy path: the next-event tile data is filled.
	if c := erding(get()); c.NextEventID != evID || c.NextEventTitle != "Upcoming Ball" || c.NextEventStart == "" {
		t.Fatalf("next event = %d %q %q, want %d \"Upcoming Ball\"", c.NextEventID, c.NextEventTitle, c.NextEventStart, evID)
	}

	// Only the next-event query reads events.title; renaming it breaks that
	// query and nothing else in getCities.
	if _, err := db.Exec(`ALTER TABLE events RENAME COLUMN title TO title_renamed`); err != nil {
		t.Fatalf("rename column: %v", err)
	}
	rec := logtest.Capture(t)
	c := erding(get())
	if c.NextEventID != 0 || c.NextEventTitle != "" {
		t.Errorf("next event should be empty after the query failed: %+v", c)
	}
	logged := rec.Containing("getCities next-event query")
	if len(logged) != 1 || logged[0].Level != slog.LevelError {
		t.Fatalf("want 1 Error line for the failed query, got %+v", rec.Records())
	}
}
