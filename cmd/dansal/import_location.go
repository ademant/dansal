package main

import (
	"database/sql"
	"errors"
	"strings"
	"unicode"

	"github.com/ademant/dansal/internal/logging"
)

// ensureLocation returns the id of an existing location matching loc.Location,
// or inserts a new one. Returns 0 with no error when loc.Location is empty.
func ensureLocation(q querier, loc EventLocationRequest) (int64, error) {
	id, _, err := ensureLocationCreated(q, loc)
	return id, err
}

// ensureLocationCreated is ensureLocation that also reports whether the row
// was inserted by this call (#2204: a suggestion remembers the venue it
// created, for the approval form).
func ensureLocationCreated(q querier, loc EventLocationRequest) (int64, bool, error) {
	if loc.Location == "" {
		return 0, false, nil
	}
	// #1405: decode HTML entities a producer may have mistakenly baked into
	// plain-text fields (e.g. a WordPress get_the_title()-style filter run
	// on a venue name before it reached the feed/API).
	loc.Location = decodeHTMLEntities(loc.Location)
	loc.ShortName = decodeHTMLEntities(loc.ShortName)
	loc.Address = decodeHTMLEntities(loc.Address)
	loc.Town = decodeHTMLEntities(loc.Town)
	id, matchedByOSM, err := findLocationID(q, loc)

	if !matchedByOSM && errors.Is(err, sql.ErrNoRows) && loc.matchOnly {
		return 0, false, nil // #2003: a description hint never creates a venue
	}
	if matchedByOSM || err == nil {
		// #2438: the feed's corrections are logged as "system".
		err := trackEntityChange(q, entityLocation, int(id), systemActor, func() error {
			ensureLocationBackfill(q, id, matchedByOSM, loc)
			return nil
		})
		return id, false, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, false, err
	}
	return insertImportedLocation(q, loc)
}

// ensureLocationBackfill is ensureLocation's update of a matched row.
func ensureLocationBackfill(q querier, id int64, matchedByOSM bool, loc EventLocationRequest) {
	{
		// Update coordinates whenever the feed supplies them — not only when
		// the DB has NULL. This lets corrected geodata flow in from the source.
		if loc.Latitude != nil || loc.Longitude != nil {
			// #2187: only on a real change, then re-sync the events' geohash.
			if res, err := q.Exec("UPDATE locations SET latitude=?, longitude=? WHERE id=? AND (latitude IS NOT ? OR longitude IS NOT ?)",
				loc.Latitude, loc.Longitude, id, loc.Latitude, loc.Longitude); err == nil {
				if n, _ := res.RowsAffected(); n > 0 {
					syncLocationEventsGeohash(q, int(id))
				}
			}
		}
		// For text fields keep the backfill-only policy to preserve manual edits.
		if loc.ShortName != "" || loc.Address != "" || loc.Town != "" || loc.Zipcode != "" || loc.Country != "" || loc.CountryCode != "" || loc.Region != "" {
			q.Exec(`UPDATE locations SET
				short_name   = COALESCE(NULLIF(short_name,''),   ?),
				address      = COALESCE(NULLIF(address,''),      ?),
				town         = COALESCE(NULLIF(town,''),         ?),
				zipcode      = COALESCE(NULLIF(zipcode,''),      ?),
				country      = COALESCE(NULLIF(country,''),      ?),
				country_code = COALESCE(NULLIF(country_code,''), ?),
				region       = COALESCE(NULLIF(region,''),       ?)
				WHERE id = ?`,
				loc.ShortName, loc.Address, loc.Town, loc.Zipcode, loc.Country, loc.CountryCode, loc.Region, id)
		}
		// Name-matched row: backfill OSM identity so future lookups hit tier 1.
		if !matchedByOSM && loc.OsmID != nil && loc.OsmType != "" {
			q.Exec("UPDATE locations SET osm_id=?, osm_type=? WHERE id=? AND osm_id IS NULL",
				*loc.OsmID, loc.OsmType, id)
		}
	}
}

// insertImportedLocation is ensureLocation's new venue.
func insertImportedLocation(q querier, loc EventLocationRequest) (int64, bool, error) {
	gh := ""
	if loc.Latitude != nil && loc.Longitude != nil {
		gh = geohashEncode(*loc.Latitude, *loc.Longitude, 7)
	}
	result, err := q.Exec(
		"INSERT INTO locations (location, short_name, address, zipcode, town, country, country_code, region, latitude, longitude, internetsite, osm_id, osm_type, geohash) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		// nullIfEmpty(gh): geo-less → NULL, not "" (#1087).
		loc.Location, loc.ShortName, loc.Address, loc.Zipcode, loc.Town, loc.Country, loc.CountryCode, loc.Region, loc.Latitude, loc.Longitude, loc.Eventsite, loc.OsmID, loc.OsmType, nullIfEmpty(gh),
	)
	if err != nil {
		return 0, false, err
	}
	newID, err := result.LastInsertId()
	if err != nil {
		return 0, false, err
	}
	return newID, true, recordEntityCreated(q, entityLocation, int(newID), systemActor)
}

