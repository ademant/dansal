package main

import (
	"strconv"
	"testing"
	"time"
)

// #2431: past federated events and expired reverse lookups go; upcoming,
// recently ended and unparseable rows stay.
func TestWebDBRetentionSweeps(t *testing.T) {
	db := initDB(":memory:")
	db.SetMaxOpenConns(1) // one :memory: database for the whole test
	now := time.Date(2027, 6, 1, 12, 0, 0, 0, time.UTC)
	rows := []struct {
		ap, start, end string
		keep           bool
	}{
		{"old-end", "2027-01-01T20:00:00+01:00", "2027-01-01T23:00:00+01:00", false},
		{"old-start-only", "2027-02-01T20:00:00Z", "", false},
		{"recent", "2027-04-01T20:00:00Z", "2027-04-01T23:00:00Z", true},
		{"upcoming", "2027-07-01T20:00:00+02:00", "", true},
		{"unparseable", "soon", "", true},
	}
	for _, r := range rows {
		if _, err := db.Exec(`INSERT INTO federated_events (ap_id, actor_id, start_time, end_time, received_at) VALUES (?, 'a', ?, ?, 0)`,
			r.ap, r.start, r.end); err != nil {
			t.Fatal(err)
		}
	}
	sweepFederatedEvents(db, now)
	for _, r := range rows {
		var n int
		db.QueryRow("SELECT COUNT(*) FROM federated_events WHERE ap_id=?", r.ap).Scan(&n)
		if (n == 1) != r.keep {
			t.Errorf("%s: kept=%v, want %v", r.ap, n == 1, r.keep)
		}
	}

	fresh := now.Add(-geocodeReverseCacheTTL + time.Hour).Unix()
	stale := now.Add(-geocodeReverseCacheTTL - time.Hour).Unix()
	db.Exec("INSERT INTO geocode_reverse_cache(lat_key, lon_key, lang, body, fetched_at) VALUES ('1','1','de','{}',?), ('2','2','de','{}',?)", fresh, stale)
	sweepReverseGeocodeCache(db, now)
	var left []string
	r, _ := db.Query("SELECT lat_key FROM geocode_reverse_cache")
	for r.Next() {
		var k string
		r.Scan(&k)
		left = append(left, k)
	}
	r.Close()
	if len(left) != 1 || left[0] != "1" {
		t.Fatalf("reverse cache left %v, want [1]", left)
	}
}

// #2429: VACUUM once a month, recorded so a restart doesn't repeat it.
func TestMaintainWebDBVacuumMonthly(t *testing.T) {
	db := initDB(":memory:")
	db.SetMaxOpenConns(1)
	now := time.Date(2027, 6, 1, 12, 0, 0, 0, time.UTC)
	maintainWebDB(db, now)
	if got := getSiteSetting(db, webDBVacuumKey); got != strconv.FormatInt(now.Unix(), 10) {
		t.Fatalf("first run: vacuumed_at %q", got)
	}
	maintainWebDB(db, now.Add(24*time.Hour)) // too soon: unchanged
	if got := getSiteSetting(db, webDBVacuumKey); got != strconv.FormatInt(now.Unix(), 10) {
		t.Fatalf("second run vacuumed again: %q", got)
	}
	later := now.Add(webDBVacuumEvery + time.Hour)
	maintainWebDB(db, later)
	if got := getSiteSetting(db, webDBVacuumKey); got != strconv.FormatInt(later.Unix(), 10) {
		t.Fatalf("a month later: %q", got)
	}
}
