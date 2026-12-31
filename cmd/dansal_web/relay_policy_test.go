package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// #2010: an organization that opted out of relay sharing still reaches its
// own followers, but is neither boosted by the relay nor sent to tag
// followers; nothing is marked delivered for it, so opting back in shares
// its upcoming events on the next poll.
func TestPollRelayOptOut(t *testing.T) {
	db := initDB(filepath.Join(t.TempDir(), "web.db"))
	defer db.Close()
	siteCfg = newSiteSettingsCache(db)
	const orgID, eventID = 3, 42
	if _, err := ensureActor(db, orgID, "folk"); err != nil {
		t.Fatal(err)
	}
	relay, err := ensureRelayActor(db, "relay")
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	got := map[string][]string{} // inbox path → activity types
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

	optOut := true
	start := time.Now().Add(7 * 24 * time.Hour).UTC().Format(time.RFC3339)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/organizations"):
			json.NewEncoder(w).Encode([]map[string]any{{"id": orgID, "name": "Folk", "relay_opt_out": optOut}})
		case r.URL.Path == "/api/v1/events":
			json.NewEncoder(w).Encode([]map[string]any{{"id": eventID, "title": "Bal", "organization_id": orgID, "is_published": true, "start_time": start, "tags": []string{"bal-folk"}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	client := &DansalClient{BaseURL: api.URL, HTTP: api.Client()}

	addFollower(db, orgID, inbox.URL+"/users/o", inbox.URL+"/org/inbox")
	addFollower(db, relay.OrgID, inbox.URL+"/users/r", inbox.URL+"/relay/inbox")
	addTagFollower(db, "bal-folk", inbox.URL+"/users/t", inbox.URL+"/tag/inbox", "f1")
	cfg := &Config{Domain: "example.test", RelayActorName: "relay"}

	pollAndDeliver(cfg, db, client, relay)
	if g := got["/org/inbox"]; len(g) != 1 || g[0] != "Create" {
		t.Errorf("opted out: org follower got %v, want [Create]", g)
	}
	if g := got["/relay/inbox"]; len(g) != 0 {
		t.Errorf("opted out: relay follower got %v, want nothing", g)
	}
	if g := got["/tag/inbox"]; len(g) != 0 {
		t.Errorf("opted out: tag follower got %v, want nothing", g)
	}

	// Opting back in: the next poll shares the event that was held back.
	optOut = false
	client.invalidateOrgs()
	got = map[string][]string{}
	pollAndDeliver(cfg, db, client, relay)
	if g := got["/org/inbox"]; len(g) != 0 {
		t.Errorf("org follower got the event twice: %v", g)
	}
	if g := got["/relay/inbox"]; len(g) != 1 || g[0] != "Announce" {
		t.Errorf("opted in: relay follower got %v, want [Announce]", g)
	}
	if g := got["/tag/inbox"]; len(g) != 1 || g[0] != "Create" {
		t.Errorf("opted in: tag follower got %v, want [Create]", g)
	}
}

func TestEffectiveRelayMode(t *testing.T) {
	for _, tc := range []struct {
		mode string
		show bool
		want string
	}{
		{"", false, relayModeBroadcast},
		{"", true, relayModeBidirectional},
		{relayModeBroadcast, true, relayModeBroadcast},
		{relayModeBidirectional, false, relayModeBidirectional},
	} {
		if got := (&Config{RelayMode: tc.mode, ShowFederatedEvents: tc.show}).effectiveRelayMode(); got != tc.want {
			t.Errorf("relay_mode=%q show=%v: %s, want %s", tc.mode, tc.show, got, tc.want)
		}
	}
}

// Incoming events: dropped in broadcast mode; in bidirectional mode stored
// only from accounts a local actor follows (accepted).
func TestInboundEventsByRelayMode(t *testing.T) {
	db := initDB(filepath.Join(t.TempDir(), "web.db"))
	defer db.Close()
	relay, err := ensureRelayActor(db, "relay")
	if err != nil {
		t.Fatal(err)
	}
	const followed, stranger = "https://remote.example/users/followed", "https://remote.example/users/stranger"
	addFollow(db, relay.ID, followed, followed+"/inbox", "https://example.test/follows/1")
	updateFollowStateByActivityID(db, "https://example.test/follows/1", "accepted")

	create := func(actor, id string) map[string]any {
		return map[string]any{"type": "Create", "actor": actor, "object": map[string]any{
			"type": "Event", "id": id, "name": "Bal", "startTime": "2027-01-01T20:00:00Z"}}
	}
	stored := func(id string) bool {
		var n int
		db.QueryRow("SELECT COUNT(*) FROM federated_events WHERE ap_id = ?", id).Scan(&n)
		return n > 0
	}
	run := func(cfg *Config, raw map[string]any) {
		rec := httptest.NewRecorder()
		processInboxActivity(rec, httptest.NewRequest(http.MethodPost, "/inbox", nil), cfg, db, nil, relay, raw)
		if rec.Code != http.StatusAccepted {
			t.Errorf("status %d, want 202", rec.Code)
		}
	}

	broadcast := &Config{Domain: "example.test", RelayActorName: "relay", RelayMode: relayModeBroadcast}
	run(broadcast, create(followed, followed+"/e/1"))
	if stored(followed + "/e/1") {
		t.Error("broadcast mode stored an incoming event")
	}

	bidi := &Config{Domain: "example.test", RelayActorName: "relay", RelayMode: relayModeBidirectional}
	run(bidi, create(stranger, stranger+"/e/1"))
	if stored(stranger + "/e/1") {
		t.Error("bidirectional mode stored an event from an account nobody follows")
	}
	run(bidi, create(followed, followed+"/e/2"))
	if !stored(followed + "/e/2") {
		t.Error("bidirectional mode dropped an event from a followed account")
	}

	// Updates follow the same rule: switching to broadcast freezes stored events.
	upd := create(followed, followed+"/e/2")
	upd["type"] = "Update"
	upd["object"].(map[string]any)["name"] = "Renamed"
	run(broadcast, upd)
	var name string
	db.QueryRow("SELECT name FROM federated_events WHERE ap_id = ?", followed+"/e/2").Scan(&name)
	if name != "Bal" {
		t.Errorf("broadcast mode applied an incoming Update: name=%q", name)
	}
}

func TestOrgFormRelayShare(t *testing.T) {
	for _, tc := range []struct {
		form string
		want bool
	}{{"name=A&relay_share=1", false}, {"name=A", true}} {
		r := httptest.NewRequest(http.MethodPost, "/admin/organizations/1/edit", strings.NewReader(tc.form))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if got := orgFromForm(r).RelayOptOut; got != tc.want {
			t.Errorf("form %q: RelayOptOut=%v, want %v", tc.form, got, tc.want)
		}
	}
}
