package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

// #2008: a signature only authenticates the activity's actor when the key is
// that actor's: the keyId must be on the actor's origin and the key document
// must name the actor as owner. Before #2008 only the (attacker-written)
// owner field was compared, so a key hosted anywhere that claimed
// "owner": <victim> let its holder act as the victim.

// keyServer serves one key document claiming owner, for every path.
func keyServer(t *testing.T, owner func() string) (*httptest.Server, string) {
	t.Helper()
	pub, priv, err := generateRSAKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"publicKey": map[string]string{"owner": owner(), "publicKeyPem": pub}})
	}))
	t.Cleanup(srv.Close)
	return srv, priv
}

func cavagePost(t *testing.T, keyID, priv string, activity map[string]any) (*http.Request, []byte) {
	t.Helper()
	body, _ := json.Marshal(activity)
	req := httptest.NewRequest(http.MethodPost, "https://us.example/inbox", bytes.NewReader(body))
	req.Host = "us.example"
	if err := SignRequest(req, keyID, priv, body); err != nil {
		t.Fatal(err)
	}
	return req, body
}

func TestInboxRejectsKeyFromAnotherOrigin(t *testing.T) {
	const victim = "https://victim.example/users/alice"
	srv, priv := keyServer(t, func() string { return victim })
	act := map[string]any{"type": "Create", "actor": victim, "object": map[string]any{"type": "Event", "id": victim + "/events/1"}}

	// draft-cavage
	req, body := cavagePost(t, srv.URL+"/keys/1", priv, act)
	if err := verifyInboxRequest(context.Background(), srv.Client(), req, body, victim); err == nil {
		t.Error("draft-cavage: a key on another origin claiming the victim as owner was accepted")
	}

	// RFC 9421: the fixture's key server answers with owner = f.actor.
	f := newRFC9421Fixture(t, "mallory")
	f.actor = victim
	if err := verifyInboxRequest(context.Background(), f.srv.Client(), f.mastodonPost(t, time.Now(), ""), f.bodyJSON, victim); err == nil {
		t.Error("rfc9421: a key on another origin claiming the victim as owner was accepted")
	}
}

func TestInboxAcceptsOwnKeyShapes(t *testing.T) {
	var actor string
	srv, priv := keyServer(t, func() string { return actor })
	actor = srv.URL + "/users/carol"
	for _, keyID := range []string{actor + "#main-key", actor + "/main-key"} { // Mastodon, GoToSocial
		req, body := cavagePost(t, keyID, priv, map[string]any{"type": "Follow", "actor": actor, "object": "https://us.example/org/folk"})
		if err := verifyInboxRequest(context.Background(), srv.Client(), req, body, actor); err != nil {
			t.Errorf("keyId %s: valid delivery rejected: %v", keyID, err)
		}
	}
	// Same origin, but the key document names another actor as owner.
	req, body := cavagePost(t, srv.URL+"/users/dave#main-key", priv, map[string]any{"type": "Follow", "actor": srv.URL + "/users/dave"})
	if err := verifyInboxRequest(context.Background(), srv.Client(), req, body, srv.URL+"/users/dave"); err == nil {
		t.Error("key owned by carol accepted for dave")
	}
}

// The 410 shortcut (an unverifiable self-Delete is processed when the key is
// gone) must only apply to the actor's own key: otherwise any server answering
// 410 — the attacker's own, or a big instance's deleted account — could
// "delete" any actor.
func TestGoneKeySelfDeleteOnlyForOwnKey(t *testing.T) {
	srv := refusingKeyServer(t, http.StatusGone)
	_, priv, _ := generateRSAKeyPair()
	for name, tc := range map[string]struct{ actor, keyID string }{
		"key on another origin":         {"https://victim.example/users/bob", srv.URL + "/users/ghost#main-key"},
		"other account on same origin":  {srv.URL + "/users/victim", srv.URL + "/users/ghost#main-key"},
		"key path not under the actor ": {srv.URL + "/users/victim", srv.URL + "/keys/victim"},
	} {
		t.Run(name, func(t *testing.T) {
			req, _ := cavagePost(t, tc.keyID, priv, map[string]any{"type": "Delete", "actor": tc.actor, "object": tc.actor})
			rec := httptest.NewRecorder()
			if _, ok := readInboxActivity(rec, req); ok || rec.Code != http.StatusUnauthorized {
				t.Errorf("ok=%v status=%d, want rejected with 401", ok, rec.Code)
			}
		})
	}
	// The actor's own gone key still confirms its deletion.
	actor := srv.URL + "/users/gone"
	req, _ := cavagePost(t, actor+"#main-key", priv, map[string]any{"type": "Delete", "actor": actor, "object": actor})
	if _, ok := readInboxActivity(httptest.NewRecorder(), req); !ok {
		t.Error("self-Delete with the actor's own 410 key must still be processed")
	}
}

// End to end through the shared inbox: forged activities change nothing.
func TestSharedInboxForgeryDoesNotMutate(t *testing.T) {
	db := initDB(filepath.Join(t.TempDir(), "web.db"))
	defer db.Close()
	if _, err := ensureRelayActor(db, "relay"); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{Domain: "us.example", RelayActorName: "relay"}
	const victim = "https://victim.example/users/alice"
	srv, priv := keyServer(t, func() string { return victim })
	old := fedHTTPClient
	fedHTTPClient = srv.Client()
	t.Cleanup(func() { fedHTTPClient = old })

	db.Exec(`INSERT INTO federated_events (ap_id, actor_id, name, start_time, received_at) VALUES (?, ?, 'Real event', '2027-01-01T20:00:00Z', 0)`, victim+"/events/1", victim)
	count := func() (n int) {
		db.QueryRow(`SELECT COUNT(*) FROM federated_events WHERE actor_id = ? AND name = 'Real event'`, victim).Scan(&n)
		return
	}
	for _, act := range []map[string]any{
		{"type": "Create", "actor": victim, "object": map[string]any{"type": "Event", "id": victim + "/events/2", "name": "Fake", "startTime": "2027-01-02T20:00:00Z"}},
		{"type": "Update", "actor": victim, "object": map[string]any{"type": "Event", "id": victim + "/events/1", "name": "Hijacked", "startTime": "2027-01-01T20:00:00Z"}},
		{"type": "Delete", "actor": victim, "object": victim + "/events/1"},
		{"type": "Delete", "actor": victim, "object": victim},
	} {
		req, _ := cavagePost(t, srv.URL+"/keys/1", priv, act)
		rec := httptest.NewRecorder()
		sharedInboxHandler(cfg, db, nil)(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("forged %s: status %d, want 401", act["type"], rec.Code)
		}
	}
	var total int
	db.QueryRow(`SELECT COUNT(*) FROM federated_events`).Scan(&total)
	if count() != 1 || total != 1 {
		t.Errorf("federated_events changed by forged activities: real=%d total=%d", count(), total)
	}
}
