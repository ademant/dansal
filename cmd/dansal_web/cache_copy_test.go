package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
)

// #2422: callers sort and edit the lists they get from the caches; that must
// not reach the cache or a concurrent request. Meaningful with -race.
func TestCachedListsAreCallerOwned(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"1"`)
		if r.Header.Get("If-None-Match") == `"1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Write([]byte(`[{"id":1},{"id":2},{"id":3}]`))
	}))
	t.Cleanup(srv.Close)
	c := &DansalClient{BaseURL: srv.URL, HTTP: srv.Client()}
	ctx := context.Background()

	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			locs, err := c.GetLocations(ctx)
			if err != nil {
				t.Error(err)
				return
			}
			slices.Reverse(locs)
			locs[0].Town = "changed"
			for _, get := range []func() ([]Event, error){
				func() ([]Event, error) { return c.GetEvents(ctx, "") },
				func() ([]Event, error) { return c.GetFutureEventsCached(ctx) },
			} {
				evs, err := get()
				if err != nil {
					t.Error(err)
					return
				}
				slices.Reverse(evs)
				evs[i%3].Title = "changed"
			}
		})
	}
	wg.Wait()

	check := func(when string) {
		t.Helper()
		locs, _ := c.GetLocations(ctx)
		evs, _ := c.GetEvents(ctx, "")
		future, _ := c.GetFutureEventsCached(ctx)
		if len(locs) != 3 || len(evs) != 3 || len(future) != 3 {
			t.Fatalf("%s: %d/%d/%d rows", when, len(locs), len(evs), len(future))
		}
		for i := range 3 {
			if locs[i].ID != i+1 || locs[i].Town != "" || evs[i].ID != i+1 || evs[i].Title == "changed" || future[i].ID != i+1 || future[i].Title == "changed" {
				t.Errorf("%s: a caller's change reached the cache at %d", when, i)
			}
		}
	}
	check("fresh")
	c.invalidateLocations() // next read revalidates and keeps the cached value
	check("after 304")
}
