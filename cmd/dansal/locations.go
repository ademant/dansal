package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ademant/dansal/internal/logging"
	"github.com/ademant/dansal/internal/sqlitedb"
	"github.com/ademant/dansal/internal/strutil"
)

type Location struct {
	ID              int             `json:"id"`
	Location        string          `json:"location"`
	ShortName       string          `json:"short_name,omitempty"`
	Address         string          `json:"address"`
	Zipcode         string          `json:"zipcode"`
	Town            string          `json:"town"`
	Country         string          `json:"country,omitempty"`
	CountryCode     string          `json:"country_code,omitempty"`
	Region          string          `json:"region,omitempty"`
	Latitude        *float64        `json:"latitude,omitempty"`
	Longitude       *float64        `json:"longitude,omitempty"`
	Geohash         string          `json:"geohash,omitempty"`
	Internetsite    string          `json:"internetsite"`
	OsmID           *int64          `json:"osm_id,omitempty"`
	OsmType         string          `json:"osm_type,omitempty"`
	WikidataID      string          `json:"wikidata_id,omitempty"`
	MBPlaceID       string          `json:"mb_place_id,omitempty"`
	CreatedAt       string          `json:"created_at"`
	UpdatedAt       int64           `json:"updated_at,omitempty"`
	UpdatedBy       string          `json:"updated_by,omitempty"`
	DistanceKm      *float64        `json:"distance_km,omitempty"`
	OrganizationIDs []int           `json:"organization_ids,omitempty"`
	NotesMd         string          `json:"notes_md,omitempty"`
	Attributes      map[string]bool `json:"attributes,omitempty"`
	Parking         string          `json:"parking,omitempty"`
	FloorCondition  string          `json:"floor_condition,omitempty"`
	NoStreetShoes   bool            `json:"no_street_shoes,omitempty"`
	// AccessibilityNote is free text on access details the yes/no attributes
	// can't express (entrance, steps, toilets, floor, seating; #2027). Not
	// inherited as a replacement: a room shows its building's note
	// (ParentAccessibilityNote, filled at read time) and its own.
	AccessibilityNote       string     `json:"accessibility_note,omitempty"`
	ParentAccessibilityNote string     `json:"parent_accessibility_note,omitempty"`
	Aliases                 []string   `json:"aliases,omitempty"`
	FutureEventCount        int        `json:"future_event_count,omitempty"`
	PastEventCount          int        `json:"past_event_count,omitempty"`
	ParentID                *int       `json:"parent_id,omitempty"`
	ParentName              string     `json:"parent_name,omitempty"`
	ParentShortName         string     `json:"parent_short_name,omitempty"`
	Children                []Location `json:"children,omitempty"`
	Capacity                *int       `json:"capacity,omitempty"`
	SizeSqm                 *int       `json:"size_sqm,omitempty"`
	PlanX                   *float64   `json:"plan_x,omitempty"` // room's position (0-1) on the parent building's site-plan image (#877)
	PlanY                   *float64   `json:"plan_y,omitempty"`
	SitePlanURL             string     `json:"site_plan_url,omitempty"` // set when this (top-level) location has an uploaded site-plan image
	// Media is the location's external link list (#1361); filled on the
	// single-location GET and on create/update responses only.
	Media []MediaLink `json:"media,omitempty"`
}

func validCountryCode(code string) bool {
	if code == "" {
		return true
	}
	if len(code) != 2 {
		return false
	}
	for _, c := range code {
		if c < 'A' || c > 'Z' {
			return false
		}
	}
	return true
}

// maxAccessibilityNoteLen caps locations.accessibility_note (#2027), counted
// in characters, not bytes.
const maxAccessibilityNoteLen = 1000

const accessibilityNoteTooLong = "accessibility_note must be at most 1000 characters"

// normalizeAccessibilityNote trims the note in place and reports whether it
// fits maxAccessibilityNoteLen.
func normalizeAccessibilityNote(s *string) bool {
	*s = strings.TrimSpace(*s)
	return utf8.RuneCountInString(*s) <= maxAccessibilityNoteLen
}

// validPlanCoord accepts nil (not set) or a value within the 0-1 percentage
// range used for a room's position on its building's site-plan image (#877).
func validPlanCoord(v *float64) bool {
	return v == nil || (*v >= 0 && *v <= 1)
}

type LocationCreateRequest struct {
	// AllowNearby saves even when another top-level venue lies in the same
	// geohash cell (#2238); without it that answers 409 reason "geohash".
	AllowNearby       bool            `json:"allow_nearby,omitempty"`
	Location          string          `json:"location"`
	ShortName         string          `json:"short_name"`
	Address           string          `json:"address"`
	Zipcode           string          `json:"zipcode"`
	Town              string          `json:"town"`
	Country           string          `json:"country"`
	CountryCode       string          `json:"country_code"`
	Region            string          `json:"region"`
	Latitude          *float64        `json:"latitude,omitempty"`
	Longitude         *float64        `json:"longitude,omitempty"`
	Internetsite      string          `json:"internetsite"`
	OsmID             *int64          `json:"osm_id,omitempty"`
	OsmType           string          `json:"osm_type,omitempty"`
	WikidataID        string          `json:"wikidata_id,omitempty"`
	MBPlaceID         string          `json:"mb_place_id,omitempty"`
	OrganizationIDs   []int           `json:"organization_ids,omitempty"`
	NotesMd           string          `json:"notes_md"`
	Attributes        map[string]bool `json:"attributes,omitempty"`
	Parking           string          `json:"parking,omitempty" enum:"none,free,paid"`
	FloorCondition    string          `json:"floor_condition,omitempty" enum:"parquet,stone,tiles,grass,sand,pavement,carpet"`
	NoStreetShoes     bool            `json:"no_street_shoes,omitempty"`
	AccessibilityNote string          `json:"accessibility_note,omitempty"`
	Aliases           []string        `json:"aliases,omitempty"`
	ParentID          *int            `json:"parent_id,omitempty"`
	Capacity          *int            `json:"capacity,omitempty"`
	SizeSqm           *int            `json:"size_sqm,omitempty"`
	PlanX             *float64        `json:"plan_x,omitempty"`
	PlanY             *float64        `json:"plan_y,omitempty"`
	// Media replaces the external link list when present ([] clears);
	// omitted leaves it untouched (#1361).
	Media *[]MediaLink `json:"media,omitempty"`
}

// locationCols is the shared SELECT column list used by all location queries.
// Must match the scanLocation scan order exactly.
const locationCols = `l.id, l.location, COALESCE(l.short_name,''), COALESCE(l.address,''), COALESCE(l.zipcode,''),
	COALESCE(l.town,''), COALESCE(l.country,''), COALESCE(l.country_code,''), COALESCE(l.region,''),
	l.latitude, l.longitude, COALESCE(l.internetsite,''), l.osm_id, COALESCE(l.osm_type,''),
	COALESCE(l.geohash,''), COALESCE(l.wikidata_id,''), COALESCE(l.mb_place_id,''),
	l.created_at, COALESCE(l.updated_at,0), COALESCE(GROUP_CONCAT(lo.organization_id),''), COALESCE(l.notes_md,''),
	COALESCE(l.attributes,'{}'), COALESCE(l.parking,''), COALESCE(l.floor_condition,''), COALESCE(l.no_street_shoes,0), COALESCE((SELECT GROUP_CONCAT(la.alias,'||') FROM location_aliases la WHERE la.location_id=l.id),''), COALESCE(l.updated_by,''), l.parent_id, l.capacity, l.size_sqm, l.plan_x, l.plan_y, COALESCE(l.accessibility_note,'')`

// scanLocation scans a locationCols row into loc. Extra destination pointers
// (e.g. for appended future/past event count columns) can be passed via extra.
func scanLocation(s scanner, loc *Location, extra ...any) error {
	var orgIDsStr, attrsJSON, aliasesStr string
	dest := []any{&loc.ID, &loc.Location, &loc.ShortName, &loc.Address,
		&loc.Zipcode, &loc.Town, &loc.Country, &loc.CountryCode, &loc.Region,
		&loc.Latitude, &loc.Longitude, &loc.Internetsite, &loc.OsmID, &loc.OsmType,
		&loc.Geohash, &loc.WikidataID, &loc.MBPlaceID,
		&loc.CreatedAt, &loc.UpdatedAt, &orgIDsStr, &loc.NotesMd, &attrsJSON, &loc.Parking, &loc.FloorCondition, &loc.NoStreetShoes, &aliasesStr, &loc.UpdatedBy, &loc.ParentID, &loc.Capacity, &loc.SizeSqm, &loc.PlanX, &loc.PlanY, &loc.AccessibilityNote}
	if err := s.Scan(append(dest, extra...)...); err != nil {
		return err
	}
	if hasLocationImage(loc.ID) {
		loc.SitePlanURL = "/api/v1/location-images/" + strconv.Itoa(loc.ID)
	}
	if attrsJSON != "" && attrsJSON != "{}" {
		json.Unmarshal([]byte(attrsJSON), &loc.Attributes)
	}
	if aliasesStr != "" {
		loc.Aliases = strings.Split(aliasesStr, "||")
	}
	loc.OrganizationIDs = parseOrgIDs(orgIDsStr)
	if loc.Geohash == "" && loc.Latitude != nil && loc.Longitude != nil {
		loc.Geohash = geohashEncode(*loc.Latitude, *loc.Longitude, 7)
	}
	return nil
}

// getLocationByID loads a single location row by primary key, consolidating
// the locationCols+scanLocation query that was hand-copied at every
// by-id call site (#1511). id is typically an int, but a handler's raw
// r.PathValue("id") string works too — SQLite's INTEGER affinity on l.id
// coerces a numeric string on comparison.
func getLocationByID(q querier, id any) (Location, error) {
	var loc Location
	err := scanLocation(q.QueryRow(`SELECT `+locationCols+`
		FROM locations l LEFT JOIN location_organizations lo ON l.id=lo.location_id
		WHERE l.id=? GROUP BY l.id`, id), &loc)
	return loc, err
}

// inheritLocationFields fills child's empty address/coordinate fields from
// an already-loaded parent. A room (child location) is stored without its
// own address/geo so building corrections propagate automatically instead
// of drifting out of sync with copies (#687).
func inheritLocationFields(child, parent *Location) {
	if child.Address == "" {
		child.Address = parent.Address
	}
	if child.Zipcode == "" {
		child.Zipcode = parent.Zipcode
	}
	if child.Town == "" {
		child.Town = parent.Town
	}
	if child.Country == "" {
		child.Country = parent.Country
	}
	if child.CountryCode == "" {
		child.CountryCode = parent.CountryCode
	}
	if child.Region == "" {
		child.Region = parent.Region
	}
	if child.Latitude == nil {
		child.Latitude = parent.Latitude
	}
	if child.Longitude == nil {
		child.Longitude = parent.Longitude
	}
	if child.Geohash == "" {
		child.Geohash = parent.Geohash
	}
	if child.Parking == "" {
		child.Parking = parent.Parking
	}
	child.ParentAccessibilityNote = parent.AccessibilityNote
}

