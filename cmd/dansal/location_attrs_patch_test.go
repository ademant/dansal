package main

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

// TestLocationPatchMergesAttributes covers #2103: PATCH merges `attributes`
// key by key -- a set key overwrites only that attribute, null removes it,
// keys not in the body keep their value -- while PUT still replaces the map.
// Before, the room quick-edit's PATCH replaced the whole map and erased
// every attribute it didn't send.
func TestLocationPatchMergesAttributes(t *testing.T) {
	setupDedupTestDB(t)

	id, err := ensureLocation(db, EventLocationRequest{Location: "Hall"})
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, body string) {
		t.Helper()
		w := httptest.NewRecorder()
		r := entityReq(method, "/api/v1/locations/x", body)
		r.SetPathValue("id", strconv.FormatInt(id, 10))
		if method == "PATCH" {
			r.Header.Set("Content-Type", "application/merge-patch+json")
			patchLocation(w, r)
		} else {
			putLocation(w, r)
		}
		if w.Code != http.StatusOK {
			t.Fatalf("%s %s: status %d, body=%s", method, body, w.Code, w.Body.String())
		}
	}
	attrs := func() map[string]bool {
		t.Helper()
		w := httptest.NewRecorder()
		r := entityReq("GET", "/api/v1/locations/x", "")
		r.SetPathValue("id", strconv.FormatInt(id, 10))
		getLocation(w, r)
		var loc Location
		json.Unmarshal(w.Body.Bytes(), &loc)
		return loc.Attributes
	}
	want := func(step string, exp map[string]bool) {
		t.Helper()
		if got := attrs(); !maps.Equal(got, exp) {
			t.Errorf("%s: attributes = %v, want %v", step, got, exp)
		}
	}

	call("PUT", `{"location":"Hall","attributes":{"smoke_free":true,"quiet_room":false,"toilet":true}}`)
	want("PUT", map[string]bool{"smoke_free": true, "quiet_room": false, "toilet": true})

	call("PATCH", `{"attributes":{"wheelchair":true}}`)
	want("PATCH one key", map[string]bool{"smoke_free": true, "quiet_room": false, "toilet": true, "wheelchair": true})

	call("PATCH", `{"attributes":{"smoke_free":false,"toilet":null}}`)
	want("PATCH overwrite + null", map[string]bool{"smoke_free": false, "quiet_room": false, "wheelchair": true})

	call("PATCH", `{"town":"Köln"}`)
	want("PATCH without attributes", map[string]bool{"smoke_free": false, "quiet_room": false, "wheelchair": true})

	call("PUT", `{"location":"Hall","attributes":{"bar":true}}`)
	want("PUT replaces", map[string]bool{"bar": true})
}

func TestMergeAttributesDoesNotModifyStored(t *testing.T) {
	stored := map[string]bool{"bar": true}
	no := false
	got := mergeAttributes(stored, map[string]*bool{"bar": nil, "kitchen": &no})
	if !maps.Equal(stored, map[string]bool{"bar": true}) {
		t.Errorf("stored map modified: %v", stored)
	}
	if !maps.Equal(got, map[string]bool{"kitchen": false}) {
		t.Errorf("merged = %v", got)
	}
}

// TestBulkSetEventAttributesMap covers the bulk side of #2103: the
// `attributes` map merges any of the eight keys per event (null clears),
// the legacy wheelchair/bar/kitchen fields still work, and unknown keys
// are rejected.
func TestBulkSetEventAttributesMap(t *testing.T) {
	setupDedupTestDB(t)
	id, _, _, err := insertEvent(db, EventInput{Title: "e", StartTime: 2000000000, EndTime: 2000003600, IsPublished: true,
		Attributes: map[string]bool{"toilet": true, "bar": false}})
	if err != nil {
		t.Fatal(err)
	}
	bulk := func(body string) int {
		w := httptest.NewRecorder()
		bulkSetEventAttributes(w, entityReq("POST", "/api/v1/events/bulk-set-attributes", body))
		return w.Code
	}
	stored := func() map[string]bool {
		var raw string
		db.QueryRow("SELECT COALESCE(json(attributes),'{}') FROM events WHERE id=?", id).Scan(&raw)
		m := map[string]bool{}
		json.Unmarshal([]byte(raw), &m)
		return m
	}
	ids := `"ids":[` + strconv.Itoa(id) + `]`
	if c := bulk(`{` + ids + `,"attributes":{"smoke_free":true,"toilet":null},"kitchen":true}`); c != http.StatusNoContent {
		t.Fatalf("status %d", c)
	}
	if got, want := stored(), map[string]bool{"smoke_free": true, "bar": false, "kitchen": true}; !maps.Equal(got, want) {
		t.Errorf("attributes = %v, want %v", got, want)
	}
	if c := bulk(`{` + ids + `,"attributes":{"bogus":true}}`); c != http.StatusBadRequest {
		t.Errorf("unknown key: status %d, want 400", c)
	}
}
