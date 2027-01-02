package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ademant/dansal/internal/httpcond"
	"github.com/ademant/dansal/internal/logging"
	"github.com/ademant/dansal/internal/sqlitedb"
)

// SELECT used by all event list / single-event queries.
// Dance names come from a subquery per event: a grouped table JOINed here would
// be built in full for every read, single events included (#2430).
const eventListSelect = `SELECT e.id, e.uid, e.title, e.description, e.start_time, e.end_time, e.has_ball, e.has_workshop, e.has_festival, e.is_cancelled, e.no_live_music, COALESCE((SELECT GROUP_CONCAT(et.tag, ',') FROM event_tags et WHERE et.event_id = e.id), ''), e.is_published, COALESCE(e.short_code,''), COALESCE(e.url,''), COALESCE(e.source,''), e.created_at, COALESCE(l.location,''), COALESCE(l.short_name,''), COALESCE(NULLIF(l.address,''), lp.address, ''), COALESCE(NULLIF(l.zipcode,''), lp.zipcode, ''), e.organization_id, COALESCE(json(e.pricing),''), e.location_id, COALESCE(NULLIF(l.town,''), lp.town, ''), COALESCE(NULLIF(l.country,''), lp.country, ''), COALESCE(NULLIF(l.country_code,''), lp.country_code, ''), COALESCE(NULLIF(l.region,''), lp.region, ''), COALESCE(l.latitude, lp.latitude), COALESCE(l.longitude, lp.longitude), COALESCE(e.workshop_difficulty,''), COALESCE(e.booking_url,''), COALESCE(e.availability,''), COALESCE(e.tickets_total,0), COALESCE(e.booking_enabled,0), COALESCE((SELECT GROUP_CONCAT(d.name, ',') FROM event_dances ed JOIN dances d ON d.id = ed.dance_id WHERE ed.event_id = e.id), ''), COALESCE(e.changed_at,0), COALESCE(e.changed_by,''), COALESCE(e.fetch_source_id,0), COALESCE(e.food,''), COALESCE(e.drink,''), COALESCE(l.attributes,'{}'), COALESCE(json(e.attributes),'{}'), COALESCE(NULLIF(e.contact_name,''), o.contact_name, ''), COALESCE(NULLIF(e.contact_email,''), o.contact_email, ''), COALESCE(NULLIF(l.parking,''), lp.parking, ''), COALESCE(l.floor_condition,''), COALESCE(e.floor_condition,''), e.created_by_id, l.osm_id, COALESCE(l.osm_type,''), COALESCE(NULLIF(l.geohash,''), lp.geohash, ''), e.series_id, e.needs_duplicate_review, e.duplicate_of_id, l.parent_id, e.previous_start_time, COALESCE(e.suggester_email,''), COALESCE(e.suggester_name,''), COALESCE(e.pending_edit_json,''), COALESCE(e.pending_edit_submitted_at,0), COALESCE(e.image_ai_generated,0), e.email_verified, COALESCE((SELECT image_ai_generated FROM event_series WHERE id = e.series_id), 0), COALESCE((SELECT cadence FROM event_series WHERE id = e.series_id), ''), COALESCE(json(e.timetable_tracks),''), COALESCE(json(e.timetable_room_order),''), COALESCE(e.reservation_requested,0), COALESCE((SELECT attribution FROM fetch_sources WHERE id = e.fetch_source_id), ''), COALESCE((SELECT licence FROM fetch_sources WHERE id = e.fetch_source_id), ''), COALESCE((SELECT terms_url FROM fetch_sources WHERE id = e.fetch_source_id), ''), COALESCE((SELECT COALESCE(fs.url,'')||char(31)||COALESCE(so.name,'')||char(31)||COALESCE(so.website,'')||char(31)||COALESCE(fs.last_fetched_at,0) FROM fetch_sources fs LEFT JOIN organizations so ON so.id = fs.organization_id WHERE fs.id = e.fetch_source_id), ''), COALESCE((SELECT CAST(SUM(CASE WHEN type IN ('ride_offer','ride_request') THEN 1 ELSE 0 END) AS TEXT)||','||CAST(SUM(CASE WHEN type IN ('sleep_offer','sleep_request') THEN 1 ELSE 0 END) AS TEXT)||','||CAST(SUM(CASE WHEN type IN ('ticket_offer','ticket_request') THEN 1 ELSE 0 END) AS TEXT)||','||CAST(SUM(CASE WHEN type IN ('lost_item','found_item') THEN 1 ELSE 0 END) AS TEXT) FROM contact_posts WHERE event_id=e.id AND email_verified=1 AND expires_at>strftime('%s','now')),'0,0,0,0'), COALESCE((SELECT MAX(CAST(strftime('%s',created_at) AS INTEGER)) FROM contact_posts WHERE event_id=e.id AND email_verified=1 AND expires_at>strftime('%s','now')),0), COALESCE(l.accessibility_note,''), COALESCE(e.attendance_mode,'offline'), COALESCE(e.online_url,''), COALESCE(e.import_rejected,0), COALESCE(e.source_missing_handled,0), COALESCE((SELECT url FROM event_remote_images ri WHERE ri.event_id = e.id AND ri.status = 'approved' ORDER BY ri.updated_at DESC LIMIT 1), ''), COALESCE((SELECT alt FROM event_remote_images ri WHERE ri.event_id = e.id AND ri.status = 'approved' ORDER BY ri.updated_at DESC LIMIT 1), ''), COALESCE((SELECT note_id FROM event_remote_images ri WHERE ri.event_id = e.id AND ri.status = 'approved' ORDER BY ri.updated_at DESC LIMIT 1), ''), ` + venueUncheckedSQL + `, e.suggestion_group_id FROM events e LEFT JOIN locations l ON e.location_id = l.id LEFT JOIN locations lp ON l.parent_id = lp.id LEFT JOIN organizations o ON e.organization_id = o.id`

// scanner is satisfied by both *sql.Row and *sql.Rows.
type scanner interface {
	Scan(dest ...any) error
}

// queryEvents runs an eventListSelect query and returns its events with room
// locations resolved (#2295). The buildings are looked up in one query after
// rows is closed, never while it still holds its connection.
func queryEvents(q querier, query string, args ...any) ([]Event, error) {
	return queryEventsContext(context.Background(), q, query, args...)
}

// queryEventsContext is queryEvents that stops with ctx (#2420): a list
// read for a request ends when the client goes away.
func queryEventsContext(ctx context.Context, q querier, query string, args ...any) ([]Event, error) {
	events, err := sqlitedb.QueryAll(ctx, q, func(rows *sql.Rows) (Event, error) { return scanEventRow(rows) }, query, args...)
	if err != nil {
		return nil, err
	}
	resolveEventLocations(q, events)
	return events, nil
}

