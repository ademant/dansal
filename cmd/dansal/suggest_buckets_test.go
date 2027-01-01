package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestPlanSuggestBuckets(t *testing.T) {
	ev := func(id int, top int64, cell string) dupEvent { return dupEvent{ID: id, TopID: top, Cell: cell} }
	for _, tc := range []struct {
		name string
		open []dupEvent
		want suggestBuckets
	}{
		{"first suggestion", []dupEvent{ev(2, 10, "u0")}, suggestBuckets{Count: 1, NewVenue: true, InBucket: 1, New: 1}},
		{"same building (a room counts as its building)", []dupEvent{ev(1, 10, "a"), ev(2, 10, "a")}, suggestBuckets{Count: 1, InBucket: 2, New: 1}},
		{"other venue record in the same cell", []dupEvent{ev(1, 10, "a"), ev(2, 11, "a")}, suggestBuckets{Count: 1, InBucket: 2, New: 1}},
		{"other venue elsewhere", []dupEvent{ev(1, 10, "a"), ev(2, 11, "b")}, suggestBuckets{Count: 2, NewVenue: true, InBucket: 1, New: 1}},
		{"no venue: one shared bucket", []dupEvent{ev(1, 0, ""), ev(3, 10, ""), ev(2, 0, "")}, suggestBuckets{Count: 2, InBucket: 2, New: 1}},
		{"venue without coordinates is not in the empty cell", []dupEvent{ev(1, 10, ""), ev(2, 11, "")}, suggestBuckets{Count: 2, NewVenue: true, InBucket: 1, New: 1}},
		// #2383: several dates of one send share the venue.
		{"three new dates at a new venue", []dupEvent{ev(1, 11, "b"), ev(4, 10, "a"), ev(5, 10, "a"), ev(6, 10, "a")}, suggestBuckets{Count: 2, NewVenue: true, InBucket: 3, New: 3}},
		{"two new dates beside an open one", []dupEvent{ev(1, 10, "a"), ev(5, 10, "a"), ev(6, 10, "a")}, suggestBuckets{Count: 1, InBucket: 3, New: 2}},
		{"new one bridges two buckets", []dupEvent{ev(1, 10, "a"), ev(3, 11, "b"), ev(2, 10, "b")}, suggestBuckets{Count: 1, InBucket: 3, New: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// the new suggestions: the last one, or every id above 3
			newIDs := []int{tc.open[len(tc.open)-1].ID}
			if tc.want.New > 1 {
				newIDs = nil
				for _, e := range tc.open {
					if e.ID > 3 {
						newIDs = append(newIDs, e.ID)
					}
				}
			}
			if got := planSuggestBuckets(tc.open, newIDs...); got != tc.want {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestSuggestVenueBuckets drives suggestHandler through #2382's cases.
func TestSuggestVenueBuckets(t *testing.T) {
	old, oldCfg := db, config
	t.Cleanup(func() { db, config = old, oldCfg })
	conn, err := sql.Open("sqlite3", memDBDSN(""))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	db = conn
	if err := createTables(); err != nil {
		t.Fatal(err)
	}
	migrateDB()
	if instanceTimezone == nil {
		instanceTimezone, _ = time.LoadLocation("Europe/Berlin")
	}
	initSuggestRateLimiters(1000, 1000)
	config = &Config{SMTP: SMTPConfig{Host: "smtp.example.test"},
		Server: ServerConfig{MaxOpenTokensPerAddress: 5, MaxOpenSuggestionsPerVenue: 24}}
	fakeSendmail(t)

	day := 0
	post := func(email, venue string, lat float64) (*httptest.ResponseRecorder, SuggestResponse) {
		t.Helper()
		day++
		req := SuggestRequest{Title: fmt.Sprintf("Bal %d", day), Email: email,
			StartTime: time.Now().In(instanceTimezone).AddDate(0, 0, day).Format(time.RFC3339)}
		if venue != "" {
			lon := 10.0
			req.Location = EventLocationRequest{Location: venue, Town: "Town", Latitude: &lat, Longitude: &lon}
		}
		body, _ := json.Marshal(req)
		r := httptest.NewRequest(http.MethodPost, "/api/v1/events/suggest", bytes.NewReader(body))
		r.RemoteAddr = "203.0.113.9:1"
		rec := httptest.NewRecorder()
		suggestHandler(rec, r)
		var resp SuggestResponse
		json.Unmarshal(rec.Body.Bytes(), &resp)
		return rec, resp
	}
	errCode := func(rec *httptest.ResponseRecorder) string {
		var e struct {
			Code string `json:"error_code"`
		}
		json.Unmarshal(rec.Body.Bytes(), &e)
		return e.Code
	}
	count := func(q string, args ...any) int {
		var n int
		db.QueryRow(q, args...).Scan(&n)
		return n
	}

	// A year of monthly dates at one venue: one bucket.
	for i := range 12 {
		rec, resp := post("series@example.test", "Hall A", 50.0)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("date %d: %d %s", i+1, rec.Code, rec.Body.String())
		}
		if *resp.Remaining != 4 || *resp.VenueRemaining != 24-(i+1) {
			t.Fatalf("date %d: remaining %d venues, %d at the venue", i+1, *resp.Remaining, *resp.VenueRemaining)
		}
	}

	// Five venues are fine, the sixth is refused and leaves no venue behind.
	const a = "venues@example.test"
	for i := range 5 {
		if rec, resp := post(a, fmt.Sprintf("Venue %d", i), 40.0+float64(i)); rec.Code != http.StatusAccepted || *resp.Remaining != 4-i {
			t.Fatalf("venue %d: %d remaining=%v %s", i, rec.Code, resp.Remaining, rec.Body.String())
		}
	}
	locs := count("SELECT COUNT(*) FROM locations")
	rec, _ := post(a, "Venue 6", 30.0)
	if rec.Code != http.StatusTooManyRequests || errCode(rec) != errCodeSuggestTooManyVenues {
		t.Fatalf("6th venue: %d %s", rec.Code, rec.Body.String())
	}
	if n := count("SELECT COUNT(*) FROM locations"); n != locs {
		t.Errorf("refused suggestion left a venue behind: %d locations, want %d", n, locs)
	}
	if n := count("SELECT COUNT(*) FROM events WHERE title = ?", fmt.Sprintf("Bal %d", day)); n != 0 {
		t.Error("refused suggestion was stored")
	}
	// Further dates at one of the five, upper-case address, are fine.
	if rec, resp := post("VENUES@Example.test", "Venue 2", 42.0); rec.Code != http.StatusAccepted || *resp.Remaining != 0 || *resp.VenueRemaining != 22 {
		t.Fatalf("known venue, other case: %d %+v %s", rec.Code, resp, rec.Body.String())
	}
	// Another venue record a few metres away: the same bucket.
	if rec, _ := post(a, "Venue 2 (entrance)", 42.00001); rec.Code != http.StatusAccepted {
		t.Fatalf("same geohash cell: %d %s", rec.Code, rec.Body.String())
	}
	// Publishing all of one venue's suggestions frees its place.
	db.Exec("UPDATE events SET is_published = 1 WHERE location_id = (SELECT id FROM locations WHERE location = 'Venue 0')")
	if rec, resp := post(a, "Venue 6", 30.0); rec.Code != http.StatusAccepted || *resp.Remaining != 0 {
		t.Fatalf("after review: %d %+v %s", rec.Code, resp, rec.Body.String())
	}

	// No venue: all in one shared bucket.
	for i := range 7 {
		if rec, resp := post("novenue@example.test", "", 0); rec.Code != http.StatusAccepted || *resp.Remaining != 4 {
			t.Fatalf("no venue %d: %d %+v", i, rec.Code, resp)
		}
	}

	// The 25th open suggestion at one venue is refused.
	for i := 12; i < 24; i++ {
		if rec, _ := post("series@example.test", "Hall A", 50.0); rec.Code != http.StatusAccepted {
			t.Fatalf("date %d: %d", i+1, rec.Code)
		}
	}
	if rec, _ := post("series@example.test", "Hall A", 50.0); rec.Code != http.StatusTooManyRequests || errCode(rec) != errCodeSuggestVenueFull {
		t.Fatalf("25th at one venue: %d %s", rec.Code, rec.Body.String())
	}
}