// findLocationID is ensureLocation's read-only lookup: the existing
// location loc names, by OSM identity, exact name, "name - address" or an
// alias. err is sql.ErrNoRows when none matches. loc must already be
// entity-decoded.
func findLocationID(q querier, loc EventLocationRequest) (id int64, matchedByOSM bool, err error) {
	// Tier 1: OSM identity — most reliable, beats any name variation.
	if loc.OsmID != nil && loc.OsmType != "" {
		if q.QueryRow("SELECT id FROM locations WHERE osm_type=? AND osm_id=?", loc.OsmType, *loc.OsmID).Scan(&id) == nil {
			return id, true, nil
		}
	}
	// Tier 2/3: name-based lookups.
	err = q.QueryRow("SELECT id FROM locations WHERE location = ?", loc.Location).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) && loc.Address != "" {
		// Gancio's iCal export stores LOCATION as "name - address". When the
		// same data arrives via the JSON API (name and address separate), the
		// exact lookup above misses. Try the composite format as a fallback so
		// that JSON imports match locations originally created from the iCal feed.
		composite := loc.Location + " - " + loc.Address
		err = q.QueryRow("SELECT id FROM locations WHERE location = ?", composite).Scan(&id)
	}
	// Tier 4: alias lookup — feed may use a known alternate name for a venue.
	if errors.Is(err, sql.ErrNoRows) {
		err = q.QueryRow("SELECT location_id FROM location_aliases WHERE alias=? LIMIT 1", loc.Location).Scan(&id)
	}
	return id, false, err
}

// looksLikeZipCode returns true for purely numeric strings of 4–10 digits.
func looksLikeZipCode(s string) bool {
	if len(s) < 4 || len(s) > 10 {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// normalizeLocStr lowercases s and replaces non-alphanumeric runes with spaces.
func normalizeLocStr(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		} else {
			b.WriteRune(' ')
		}
	}
	return strings.TrimSpace(b.String())
}

func wordSet(s string) map[string]bool {
	m := make(map[string]bool)
	for w := range strings.FieldsSeq(s) {
		if w != "" {
			m[w] = true
		}
	}
	return m
}

// locationSimilar returns true when the Jaccard word-overlap of a and b is ≥ 0.5.
// Used to decide whether the feed's location string matches the template's location.
func locationSimilar(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	wa := wordSet(normalizeLocStr(a))
	wb := wordSet(normalizeLocStr(b))
	if len(wa) == 0 || len(wb) == 0 {
		return false
	}
	inter := 0
	for w := range wa {
		if wb[w] {
			inter++
		}
	}
	union := len(wa) + len(wb) - inter
	return float64(inter)/float64(union) >= 0.5
}

// resolveTemplateLocation returns the template's loc_id when the feed location
// string is similar enough (Jaccard ≥ 0.5), avoiding duplicate location records.
// Falls back to ensureLocation otherwise.
// The bool reports whether the venue was created by this call (#2238).
func resolveTemplateLocation(q querier, feedLoc EventLocationRequest, td *templateImportData) (int64, bool, error) {
	if td != nil && td.LocID != 0 && locationSimilar(feedLoc.Location, td.LocName) {
		return int64(td.LocID), false, nil
	}
	return ensureLocationCreated(q, feedLoc)
}

// nearbyVenue returns another top-level venue in the same geohash cell as
// locID (~150 m), or 0 (#2238).
func nearbyVenue(q querier, locID int64) int64 {
	var other int64
	q.QueryRow(`SELECT o.id FROM locations n JOIN locations o
		ON o.geohash = n.geohash AND o.id != n.id AND o.parent_id IS NULL
		WHERE n.id = ? AND n.geohash IS NOT NULL AND n.parent_id IS NULL
		ORDER BY o.id LIMIT 1`, locID).Scan(&other)
	return other
}

// flagImportedVenue: a feed import created venue locID next to an existing
// one (same geohash cell). Nothing is merged -- two venues can share a cell
// -- but the events get the venue check of #2204 (suggested_location_id), so
// the approval/edit form offers "use the existing venue" (#2238). A feed
// imports one event at a time, so the later events of a series find the
// venue by name (created = false): while the venue's check is still open
// (some event still carries the flag), they get it too.
func flagImportedVenue(q querier, locID int64, created bool, evs []Event) {
	if locID <= 0 {
		return
	}
	var other int64
	if created {
		other = nearbyVenue(q, locID)
	} else {
		var open int
		q.QueryRow("SELECT COUNT(*) FROM events WHERE suggested_location_id=? AND location_id=?", locID, locID).Scan(&open)
		if open > 0 {
			other = nearbyVenue(q, locID)
		}
	}
	if other == 0 {
		return
	}
	for _, ev := range evs {
		if ev.LocationID != nil && int64(*ev.LocationID) == locID {
			q.Exec("UPDATE events SET suggested_location_id=? WHERE id=? AND suggested_location_id IS NULL", locID, ev.ID)
			logging.Infof("import: event=%d new venue=%d next to existing venue=%d, flagged for the venue check", ev.ID, locID, other)
		}
	}
}

// locationRequestByID returns an EventLocationRequest populated from a stored location.
func locationRequestByID(id int) (EventLocationRequest, bool) {
	var loc EventLocationRequest
	err := db.QueryRow(
		`SELECT COALESCE(location,''), COALESCE(short_name,''), COALESCE(address,''), COALESCE(zipcode,''),
		 COALESCE(town,''), COALESCE(country,''), latitude, longitude
		 FROM locations WHERE id = ?`, id,
	).Scan(&loc.Location, &loc.ShortName, &loc.Address, &loc.Zipcode,
		&loc.Town, &loc.Country, &loc.Latitude, &loc.Longitude)
	if err != nil {
		return EventLocationRequest{}, false
	}
	return loc, true
}