// scanOneEvent is scanEventRow for a single row: Scan has released the
// connection, so the building can be looked up right away.
func scanOneEvent(q querier, row *sql.Row) (Event, error) {
	e, err := scanEventRow(row)
	if err != nil {
		return e, err
	}
	resolveEventLocations(q, []Event{e})
	return e, nil
}

// resolveEventLocations gives every event in a room its building's address,
// coordinates, parking and name (#687), with one query for all buildings.
// Must not run while a rows of the same pool is open (#2295).
func resolveEventLocations(q querier, events []Event) {
	var ids []any
	seen := map[int]bool{}
	for _, e := range events {
		if e.Location != nil && e.Location.ParentID != nil && !seen[*e.Location.ParentID] {
			seen[*e.Location.ParentID] = true
			ids = append(ids, *e.Location.ParentID)
		}
	}
	if len(ids) == 0 {
		return
	}
	rows, err := q.Query(`SELECT `+locationCols+`
		FROM locations l LEFT JOIN location_organizations lo ON l.id=lo.location_id
		WHERE l.id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")+`) GROUP BY l.id`, ids...)
	if err != nil {
		return
	}
	parents := map[int]Location{}
	for rows.Next() {
		var p Location
		if scanLocation(rows, &p) == nil {
			parents[p.ID] = p
		}
	}
	if err := rows.Err(); err != nil {
		logging.Errorf("resolveEventLocations: %v", err)
	}
	rows.Close()
	for _, e := range events {
		loc := e.Location
		if loc == nil || loc.ParentID == nil {
			continue
		}
		if p, ok := parents[*loc.ParentID]; ok {
			adoptParent(loc, &p)
			setEventGeohash(loc)
		}
	}
}

func scanEventRow(s scanner) (Event, error) {
	var event Event
	var loc Location
	var noLiveMusicInt int
	var hasBallInt, hasWorkshopInt, hasFestivalInt, isCancelledInt, isPublishedInt, bookingEnabledInt, imageAIGeneratedInt, emailVerifiedInt, seriesImageAIGeneratedInt, reservationRequestedInt int
	var locAttrsJSON, evtAttrsJSON string
	var startEpoch, endEpoch, changedAtEpoch int64
	var orgID, locID sql.NullInt64
	var uid sql.NullString
	var danceNamesCSV string
	var locLat, locLng sql.NullFloat64
	var createdByID, seriesID, duplicateOfID, locParentID, previousStartTime sql.NullInt64
	var needsDuplicateReviewInt int
	var pendingEditSubmittedEpoch int64
	var boardCountsStr, sourceCreditRaw string
	var boardLatestAt int64
	var venueUncheckedInt int
	var suggestionGroupID sql.NullInt64
	if err := s.Scan(&event.ID, &uid, &event.Title, &event.Description, &startEpoch, &endEpoch,
		&hasBallInt, &hasWorkshopInt, &hasFestivalInt, &isCancelledInt, &noLiveMusicInt, &event.TagsJSON, &isPublishedInt,
		&event.ShortCode, &event.URL, &event.Source, &event.CreatedAt, &loc.Location,
		&loc.ShortName, &loc.Address, &loc.Zipcode, &orgID,
		&event.PricingJSON, &locID, &loc.Town, &loc.Country, &loc.CountryCode, &loc.Region,
		&locLat, &locLng, &event.WorkshopDifficulty, &event.BookingURL,
		&event.Availability, &event.TicketsTotal, &bookingEnabledInt, &danceNamesCSV,
		&changedAtEpoch, &event.ChangedBy, &event.FetchSourceID, &event.Food, &event.Drink,
		&locAttrsJSON, &evtAttrsJSON,
		&event.ContactName, &event.ContactEmail,
		&loc.Parking, &loc.FloorCondition, &event.FloorCondition,
		&createdByID, &loc.OsmID, &loc.OsmType, &loc.Geohash, &seriesID,
		&needsDuplicateReviewInt, &duplicateOfID, &locParentID, &previousStartTime,
		&event.SuggesterEmail, &event.SuggesterName, &event.PendingEditJSON, &pendingEditSubmittedEpoch,
		&imageAIGeneratedInt, &emailVerifiedInt, &seriesImageAIGeneratedInt, &event.SeriesCadence, &event.TimetableTracksJSON, &event.TimetableRoomOrderJSON, &reservationRequestedInt,
		&event.SourceAttribution, &event.SourceLicence, &event.SourceTermsURL, &sourceCreditRaw,
		&boardCountsStr, &boardLatestAt, &loc.AccessibilityNote,
		&event.AttendanceMode, &event.OnlineURL, &event.ImportRejected, &event.SourceMissing, &event.RemoteImageURL, &event.RemoteImageAlt, &event.RemoteImageSource, &venueUncheckedInt, &suggestionGroupID); err != nil {
		return Event{}, err
	}
	if previousStartTime.Valid {
		event.PreviousStartTime = epochToLocal(previousStartTime.Int64)
	}
	applySourceCredit(&event, sourceCreditRaw)
	if pendingEditSubmittedEpoch > 0 {
		event.PendingEditSubmittedAt = epochToLocal(pendingEditSubmittedEpoch)
	}
	event.NeedsDuplicateReview = needsDuplicateReviewInt == 1
	event.VenueUnchecked = venueUncheckedInt == 1 && isPublishedInt == 0
	if duplicateOfID.Valid {
		v := int(duplicateOfID.Int64)
		event.DuplicateOfID = &v
	}
	if suggestionGroupID.Valid {
		v := int(suggestionGroupID.Int64)
		event.SuggestionGroupID = &v
	}
	if seriesID.Valid {
		v := int(seriesID.Int64)
		event.SeriesID = &v
	}
	if createdByID.Valid {
		v := int(createdByID.Int64)
		event.CreatedByID = &v
	}
	event.ChangedAtEpoch = changedAtEpoch
	if changedAtEpoch > 0 {
		event.ChangedAt = epochToLocal(changedAtEpoch)
	}
	if uid.Valid {
		event.UID = uid.String
	}
	event.StartTime = epochToLocal(startEpoch)
	event.EndTime = epochToLocal(endEpoch)
	event.HasBall = hasBallInt == 1
	event.HasWorkshop = hasWorkshopInt == 1
	event.HasFestival = hasFestivalInt == 1
	event.IsCancelled = isCancelledInt == 1
	event.NoLiveMusic = noLiveMusicInt == 1
	event.IsPublished = isPublishedInt == 1
	event.BookingEnabled = bookingEnabledInt == 1
	event.ImageAIGenerated = imageAIGeneratedInt == 1
	event.EmailVerified = emailVerifiedInt == 1
	event.SeriesImageAIGenerated = seriesImageAIGeneratedInt == 1
	event.ReservationRequested = reservationRequestedInt == 1
	if boardCountsStr != "0,0,0,0" && boardCountsStr != "" {
		event.BoardCounts = boardCountsStr
	}
	event.BoardLatestAt = boardLatestAt
	if evtAttrsJSON != "" && evtAttrsJSON != "{}" {
		json.Unmarshal([]byte(evtAttrsJSON), &event.Attributes)
	}
	event.ImageURL = eventImageURL(event.ID)
	if event.SeriesID != nil {
		event.SeriesImageURL = seriesImageURL(*event.SeriesID)
	}
	if orgID.Valid {
		v := int(orgID.Int64)
		event.OrganizationID = &v
	}
	if locID.Valid {
		id := int(locID.Int64)
		event.LocationID = &id
		loc.ID = id
		if locParentID.Valid {
			v := int(locParentID.Int64)
			loc.ParentID = &v
		}
		if locLat.Valid {
			v := locLat.Float64
			loc.Latitude = &v
		}
		if locLng.Valid {
			v := locLng.Float64
			loc.Longitude = &v
		}
		if locAttrsJSON != "" && locAttrsJSON != "{}" {
			json.Unmarshal([]byte(locAttrsJSON), &loc.Attributes)
		}
		// A room (loc.ParentID set) inherits address/coordinates from its
		// building at read time (#687), but not here: scanEventRow may run
		// inside an open rows loop, and a second query there needs a second
		// pooled connection — parallel list requests deadlocked the pool
		// (#2295). Callers resolve afterwards: queryEvents / scanOneEvent.
		setEventGeohash(&loc)
		event.Location = &loc
	}
	if event.TagsJSON != "" {
		event.Tags = strings.Split(event.TagsJSON, ",")
	}
	if event.PricingJSON != "" {
		var p Pricing
		if json.Unmarshal([]byte(event.PricingJSON), &p) == nil {
			event.Pricing = &p
		}
	}
	if event.TimetableTracksJSON != "" {
		json.Unmarshal([]byte(event.TimetableTracksJSON), &event.TimetableTracks)
	}
	// #1174: no custom tracks set on this event — expose the default palette
	// so every consumer (admin editor, future export) always sees an
	// effective list, without needing to know about the fallback itself.
	if len(event.TimetableTracks) == 0 {
		event.TimetableTracks = defaultTimetableTracks
	}
	if event.TimetableRoomOrderJSON != "" {
		json.Unmarshal([]byte(event.TimetableRoomOrderJSON), &event.TimetableRoomOrder)
	}
	if danceNamesCSV != "" {
		event.DanceNames = strings.Split(danceNamesCSV, ",")
	}
	return event, nil
}

// getEventByID loads a single event by primary key using the shared eventListSelect query.
func getEventByID(q querier, id int) (Event, error) {
	return scanOneEvent(q, q.QueryRow(eventListSelect+" WHERE e.id = ?", id))
}

func haversineKm(lat1, lon1, lat2, lon2 float64) float64 {
	const R = 6371.0
	dLat := (lat2 - lat1) * math.Pi / 180
	dLon := (lon2 - lon1) * math.Pi / 180
	a := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(lat1*math.Pi/180)*math.Cos(lat2*math.Pi/180)*
			math.Sin(dLon/2)*math.Sin(dLon/2)
	return R * 2 * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))
}

// parseCountryCodes splits a comma-separated country param and validates each code.
// parseIDList reads positive-looking integers from repeated and/or
// comma-separated query values and keeps at most max of them. Parts that are
// not integers are skipped.
func parseIDList(raw []string, max int) []int {
	ids := make([]int, 0, len(raw))
	for _, v := range raw {
		for _, p := range strings.Split(v, ",") {
			if n, err := strconv.Atoi(strings.TrimSpace(p)); err == nil {
				ids = append(ids, n)
				if len(ids) == max {
					return ids
				}
			}
		}
	}
	return ids
}

// maxOrgIDFilter bounds how many organization_id values a single GET
// /api/v1/events call accepts (#1365), protecting the query budget the same
// way wp-dansal's own MAX_ORG_FILTER already bounds its shortcode input.
const maxOrgIDFilter = 10

func parseCountryCodes(param string) ([]string, error) {
	if param == "" {
		return nil, nil
	}
	parts := strings.Split(param, ",")
	codes := make([]string, 0, len(parts))
	for _, p := range parts {
		code := strings.TrimSpace(p)
		if !validCountryCode(code) || code == "" {
			return nil, fmt.Errorf("invalid country_code %q: must be 2 uppercase letters (e.g. 'DE')", code)
		}
		codes = append(codes, code)
	}
	return codes, nil
}

// applyEventFilters appends shared WHERE clauses from query parameters.
// #2175: a room (a location with parent_id) usually has no coordinates,
// country or town of its own and inherits the building's at read time
// (eventListSelect). Filters must compare the same inherited values, so every
// query using these expressions joins the parent as lp (eventLocationJoins).
const (
	evLatSQL     = "COALESCE(l.latitude, lp.latitude)"
	evLonSQL     = "COALESCE(l.longitude, lp.longitude)"
	evCountrySQL = "COALESCE(NULLIF(l.country_code,''), lp.country_code)"
	evTownSQL    = "COALESCE(NULLIF(l.town,''), lp.town)"
	evRegionSQL  = "COALESCE(NULLIF(l.region,''), lp.region)"

	eventLocationJoins = "LEFT JOIN locations l ON e.location_id = l.id LEFT JOIN locations lp ON l.parent_id = lp.id"
)

// applyEventFilters appends the list filters of the query string to query.
// The query must join the event's location as l and its parent as lp
// (eventLocationJoins), as eventListSelect does.
func applyEventFilters(r *http.Request, query *string, args *[]any) error {
	q := r.URL.Query()

	if title := q.Get("title"); title != "" {
		*query += ` AND e.title LIKE ? ESCAPE '\'`
		*args = append(*args, "%"+escapeLike(title)+"%")
	}
	if desc := q.Get("description"); desc != "" {
		*query += ` AND e.description LIKE ? ESCAPE '\'`
		*args = append(*args, "%"+escapeLike(desc)+"%")
	}
	if v := q.Get("start_time_after"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			*query += " AND e.start_time > ?"
			*args = append(*args, n)
		}
	}
	if v := q.Get("start_time_before"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			*query += " AND e.start_time < ?"
			*args = append(*args, n)
		}
	}
	if loc := q.Get("location"); loc != "" {
		*query += ` AND l.location LIKE ? ESCAPE '\'`
		*args = append(*args, "%"+escapeLike(loc)+"%")
	}
	// ?has_ball, ?has_workshop, ?has_festival are kept as aliases for backward
	// compatibility; they map to their canonical tag equivalents.
	if q.Get("has_ball") == "true" {
		*query += " AND EXISTS (SELECT 1 FROM event_tags et WHERE et.event_id = e.id AND et.tag = 'bal-folk')"
	}
	if q.Get("has_workshop") == "true" {
		*query += " AND EXISTS (SELECT 1 FROM event_tags et WHERE et.event_id = e.id AND et.tag = 'workshop')"
	}
	if q.Get("has_festival") == "true" {
		*query += " AND EXISTS (SELECT 1 FROM event_tags et WHERE et.event_id = e.id AND et.tag = 'festival')"
	}
	// #2362: tag=a,b = any of the tags.
	if tags := parseValueList(q.Get("tag"), maxListFilter); len(tags) > 0 {
		*query += " AND EXISTS (SELECT 1 FROM event_tags et WHERE et.event_id = e.id AND et.tag IN (" + sqlPlaceholders(len(tags)) + "))"
		for _, t := range tags {
			*args = append(*args, t)
		}
	}
	if country := q.Get("country"); country != "" {
		codes, err := parseCountryCodes(country)
		if err != nil {
			return err
		}
		*query += " AND " + evCountrySQL + " IN (" + sqlPlaceholders(len(codes)) + ")"
		for _, c := range codes {
			*args = append(*args, c)
		}
	}
	if v := q.Get("musician_id"); v != "" {
		*query += " AND (EXISTS (SELECT 1 FROM event_musicians em WHERE em.event_id = e.id AND em.musician_id = ?) OR EXISTS (SELECT 1 FROM timetable_entries t WHERE t.event_id = e.id AND t.musician_id = ?))"
		*args = append(*args, v, v)
	}
	if v := q.Get("instructor_id"); v != "" {
		*query += " AND (EXISTS (SELECT 1 FROM event_instructors ei WHERE ei.event_id = e.id AND ei.instructor_id = ?) OR EXISTS (SELECT 1 FROM timetable_entries t WHERE t.event_id = e.id AND t.instructor_id = ?))"
		*args = append(*args, v, v)
	}
	// #1584 (maintenance view): event-level performers only, any of the
	// given ids (OR). Repeated or comma-separated, like organization_id.
	// Unlike musician_id, performers listed only in timetable entries don't
	// match.
	if ids := parseIDList(q["event_musician_id"], maxOrgIDFilter); len(ids) > 0 {
		*query += " AND EXISTS (SELECT 1 FROM event_musicians em WHERE em.event_id = e.id AND em.musician_id IN (" + sqlPlaceholders(len(ids)) + "))"
		for _, n := range ids {
			*args = append(*args, n)
		}
	}
	if ids := parseIDList(q["event_instructor_id"], maxOrgIDFilter); len(ids) > 0 {
		*query += " AND EXISTS (SELECT 1 FROM event_instructors ei WHERE ei.event_id = e.id AND ei.instructor_id IN (" + sqlPlaceholders(len(ids)) + "))"
		for _, n := range ids {
			*args = append(*args, n)
		}
	}
	// #1584: "has source" = any feed source recorded (the maintenance view's
	// checkbox). The exact-match source= filter is unchanged.
	if v := q.Get("has_source"); v == "1" || v == "true" {
		*query += " AND COALESCE(e.source, '') <> ''"
	}
	if dance := q.Get("dance"); dance != "" {
		*query += " AND EXISTS (SELECT 1 FROM event_dances ed JOIN dances d ON d.id=ed.dance_id WHERE ed.event_id=e.id AND d.name=?)"
		*args = append(*args, dance)
	}
	if latStr, lonStr, radStr := q.Get("lat"), q.Get("lon"), q.Get("radius_km"); latStr != "" && lonStr != "" && radStr != "" {
		lat, latErr := strconv.ParseFloat(latStr, 64)
		lon, lonErr := strconv.ParseFloat(lonStr, 64)
		radius, radErr := strconv.ParseFloat(radStr, 64)
		if latErr == nil && lonErr == nil && radErr == nil && radius > 0 {
			latDelta := radius / 111.0
			lonDelta := radius / (111.0 * math.Cos(lat*math.Pi/180))
			*query += " AND " + evLatSQL + " BETWEEN ? AND ? AND " + evLonSQL + " BETWEEN ? AND ?"
			*args = append(*args, lat-latDelta, lat+latDelta, lon-lonDelta, lon+lonDelta)
		}
	}
	// Task C: bbox geo filter
	if bboxStr := q.Get("bbox"); bboxStr != "" {
		parts := strings.Split(bboxStr, ",")
		if len(parts) == 4 {
			minLng, e1 := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
			minLat, e2 := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
			maxLng, e3 := strconv.ParseFloat(strings.TrimSpace(parts[2]), 64)
			maxLat, e4 := strconv.ParseFloat(strings.TrimSpace(parts[3]), 64)
			if e1 == nil && e2 == nil && e3 == nil && e4 == nil {
				*query += " AND " + evLatSQL + " BETWEEN ? AND ? AND " + evLonSQL + " BETWEEN ? AND ?"
				*args = append(*args, minLat, maxLat, minLng, maxLng)
			}
		}
	}
	// Task C: geohash filter
	if ghStr := q.Get("geohash"); ghStr != "" {
		minLat, maxLat, minLng, maxLng := geohashBBox(ghStr)
		*query += " AND " + evLatSQL + " BETWEEN ? AND ? AND " + evLonSQL + " BETWEEN ? AND ?"
		*args = append(*args, minLat, maxLat, minLng, maxLng)
	}
	// Task D: type filter (ball, workshop, festival)
	if typeStr := q.Get("type"); typeStr != "" {
		types := strings.Split(typeStr, ",")
		var typeClauses []string
		for _, t := range types {
			switch strings.TrimSpace(t) {
			case "ball":
				typeClauses = append(typeClauses, "e.has_ball=1")
			case "workshop":
				typeClauses = append(typeClauses, "e.has_workshop=1")
			case "festival":
				typeClauses = append(typeClauses, "e.has_festival=1")
			}
		}
		if len(typeClauses) > 0 {
			*query += " AND (" + strings.Join(typeClauses, " OR ") + ")"
		}
	}
	// Task D: dance_id filter
	if v := q.Get("dance_id"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			*query += " AND EXISTS (SELECT 1 FROM event_dances ed WHERE ed.event_id=e.id AND ed.dance_id=?)"
			*args = append(*args, n)
		}
	}
	// Task D: difficulty filter
	if v := q.Get("difficulty"); v != "" {
		*query += " AND e.workshop_difficulty=?"
		*args = append(*args, v)
	}
	// Task D: pricing=free filter
	if v := q.Get("pricing"); v == "free" {
		*query += ` AND json_extract(e.pricing,'$.type')='free'`
	}
	// Task D: wheelchair filter
	if q.Get("wheelchair") == "1" {
		*query += ` AND json_extract(e.attributes,'$.wheelchair')=1`
	}
	// #2044: online filter — "online" = online or hybrid, "offline" = hide
	// online-only events (hybrid ones still have a place).
	switch q.Get("online") {
	case "online":
		*query += " AND COALESCE(e.attendance_mode,'offline') IN ('online','mixed')"
	case "offline":
		*query += " AND COALESCE(e.attendance_mode,'offline') <> 'online'"
	}
	// Task D: bookable filter
	if q.Get("bookable") == "1" {
		*query += " AND e.booking_enabled=1"
	}
	// Task D: is_cancelled filter
	if q.Get("is_cancelled") == "1" {
		*query += " AND e.is_cancelled=1"
	}
	// #1365: accept organization_id either repeated (?organization_id=1&organization_id=2)
	// or comma-separated (?organization_id=1,2), same as location_id below —
	// lets a client like wp-dansal's remote_events shortcode (which shows
	// events from up to MAX_ORG_FILTER orgs) fetch them in one request
	// instead of fanning out one request per org.
	if raw := q["organization_id"]; len(raw) > 0 {
		ids := parseIDList(raw, maxOrgIDFilter)
		if len(ids) > 0 {
			*query += " AND e.organization_id IN (" + sqlPlaceholders(len(ids)) + ")"
			for _, n := range ids {
				*args = append(*args, n)
			}
		}
	}
	if v := q.Get("location_id"); v != "" {
		parts := strings.Split(v, ",")
		ids := make([]int, 0, len(parts))
		for _, p := range parts {
			if n, err := strconv.Atoi(strings.TrimSpace(p)); err == nil {
				ids = append(ids, n)
			}
		}
		if len(ids) > 0 {
			*query += " AND e.location_id IN (" + sqlPlaceholders(len(ids)) + ")"
			for _, n := range ids {
				*args = append(*args, n)
			}
		}
	}
	if v := q.Get("series_id"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			*query += " AND e.series_id = ?"
			*args = append(*args, n)
		}
	}
	if v := q.Get("created_after"); v != "" {
		*query += " AND e.created_at >= ?"
		*args = append(*args, v)
	}
	if v := q.Get("source"); v != "" {
		*query += " AND e.source = ?"
		*args = append(*args, v)
	}
	// ?town=Berlin — case-insensitive match on the location's town field.
	// Inherits parent location town (lp.town) when the primary location is a room.
	if town := q.Get("town"); town != "" {
		*query += " AND LOWER(COALESCE(NULLIF(l.town,''), lp.town, '')) = LOWER(?)"
		*args = append(*args, town)
	}
	// #2363: region=a,b — any of the raw region values, case-insensitive,
	// a room inheriting the building's (clients merge spellings themselves).
	if regions := parseValueList(q.Get("region"), maxListFilter); len(regions) > 0 {
		*query += " AND LOWER(COALESCE(" + evRegionSQL + ", '')) IN (" + sqlPlaceholders(len(regions)) + ")"
		for _, rg := range regions {
			*args = append(*args, strings.ToLower(rg))
		}
	}
	return nil
}

