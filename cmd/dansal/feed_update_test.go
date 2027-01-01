package main

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"
)

const feedSrc = "https://feed.example/events.json"

// feedIn is a feed entry from source 1 (no change date unless set).
func feedIn(uid, title string, start int64) EventInput {
	return EventInput{
		Title: title, Description: "Beschreibung", StartTime: start, EndTime: start + 3*3600,
		UID: uid, URL: "https://feed.example/e/" + uid, Source: feedSrc, FetchSourceID: 1, IsPublished: true,
	}
}

// feedReq is in as the preview sees it.
func feedReq(in EventInput) EventCreateRequest {
	ts := func(u int64) string { return time.Unix(u, 0).UTC().Format(time.RFC3339) }
	return EventCreateRequest{
		UID: in.UID, Source: in.Source, FetchSourceID: in.FetchSourceID,
		EventWriteRequest: EventWriteRequest{Title: in.Title, Description: in.Description, URL: in.URL,
			StartTime: ts(in.StartTime), EndTime: ts(in.EndTime)},
	}
}

func setupFeedTest(t *testing.T) {
	t.Helper()
	setupDedupTestDB(t)
	if _, err := db.Exec("INSERT INTO fetch_sources (id, url, type) VALUES (1, ?, 'json')", feedSrc); err != nil {
		t.Fatal(err)
	}
}

func mustImport(t *testing.T, in EventInput, want string) int {
	t.Helper()
	id, _, outcome, err := insertEvent(db, in)
	if err != nil {
		t.Fatalf("insertEvent(%q): %v", in.Title, err)
	}
	if outcome != want {
		t.Fatalf("insertEvent(%q) outcome = %s, want %s", in.Title, outcome, want)
	}
	return id
}

type storedEvent struct {
	Title, Description, UID, Hash string
	Start, ChangedAt              int64
	PrevStart                     sql.NullInt64
}

func readStored(t *testing.T, id int) storedEvent {
	t.Helper()
	var s storedEvent
	if err := db.QueryRow(`SELECT title, COALESCE(description,''), COALESCE(uid,''), source_hash, start_time,
		COALESCE(changed_at,0), previous_start_time FROM events WHERE id = ?`, id).
		Scan(&s.Title, &s.Description, &s.UID, &s.Hash, &s.Start, &s.ChangedAt, &s.PrevStart); err != nil {
		t.Fatal(err)
	}
	return s
}

func personEdit(t *testing.T, id int, title string) {
	t.Helper()
	if _, err := db.Exec("UPDATE events SET title = ?, changed_at = ?, changed_by = 'Anna' WHERE id = ?",
		title, time.Now().Unix(), id); err != nil {
		t.Fatal(err)
	}
}

