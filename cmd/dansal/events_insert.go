package main

import (
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

// rescheduleThresholdSeconds matches the ±3h dedup tolerance used elsewhere
// (see threeHours in insertEvent): a start_time shift smaller than this is
// treated as a minor time correction, not a genuine reschedule (#927).
const rescheduleThresholdSeconds = int64(3 * 60 * 60)

// isReschedule reports whether a start_time change on an existing event
// should be recorded as a reschedule (events.previous_start_time / JSON-LD
// EventRescheduled). Only fires for events that were already published and
// not cancelled before the edit, and only for shifts >= rescheduleThresholdSeconds.
func isReschedule(oldStart, newStart int64, wasPublished, wasCancelled bool) bool {
	if !wasPublished || wasCancelled || oldStart <= 0 || newStart == oldStart {
		return false
	}
	diff := newStart - oldStart
	if diff < 0 {
		diff = -diff
	}
	return diff >= rescheduleThresholdSeconds
}

// scanEventRow decodes one row from the eventListSelect query.
// setEventGeohash fills an event location's geohash from its coordinates
// when the row carries none (after a room inherited its building's).
func setEventGeohash(loc *Location) {
	if loc.Geohash == "" && loc.Latitude != nil && loc.Longitude != nil {
		loc.Geohash = geohashEncode(*loc.Latitude, *loc.Longitude, 7)
	}
}

func generateShortCode() (string, error) {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", b), nil
}

// urlVal returns nil when s is empty so the DB column stays NULL.
func urlVal(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// titlesFuzzyOverlap reports whether one title is a case-insensitive substring
// of the other (e.g. "ABGESAGT - Tanzabend" contains "Tanzabend"). Used only
// for the low-confidence duplicate-review tier; titles shorter than 8
// characters are excluded since short substrings would match too broadly.
func titlesFuzzyOverlap(a, b string) bool {
	a, b = strings.ToLower(strings.TrimSpace(a)), strings.ToLower(strings.TrimSpace(b))
	if len(a) < 8 || len(b) < 8 {
		return false
	}
	return strings.Contains(a, b) || strings.Contains(b, a)
}

// flagDuplicateReview marks two events as needing admin review for a possible
// merge, and notifies admin users. Best-effort: errors are logged, not fatal,
// since the events themselves were already inserted/updated successfully.
func flagDuplicateReview(q querier, newID, candidateID int, title string) {
	if _, err := q.Exec("UPDATE events SET needs_duplicate_review = 1, duplicate_of_id = ? WHERE id = ?", candidateID, newID); err != nil {
		logging.Errorf("flagDuplicateReview: update new event %d: %v", newID, err)
	}
	if _, err := q.Exec("UPDATE events SET needs_duplicate_review = 1, duplicate_of_id = ? WHERE id = ?", newID, candidateID); err != nil {
		logging.Errorf("flagDuplicateReview: update candidate event %d: %v", candidateID, err)
	}
	go notifyAdminsDuplicateReview(title)
}

// Outcome values returned by insertEvent, describing what happened to the row.
const (
	outcomeNew       = "new"
	outcomeUpdated   = "updated"
	outcomeUnchanged = "unchanged"
)

// ImportCounts tallies insertEvent outcomes across a batch import run.
type ImportCounts struct {
	New       int
	Updated   int
	Unchanged int
	Failed    int
	// TimezoneFallback and Unparsed (#1392) account for events a feed parse
	// could not turn into an importable event. Failed already means the
	// *insert* failed, so parse-time losses need their own counters: an
	// unresolvable TZID is anchored from the feed's VTIMEZONE or the instance
	// zone and imported, while anything still unreadable is dropped. Both are
	// surfaced in the admin run summary so a feed silently degrading no longer
	// imports as if it were empty.
	TimezoneFallback int
	Unparsed         int
	// Filtered (#2028): UIDs the source's category filter dropped this run,
	// so their absence isn't taken for a deletion.
	Filtered []string
	// Incomplete (#2391): why the run did not read the whole source (a page
	// failed, page cap); the missing-event check is skipped.
	Incomplete string
}

// Add tallies a single insertEvent outcome.
func (c *ImportCounts) Add(outcome string) {
	switch outcome {
	case outcomeNew:
		c.New++
	case outcomeUpdated:
		c.Updated++
	case outcomeUnchanged:
		c.Unchanged++
	}
}

// Merge folds another batch's counts into c.
func (c *ImportCounts) Merge(other ImportCounts) {
	c.New += other.New
	c.Updated += other.Updated
	c.Unchanged += other.Unchanged
	c.Failed += other.Failed
	c.Filtered = append(c.Filtered, other.Filtered...)
	if other.Incomplete != "" {
		c.Incomplete = strings.TrimPrefix(c.Incomplete+"; "+other.Incomplete, "; ")
	}
}

// AllNew reports whether every event in the batch was newly inserted.
func (c ImportCounts) AllNew() bool {
	return c.Updated == 0 && c.Unchanged == 0
}

// EventInput is insertEvent's upsert payload. Replaces insertEvent's former
// 28 positional parameters — two call sites passed ~30 positional args each,
// which was easy to get subtly wrong (e.g. transposing two strings) with no
// compiler help (#1008).
type EventInput struct {
	Title, Description                string
	StartTime, EndTime                int64
	LocationID                        int64
	HasBall, HasWorkshop, HasFestival bool
	IsCancelled                       bool
	NoLiveMusic                       bool
	// ConfirmNew (#1637): a manual create (no FetchSourceID) that matches an
	// existing event by URL and start time is inserted as new, flagged for
	// review, rather than refused with duplicateURLError.
	ConfirmNew                  bool
	WorkshopDifficulty          string
	BookingURL                  string
	IsPublished                 bool
	OrganizationID              *int
	UID, URL, Source            string
	SourceLastModified          int64
	ICalSequence                int
	Pricing                     *Pricing
	TimetableTracks             []TimetableTrack
	FetchSourceID               int
	Food, Drink, FloorCondition string
	Attributes                  map[string]bool
	ContactName, ContactEmail   string
	CreatedByID                 *int
	ImageAIGenerated            bool
	ReservationRequested        bool
	// AttendanceMode/OnlineURL (#2044). Empty = not given: a new event is
	// offline, and a feed update keeps what is stored (a feed without
	// online information must not undo a mode set by hand).
	AttendanceMode, OnlineURL string
}

// duplicateURLError is returned by insertEvent when a manual create (no feed
// source) matches an existing event by URL and start time (#1637). Nothing is
// written; the caller reports it so the admin can choose between correcting
// the entry and creating the event anyway.
type duplicateURLError struct {
	ExistingID int
	ShortCode  string
	Title      string
	StartTime  int64
}

func (e *duplicateURLError) Error() string {
	return fmt.Sprintf("an event with this URL and start time already exists (id %d)", e.ExistingID)
}

// writeDuplicateURLConflict answers a refused manual create with 409. The
// matched event's details are included only for callers who may open it
// (admins and members of its organisation): a URL and time match must not
// reveal another organisation's draft.
func writeDuplicateURLConflict(w http.ResponseWriter, dup *duplicateURLError, callerID int, callerRole string) {
	body := map[string]any{"error": "an event with this URL and start time already exists"}
	var orgID sql.NullInt64
	db.QueryRow("SELECT organization_id FROM events WHERE id = ?", dup.ExistingID).Scan(&orgID)
	if callerRole == RoleAdmin || (orgID.Valid && isOrgMember(callerID, int(orgID.Int64))) {
		body["existing_id"] = dup.ExistingID
		body["existing_title"] = dup.Title
		body["existing_start_time"] = dup.StartTime
		body["existing_short_code"] = dup.ShortCode
	}
	writeJSONStatus(w, http.StatusConflict, body)
}

// insertEvent upserts an event. Returns (id, shortCode, outcome, error) where
// outcome is one of outcomeNew/outcomeUpdated/outcomeUnchanged.
// Deduplication runs findExistingEvent's shared 5-tier hierarchy (#1005),
// also used by previewDuplicateStatus so the two paths can't drift.
// insertEvent stores an event or updates the matched one. It also records the
// feed's VEVENT SEQUENCE on the row (#1578), so the next import can skip an
// update when the sequence hasn't moved.
func insertEvent(q querier, in EventInput) (int, string, string, error) {
	id, shortCode, outcome, err := insertEventCore(q, in)
	if err == nil && id > 0 && in.ICalSequence > 0 && outcome != outcomeUnchanged {
		q.Exec("UPDATE events SET ical_sequence = ? WHERE id = ?", in.ICalSequence, id)
	}
	return id, shortCode, outcome, err
}

func insertEventCore(q querier, in EventInput) (int, string, string, error) {
	title := decodeHTMLEntities(in.Title)
	description := decodeHTMLEntities(sanitizeFeedHTML(in.Description))
	startTime, endTime := in.StartTime, in.EndTime
	locationID := in.LocationID
	hasBall, hasWorkshop, hasFestival := in.HasBall, in.HasWorkshop, in.HasFestival
	isCancelled := in.IsCancelled
	noLiveMusic := in.NoLiveMusic
	workshopDifficulty, bookingURL := in.WorkshopDifficulty, in.BookingURL
	isPublished := in.IsPublished
	organizationID := in.OrganizationID
	uid, url, source := in.UID, in.URL, in.Source
	sourceLastModified := in.SourceLastModified
	pricing := in.Pricing
	timetableTracks := in.TimetableTracks
	fetchSourceID := in.FetchSourceID
	food, drink, floorCondition := in.Food, in.Drink, in.FloorCondition
	attributes := in.Attributes
	contactName, contactEmail := in.ContactName, in.ContactEmail
	createdByID := in.CreatedByID
	imageAIGenerated := in.ImageAIGenerated
	attendanceMode, onlineURL := in.AttendanceMode, in.OnlineURL
	insAttendanceMode := attendanceMode
	if insAttendanceMode == "" {
		insAttendanceMode = "offline"
	}
	reservationRequested := in.ReservationRequested

	var uidArg any
	if uid != "" {
		uidArg = uid
	}

	existing, tier, err := findExistingEvent(q, title, url, &startTime, locationID, uid, fetchSourceID)
	if err != nil {
		return 0, "", "", err
	}
	// #2389: the feed re-uses a past event's ID for a new date — that row
	// gives the UID up, before this event takes it.
	if existing.ReusedUIDOf > 0 {
		if err := releaseReusedUID(q, existing.ReusedUIDOf); err != nil {
			return 0, "", "", err
		}
		logging.Infof("import: feed %d reuses the ID of past event %d for a new date; stored as a new event", fetchSourceID, existing.ReusedUIDOf)
	}
	// #1637: a manual create is not a re-send of the event it URL-matches
	// (tier 2 is meant for feed re-imports). Refuse it so the admin decides;
	// with ConfirmNew insert a new event and flag both rows for review.
	if tier == TierURL && fetchSourceID == 0 {
		if !in.ConfirmNew {
			return 0, "", "", &duplicateURLError{
				ExistingID: existing.ID, ShortCode: existing.ShortCode,
				Title: existing.Title, StartTime: existing.StartTime,
			}
		}
		tier = TierLocationReview
	}
	existingID := existing.ID
	existingShortCode := existing.ShortCode
	existingSourceLastModified := existing.SourceLastModified
	existingStartTime := existing.StartTime
	existingIsPublished := existing.IsPublished
	existingIsCancelled := existing.IsCancelled

	// Tier 5 and a tier-3 review (#1424) are review hints, not matches:
	// proceed as if nothing was found, but remember the candidate to flag
	// after insert.
	var duplicateReviewCandidateID int
	lookupErr := sql.ErrNoRows
	if tier.IsReview() {
		duplicateReviewCandidateID = existing.ID
	} else if tier != TierNone {
		lookupErr = nil
	}

	var pricingArg any
	if pricing != nil {
		if b, err := json.Marshal(pricing); err == nil {
			pricingArg = string(b)
		}
	}

	var timetableTracksArg any
	if len(timetableTracks) > 0 {
		if b, err := json.Marshal(timetableTracks); err == nil {
			timetableTracksArg = string(b)
		}
	}

	var locIDArg any
	if locationID != 0 {
		locIDArg = locationID
	}

	var orgIDArg any
	if organizationID != nil {
		orgIDArg = *organizationID
	}

	if lookupErr == nil {
		// Feed SEQUENCE (#1578): an unchanged revision count, with no newer
		// LAST-MODIFIED, means nothing changed. Skip the update.
		var storedSequence int
		q.QueryRow("SELECT COALESCE(ical_sequence, 0) FROM events WHERE id = ?", existingID).Scan(&storedSequence)
		if in.ICalSequence > 0 && in.ICalSequence == storedSequence &&
			(sourceLastModified == 0 || sourceLastModified <= existingSourceLastModified) {
			return existingID, existingShortCode, outcomeUnchanged, nil
		}

		// Skip update when the source tells us nothing has changed since last import.
		if sourceLastModified > 0 && sourceLastModified <= existingSourceLastModified {
			return existingID, existingShortCode, outcomeUnchanged, nil
		}

		var slmArg any
		if sourceLastModified > 0 {
			slmArg = sourceLastModified
		}

		// previous_start_time (#927): only set when this update is a genuine
		// reschedule of an already-published, non-cancelled event; nil otherwise
		// so the COALESCE below leaves any earlier recorded value untouched.
		var previousStartTimeArg any
		if isReschedule(existingStartTime, startTime, existingIsPublished, existingIsCancelled) {
			previousStartTimeArg = existingStartTime
		}

		// A feed re-import (source != ""): decideFeedUpdate says whether to
		// write (#2394). Protects a person's edits; the import's own writes
		// are no manual edit.
		if source != "" {
			ff := feedFieldsOf(in)
			switch decideFeedUpdate(q, existing, sourceLastModified, ff) {
			case feedSkip:
				return existingID, existingShortCode, outcomeUnchanged, nil
			case feedStoreHash:
				if _, err := q.Exec("UPDATE events SET source_hash = ? WHERE id = ?", ff.hash(), existingID); err != nil {
					return 0, "", "", err
				}
				return existingID, existingShortCode, outcomeUnchanged, nil
			case feedKeepEdit:
				logging.Infof("import: event %d was edited by hand; the feed's change is not applied (source %d)", existingID, fetchSourceID)
				return existingID, existingShortCode, outcomeUnchanged, nil
			}
			// Merge update: only overwrite fields where the source provides
			// non-empty content, and preserve user-set fields
			// (has_ball/workshop/festival, is_published, booking_url) that
			// iCal/RSS sources never populate.
			var fsArg any
			if fetchSourceID > 0 {
				fsArg = fetchSourceID
			}
			_, err := q.Exec(`UPDATE events SET
				uid=COALESCE(uid,?),
				title=?,
				description=CASE WHEN ?!='' THEN ? ELSE description END,
				start_time=?, end_time=?,
				location_id=CASE WHEN ?!=0 THEN ? ELSE location_id END,
				is_cancelled=?,
				workshop_difficulty=CASE WHEN ?!='' THEN ? ELSE workshop_difficulty END,
				url=CASE WHEN ? IS NOT NULL THEN ? ELSE url END,
				source_last_modified=?,
				pricing=CASE WHEN ? IS NOT NULL THEN jsonb(?) ELSE pricing END,
				fetch_source_id=COALESCE(?,fetch_source_id),
				organization_id=COALESCE(organization_id,?),
				previous_start_time=COALESCE(?,previous_start_time),
				attendance_mode=CASE WHEN ?!='' THEN ? ELSE attendance_mode END,
				online_url=CASE WHEN ?!='' THEN ? ELSE online_url END,
				source_hash=?,
				email_verified=1
				WHERE id=?`,
				uidArg,
				title,
				description, description,
				startTime, endTime,
				locationID, locationID,
				isCancelled,
				workshopDifficulty, workshopDifficulty,
				urlVal(url), urlVal(url),
				slmArg,
				pricingArg, pricingArg,
				fsArg,
				orgIDArg,
				previousStartTimeArg,
				attendanceMode, attendanceMode,
				onlineURL, onlineURL,
				ff.hash(),
				existingID,
			)
			if err != nil {
				return 0, "", "", err
			}
			checkTitleCancellation(fetchSourceID, existingID, existing.Title, title, isCancelled)
			return existingID, existingShortCode, outcomeUpdated, nil
		}

		var err error
		{
			_, err = q.Exec(
				"UPDATE events SET title=?, description=?, start_time=?, end_time=?, location_id=COALESCE(?,location_id), has_ball=?, has_workshop=?, has_festival=?, is_cancelled=?, workshop_difficulty=?, is_published=CASE WHEN ? THEN is_published ELSE ? END, url=?, source_last_modified=?, pricing=jsonb(?), organization_id=COALESCE(organization_id,?), previous_start_time=COALESCE(?,previous_start_time), attendance_mode=CASE WHEN ?!='' THEN ? ELSE attendance_mode END, online_url=CASE WHEN ?!='' THEN ? ELSE online_url END, email_verified=1 WHERE id=?",
				title, description, startTime, endTime, locIDArg, hasBall, hasWorkshop, hasFestival, isCancelled, workshopDifficulty, fetchSourceID > 0, isPublished, urlVal(url), slmArg, pricingArg, orgIDArg, previousStartTimeArg, attendanceMode, attendanceMode, onlineURL, onlineURL, existingID,
			)
		}
		if err != nil {
			return 0, "", "", err
		}
		checkTitleCancellation(fetchSourceID, existingID, existing.Title, title, isCancelled)
		return existingID, existingShortCode, outcomeUpdated, nil
	}

	var slmArg any
	if sourceLastModified > 0 {
		slmArg = sourceLastModified
	}
	// short_code is pre-computed so the INSERT is a single round-trip (no follow-up UPDATE).
	// Retry up to 5 times on the rare collision of the 4-byte random short code.
	var result sql.Result
	var shortCode string
	insChangedAt := time.Now().UTC().Unix()
	// #1865: attribute a manual insert to its creator; "admin" only when no
	// creator is known.
	insChangedBy := "admin"
	var insChangedByID, insFetchSourceID any
	if fetchSourceID > 0 {
		insChangedBy = "fetch"
		insFetchSourceID = fetchSourceID
	} else if createdByID != nil && *createdByID > 0 {
		insChangedBy = resolveDisplayNameQ(q, *createdByID)
		insChangedByID = *createdByID
	}
	for range 5 {
		shortCode, err = generateShortCode()
		if err != nil {
			return 0, "", "", err
		}
		var sourceArg any
		if source != "" {
			sourceArg = source
		}
		var createdByArg any
		if createdByID != nil {
			createdByArg = *createdByID
		}
		result, err = q.Exec(
			"INSERT INTO events (uid, title, description, start_time, end_time, location_id, has_ball, has_workshop, has_festival, is_cancelled, no_live_music, workshop_difficulty, is_published, organization_id, short_code, url, source, source_last_modified, pricing, booking_url, changed_at, changed_by, changed_by_id, fetch_source_id, food, drink, floor_condition, attributes, contact_name, contact_email, created_by_id, image_ai_generated, email_verified, timetable_tracks, reservation_requested, attendance_mode, online_url) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, jsonb(?), ?, ?, ?, ?, ?, ?, ?, ?, jsonb(?), ?, ?, ?, ?, 1, jsonb(?), ?, ?, ?)",
			uidArg, title, description, startTime, endTime, locIDArg, hasBall, hasWorkshop, hasFestival, isCancelled, noLiveMusic, workshopDifficulty, isPublished, orgIDArg, shortCode, urlVal(url), sourceArg, slmArg, pricingArg, urlVal(bookingURL), insChangedAt, insChangedBy, insChangedByID, insFetchSourceID, food, drink, floorCondition, attrsJSON(attributes), contactName, contactEmail, createdByArg, imageAIGenerated, timetableTracksArg, reservationRequested, insAttendanceMode, onlineURL,
		)
		if err == nil {
			break
		}
		if !strings.Contains(err.Error(), "short_code") {
			return 0, "", "", err
		}
	}
	if err != nil {
		return 0, "", "", err
	}
	id, _ := result.LastInsertId()
	if source != "" {
		q.Exec("UPDATE events SET source_hash = ? WHERE id = ?", feedFieldsOf(in).hash(), id)
	}
	syncEventLocationGeohash(q, int(id))
	if locationID != 0 {
		insertJunctionRow(q, "event_locations", "event_id", "location_id", int(id), locationID)
	}
	if duplicateReviewCandidateID > 0 {
		flagDuplicateReview(q, int(id), duplicateReviewCandidateID, title)
	}
	checkTitleCancellation(fetchSourceID, int(id), "", title, isCancelled)
	return int(id), shortCode, outcomeNew, nil
}

// syncEventLocationGeohash updates location_geohash on an event from its location's coordinates.
// A room without coordinates of its own uses the building's (#2187); an event
// without coordinates at all gets NULL, so a stale value never survives.
// It runs on q so that, inside a transaction, it uses the transaction's
// connection: taking a second connection from the pool while the transaction
// holds one can deadlock the pool under load (#1639).
func syncEventLocationGeohash(q querier, eventID int) {
	var lat, lng sql.NullFloat64
	if err := q.QueryRow(
		`SELECT `+evLatSQL+`, `+evLonSQL+` FROM events e `+eventLocationJoins+` WHERE e.id=?`, eventID,
	).Scan(&lat, &lng); err != nil {
		return
	}
	var gh any // NULL without coordinates
	if lat.Valid && lng.Valid {
		gh = geohashEncode(lat.Float64, lng.Float64, 7)
	}
	q.Exec("UPDATE events SET location_geohash=? WHERE id=?", gh, eventID)
}

// syncLocationEventsGeohash re-syncs location_geohash of every event held at
// locationID or in one of its rooms (#2187). Call it after a location's
// coordinates or parent changed, or after events were moved onto it.
func syncLocationEventsGeohash(q querier, locationID int) {
	rows, err := q.Query(
		`SELECT e.id FROM events e JOIN locations l ON e.location_id = l.id
		 WHERE l.id = ? OR l.parent_id = ?`, locationID, locationID)
	if err != nil {
		logging.Errorf("syncLocationEventsGeohash %d: %v", locationID, err)
		return
	}
	var ids []int
	for rows.Next() {
		var id int
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		syncEventLocationGeohash(q, id)
	}
}

// backfillEventLocationGeohash recomputes location_geohash for every event
// (migration v68, #2187): events in rooms never got one, and events whose
// location's coordinates changed kept the old value.
func backfillEventLocationGeohash(q querier) error {
	rows, err := q.Query(`SELECT e.id, ` + evLatSQL + `, ` + evLonSQL + `, COALESCE(e.location_geohash,'') FROM events e ` + eventLocationJoins)
	if err != nil {
		return err
	}
	type fix struct {
		id int
		gh any
	}
	var fixes []fix
	for rows.Next() {
		var id int
		var lat, lng sql.NullFloat64
		var cur string
		if err := rows.Scan(&id, &lat, &lng, &cur); err != nil {
			rows.Close()
			return err
		}
		var want string
		if lat.Valid && lng.Valid {
			want = geohashEncode(lat.Float64, lng.Float64, 7)
		}
		if want == cur {
			continue
		}
		if want == "" {
			fixes = append(fixes, fix{id, nil})
		} else {
			fixes = append(fixes, fix{id, want})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, f := range fixes {
		if _, err := q.Exec("UPDATE events SET location_geohash=? WHERE id=?", f.gh, f.id); err != nil {
			return err
		}
	}
	if len(fixes) > 0 {
		logging.Infof("backfillEventLocationGeohash: %d events updated", len(fixes))
	}
	return nil
}

// createEventFromRequest inserts or updates all events described by req.
// Returns (events, counts, error) tallying how many events were new/updated/unchanged.
func createEventFromRequest(q querier, req EventCreateRequest, locationID int64, isPublished bool, createdByID *int) ([]Event, ImportCounts, error) {
	syncEventTypeTags(&req.EventWriteRequest)
	var createdEvents []Event
	var counts ImportCounts

	type dateEntry struct {
		description, startTime, endTime string
	}

	var entries []dateEntry
	if len(req.Date) > 0 {
		for _, d := range req.Date {
			desc := d.Description
			if desc == "" {
				desc = req.Description
			}
			entries = append(entries, dateEntry{desc, d.StartTime, d.EndTime})
		}
	} else {
		entries = []dateEntry{{req.Description, req.StartTime, req.EndTime}}
	}

	for _, entry := range entries {
		// #2215: a *fieldError, so the create handler answers 400 naming
		// the field; imports log its text as before.
		startTime, err := parseTimeToUnix(entry.startTime)
		if err != nil {
			return nil, counts, timeFieldError("start_time", entry.startTime, err)
		}
		endTime, err := parseTimeToUnix(entry.endTime)
		if err != nil {
			return nil, counts, timeFieldError("end_time", entry.endTime, err)
		}

		id, shortCode, outcome, err := insertEvent(q, EventInput{
			Title:              req.Title,
			Description:        entry.description,
			StartTime:          startTime,
			EndTime:            endTime,
			LocationID:         locationID,
			HasBall:            req.HasBall,
			HasWorkshop:        req.HasWorkshop,
			HasFestival:        req.HasFestival,
			IsCancelled:        req.IsCancelled,
			NoLiveMusic:        req.NoLiveMusic,
			ConfirmNew:         req.CreateAnyway,
			WorkshopDifficulty: req.WorkshopDifficulty,
			BookingURL:         req.BookingURL,
			IsPublished:        isPublished,
			OrganizationID:     req.OrganizationID,
			UID:                req.UID,
			URL:                req.URL,
			Source:             req.Source,
			SourceLastModified: req.SourceLastModified,
			ICalSequence:       req.ICalSequence,
			Pricing:            req.Pricing,
			TimetableTracks:    req.TimetableTracks,
			FetchSourceID:      req.FetchSourceID,
			Food:               req.Food,
			Drink:              req.Drink,
			FloorCondition:     req.FloorCondition,
			Attributes:         req.Attributes,
			ContactName:        req.ContactName,
			ContactEmail:       req.ContactEmail,
			CreatedByID:        createdByID,
			ImageAIGenerated:   req.ImageAIGenerated,
			AttendanceMode:     req.AttendanceMode,
			OnlineURL:          req.OnlineURL,
		})
		if err != nil {
			return nil, counts, err
		}
		counts.Add(outcome)

		if len(req.Musicians) > 0 {
			if _, err := q.Exec("DELETE FROM event_musicians WHERE event_id = ?", id); err != nil {
				return nil, counts, err
			}
			if err := batchInsertPairs(q, "event_musicians", "event_id", "musician_id", id, req.Musicians); err != nil {
				return nil, counts, err
			}
		}
		if len(req.Instructors) > 0 {
			if _, err := q.Exec("DELETE FROM event_instructors WHERE event_id = ?", id); err != nil {
				return nil, counts, err
			}
			if err := batchInsertPairs(q, "event_instructors", "event_id", "instructor_id", id, req.Instructors); err != nil {
				return nil, counts, err
			}
		}
		if len(req.Dances) > 0 {
			if _, err := q.Exec("DELETE FROM event_dances WHERE event_id = ?", id); err != nil {
				return nil, counts, err
			}
			if err := batchInsertPairs(q, "event_dances", "event_id", "dance_id", id, req.Dances); err != nil {
				return nil, counts, err
			}
		}
		if err := syncEventTags(q, id, req.Tags); err != nil {
			return nil, counts, err
		}

		event, err := getEventByID(q, id)
		if err != nil {
			return nil, counts, err
		}
		event.ShortCode = shortCode
		createdEvents = append(createdEvents, event)
	}

	return createdEvents, counts, nil
}
