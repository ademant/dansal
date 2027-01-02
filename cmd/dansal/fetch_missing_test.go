package main

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestPlanMissing(t *testing.T) {
	now := int64(1_000_000)
	run := missingRun{Delivered: map[int]bool{1: true}, MaxStart: now + 1000, Filtered: []string{"cat-uid"}, Now: now, Action: missingActionFlag}
	cands := []missingCandidate{
		{ID: 1, StartTime: now + 10, MissingSince: now - 5},                          // delivered again → clear
		{ID: 2, StartTime: now + 10},                                                 // first miss → mark
		{ID: 3, StartTime: now + 10, MissingSince: now - 5},                          // second miss → flag
		{ID: 4, StartTime: now + 10, MissingSince: now - 5, Handled: true},           // already handled → nothing
		{ID: 5, StartTime: now + 5000},                                               // beyond the run's window → nothing
		{ID: 6, StartTime: now + 5000, MissingSince: now - 5},                        // beyond window, marked → clear
		{ID: 7, UID: "cat-uid-20270101", StartTime: now + 10, MissingSince: now - 5}, // category-filtered → clear
		{ID: 8, StartTime: now + 10, MissingSince: now - 5, ManualEdit: true},        // manual edit → flag
	}
	want := map[int]missingStepKind{1: missingClear, 2: missingMark, 3: missingFlag, 6: missingClear, 7: missingClear, 8: missingFlag}
	check := func(steps []missingStep, want map[int]missingStepKind) {
		t.Helper()
		got := map[int]missingStepKind{}
		for _, s := range steps {
			got[s.ID] = s.Kind
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("got %v, want %v", got, want)
		}
	}
	check(planMissing(cands, run), want)

	// cancel: the second miss cancels, except a manually edited event.
	run.Action = missingActionCancel
	want[3] = missingCancel
	check(planMissing(cands, run), want)
}

func TestMissingGuard(t *testing.T) {
	ical := FetchSource{Type: "ical"}
	for _, tc := range []struct {
		src       FetchSource
		delivered int
		counts    ImportCounts
		prev      int
		skip      bool
	}{
		{ical, 10, ImportCounts{}, 12, false},
		{ical, 0, ImportCounts{}, 12, true},           // empty feed
		{ical, 10, ImportCounts{Failed: 1}, 10, true}, // failed entries
		{ical, 4, ImportCounts{}, 10, true},           // sharp drop
		{ical, 5, ImportCounts{}, 10, false},          // half is fine
		{FetchSource{Type: "activitypub"}, 10, ImportCounts{}, 0, true},
	} {
		if got := missingGuard(tc.src, tc.delivered, tc.counts, tc.prev) != ""; got != tc.skip {
			t.Errorf("%+v: skip=%v", tc, got)
		}
	}
}