// maxListFilter caps the values of a comma-separated list filter.
const maxListFilter = 30

// parseValueList splits a comma-separated filter value, trims and drops
// empty entries and duplicates, keeping at most max.
func parseValueList(raw string, max int) []string {
	var out []string
	seen := map[string]bool{}
	for _, p := range strings.Split(raw, ",") {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] || len(p) > 100 {
			continue
		}
		seen[p] = true
		out = append(out, p)
		if len(out) == max {
			break
		}
	}
	return out
}

// applyListPagination appends "ORDER BY <orderBy> LIMIT ? OFFSET ?" to a list query.
// orderBy is a literal SQL fragment (never user-supplied).
func applyListPagination(r *http.Request, orderBy string, query *string, args *[]any) {
	q := r.URL.Query()
	limit, offset := 100, 0
	if l := q.Get("limit"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 && parsed <= 1000 {
			limit = parsed
		}
	}
	if o := q.Get("offset"); o != "" {
		if parsed, err := strconv.Atoi(o); err == nil && parsed >= 0 {
			offset = parsed
		}
	}
	*query += " ORDER BY " + orderBy + " LIMIT ? OFFSET ?"
	*args = append(*args, limit, offset)
}

// writeTotalCountHeader sets X-Total-Count to the number of rows listQuery
// would return before pagination, by wrapping it as a subquery. Must be
// called with listQuery/args exactly as they stand right before
// applyListPagination appends "ORDER BY ... LIMIT ? OFFSET ?" to the same
// query string and the same two args — call this first (#1510). Silently
// omits the header on a count-query error, matching db.QueryRow usage
// elsewhere in list handlers.
func writeTotalCountHeader(w http.ResponseWriter, listQuery string, args []any) {
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM ("+listQuery+")", args...).Scan(&n); err == nil {
		w.Header().Set("X-Total-Count", strconv.Itoa(n))
	}
}