// resolvedLocation looks up loc's parent (if any) and fills inherited
// fields via inheritLocationFields. Use when the parent wasn't already
// loaded in the same batch (see getLocations for the batched variant).
func resolvedLocation(loc *Location) {
	if loc.ParentID == nil {
		return
	}
	parent, err := getLocationByID(db, *loc.ParentID)
	if err != nil {
		return
	}
	adoptParent(loc, &parent)
}

// adoptParent applies a room's building: inherited address/coordinates/
// parking and the parent's names.
func adoptParent(loc, parent *Location) {
	inheritLocationFields(loc, parent)
	loc.ParentName = parent.Location
	loc.ParentShortName = parent.ShortName
}

func attrsJSON(attrs map[string]bool) string {
	if len(attrs) == 0 {
		return "{}"
	}
	b, _ := json.Marshal(attrs)
	return string(b)
}

// syncLocationAliases replaces a location's aliases. Call it in the same
// transaction as the location write (#2413).
func syncLocationAliases(q querier, locationID int, aliases []string) error {
	if _, err := q.Exec("DELETE FROM location_aliases WHERE location_id=?", locationID); err != nil {
		return err
	}
	clean := make([]string, 0, len(aliases))
	for _, a := range aliases {
		if a = strings.TrimSpace(a); a != "" {
			clean = append(clean, a)
		}
	}
	return batchInsertPairs(q, "location_aliases", "location_id", "alias", locationID, clean)
}

func parseOrgIDs(s string) []int {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	ids := make([]int, 0, len(parts))
	for _, p := range parts {
		if n, err := strconv.Atoi(strings.TrimSpace(p)); err == nil {
			ids = append(ids, n)
		}
	}
	return ids
}

// syncLocationOrgs replaces a location's organization links. Call it in the
// same transaction as the location write (#2413).
func syncLocationOrgs(q querier, locationID int, orgIDs []int) error {
	if _, err := q.Exec("DELETE FROM location_organizations WHERE location_id = ?", locationID); err != nil {
		return err
	}
	return batchInsertPairs(q, "location_organizations", "location_id", "organization_id", locationID, orgIDs)
}

// writeLocationSaveErr answers a failed location write.
func writeLocationSaveErr(w http.ResponseWriter, err error) {
	if isForeignKeyErr(err) {
		writeFieldError(w, "organization_ids", fieldInvalid, "organization_ids or parent_id names a record that does not exist", http.StatusBadRequest)
		return
	}
	writeInternalError(w, err)
}

// locationHasOrgMember reports whether userID belongs to an organization
// linked to the location or, for a room, to its building (#2437).
func locationHasOrgMember(locationID, userID int) bool {
	var count int
	db.QueryRow(`SELECT COUNT(*) FROM location_organizations lo
		JOIN organization_members om ON lo.organization_id = om.organization_id
		WHERE (lo.location_id = ?1 OR lo.location_id = (SELECT parent_id FROM locations WHERE id = ?1))
		AND om.user_id = ?2`, locationID, userID).Scan(&count)
	return count > 0
}

type LocationCreateResponse struct {
	Location         Location   `json:"location"`
	SimilarLocations []Location `json:"similar_locations,omitempty"`
}

// Address parsing — same patterns as dansal_admin fill-location-fields.
var (
	locPatternFull    = regexp.MustCompile(`^[^,]+,\s*(.+?),\s*(\d{5})\s+(.+)$`)
	locPatternNoZip   = regexp.MustCompile(`^[^,]+,\s*(.+?\s+\d+\w*),\s*([A-ZÄÖÜ].+)$`)
	locPatternZipOnly = regexp.MustCompile(`^[^,]+,\s*(\d{5})\s+(.+)$`)
	trailingNr        = regexp.MustCompile(`\s+\d+\w*$`)
)

type locationParsed struct{ street, town string }

func parseLocationNameServer(name string) (locationParsed, bool) {
	if m := locPatternFull.FindStringSubmatch(name); m != nil {
		return locationParsed{street: strings.TrimSpace(m[1]), town: strings.TrimSpace(m[3])}, true
	}
	if m := locPatternNoZip.FindStringSubmatch(name); m != nil {
		return locationParsed{street: strings.TrimSpace(m[1]), town: strings.TrimSpace(m[2])}, true
	}
	if m := locPatternZipOnly.FindStringSubmatch(name); m != nil {
		return locationParsed{town: strings.TrimSpace(m[2])}, true
	}
	return locationParsed{}, false
}

func streetBase(address string) string {
	return strings.TrimSpace(trailingNr.ReplaceAllString(address, ""))
}

// similarLocations returns locations on the same street (ignoring house number)
// in the same town whose name differs from the one being created.
func similarLocations(name, street, town string) []Location {
	if town == "" {
		return nil
	}
	base := streetBase(street)
	var rows *sql.Rows
	var err error
	const cols = `SELECT ` + locationCols + `
		FROM locations l LEFT JOIN location_organizations lo ON l.id=lo.location_id`
	if base != "" {
		rows, err = db.Query(cols+`
			WHERE l.town=? AND l.address!='' AND (l.address=? OR l.address LIKE ?) AND l.location!=?
			GROUP BY l.id`,
			town, base, base+" %", name,
		)
	} else {
		rows, err = db.Query(cols+`
			WHERE l.town=? AND l.location!=?
			GROUP BY l.id`,
			town, name,
		)
	}
	if err != nil {
		return nil
	}
	defer rows.Close()
	var result []Location
	for rows.Next() {
		var loc Location
		if err := scanLocation(rows, &loc); err != nil {
			continue
		}
		result = append(result, loc)
	}
	if err := rows.Err(); err != nil {
		logging.Errorf("similarLocations: %v", err)
	}
	return result
}

// LocationMergePatchRequest is the body accepted by PATCH /api/v1/locations/{id}
// (Content-Type: application/merge-patch+json — RFC 7396). Every field is a
// pointer: an omitted key leaves the existing value unchanged; a present key
// sets it (an explicit "" clears a plain text field). Array/map fields
// (organization_ids, attributes, aliases) are replaced wholesale when
// present, never merged element-by-element. As with events (#721), clearing
// a field that is itself optional at the domain level isn't distinguishable
// from omitting it through a single pointer — send a full PUT for that case.
type LocationMergePatchRequest struct {
	AllowNearby     *bool    `json:"allow_nearby,omitempty"` // #2238, see LocationCreateRequest
	Location        *string  `json:"location,omitempty"`
	ShortName       *string  `json:"short_name,omitempty"`
	Address         *string  `json:"address,omitempty"`
	Zipcode         *string  `json:"zipcode,omitempty"`
	Town            *string  `json:"town,omitempty"`
	Country         *string  `json:"country,omitempty"`
	CountryCode     *string  `json:"country_code,omitempty"`
	Region          *string  `json:"region,omitempty"`
	Latitude        *float64 `json:"latitude,omitempty"`
	Longitude       *float64 `json:"longitude,omitempty"`
	Internetsite    *string  `json:"internetsite,omitempty"`
	OsmID           *int64   `json:"osm_id,omitempty"`
	OsmType         *string  `json:"osm_type,omitempty"`
	WikidataID      *string  `json:"wikidata_id,omitempty"`
	MBPlaceID       *string  `json:"mb_place_id,omitempty"`
	OrganizationIDs *[]int   `json:"organization_ids,omitempty"`
	NotesMd         *string  `json:"notes_md,omitempty"`
	// Attributes is merged key by key (RFC 7396, #2103): a key set to
	// true/false overwrites that attribute, null removes it ("not
	// specified"), and keys left out keep their stored value. PUT still
	// replaces the whole map.
	Attributes        *map[string]*bool `json:"attributes,omitempty"`
	Parking           *string           `json:"parking,omitempty" enum:"none,free,paid"`
	FloorCondition    *string           `json:"floor_condition,omitempty" enum:"parquet,stone,tiles,grass,sand,pavement,carpet"`
	NoStreetShoes     *bool             `json:"no_street_shoes,omitempty"`
	AccessibilityNote *string           `json:"accessibility_note,omitempty"`
	Aliases           *[]string         `json:"aliases,omitempty"`
	ParentID          *int              `json:"parent_id,omitempty"`
	Capacity          *int              `json:"capacity,omitempty"`
	SizeSqm           *int              `json:"size_sqm,omitempty"`
	PlanX             *float64          `json:"plan_x,omitempty"`
	PlanY             *float64          `json:"plan_y,omitempty"`
	// Media replaces the external link list when present (#1361).
	Media *[]MediaLink `json:"media,omitempty"`
}

