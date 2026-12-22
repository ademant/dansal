package main

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// countingKeyServer answers every key fetch with status and counts them.
func countingKeyServer(t *testing.T, status int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	old := fedHTTPClient
	fedHTTPClient = srv.Client()
	t.Cleanup(func() { fedHTTPClient = old })
	return srv, &n
}

func resetKnownActors(t *testing.T) {
	t.Cleanup(func() {
		knownActors.Lock()
		knownActors.m = nil
		knownActors.Unlock()
	})
}

// #2296: a self-Delete from an actor we keep nothing about is acked 202
// without a key fetch; known actors and other activities are verified as before.
func TestInboxSelfDeleteUnknownActor(t *testing.T) {
	db := initDB(":memory:")
	defer db.Close()
	resetKnownActors(t)
	srv, fetches := countingKeyServer(t, http.StatusGone)
	follower := srv.URL + "/users/follower"
	if err := addFollower(db, 1, follower, srv.URL+"/inbox"); err != nil {
		t.Fatal(err)
	}
	loadKnownActors(db)

	for _, tc := range []struct {
		name        string
		actor, obj  string
		actType     string
		wantStatus  int
		wantOK      bool
		wantFetches bool
	}{
		{"unknown self-Delete acked", srv.URL + "/users/gone", "", "Delete", http.StatusAccepted, false, false},
		{"follower self-Delete verified (410)", follower, "", "Delete", http.StatusOK, true, true},
		{"unknown Delete of other object verified", srv.URL + "/users/other", srv.URL + "/statuses/1", "Delete", http.StatusUnauthorized, false, true},
		{"unknown Create verified", srv.URL + "/users/creator", "", "Create", http.StatusUnauthorized, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := tc.obj
			if obj == "" {
				obj = tc.actor
			}
			before := fetches.Load()
			req := signedInboxPost(t, tc.actor, map[string]any{"type": tc.actType, "actor": tc.actor, "object": obj})
			rec := httptest.NewRecorder()
			_, ok := readInboxActivity(rec, req)
			if ok != tc.wantOK || rec.Code != tc.wantStatus {
				t.Fatalf("ok=%v status=%d, want ok=%v status=%d", ok, rec.Code, tc.wantOK, tc.wantStatus)
			}
			if got := fetches.Load() > before; got != tc.wantFetches {
				t.Errorf("key fetched=%v, want %v", got, tc.wantFetches)
			}
		})
	}

	// The verified self-Delete removes the follower; after the reload it is unknown.
	handleActorSelfDelete(db, follower)
	loadKnownActors(db)
	if isKnownActor(follower) {
		t.Error("removed follower still known after reload")
	}
}

// Before the first load every actor counts as known (verified as before);
// rows added later are known at once, without waiting for the reload.
func TestKnownActorsLoadAndNote(t *testing.T) {
	db := initDB(":memory:")
	defer db.Close()
	resetKnownActors(t)
	if !isKnownActor("https://x.example/users/a") {
		t.Fatal("unloaded set must treat actors as known")
	}
	db.Exec("INSERT INTO tag_followers (tag_slug, actor_uri, inbox_url, follow_activity_id) VALUES ('bal-folk', 'https://t.example/users/t', 'https://t.example/inbox', 'f')")
	db.Exec("INSERT INTO follows (actor_id, followee_ap_id, followee_inbox, follow_activity_id) VALUES (1, 'https://f.example/users/f', 'https://f.example/inbox', 'f1')")
	loadKnownActors(db)
	for _, a := range []string{"https://t.example/users/t", "https://f.example/users/f"} {
		if !isKnownActor(a) {
			t.Errorf("%s not known after load", a)
		}
	}
	if isKnownActor("https://x.example/users/a") {
		t.Error("unknown actor reported known")
	}
	if err := addFollower(db, 1, "https://n.example/users/new", "https://n.example/inbox"); err != nil {
		t.Fatal(err)
	}
	if err := upsertFederatedEvent(db, FederatedEvent{APID: "https://e.example/e/1", ActorID: "https://e.example/users/e", Name: "E", StartTime: "2030-01-01T10:00:00Z", RawJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{"https://n.example/users/new", "https://e.example/users/e"} {
		if !isKnownActor(a) {
			t.Errorf("%s not known right after insert", a)
		}
	}
}
