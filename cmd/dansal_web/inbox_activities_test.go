package main

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

// inboxTestDB returns a fresh web DB and a local org actor (id 1, org 7).
func inboxTestDB(t *testing.T) (*sql.DB, *ActorRecord) {
	t.Helper()
	db := initDB(filepath.Join(t.TempDir(), "web.db"))
	t.Cleanup(func() { db.Close() })
	return db, &ActorRecord{ID: 1, OrgID: 7, OrgSlug: "myorg"}
}

func runInbox(t *testing.T, db *sql.DB, actor *ActorRecord, raw map[string]any) int {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/org/myorg/inbox", nil)
	processInboxActivity(rec, req, testCfg(), db, nil, actor, raw)
	return rec.Code
}

func countRows(t *testing.T, db *sql.DB, q string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// #1949: Reject{Follow} marks our outbound follow rejected.
func TestInboxRejectFollow(t *testing.T) {
	db, actor := inboxTestDB(t)
	followID := "https://example.com/org/myorg#follow-1"
	if err := addFollow(db, actor.ID, "https://remote.example/users/a", "https://remote.example/inbox", followID); err != nil {
		t.Fatal(err)
	}
	code := runInbox(t, db, actor, map[string]any{
		"type":   "Reject",
		"actor":  "https://remote.example/users/a",
		"object": map[string]any{"type": "Follow", "id": followID},
	})
	if code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", code)
	}
	var state string
	db.QueryRow("SELECT state FROM follows WHERE follow_activity_id = ?", followID).Scan(&state)
	if state != "rejected" {
		t.Errorf("follow state = %q, want rejected", state)
	}
}

// #1949: a self-Delete drops the actor from every followers table, our
// follows of it and its federated events; other actors stay.
func TestInboxActorSelfDelete(t *testing.T) {
	db, actor := inboxTestDB(t)
	gone := "https://remote.example/users/gone"
	kept := "https://remote.example/users/kept"
	for _, a := range []string{gone, kept} {
		if err := addFollower(db, actor.OrgID, a, a+"/inbox"); err != nil {
			t.Fatal(err)
		}
		if err := addFollower(db, 0, a, a+"/inbox"); err != nil { // relay
			t.Fatal(err)
		}
		if err := addTagFollower(db, "bal-folk", a, a+"/inbox", a+"#f"); err != nil {
			t.Fatal(err)
		}
		if err := addFollow(db, actor.ID, a, a+"/inbox", a+"#ours"); err != nil {
			t.Fatal(err)
		}
		if err := upsertFederatedEvent(db, FederatedEvent{APID: a + "/events/1", ActorID: a, Name: "x"}); err != nil {
			t.Fatal(err)
		}
	}

	code := runInbox(t, db, actor, map[string]any{"type": "Delete", "actor": gone, "object": gone})
	if code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", code)
	}
	for _, q := range []string{
		"SELECT COUNT(*) FROM followers WHERE actor_uri = ?",
		"SELECT COUNT(*) FROM tag_followers WHERE actor_uri = ?",
		"SELECT COUNT(*) FROM follows WHERE followee_ap_id = ?",
		"SELECT COUNT(*) FROM federated_events WHERE actor_id = ?",
	} {
		if n := countRows(t, db, q, gone); n != 0 {
			t.Errorf("%s [gone] = %d, want 0", q, n)
		}
		if n := countRows(t, db, q, kept); n == 0 {
			t.Errorf("%s [kept] = 0, want rows kept", q)
		}
	}
}

// A Delete of someone else's actor URI is not a self-Delete and removes nothing.
func TestInboxDeleteOtherActorIgnored(t *testing.T) {
	db, actor := inboxTestDB(t)
	victim := "https://remote.example/users/victim"
	if err := addFollower(db, actor.OrgID, victim, victim+"/inbox"); err != nil {
		t.Fatal(err)
	}
	runInbox(t, db, actor, map[string]any{"type": "Delete", "actor": "https://evil.example/users/x", "object": victim})
	if n := countRows(t, db, "SELECT COUNT(*) FROM followers WHERE actor_uri = ?", victim); n != 1 {
		t.Errorf("victim follower removed by a foreign Delete")
	}
}

// #1949: activities we don't act on are acknowledged, not rejected; only a
// malformed activity (no type) still gets 400.
func TestInboxIgnoredTypesAccepted(t *testing.T) {
	db, actor := inboxTestDB(t)
	a := "https://remote.example/users/a"
	for _, raw := range []map[string]any{
		{"type": "Like", "actor": a, "object": "https://example.com/events/1"},
		{"type": "Update", "actor": a, "object": map[string]any{"type": "Person", "id": a}},
		{"type": "Move", "actor": a, "object": a, "target": "https://new.example/users/a"},
		{"type": "Block", "actor": a, "object": "https://example.com/org/myorg"},
		{"type": "Flag", "actor": a, "object": "https://example.com/events/1"},
		{"type": "Add", "actor": a, "object": "x", "target": "y"},
		{"type": "Remove", "actor": a, "object": "x", "target": "y"},
		{"type": "Undo", "actor": a, "object": map[string]any{"type": "Like", "id": a + "#like"}},
		{"type": "Undo", "actor": a, "object": map[string]any{"type": "Announce", "id": a + "#boost"}},
	} {
		if code := runInbox(t, db, actor, raw); code != http.StatusAccepted {
			t.Errorf("%v: status = %d, want 202", raw["type"], code)
		}
	}
	if code := runInbox(t, db, actor, map[string]any{"actor": a}); code != http.StatusBadRequest {
		t.Errorf("missing type: status = %d, want 400", code)
	}
}