// GET /api/v1/locations - List all locations
func getLocations(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	// Determine if lat/lng/radius geo search is requested (for haversine distance).
	var geoLat, geoLng float64
	var geoRadius float64
	hasGeoRadius := false
	if latStr, lngStr, radStr := q.Get("lat"), q.Get("lng"), q.Get("radius"); latStr != "" && lngStr != "" && radStr != "" {
		lat, latErr := strconv.ParseFloat(latStr, 64)
		lng, lngErr := strconv.ParseFloat(lngStr, 64)
		rad, radErr := strconv.ParseFloat(radStr, 64)
		if latErr == nil && lngErr == nil && radErr == nil && rad > 0 {
			geoLat, geoLng, geoRadius = lat, lng, rad
			hasGeoRadius = true
		}
	}

	withCounts := q.Get("with_event_counts") == "true"
	{ // #2145: list ETag over the tables this response reads
		tables := []string{"locations", "location_aliases", "location_organizations"}
		if withCounts {
			tables = append(tables, "events")
		}
		if checkListETag(w, r, tables, withCounts) {
			return
		}
	}

	query := `SELECT ` + locationCols
	if withCounts {
		query += `, COALESCE(ec.future_count,0), COALESCE(ec.past_count,0)`
	}
	query += ` FROM locations l LEFT JOIN location_organizations lo ON l.id=lo.location_id`
	if withCounts {
		query += ` LEFT JOIN (
			SELECT location_id,
				SUM(CASE WHEN start_time > strftime('%s','now') AND is_published=1 THEN 1 ELSE 0 END) AS future_count,
				SUM(CASE WHEN start_time <= strftime('%s','now') AND is_published=1 THEN 1 ELSE 0 END) AS past_count
			FROM events WHERE location_id IS NOT NULL GROUP BY location_id
		) ec ON ec.location_id = l.id`
	}
	var args []any
	where := false

	addWhere := newWhereAppender(&query, &where, &args)

	if country := q.Get("country"); country != "" {
		codes, err := parseCountryCodes(country)
		if err != nil {
			writeError(w, err.Error(), http.StatusBadRequest)
			return
		}
		addWhere("l.country_code IN (" + sqlPlaceholders(len(codes)) + ")")
		for _, c := range codes {
			args = append(args, c)
		}
	}

	// Task A: name, town, org_id filters
	if name := q.Get("name"); name != "" {
		addWhere(`LOWER(l.location) LIKE LOWER(?) ESCAPE '\'`, "%"+escapeLike(name)+"%")
	}
	if town := q.Get("town"); town != "" {
		addWhere(`l.town LIKE ? ESCAPE '\'`, "%"+escapeLike(town)+"%")
	}
	if orgIDStr := q.Get("org_id"); orgIDStr != "" {
		if orgID, err := strconv.Atoi(orgIDStr); err == nil {
			addWhere("EXISTS (SELECT 1 FROM location_organizations lo2 WHERE lo2.location_id=l.id AND lo2.organization_id=?)", orgID)
		}
	}
	if osmIDStr, osmType := q.Get("osm_id"), q.Get("osm_type"); osmIDStr != "" && osmType != "" {
		if osmID, err := strconv.ParseInt(osmIDStr, 10, 64); err == nil {
			addWhere("l.osm_id=? AND l.osm_type=?", osmID, osmType)
		}
	}

	// Task B: bbox and lat/lng/radius geo filters
	if bboxStr := q.Get("bbox"); bboxStr != "" {
		parts := strings.Split(bboxStr, ",")
		if len(parts) == 4 {
			minLng, e1 := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
			minLat, e2 := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
			maxLng, e3 := strconv.ParseFloat(strings.TrimSpace(parts[2]), 64)
			maxLat, e4 := strconv.ParseFloat(strings.TrimSpace(parts[3]), 64)
			if e1 == nil && e2 == nil && e3 == nil && e4 == nil {
				addWhere("l.latitude BETWEEN ? AND ? AND l.longitude BETWEEN ? AND ? AND l.latitude IS NOT NULL", minLat, maxLat, minLng, maxLng)
			}
		}
	} else if hasGeoRadius {
		minLat, maxLat, minLng, maxLng := geohashRadiusToBBox(geoLat, geoLng, geoRadius)
		addWhere("l.latitude BETWEEN ? AND ? AND l.longitude BETWEEN ? AND ? AND l.latitude IS NOT NULL", minLat, maxLat, minLng, maxLng)
	}

	query += " GROUP BY l.id"
	writeTotalCountHeader(w, query, args)
	applyListPagination(r, "l.location ASC", &query, &args)

	rows, err := db.QueryContext(r.Context(), query, args...)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	defer rows.Close()

	accept := r.Header.Get("Accept")

	locations := []Location{}
	for rows.Next() {
		var location Location
		if withCounts {
			if err := scanLocation(rows, &location, &location.FutureEventCount, &location.PastEventCount); err != nil {
				writeInternalError(w, err)
				return
			}
		} else if err := scanLocation(rows, &location); err != nil {
			writeInternalError(w, err)
			return
		}
		if hasGeoRadius && location.Latitude != nil && location.Longitude != nil {
			d := haversineKm(geoLat, geoLng, *location.Latitude, *location.Longitude)
			location.DistanceKm = &d
		}
		locations = append(locations, location)
	}
	if err := rows.Err(); err != nil {
		writeInternalError(w, err)
		return
	}

	// Attach children (rooms) in a single batch query to avoid N+1, inheriting
	// address/coordinates from the parent already loaded in this same result set.
	if len(locations) > 0 {
		byID := make(map[int]*Location, len(locations))
		ids := make([]string, len(locations))
		for i := range locations {
			byID[locations[i].ID] = &locations[i]
			ids[i] = strconv.Itoa(locations[i].ID)
		}
		childRows, err := db.QueryContext(r.Context(), `SELECT `+locationCols+`
			FROM locations l LEFT JOIN location_organizations lo ON l.id=lo.location_id
			WHERE l.parent_id IN (`+strings.Join(ids, ",")+`) GROUP BY l.id ORDER BY l.parent_id, l.id`)
		if err == nil {
			for childRows.Next() {
				var child Location
				if scanLocation(childRows, &child) == nil && child.ParentID != nil {
					if parent, ok := byID[*child.ParentID]; ok {
						inheritLocationFields(&child, parent)
						parent.Children = append(parent.Children, child)
					}
				}
			}
			if err := childRows.Err(); err != nil {
				writeInternalError(w, err)
				return
			}
			childRows.Close()
		}
	}

	if strings.Contains(accept, "application/geo+json") {
		writeLocationGeoJSON(w, locations)
	} else if strings.Contains(accept, "application/atom+xml") {
		writeLocationsAtom(w, r, locations)
	} else {
		writeJSON(w, hidePeople(w, r, locations...))
	}
}

// POST /api/v1/locations - Create one or more locations
func createLocation(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	callerID, requesterRole := callerFromRequest(r)

	body, ok := readBodyOrError(w, r)
	if !ok {
		return
	}

	var reqs []LocationCreateRequest
	if json.Unmarshal(body, &reqs) != nil || len(reqs) == 0 || reqs[0].Location == "" {
		var single LocationCreateRequest
		if err := json.Unmarshal(body, &single); err != nil {
			writeError(w, "Invalid request body", http.StatusBadRequest)
			return
		}
		reqs = []LocationCreateRequest{single}
	}

	// Validate all items before inserting any.
	normalizedMedia := make([][]MediaLink, len(reqs))
	for i, req := range reqs {
		if req.Media != nil {
			links, err := normalizeMediaLinks(*req.Media)
			if err != nil {
				writeError(w, err.Error(), http.StatusBadRequest)
				return
			}
			normalizedMedia[i] = links
		}
		if req.Location == "" {
			writeFieldError(w, "location", fieldRequired, "location is required", http.StatusBadRequest)
			return
		}
		if !validCountryCode(req.CountryCode) {
			writeFieldError(w, "country_code", fieldInvalid, "country_code must be 2 uppercase letters (e.g. 'DE') or empty", http.StatusBadRequest)
			return
		}
		if !validParking(req.Parking) {
			writeError(w, "invalid parking value", http.StatusBadRequest)
			return
		}
		if !validFloorCondition(req.FloorCondition) {
			writeError(w, "invalid floor_condition value", http.StatusBadRequest)
			return
		}
		if !validPlanCoord(req.PlanX) || !validPlanCoord(req.PlanY) {
			writeError(w, "plan_x/plan_y must be between 0 and 1", http.StatusBadRequest)
			return
		}
		if !normalizeAccessibilityNote(&req.AccessibilityNote) {
			writeError(w, accessibilityNoteTooLong, http.StatusBadRequest)
			return
		}
		if req.ParentID != nil {
			parentParentID, err := locationParentID(db, *req.ParentID)
			if errors.Is(err, sql.ErrNoRows) {
				writeError(w, "parent_id not found", http.StatusBadRequest)
				return
			} else if err != nil {
				writeInternalError(w, err)
				return
			}
			if parentParentID.Valid {
				writeError(w, "parent_id must reference a top-level location, not another child", http.StatusBadRequest)
				return
			}
		}
	}
	if requesterRole != RoleAdmin {
		if requesterRole != RoleUser && requesterRole != RolePublisher {
			writeError(w, "Forbidden", http.StatusForbidden)
			return
		}
		checked := make(map[int]bool)
		for _, req := range reqs {
			if len(req.OrganizationIDs) == 0 {
				writeError(w, "organization_ids is required", http.StatusBadRequest)
				return
			}
			for _, orgID := range req.OrganizationIDs {
				member, seen := checked[orgID]
				if !seen {
					member = isOrgMember(callerID, orgID)
					checked[orgID] = member
				}
				if !member {
					writeError(w, "Forbidden: not a member of the specified organization", http.StatusForbidden)
					return
				}
			}
		}
	}

	// #1951: validate every website before inserting anything.
	for i := range reqs {
		if !checkWebsite(w, "internetsite", &reqs[i].Internetsite) {
			return
		}
	}

	actor := personActor(db, callerID)
	results := make([]LocationCreateResponse, 0, len(reqs))
	for reqIdx, req := range reqs {
		req.Location = decodeHTMLEntities(req.Location)
		req.ShortName = decodeHTMLEntities(req.ShortName)
		req.Address = decodeHTMLEntities(req.Address)
		req.Town = decodeHTMLEntities(req.Town)
		// Derive street and town for the duplicate-street check.
		// Prefer explicit request fields; fall back to parsing the location name.
		street, town := req.Address, req.Town
		if street == "" || town == "" {
			if parsed, ok := parseLocationNameServer(req.Location); ok {
				if street == "" {
					street = parsed.street
				}
				if town == "" {
					town = parsed.town
				}
			}
		}
		// Check for duplicate OSM place before insert.
		if req.OsmID != nil && req.OsmType != "" {
			var existingID int
			if db.QueryRow("SELECT id FROM locations WHERE osm_type=? AND osm_id=?", req.OsmType, *req.OsmID).Scan(&existingID) == nil {
				w.WriteHeader(http.StatusConflict)
				json.NewEncoder(w).Encode(map[string]any{"error": "location already exists", "existing_id": existingID, "reason": "osm"})
				return
			}
		}

		similar := similarLocations(req.Location, street, town)

		insertGH := ""
		if req.Latitude != nil && req.Longitude != nil {
			insertGH = geohashEncode(*req.Latitude, *req.Longitude, 7)
		}
		if !checkGeohashAvailable(w, insertGH, req.ParentID, "0", req.AllowNearby) {
			return
		}
		var id int64
		err := inTx(func(tx *sql.Tx) error {
			result, err := tx.Exec(
				"INSERT INTO locations (location, short_name, address, zipcode, town, country, country_code, region, latitude, longitude, internetsite, osm_id, osm_type, geohash, wikidata_id, mb_place_id, notes_md, attributes, parking, floor_condition, no_street_shoes, parent_id, capacity, size_sqm, plan_x, plan_y, accessibility_note, updated_by, updated_by_id, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, strftime('%s','now'))",
				// nullIfEmpty(insertGH): geo-less → NULL, not "" (#1087).
				req.Location, req.ShortName, req.Address, req.Zipcode, req.Town, req.Country, req.CountryCode, req.Region, req.Latitude, req.Longitude, req.Internetsite, req.OsmID, req.OsmType, nullIfEmpty(insertGH), req.WikidataID, req.MBPlaceID, req.NotesMd, attrsJSON(req.Attributes), req.Parking, req.FloorCondition, req.NoStreetShoes, req.ParentID, req.Capacity, req.SizeSqm, req.PlanX, req.PlanY, req.AccessibilityNote, actor.Name, actor.idArg(),
			)
			if err != nil {
				return err
			}
			id, _ = result.LastInsertId()
			if err := syncLocationOrgs(tx, int(id), req.OrganizationIDs); err != nil {
				return err
			}
			if err := syncLocationAliases(tx, int(id), req.Aliases); err != nil {
				return err
			}
			if req.Media != nil {
				if err := replaceOwnerMedia(tx, ownerTypeLocation, int(id), normalizedMedia[reqIdx]); err != nil {
					return err
				}
			}
			return recordEntityCreated(tx, entityLocation, int(id), actor)
		})
		if err != nil {
			writeLocationSaveErr(w, err)
			return
		}
		loc := Location{
			ID:                int(id),
			Location:          req.Location,
			ShortName:         req.ShortName,
			Address:           req.Address,
			Zipcode:           req.Zipcode,
			Town:              req.Town,
			Country:           req.Country,
			CountryCode:       req.CountryCode,
			Region:            req.Region,
			Latitude:          req.Latitude,
			Longitude:         req.Longitude,
			Internetsite:      req.Internetsite,
			OsmID:             req.OsmID,
			OsmType:           req.OsmType,
			OrganizationIDs:   req.OrganizationIDs,
			NotesMd:           req.NotesMd,
			Attributes:        req.Attributes,
			Parking:           req.Parking,
			FloorCondition:    req.FloorCondition,
			AccessibilityNote: req.AccessibilityNote,
			ParentID:          req.ParentID,
			Capacity:          req.Capacity,
			SizeSqm:           req.SizeSqm,
			PlanX:             req.PlanX,
			PlanY:             req.PlanY,
			Media:             normalizedMedia[reqIdx],
		}
		results = append(results, LocationCreateResponse{Location: loc, SimilarLocations: similar})
	}

	if len(results) == 1 {
		w.Header().Set("Location", fmt.Sprintf("/api/v1/locations/%d", results[0].Location.ID))
	}
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(results)
}