// End to end against the DB: mark, flag (with notification), reappear,
// cancel, guards and last_result, past events.
func TestReconcileMissing(t *testing.T) {
	setupDedupTestDB(t)
	var (
		notifiedMu sync.Mutex // #2416: flagged and cancelled notify from two goroutines
		notified   [][]int
	)
	old := notifyMissingEvents
	t.Cleanup(func() { notifyMissingEvents = old })
	done := make(chan struct{}, 10)
	notifyMissingEvents = func(_ FetchSource, cancelled bool, evs []missingCandidate) {
		var ids []int
		for _, e := range evs {
			ids = append(ids, e.ID)
		}
		notifiedMu.Lock()
		notified = append(notified, ids)
		notifiedMu.Unlock()
		done <- struct{}{}
	}
	db.Exec(`INSERT INTO fetch_sources (id, url, type, tags) VALUES (9, 'https://folk.example/cal.ics', 'ical', '[]')`)
	src, err := scanFetchSource(db.QueryRow("SELECT " + fetchSourceCols + " FROM fetch_sources WHERE id = 9"))
	if err != nil {
		t.Fatal(err)
	}
	if src.MissingAction != missingActionFlag {
		t.Fatalf("default missing_action = %q", src.MissingAction)
	}
	start := time.Now().Add(48 * time.Hour).Truncate(time.Hour)
	var all []Event
	for i := range 4 {
		var counts ImportCounts
		r := *apTestEvent(fmt.Sprintf("Bal %d", i), start.Add(time.Duration(i)*24*time.Hour))
		r.Location = EventLocationRequest{Location: fmt.Sprintf("Saal %d", i), Town: "Bremen"}
		r.UID, r.FetchSourceID, r.Source = fmt.Sprintf("uid-%d", i), 9, src.URL
		evs, err := importSingleEvent(db, r, nil, "", &counts, &all)
		if err != nil || len(evs) != 1 {
			t.Fatal(err)
		}
	}
	// A re-import of an unchanged event still returns it (it counts as delivered).
	{
		var counts ImportCounts
		var again []Event
		r := *apTestEvent("Bal 0", start)
		r.Location = EventLocationRequest{Location: "Saal 0", Town: "Bremen"}
		r.UID, r.FetchSourceID, r.Source = "uid-0", 9, src.URL
		importSingleEvent(db, r, nil, "", &counts, &again)
		if len(again) != 1 || again[0].ID != all[0].ID {
			t.Fatalf("unchanged re-import returned %v", again)
		}
	}
	db.Exec("UPDATE fetch_sources SET last_event_count = 0 WHERE id = 9")
	state := func(id int) (since int64, handled, cancelled bool) {
		db.QueryRow("SELECT COALESCE(source_missing_since,0), source_missing_handled, is_cancelled FROM events WHERE id = ?", id).Scan(&since, &handled, &cancelled)
		return
	}
	// Run 1: event 1 missing (event 3, the latest, delivered so 1 is in window).
	delivered := []Event{all[0], all[2], all[3]}
	reconcileMissing(src, delivered, ImportCounts{})
	if since, handled, _ := state(all[1].ID); since == 0 || handled {
		t.Fatalf("run 1: since=%d handled=%v", since, handled)
	}
	// Run 2: still missing → flagged and notified.
	reconcileMissing(src, delivered, ImportCounts{})
	waitDone(t, done)
	if _, handled, cancelled := state(all[1].ID); !handled || cancelled {
		t.Errorf("run 2: handled=%v cancelled=%v", handled, cancelled)
	}
	notifiedMu.Lock()
	got := notified
	notifiedMu.Unlock()
	if len(got) != 1 || got[0][0] != all[1].ID {
		t.Errorf("notified %v", got)
	}
	// Run 3: reappears → cleared.
	reconcileMissing(src, all, ImportCounts{})
	if since, handled, _ := state(all[1].ID); since != 0 || handled {
		t.Errorf("run 3: since=%d handled=%v", since, handled)
	}

	// cancel mode: two misses cancel; a manually edited event is only flagged.
	db.Exec("UPDATE fetch_sources SET missing_action = 'cancel' WHERE id = 9")
	src.MissingAction = missingActionCancel
	db.Exec(`INSERT INTO users (id, email, role, email_verified) VALUES (1, 'admin@example.org', 'admin', 1)`)
	if _, err := db.Exec("UPDATE events SET changed_by_id = 1 WHERE id = ?", all[2].ID); err != nil {
		t.Fatal(err)
	}
	delivered = []Event{all[0], all[3]}
	reconcileMissing(src, delivered, ImportCounts{})
	reconcileMissing(src, delivered, ImportCounts{})
	waitDone(t, done)
	waitDone(t, done)
	if _, handled, cancelled := state(all[1].ID); !handled || !cancelled {
		t.Errorf("cancel mode: handled=%v cancelled=%v", handled, cancelled)
	}
	if _, handled, cancelled := state(all[2].ID); !handled || cancelled {
		t.Errorf("manual edit: handled=%v cancelled=%v", handled, cancelled)
	}

	// Out of window: the run's latest start is event 0, so event 3 is out of reach.
	reconcileMissing(src, []Event{all[0]}, ImportCounts{}) // 1 of the previous 2: not a sharp drop
	if since, _, _ := state(all[3].ID); since != 0 {
		t.Errorf("event beyond the run's window marked")
	}

	// Guard: a sharp drop is recorded in last_result.
	db.Exec("UPDATE fetch_sources SET last_event_count = 40 WHERE id = 9")
	reconcileMissing(src, []Event{all[0]}, ImportCounts{})
	recordFetchResult(src, 1, nil)
	var lr string
	db.QueryRow("SELECT last_result FROM fetch_sources WHERE id = 9").Scan(&lr)
	if lr != "1; missing check skipped: sharp drop (1 events, previous run 40)" {
		t.Errorf("last_result = %q", lr)
	}

	// Past events: marks cleared silently.
	db.Exec("UPDATE events SET start_time = ?, source_missing_since = 5 WHERE id = ?", time.Now().Add(-time.Hour).Unix(), all[3].ID)
	reconcileMissing(src, []Event{all[0]}, ImportCounts{})
	if since, _, _ := state(all[3].ID); since != 0 {
		t.Errorf("past event still marked")
	}
}

func TestICalCategoryFilterRecordsUID(t *testing.T) {
	src := FetchSource{CategoryFilter: []string{"balfolk"}}
	body := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:yoga-1\r\nSUMMARY:Yoga\r\nCATEGORIES:yoga\r\nDTSTART:20300101T100000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	rep := &icalParseReport{}
	reqs, err := parseICalBody([]byte(body), src, rep)
	if err != nil {
		t.Fatal(err)
	}
	if len(reqs) != 0 || len(rep.Filtered) != 1 || rep.Filtered[0] != "yoga-1" {
		t.Errorf("reqs=%d filtered=%v", len(reqs), rep.Filtered)
	}
}

func waitDone(t *testing.T, done chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("no notification")
	}
}
