package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func annEvent(id, org int, start, created time.Time, tags ...string) Event {
	o := org
	return Event{ID: id, Title: fmt.Sprintf("E%d", id), OrganizationID: &o, IsPublished: true,
		StartTime: start.UTC().Format(time.RFC3339), CreatedAt: created.UTC().Format("2006-01-02 15:04:05"), Tags: tags}
}

func annKeys(plan []apAnnounceAction) []string {
	var out []string
	for _, a := range plan {
		out = append(out, fmt.Sprintf("%d>%d", a.Event.ID, a.Audience))
	}
	return out
}

// TestPlanAPAnnounce covers #2387's rules: org followers at once for events
// created after the rollout marker, otherwise like the relay/tag followers
// only within ap_announce_days; per-audience cap, earliest first; no
// announcement for started or cancelled events; opt-out; already delivered.
func TestPlanAPAnnounce(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	since := now.Add(-day) // marker: yesterday
	old, fresh := now.Add(-30*day), now.Add(-time.Hour)
	base := func() apAnnounceState {
		return apAnnounceState{
			Now: now, Since: since, Days: 60, Cap: 0, Relay: true,
			Delivered: func(int, int) bool { return false },
			HasActor:  func(int) bool { return true },
			Shares:    func(int) bool { return true },
		}
	}
	cancelled := annEvent(9, 1, now.Add(5*day), fresh)
	cancelled.IsCancelled = true
	noOrg := annEvent(10, 1, now.Add(5*day), fresh)
	noOrg.OrganizationID = nil

	for _, tc := range []struct {
		name   string
		events []Event
		mod    func(*apAnnounceState)
		want   []string
	}{
		{"inside the notice period: org, relay, tags",
			[]Event{annEvent(1, 7, now.Add(10*day), old, "bal-folk")}, nil,
			[]string{"1>7", "1>0", "1>-1"}},
		{"outside, old event: nothing yet",
			[]Event{annEvent(1, 7, now.Add(90*day), old, "bal-folk")}, nil, nil},
		{"outside, new event: org followers at once, no relay",
			[]Event{annEvent(1, 7, now.Add(90*day), fresh, "bal-folk")}, nil, []string{"1>7"}},
		{"created exactly at the marker counts as new",
			[]Event{annEvent(1, 7, now.Add(90*day), since)}, nil, []string{"1>7"}},
		{"ap_announce_days 0: no limit",
			[]Event{annEvent(1, 7, now.Add(400*day), old)}, func(s *apAnnounceState) { s.Days = 0 },
			[]string{"1>7", "1>0"}},
		{"started or unparseable: nothing",
			[]Event{annEvent(1, 7, now.Add(-time.Minute), fresh), {ID: 2, OrganizationID: noOrg.OrganizationID, StartTime: "soon"}}, nil, nil},
		{"cancelled, never delivered: nothing", []Event{cancelled}, nil, nil},
		{"no org: nothing", []Event{noOrg}, nil, nil},
		{"no actor: no Create, no boost; tags still go",
			[]Event{annEvent(1, 7, now.Add(5*day), old, "bal-folk")}, func(s *apAnnounceState) { s.HasActor = func(int) bool { return false } },
			[]string{"1>-1"}},
		{"no relay actor: org only",
			[]Event{annEvent(1, 7, now.Add(5*day), old, "bal-folk")}, func(s *apAnnounceState) { s.Relay = false },
			[]string{"1>7"}},
		{"opted out: org only",
			[]Event{annEvent(1, 7, now.Add(5*day), old, "bal-folk")}, func(s *apAnnounceState) { s.Shares = func(int) bool { return false } },
			[]string{"1>7"}},
		{"already delivered everywhere",
			[]Event{annEvent(1, 7, now.Add(5*day), old, "bal-folk")}, func(s *apAnnounceState) { s.Delivered = func(int, int) bool { return true } },
			nil},
		{"relay done, org not yet",
			[]Event{annEvent(1, 7, now.Add(5*day), old)}, func(s *apAnnounceState) { s.Delivered = func(_, a int) bool { return a == 0 } },
			[]string{"1>7"}},
		{"cap per audience, earliest start first",
			[]Event{
				annEvent(4, 7, now.Add(4*day), old), annEvent(1, 7, now.Add(1*day), old),
				annEvent(3, 7, now.Add(3*day), old), annEvent(2, 7, now.Add(2*day), old),
				annEvent(5, 8, now.Add(9*day), old),
			}, func(s *apAnnounceState) { s.Cap = 3 },
			// org 7: 1,2,3; relay: 1,2,3; org 8 has its own cap: 5
			[]string{"1>7", "1>0", "2>7", "2>0", "3>7", "3>0", "5>8"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := base()
			if tc.mod != nil {
				tc.mod(&st)
			}
			got := annKeys(planAPAnnounce(tc.events, st))
			if strings.Join(got, " ") != strings.Join(tc.want, " ") {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// The remainder of a capped run goes out in the next run; nothing twice.
func TestPlanAPAnnounceDrainsQueue(t *testing.T) {
	now := time.Now()
	var events []Event
	for i := 1; i <= 7; i++ {
		events = append(events, annEvent(i, 7, now.Add(time.Duration(i)*24*time.Hour), now.Add(-90*24*time.Hour)))
	}
	done := map[[2]int]bool{}
	st := apAnnounceState{Now: now, Since: now, Days: 60, Cap: 3, Relay: false,
		Delivered: func(e, a int) bool { return done[[2]int{e, a}] },
		HasActor:  func(int) bool { return true }, Shares: func(int) bool { return true }}
	var runs [][]string
	for range 4 {
		plan := planAPAnnounce(events, st)
		runs = append(runs, annKeys(plan))
		for _, a := range plan {
			done[[2]int{a.Event.ID, a.Audience}] = true
		}
	}
	want := "[[1>7 2>7 3>7] [4>7 5>7 6>7] [7>7] []]"
	if got := fmt.Sprint(runs); got != want {
		t.Errorf("runs %s, want %s", got, want)
	}
}

func TestPlanIndexNowBatched(t *testing.T) {
	now := time.Now()
	evs := []Event{annEvent(1, 7, now.Add(time.Hour), now), annEvent(2, 7, now.Add(time.Hour), now), annEvent(3, 7, now.Add(-time.Hour), now)}
	evs[1].IsCancelled = true
	ids, marks := planIndexNow(evs, now, func(e, s int) bool { return e == 1 && s == indexNowPublishedSentinel })
	if fmt.Sprint(ids) != "[2]" || len(marks) != 2 {
		t.Errorf("ids %v marks %v: want [2] with published+cancelled marks", ids, marks)
	}
}

// End to end: more than one API page of upcoming events, the rollout marker
// set on the first run, the per-run cap, one IndexNow ping per run, and
// nothing sent twice over several runs.
func TestPollAndDeliverAnnounceWindow(t *testing.T) {
	db := initDB(filepath.Join(t.TempDir(), "web.db"))
	defer db.Close()
	siteCfg = newSiteSettingsCache(db)
	db.Exec("INSERT INTO site_settings (key, value) VALUES ('indexnow_key', 'k')")
	const orgID = 3
	if _, err := ensureActor(db, orgID, "folk"); err != nil {
		t.Fatal(err)
	}
	relay, err := ensureRelayActor(db, "relay")
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	got := map[string][]string{}
	inbox := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var a struct {
			Type   string
			Object json.RawMessage
		}
		json.Unmarshal(body, &a)
		mu.Lock()
		got[r.URL.Path] = append(got[r.URL.Path], a.Type)
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer inbox.Close()
	oldHTTP := fedHTTPClient
	fedHTTPClient = inbox.Client()
	t.Cleanup(func() { fedHTTPClient = oldHTTP })

	var pings [][]int
	oldPing := indexNowPing
	indexNowPing = func(_, _ string, ids []int) { mu.Lock(); pings = append(pings, ids); mu.Unlock() }
	t.Cleanup(func() { indexNowPing = oldPing })

	// 1,005 upcoming events (two API pages), one a day from tomorrow, all
	// created long before this version: only the first 60 days are due.
	now := time.Now()
	var events []map[string]any
	for i := 1; i <= 1005; i++ {
		events = append(events, map[string]any{"id": i, "title": "Bal " + strconv.Itoa(i), "organization_id": orgID, "is_published": true,
			"start_time": now.Add(time.Duration(i)*24*time.Hour - time.Hour).UTC().Format(time.RFC3339),
			"created_at": now.Add(-400 * 24 * time.Hour).UTC().Format(time.RFC3339)})
	}
	var fresh map[string]any
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/organizations"):
			json.NewEncoder(w).Encode([]map[string]any{{"id": orgID, "name": "Folk"}})
		case r.URL.Path == "/api/v1/events":
			all := events
			if fresh != nil {
				all = append(append([]map[string]any{}, events...), fresh)
			}
			limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
			if limit == 0 {
				limit = 100
			}
			page := all[min(offset, len(all)):min(offset+limit, len(all))]
			json.NewEncoder(w).Encode(page)
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	client := &DansalClient{BaseURL: api.URL, HTTP: api.Client()}
	addFollower(db, orgID, inbox.URL+"/users/o", inbox.URL+"/org/inbox")
	addFollower(db, relay.OrgID, inbox.URL+"/users/r", inbox.URL+"/relay/inbox")
	cfg := &Config{Domain: "example.test", RelayActorName: "relay", APAnnounceDays: 60}

	run := func() {
		got = map[string][]string{}
		pollAndDeliver(cfg, db, client, relay)
		time.Sleep(20 * time.Millisecond) // the IndexNow goroutine
	}
	run()
	if n := len(got["/org/inbox"]); n != apAnnounceCapPerRun {
		t.Errorf("first run: org followers got %d, want the cap %d (no burst)", n, apAnnounceCapPerRun)
	}
	if n := len(got["/relay/inbox"]); n != apAnnounceCapPerRun {
		t.Errorf("first run: relay got %d, want %d", n, apAnnounceCapPerRun)
	}
	mu.Lock()
	if len(pings) != 1 || len(pings[0]) != 1005 {
		t.Errorf("IndexNow: %d calls, first with %d IDs; want one call with all 1005", len(pings), len(pings[0]))
	}
	pings = nil
	mu.Unlock()
	if getSiteSetting(db, apAnnounceSinceKey) == "" {
		t.Error("rollout marker not stored")
	}

	// Drain the backlog: 60 events at 3 per run.
	for range 25 {
		run()
	}
	var delivered []int
	rows, _ := db.Query("SELECT event_id FROM delivered WHERE org_id = ?", orgID)
	for rows.Next() {
		var id int
		rows.Scan(&id)
		delivered = append(delivered, id)
	}
	rows.Close()
	sort.Ints(delivered)
	if len(delivered) != 60 || delivered[0] != 1 || delivered[59] != 60 {
		t.Errorf("org deliveries after draining: %d (%v…), want events 1–60", len(delivered), delivered[:min(5, len(delivered))])
	}
	mu.Lock()
	if len(pings) != 0 {
		t.Errorf("IndexNow pinged again: %v", pings)
	}
	mu.Unlock()

	// A new event 200 days ahead, created now: its org's followers get it on
	// the next run, the relay only within the notice period.

	fresh = map[string]any{"id": 5000, "title": "New bal", "organization_id": orgID, "is_published": true,
		"start_time": now.Add(200 * 24 * time.Hour).UTC().Format(time.RFC3339), "created_at": time.Now().UTC().Format(time.RFC3339)}
	run()
	if g := got["/org/inbox"]; len(g) != 1 || g[0] != "Create" {
		t.Errorf("new event 200 days ahead: org followers got %v, want one Create", g)
	}
	if g := got["/relay/inbox"]; len(g) != 0 {
		t.Errorf("new event outside the notice period boosted: %v", g)
	}
	run()
	if len(got["/org/inbox"])+len(got["/relay/inbox"]) != 0 {
		t.Errorf("second run sent again: %v", got)
	}
}