// userOrgSet returns the set of organization IDs the user is a member of.
func userOrgSet(userID int) map[int]bool {
	rows, err := db.Query("SELECT organization_id FROM organization_members WHERE user_id = ?", userID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	orgs := make(map[int]bool)
	for rows.Next() {
		var id int
		rows.Scan(&id)
		orgs[id] = true
	}
	if err := rows.Err(); err != nil {
		logging.Errorf("userOrgSet: %v", err)
		return nil
	}
	return orgs
}

// annotateEditable sets Editable, Cancelable and Deletable on each event based
// on the caller's role.
// editable/cancelable: admin=any; user/publisher=own orgs.
// deletable: admin=any; user/publisher=own orgs, and only within
// eventDeletionDeadline (see deleteEvent).
// The org membership set is fetched once to avoid N+1 queries.
func annotateEditable(events []Event, userRole string, userID int) {
	isAdmin := userRole == RoleAdmin
	var memberOrgs map[int]bool
	if userRole == RoleUser || userRole == RolePublisher {
		memberOrgs = userOrgSet(userID)
	}
	for i := range events {
		inOrg := memberOrgs != nil && events[i].OrganizationID != nil && memberOrgs[*events[i].OrganizationID]
		editable := isAdmin || inOrg
		cancelable := editable
		deletable := isAdmin || (inOrg && withinDeletionDeadline(events[i]))
		events[i].Editable = &editable
		events[i].Cancelable = &cancelable
		events[i].Deletable = &deletable
	}
}

// fetchEventMusicians returns musicians linked to an event via event_musicians.
func fetchEventMusicians(eventID int) ([]Musician, error) {
	rows, err := db.Query(
		`SELECT m.id, m.bandname, COALESCE(m.short_name,''), COALESCE(m.internetsite,''),
		 COALESCE(m.description,''), COALESCE(m.mbid,''), COALESCE(m.wikidata_id,''),
		 COALESCE(m.discogs_id,''), m.created_at
		 FROM musicians m JOIN event_musicians em ON m.id = em.musician_id
		 WHERE em.event_id = ? ORDER BY m.bandname`,
		eventID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var musicians []Musician
	for rows.Next() {
		var m Musician
		if err := rows.Scan(&m.ID, &m.Bandname, &m.ShortName, &m.Internetsite, &m.Description,
			&m.MBID, &m.WikidataID, &m.DiscogsID, &m.CreatedAt); err != nil {
			return nil, err
		}
		m.ImageURL = musicianImageURL(m.ID)
		musicians = append(musicians, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return musicians, nil
}

// attachMusiciansToEvents batch-fetches musicians for all events in the slice
// with a single SQL query and attaches them in place. Used by getEvents when
// ?with_musicians=true is set — O(1) queries for an N-event list.
func attachMusiciansToEvents(events []Event) {
	if len(events) == 0 {
		return
	}
	ids := make([]any, len(events))
	idx := make(map[int]int, len(events)) // event ID → slice index
	for i, e := range events {
		ids[i] = e.ID
		idx[e.ID] = i
	}
	placeholders := make([]byte, 0, len(ids)*2)
	for i := range ids {
		if i > 0 {
			placeholders = append(placeholders, ',')
		}
		placeholders = append(placeholders, '?')
	}
	rows, err := db.Query(
		`SELECT em.event_id, m.id, m.bandname, COALESCE(m.short_name,'')
		 FROM musicians m JOIN event_musicians em ON m.id = em.musician_id
		 WHERE em.event_id IN (`+string(placeholders)+`) ORDER BY em.event_id, m.bandname`,
		ids...,
	)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var eventID int
		var m Musician
		if err := rows.Scan(&eventID, &m.ID, &m.Bandname, &m.ShortName); err != nil {
			continue
		}
		if i, ok := idx[eventID]; ok {
			events[i].Musicians = append(events[i].Musicians, m)
		}
	}
	if err := rows.Err(); err != nil {
		logging.Errorf("attachMusiciansToEvents: %v", err)
	}
}

// attachInstructorsToEvents is attachMusiciansToEvents for instructors
// (?with_instructors=true, #2105): one query for the whole list, and only id
// and name, so a list never exposes contact details.
func attachInstructorsToEvents(events []Event) {
	if len(events) == 0 {
		return
	}
	ids := make([]any, len(events))
	idx := make(map[int]int, len(events))
	for i, e := range events {
		ids[i] = e.ID
		idx[e.ID] = i
	}
	rows, err := db.Query(
		`SELECT ei.event_id, i.id, i.name
		 FROM instructors i JOIN event_instructors ei ON i.id = ei.instructor_id
		 WHERE ei.event_id IN (`+sqlPlaceholders(len(ids))+`) ORDER BY ei.event_id, i.name`,
		ids...,
	)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var eventID int
		var in Instructor
		if err := rows.Scan(&eventID, &in.ID, &in.Name); err != nil {
			continue
		}
		if i, ok := idx[eventID]; ok {
			events[i].Instructors = append(events[i].Instructors, in)
		}
	}
	if err := rows.Err(); err != nil {
		logging.Errorf("attachInstructorsToEvents: %v", err)
	}
}

// fetchEventLocations returns all locations assigned to an event via event_locations,
// including the primary. Used by getEvent to populate Event.Locations.
func fetchEventLocations(eventID int) ([]Location, error) {
	const sel = `SELECT l.id, l.location, COALESCE(l.short_name,''), COALESCE(l.address,''),
		COALESCE(l.zipcode,''), COALESCE(l.town,''), COALESCE(l.country,''),
		COALESCE(l.country_code,''), COALESCE(l.region,''), l.latitude,
		l.longitude, COALESCE(l.internetsite,''), l.osm_id, COALESCE(l.osm_type,''),
		COALESCE(l.geohash,''), COALESCE(l.wikidata_id,''), COALESCE(l.mb_place_id,''),
		l.created_at, COALESCE(GROUP_CONCAT(lo.organization_id),'')
		FROM locations l
		LEFT JOIN location_organizations lo ON l.id=lo.location_id
		JOIN event_locations el ON l.id=el.location_id
		WHERE el.event_id=? GROUP BY l.id`
	rows, err := db.Query(sel, eventID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var locs []Location
	for rows.Next() {
		var loc Location
		var orgIDsStr string
		var lat, lng sql.NullFloat64
		if err := rows.Scan(
			&loc.ID, &loc.Location, &loc.ShortName, &loc.Address,
			&loc.Zipcode, &loc.Town, &loc.Country, &loc.CountryCode, &loc.Region, &lat, &lng,
			&loc.Internetsite, &loc.OsmID, &loc.OsmType,
			&loc.Geohash, &loc.WikidataID, &loc.MBPlaceID,
			&loc.CreatedAt, &orgIDsStr,
		); err != nil {
			return nil, err
		}
		if lat.Valid {
			v := lat.Float64
			loc.Latitude = &v
		}
		if lng.Valid {
			v := lng.Float64
			loc.Longitude = &v
		}
		if loc.Geohash == "" && loc.Latitude != nil && loc.Longitude != nil {
			loc.Geohash = geohashEncode(*loc.Latitude, *loc.Longitude, 7)
		}
		loc.OrganizationIDs = parseOrgIDs(orgIDsStr)
		locs = append(locs, loc)
	}
	return locs, rows.Err()
}

// GET /api/v1/events
func getEvents(w http.ResponseWriter, r *http.Request) {
	accept := r.Header.Get("Accept")
	callerID, userRole := callerFromRequest(r)
	isAuthorizedAdmin := userRole == RoleUser || userRole == RoleAdmin || userRole == RolePublisher

	// Short-code lookup for public clients (e.g. ?code=a1b2c3d4).
	if !isAuthorizedAdmin {
		if shortCode := r.URL.Query().Get("code"); shortCode != "" {
			w.Header().Set("Content-Type", "application/json")
			event, err := scanOneEvent(db, db.QueryRow(
				eventListSelect+" WHERE e.short_code = ? AND e.is_published = 1", shortCode,
			))
			if !rowOr404(w, err, "Event not found") {
				return
			}
			json.NewEncoder(w).Encode(hidePeople(w, r, event)[0])
			return
		}
	}

	// Built as a bare WHERE clause (not eventListSelect+WHERE) so the count
	// query below can reuse it without pulling in eventListSelect's
	// correlated subqueries, which COUNT(*) never needs
	// (#1247) — applyEventFilters only ever appends to *query as an opaque
	// string, so it works identically whether that prefix is the full SELECT
	// or just "WHERE ...".
	// #1272: is_published is the sole visibility gate now — email_verified no
	// longer restricts anything by default. It's still tracked (and still
	// flipped by a suggester confirming, or by the #982 startup backfill for
	// feed-imported events), just no longer required to see or publish an
	// event; admins can still narrow to just one state via ?email_verified=.
	where := "WHERE 1=1"
	args := []any{}

	if isAuthorizedAdmin {
		switch r.URL.Query().Get("email_verified") {
		case "false":
			where += " AND e.email_verified = 0"
		case "true":
			where += " AND e.email_verified = 1"
		}
		// #1427: the admin "possible duplicates" view filtered in memory after
		// fetching at most one page (oldest first with include_past), so on an
		// instance with more events than that page, flagged future events
		// never showed up. Filter here, before LIMIT.
		if r.URL.Query().Get("needs_duplicate_review") == "true" {
			where += " AND e.needs_duplicate_review = 1"
		}
		// #1986: same truncation for the "not verified" view (unpublished or
		// carrying a pending edit) — filter before LIMIT.
		if r.URL.Query().Get("not_verified") == "true" {
			where += " AND (e.is_published = 0 OR COALESCE(e.pending_edit_json, '') <> '')"
		}
		// #2003: the "no venue" worklist — events without a real location.
		// #2026: imported events awaiting review / rejected.
		where += importReviewFilter(r.URL.Query().Get("import_review"))
		// #2369: one review inbox queue, same clause as its count.
		where += reviewQueueWhere[r.URL.Query().Get("review_queue")]
		where += sourceMissingFilter(r.URL.Query().Get("source_missing"))
		if r.URL.Query().Get("no_location") == "true" {
			// An online-only event has no venue by design (#2044).
			where += " AND e.location_id IS NULL AND COALESCE(e.attendance_mode,'offline') <> 'online'"
		}
	}

	// #2043: ?collection={slug} applies a saved collection's filter. Its
	// own edits don't show in the list ETag below, so a collection request
	// skips that shortcut.
	var coll *Collection
	if ref := r.URL.Query().Get("collection"); ref != "" {
		c, err := getCollectionByRef(ref)
		if errors.Is(err, errCollectionNotFound) {
			writeError(w, "Collection not found", http.StatusNotFound)
			return
		}
		if err != nil {
			writeInternalError(w, err)
			return
		}
		coll = &c
	}

	if !isAuthorizedAdmin {
		where += " AND e.is_published = 1"
		if coll == nil && !strings.Contains(accept, "text/calendar") && checkEventListETag(w, r) {
			return
		}
	} else if v := r.URL.Query().Get("is_published"); v != "" {
		where += " AND e.is_published = ?"
		args = append(args, boolParam(v))
		// Publisher may only see unpublished events belonging to their own org.
		if userRole == RolePublisher && boolParam(v) == 0 {
			where += " AND e.organization_id IN (SELECT organization_id FROM organization_members WHERE user_id = ?)"
			args = append(args, callerID)
		}
	} else if userRole == RolePublisher {
		// No is_published filter supplied: restrict publisher's view of unpublished events to their org.
		where += " AND (e.is_published = 1 OR e.organization_id IN (SELECT organization_id FROM organization_members WHERE user_id = ?))"
		args = append(args, callerID)
	}

	// Exclude past events by default; authorized users can opt in with include_past=true.
	if r.URL.Query().Get("include_past") != "true" {
		where += " AND e.end_time >= ?"
		args = append(args, time.Now().Unix())
	}

	if v := r.URL.Query().Get("end_time_after"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			where += " AND e.end_time > ?"
			args = append(args, n)
		}
	}
	if v := r.URL.Query().Get("end_time_before"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			where += " AND e.end_time < ?"
			args = append(args, n)
		}
	}

	if err := applyEventFilters(r, &where, &args); err != nil {
		writeError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if coll != nil {
		applyCollectionFilter(coll.Filter, time.Now(), &where, &args)
	}

	// Total count ignoring LIMIT/OFFSET, so clients (e.g. the index page) can tell
	// pagination truncated the result. Doesn't account for the in-Go geo radius
	// post-filter below, since that can't be expressed in the count query.
	// Only the event's location and its parent are joined (#2175: the geo,
	// country and town filters compare the room's inherited values) — never
	// the organizations (o) join that eventListSelect's full column list
	// needs.
	var totalCount int
	var maxChanged sql.NullInt64
	db.QueryRow("SELECT COUNT(*), MAX(e.changed_at) FROM events e "+eventLocationJoins+" "+where, args...).Scan(&totalCount, &maxChanged)

	// #1364: authenticated (role/org-scoped) lists get their own private
	// ETag validator over the caller's own filtered+counted result set —
	// e.g. wp-dansal's org-scoped pull sync (?organization_id=...) can now
	// send If-None-Match and get a 304 instead of the full payload every
	// poll. This is deliberately separate from the public branch's own
	// checkEventListETag above: that one is public and safe to cache shared; this one depends on the caller's
	// role/org membership, so it's marked private and skipped for
	// alternate representations (ICS/Atom/OpenActive) the same way the
	// public branch already skips text/calendar.
	if isAuthorizedAdmin && !strings.Contains(accept, "text/calendar") {
		etag := fmt.Sprintf(`"%d-%d"`, totalCount, maxChanged.Int64)
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", "private, no-cache")
		if httpcond.ETagMatches(r.Header.Get("If-None-Match"), etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}

	// #1437: ?order=desc flips to newest-first, for a venue page's "most
	// recent N past events" (ascending + limit would give the OLDEST N
	// instead). Defaults to the existing ascending order so every other
	// caller is unaffected.
	orderBy := "e.start_time ASC"
	if r.URL.Query().Get("order") == "desc" {
		orderBy = "e.start_time DESC"
	}
	query := eventListSelect + " " + where
	applyListPagination(r, orderBy, &query, &args)

	events, err := queryEventsContext(r.Context(), db, query, args...)
	if err != nil {
		writeInternalError(w, err)
		return
	}

	annotateEditable(events, userRole, callerID)

	// Batch-attach musicians when the caller opts in (?with_musicians=true).
	// A single query fetches all musicians for all events in the result set —
	// O(1) extra query regardless of list length.
	if r.URL.Query().Get("with_musicians") == "true" && len(events) > 0 {
		attachMusiciansToEvents(events)
	}
	if r.URL.Query().Get("with_instructors") == "true" && len(events) > 0 {
		attachInstructorsToEvents(events)
	}

	// Post-filter with haversine when a geo radius was requested.
	if latStr, lonStr, radStr := r.URL.Query().Get("lat"), r.URL.Query().Get("lon"), r.URL.Query().Get("radius_km"); latStr != "" && lonStr != "" && radStr != "" {
		lat, latErr := strconv.ParseFloat(latStr, 64)
		lon, lonErr := strconv.ParseFloat(lonStr, 64)
		radius, radErr := strconv.ParseFloat(radStr, 64)
		if latErr == nil && lonErr == nil && radErr == nil && radius > 0 {
			filtered := events[:0]
			for _, ev := range events {
				if ev.Location != nil && ev.Location.Latitude != nil && ev.Location.Longitude != nil {
					if haversineKm(lat, lon, *ev.Location.Latitude, *ev.Location.Longitude) <= radius {
						filtered = append(filtered, ev)
					}
				}
			}
			events = filtered
		}
	}
	if coll != nil && coll.Filter.Lat != nil {
		filtered := events[:0]
		for _, ev := range events {
			if collectionInRadius(coll.Filter, ev) {
				filtered = append(filtered, ev)
			}
		}
		events = filtered
	}

	events = hidePeople(w, r, events...)

	if r.URL.Query().Get("format") == "openactive" {
		out := make([]map[string]any, len(events))
		base := "https://" + r.Host
		for i, e := range events {
			out[i] = buildOpenActiveEvent(e, base)
		}
		writeJSON(w, out)
	} else if strings.Contains(accept, "text/calendar") {
		w.Header().Set("Content-Type", "text/calendar")
		w.Write([]byte(buildEventsCalendar(events).Serialize()))
	} else if strings.Contains(accept, "application/calendar+json") {
		jcal, err := icalTextToJCal(buildEventsCalendar(events).Serialize())
		if err != nil {
			writeInternalError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/calendar+json")
		w.Write(jcal)
	} else if strings.Contains(accept, "application/atom+xml") {
		writeEventsAtom(w, r, events)
	} else {
		w.Header().Set("X-Total-Count", strconv.Itoa(totalCount))
		writeJSON(w, events)
	}
}

func writeEventsAtom(w http.ResponseWriter, r *http.Request, events []Event) {
	host := r.Host
	entries := make([]apiFeedEntry, 0, len(events))
	for _, ev := range events {
		updatedAt := ev.ChangedAt
		if updatedAt == "" {
			updatedAt = ev.CreatedAt
		}
		summary := truncateUTF8(ev.Description, 300)
		e := apiFeedEntry{
			Title:   ev.Title,
			ID:      "https://" + host + "/api/v1/events/" + strconv.Itoa(ev.ID),
			Updated: atomTimeStr(updatedAt),
			Summary: summary,
		}
		href := ev.URL
		if href == "" {
			href = "https://" + host + "/events/" + strconv.Itoa(ev.ID)
		}
		e.Links = append(e.Links, apiFeedLink{Rel: "alternate", Href: href})
		entries = append(entries, e)
	}
	writeAtom(w, apiFeed{
		XMLNS:   "http://www.w3.org/2005/Atom",
		Title:   "Events",
		ID:      "https://" + r.Host + "/api/v1/events",
		Updated: atomTime(0),
		Entries: entries,
	})
}

// GET /api/v1/events/{id}
func getEvent(w http.ResponseWriter, r *http.Request) {
	accept := r.Header.Get("Accept")
	callerID, userRole := callerFromRequest(r)
	id := r.PathValue("id")

	// Unauthenticated callers only see published non-suggestion events.
	var query string
	if userRole != "" {
		query = eventListSelect + " WHERE e.id = ?"
	} else {
		query = eventListSelect + " WHERE e.id = ? AND e.is_published = 1"
	}
	event, err := scanOneEvent(db, db.QueryRow(query, id))
	if errors.Is(err, sql.ErrNoRows) {
		// A row that exists but is hidden from this caller (an unpublished
		// draft) is not gone: it may be published later, so answer 404, not
		// 410, which would tell clients the id was deleted (#1634).
		var exists int
		if db.QueryRow("SELECT 1 FROM events WHERE id = ?", id).Scan(&exists) == nil {
			writeError(w, "Event not found", http.StatusNotFound)
			return
		}
		if idWasAllocated("events", id) {
			writeError(w, "Event is gone", http.StatusGone)
			return
		}
		writeError(w, "Event not found", http.StatusNotFound)
		return
	} else if err != nil {
		writeInternalError(w, err)
		return
	}

	// Only the single-event fetch needs the building's rooms/site-plan (#885,
	// for showing which room each timetable slot is in) — list queries don't
	// pay for this extra per-row query.
	attachSitePlanData(event.Location)

	inOrg := (userRole == RoleUser || userRole == RolePublisher) && event.OrganizationID != nil && isOrgMember(callerID, *event.OrganizationID)
	editable := userRole == RoleAdmin || inOrg
	cancelable := editable
	deletable := userRole == RoleAdmin || (inOrg && withinDeletionDeadline(event))
	event.Editable = &editable
	event.Cancelable = &cancelable
	event.Deletable = &deletable

	var (
		timetable      []TimetableEntry
		locs           []Location
		musicians      []Musician
		instructors    []Instructor
		boardUpdatedAt int64
		wg             sync.WaitGroup
	)
	wg.Add(5)
	go func() { defer wg.Done(); timetable, _ = fetchTimetable(db, event.ID) }()
	go func() { defer wg.Done(); locs, _ = fetchEventLocations(event.ID) }()
	go func() { defer wg.Done(); musicians, _ = fetchEventMusicians(event.ID) }()
	go func() { defer wg.Done(); instructors, _ = fetchEventInstructors(event.ID) }()
	go func() { defer wg.Done(); boardUpdatedAt = latestBoardActivity(event.ID) }()
	wg.Wait()
	if len(timetable) > 0 {
		event.Timetable = timetable
	}
	if len(locs) > 0 {
		event.Locations = locs
	}
	if len(musicians) > 0 {
		event.Musicians = musicians
	}
	if len(instructors) > 0 {
		event.Instructors = instructors
	}
	if boardUpdatedAt > 0 {
		event.BoardUpdatedAt = epochToLocal(boardUpdatedAt)
	}
	event.MatrixRoomURL, event.MatrixChat = matrixRoomLink(event.ID, time.Now().Unix()) // #2136, #2159

	w.Header().Set("ETag", etagFromEpoch(event.ChangedAtEpoch))
	event = hidePeople(w, r, event)[0]

	if r.URL.Query().Get("format") == "openactive" {
		writeJSON(w, buildOpenActiveEvent(event, "https://"+r.Host))
	} else if strings.Contains(accept, "text/calendar") {
		w.Header().Set("Content-Type", "text/calendar")
		w.Write([]byte(buildEventsCalendar([]Event{event}).Serialize()))
	} else if strings.Contains(accept, "application/calendar+json") {
		jcal, err := icalTextToJCal(buildEventsCalendar([]Event{event}).Serialize())
		if err != nil {
			writeInternalError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/calendar+json")
		w.Write(jcal)
	} else if strings.Contains(accept, "application/atom+xml") {
		writeEventsAtom(w, r, []Event{event})
	} else {
		writeJSON(w, event)
	}
}
