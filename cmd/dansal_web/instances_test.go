package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func instanceRow(t *testing.T, db *sql.DB, host string) (exists bool, okAt, errAt, seen int64, errText, software string, users int) {
	t.Helper()
	err := db.QueryRow(`SELECT last_delivery_ok_at, last_delivery_error_at, last_seen_at, last_delivery_error, software, users_total
		FROM remote_instances WHERE host = ?`, host).Scan(&okAt, &errAt, &seen, &errText, &software, &users)
	return err == nil, okAt, errAt, seen, errText, software, users
}

func TestInstanceTracking(t *testing.T) {
	db := initDB(":memory:")
	defer db.Close()
	now := time.Now()

	noteDelivery("https://new.example/inbox", nil)
	noteDelivery("https://bad.example/inbox", errors.New("remote returned 500"))
	noteHostSeen("https://seen.example/users/a")
	addFollow(db, 1, "https://followee.example/@cal", "https://followee.example/inbox", "x")
	flushInstanceActivity(db, now)

	if ok, okAt, _, _, _, _, _ := instanceRow(t, db, "new.example"); !ok || okAt == 0 {
		t.Errorf("new.example: exists=%v ok_at=%d", ok, okAt)
	}
	if ok, _, errAt, _, errText, _, _ := instanceRow(t, db, "bad.example"); !ok || errAt == 0 || errText != "remote returned 500" {
		t.Errorf("bad.example: %v %d %q", ok, errAt, errText)
	}
	if _, _, _, seen, _, _, _ := instanceRow(t, db, "seen.example"); seen == 0 {
		t.Error("seen.example: last_seen_at not set")
	}
	if ok, _, _, _, _, _, _ := instanceRow(t, db, "followee.example"); !ok {
		t.Error("followee host not discovered")
	}
	// A later success doesn't clear the error record, but is newer.
	noteDelivery("https://bad.example/inbox", nil)
	flushInstanceActivity(db, now)
	if _, okAt, errAt, _, _, _, _ := instanceRow(t, db, "bad.example"); okAt < errAt {
		t.Errorf("bad.example ok_at %d < err_at %d", okAt, errAt)
	}
}

func TestRefreshInstances(t *testing.T) {
	db := initDB(":memory:")
	defer db.Close()
	now := time.Now()
	calls := map[string]int{}
	old := nodeInfoLookup
	t.Cleanup(func() { nodeInfoLookup = old })
	nodeInfoLookup = func(_ context.Context, host string) (nodeInfo, error) {
		calls[host]++
		if host == "gone.example" {
			return nodeInfo{}, errors.New("GET https://gone.example/.well-known/nodeinfo: HTTP 404")
		}
		return nodeInfo{Software: "Mobilizon", Version: "5.1", Title: "Mobi", UsersTotal: 42}, nil
	}
	for _, h := range []string{"mobi.example", "gone.example", "fresh.example", "blocked.example"} {
		db.Exec("INSERT INTO remote_instances (host, first_seen_at) VALUES (?, ?)", h, now.Unix())
	}
	db.Exec("UPDATE remote_instances SET software='mastodon', nodeinfo_fetched_at=? WHERE host='fresh.example'", now.Add(-time.Hour).Unix())
	db.Exec("UPDATE remote_instances SET blocked=1 WHERE host='blocked.example'")

	if n := refreshInstances(db, now); n != 2 {
		t.Errorf("refreshed %d, want 2 (fresh and blocked skipped)", n)
	}
	if _, _, _, _, _, sw, users := instanceRow(t, db, "mobi.example"); sw != "mobilizon" || users != 42 {
		t.Errorf("mobi: %q %d", sw, users)
	}
	var niErr string
	db.QueryRow("SELECT nodeinfo_error FROM remote_instances WHERE host='gone.example'").Scan(&niErr)
	if niErr == "" {
		t.Error("gone.example: nodeinfo_error not set")
	}
	// TTLs: nothing due right away; the error is retried after an hour.
	if n := refreshInstances(db, now); n != 0 {
		t.Errorf("immediate re-run refreshed %d", n)
	}
	if n := refreshInstances(db, now.Add(61*time.Minute)); n != 1 || calls["gone.example"] != 2 {
		t.Errorf("after an hour: %d refreshed, gone calls %d", n, calls["gone.example"])
	}
	// The per-run bound.
	for i := range instanceRefreshBatch + 5 {
		db.Exec("INSERT INTO remote_instances (host) VALUES (?)", "h"+string(rune('a'+i%26))+time.Duration(i).String()+".example")
	}
	if n := refreshInstances(db, now.Add(2*time.Hour)); n != instanceRefreshBatch {
		t.Errorf("batch %d, want %d", n, instanceRefreshBatch)
	}
}

