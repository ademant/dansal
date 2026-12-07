package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
)

// #2009: FEP-8b32 Object Integrity Proofs. dansal neither verifies nor
// produces them, and it never forwards third-party activities, so there is
// no forwarding path to preserve them on. These tests pin that down:
//   - a proof is not authentication: without a valid HTTP signature the
//     activity is rejected, proof or not;
//   - a proof on the Event object is kept verbatim in federated_events.raw_json
//     (the object is stored as received); a proof on the activity is not
//     stored, like every other activity-level field;
//   - processing an inbound activity sends nothing onward.

// proofFixture is an eddsa-jcs-2022 DataIntegrityProof as Mastodon 5 /
// FEP-8b32 senders attach it. The value is not a valid signature: nothing in
// dansal may depend on it.
func proofFixture(actor string) map[string]any {
	return map[string]any{
		"type":               "DataIntegrityProof",
		"cryptosuite":        "eddsa-jcs-2022",
		"verificationMethod": actor + "#ed25519-key",
		"proofPurpose":       "assertionMethod",
		"created":            "2026-12-07T10:00:00Z",
		"proofValue":         "z3sXaxjKs4M3BRicwWA9peyNPJvJqxtGsDmpt1jjoHCjgeUf71TRFz56osPSfDErszyLp5Ks1EhYSgpDaNM977Rg2",
	}
}

func proofCreate(actor, id string, withProof bool) map[string]any {
	obj := map[string]any{"type": "Event", "id": id, "name": "Bal", "startTime": "2027-01-01T20:00:00Z"}
	act := map[string]any{
		"@context": []any{"https://www.w3.org/ns/activitystreams", "https://w3id.org/security/data-integrity/v1"},
		"type":     "Create", "id": id + "/activity", "actor": actor, "object": obj,
	}
	if withProof {
		obj["proof"] = proofFixture(actor)
		act["proof"] = proofFixture(actor)
	}
	return act
}

func TestIntegrityProofIsNotAuthentication(t *testing.T) {
	const actor = "https://remote.example/users/a"
	for _, withProof := range []bool{false, true} {
		body, _ := json.Marshal(proofCreate(actor, actor+"/e/1", withProof))
		req := httptest.NewRequest(http.MethodPost, "https://us.example/inbox", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		if _, ok := readInboxActivity(rec, req); ok || rec.Code != http.StatusUnauthorized {
			t.Errorf("proof=%v without HTTP signature: ok=%v status=%d, want 401", withProof, ok, rec.Code)
		}
	}
}

func TestIntegrityProofStoredNotForwarded(t *testing.T) {
	db := initDB(filepath.Join(t.TempDir(), "web.db"))
	defer db.Close()
	relay, err := ensureRelayActor(db, "relay")
	if err != nil {
		t.Fatal(err)
	}
	const actor = "https://remote.example/users/a"
	addFollow(db, relay.ID, actor, actor+"/inbox", "https://us.example/follows/1")
	updateFollowStateByActivityID(db, "https://us.example/follows/1", "accepted")
	// Someone following the relay: an inbound activity must not reach them.
	addFollower(db, relay.OrgID, "https://other.example/users/f", "https://other.example/inbox")

	var outbound atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		outbound.Add(1)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	old := fedHTTPClient
	fedHTTPClient = srv.Client()
	t.Cleanup(func() { fedHTTPClient = old })

	cfg := &Config{Domain: "us.example", RelayActorName: "relay", RelayMode: relayModeBidirectional}
	for _, tc := range []struct {
		id        string
		withProof bool
	}{{actor + "/e/plain", false}, {actor + "/e/proof", true}} {
		rec := httptest.NewRecorder()
		processInboxActivity(rec, httptest.NewRequest(http.MethodPost, "/inbox", nil), cfg, db, nil, relay, proofCreate(actor, tc.id, tc.withProof))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("%s: status %d", tc.id, rec.Code)
		}
		var raw, name string
		if err := db.QueryRow("SELECT raw_json, name FROM federated_events WHERE ap_id = ?", tc.id).Scan(&raw, &name); err != nil {
			t.Fatalf("%s not stored: %v", tc.id, err)
		}
		if name != "Bal" {
			t.Errorf("%s: name %q", tc.id, name)
		}
		var stored map[string]any
		json.Unmarshal([]byte(raw), &stored)
		proof, has := stored["proof"].(map[string]any)
		if has != tc.withProof {
			t.Errorf("%s: proof in raw_json = %v, want %v", tc.id, has, tc.withProof)
		}
		if tc.withProof && (proof["proofValue"] != proofFixture(actor)["proofValue"] || proof["cryptosuite"] != "eddsa-jcs-2022") {
			t.Errorf("%s: object proof not kept verbatim: %v", tc.id, proof)
		}
	}
	if n := outbound.Load(); n != 0 {
		t.Errorf("inbound activities caused %d outbound request(s); dansal must not forward them", n)
	}
}

// dansal's own relay activities carry no integrity proof (it has no Ed25519
// keys); they are authenticated by the HTTP signature alone.
func TestRelayAnnounceHasNoProof(t *testing.T) {
	b, _ := json.Marshal(buildAnnounceActivity(testCfg(), "relay", "folk", Event{ID: 1, Title: "Bal", StartTime: "2027-01-01T20:00:00Z"}))
	if bytes.Contains(b, []byte(`"proof"`)) {
		t.Errorf("relay Announce unexpectedly carries a proof: %s", b)
	}
}
