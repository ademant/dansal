package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

// changeRows returns an entity's change log as the API serves it to role.
func changeRows(t *testing.T, typ string, id int, role string, callerID int) []EntityChange {
	t.Helper()
	rec := phase22Request(t, entityChangesHandler(typ), http.MethodGet, role, callerID, nil, map[string]string{"id": strconv.Itoa(id)})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET changes as %q: %d %s", role, rec.Code, rec.Body)
	}
	var out []EntityChange
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func changeCount(t *testing.T, typ string, id int) int {
	t.Helper()
	var n int
	db.QueryRow("SELECT COUNT(*) FROM entity_changes WHERE entity_type=? AND entity_id=?", typ, id).Scan(&n)
	return n
}

// fieldOf finds one field of the newest row.
func fieldOf(t *testing.T, rows []EntityChange, field string) fieldChange {
	t.Helper()
	if len(rows) == 0 {
		t.Fatalf("no change rows")
	}
	for _, f := range rows[0].Changes {
		if f.Field == field {
			return f
		}
	}
	t.Fatalf("newest row has no %q: %+v", field, rows[0].Changes)
	return fieldChange{}
}

func seedChangeUsers(t *testing.T) (adminID, userID int) {
	t.Helper()
	for _, u := range []struct {
		id         int
		name, role string
	}{{1, "Ada", RoleAdmin}, {2, "Ulla", RoleUser}, {3, "Paul", RolePublisher}} {
		if _, err := db.Exec("INSERT INTO users (id, email, password_hash, role, display_name) VALUES (?, ?, 'x', ?, ?)",
			u.id, u.name+"@example.org", u.role, u.name); err != nil {
			t.Fatal(err)
		}
	}
	return 1, 2
}

