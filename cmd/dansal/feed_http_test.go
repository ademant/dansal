package main

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ademant/dansal/internal/logging/logtest"
)

func noRetryPause(t *testing.T) {
	t.Helper()
	old := transientRetryPause
	transientRetryPause = 0
	t.Cleanup(func() { transientRetryPause = old })
}

// #2395: one retry for 502/503/504 and timeouts, none for 4xx.
func TestGetWithRetryTransient(t *testing.T) {
	noRetryPause(t)
	for _, c := range []struct {
		name      string
		first     int
		wantCalls int32
		wantCode  int
	}{
		{"503 then ok", http.StatusServiceUnavailable, 2, 200},
		{"504 then ok", http.StatusGatewayTimeout, 2, 200},
		{"404 is not retried", http.StatusNotFound, 1, 404},
		{"500 is not retried", http.StatusInternalServerError, 1, 500},
	} {
		t.Run(c.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					w.WriteHeader(c.first)
					return
				}
				w.Write([]byte("ok"))
			}))
			defer srv.Close()
			resp, err := getWithRetry(context.Background(), srv.Client(), srv.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if calls.Load() != c.wantCalls || resp.StatusCode != c.wantCode {
				t.Fatalf("calls %d status %d, want %d / %d", calls.Load(), resp.StatusCode, c.wantCalls, c.wantCode)
			}
		})
	}

	t.Run("timeout then ok", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				time.Sleep(300 * time.Millisecond)
			}
			w.Write([]byte("ok"))
		}))
		defer srv.Close()
		client := &http.Client{Timeout: 100 * time.Millisecond}
		resp, err := getWithRetry(context.Background(), client, srv.URL, nil)
		if err != nil {
			t.Fatalf("after one timeout: %v", err)
		}
		resp.Body.Close()
		if calls.Load() != 2 {
			t.Fatalf("calls %d", calls.Load())
		}
	})
}

const feedHTTPICS = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VEVENT\r\nUID:cond-1\r\nDTSTART:%s\r\nDTEND:%s\r\nSUMMARY:Bal\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

func feedHTTPSource(t *testing.T, url, typ string) FetchSource {
	t.Helper()
	if _, err := db.Exec("INSERT INTO fetch_sources (id, url, type, tags) VALUES (1, ?, ?, '[]')", url, typ); err != nil {
		t.Fatal(err)
	}
	src, err := scanFetchSource(db.QueryRow("SELECT " + fetchSourceCols + " FROM fetch_sources WHERE id = 1"))
	if err != nil {
		t.Fatal(err)
	}
	return src
}

// #2395: ETag sent back; 304 = ok, nothing marked missing, count kept.
func TestConditionalFetch(t *testing.T) {
	setupDedupTestDB(t)
	withUnsafeTestClient(t)
	resetRobotsCacheForTest(t)
	start := time.Now().Add(10 * 24 * time.Hour).UTC()
	ics := fmt.Sprintf(feedHTTPICS, start.Format("20060102T150405Z"), start.Add(3*time.Hour).Format("20060102T150405Z"))
	var sawIfNoneMatch atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			http.NotFound(w, r)
			return
		}
		sawIfNoneMatch.Store(r.Header.Get("If-None-Match"))
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		w.Write([]byte(ics))
	}))
	defer srv.Close()
	src := feedHTTPSource(t, srv.URL+"/cal.ics", "ical")

	evs, _, err := importFromSource(context.Background(), src)
	if err != nil || len(evs) != 1 {
		t.Fatalf("first run: %d events, %v", len(evs), err)
	}
	recordFetchResult(src, len(evs), nil)
	var etag string
	var count int
	db.QueryRow("SELECT http_etag, last_event_count FROM fetch_sources WHERE id = 1").Scan(&etag, &count)
	if etag != `"v1"` || count != 1 {
		t.Fatalf("etag %q count %d", etag, count)
	}

	evs, _, err = importFromSource(context.Background(), src)
	if err != nil || len(evs) != 0 {
		t.Fatalf("304 run: %d events, %v", len(evs), err)
	}
	if sawIfNoneMatch.Load() != `"v1"` {
		t.Fatal("If-None-Match not sent")
	}
	recordFetchResult(src, 0, nil)
	var result string
	var failures int
	var missing sql.NullInt64
	db.QueryRow("SELECT last_result, consecutive_failures, last_event_count FROM fetch_sources WHERE id = 1").Scan(&result, &failures, &count)
	db.QueryRow("SELECT source_missing_since FROM events WHERE uid = 'cond-1'").Scan(&missing)
	if result != "not modified (HTTP 304)" || failures != 0 || count != 1 || missing.Valid {
		t.Fatalf("after 304: result %q failures %d count %d missing %v", result, failures, count, missing)
	}
}