// attachSitePlanData populates loc.Children and loc.SitePlanURL from loc's
// building — loc itself if it's already a top-level location, or its parent
// if loc is a room — for callers (e.g. getEvent, #885) that only fetch a
// single location row via a plain JOIN and so miss the two fields getLocation
// and getLocations both populate via their own batched child-fetch queries.
func attachSitePlanData(loc *Location) {
	if loc == nil {
		return
	}
	buildingID := loc.ID
	if loc.ParentID != nil {
		buildingID = *loc.ParentID
	}
	if hasLocationImage(buildingID) {
		loc.SitePlanURL = "/api/v1/location-images/" + strconv.Itoa(buildingID)
	}
	rows, err := db.Query(`SELECT `+locationCols+`
		FROM locations l LEFT JOIN location_organizations lo ON l.id=lo.location_id
		WHERE l.parent_id=? GROUP BY l.id ORDER BY l.id`, buildingID)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var child Location
		if scanLocation(rows, &child) == nil {
			loc.Children = append(loc.Children, child)
		}
	}
	if err := rows.Err(); err != nil {
		logging.Errorf("attachSitePlanData: %v", err)
	}
}

// GET /api/v1/locations/{id} - Get a specific location
func getLocation(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	location, err := getLocationByID(db, id)

	if errors.Is(err, sql.ErrNoRows) {
		if idWasAllocated("locations", id) {
			writeError(w, "Location is gone", http.StatusGone)
			return
		}
		writeError(w, "Location not found", http.StatusNotFound)
		return
	}
	if err != nil {
		writeInternalError(w, err)
		return
	}

	resolvedLocation(&location)
	childRows, err := db.Query(`SELECT `+locationCols+`
		FROM locations l LEFT JOIN location_organizations lo ON l.id=lo.location_id
		WHERE l.parent_id=? GROUP BY l.id ORDER BY l.id`, location.ID)
	if err == nil {
		for childRows.Next() {
			var child Location
			if scanLocation(childRows, &child) == nil {
				inheritLocationFields(&child, &location)
				location.Children = append(location.Children, child)
			}
		}
		if err := childRows.Err(); err != nil {
			writeInternalError(w, err)
			return
		}
		childRows.Close()
	}

	w.Header().Set("ETag", etagFromEpoch(location.UpdatedAt))

	location.Media = loadOwnerMedia(db, ownerTypeLocation, location.ID)

	accept := r.Header.Get("Accept")
	if strings.Contains(accept, "application/geo+json") {
		writeLocationGeoJSONSingle(w, location)
	} else if strings.Contains(accept, "application/atom+xml") {
		writeLocationsAtom(w, r, []Location{location})
	} else {
		writeJSON(w, hidePeople(w, r, location)[0])
	}
}

func writeLocationGeoJSON(w http.ResponseWriter, locations []Location) {
	w.Header().Set("Content-Type", "application/geo+json")
	features := make([]map[string]any, 0, len(locations))
	for _, loc := range locations {
		features = append(features, locationFeature(loc))
	}
	json.NewEncoder(w).Encode(map[string]any{
		"type":     "FeatureCollection",
		"features": features,
	})
}

func writeLocationGeoJSONSingle(w http.ResponseWriter, loc Location) {
	w.Header().Set("Content-Type", "application/geo+json")
	json.NewEncoder(w).Encode(locationFeature(loc))
}

func locationFeature(loc Location) map[string]any {
	var geometry any
	if loc.Latitude != nil && loc.Longitude != nil {
		geometry = map[string]any{
			"type":        "Point",
			"coordinates": []float64{*loc.Longitude, *loc.Latitude},
		}
	}
	return map[string]any{
		"type":       "Feature",
		"geometry":   geometry,
		"properties": loc,
	}
}

func writeLocationsAtom(w http.ResponseWriter, r *http.Request, locations []Location) {
	host := r.Host
	entries := make([]apiFeedEntry, 0, len(locations))
	for _, loc := range locations {
		e := apiFeedEntry{
			Title:   loc.Location,
			ID:      "https://" + host + "/api/v1/locations/" + strconv.Itoa(loc.ID),
			Updated: atomTime(loc.UpdatedAt),
			Summary: loc.Town,
		}
		if loc.Internetsite != "" {
			e.Links = append(e.Links, apiFeedLink{Rel: "alternate", Href: loc.Internetsite})
		}
		if loc.WikidataID != "" {
			e.Links = append(e.Links, apiFeedLink{Rel: "related", Href: "https://www.wikidata.org/wiki/" + loc.WikidataID})
		}
		entries = append(entries, e)
	}
	writeAtom(w, apiFeed{
		XMLNS:   "http://www.w3.org/2005/Atom",
		Title:   "Locations",
		ID:      "https://" + r.Host + "/api/v1/locations",
		Updated: atomTime(0),
		Entries: entries,
	})
}

// checkLocationWriteAccess enforces that non-admins are members of the
// location's organization (publishers included). Writes the error response
// and returns false if access should be denied.
func checkLocationWriteAccess(w http.ResponseWriter, callerID int, requesterRole, id string) bool {
	if requesterRole == RoleAdmin {
		return true
	}
	if requesterRole != RoleUser && requesterRole != RolePublisher {
		writeError(w, "Forbidden", http.StatusForbidden)
		return false
	}
	if !locationExists(db, id) {
		writeError(w, "Location not found", http.StatusNotFound)
		return false
	}
	idInt, _ := strconv.Atoi(id)
	if !locationHasOrgMember(idInt, callerID) {
		writeError(w, "Forbidden", http.StatusForbidden)
		return false
	}
	return true
}

// checkParentIDValid enforces the shared parent_id rules used by putLocation
// (PUT) and patchLocation (PATCH) (#1012): a location can't be its own
// parent, and the parent must itself be top-level (no grandparent chains).
// Writes the error response and returns false on violation.
func checkParentIDValid(w http.ResponseWriter, parentID *int, selfID int) bool {
	if parentID == nil {
		return true
	}
	if *parentID == selfID {
		writeError(w, "a location cannot be its own parent", http.StatusBadRequest)
		return false
	}
	parentParentID, err := locationParentID(db, *parentID)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, "parent_id not found", http.StatusBadRequest)
		return false
	} else if err != nil {
		writeInternalError(w, err)
		return false
	}
	if parentParentID.Valid {
		writeError(w, "parent_id must reference a top-level location, not another child", http.StatusBadRequest)
		return false
	}
	return true
}

// checkOsmIDAvailable enforces the shared osm_id/osm_type uniqueness check
// used by putLocation (PUT) and patchLocation (PATCH) (#1012) — a location
// already imported from the same OSM object must not be duplicated. Writes
// the 409 response (with the conflicting id) and returns false on conflict.
func checkOsmIDAvailable(w http.ResponseWriter, osmType string, osmID *int64, selfID string) bool {
	if osmID == nil || osmType == "" {
		return true
	}
	var existingID int
	if db.QueryRow("SELECT id FROM locations WHERE osm_type=? AND osm_id=? AND id!=?", osmType, *osmID, selfID).Scan(&existingID) == nil {
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(map[string]any{"error": "location already exists", "existing_id": existingID, "reason": "osm"})
		return false
	}
	return true
}

// checkGeohashAvailable answers 409 + existing_id + reason "geohash" when
// another top-level venue lies in the same geohash-7 cell (~150 m), so the
// admin sees "venue X is already here" (#1302) -- used by createLocations,
// putLocation (PUT) and patchLocation (PATCH). It's a hint, not a rule: two
// real venues can share a cell in a town, so allowNearby (request field
// allow_nearby) saves anyway (#2238). There's no UNIQUE index behind it any
// more. Rooms never collide: their coordinates come from the parent.
func checkGeohashAvailable(w http.ResponseWriter, geohash string, parentID *int, selfID string, allowNearby bool) bool {
	if geohash == "" || parentID != nil || allowNearby {
		return true
	}
	var existingID int
	if db.QueryRow("SELECT id FROM locations WHERE geohash=? AND parent_id IS NULL AND id!=? ORDER BY id LIMIT 1", geohash, selfID).Scan(&existingID) == nil {
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(map[string]any{"error": "location already exists", "existing_id": existingID, "reason": "geohash"})
		return false
	}
	return true
}

