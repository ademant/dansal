package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Review inbox counts (#2369): each queue counts what its ?review_queue=
// list shows; admin-only queues are 0 for a user; waiting bookings list
// upcoming events with confirmed bookings.
func TestReviewQueueCountsAndWaitingBookings(t *testing.T) {
	bookingTestDB(t)
	now := time.Now()
	future, past := now.Add(48*time.Hour).Unix(), now.Add(-48*time.Hour).Unix()
	ins := func(q string, args ...any) int64 {
		t.Helper()
		res, err := db.Exec(q, args...)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	ins(`INSERT INTO events (title, start_time, end_time, is_published, suggester_email, email_verified) VALUES ('S1', ?, ?, 0, 'a@x.org', 1)`, past, past)
	ins(`INSERT INTO events (title, start_time, end_time, is_published, suggester_email, email_verified) VALUES ('S2', ?, ?, 0, 'b@x.org', 0)`, future, future)
	ins(`INSERT INTO events (title, start_time, end_time, is_published) VALUES ('Draft', ?, ?, 0)`, future, future)
	ins(`INSERT INTO events (title, start_time, end_time, is_published) VALUES ('NoVenue', ?, ?, 1)`, future, future)
	ins(`INSERT INTO events (title, start_time, end_time, is_published, attendance_mode) VALUES ('Online', ?, ?, 1, 'online')`, future, future)
	ev := ins(`INSERT INTO events (title, start_time, end_time, is_published, location_id) VALUES ('Bal', ?, ?, 1, NULL)`, future, future)
	seedBooking(t, int(ev), "confirmed", "qr1")
	seedBooking(t, int(ev), "approved", "qr2")
	ins(`INSERT INTO pending_fetch_suggestions (token, email, feed_url, feed_type) VALUES ('t', 'c@x.org', 'https://f.example/ics', 'ical')`)

	c := reviewQueueCounts(1, true)
	for k, want := range map[string]int{"suggestions": 1, "suggestions_unverified": 1, "no_location": 2, "bookings_waiting": 1, "fetch_suggestions": 1, "import_review": 0, "remote_images": 0} {
		if c[k] != want {
			t.Errorf("admin %s = %d, want %d", k, c[k], want)
		}
	}
	if u := reviewQueueCounts(1, false); u["fetch_suggestions"] != 0 || u["suggestions"] != 0 {
		t.Errorf("user without org sees %v", u)
	}

	rec := httptest.NewRecorder()
	listWaitingBookings(rec, withCallerRole(httptest.NewRequest(http.MethodGet, "/api/v1/bookings/waiting", nil), RoleAdmin))
	var rows []WaitingBookings
	if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil || len(rows) != 1 || rows[0].EventID != int(ev) || rows[0].Count != 1 {
		t.Errorf("waiting = %s (%v)", rec.Body.String(), err)
	}
	rec = httptest.NewRecorder()
	dashboardAttentionHandler(rec, withCallerRole(httptest.NewRequest(http.MethodGet, "/api/v1/dashboard/attention", nil), RoleAdmin))
	if !strings.Contains(rec.Body.String(), `"suggestions_unverified":1`) || !strings.Contains(rec.Body.String(), `"pending_registrations":0`) {
		t.Errorf("attention = %s", rec.Body.String())
	}
}
