package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
)

// #2080: an org created after the org list was cached must be found at
// once, and unknown slugs must not refetch the list more than once per
// orgsMissMinGap.
func TestOrgBySlugRefreshesStaleCacheOnMiss(t *testing.T) {
	var mu sync.Mutex
	orgs := []Organization{{ID: 1, Name: "Old Org"}}
	var fetches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(orgs)
	}))
	defer srv.Close()
	c := &DansalClient{BaseURL: srv.URL, HTTP: srv.Client()}
	ctx := context.Background()

	if _, ok, err := c.OrgBySlug(ctx, "old-org"); !ok || err != nil {
		t.Fatalf("old-org: found=%v err=%v", ok, err)
	}
	mu.Lock()
	orgs = append(orgs, Organization{ID: 2, Name: "New Org"})
	mu.Unlock()
	o, ok, err := c.OrgBySlug(ctx, "new-org")
	if !ok || err != nil || o.ID != 2 {
		t.Fatalf("new-org right after creation: found=%v id=%d err=%v", ok, o.ID, err)
	}

	before := fetches.Load()
	for i := 0; i < 5; i++ {
		if _, ok, _ := c.OrgBySlug(ctx, "no-such-org"); ok {
			t.Fatal("no-such-org found")
		}
	}
	if n := fetches.Load() - before; n != 0 {
		t.Errorf("unknown slugs within orgsMissMinGap refetched the list %d times, want 0", n)
	}
}
