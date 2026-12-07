package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
)

// #2011: on an event edit, followers who joined after the event's first
// delivery to the org never got its Create, so they get Create + Update;
// earlier followers get only the Update.
func TestUpdateDeliveryLateFollowers(t *testing.T) {
	db := initDB(filepath.Join(t.TempDir(), "web.db"))
	defer db.Close()
	const orgID, eventID = 3, 42
	if _, err := ensureActor(db, orgID, "folk"); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	got := map[string][]string{} // inbox path → activity types in order
	inbox := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var a struct{ Type string }
		json.Unmarshal(body, &a)
		mu.Lock()
		got[r.URL.Path] = append(got[r.URL.Path], a.Type)
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer inbox.Close()
	old := fedHTTPClient
	fedHTTPClient = inbox.Client()
	t.Cleanup(func() { fedHTTPClient = old })

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"id": eventID, "title": "Bal", "organization_id": orgID, "is_published": true, "start_time": "2027-01-01T20:00:00Z"})
	}))
	defer api.Close()
	client := &DansalClient{BaseURL: api.URL, HTTP: api.Client()}

	for _, f := range []string{"early", "late"} {
		if err := addFollower(db, orgID, inbox.URL+"/users/"+f, inbox.URL+"/"+f+"/inbox"); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &Config{Domain: "example.test"}

	// Not delivered yet: the poll will send the Create, so everyone gets only the Update.
	deliverUpdateToFollowers(cfg, db, client, eventID)
	if g := got["/early/inbox"]; len(g) != 1 || g[0] != "Update" {
		t.Errorf("undelivered event, early follower got %v, want [Update]", g)
	}
	if g := got["/late/inbox"]; len(g) != 1 || g[0] != "Update" {
		t.Errorf("undelivered event, late follower got %v, want [Update]", g)
	}

	// First delivered on 21 Nov; "late" followed on 7 Dec.
	got = map[string][]string{}
	markDelivered(db, eventID, orgID, false)
	db.Exec(`UPDATE delivered SET delivered_at = '2026-11-21 19:01:00' WHERE event_id = ?`, eventID)
	db.Exec(`UPDATE followers SET created_at = '2026-11-01 10:00:00' WHERE actor_uri LIKE '%/early'`)
	db.Exec(`UPDATE followers SET created_at = '2026-12-07 14:42:00' WHERE actor_uri LIKE '%/late'`)
	deliverUpdateToFollowers(cfg, db, client, eventID)
	if g := got["/early/inbox"]; len(g) != 1 || g[0] != "Update" {
		t.Errorf("early follower got %v, want [Update]", g)
	}
	if g := got["/late/inbox"]; len(g) != 2 || g[0] != "Create" || g[1] != "Update" {
		t.Errorf("late follower got %v, want [Create Update]", g)
	}
}