// #2395: validators of a run whose import failed are not kept.
func TestConditionalFetchFailedRunKeepsNoValidator(t *testing.T) {
	setupDedupTestDB(t)
	withUnsafeTestClient(t)
	resetRobotsCacheForTest(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"bad"`)
		w.Write([]byte("not a calendar"))
	}))
	defer srv.Close()
	src := feedHTTPSource(t, srv.URL+"/cal.ics", "ical")
	if _, _, err := importFromSource(context.Background(), src); err == nil {
		t.Fatal("garbage imported")
	}
	var etag string
	db.QueryRow("SELECT http_etag FROM fetch_sources WHERE id = 1").Scan(&etag)
	if etag != "" {
		t.Fatalf("etag %q stored after a failed run", etag)
	}
}

// #2395: a TEC HTTP error is an error; TEC's past-the-last-page 404 ends the list.
func TestTECHTTPErrors(t *testing.T) {
	setupDedupTestDB(t)
	withUnsafeTestClient(t)
	resetRobotsCacheForTest(t)
	noRetryPause(t)
	start := time.Now().Add(10 * 24 * time.Hour).UTC().Format("2006-01-02 15:04:05")
	mode := "noroute"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		page := r.URL.Query().Get("page")
		switch {
		case mode == "noroute":
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"code":"rest_no_route","message":"No route was found matching the URL and request method.","data":{"status":404}}`))
		case page == "1":
			fmt.Fprintf(w, `{"events":[{"id":1,"title":"Bal","start_date":%q,"timezone":"UTC"}],"total_pages":3}`, start)
		default:
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"code":"event-archive-page-not-found","message":"The requested event archive page does not exist","data":{"status":404}}`))
		}
	}))
	defer srv.Close()
	src := feedHTTPSource(t, srv.URL+"/wp-json/tribe/events/v1/events", "json")

	_, _, err := importFromTECJSON(context.Background(), src)
	if err == nil || !strings.Contains(err.Error(), "remote returned 404 (rest_no_route)") {
		t.Fatalf("rest_no_route: %v", err)
	}
	recordFetchResult(src, 0, err)
	var failures int
	db.QueryRow("SELECT consecutive_failures FROM fetch_sources WHERE id = 1").Scan(&failures)
	if failures != 1 {
		t.Fatalf("failures %d", failures)
	}

	mode = "pages"
	evs, _, err := importFromTECJSON(context.Background(), src)
	if err != nil || len(evs) != 1 {
		t.Fatalf("end of pages: %d events, %v", len(evs), err)
	}
}

// #2395: fetch-all respects the interval; a manual run doesn't.
func TestFetchAllInterval(t *testing.T) {
	setupDedupTestDB(t)
	withUnsafeTestClient(t)
	resetRobotsCacheForTest(t)
	start := time.Now().Add(10 * 24 * time.Hour).UTC()
	ics := fmt.Sprintf(feedHTTPICS, start.Format("20060102T150405Z"), start.Add(3*time.Hour).Format("20060102T150405Z"))
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		w.Write([]byte(ics))
	}))
	defer srv.Close()
	src := feedHTTPSource(t, srv.URL+"/cal.ics", "ical")
	db.Exec("UPDATE fetch_sources SET fetch_interval_hours = 24, last_fetched_at = ? WHERE id = 1", time.Now().Add(-2*time.Hour).Unix())

	adminFetchAll()
	if hits.Load() != 0 {
		t.Fatal("fetched before the interval passed")
	}
	if _, _, err := importFromSource(context.Background(), src); err != nil || hits.Load() != 1 {
		t.Fatalf("manual run: %v, hits %d", err, hits.Load())
	}
	db.Exec("UPDATE fetch_sources SET last_fetched_at = ? WHERE id = 1", time.Now().Add(-24*time.Hour).Unix())
	adminFetchAll()
	if hits.Load() != 2 {
		t.Fatalf("not fetched once due: hits %d", hits.Load())
	}
}

func TestFetchIntervalDue(t *testing.T) {
	now := int64(1_000_000)
	for _, c := range []struct {
		h    int
		last int64
		want bool
	}{
		{1, now - 60, true}, {0, now, true}, {24, 0, true},
		{24, now - 3600, false}, {24, now - 24*3600, true},
		{24, now - 24*3600 + 5*60, true}, // slack: an hourly timer a little early
		{6, now - 5*3600, false},
	} {
		if got := fetchIntervalDue(c.h, c.last, now); got != c.want {
			t.Errorf("fetchIntervalDue(%d, now-%d) = %v", c.h, now-c.last, got)
		}
	}
}

// #2395: the robots.txt skip warns when it changes, debug otherwise.
func TestNoteRobotsSkip(t *testing.T) {
	rec := logtest.Capture(t)
	robotsSkipMu.Lock()
	robotsSkipLogged = map[int]bool{}
	robotsSkipMu.Unlock()
	noteRobotsSkip(7, true)
	noteRobotsSkip(7, true)
	noteRobotsSkip(7, true)
	noteRobotsSkip(7, false)
	if n := len(rec.At(slog.LevelWarn)); n != 1 {
		t.Fatalf("%d warnings, want 1", n)
	}
	if len(rec.Containing("allows it again")) != 1 {
		t.Fatal("change back not logged")
	}
}