// #2394: a feed without a change date.
func TestFeedWithoutChangeDate(t *testing.T) {
	start := time.Now().Add(14 * 24 * time.Hour).Truncate(time.Hour).Unix()

	t.Run("same content is unchanged and writes nothing", func(t *testing.T) {
		setupFeedTest(t)
		id := mustImport(t, feedIn("a", "Bal", start), outcomeNew)
		db.Exec("UPDATE events SET changed_at = 100 WHERE id = ?", id)
		before := readStored(t, id)
		if before.Hash == "" {
			t.Fatal("insert stored no source_hash")
		}
		mustImport(t, feedIn("a", "Bal", start), outcomeUnchanged)
		mustImport(t, feedIn("a", "Bal", start), outcomeUnchanged)
		if after := readStored(t, id); after != before {
			t.Fatalf("row changed: %+v -> %+v", before, after)
		}
	})

	t.Run("new start and title update an event nobody edited", func(t *testing.T) {
		setupFeedTest(t)
		id := mustImport(t, feedIn("a", "Bal", start), outcomeNew)
		db.Exec("UPDATE events SET changed_at = 100 WHERE id = ?", id) // the old import stamp
		in := feedIn("a", "Bal mit Band", start+3600)
		mustImport(t, in, outcomeUpdated)
		s := readStored(t, id)
		if s.Title != "Bal mit Band" || s.Start != start+3600 {
			t.Fatalf("not updated: %+v", s)
		}
		if s.PrevStart.Valid { // 1 h is below rescheduleThresholdSeconds
			t.Fatalf("previous_start_time = %v, want none", s.PrevStart)
		}
		if s.Hash != feedFieldsOf(in).hash() {
			t.Fatal("hash not stored")
		}
		mustImport(t, in, outcomeUnchanged)
	})

	t.Run("an edit by a person is kept", func(t *testing.T) {
		setupFeedTest(t)
		id := mustImport(t, feedIn("a", "Bal", start), outcomeNew)
		personEdit(t, id, "Bal (von Hand)")
		mustImport(t, feedIn("a", "Bal neu", start), outcomeUnchanged)
		if s := readStored(t, id); s.Title != "Bal (von Hand)" {
			t.Fatalf("edit overwritten: %q", s.Title)
		}
	})

	t.Run("an empty feed description keeps the stored one", func(t *testing.T) {
		setupFeedTest(t)
		id := mustImport(t, feedIn("a", "Bal", start), outcomeNew)
		in := feedIn("a", "Bal!", start)
		in.Description = ""
		mustImport(t, in, outcomeUpdated)
		if s := readStored(t, id); s.Description != "Beschreibung" || s.Title != "Bal!" {
			t.Fatalf("got %+v", s)
		}
	})

	t.Run("hand-set tags, publish state and venue stay", func(t *testing.T) {
		setupFeedTest(t)
		res, _ := db.Exec("INSERT INTO locations (location) VALUES ('Saal')")
		loc, _ := res.LastInsertId()
		id := mustImport(t, feedIn("a", "Bal", start), outcomeNew)
		db.Exec("UPDATE events SET is_published = 0, location_id = ? WHERE id = ?", loc, id)
		mustImport(t, feedIn("a", "Bal neu", start), outcomeUpdated)
		var pub bool
		var gotLoc int64
		db.QueryRow("SELECT is_published, COALESCE(location_id,0) FROM events WHERE id = ?", id).Scan(&pub, &gotLoc)
		if pub || gotLoc != loc {
			t.Fatalf("is_published=%v location=%d, want false/%d", pub, gotLoc, loc)
		}
	})

	t.Run("first run with no stored hash", func(t *testing.T) {
		setupFeedTest(t)
		// Same content, nobody edited: store the hash only.
		id := mustImport(t, feedIn("a", "Bal", start), outcomeNew)
		db.Exec("UPDATE events SET source_hash = '', changed_at = 100 WHERE id = ?", id)
		mustImport(t, feedIn("a", "Bal", start), outcomeUnchanged)
		if s := readStored(t, id); s.Hash == "" || s.ChangedAt != 100 {
			t.Fatalf("got %+v", s)
		}
		// Different content, nobody edited: update.
		db.Exec("UPDATE events SET source_hash = '' WHERE id = ?", id)
		mustImport(t, feedIn("a", "Bal 2", start), outcomeUpdated)
		// Person-edited: store the hash, keep the edit.
		personEdit(t, id, "Handarbeit")
		db.Exec("UPDATE events SET source_hash = '' WHERE id = ?", id)
		mustImport(t, feedIn("a", "Bal 3", start), outcomeUnchanged)
		s := readStored(t, id)
		if s.Title != "Handarbeit" || s.Hash != feedFieldsOf(feedIn("a", "Bal 3", start)).hash() {
			t.Fatalf("got %+v", s)
		}
	})

	t.Run("automatic writers are no person", func(t *testing.T) {
		setupFeedTest(t)
		id := mustImport(t, feedIn("a", "Bal", start), outcomeNew)
		stampEvent(id, 0)
		mustImport(t, feedIn("a", "Bal neu", start), outcomeUpdated)
	})
}

// #2394/#2389: a feed with a change date behaves as before.
func TestFeedWithChangeDate(t *testing.T) {
	setupFeedTest(t)
	start := time.Now().Add(14 * 24 * time.Hour).Truncate(time.Hour).Unix()
	in := feedIn("a", "Bal", start)
	in.SourceLastModified = 1000
	id := mustImport(t, in, outcomeNew)

	in.Title = "Bal (older)"
	mustImport(t, in, outcomeUnchanged) // equal date
	in.SourceLastModified = 900
	mustImport(t, in, outcomeUnchanged) // older
	in.SourceLastModified = 2000
	in.Title = "Bal neu"
	mustImport(t, in, outcomeUpdated)
	if s := readStored(t, id); s.Title != "Bal neu" {
		t.Fatalf("title %q", s.Title)
	}

	// A manual edit newer than the feed's date survives.
	personEdit(t, id, "Von Hand")
	in.SourceLastModified = time.Now().Add(-time.Hour).Unix()
	in.Title = "Feed"
	mustImport(t, in, outcomeUnchanged)
	if s := readStored(t, id); s.Title != "Von Hand" {
		t.Fatalf("edit lost: %q", s.Title)
	}
}

