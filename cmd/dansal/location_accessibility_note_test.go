package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// TestLocationAccessibilityNote covers #2027: the free-text accessibility
// note round-trips through PUT and PATCH, PATCH without the field leaves it
// alone, the length cap is enforced, a room carries its building's note as
// parent_accessibility_note (not as a replacement for its own), the event
// scan exposes it, and a merge keeps or adopts it.
func TestLocationAccessibilityNote(t *testing.T) {
	setupDedupTestDB(t)
	migrateDB() // second run: the migration and its safety net are idempotent

	newLoc := func(name string) int64 {
		id, err := ensureLocation(db, EventLocationRequest{Location: name})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	readLoc := func(id int64) Location {
		t.Helper()
		w := httptest.NewRecorder()
		r := entityReq("GET", "/api/v1/locations/x", "")
		r.SetPathValue("id", strconv.FormatInt(id, 10))
		getLocation(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("GET status = %d, body=%s", w.Code, w.Body.String())
		}
		var loc Location
		json.Unmarshal(w.Body.Bytes(), &loc)
		return loc
	}
	put := func(id int64, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := entityReq("PUT", "/api/v1/locations/x", body)
		r.SetPathValue("id", strconv.FormatInt(id, 10))
		putLocation(w, r)
		return w
	}
	patch := func(id int64, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := entityReq("PATCH", "/api/v1/locations/x", body)
		r.Header.Set("Content-Type", "application/merge-patch+json")
		r.SetPathValue("id", strconv.FormatInt(id, 10))
		patchLocation(w, r)
		return w
	}

	hall := newLoc("Hall")
	if w := put(hall, `{"location":"Hall","accessibility_note":"  Side door, ring the bell  "}`); w.Code != http.StatusOK {
		t.Fatalf("PUT status = %d, body=%s", w.Code, w.Body.String())
	}
	if got := readLoc(hall).AccessibilityNote; got != "Side door, ring the bell" {
		t.Fatalf("after PUT note = %q, want trimmed text", got)
	}

	if w := patch(hall, `{"town":"Köln"}`); w.Code != http.StatusOK {
		t.Fatalf("PATCH status = %d, body=%s", w.Code, w.Body.String())
	}
	if got := readLoc(hall).AccessibilityNote; got != "Side door, ring the bell" {
		t.Errorf("PATCH without the field changed the note to %q", got)
	}
	if w := patch(hall, `{"accessibility_note":"Lift at the back"}`); w.Code != http.StatusOK {
		t.Fatalf("PATCH status = %d, body=%s", w.Code, w.Body.String())
	}
	if got := readLoc(hall).AccessibilityNote; got != "Lift at the back" {
		t.Errorf("after PATCH note = %q", got)
	}

	long := strings.Repeat("ä", maxAccessibilityNoteLen+1)
	if w := patch(hall, `{"accessibility_note":"`+long+`"}`); w.Code != http.StatusBadRequest {
		t.Errorf("over-long PATCH status = %d, want 400", w.Code)
	}
	if w := put(hall, `{"location":"Hall","accessibility_note":"`+long+`"}`); w.Code != http.StatusBadRequest {
		t.Errorf("over-long PUT status = %d, want 400", w.Code)
	}
	if w := put(hall, `{"location":"Hall","accessibility_note":"`+strings.Repeat("ä", maxAccessibilityNoteLen)+`"}`); w.Code != http.StatusOK {
		t.Errorf("PUT at the cap (counted in characters) status = %d, want 200", w.Code)
	}
	if w := patch(hall, `{"accessibility_note":"Lift at the back"}`); w.Code != http.StatusOK {
		t.Fatal("reset note")
	}

	// A room: its own note stays its own; the building's comes as parent_*.
	res, err := db.Exec(`INSERT INTO locations (location, parent_id, accessibility_note) VALUES ('Small hall', ?, 'Gallery only by stairs')`, hall)
	if err != nil {
		t.Fatal(err)
	}
	room, _ := res.LastInsertId()
	got := readLoc(room)
	if got.AccessibilityNote != "Gallery only by stairs" || got.ParentAccessibilityNote != "Lift at the back" {
		t.Errorf("room notes = %q / parent %q", got.AccessibilityNote, got.ParentAccessibilityNote)
	}
	if readLoc(hall).ParentAccessibilityNote != "" {
		t.Error("a top-level location has a parent note")
	}

	// The event scan carries both notes for the event page.
	res, err = db.Exec(`INSERT INTO events (title, description, start_time, end_time, location_id, is_published) VALUES ('Bal', '', strftime('%s','now','+1 day'), strftime('%s','now','+1 day','+4 hours'), ?, 1)`, room)
	if err != nil {
		t.Fatal(err)
	}
	evID, _ := res.LastInsertId()
	ev, err := getEventByID(db, int(evID))
	if err != nil {
		t.Fatal(err)
	}
	if ev.Location == nil || ev.Location.AccessibilityNote != "Gallery only by stairs" || ev.Location.ParentAccessibilityNote != "Lift at the back" {
		t.Errorf("event location notes = %+v", ev.Location)
	}

	// Merge: an empty survivor adopts the dropped location's note; a
	// non-empty one keeps its own.
	merge := func(keep, drop int64) {
		t.Helper()
		w := httptest.NewRecorder()
		r := entityReq("POST", "/api/v1/locations/merge", `{"keep_id":`+strconv.FormatInt(keep, 10)+`,"merge_id":`+strconv.FormatInt(drop, 10)+`}`)
		mergeLocations(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("merge status = %d, body=%s", w.Code, w.Body.String())
		}
	}
	empty := newLoc("Hall Annex")
	withNote := newLoc("Hall Annex B")
	if w := patch(withNote, `{"accessibility_note":"Ramp at the front"}`); w.Code != http.StatusOK {
		t.Fatal("set note")
	}
	merge(empty, withNote)
	if got := readLoc(empty).AccessibilityNote; got != "Ramp at the front" {
		t.Errorf("merge into empty survivor: note = %q, want adopted", got)
	}
	other := newLoc("Hall Annex C")
	if w := patch(other, `{"accessibility_note":"Other text"}`); w.Code != http.StatusOK {
		t.Fatal("set note")
	}
	merge(empty, other)
	if got := readLoc(empty).AccessibilityNote; got != "Ramp at the front" {
		t.Errorf("merge into survivor with a note: note = %q, want kept", got)
	}
}
