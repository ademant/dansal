package main

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// #2026: review mode, publishing, sticky rejection, auto mode unchanged.
func TestFetchSourceReviewMode(t *testing.T) {
	setupDedupTestDB(t)
	db.Exec(`INSERT INTO fetch_sources (id, url, type, publish_mode) VALUES (9, 'https://review.test/cal.ics', 'ical', 'review'),
		(10, 'https://auto.test/cal.ics', 'ical', 'auto')`)
	start := time.Date(2030, 3, 1, 19, 0, 0, 0, time.UTC)
	req := func(src int, uid, title string, slm int64) EventCreateRequest {
		return EventCreateRequest{
			EventWriteRequest: EventWriteRequest{Title: title, StartTime: start.Format(time.RFC3339), EndTime: start.Add(2 * time.Hour).Format(time.RFC3339)},
			UID:               uid, FetchSourceID: src, Source: "https://feed.test/", SourceLastModified: slm,
		}
	}
	importOne := func(r EventCreateRequest) Event {
		t.Helper()
		var counts ImportCounts
		var all []Event
		evs, err := importSingleEvent(db, r, nil, "", &counts, &all)
		if err != nil || len(evs) != 1 {
			t.Fatalf("import %s: %v %v", r.UID, evs, err)
		}
		return evs[0]
	}
	state := func(id int) (published, rejected bool) {
		db.QueryRow("SELECT is_published, import_rejected FROM events WHERE id = ?", id).Scan(&published, &rejected)
		return
	}
	awaiting := func() []int {
		rows, _ := db.Query("SELECT e.id FROM events e WHERE 1=1" + importReviewFilter("awaiting") + " ORDER BY e.id")
		defer rows.Close()
		var ids []int
		for rows.Next() {
			var id int
			rows.Scan(&id)
			ids = append(ids, id)
		}
		return ids
	}

	// auto mode unchanged.
	auto := importOne(req(10, "auto-1", "Auto bal", 1000))
	if p, _ := state(auto.ID); !p {
		t.Error("auto mode: event not published")
	}

	// review mode: unpublished, in the review list.
	ev := importOne(req(9, "rev-1", "Review bal", 1000))
	if p, _ := state(ev.ID); p {
		t.Fatal("review mode: new event published")
	}
	if got := awaiting(); len(got) != 1 || got[0] != ev.ID {
		t.Fatalf("awaiting = %v, want [%d]", got, ev.ID)
	}

	// Publish it; a feed update afterwards keeps it published (normal path).
	db.Exec("UPDATE events SET is_published=1, import_rejected=0, changed_at=0 WHERE id=?", ev.ID)
	importOne(req(9, "rev-1", "Review bal (updated)", 2000))
	if p, _ := state(ev.ID); !p {
		t.Error("feed update unpublished a published event")
	}

	// Reject through the API, then re-import a newer revision: stays rejected.
	rr := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/api/v1/events/"+strconv.Itoa(ev.ID)+"/reject", nil)
	r.SetPathValue("id", strconv.Itoa(ev.ID))
	r.Header.Set("X-User-Role", RoleAdmin)
	rejectEventHandler(rr, r)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("reject: %d %s", rr.Code, rr.Body)
	}
	for _, slm := range []int64{3000, 4000} {
		db.Exec("UPDATE events SET changed_at=0 WHERE id=?", ev.ID)
		got := importOne(req(9, "rev-1", "Review bal v"+strconv.FormatInt(slm, 10), slm))
		if got.ID != ev.ID {
			t.Fatalf("re-import created event %d, want %d", got.ID, ev.ID)
		}
	}
	// Merge path too (manual edit older than the source).
	db.Exec("UPDATE events SET changed_at=4500 WHERE id=?", ev.ID)
	importOne(req(9, "rev-1", "Review bal merged", 5000))
	if p, rej := state(ev.ID); p || !rej {
		t.Errorf("after re-imports: published=%v rejected=%v, want unpublished+rejected", p, rej)
	}
	if len(awaiting()) != 0 {
		t.Error("rejected event still awaiting review")
	}
	var title string
	db.QueryRow("SELECT title FROM events WHERE id=?", ev.ID).Scan(&title)
	if title != "Review bal merged" {
		t.Errorf("field updates of a rejected event not applied: %q", title)
	}

	// Non-admins can't reject.
	rr = httptest.NewRecorder()
	r = httptest.NewRequest("DELETE", "/api/v1/events/1/reject", nil)
	r.SetPathValue("id", "1")
	r.Header.Set("X-User-Role", RoleUser)
	rejectEventHandler(rr, r)
	if rr.Code != http.StatusForbidden {
		t.Errorf("user reject: %d", rr.Code)
	}
}

// One notice per review-mode run with new events, none otherwise.
func TestNoteReviewRun(t *testing.T) {
	calls := make(chan int, 5)
	old := notifyReviewImports
	notifyReviewImports = func(_ FetchSource, n int) { calls <- n }
	t.Cleanup(func() { notifyReviewImports = old })
	noteReviewRun(FetchSource{PublishMode: publishModeReview}, ImportCounts{New: 3, Updated: 2})
	noteReviewRun(FetchSource{PublishMode: publishModeReview}, ImportCounts{Updated: 4})
	noteReviewRun(FetchSource{PublishMode: publishModeAuto}, ImportCounts{New: 2})
	select {
	case n := <-calls:
		if n != 3 {
			t.Errorf("notice count %d, want 3", n)
		}
	case <-time.After(time.Second):
		t.Fatal("no notice")
	}
	select {
	case n := <-calls:
		t.Errorf("unexpected second notice (%d)", n)
	case <-time.After(100 * time.Millisecond):
	}
}

// The 'activitypub' type is accepted after migrating a table with the old
// CHECK, and no column is lost (#2024).
func TestMigrateFetchSourcesActivityPubType(t *testing.T) {
	setupDedupTestDB(t)
	var schema string
	db.QueryRow("SELECT sql FROM sqlite_master WHERE name='fetch_sources'").Scan(&schema)
	old := strings.Replace(schema, ",'activitypub'", "", 1)
	if old == schema {
		t.Fatal("fresh schema lacks activitypub")
	}
	db.Exec("DROP TABLE fetch_sources")
	if _, err := db.Exec(old); err != nil {
		t.Fatal(err)
	}
	db.Exec(`INSERT INTO fetch_sources (url, type, licence, publish_mode, max_past_days) VALUES ('https://a.test', 'ical', 'CC-BY', 'review', 7)`)
	if _, err := db.Exec(`INSERT INTO fetch_sources (url, type) VALUES ('https://ap.test/x', 'activitypub')`); err == nil {
		t.Fatal("old CHECK accepted activitypub")
	}
	migrateDB()
	if _, err := db.Exec(`INSERT INTO fetch_sources (url, type) VALUES ('https://ap.test/x', 'activitypub')`); err != nil {
		t.Fatalf("after migrate: %v", err)
	}
	var licence, mode string
	var past int
	db.QueryRow("SELECT licence, publish_mode, max_past_days FROM fetch_sources WHERE url='https://a.test'").Scan(&licence, &mode, &past)
	if licence != "CC-BY" || mode != "review" || past != 7 {
		t.Errorf("columns after migrate: %q %q %d", licence, mode, past)
	}
}