// locationUpdateFields holds the columns shared by putLocation (PUT) and
// patchLocation (PATCH)'s otherwise-identical final UPDATE (#1012).
type locationUpdateFields struct {
	Location, ShortName, Address, Zipcode, Town, Country, CountryCode, Region string
	Latitude, Longitude                                                       *float64
	Internetsite                                                              string
	OsmID                                                                     *int64
	OsmType, Geohash, WikidataID, MBPlaceID, NotesMd                          string
	Attributes                                                                map[string]bool
	Parking, FloorCondition                                                   string
	NoStreetShoes                                                             bool
	ParentID                                                                  *int
	Capacity, SizeSqm                                                         *int
	PlanX, PlanY                                                              *float64
	AccessibilityNote                                                         string
}

// nullIfEmpty converts an empty string to a SQL NULL. Used for geohash: a
// geo-less location stores NULL, not "" (#1087).
func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func writeLocationFields(q querier, id string, f locationUpdateFields, a changeActor) error {
	f.Location = decodeHTMLEntities(f.Location)
	f.ShortName = decodeHTMLEntities(f.ShortName)
	f.Address = decodeHTMLEntities(f.Address)
	f.Town = decodeHTMLEntities(f.Town)
	_, err := q.Exec(
		"UPDATE locations SET location=?, short_name=?, address=?, zipcode=?, town=?, country=?, country_code=?, region=?, latitude=?, longitude=?, internetsite=?, osm_id=?, osm_type=?, geohash=?, wikidata_id=?, mb_place_id=?, notes_md=?, attributes=?, parking=?, floor_condition=?, no_street_shoes=?, parent_id=?, capacity=?, size_sqm=?, plan_x=?, plan_y=?, accessibility_note=?, updated_at=strftime('%s','now'), updated_by=?, updated_by_id=? WHERE id=?",
		f.Location, f.ShortName, f.Address, f.Zipcode, f.Town, f.Country, f.CountryCode, f.Region, f.Latitude, f.Longitude, f.Internetsite, f.OsmID, f.OsmType, nullIfEmpty(f.Geohash), f.WikidataID, f.MBPlaceID, f.NotesMd, attrsJSON(f.Attributes), f.Parking, f.FloorCondition, f.NoStreetShoes, f.ParentID, f.Capacity, f.SizeSqm, f.PlanX, f.PlanY, f.AccessibilityNote, a.Name, a.idArg(), id,
	)
	if err == nil {
		// #2187: coordinates or parent may have changed.
		if n, convErr := strconv.Atoi(id); convErr == nil {
			syncLocationEventsGeohash(q, n)
		}
	}
	return err
}

// PUT /api/v1/locations/{id} — full replace. Requires the complete object;
// fields omitted from the body are cleared to their zero value, matching PUT
// semantics elsewhere (e.g. events).
func putLocation(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	callerID, requesterRole := callerFromRequest(r)
	id := r.PathValue("id")
	if !checkLocationWriteAccess(w, callerID, requesterRole, id) {
		return
	}

	var req LocationCreateRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.Location == "" {
		writeFieldError(w, "location", fieldRequired, "location is required", http.StatusBadRequest)
		return
	}
	if !validCountryCode(req.CountryCode) {
		writeFieldError(w, "country_code", fieldInvalid, "country_code must be 2 uppercase letters (e.g. 'DE') or empty", http.StatusBadRequest)
		return
	}
	if !validParking(req.Parking) {
		writeError(w, "invalid parking value", http.StatusBadRequest)
		return
	}
	if !validFloorCondition(req.FloorCondition) {
		writeError(w, "invalid floor_condition value", http.StatusBadRequest)
		return
	}
	if !validPlanCoord(req.PlanX) || !validPlanCoord(req.PlanY) {
		writeError(w, "plan_x/plan_y must be between 0 and 1", http.StatusBadRequest)
		return
	}
	if !normalizeAccessibilityNote(&req.AccessibilityNote) {
		writeError(w, accessibilityNoteTooLong, http.StatusBadRequest)
		return
	}
	var newMedia []MediaLink
	if req.Media != nil {
		var merr error
		if newMedia, merr = normalizeMediaLinks(*req.Media); merr != nil {
			writeError(w, merr.Error(), http.StatusBadRequest)
			return
		}
	}

	var existingUpdatedAt int64
	var existingUpdatedAtNull sql.NullInt64
	if err := db.QueryRow("SELECT updated_at FROM locations WHERE id=?", id).Scan(&existingUpdatedAtNull); err != nil {
		writeError(w, "Location not found", http.StatusNotFound)
		return
	}
	if existingUpdatedAtNull.Valid {
		existingUpdatedAt = existingUpdatedAtNull.Int64
	}
	if checkIfMatchConflict(w, r, existingUpdatedAt) {
		return
	}
	if !checkWebsite(w, "internetsite", &req.Internetsite) {
		return
	}
	idInt, _ := strconv.Atoi(id)
	if !checkParentIDValid(w, req.ParentID, idInt) {
		return
	}
	if !checkOsmIDAvailable(w, req.OsmType, req.OsmID, id) {
		return
	}

	gh := ""
	if req.Latitude != nil && req.Longitude != nil {
		gh = geohashEncode(*req.Latitude, *req.Longitude, 7)
	}
	if !checkGeohashAvailable(w, gh, req.ParentID, id, req.AllowNearby) {
		return
	}
	fields := locationUpdateFields{
		Location: req.Location, ShortName: req.ShortName, Address: req.Address, Zipcode: req.Zipcode,
		Town: req.Town, Country: req.Country, CountryCode: req.CountryCode, Region: req.Region,
		Latitude: req.Latitude, Longitude: req.Longitude, Internetsite: req.Internetsite,
		OsmID: req.OsmID, OsmType: req.OsmType, Geohash: gh, WikidataID: req.WikidataID, MBPlaceID: req.MBPlaceID,
		NotesMd: req.NotesMd, Attributes: req.Attributes, Parking: req.Parking, FloorCondition: req.FloorCondition,
		NoStreetShoes: req.NoStreetShoes, ParentID: req.ParentID, Capacity: req.Capacity, SizeSqm: req.SizeSqm,
		PlanX: req.PlanX, PlanY: req.PlanY, AccessibilityNote: req.AccessibilityNote,
	}
	if err := inTx(func(tx *sql.Tx) error {
		actor := personActor(tx, callerID)
		return trackEntityChange(tx, entityLocation, idInt, actor, func() error {
			if err := writeLocationFields(tx, id, fields, actor); err != nil {
				return err
			}
			if err := syncLocationOrgs(tx, idInt, req.OrganizationIDs); err != nil {
				return err
			}
			if err := syncLocationAliases(tx, idInt, req.Aliases); err != nil {
				return err
			}
			if req.Media != nil {
				return replaceOwnerMedia(tx, ownerTypeLocation, idInt, newMedia)
			}
			return nil
		})
	}); err != nil {
		writeLocationSaveErr(w, err)
		return
	}

	loc, err := getLocationByID(db, id)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	loc.Media = loadOwnerMedia(db, ownerTypeLocation, idInt)
	w.Header().Set("ETag", etagFromEpoch(loc.UpdatedAt))
	json.NewEncoder(w).Encode(loc)
}