// #2438: every location write path records one row with the right old/new
// values; a no-op save records none; a failed save records none.
func TestEntityChangesLocationPaths(t *testing.T) {
	setupDedupTestDB(t)
	adminID, _ := seedChangeUsers(t)
	if _, err := db.Exec("INSERT INTO organizations (id, name) VALUES (7, 'Org')"); err != nil {
		t.Fatal(err)
	}

	// Create.
	rec := phase22Request(t, createLocation, http.MethodPost, RoleAdmin, adminID,
		map[string]any{"location": "Saal", "town": "Alt"}, nil)
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	var created []LocationCreateResponse
	json.Unmarshal(rec.Body.Bytes(), &created)
	id := created[0].Location.ID
	rows := changeRows(t, entityLocation, id, RoleAdmin, adminID)
	if len(rows) != 1 || rows[0].UserName != "Ada" || rows[0].Changes[0].Field != "created" {
		t.Fatalf("create row: %+v", rows)
	}
	if f := fieldOf(t, rows, "town"); f.New != "Alt" || f.Old != nil {
		t.Fatalf("create town: %+v", f)
	}
	var byID int
	db.QueryRow("SELECT COALESCE(updated_by_id,0) FROM locations WHERE id=?", id).Scan(&byID)
	if byID != adminID {
		t.Fatalf("updated_by_id = %d", byID)
	}

	put := func(body map[string]any) *httptest.ResponseRecorder {
		return phase22Request(t, putLocation, http.MethodPut, RoleAdmin, adminID, body, map[string]string{"id": strconv.Itoa(id)})
	}
	if rec := put(map[string]any{"location": "Saal", "town": "Neu"}); rec.Code != http.StatusOK {
		t.Fatalf("put: %d %s", rec.Code, rec.Body)
	}
	if f := fieldOf(t, changeRows(t, entityLocation, id, RoleAdmin, adminID), "town"); f.Old != "Alt" || f.New != "Neu" {
		t.Fatalf("put town: %+v", f)
	}
	if n := changeCount(t, entityLocation, id); n != 2 {
		t.Fatalf("after put: %d rows", n)
	}
	// No-op save: same body again.
	put(map[string]any{"location": "Saal", "town": "Neu"})
	if n := changeCount(t, entityLocation, id); n != 2 {
		t.Fatalf("no-op save added a row: %d", n)
	}
	// Failed save (unknown organization → FK error, rolled back): no row.
	if rec := put(map[string]any{"location": "Saal", "town": "Anders", "organization_ids": []int{999}}); rec.Code < 400 {
		t.Fatalf("put with unknown org: %d", rec.Code)
	}
	if n := changeCount(t, entityLocation, id); n != 2 {
		t.Fatalf("failed save added a row: %d", n)
	}

	// PATCH.
	req := httptest.NewRequest(http.MethodPatch, "/", jsonBody(t, map[string]any{"short_name": "S"}))
	req.Header.Set("Content-Type", "application/merge-patch+json")
	req.Header.Set("X-User-Role", RoleAdmin)
	req.Header.Set("X-User-ID", strconv.Itoa(adminID))
	req.SetPathValue("id", strconv.Itoa(id))
	prec := httptest.NewRecorder()
	patchLocation(prec, req)
	if prec.Code != http.StatusOK {
		t.Fatalf("patch: %d %s", prec.Code, prec.Body)
	}
	if f := fieldOf(t, changeRows(t, entityLocation, id, RoleAdmin, adminID), "short_name"); f.New != "S" {
		t.Fatalf("patch: %+v", f)
	}

	// Organization link.
	if rec := phase22Request(t, addLocationOrganization, http.MethodPut, RoleAdmin, adminID, nil,
		map[string]string{"id": strconv.Itoa(id), "org_id": "7"}); rec.Code != http.StatusNoContent {
		t.Fatalf("link org: %d %s", rec.Code, rec.Body)
	}
	if f := fieldOf(t, changeRows(t, entityLocation, id, RoleAdmin, adminID), "organization_ids"); f.Old != nil {
		t.Fatalf("org link: %+v", f)
	}

	// Automatic update (feed coordinates): "system".
	lat, lon := 50.0, 8.0
	if _, err := ensureLocation(db, EventLocationRequest{Location: "Saal", Latitude: &lat, Longitude: &lon}); err != nil {
		t.Fatal(err)
	}
	rows = changeRows(t, entityLocation, id, RoleAdmin, adminID)
	if !rows[0].System || rows[0].UserName != "system" {
		t.Fatalf("feed update: %+v", rows[0])
	}
	fieldOf(t, rows, "latitude")
	before := changeCount(t, entityLocation, id)
	ensureLocation(db, EventLocationRequest{Location: "Saal", Latitude: &lat, Longitude: &lon})
	if n := changeCount(t, entityLocation, id); n != before {
		t.Fatalf("unchanged feed data added a row")
	}

	// Merge: the survivor gets a row and the merged venue's history.
	rec = phase22Request(t, createLocation, http.MethodPost, RoleAdmin, adminID,
		map[string]any{"location": "Saal Nebenan", "address": "Weg 1"}, nil)
	json.Unmarshal(rec.Body.Bytes(), &created)
	other := created[0].Location.ID
	if rec := phase22Request(t, mergeLocations, http.MethodPost, RoleAdmin, adminID,
		map[string]int{"keep_id": id, "merge_id": other}, nil); rec.Code != http.StatusOK {
		t.Fatalf("merge: %d %s", rec.Code, rec.Body)
	}
	rows = changeRows(t, entityLocation, id, RoleAdmin, adminID)
	if f := fieldOf(t, rows, "address"); f.New != "Weg 1" {
		t.Fatalf("merge filled address: %+v", f)
	}
	fieldOf(t, rows, "merged")
	if changeCount(t, entityLocation, other) != 0 {
		t.Fatal("merged venue's rows not moved")
	}
	var moved int
	db.QueryRow("SELECT COUNT(*) FROM entity_changes WHERE entity_id=? AND changes LIKE '%Nebenan%'", id).Scan(&moved)
	if moved < 2 { // its "created" row and the merge row
		t.Fatalf("history not moved to the survivor: %d", moved)
	}

	// Delete removes the history.
	if rec := phase22Request(t, deleteLocation, http.MethodDelete, RoleAdmin, adminID, nil, map[string]string{"id": strconv.Itoa(id)}); rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	if n := changeCount(t, entityLocation, id); n != 0 {
		t.Fatalf("delete left %d rows", n)
	}
}

