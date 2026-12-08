package main

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func fediTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:fedi?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	for _, ddl := range []string{
		`CREATE TABLE remote_instances (host TEXT PRIMARY KEY, software TEXT NOT NULL DEFAULT '', version TEXT NOT NULL DEFAULT '',
			nodeinfo_fetched_at INTEGER NOT NULL DEFAULT 0, nodeinfo_error TEXT NOT NULL DEFAULT '', title TEXT NOT NULL DEFAULT '',
			description TEXT NOT NULL DEFAULT '', users_total INTEGER NOT NULL DEFAULT 0, users_active_month INTEGER NOT NULL DEFAULT 0,
			first_seen_at INTEGER NOT NULL DEFAULT 0, last_seen_at INTEGER NOT NULL DEFAULT 0, last_delivery_ok_at INTEGER NOT NULL DEFAULT 0,
			last_delivery_error_at INTEGER NOT NULL DEFAULT 0, last_delivery_error TEXT NOT NULL DEFAULT '',
			blocked INTEGER NOT NULL DEFAULT 0, blocked_reason TEXT NOT NULL DEFAULT '')`,
		`CREATE TABLE followers (org_id INTEGER, actor_uri TEXT, inbox_url TEXT)`,
		`CREATE TABLE tag_followers (tag_slug TEXT, actor_uri TEXT, inbox_url TEXT)`,
		`CREATE TABLE follows (actor_id INTEGER, followee_ap_id TEXT)`,
		`CREATE TABLE delivery_stats (day TEXT, host TEXT, activity_type TEXT, outcome TEXT, count INTEGER)`,
		`INSERT INTO remote_instances (host, software, version, title, last_seen_at) VALUES
			('masto.example', 'mastodon', '4.3', 'Masto', 100), ('mobi.example', 'mobilizon', '5.1', '', 50), ('broken.example', '', '', '', 0)`,
		`UPDATE remote_instances SET nodeinfo_error = 'HTTP 404', last_delivery_error_at = 10, last_delivery_error = 'remote returned 500' WHERE host = 'broken.example'`,
		`INSERT INTO followers VALUES (1, 'https://masto.example/users/a', ''), (0, 'https://masto.example/users/b', '')`,
		`INSERT INTO tag_followers VALUES ('bal-folk', 'https://masto.example/users/c', '')`,
		`INSERT INTO follows VALUES (1, 'https://mobi.example/@folk')`,
	} {
		if _, err := db.Exec(ddl); err != nil {
			t.Fatal(err)
		}
	}
	day := time.Now().UTC().Format(time.DateOnly)
	db.Exec(`INSERT INTO delivery_stats VALUES (?, 'masto.example', 'Create', '2xx', 9), (?, 'masto.example', 'Create', '5xx', 1)`, day, day)
	return db
}

func TestFediverseDirectory(t *testing.T) {
	db := fediTestDB(t)
	all, err := loadFediInstances(db, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]fediInstance{}
	for _, i := range all {
		by[i.Host] = i
	}
	m := by["masto.example"]
	if m.Followers != 2 || m.TagFollowers != 1 || m.RecentDeliveries != 10 || m.RecentFailures != 1 {
		t.Errorf("masto: %+v", m)
	}
	if by["mobi.example"].Follows != 1 || by["mobi.example"].HasErrors() {
		t.Errorf("mobi: %+v", by["mobi.example"])
	}
	if !by["broken.example"].HasErrors() {
		t.Error("broken.example has no errors")
	}
	for q, want := range map[string]string{
		"software=mobilizon": "mobi.example",
		"errors=1&sort=host": "broken.example,masto.example",
		"sort=seen":          "masto.example,mobi.example,broken.example",
	} {
		v, _ := url.ParseQuery(q)
		var hosts []string
		for _, i := range filterSortInstances(all, v) {
			hosts = append(hosts, i.Host)
		}
		if got := strings.Join(hosts, ","); got != want {
			t.Errorf("%s: %s, want %s", q, got, want)
		}
	}

	// The page renders; block, then the blocked filter; refresh queues.
	page := func(q string) string {
		req := httptest.NewRequest(http.MethodGet, "/fediverse?"+q, nil)
		rec := httptest.NewRecorder()
		fediversePageHandler(&Config{}, loadTemplates(), db)(rec, req)
		return rec.Body.String()
	}
	if body := page(""); !strings.Contains(body, "masto.example") || !strings.Contains(body, "mastodon 4.3") {
		t.Error("page lacks the hosts")
	}
	act := func(action, host string, form url.Values) {
		req := httptest.NewRequest(http.MethodPost, "/fediverse/"+host+"/"+action, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.SetPathValue("host", host)
		rec := httptest.NewRecorder()
		fediverseActionHandler(db, action)(rec, req)
		if rec.Code != http.StatusSeeOther {
			t.Errorf("%s: %d", action, rec.Code)
		}
	}
	act("block", "mobi.example", url.Values{"reason": {"spam"}})
	var blocked bool
	var reason string
	db.QueryRow("SELECT blocked, blocked_reason FROM remote_instances WHERE host='mobi.example'").Scan(&blocked, &reason)
	if !blocked || reason != "spam" {
		t.Errorf("block: %v %q", blocked, reason)
	}
	if body := page("blocked=1"); !strings.Contains(body, "mobi.example") || strings.Contains(body, "masto.example") {
		t.Error("blocked filter")
	}
	act("unblock", "mobi.example", nil)
	db.QueryRow("SELECT blocked FROM remote_instances WHERE host='mobi.example'").Scan(&blocked)
	if blocked {
		t.Error("unblock")
	}
	db.Exec("UPDATE remote_instances SET nodeinfo_fetched_at = 99 WHERE host='masto.example'")
	act("refresh", "masto.example", nil)
	var at int64
	db.QueryRow("SELECT nodeinfo_fetched_at FROM remote_instances WHERE host='masto.example'").Scan(&at)
	if at != 0 {
		t.Error("refresh not queued")
	}
}