func TestPruneInstances(t *testing.T) {
	db := initDB(":memory:")
	defer db.Close()
	now := time.Now()
	old := now.Add(-200 * 24 * time.Hour).Unix()
	for _, h := range []string{"idle.example", "follower.example", "tagf.example", "followee.example", "blocked.example", "recent.example"} {
		db.Exec("INSERT INTO remote_instances (host, first_seen_at, last_seen_at) VALUES (?, ?, ?)", h, old, old)
	}
	db.Exec("UPDATE remote_instances SET last_seen_at = ? WHERE host = 'recent.example'", now.Unix())
	db.Exec("UPDATE remote_instances SET blocked = 1 WHERE host = 'blocked.example'")
	db.Exec("INSERT INTO followers (org_id, actor_uri, inbox_url) VALUES (1, 'https://follower.example/users/a', 'https://follower.example/inbox')")
	db.Exec("INSERT INTO tag_followers (tag_slug, actor_uri, inbox_url) VALUES ('bal-folk', 'https://tagf.example/users/b', 'https://tagf.example/inbox')")
	db.Exec("INSERT INTO follows (actor_id, followee_ap_id, followee_inbox, follow_activity_id) VALUES (1, 'https://followee.example/@c', 'https://followee.example/inbox', 'f1')")
	if n := pruneInstances(db, now); n != 1 {
		t.Errorf("pruned %d, want 1", n)
	}
	if ok, _, _, _, _, _, _ := instanceRow(t, db, "idle.example"); ok {
		t.Error("idle.example kept")
	}
}

func TestBlockedHost(t *testing.T) {
	db := initDB(":memory:")
	defer db.Close()
	t.Cleanup(func() { blockedHosts.Store(nil) })
	db.Exec("INSERT INTO remote_instances (host, blocked) VALUES ('evil.example', 1)")
	loadBlockedHosts(db)
	if !isURLBlocked("https://evil.example/users/x") || isURLBlocked("https://good.example/users/x") {
		t.Fatal("isURLBlocked")
	}
	// No outbound delivery.
	if err := postToInbox(context.Background(), "https://evil.example/inbox", "k", "", []byte(`{}`)); !errors.Is(err, errHostBlocked) {
		t.Errorf("postToInbox: %v", err)
	}
	// Federated events hidden.
	if _, err := db.Exec(`INSERT INTO federated_events (ap_id, actor_id, name, start_time, end_time, url, location_name, raw_json, received_at) VALUES
		('https://evil.example/e/1', 'https://evil.example/users/x', 'Evil', '2030-01-01T10:00:00Z', '', '', '', '{}', 1),
		('https://good.example/e/1', 'https://good.example/users/x', 'Good', '2030-01-01T10:00:00Z', '', '', '', '{}', 1)`); err != nil {
		t.Fatal(err)
	}
	fes, _ := listFederatedEvents(db)
	if len(fes) != 1 || fes[0].Name != "Good" {
		t.Errorf("federated events %+v", fes)
	}
	// Unblock restores it.
	db.Exec("UPDATE remote_instances SET blocked = 0")
	loadBlockedHosts(db)
	if fes, _ := listFederatedEvents(db); len(fes) != 2 {
		t.Errorf("after unblock: %d events", len(fes))
	}
}

// A validly signed activity from a blocked host is refused with 403 (so is
// its Follow); unblocked it passes.
func TestInboxRefusesBlockedHost(t *testing.T) {
	db := initDB(":memory:")
	defer db.Close()
	t.Cleanup(func() { blockedHosts.Store(nil) })
	var actor string
	srv, priv := keyServer(t, func() string { return actor })
	actor = srv.URL + "/users/eve"
	old := fedHTTPClient
	fedHTTPClient = srv.Client()
	t.Cleanup(func() { fedHTTPClient = old })

	db.Exec("INSERT INTO remote_instances (host, blocked) VALUES (?, 1)", hostOf(actor))
	loadBlockedHosts(db)
	post := func() *httptest.ResponseRecorder {
		req, _ := cavagePost(t, actor+"#main-key", priv, map[string]any{"type": "Follow", "actor": actor, "object": "https://us.example/org/folk"})
		rec := httptest.NewRecorder()
		readInboxActivity(rec, req)
		return rec
	}
	if rec := post(); rec.Code != http.StatusForbidden {
		t.Errorf("blocked: %d", rec.Code)
	}
	db.Exec("UPDATE remote_instances SET blocked = 0")
	loadBlockedHosts(db)
	if rec := post(); rec.Code != http.StatusOK { // readInboxActivity writes nothing on success
		t.Errorf("unblocked: %d", rec.Code)
	}
}