// Musicians: PUT/PATCH rows, no-op and failed saves, contact data only for
// callers who may edit, and anonymous callers get nothing.
func TestEntityChangesMusicianPaths(t *testing.T) {
	setupDedupTestDB(t)
	if musicianAvatars == nil {
		initAvatarCaches(t.TempDir())
	}
	adminID, userID := seedChangeUsers(t)
	rec := phase22Request(t, createMusician, http.MethodPost, RoleUser, userID, map[string]any{"bandname": "Duo"}, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	var ms []Musician
	json.Unmarshal(rec.Body.Bytes(), &ms)
	id := ms[0].ID
	if n := changeCount(t, entityMusician, id); n != 1 {
		t.Fatalf("create: %d rows", n)
	}

	patch := func(body map[string]any) int {
		req := httptest.NewRequest(http.MethodPatch, "/", jsonBody(t, body))
		req.Header.Set("Content-Type", "application/merge-patch+json")
		req.Header.Set("X-User-Role", RoleUser)
		req.Header.Set("X-User-ID", strconv.Itoa(userID))
		req.SetPathValue("id", strconv.Itoa(id))
		rec := httptest.NewRecorder()
		patchMusician(rec, req)
		return rec.Code
	}
	if c := patch(map[string]any{"email": "duo@example.org", "genre": "Folk"}); c != http.StatusOK {
		t.Fatalf("patch: %d", c)
	}
	rows := changeRows(t, entityMusician, id, RoleUser, userID)
	if rows[0].UserName != "Ulla" {
		t.Fatalf("editor: %+v", rows[0])
	}
	if f := fieldOf(t, rows, "email"); f.New != "duo@example.org" {
		t.Fatalf("email for an editor: %+v", f)
	}
	// A publisher may not edit musicians: no contact values.
	for _, f := range changeRows(t, entityMusician, id, RolePublisher, 3)[0].Changes {
		if f.Field == "email" {
			t.Fatal("email shown to a caller who may not edit")
		}
	}
	// No-op and failed saves.
	n := changeCount(t, entityMusician, id)
	patch(map[string]any{"genre": "Folk"})
	if c := patch(map[string]any{"internetsite": "not a url"}); c < 400 {
		t.Fatalf("invalid website accepted: %d", c)
	}
	if got := changeCount(t, entityMusician, id); got != n {
		t.Fatalf("no-op/failed saves added %d rows", got-n)
	}
	// PUT.
	if rec := phase22Request(t, updateMusician, http.MethodPut, RoleAdmin, adminID,
		map[string]any{"bandname": "Duo Neu"}, map[string]string{"id": strconv.Itoa(id)}); rec.Code != http.StatusOK {
		t.Fatalf("put: %d %s", rec.Code, rec.Body)
	}
	if f := fieldOf(t, changeRows(t, entityMusician, id, RoleAdmin, adminID), "bandname"); f.Old != "Duo" || f.New != "Duo Neu" {
		t.Fatalf("put bandname: %+v", f)
	}

	// Anonymous: 401.
	if rec := phase22Request(t, entityChangesHandler(entityMusician), http.MethodGet, "", 0, nil, map[string]string{"id": strconv.Itoa(id)}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous: %d", rec.Code)
	}

	// Account deletion removes the name; retention removes old rows.
	if err := deleteUserByID(db, userID); err != nil {
		t.Fatal(err)
	}
	var named int
	db.QueryRow("SELECT COUNT(*) FROM entity_changes WHERE user_name='Ulla'").Scan(&named)
	if named != 0 {
		t.Fatalf("%d rows still name the deleted account", named)
	}
	db.Exec("UPDATE entity_changes SET changed_at=?", time.Now().Add(-400*24*time.Hour).Unix())
	sweepRetentionData(time.Now().Unix())
	if n := changeCount(t, entityMusician, id); n != 0 {
		t.Fatalf("retention left %d rows", n)
	}
}

func TestDiffSnapshots(t *testing.T) {
	got := diffSnapshots(
		map[string]any{"a": "x", "b": "", "c": []any{"1"}, "d": true},
		map[string]any{"a": "y", "c": []any{"1"}, "e": "new"},
	)
	want := []string{"a", "d", "e"}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i, f := range got {
		if f.Field != want[i] {
			t.Fatalf("got %+v", got)
		}
	}
}

func jsonBody(t *testing.T, v any) *bytes.Reader {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return bytes.NewReader(b)
}
