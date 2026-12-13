package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// TestCachedListRevalidates covers #2145: after the burst-guard TTL the
// client revalidates the location list with If-None-Match; a 304 keeps the
// cached list (no body), a changed ETag replaces it.
func TestCachedListRevalidates(t *testing.T) {
	var version atomic.Int32
	version.Store(1)
	var full, notModified atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/locations" {
			http.NotFound(w, r)
			return
		}
		etag := `"tv` + string('0'+rune(version.Load())) + `"`
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			notModified.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		full.Add(1)
		name := "Hall"
		if version.Load() > 1 {
			name = "Hall (renamed)"
		}
		json.NewEncoder(w).Encode([]Location{{ID: 1, Location: name}})
	}))
	defer api.Close()

	c := &DansalClient{BaseURL: api.URL, HTTP: api.Client()}
	ctx := context.Background()
	expire := func() {
		c.mu.Lock()
		c.locationsCache.fetchedAt = time.Now().Add(-time.Hour)
		c.mu.Unlock()
	}

	locs, err := c.GetLocations(ctx)
	if err != nil || len(locs) != 1 || locs[0].Location != "Hall" {
		t.Fatalf("first GetLocations = %+v, %v", locs, err)
	}
	expire()
	locs, _ = c.GetLocations(ctx)
	if notModified.Load() != 1 || full.Load() != 1 || locs[0].Location != "Hall" {
		t.Fatalf("unchanged: full=%d 304=%d locs=%+v, want 1 full, 1 not-modified, cached list", full.Load(), notModified.Load(), locs)
	}
	version.Store(2)
	expire()
	locs, _ = c.GetLocations(ctx)
	if full.Load() != 2 || locs[0].Location != "Hall (renamed)" {
		t.Fatalf("changed: full=%d locs=%+v, want refetch with the new name", full.Load(), locs)
	}
}
