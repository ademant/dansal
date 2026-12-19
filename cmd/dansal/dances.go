package main

import (
	"fmt"
	"net/http"
	"strconv"

	"github.com/ademant/dansal/internal/strutil"
)

type Dance struct {
	ID          int    `json:"id"`
	Name        string `json:"name"`
	Slug        string `json:"slug,omitempty"` // #2230: public page /dances/{slug}; set once, kept on rename
	Description string `json:"description,omitempty"`
	// #2230: published, non-cancelled events of this style — all of them and
	// those not yet ended. A style with EventCount 0 has no public page.
	EventCount    int `json:"event_count"`
	UpcomingCount int `json:"upcoming_count"`
}

// danceSlug is the slug for a dance name, made unique against the other
// rows: on a clash the dance id is appended.
func danceSlug(q querier, name string, id int) string {
	s := strutil.Slugify(name)
	if s == "" {
		s = "dance"
	}
	var n int
	q.QueryRow("SELECT COUNT(*) FROM dances WHERE slug = ? AND id != ?", s, id).Scan(&n)
	if n > 0 {
		s += "-" + strconv.Itoa(id)
	}
	return s
}

// backfillDanceSlugs gives every dance without a slug one (#2230): run by
// migrateDB's safety net on every start, so seeded or legacy rows get one.
func backfillDanceSlugs() {
	rows, err := db.Query("SELECT id, name FROM dances WHERE slug = ''")
	if err != nil {
		return
	}
	type row struct {
		id   int
		name string
	}
	var todo []row
	for rows.Next() {
		var r row
		if rows.Scan(&r.id, &r.name) == nil {
			todo = append(todo, r)
		}
	}
	rows.Close()
	for _, r := range todo {
		db.Exec("UPDATE dances SET slug = ? WHERE id = ?", danceSlug(db, r.name, r.id), r.id)
	}
}

// danceCountsSQL counts a dance's published, non-cancelled events (all, and
// not yet ended) for the public dance-style pages (#2230).
const danceCountsSQL = `(SELECT COUNT(*) FROM event_dances ed JOIN events e ON e.id = ed.event_id WHERE ed.dance_id = d.id AND e.is_published = 1 AND e.is_cancelled = 0),
	(SELECT COUNT(*) FROM event_dances ed JOIN events e ON e.id = ed.event_id WHERE ed.dance_id = d.id AND e.is_published = 1 AND e.is_cancelled = 0 AND e.end_time >= CAST(strftime('%s', 'now') AS INTEGER))`

func scanDance(row interface{ Scan(...any) error }) (Dance, error) {
	var d Dance
	err := row.Scan(&d.ID, &d.Name, &d.Slug, &d.Description, &d.EventCount, &d.UpcomingCount)
	return d, err
}

func danceByID(q querier, id any) (Dance, error) {
	return scanDance(q.QueryRow("SELECT d.id, d.name, d.slug, d.description, "+danceCountsSQL+" FROM dances d WHERE d.id = ?", id))
}

// GET /api/v1/dances
func getDances(w http.ResponseWriter, r *http.Request) {
	// #2145; the counts depend on events and the clock (#2230).
	if checkListETag(w, r, []string{"dances", "events"}, true) {
		return
	}
	rows, err := db.Query("SELECT d.id, d.name, d.slug, d.description, " + danceCountsSQL + " FROM dances d ORDER BY d.name")
	if err != nil {
		writeInternalError(w, err)
		return
	}
	defer rows.Close()
	dances := []Dance{}
	for rows.Next() {
		d, err := scanDance(rows)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		dances = append(dances, d)
	}
	writeJSON(w, dances)
}

// POST /api/v1/dances
func createDance(w http.ResponseWriter, r *http.Request) {
	callerID, callerRole := callerFromRequest(r)
	if callerRole != RoleAdmin {
		writeError(w, "Forbidden: only admins may create dances", http.StatusForbidden)
		return
	}
	var req struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.Name == "" {
		writeFieldError(w, "name", fieldRequired, "name is required", http.StatusBadRequest)
		return
	}
	var id int
	if err := db.QueryRow("INSERT INTO dances (name, description, created_by_id) VALUES (?, ?, ?) RETURNING id", req.Name, req.Description, callerID).Scan(&id); err != nil {
		writeError(w, "Failed to create dance", http.StatusInternalServerError)
		return
	}
	db.Exec("UPDATE dances SET slug = ? WHERE id = ?", danceSlug(db, req.Name, id), id)
	d, err := danceByID(db, id)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	w.Header().Set("Location", fmt.Sprintf("/api/v1/dances/%d", d.ID))
	writeJSONStatus(w, http.StatusCreated, d)
}

// PUT /api/v1/dances/{id} — full replace of name+description (#1290).
func updateDance(w http.ResponseWriter, r *http.Request) {
	callerID, callerRole := callerFromRequest(r)
	if callerRole != RoleAdmin {
		writeError(w, "Forbidden: only admins may edit dances", http.StatusForbidden)
		return
	}
	id := r.PathValue("id")
	var req struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.Name == "" {
		writeFieldError(w, "name", fieldRequired, "name is required", http.StatusBadRequest)
		return
	}
	result, err := db.Exec(
		"UPDATE dances SET name=?, description=?, updated_at=strftime('%s','now'), updated_by=? WHERE id=?",
		req.Name, req.Description, resolveDisplayName(callerID), id,
	)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	if n, _ := result.RowsAffected(); n == 0 {
		writeError(w, "Dance not found", http.StatusNotFound)
		return
	}
	d, err := danceByID(db, id)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	writeJSON(w, d)
}

// DELETE /api/v1/dances/{id}
func deleteDance(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r.Header.Get("X-User-Role"), RoleAdmin) {
		return
	}
	id := r.PathValue("id")
	result, err := db.Exec("DELETE FROM dances WHERE id = ?", id)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	if n, _ := result.RowsAffected(); n == 0 {
		writeError(w, "Dance not found", http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
