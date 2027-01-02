package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Collections (#2043): admin-defined, named event views — a stable
// combination of filters (tags with exclusions, orgs with exclusions,
// venues, feed sources, an area, countries/regions, a look-ahead window)
// with its own page, feeds, embed and screen display on the web side.
//
// The matching lives in one place: applyCollectionFilter, appended to the
// event list query by GET /api/v1/events?collection={slug}. Every output
// (page, feeds, embed, display, the admin preview, the upcoming count) goes
// through it; dansal-web never filters a collection's events itself.

// CollectionFilter is collections.filter_json.
type CollectionFilter struct {
	TagsAny      []string `json:"tags_any,omitempty"`
	TagsNone     []string `json:"tags_none,omitempty"`
	OrgsAny      []int    `json:"orgs_any,omitempty"`
	OrgsNone     []int    `json:"orgs_none,omitempty"`
	LocationsAny []int    `json:"locations_any,omitempty"` // a building includes its rooms
	SourcesAny   []int    `json:"sources_any,omitempty"`   // fetch sources (feeds, fediverse accounts #2024)
	// Area: a centre and radius (Town is only the label shown in the admin
	// form), or a bounding box [min_lon, min_lat, max_lon, max_lat].
	Town      string    `json:"town,omitempty"`
	Lat       *float64  `json:"lat,omitempty"`
	Lon       *float64  `json:"lon,omitempty"`
	RadiusKm  float64   `json:"radius_km,omitempty"`
	BBox      []float64 `json:"bbox,omitempty"`
	Countries []string  `json:"countries,omitempty"` // ISO codes, e.g. "DE"
	Regions   []string  `json:"regions,omitempty"`   // location region names, case-insensitive
	// MaxDaysAhead limits to events starting within that many days (0 = no limit).
	MaxDaysAhead int `json:"max_days_ahead,omitempty"`
	// IncludeFederated: dansal-web adds matching federated events (they
	// live in its own DB, by time window and area only — they carry no tags).
	IncludeFederated bool `json:"include_federated,omitempty"`
}

// Collection is one row of collections.
type Collection struct {
	ID            int              `json:"id"`
	Slug          string           `json:"slug"`
	Name          string           `json:"name"`
	Description   string           `json:"description"`
	Filter        CollectionFilter `json:"filter"`
	ShowOnHome    bool             `json:"show_on_home"`
	SortOrder     int              `json:"sort_order"`
	CreatedAt     int64            `json:"created_at"`
	UpdatedAt     int64            `json:"updated_at"`
	UpcomingCount int              `json:"upcoming_count"`
}

const collectionsDDL = `CREATE TABLE IF NOT EXISTS collections (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    slug TEXT NOT NULL UNIQUE,
    name TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    filter_json TEXT NOT NULL DEFAULT '{}',
    show_on_home INTEGER NOT NULL DEFAULT 0,
    sort_order INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL DEFAULT 0,
    updated_at INTEGER NOT NULL DEFAULT 0
)`

// collectionSlugRe: lowercase letters, digits and hyphens, at least one
// letter (so a slug never looks like an id), 2–64 characters.
var collectionSlugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}[a-z0-9]$`)

const (
	collectionMaxIDs      = 50
	collectionMaxRegions  = 20
	collectionMaxRadiusKm = 500
	collectionMaxDays     = 730
)

var errCollectionNotFound = errors.New("collection not found")

func validCollectionSlug(s string) bool {
	return collectionSlugRe.MatchString(s) && strings.ContainsAny(s, "abcdefghijklmnopqrstuvwxyz")
}

// validate checks f and normalizes it (trims, upper-cases country codes).
func (f *CollectionFilter) validate() error {
	if err := validateTags(append(append([]string{}, f.TagsAny...), f.TagsNone...)); err != nil {
		return err
	}
	for name, ids := range map[string][]int{"orgs_any": f.OrgsAny, "orgs_none": f.OrgsNone, "locations_any": f.LocationsAny, "sources_any": f.SourcesAny} {
		if len(ids) > collectionMaxIDs {
			return fmt.Errorf("%s: at most %d ids", name, collectionMaxIDs)
		}
		for _, id := range ids {
			if id <= 0 {
				return fmt.Errorf("%s: invalid id %d", name, id)
			}
		}
	}
	if (f.Lat == nil) != (f.Lon == nil) {
		return errors.New("lat and lon go together")
	}
	if f.Lat != nil {
		if math.Abs(*f.Lat) > 90 || math.Abs(*f.Lon) > 180 {
			return errors.New("lat/lon out of range")
		}
		if f.RadiusKm <= 0 || f.RadiusKm > collectionMaxRadiusKm {
			return fmt.Errorf("radius_km must be between 0 and %d", collectionMaxRadiusKm)
		}
	} else if f.RadiusKm != 0 {
		return errors.New("radius_km needs lat and lon")
	}
	if len(f.BBox) != 0 {
		if len(f.BBox) != 4 || f.BBox[0] >= f.BBox[2] || f.BBox[1] >= f.BBox[3] ||
			math.Abs(f.BBox[1]) > 90 || math.Abs(f.BBox[3]) > 90 || math.Abs(f.BBox[0]) > 180 || math.Abs(f.BBox[2]) > 180 {
			return errors.New("bbox must be [min_lon, min_lat, max_lon, max_lat]")
		}
	}
	for i, c := range f.Countries {
		c = strings.ToUpper(strings.TrimSpace(c))
		if c == "" || !validCountryCode(c) {
			return fmt.Errorf("invalid country code %q", f.Countries[i])
		}
		f.Countries[i] = c
	}
	if len(f.Regions) > collectionMaxRegions {
		return fmt.Errorf("regions: at most %d", collectionMaxRegions)
	}
	regions := f.Regions[:0]
	for _, r := range f.Regions {
		if r = strings.TrimSpace(r); r != "" {
			regions = append(regions, r)
		}
	}
	f.Regions = regions
	f.Town = strings.TrimSpace(f.Town)
	if f.MaxDaysAhead < 0 || f.MaxDaysAhead > collectionMaxDays {
		return fmt.Errorf("max_days_ahead must be between 0 and %d", collectionMaxDays)
	}
	return nil
}

// collectionLocCol is a location column with a room inheriting its
// building's value — usable in the event list's WHERE, which only joins l.
func collectionLocCol(col string) string {
	return fmt.Sprintf("COALESCE(NULLIF(l.%s,''), (SELECT p.%s FROM locations p WHERE p.id = l.parent_id), '')", col, col)
}

func collectionLocNum(col string) string {
	return fmt.Sprintf("COALESCE(l.%s, (SELECT p.%s FROM locations p WHERE p.id = l.parent_id))", col, col)
}

func appendInts(args *[]any, ids []int) {
	for _, n := range ids {
		*args = append(*args, n)
	}
}

// applyCollectionFilter appends f's conditions to an event list WHERE
// clause (events e LEFT JOIN locations l). The radius is applied as its
// bounding box here; collectionInRadius refines it per event.
func applyCollectionFilter(f CollectionFilter, now time.Time, where *string, args *[]any) {
	if len(f.TagsAny) > 0 {
		*where += " AND EXISTS (SELECT 1 FROM event_tags et WHERE et.event_id = e.id AND et.tag IN (" + sqlPlaceholders(len(f.TagsAny)) + "))"
		for _, t := range f.TagsAny {
			*args = append(*args, t)
		}
	}
	if len(f.TagsNone) > 0 {
		*where += " AND NOT EXISTS (SELECT 1 FROM event_tags et WHERE et.event_id = e.id AND et.tag IN (" + sqlPlaceholders(len(f.TagsNone)) + "))"
		for _, t := range f.TagsNone {
			*args = append(*args, t)
		}
	}
	if len(f.OrgsAny) > 0 {
		*where += " AND e.organization_id IN (" + sqlPlaceholders(len(f.OrgsAny)) + ")"
		appendInts(args, f.OrgsAny)
	}
	if len(f.OrgsNone) > 0 {
		*where += " AND (e.organization_id IS NULL OR e.organization_id NOT IN (" + sqlPlaceholders(len(f.OrgsNone)) + "))"
		appendInts(args, f.OrgsNone)
	}
	if len(f.LocationsAny) > 0 {
		ph := sqlPlaceholders(len(f.LocationsAny))
		*where += " AND (e.location_id IN (" + ph + ") OR l.parent_id IN (" + ph + "))"
		appendInts(args, f.LocationsAny)
		appendInts(args, f.LocationsAny)
	}
	if len(f.SourcesAny) > 0 {
		*where += " AND e.fetch_source_id IN (" + sqlPlaceholders(len(f.SourcesAny)) + ")"
		appendInts(args, f.SourcesAny)
	}
	if len(f.Countries) > 0 {
		*where += " AND " + collectionLocCol("country_code") + " IN (" + sqlPlaceholders(len(f.Countries)) + ")"
		for _, c := range f.Countries {
			*args = append(*args, c)
		}
	}
	if len(f.Regions) > 0 {
		// SQLite's LOWER folds ASCII only, so both sides go through it.
		ph := strings.TrimSuffix(strings.Repeat("LOWER(?),", len(f.Regions)), ",")
		*where += " AND LOWER(" + collectionLocCol("region") + ") IN (" + ph + ")"
		for _, r := range f.Regions {
			*args = append(*args, r)
		}
	}
	lat, lon := collectionLocNum("latitude"), collectionLocNum("longitude")
	if f.Lat != nil && f.Lon != nil && f.RadiusKm > 0 {
		latDelta := f.RadiusKm / 111.0
		lonDelta := f.RadiusKm / (111.0 * math.Max(math.Cos(*f.Lat*math.Pi/180), 0.01))
		*where += " AND " + lat + " BETWEEN ? AND ? AND " + lon + " BETWEEN ? AND ?"
		*args = append(*args, *f.Lat-latDelta, *f.Lat+latDelta, *f.Lon-lonDelta, *f.Lon+lonDelta)
	}
	if len(f.BBox) == 4 {
		*where += " AND " + lat + " BETWEEN ? AND ? AND " + lon + " BETWEEN ? AND ?"
		*args = append(*args, f.BBox[1], f.BBox[3], f.BBox[0], f.BBox[2])
	}
	if f.MaxDaysAhead > 0 {
		*where += " AND e.start_time < ?"
		*args = append(*args, now.Add(time.Duration(f.MaxDaysAhead)*24*time.Hour).Unix())
	}
}

// collectionInRadius is the exact radius check after the bounding box.
func collectionInRadius(f CollectionFilter, ev Event) bool {
	if f.Lat == nil || f.Lon == nil || f.RadiusKm <= 0 {
		return true
	}
	if ev.Location == nil || ev.Location.Latitude == nil || ev.Location.Longitude == nil {
		return false
	}
	return haversineKm(*f.Lat, *f.Lon, *ev.Location.Latitude, *ev.Location.Longitude) <= f.RadiusKm
}

const collectionCols = "id, slug, name, description, filter_json, show_on_home, sort_order, created_at, updated_at"

func scanCollection(row interface{ Scan(...any) error }) (Collection, error) {
	var c Collection
	var filterJSON string
	if err := row.Scan(&c.ID, &c.Slug, &c.Name, &c.Description, &filterJSON, &c.ShowOnHome, &c.SortOrder, &c.CreatedAt, &c.UpdatedAt); err != nil {
		return c, err
	}
	json.Unmarshal([]byte(filterJSON), &c.Filter) //nolint:errcheck // written by us, validated
	return c, nil
}

// getCollectionByRef loads a collection by slug or numeric id.
func getCollectionByRef(ref string) (Collection, error) {
	var row *sql.Row
	if id, err := strconv.Atoi(ref); err == nil {
		row = db.QueryRow("SELECT "+collectionCols+" FROM collections WHERE id = ?", id)
	} else {
		row = db.QueryRow("SELECT "+collectionCols+" FROM collections WHERE slug = ?", ref)
	}
	c, err := scanCollection(row)
	if errors.Is(err, sql.ErrNoRows) {
		return c, errCollectionNotFound
	}
	return c, err
}

// collectionUpcomingCount counts the published, not-yet-ended events the
// filter matches (the radius as its bounding box).
func collectionUpcomingCount(f CollectionFilter, now time.Time) int {
	where := "WHERE e.is_published = 1 AND e.end_time >= ?"
	args := []any{now.Unix()}
	applyCollectionFilter(f, now, &where, &args)
	var n int
	db.QueryRow("SELECT COUNT(*) FROM events e LEFT JOIN locations l ON e.location_id = l.id "+where, args...).Scan(&n)
	return n
}

// GET /api/v1/collections — public; ?home=true lists only show_on_home.
func listCollections(w http.ResponseWriter, r *http.Request) {
	q := "SELECT " + collectionCols + " FROM collections"
	if r.URL.Query().Get("home") == "true" {
		q += " WHERE show_on_home = 1"
	}
	rows, err := db.Query(q + " ORDER BY sort_order, name")
	if err != nil {
		writeInternalError(w, err)
		return
	}
	defer rows.Close()
	out := []Collection{}
	for rows.Next() {
		c, err := scanCollection(rows)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		out = append(out, c)
	}
	now := time.Now()
	for i := range out {
		out[i].UpcomingCount = collectionUpcomingCount(out[i].Filter, now)
	}
	writeJSON(w, out)
}

// GET /api/v1/collections/{id} — public; {id} is the slug or the id.
func getCollection(w http.ResponseWriter, r *http.Request) {
	c, err := getCollectionByRef(r.PathValue("id"))
	if errors.Is(err, errCollectionNotFound) {
		writeError(w, "Collection not found", http.StatusNotFound)
		return
	}
	if err != nil {
		writeInternalError(w, err)
		return
	}
	c.UpcomingCount = collectionUpcomingCount(c.Filter, time.Now())
	writeJSON(w, c)
}

type collectionRequest struct {
	Slug        string           `json:"slug"`
	Name        string           `json:"name"`
	Description string           `json:"description"`
	Filter      CollectionFilter `json:"filter"`
	ShowOnHome  bool             `json:"show_on_home"`
	SortOrder   int              `json:"sort_order"`
}

func (req *collectionRequest) validate() error {
	req.Slug = strings.TrimSpace(req.Slug)
	req.Name = strings.TrimSpace(req.Name)
	if !validCollectionSlug(req.Slug) {
		return errors.New("slug: 2–64 lowercase letters, digits or hyphens, with at least one letter")
	}
	if req.Name == "" || len(req.Name) > 200 {
		return errors.New("name is required (at most 200 characters)")
	}
	if len(req.Description) > 5000 {
		return errors.New("description: at most 5000 characters")
	}
	return req.Filter.validate()
}

func collectionSlugTaken(slug string, exceptID int) bool {
	var n int
	db.QueryRow("SELECT COUNT(*) FROM collections WHERE slug = ? AND id <> ?", slug, exceptID).Scan(&n)
	return n > 0
}

// POST /api/v1/collections — admin.
func createCollection(w http.ResponseWriter, r *http.Request) {
	if !requireAdminCaller(w, r) {
		return
	}
	var req collectionRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if err := req.validate(); err != nil {
		writeError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if collectionSlugTaken(req.Slug, 0) {
		writeFieldError(w, "slug", fieldDuplicate, "slug already in use", http.StatusConflict)
		return
	}
	fj, _ := json.Marshal(req.Filter)
	now := time.Now().Unix()
	var id int
	if err := db.QueryRow(`INSERT INTO collections (slug, name, description, filter_json, show_on_home, sort_order, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`, req.Slug, req.Name, req.Description, string(fj), boolToInt(req.ShowOnHome), req.SortOrder, now, now).Scan(&id); err != nil {
		writeInternalError(w, err)
		return
	}
	c, err := getCollectionByRef(strconv.Itoa(id))
	if err != nil {
		writeInternalError(w, err)
		return
	}
	w.Header().Set("Location", "/api/v1/collections/"+c.Slug)
	writeJSONStatus(w, http.StatusCreated, c)
}

// PUT /api/v1/collections/{id} — admin, full replace.
func updateCollection(w http.ResponseWriter, r *http.Request) {
	if !requireAdminCaller(w, r) {
		return
	}
	id, ok := requireIntPathValue(w, r, "id", "invalid id")
	if !ok {
		return
	}
	var req collectionRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if err := req.validate(); err != nil {
		writeError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if collectionSlugTaken(req.Slug, id) {
		writeFieldError(w, "slug", fieldDuplicate, "slug already in use", http.StatusConflict)
		return
	}
	fj, _ := json.Marshal(req.Filter)
	res, err := db.Exec(`UPDATE collections SET slug=?, name=?, description=?, filter_json=?, show_on_home=?, sort_order=?, updated_at=? WHERE id=?`,
		req.Slug, req.Name, req.Description, string(fj), boolToInt(req.ShowOnHome), req.SortOrder, time.Now().Unix(), id)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeError(w, "Collection not found", http.StatusNotFound)
		return
	}
	c, err := getCollectionByRef(strconv.Itoa(id))
	if err != nil {
		writeInternalError(w, err)
		return
	}
	c.UpcomingCount = collectionUpcomingCount(c.Filter, time.Now())
	writeJSON(w, c)
}

// DELETE /api/v1/collections/{id} — admin.
func deleteCollection(w http.ResponseWriter, r *http.Request) {
	if !requireAdminCaller(w, r) {
		return
	}
	id, ok := requireIntPathValue(w, r, "id", "invalid id")
	if !ok {
		return
	}
	res, err := db.Exec("DELETE FROM collections WHERE id = ?", id)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeError(w, "Collection not found", http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// collectionPreviewEvent is one row of the admin preview.
type collectionPreviewEvent struct {
	ID        int    `json:"id"`
	Title     string `json:"title"`
	StartTime string `json:"start_time"`
	Town      string `json:"town,omitempty"`
}

// POST /api/v1/collections/preview — admin: the upcoming events a filter
// (not yet saved) matches, for the edit form's live preview.
func previewCollection(w http.ResponseWriter, r *http.Request) {
	if !requireAdminCaller(w, r) {
		return
	}
	var f CollectionFilter
	if !decodeJSONBody(w, r, &f) {
		return
	}
	if err := f.validate(); err != nil {
		writeError(w, err.Error(), http.StatusBadRequest)
		return
	}
	now := time.Now()
	where := "WHERE e.is_published = 1 AND e.end_time >= ?"
	args := []any{now.Unix()}
	applyCollectionFilter(f, now, &where, &args)
	// The radius needs rooms' inherited coordinates: queryEvents resolves them.
	events, err := queryEventsContext(r.Context(), db, eventListSelect+" "+where+" ORDER BY e.start_time ASC LIMIT 1000", args...)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	out := struct {
		Count  int                      `json:"count"`
		Events []collectionPreviewEvent `json:"events"`
	}{Events: []collectionPreviewEvent{}}
	for _, ev := range events {
		if !collectionInRadius(f, ev) {
			continue
		}
		out.Count++
		if len(out.Events) < 25 {
			p := collectionPreviewEvent{ID: ev.ID, Title: ev.Title, StartTime: ev.StartTime}
			if ev.Location != nil {
				p.Town = ev.Location.Town
			}
			out.Events = append(out.Events, p)
		}
	}
	writeJSON(w, out)
}