// #2389: a feed that re-dates an old post under its old ID.
func TestReusedFeedUID(t *testing.T) {
	now := time.Now()
	past := now.Add(-30 * 24 * time.Hour).Truncate(time.Hour).Unix()
	future := now.Add(30 * 24 * time.Hour).Truncate(time.Hour).Unix()

	t.Run("past event keeps its data, new date is a new event", func(t *testing.T) {
		setupFeedTest(t)
		oldID := mustImport(t, feedIn("tec-5", "Bal", past), outcomeNew)
		before := readStored(t, oldID)

		req := feedReq(feedIn("tec-5", "Bal", future))
		if got := previewDuplicateStatus(req); got != "new" {
			t.Fatalf("preview = %q, want new", got)
		}

		newID := mustImport(t, feedIn("tec-5", "Bal", future), outcomeNew)
		if newID == oldID {
			t.Fatal("same id")
		}
		after := readStored(t, oldID)
		if want := fmt.Sprintf("tec-5#%d", past); after.UID != want {
			t.Fatalf("old uid = %q, want %q", after.UID, want)
		}
		after.UID, before.UID = "", ""
		if after != before {
			t.Fatalf("old row changed: %+v -> %+v", before, after)
		}
		if s := readStored(t, newID); s.UID != "tec-5" {
			t.Fatalf("new uid = %q", s.UID)
		}

		// Re-import: the new event, unchanged, no third row.
		mustImport(t, feedIn("tec-5", "Bal", future), outcomeUnchanged)
		var n int
		db.QueryRow("SELECT COUNT(*) FROM events").Scan(&n)
		if n != 2 {
			t.Fatalf("%d events, want 2", n)
		}
		if got := previewDuplicateStatus(req); got != "exists" {
			t.Fatalf("preview after import = %q, want exists", got)
		}
	})

	t.Run("an upcoming event that moves is a reschedule", func(t *testing.T) {
		setupFeedTest(t)
		id := mustImport(t, feedIn("tec-6", "Bal", future), outcomeNew)
		later := future + 7*24*3600
		req := feedReq(feedIn("tec-6", "Bal", later))
		if got := previewDuplicateStatus(req); got != "updated" {
			t.Fatalf("preview = %q, want updated", got)
		}
		if got := mustImport(t, feedIn("tec-6", "Bal", later), outcomeUpdated); got != id {
			t.Fatalf("id %d, want %d", got, id)
		}
		if s := readStored(t, id); s.Start != later || s.PrevStart.Int64 != future {
			t.Fatalf("got %+v", s)
		}
	})

	t.Run("a manual create is never a reused ID", func(t *testing.T) {
		stored := ExistingEvent{StartTime: past, EndTime: past + 3600}
		if reusedUID(stored, future, 0, now.Unix()) {
			t.Fatal("manual create treated as reused")
		}
		if !reusedUID(stored, future, 1, now.Unix()) {
			t.Fatal("feed reuse not seen")
		}
		if reusedUID(stored, past-3600, 1, now.Unix()) {
			t.Fatal("past new date treated as reused")
		}
	})
}

// #2389: TEC JSON with a byte order mark and modified_utc.
func TestTECJSONBOMAndModified(t *testing.T) {
	start := time.Now().Add(10 * 24 * time.Hour).UTC().Format("2006-01-02 15:04:05")
	body := "\ufeff" + `{"events":[{"id":5,"title":"Bal","start_date":"` + start + `","timezone":"UTC","modified_utc":"2026-12-01 10:30:00"},
		{"id":6,"title":"Bal 2","start_date":"` + start + `","timezone":"UTC","modified_utc":"kaputt"}],"total_pages":1}`
	if !strings.HasPrefix(body, "\xef\xbb\xbf") {
		t.Fatal("test body has no BOM")
	}
	reqs, err := parseTECJSONToRequests([]byte(body), FetchSource{ID: 1, URL: "https://tec.example/wp-json/tribe/events/v1/events"})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(reqs) != 2 {
		t.Fatalf("%d requests", len(reqs))
	}
	want := time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC).Unix()
	if reqs[0].SourceLastModified != want {
		t.Fatalf("modified = %d, want %d", reqs[0].SourceLastModified, want)
	}
	if reqs[1].SourceLastModified != 0 {
		t.Fatalf("unparseable modified = %d, want 0", reqs[1].SourceLastModified)
	}
	if got := stripBOM([]byte("{}")); string(got) != "{}" {
		t.Fatal("stripBOM changed a body without BOM")
	}
}

// #2394 v77: the column exists on a fresh install and comes back via the safety net.
func TestSmokeMigrationSourceHash(t *testing.T) {
	setupDedupTestDB(t)
	has := func() bool {
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='source_hash'").Scan(&n)
		return n == 1
	}
	if !has() {
		t.Fatal("fresh install lacks source_hash")
	}
	if _, err := db.Exec("ALTER TABLE events DROP COLUMN source_hash"); err != nil {
		t.Fatal(err)
	}
	migrateDB() // 77 stays marked: only the safety net can add it
	if !has() {
		t.Fatal("safety net did not add source_hash")
	}
	migrateDB()
}
