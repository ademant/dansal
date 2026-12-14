package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// TestFutureEventsCached covers #2168: the embeds and /agenda see every
// future event (all pages, not the first 100), and after the burst-guard TTL
// an unchanged API answers the first page with 304 and the cached pages are
// reused.
func TestFutureEventsCached(t *testing.T) {
	var total, version atomic.Int32
	total.Store(2345)
	version.Store(1)
	var full, notModified atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/events" {
			http.NotFound(w, r)
			return
		}
		etag := `"` + strconv.Itoa(int(version.Load())) + `"`
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			notModified.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		full.Add(1)
		q := r.URL.Query()
		limit, _ := strconv.Atoi(q.Get("limit"))
		offset, _ := strconv.Atoi(q.Get("offset"))
		var out []Event
		for i := offset; i < min(offset+limit, int(total.Load())); i++ {
			out = append(out, Event{ID: i + 1})
		}
		json.NewEncoder(w).Encode(out)
	}))
	defer api.Close()

	c := &DansalClient{BaseURL: api.URL, HTTP: api.Client()}
	ctx := context.Background()
	expire := func() {
		c.mu.Lock()
		c.futureCache.fetchedAt = time.Now().Add(-time.Hour)
		c.mu.Unlock()
	}

	ev, err := c.GetFutureEventsCached(ctx)
	if err != nil || len(ev) != 2345 || ev[2344].ID != 2345 || full.Load() != 3 {
		t.Fatalf("first fetch: %d events, %v, %d full requests; want 2345 events in 3 pages", len(ev), err, full.Load())
	}
	if ev, _ = c.GetFutureEventsCached(ctx); len(ev) != 2345 || full.Load() != 3 || notModified.Load() != 0 {
		t.Fatalf("within TTL: %d events, full=%d 304=%d; want the cached list, no request", len(ev), full.Load(), notModified.Load())
	}
	expire()
	if ev, _ = c.GetFutureEventsCached(ctx); len(ev) != 2345 || full.Load() != 3 || notModified.Load() != 1 {
		t.Fatalf("unchanged: %d events, full=%d 304=%d; want one 304 and the cached list", len(ev), full.Load(), notModified.Load())
	}
	total.Store(999)
	version.Store(2)
	expire()
	if ev, _ = c.GetFutureEventsCached(ctx); len(ev) != 999 || full.Load() != 4 {
		t.Fatalf("changed: %d events, full=%d; want one full page of 999", len(ev), full.Load())
	}
	total.Store(1000)
	version.Store(3)
	c.invalidateEvents()
	if ev, _ = c.GetFutureEventsCached(ctx); len(ev) != 1000 || full.Load() != 6 {
		t.Fatalf("exactly one full page: %d events, full=%d; want 1000 and an empty second page", len(ev), full.Load())
	}
}