// PATCH /api/v1/locations/{id} — partial merge (RFC 7396 JSON Merge Patch).
// Only fields present in the body are changed; omitted fields keep their
// current value. Requires Content-Type: application/merge-patch+json.
func patchLocation(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if ct := r.Header.Get("Content-Type"); ct != "application/merge-patch+json" {
		writeError(w, "PATCH requires Content-Type: application/merge-patch+json", http.StatusUnsupportedMediaType)
		return
	}

	callerID, requesterRole := callerFromRequest(r)
	id := r.PathValue("id")
	if !checkLocationWriteAccess(w, callerID, requesterRole, id) {
		return
	}

	var req LocationMergePatchRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	var patchMedia []MediaLink
	if req.Media != nil {
		var merr error
		if patchMedia, merr = normalizeMediaLinks(*req.Media); merr != nil {
			writeError(w, merr.Error(), http.StatusBadRequest)
			return
		}
	}
	if req.CountryCode != nil && !validCountryCode(*req.CountryCode) {
		writeFieldError(w, "country_code", fieldInvalid, "country_code must be 2 uppercase letters (e.g. 'DE') or empty", http.StatusBadRequest)
		return
	}
	if req.Parking != nil && !validParking(*req.Parking) {
		writeError(w, "invalid parking value", http.StatusBadRequest)
		return
	}
	if req.FloorCondition != nil && !validFloorCondition(*req.FloorCondition) {
		writeError(w, "invalid floor_condition value", http.StatusBadRequest)
		return
	}
	if req.AccessibilityNote != nil && !normalizeAccessibilityNote(req.AccessibilityNote) {
		writeError(w, accessibilityNoteTooLong, http.StatusBadRequest)
		return
	}
	if !validPlanCoord(req.PlanX) || !validPlanCoord(req.PlanY) {
		writeError(w, "plan_x/plan_y must be between 0 and 1", http.StatusBadRequest)
		return
	}

	loc, err := getLocationByID(db, id)
	if !rowOr404(w, err, "Location not found") {
		return
	}
	if checkIfMatchConflict(w, r, loc.UpdatedAt) {
		return
	}

	if req.Location != nil {
		loc.Location = decodeHTMLEntities(*req.Location)
	}
	if req.ShortName != nil {
		loc.ShortName = decodeHTMLEntities(*req.ShortName)
	}
	if req.Address != nil {
		loc.Address = decodeHTMLEntities(*req.Address)
	}
	if req.Zipcode != nil {
		loc.Zipcode = *req.Zipcode
	}
	if req.Town != nil {
		loc.Town = decodeHTMLEntities(*req.Town)
	}
	if req.Country != nil {
		loc.Country = *req.Country
	}
	if req.CountryCode != nil {
		loc.CountryCode = *req.CountryCode
	}
	if req.Region != nil {
		loc.Region = *req.Region
	}
	if req.Latitude != nil {
		loc.Latitude = req.Latitude
	}
	if req.Longitude != nil {
		loc.Longitude = req.Longitude
	}
	if req.Internetsite != nil {
		if !checkWebsite(w, "internetsite", req.Internetsite) {
			return
		}
		loc.Internetsite = *req.Internetsite
	}
	if req.OsmID != nil {
		loc.OsmID = req.OsmID
	}
	if req.OsmType != nil {
		loc.OsmType = *req.OsmType
	}
	if req.WikidataID != nil {
		loc.WikidataID = *req.WikidataID
	}
	if req.MBPlaceID != nil {
		loc.MBPlaceID = *req.MBPlaceID
	}
	if req.OrganizationIDs != nil {
		loc.OrganizationIDs = *req.OrganizationIDs
	}
	if req.NotesMd != nil {
		loc.NotesMd = *req.NotesMd
	}
	if req.Attributes != nil {
		loc.Attributes = mergeAttributes(loc.Attributes, *req.Attributes)
	}
	if req.Parking != nil {
		loc.Parking = *req.Parking
	}
	if req.FloorCondition != nil {
		loc.FloorCondition = *req.FloorCondition
	}
	if req.NoStreetShoes != nil {
		loc.NoStreetShoes = *req.NoStreetShoes
	}
	if req.AccessibilityNote != nil {
		loc.AccessibilityNote = *req.AccessibilityNote
	}
	if req.Aliases != nil {
		loc.Aliases = *req.Aliases
	}
	if req.ParentID != nil {
		loc.ParentID = req.ParentID
	}
	if req.Capacity != nil {
		loc.Capacity = req.Capacity
	}
	if req.SizeSqm != nil {
		loc.SizeSqm = req.SizeSqm
	}
	if req.PlanX != nil {
		loc.PlanX = req.PlanX
	}
	if req.PlanY != nil {
		loc.PlanY = req.PlanY
	}

	if !checkParentIDValid(w, loc.ParentID, loc.ID) {
		return
	}
	if !checkOsmIDAvailable(w, loc.OsmType, loc.OsmID, strconv.Itoa(loc.ID)) {
		return
	}

	gh := loc.Geohash
	if loc.Latitude != nil && loc.Longitude != nil {
		gh = geohashEncode(*loc.Latitude, *loc.Longitude, 7)
	}
	if !checkGeohashAvailable(w, gh, loc.ParentID, id, req.AllowNearby != nil && *req.AllowNearby) {
		return
	}
	fields := locationUpdateFields{
		Location: loc.Location, ShortName: loc.ShortName, Address: loc.Address, Zipcode: loc.Zipcode,
		Town: loc.Town, Country: loc.Country, CountryCode: loc.CountryCode, Region: loc.Region,
		Latitude: loc.Latitude, Longitude: loc.Longitude, Internetsite: loc.Internetsite,
		OsmID: loc.OsmID, OsmType: loc.OsmType, Geohash: gh, WikidataID: loc.WikidataID, MBPlaceID: loc.MBPlaceID,
		NotesMd: loc.NotesMd, Attributes: loc.Attributes, Parking: loc.Parking, FloorCondition: loc.FloorCondition,
		NoStreetShoes: loc.NoStreetShoes, ParentID: loc.ParentID, Capacity: loc.Capacity, SizeSqm: loc.SizeSqm,
		PlanX: loc.PlanX, PlanY: loc.PlanY, AccessibilityNote: loc.AccessibilityNote,
	}
	var updatedBy string
	if err := inTx(func(tx *sql.Tx) error {
		actor := personActor(tx, callerID)
		updatedBy = actor.Name
		return trackEntityChange(tx, entityLocation, loc.ID, actor, func() error {
			if err := writeLocationFields(tx, id, fields, actor); err != nil {
				return err
			}
			if req.OrganizationIDs != nil {
				if err := syncLocationOrgs(tx, loc.ID, loc.OrganizationIDs); err != nil {
					return err
				}
			}
			if req.Aliases != nil {
				if err := syncLocationAliases(tx, loc.ID, loc.Aliases); err != nil {
					return err
				}
			}
			if req.Media != nil {
				return replaceOwnerMedia(tx, ownerTypeLocation, loc.ID, patchMedia)
			}
			return nil
		})
	}); err != nil {
		writeLocationSaveErr(w, err)
		return
	}

	// writeLocationFields bumped updated_at server-side; reflect the new
	// value in the response ETag rather than the stale one read before the
	// write (#1128).
	loc.UpdatedBy = updatedBy
	db.QueryRow("SELECT COALESCE(updated_at,0) FROM locations WHERE id=?", loc.ID).Scan(&loc.UpdatedAt)
	loc.Media = loadOwnerMedia(db, ownerTypeLocation, loc.ID)
	w.Header().Set("ETag", etagFromEpoch(loc.UpdatedAt))
	json.NewEncoder(w).Encode(loc)
}

// POST /api/v1/locations/bulk-assign-org - Assign organization to locations.
// admin: any org, org_id may be nil (clears all). user: must be member of target org, org_id required.
func bulkAssignLocationOrg(w http.ResponseWriter, r *http.Request) {
	callerID, requesterRole := callerFromRequest(r)
	var req struct {
		IDs            []int `json:"ids"`
		OrganizationID *int  `json:"organization_id"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if len(req.IDs) == 0 {
		writeError(w, "invalid body", http.StatusBadRequest)
		return
	}
	if requesterRole != RoleAdmin {
		if requesterRole != RoleUser {
			writeError(w, "Forbidden", http.StatusForbidden)
			return
		}
		if req.OrganizationID == nil {
			writeError(w, "Forbidden: admin only for unassign-all", http.StatusForbidden)
			return
		}
		if !isOrgMember(callerID, *req.OrganizationID) {
			writeError(w, "Forbidden: not a member of the specified organization", http.StatusForbidden)
			return
		}
	}
	for _, locID := range req.IDs {
		err := trackedWrite(entityLocation, locID, callerID, func(tx *sql.Tx) error {
			if req.OrganizationID != nil {
				return insertJunctionRow(tx, "location_organizations", "location_id", "organization_id", locID, *req.OrganizationID)
			}
			_, err := tx.Exec("DELETE FROM location_organizations WHERE location_id=?", locID)
			return err
		})
		if err != nil && !sqlitedb.IsForeignKey(err) { // unknown ids were skipped before, still are
			writeInternalError(w, err)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// POST /api/v1/locations/unassign-org — deprecated alias (#1380) of
// DELETE /api/v1/locations/{id}/organizations/{org_id}; the body's
// location_id/organization_id become the path values.
var unassignLocationOrg = deprecatedAlias("/api/v1/locations/{id}/organizations/{org_id}", func(w http.ResponseWriter, r *http.Request) {
	var req struct {
		LocationID     int `json:"location_id"`
		OrganizationID int `json:"organization_id"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.LocationID == 0 || req.OrganizationID == 0 {
		writeError(w, "location_id and organization_id are required", http.StatusBadRequest)
		return
	}
	r.SetPathValue("id", strconv.Itoa(req.LocationID))
	r.SetPathValue("org_id", strconv.Itoa(req.OrganizationID))
	removeLocationOrganization(w, r)
})

// locationOrgPathValues reads {id} and {org_id} and applies the shared
// permission rule of the location–organization link: admin any org;
// user/publisher only organizations they belong to.
func locationOrgPathValues(w http.ResponseWriter, r *http.Request, roles ...string) (locID, orgID, callerID int, ok bool) {
	callerID, role := callerFromRequest(r)
	if locID, ok = requireIntPathValue(w, r, "id", "invalid id"); !ok {
		return
	}
	if orgID, ok = requireIntPathValue(w, r, "org_id", "invalid organization id"); !ok {
		return
	}
	if role != RoleAdmin {
		if !slices.Contains(roles, role) {
			writeError(w, "Forbidden", http.StatusForbidden)
			return 0, 0, 0, false
		}
		if !isOrgMember(callerID, orgID) {
			writeError(w, "Forbidden: not a member of the specified organization", http.StatusForbidden)
			return 0, 0, 0, false
		}
	}
	return locID, orgID, callerID, true
}

