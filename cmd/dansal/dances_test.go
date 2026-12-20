package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

// setupDancesTestDB swaps the package-level db for a fresh in-memory one with
// the full schema, restoring the original on cleanup.
func setupDancesTestDB(t *testing.T) {
	t.Helper()
	old := db
	t.Cleanup(func() { db = old })
	conn, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	db = conn
	if err := createTables(); err != nil {
		t.Fatalf("createTables: %v", err)
	}
}

// TestDanceDescriptionCRUD covers #1290: a dance's free-text description
// round-trips through create, list, and the new PUT update endpoint (which
// didn't exist before this issue — dances only supported create+delete).
func TestDanceDescriptionCRUD(t *testing.T) {
	setupDancesTestDB(t)

	adminReq := func(method, path string, body any) *http.Request {
		var buf bytes.Buffer
		if body != nil {
			json.NewEncoder(&buf).Encode(body)
		}
		r := httptest.NewRequest(method, path, &buf)
		r.Header.Set("X-User-ID", "1")
		r.Header.Set("X-User-Role", RoleAdmin)
		return r
	}

	// Create with a description.
	rec := httptest.NewRecorder()
	createDance(rec, adminReq(http.MethodPost, "/api/v1/dances", map[string]string{
		"name": "An Dro", "description": "A Breton chain dance in 8-count phrases.",
	}))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	var created Dance
	json.NewDecoder(rec.Body).Decode(&created)
	if created.Description != "A Breton chain dance in 8-count phrases." {
		t.Fatalf("created dance description = %q", created.Description)
	}

	// List reflects the description.
	rec = httptest.NewRecorder()
	getDances(rec, httptest.NewRequest(http.MethodGet, "/api/v1/dances", nil))
	var listed []Dance
	json.NewDecoder(rec.Body).Decode(&listed)
	if len(listed) != 1 || listed[0].Description != created.Description {
		t.Fatalf("listed dances = %+v", listed)
	}

	// Update via the new PUT endpoint.
	req := adminReq(http.MethodPut, "/api/v1/dances/1", map[string]string{
		"name": "An Dro", "description": "Updated description.",
	})
	req.SetPathValue("id", "1")
	rec = httptest.NewRecorder()
	updateDance(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("update status=%d body=%s", rec.Code, rec.Body.String())
	}
	var updated Dance
	json.NewDecoder(rec.Body).Decode(&updated)
	if updated.Description != "Updated description." {
		t.Fatalf("updated dance description = %q, want %q", updated.Description, "Updated description.")
	}

	// Non-admin cannot update.
	nonAdminReq := adminReq(http.MethodPut, "/api/v1/dances/1", map[string]string{"name": "An Dro", "description": "x"})
	nonAdminReq.Header.Set("X-User-Role", "user")
	nonAdminReq.SetPathValue("id", "1")
	rec = httptest.NewRecorder()
	updateDance(rec, nonAdminReq)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin update status=%d, want 403", rec.Code)
	}

	// Updating a nonexistent dance 404s.
	req = adminReq(http.MethodPut, "/api/v1/dances/999", map[string]string{"name": "X", "description": "y"})
	req.SetPathValue("id", "999")
	rec = httptest.NewRecorder()
	updateDance(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("update nonexistent status=%d, want 404", rec.Code)
	}
}

// TestDanceSlugsAndCounts covers #2230: a slug on create (unique, id appended
// on a clash, kept on rename), event counts on the list, and the migration
// backfill of slugs on an old table.
func TestDanceSlugsAndCounts(t *testing.T) {
	setupDancesTestDB(t)
	admin := func(method, path string, body any) *http.Request {
		var buf bytes.Buffer
		json.NewEncoder(&buf).Encode(body)
		r := httptest.NewRequest(method, path, &buf)
		r.Header.Set("X-User-ID", "1")
		r.Header.Set("X-User-Role", RoleAdmin)
		return r
	}
	create := func(name string) Dance {
		rec := httptest.NewRecorder()
		createDance(rec, admin(http.MethodPost, "/api/v1/dances", map[string]string{"name": name}))
		if rec.Code != http.StatusCreated {
			t.Fatalf("create %q: %d %s", name, rec.Code, rec.Body.String())
		}
		var d Dance
		json.NewDecoder(rec.Body).Decode(&d)
		return d
	}
	vt := create("Volkstänze")
	if vt.Slug != "volkstaenze" {
		t.Errorf("slug = %q, want volkstaenze", vt.Slug)
	}
	clash := create("Volkstaenze")
	if clash.Slug != "volkstaenze-"+strconv.Itoa(clash.ID) {
		t.Errorf("clash slug = %q", clash.Slug)
	}
	req := admin(http.MethodPut, "/api/v1/dances/x", map[string]string{"name": "Volkstanz"})
	req.SetPathValue("id", strconv.Itoa(vt.ID))
	rec := httptest.NewRecorder()
	updateDance(rec, req)
	var renamed Dance
	json.NewDecoder(rec.Body).Decode(&renamed)
	if renamed.Slug != "volkstaenze" || renamed.Name != "Volkstanz" {
		t.Errorf("after rename: %+v, want slug kept", renamed)
	}

	now := time.Now().Unix()
	for i, ev := range []struct{ end, published, cancelled int64 }{
		{now + 3600, 1, 0}, // upcoming
		{now - 3600, 1, 0}, // past
		{now + 3600, 0, 0}, // unpublished
		{now + 3600, 1, 1}, // cancelled
	} {
		res, err := db.Exec("INSERT INTO events (title, start_time, end_time, is_published, is_cancelled) VALUES (?, ?, ?, ?, ?)",
			"E"+strconv.Itoa(i), ev.end-7200, ev.end, ev.published, ev.cancelled)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		db.Exec("INSERT INTO event_dances (event_id, dance_id) VALUES (?, ?)", id, vt.ID)
	}
	rec = httptest.NewRecorder()
	getDances(rec, httptest.NewRequest(http.MethodGet, "/api/v1/dances", nil))
	var list []Dance
	json.NewDecoder(rec.Body).Decode(&list)
	for _, d := range list {
		if d.ID == vt.ID && (d.EventCount != 2 || d.UpcomingCount != 1) {
			t.Errorf("counts = %d/%d, want 2 events, 1 upcoming", d.EventCount, d.UpcomingCount)
		}
		if d.ID == clash.ID && d.EventCount != 0 {
			t.Errorf("clash dance counts %d", d.EventCount)
		}
	}

	// Old DB: the column exists empty (or not at all) → backfilled on migrate.
	db.Exec("DROP INDEX IF EXISTS idx_dances_slug")
	db.Exec("UPDATE dances SET slug = ''")
	migrateDB()
	var empty int
	db.QueryRow("SELECT COUNT(*) FROM dances WHERE slug = ''").Scan(&empty)
	if empty != 0 {
		t.Errorf("%d dances without slug after migrateDB", empty)
	}
	var dup int
	db.QueryRow("SELECT COUNT(*) FROM (SELECT slug FROM dances GROUP BY slug HAVING COUNT(*) > 1)").Scan(&dup)
	if dup != 0 {
		t.Errorf("duplicate slugs after backfill")
	}
}