// PUT /api/v1/locations/{id}/organizations/{org_id} — link a location to an
// organization (#1380; locations can belong to several, hence the org id in
// the path). Idempotent. admin: any org. user/publisher: own orgs only.
func addLocationOrganization(w http.ResponseWriter, r *http.Request) {
	locID, orgID, callerID, ok := locationOrgPathValues(w, r, RoleUser, RolePublisher)
	if !ok {
		return
	}
	if !locationExists(db, locID) {
		writeError(w, "Location not found", http.StatusNotFound)
		return
	}
	if !orgExists(db, orgID) {
		writeError(w, "Organization not found", http.StatusNotFound)
		return
	}
	if err := trackedWrite(entityLocation, locID, callerID, func(tx *sql.Tx) error {
		return insertJunctionRow(tx, "location_organizations", "location_id", "organization_id", locID, orgID)
	}); err != nil {
		writeInternalError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// DELETE /api/v1/locations/{id}/organizations/{org_id} — unlink a location
// from an organization. Idempotent. admin: any org. user: own orgs only.
func removeLocationOrganization(w http.ResponseWriter, r *http.Request) {
	locID, orgID, callerID, ok := locationOrgPathValues(w, r, RoleUser)
	if !ok {
		return
	}
	if err := trackedWrite(entityLocation, locID, callerID, func(tx *sql.Tx) error {
		_, err := tx.Exec("DELETE FROM location_organizations WHERE location_id=? AND organization_id=?", locID, orgID)
		return err
	}); err != nil {
		writeInternalError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// DELETE /api/v1/locations/{id} - Delete a location
func deleteLocation(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	callerID, requesterRole := callerFromRequest(r)
	id := r.PathValue("id")

	if requesterRole != RoleAdmin {
		if requesterRole != RoleUser {
			writeError(w, "Forbidden", http.StatusForbidden)
			return
		}
		if !locationExists(db, id) {
			writeError(w, "Location not found", http.StatusNotFound)
			return
		}
		idInt, _ := strconv.Atoi(id)
		if !locationHasOrgMember(idInt, callerID) {
			writeError(w, "Forbidden: not a member of the location's organization", http.StatusForbidden)
			return
		}
		// Users may not delete a location that still has events assigned.
		var eventCount int
		db.QueryRow("SELECT COUNT(*) FROM events WHERE location_id=?", id).Scan(&eventCount)
		if eventCount > 0 {
			writeError(w, "Cannot delete: location has events assigned", http.StatusConflict)
			return
		}
	} else if reassignTo := r.URL.Query().Get("reassign_to"); reassignTo != "" && reassignTo != id {
		// Admin merge: reassign events and secondary-location rows before deletion
		// so that the FK constraint on events.location_id is satisfied.
		db.Exec("UPDATE events SET location_id=? WHERE location_id=?", reassignTo, id)
		db.Exec("UPDATE OR IGNORE event_locations SET location_id=? WHERE location_id=?", reassignTo, id)
		db.Exec("DELETE FROM event_locations WHERE location_id=?", id)
		if n, err := strconv.Atoi(reassignTo); err == nil {
			syncLocationEventsGeohash(db, n) // #2187
			if from, err := strconv.Atoi(id); err == nil {
				moveEntityChanges(db, entityLocation, from, n) // #2438: the survivor keeps the history
			}
		}
	} else {
		// Admin delete without reassign_to: events.location_id is RESTRICT (no ON DELETE
		// action), so a plain DELETE would hit a raw FK error. Return a clear 409 instead.
		var eventCount int
		db.QueryRow("SELECT COUNT(*) FROM events WHERE location_id=?", id).Scan(&eventCount)
		if eventCount > 0 {
			writeError(w, fmt.Sprintf("Cannot delete: location has %d event(s) assigned; use ?reassign_to=<id> to move them first", eventCount), http.StatusConflict)
			return
		}
	}

	var locationID int
	err := db.QueryRow("SELECT id FROM locations WHERE id = ?", id).Scan(&locationID)
	if !rowOr404(w, err, "Location not found") {
		return
	}

	mediaOwnerIDs := locationAndChildIDs(db, locationID)

	insertEntityTombstone("location", locationID)
	result, err := db.Exec("DELETE FROM locations WHERE id = ?", id)
	if err != nil {
		writeInternalError(w, err)
		return
	}

	rowsAffected, _ := result.RowsAffected()
	if rowsAffected == 0 {
		writeError(w, "Location not found", http.StatusNotFound)
		return
	}
	for _, oid := range mediaOwnerIDs {
		deleteOwnerMedia(db, ownerTypeLocation, oid)
		if err := deleteEntityChanges(db, entityLocation, oid); err != nil { // #2438
			logging.Errorf("deleteLocation %d: change log: %v", oid, err)
		}
	}

	w.WriteHeader(http.StatusNoContent)
}

// POST /api/v1/locations/{id}/assign-org — deprecated alias (#1380) of
// PUT /api/v1/locations/{id}/organizations/{org_id}; the body's
// organization_id becomes the path value.
var assignLocationOrg = deprecatedAlias("/api/v1/locations/{id}/organizations/{org_id}", func(w http.ResponseWriter, r *http.Request) {
	var req struct {
		OrganizationID int `json:"organization_id"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.OrganizationID == 0 {
		writeError(w, "organization_id is required", http.StatusBadRequest)
		return
	}
	r.SetPathValue("org_id", strconv.Itoa(req.OrganizationID))
	addLocationOrganization(w, r)
})

// POST /api/v1/locations/merge — merge two similar locations into one.
// keep_id survives; merge_id is deleted. Events and org links are migrated.
// user: must be member of an org that owns either location.
func mergeLocations(w http.ResponseWriter, r *http.Request) {
	callerID, requesterRole := callerFromRequest(r)
	if requesterRole != RoleAdmin && requesterRole != RoleUser {
		writeError(w, "Forbidden", http.StatusForbidden)
		return
	}

	var req struct {
		KeepID  int `json:"keep_id"`
		MergeID int `json:"merge_id"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.KeepID == 0 || req.MergeID == 0 {
		writeError(w, "keep_id and merge_id are required", http.StatusBadRequest)
		return
	}
	if req.KeepID == req.MergeID {
		writeError(w, "keep_id and merge_id must differ", http.StatusBadRequest)
		return
	}

	keep, err := getLocationByID(db, req.KeepID)
	if err != nil {
		writeError(w, "keep location not found", http.StatusNotFound)
		return
	}
	merge, err := getLocationByID(db, req.MergeID)
	if err != nil {
		writeError(w, "merge location not found", http.StatusNotFound)
		return
	}

	// Permission: user must be member of an org owning either location.
	if requesterRole == RoleUser {
		memberOfKeep := locationHasOrgMember(keep.ID, callerID)
		memberOfMerge := locationHasOrgMember(merge.ID, callerID)
		if !memberOfKeep && !memberOfMerge {
			writeError(w, "Forbidden: not a member of either location's organization", http.StatusForbidden)
			return
		}
	}

	// Similarity gate: at least one condition must hold.
	similar := false
	if keep.Latitude != nil && keep.Longitude != nil && merge.Latitude != nil && merge.Longitude != nil {
		if haversineKm(*keep.Latitude, *keep.Longitude, *merge.Latitude, *merge.Longitude) < 0.1 {
			similar = true
		}
	}
	if keep.Latitude == nil || keep.Longitude == nil || merge.Latitude == nil || merge.Longitude == nil {
		similar = true
	}
	if !similar {
		keepBase := streetBase(keep.Address)
		mergeBase := streetBase(merge.Address)
		if keepBase != "" && keepBase == mergeBase {
			similar = true
		}
	}
	if !similar {
		kn := strings.ToLower(keep.Location)
		mn := strings.ToLower(merge.Location)
		if strings.Contains(kn, mn) || strings.Contains(mn, kn) {
			similar = true
		}
	}
	if !similar {
		writeError(w, "Locations are not similar enough to merge", http.StatusUnprocessableEntity)
		return
	}

	tx, err := db.Begin()
	if err != nil {
		writeInternalError(w, err)
		return
	}
	defer tx.Rollback()
	if err := mergeLocationInto(tx, keep, merge, personActor(tx, callerID)); err != nil {
		writeInternalError(w, err)
		return
	}
	if err := tx.Commit(); err != nil {
		writeInternalError(w, err)
		return
	}
	syncLocationEventsGeohash(db, keep.ID) // #2187: events (and rooms) moved here

	result := keep
	writeJSON(w, result)
}

// GET /api/v1/locations/{id}/children — list a location's child locations
// (rooms), with address/coordinates inherited from this location.
func getLocationChildren(w http.ResponseWriter, r *http.Request) {
	locID, ok := requireIntPathValue(w, r, "id", "invalid id")
	if !ok {
		return
	}
	parent, err := getLocationByID(db, locID)
	if !rowOr404(w, err, "Location not found") {
		return
	}

	children := []Location{}
	childRows, err := db.Query(`SELECT `+locationCols+`
		FROM locations l LEFT JOIN location_organizations lo ON l.id=lo.location_id
		WHERE l.parent_id=? GROUP BY l.id ORDER BY l.id`, locID)
	if err == nil {
		for childRows.Next() {
			var child Location
			if scanLocation(childRows, &child) == nil {
				inheritLocationFields(&child, &parent)
				children = append(children, child)
			}
		}
		if err := childRows.Err(); err != nil {
			writeInternalError(w, err)
			return
		}
		childRows.Close()
	}

	writeJSON(w, hidePeople(w, r, children...))
}

// POST /api/v1/locations/{id}/children — create a child location (room)
// under this location. Only name/floor_condition/no_street_shoes/attributes
// are accepted — address/coordinates are always inherited from the parent
// (#687), never copied, so building corrections stay in sync.
// Requires admin or membership in one of the location's organizations.
func createLocationChild(w http.ResponseWriter, r *http.Request) {
	callerID, requesterRole := callerFromRequest(r)
	id := r.PathValue("id")
	if !checkLocationWriteAccess(w, callerID, requesterRole, id) {
		return
	}
	var req struct {
		Name           string          `json:"name"`
		FloorCondition string          `json:"floor_condition,omitempty" enum:"parquet,stone,tiles,grass,sand,pavement,carpet"`
		NoStreetShoes  bool            `json:"no_street_shoes,omitempty"`
		Attributes     map[string]bool `json:"attributes,omitempty"`
		Capacity       *int            `json:"capacity,omitempty"`
		SizeSqm        *int            `json:"size_sqm,omitempty"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	name := decodeHTMLEntities(strings.TrimSpace(req.Name))
	if name == "" {
		writeFieldError(w, "name", fieldRequired, "name is required", http.StatusBadRequest)
		return
	}
	if !validFloorCondition(req.FloorCondition) {
		writeError(w, "invalid floor_condition value", http.StatusBadRequest)
		return
	}
	locID, _ := strconv.Atoi(id)
	parentOfParent, err := locationParentID(db, locID)
	if err != nil {
		writeError(w, "Location not found", http.StatusNotFound)
		return
	}
	if parentOfParent.Valid {
		writeError(w, "cannot add a child under a location that is itself a child", http.StatusBadRequest)
		return
	}
	now := time.Now().Unix()
	actor := personActor(db, callerID)
	updatedBy := actor.Name
	var childID int64
	if err := inTx(func(tx *sql.Tx) error {
		result, err := tx.Exec(
			"INSERT INTO locations (location, floor_condition, no_street_shoes, attributes, parent_id, capacity, size_sqm, updated_at, updated_by, updated_by_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
			name, req.FloorCondition, req.NoStreetShoes, attrsJSON(req.Attributes), locID, req.Capacity, req.SizeSqm, now, updatedBy, actor.idArg(),
		)
		if err != nil {
			return err
		}
		childID, _ = result.LastInsertId()
		return recordEntityCreated(tx, entityLocation, int(childID), actor)
	}); err != nil {
		writeInternalError(w, err)
		return
	}
	child := Location{ID: int(childID), Location: name, FloorCondition: req.FloorCondition, NoStreetShoes: req.NoStreetShoes, Attributes: req.Attributes, ParentID: &locID, Capacity: req.Capacity, SizeSqm: req.SizeSqm, UpdatedAt: now, UpdatedBy: updatedBy}
	writeJSONStatus(w, http.StatusCreated, child)
}

// GET /api/v1/locations/event-counts — returns a map of location_id → future event count.
func locationEventCounts(w http.ResponseWriter, r *http.Request) {
	rows, err := db.Query(`SELECT location_id, COUNT(*) FROM events WHERE location_id IS NOT NULL AND end_time >= ? GROUP BY location_id`, time.Now().Unix())
	if err != nil {
		writeInternalError(w, err)
		return
	}
	defer rows.Close()
	counts := map[int]int{}
	for rows.Next() {
		var id, n int
		if err := rows.Scan(&id, &n); err == nil {
			counts[id] = n
		}
	}
	if err := rows.Err(); err != nil {
		writeInternalError(w, err)
		return
	}
	writeJSON(w, counts)
}

// CityInfo represents a town that has at least one geo-tagged venue with
// upcoming events, for use in the /cities directory and /city/{slug} hub pages.
type CityInfo struct {
	Town           string   `json:"town"`
	Slug           string   `json:"slug"`
	LocationCount  int      `json:"location_count"`
	EventCount     int      `json:"event_count"` // future published events
	Latitude       *float64 `json:"latitude,omitempty"`
	Longitude      *float64 `json:"longitude,omitempty"`
	NextEventID    int      `json:"next_event_id,omitempty"`
	NextEventTitle string   `json:"next_event_title,omitempty"`
	NextEventStart string   `json:"next_event_start,omitempty"` // RFC3339
	// OrgCount is the number of organisations with a geo-tagged location in
	// the town (#1588). SingleOrgID is set only when there is exactly one; it
	// is legacy, derivable from OrgIDs (#1915), and kept for API clients.
	OrgCount    int  `json:"org_count"`
	SingleOrgID *int `json:"single_org_id,omitempty"`
	// OrgIDs lists those organisations (#1891), ascending, so the city page
	// can name them in its description and intro text. Omitted when the town
	// has none.
	OrgIDs []int `json:"org_ids,omitempty"`
}

// townSlug converts a city name to a URL-safe slug, shared with the web
// frontend so /city/{slug} routes always match (strutil.TownSlug, #1035).
func townSlug(town string) string {
	return strutil.TownSlug(town)
}

// GET /api/v1/locations/cities — lists all towns that have at least one
// geo-tagged location and at least one published future event. Results include
// location_count and event_count per town. Used by /cities directory and
// sitemap (active towns only — no thin pages advertised).
//
// ?include_inactive=true drops the "at least one future event" requirement,
// returning every town with a geo-tagged location regardless of event_count
// (#1506) — used to resolve /city/{slug} for towns whose only events are in
// the past, so the hub page can still show them (past events + nearby hint)
// instead of 404ing.
func getCities(w http.ResponseWriter, r *http.Request) {
	includeInactive := r.URL.Query().Get("include_inactive") == "true"
	now := time.Now().Unix()
	query := `
		SELECT l.town,
		       COUNT(DISTINCT l.id) AS location_count,
		       COUNT(DISTINCT e.id) AS event_count,
		       AVG(l.latitude) AS lat,
		       AVG(l.longitude) AS lng
		FROM locations l
		LEFT JOIN events e ON e.location_id = l.id
		    AND e.is_published = 1
		    AND e.end_time >= ?
		WHERE l.town IS NOT NULL AND l.town != ''
		  AND l.latitude IS NOT NULL AND l.longitude IS NOT NULL
		GROUP BY l.town`
	if !includeInactive {
		query += `
		HAVING event_count > 0`
	}
	query += `
		ORDER BY l.town`
	rows, err := db.Query(query, now)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	defer rows.Close()

	cityByTown := make(map[string]*CityInfo)
	var cities []CityInfo
	for rows.Next() {
		var c CityInfo
		if err := rows.Scan(&c.Town, &c.LocationCount, &c.EventCount, &c.Latitude, &c.Longitude); err != nil {
			writeInternalError(w, err)
			return
		}
		c.Slug = townSlug(c.Town)
		cities = append(cities, c)
	}
	if err := rows.Err(); err != nil {
		writeInternalError(w, err)
		return
	}
	for i := range cities {
		cityByTown[cities[i].Town] = &cities[i]
	}

	// Organisations with a geo-tagged location in each town (#1588): the count
	// feeds the city page description, and a single organisation gives the city
	// page its banner. A separate query keeps the lat/lng averages above from
	// being weighted by the number of organisations.
	if len(cities) > 0 {
		orgRows, err := db.Query(`
			SELECT l.town, COUNT(DISTINCT lo.organization_id), MIN(lo.organization_id),
			       GROUP_CONCAT(DISTINCT lo.organization_id)
			FROM locations l
			JOIN location_organizations lo ON lo.location_id = l.id
			WHERE l.town IS NOT NULL AND l.town != ''
			  AND l.latitude IS NOT NULL AND l.longitude IS NOT NULL
			GROUP BY l.town`)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		defer orgRows.Close()
		for orgRows.Next() {
			var town, idList string
			var n, only int
			if err := orgRows.Scan(&town, &n, &only, &idList); err != nil {
				writeInternalError(w, err)
				return
			}
			if c, ok := cityByTown[town]; ok {
				c.OrgCount = n
				c.OrgIDs = parseCSVIDs(idList)
				if n == 1 {
					id := only
					c.SingleOrgID = &id
				}
			}
		}
		if err := orgRows.Err(); err != nil {
			writeInternalError(w, err)
			return
		}
	}

	// Soonest upcoming published event per town, one extra query rather than
	// a per-city correlated subquery (#981 — /cities city tiles show "next
	// event"). ROW_NUMBER partitions by town, ordered by start_time.
	// Enrichment only: on failure the cities go out without next-event data,
	// but the failure is logged (#1918).
	if len(cities) > 0 {
		if err := fillCityNextEvents(db, cityByTown, now); err != nil {
			logging.Errorf("getCities next-event query: %v", err)
		}
	}

	if cities == nil {
		cities = []CityInfo{}
	}
	writeJSON(w, cities)
}

// fillCityNextEvents sets each city's soonest not-yet-ended published event.
// It returns a query or iteration error; a row that fails to scan is logged
// and skipped, so one bad row doesn't cost the other cities their tile.
func fillCityNextEvents(q querier, cityByTown map[string]*CityInfo, now int64) error {
	rows, err := q.Query(`
		SELECT town, id, title, start_time FROM (
			SELECT l.town AS town, e.id AS id, e.title AS title, e.start_time AS start_time,
			       ROW_NUMBER() OVER (PARTITION BY l.town ORDER BY e.start_time) AS rn
			FROM events e
			JOIN locations l ON e.location_id = l.id
			WHERE e.is_published = 1 AND e.end_time >= ?
			  AND l.town IS NOT NULL AND l.town != ''
		) WHERE rn = 1
	`, now)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var town, title string
		var id int
		var startTime int64
		if err := rows.Scan(&town, &id, &title, &startTime); err != nil {
			logging.Errorf("getCities next-event scan: %v", err)
			continue
		}
		if c, ok := cityByTown[town]; ok {
			c.NextEventID = id
			c.NextEventTitle = title
			c.NextEventStart = epochToLocal(startTime)
		}
	}
	return rows.Err()
}

// parseCSVIDs turns a GROUP_CONCAT of integer IDs ("3,1,7") into a sorted
// slice. Malformed entries are skipped. Its one caller scans the GROUP_CONCAT
// into a plain string, which is safe only because the inner JOIN on
// location_organizations guarantees at least one row per group, so the value
// is never NULL; a LEFT JOIN there would need sql.NullString (#1915).
func parseCSVIDs(s string) []int {
	var ids []int
	for _, part := range strings.Split(s, ",") {
		if id, err := strconv.Atoi(strings.TrimSpace(part)); err == nil {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// mergeAttributes applies a merge-patch attributes object (#2103) to
// the stored map: true/false set a key, nil (JSON null) deletes it. The
// stored map is copied, never modified in place.
func mergeAttributes(stored map[string]bool, patch map[string]*bool) map[string]bool {
	out := make(map[string]bool, len(stored)+len(patch))
	for k, v := range stored {
		out[k] = v
	}
	for k, v := range patch {
		if v == nil {
			delete(out, k)
		} else {
			out[k] = *v
		}
	}
	return out
}

// mergeLocationInto folds merge into keep inside tx (#2204: shared by
// POST /api/v1/locations/merge and the suggestion venue check): fills keep's
// empty fields, moves events, org links, aliases and media, leaves a redirect
// for the old URL and deletes merge. The caller checks permission and
// similarity, commits, and re-syncs the geohash of keep's events.
// #2438: keep gets one change-log row (the merge and the fields it filled)
// and the merged location's history.
func mergeLocationInto(tx *sql.Tx, keep, merge Location, a changeActor) error {
	before, err := snapshotEntity(tx, entityLocation, keep.ID)
	if err != nil {
		return err
	}
	if err := mergeLocationSteps(tx, keep, merge); err != nil {
		return err
	}
	after, err := snapshotEntity(tx, entityLocation, keep.ID)
	if err != nil {
		return err
	}
	changes := append([]fieldChange{{Field: "merged", New: fmt.Sprintf("%s (#%d)", merge.Location, merge.ID)}}, diffSnapshots(before, after)...)
	if err := recordEntityChanges(tx, entityLocation, keep.ID, a, changes); err != nil {
		return err
	}
	return moveEntityChanges(tx, entityLocation, merge.ID, keep.ID)
}

func mergeLocationSteps(tx *sql.Tx, keep, merge Location) error {
	steps := []struct {
		when bool
		sql  string
		args []any
	}{
		// Fill missing fields on keep from merge.
		{keep.Address == "" && merge.Address != "", "UPDATE locations SET address=? WHERE id=?", []any{merge.Address, keep.ID}},
		{keep.Zipcode == "" && merge.Zipcode != "", "UPDATE locations SET zipcode=? WHERE id=?", []any{merge.Zipcode, keep.ID}},
		{keep.Town == "" && merge.Town != "", "UPDATE locations SET town=? WHERE id=?", []any{merge.Town, keep.ID}},
		{keep.AccessibilityNote == "" && merge.AccessibilityNote != "", "UPDATE locations SET accessibility_note=? WHERE id=?", []any{merge.AccessibilityNote, keep.ID}},
		{keep.Country == "" && merge.Country != "", "UPDATE locations SET country=? WHERE id=?", []any{merge.Country, keep.ID}},
		{keep.Latitude == nil && merge.Latitude != nil, "UPDATE locations SET latitude=?, longitude=? WHERE id=?", []any{merge.Latitude, merge.Longitude, keep.ID}},
		{keep.Internetsite == "" && merge.Internetsite != "", "UPDATE locations SET internetsite=? WHERE id=?", []any{merge.Internetsite, keep.ID}},
		// Move the events; copy org links and aliases, whose old rows go with
		// the merged location (ON DELETE CASCADE).
		{true, "UPDATE events SET location_id=? WHERE location_id=?", []any{keep.ID, merge.ID}},
		{true, "INSERT OR IGNORE INTO location_organizations (location_id, organization_id) SELECT ?, organization_id FROM location_organizations WHERE location_id=?", []any{keep.ID, merge.ID}},
		{true, "INSERT OR IGNORE INTO location_aliases (location_id, alias) SELECT ?, alias FROM location_aliases WHERE location_id=?", []any{keep.ID, merge.ID}},
	}
	for _, st := range steps {
		if !st.when {
			continue
		}
		if _, err := tx.Exec(st.sql, st.args...); err != nil {
			return err // a later step deletes merge: nothing may be lost before
		}
	}

	// Fold the merged location's media links into the survivor, then delete it.
	if err := mergeOwnerMedia(tx, ownerTypeLocation, keep.ID, merge.ID); err != nil {
		return err
	}
	// Keep the old public location URL useful after this hard delete. The
	// forwarding record is transactional with the merge, so it can never point
	// at a survivor that failed to receive the merged data (#1433).
	if _, err := tx.Exec(`INSERT INTO entity_redirects(entity,old_id,new_id,created_at)
		VALUES('location',?,?,unixepoch())
		ON CONFLICT(entity,old_id) DO UPDATE SET new_id=excluded.new_id, created_at=excluded.created_at`, merge.ID, keep.ID); err != nil {
		return err
	}
	_, err := tx.Exec("DELETE FROM locations WHERE id=?", merge.ID)
	return err
}
