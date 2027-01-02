package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ademant/dansal/internal/logging"
	ics "github.com/arran4/golang-ical"
)

// stampEvent stamps changed_at/changed_by on an event without notifying
// webhook subscribers — for callers that emit a more specific event type
// themselves (e.g. cancel).
func stampEvent(eventID, callerID int) {
	by := changedBySystem
	if callerID > 0 {
		by = resolveDisplayName(callerID)
	}
	db.Exec("UPDATE events SET changed_at=?, changed_by=? WHERE id=?",
		time.Now().UTC().Unix(), by, eventID)
}

// changedBySystem is changed_by for an automatic change with no person
// behind it (callerID 0, e.g. a fediverse photo). It does not count as a
// manual edit for the import (#2394, personEditedSQL).
const changedBySystem = "system"

// touchEvent stamps changed_at/changed_by on an event after a sub-resource
// mutation and notifies webhook subscribers (#1370, event.update). It is the
// central post-mutation hook, so every caller gets webhook coverage for free.
func touchEvent(eventID, callerID int) {
	stampEvent(eventID, callerID)
	go emitEventWebhook(eventID, "update", callerID)
}

// emitEventStateWebhooks emits publish/cancel for the transitions that
// happened in a full/partial event update, or a plain update when neither did.
func emitEventStateWebhooks(eventID int, wasPublished, wasCancelled, nowPublished, nowCancelled bool, actorID int) {
	emitted := false
	if !wasPublished && nowPublished {
		go emitEventWebhook(eventID, "publish", actorID)
		emitted = true
	}
	if !wasCancelled && nowCancelled {
		go emitEventWebhook(eventID, "cancel", actorID)
		emitted = true
	}
	if !emitted {
		go emitEventWebhook(eventID, "update", actorID)
	}
}

// withinDeletionDeadline reports whether event's CreatedAt/StartTime are
// still inside the non-admin deletion window (see eventDeletionDeadline).
func withinDeletionDeadline(event Event) bool {
	createdUnix, err := parseTimeToUnix(event.CreatedAt)
	if err != nil {
		return false
	}
	startUnix, err := parseTimeToUnix(event.StartTime)
	if err != nil {
		return false
	}
	deadline := eventDeletionDeadline(time.Unix(createdUnix, 0), time.Unix(startUnix, 0))
	return !time.Now().After(deadline)
}

// nextChangedAt is the changed_at of an edit. It is the event's ETag, in whole
// seconds, so a second edit within one second must still move it.
func nextChangedAt(previous int64) int64 {
	return max(time.Now().Unix(), previous+1)
}

// POST /api/v1/events
func createEvent(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	callerID, callerRole := callerFromRequest(r)
	isPublished := callerRole == RoleUser || callerRole == RoleAdmin || callerRole == RolePublisher

	contentType := r.Header.Get("Content-Type")
	var requests []EventCreateRequest
	var vevents []*ics.VEvent

	if contentType == "application/json" {
		body, ok := readBodyOrError(w, r)
		if !ok {
			return
		}
		var arrayReqs []EventCreateRequest
		if err := json.Unmarshal(body, &arrayReqs); err == nil && len(arrayReqs) > 0 && arrayReqs[0].Title != "" {
			requests = arrayReqs
		} else {
			var singleReq EventCreateRequest
			if err := json.Unmarshal(body, &singleReq); err != nil {
				writeError(w, "Invalid JSON: must be a single event object or array of events", http.StatusBadRequest)
				return
			}
			requests = []EventCreateRequest{singleReq}
		}
	} else if contentType == "text/calendar" {
		body, ok := readBodyOrError(w, r)
		if !ok {
			return
		}
		reqs, ves, ok2 := eventRequestsFromICalText(w, r, string(body), "Invalid iCal format")
		if !ok2 {
			return
		}
		requests, vevents = reqs, ves
	} else if contentType == "application/calendar+json" {
		body, ok := readBodyOrError(w, r)
		if !ok {
			return
		}
		icsText, err := jcalToICalText(body)
		if err != nil {
			writeError(w, "Invalid jCal format: "+err.Error(), http.StatusBadRequest)
			return
		}
		reqs, ves, ok2 := eventRequestsFromICalText(w, r, icsText, "Invalid jCal format")
		if !ok2 {
			return
		}
		requests, vevents = reqs, ves
	} else {
		writeError(w, "Content-Type must be application/json, text/calendar, or application/calendar+json", http.StatusUnsupportedMediaType)
		return
	}

	// syncEventTypeTags is not called here — createEventFromRequest already
	// calls it per-request (#1015), and nothing between here and that call
	// depends on the synced tags/booleans.
	for _, req := range requests {
		if !validFood(req.Food) {
			writeError(w, "invalid food value", http.StatusBadRequest)
			return
		}
		if !validDrink(req.Drink) {
			writeError(w, "invalid drink value", http.StatusBadRequest)
			return
		}
		if !validFloorCondition(req.FloorCondition) {
			writeError(w, "invalid floor_condition value", http.StatusBadRequest)
			return
		}
	}
	for i := range requests {
		if msg := normalizeAttendance(&requests[i].AttendanceMode, &requests[i].OnlineURL); msg != "" {
			writeError(w, msg, http.StatusBadRequest)
			return
		}
	}

	if callerRole != RoleAdmin {
		checked := make(map[int]bool)
		for _, req := range requests {
			if req.OrganizationID == nil {
				writeError(w, "organization_id is required", http.StatusBadRequest)
				return
			}
			orgID := *req.OrganizationID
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

	tx, err := db.Begin()
	if err != nil {
		writeInternalError(w, err)
		return
	}
	defer tx.Rollback()

	var allCreatedEvents []Event
	// Feed images are fetched after the commit (#1708), not inside the transaction.
	type pendingImage struct {
		eventID int
		vevent  *ics.VEvent
	}
	var pendingImages []pendingImage
	var totalCounts ImportCounts
	for i, req := range requests {
		if req.NoLiveMusic && len(req.Musicians) > 0 {
			writeError(w, errNoLiveMusicWithMusicians.Error(), http.StatusBadRequest)
			return
		}
		locationID, err := resolveLocationID(tx, req.LocationID, req.Location)
		if err != nil {
			writeInternalError(w, err)
			return
		}

		reqIsPublished := isPublished
		if req.IsPublished != nil {
			reqIsPublished = *req.IsPublished
		}
		createdEvents, counts, err := createEventFromRequest(tx, req, locationID, reqIsPublished, &callerID)
		if err != nil {
			var dup *duplicateURLError
			if errors.As(err, &dup) {
				writeDuplicateURLConflict(w, dup, callerID, callerRole)
				return
			}
			if writeFieldErr(w, err) {
				return
			}
			writeInternalError(w, err)
			return
		}
		totalCounts.Merge(counts)
		allCreatedEvents = append(allCreatedEvents, createdEvents...)
		if i < len(vevents) {
			for _, ev := range createdEvents {
				pendingImages = append(pendingImages, pendingImage{eventID: ev.ID, vevent: vevents[i]})
			}
		}
	}

	if err := tx.Commit(); err != nil {
		writeInternalError(w, err)
		return
	}
	for _, p := range pendingImages {
		attachImagesFromICalEvent(r.Context(), p.eventID, p.vevent)
	}

	webhookAction := "update"
	if totalCounts.AllNew() {
		webhookAction = "create"
	}
	for _, ev := range allCreatedEvents {
		go emitEventWebhook(ev.ID, webhookAction, callerID)
	}

	if totalCounts.AllNew() {
		if len(allCreatedEvents) == 1 {
			w.Header().Set("Location", fmt.Sprintf("/api/v1/events/%d", allCreatedEvents[0].ID))
		}
		w.WriteHeader(http.StatusCreated)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	json.NewEncoder(w).Encode(allCreatedEvents)
}

// requireExistingOrgMember writes a 403 and returns false unless callerID is
// a member of the org referenced by existingOrgID (existingOrgID being unset
// is always denied — an org-less event isn't "your org's event"). This is
// the single check duplicated (with only variable names differing) across
// event/location/image/suggestion handlers; requireEventOrg builds on it for
// handlers that also need to validate a target org (#1007).
func requireExistingOrgMember(w http.ResponseWriter, callerID int, existingOrgID sql.NullInt64) bool {
	return requireExistingOrgMemberQ(db, w, callerID, existingOrgID)
}

func requireExistingOrgMemberQ(q querier, w http.ResponseWriter, callerID int, existingOrgID sql.NullInt64) bool {
	if !existingOrgID.Valid || !isOrgMemberQ(q, callerID, int(existingOrgID.Int64)) {
		writeError(w, "Forbidden", http.StatusForbidden)
		return false
	}
	return true
}

// requireEventOrg enforces the standard event-mutation access rule that
// recurred, copy-pasted, across updateEvent/patchEvent and others (#1007):
// admin is unrestricted; a publisher/user who belongs to the event's
// current org may keep editing it, and — unless requireTarget is false —
// must also belong to targetOrgID, the org they want the event to end up
// in after this request.
//
// An event with no current org at all is treated as unclaimed rather than
// admin-only (#1275), but *only* when the caller is actively naming a
// target org to claim it into (targetOrgID != nil): the current-org
// membership check is skipped and the caller only needs to belong to
// targetOrgID, so an org member can self-serve claim one of "their"
// unassigned feed-imported events instead of needing an admin for every
// single one. When no target org is named at all — timetableAuthCheck's
// call, which has no target-org concept and always passes targetOrgID =
// nil; or a PUT that simply omits organization_id — an org-less event
// stays untouchable by non-admins exactly as before #1275: there's
// nothing to claim it into, so nothing to check membership of. An event
// that already belongs to a *different* org is unaffected either way —
// that still denies exactly as before.
func requireEventOrg(w http.ResponseWriter, role string, callerID int, existingOrgID sql.NullInt64, targetOrgID *int, requireTarget bool) bool {
	return requireEventOrgQ(db, w, role, callerID, existingOrgID, targetOrgID, requireTarget)
}

// requireEventOrgQ is requireEventOrg through q, for callers inside a transaction.
func requireEventOrgQ(q querier, w http.ResponseWriter, role string, callerID int, existingOrgID sql.NullInt64, targetOrgID *int, requireTarget bool) bool {
	if role == RoleAdmin {
		return true
	}
	if existingOrgID.Valid || targetOrgID == nil {
		if !requireExistingOrgMemberQ(q, w, callerID, existingOrgID) {
			return false
		}
	}
	if targetOrgID == nil {
		if !requireTarget {
			return true
		}
		writeError(w, "Forbidden: not a member of the target organisation", http.StatusForbidden)
		return false
	}
	if !isOrgMemberQ(q, callerID, *targetOrgID) {
		writeError(w, "Forbidden: not a member of the target organisation", http.StatusForbidden)
		return false
	}
	return true
}

// PUT /api/v1/events/{id} — full event update
func updateEvent(w http.ResponseWriter, r *http.Request) {
	callerID, userRole := callerFromRequest(r)
	if !requireRole(w, userRole, RoleAdmin, RoleUser, RolePublisher) {
		return
	}
	id, ok := requireIntPathValue(w, r, "id", "invalid id")
	if !ok {
		return
	}

	var req EventWriteRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.NoLiveMusic && len(req.Musicians) > 0 {
		writeError(w, errNoLiveMusicWithMusicians.Error(), http.StatusBadRequest)
		return
	}
	if req.Title == "" {
		writeFieldError(w, "title", fieldRequired, "title is required", http.StatusBadRequest)
		return
	}
	req.Title = decodeHTMLEntities(req.Title)
	req.Description = decodeHTMLEntities(req.Description)
	if err := validateTags(req.Tags); err != nil {
		writeError(w, "invalid tag: "+err.Error(), http.StatusBadRequest)
		return
	}
	if !validFood(req.Food) {
		writeError(w, "invalid food value", http.StatusBadRequest)
		return
	}
	if !validDrink(req.Drink) {
		writeError(w, "invalid drink value", http.StatusBadRequest)
		return
	}
	if !validFloorCondition(req.FloorCondition) {
		writeError(w, "invalid floor_condition value", http.StatusBadRequest)
		return
	}
	if msg := normalizeAttendance(&req.AttendanceMode, &req.OnlineURL); msg != "" {
		writeError(w, msg, http.StatusBadRequest)
		return
	}

	// The access check, If-Match and the write see one state (#2412): the
	// transaction takes the write lock here, so every read goes through tx.
	changedByUser := resolveDisplayName(callerID)
	tx, err := db.Begin()
	if err != nil {
		writeInternalError(w, err)
		return
	}
	defer tx.Rollback()

	var existingOrgID sql.NullInt64
	var existingCreatedBy sql.NullInt64
	var existingStartTime, existingChangedAt int64
	var existingIsPublished, existingIsCancelled bool
	if err := tx.QueryRow("SELECT organization_id, created_by_id, start_time, is_published, is_cancelled, COALESCE(changed_at,0) FROM events WHERE id = ?", id).Scan(
		&existingOrgID, &existingCreatedBy, &existingStartTime, &existingIsPublished, &existingIsCancelled, &existingChangedAt,
	); err == sql.ErrNoRows {
		writeError(w, "Event not found", http.StatusNotFound)
		return
	} else if err != nil {
		writeInternalError(w, err)
		return
	}
	if !requireEventOrgQ(tx, w, userRole, callerID, existingOrgID, req.OrganizationID, userRole != RolePublisher) {
		return
	}
	if checkIfMatchConflict(w, r, existingChangedAt) {
		return
	}

	startTime, err := parseTimeToUnix(req.StartTime)
	if err != nil {
		fe := timeFieldError("start_time", req.StartTime, err)
		writeFieldError(w, fe.Field, fe.Code, "invalid start_time: "+err.Error(), http.StatusBadRequest)
		return
	}
	endTime, fe := parseEndTime(req.EndTime, startTime)
	if fe != nil {
		writeFieldError(w, fe.Field, fe.Code, fe.Msg, http.StatusBadRequest)
		return
	}

	syncEventTypeTags(&req)

	locationID, err := resolveLocationID(tx, req.LocationID, req.Location)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	var locationIDArg any
	if locationID > 0 {
		locationIDArg = locationID
	}

	var pricingArg any
	if req.Pricing != nil {
		if b, err := json.Marshal(req.Pricing); err == nil {
			pricingArg = string(b)
		}
	}
	// timetable_tracks (#1174): PUT is a full-resource replace for most
	// fields, but a plain []TimetableTrack here can't distinguish "the
	// caller omitted this field" from "clear back to default" — unlike
	// Pricing's *Pricing. Only overwrite when the request actually carries
	// tracks, so an ordinary event-edit-form PUT that knows nothing about
	// tracks can't silently wipe an organizer's custom palette.
	var timetableTracksArg any
	if len(req.TimetableTracks) > 0 {
		if b, err := json.Marshal(req.TimetableTracks); err == nil {
			timetableTracksArg = string(b)
		}
	}
	// timetable_room_order (#1278): same "only overwrite when explicitly
	// carried" semantics as timetable_tracks above — an ordinary PUT that
	// knows nothing about room order must not wipe a saved drag order.
	var timetableRoomOrderArg any
	if len(req.TimetableRoomOrder) > 0 {
		if b, err := json.Marshal(req.TimetableRoomOrder); err == nil {
			timetableRoomOrderArg = string(b)
		}
	}
	var orgIDArg any
	if req.OrganizationID != nil {
		orgIDArg = *req.OrganizationID
	}

	var callerIDArg any
	if callerID > 0 {
		callerIDArg = callerID
	}
	var previousStartTimeArg any
	if isReschedule(existingStartTime, startTime, existingIsPublished, existingIsCancelled) {
		previousStartTimeArg = existingStartTime
	}

	if _, err := tx.Exec(
		`UPDATE events SET title=?, description=?, start_time=?, end_time=?, location_id=?,
		 has_ball=?, has_workshop=?, has_festival=?, is_cancelled=?, no_live_music=?, is_published=?,
		 workshop_difficulty=?, url=?, booking_url=?, organization_id=?, pricing=jsonb(?),
		 availability=?, tickets_total=?, booking_enabled=?, reservation_requested=?, food=?, drink=?, floor_condition=?, attributes=jsonb(?),
		 contact_name=?, contact_email=?, image_ai_generated=?, changed_at=?, changed_by=?, changed_by_id=?,
		 previous_start_time=COALESCE(?,previous_start_time),
		 attendance_mode=CASE WHEN ?!='' THEN ? ELSE attendance_mode END,
		 online_url=CASE WHEN ?!='' THEN ? ELSE online_url END,
		 timetable_tracks=CASE WHEN ? IS NOT NULL THEN jsonb(?) ELSE timetable_tracks END,
		 timetable_room_order=CASE WHEN ? IS NOT NULL THEN jsonb(?) ELSE timetable_room_order END WHERE id=?`,
		req.Title, req.Description, startTime, endTime, locationIDArg,
		req.HasBall, req.HasWorkshop, req.HasFestival, req.IsCancelled, req.NoLiveMusic, req.IsPublished,
		req.WorkshopDifficulty, urlVal(req.URL), urlVal(req.BookingURL), orgIDArg, pricingArg,
		req.Availability, req.TicketsTotal, req.BookingEnabled, req.ReservationRequested, req.Food, req.Drink, req.FloorCondition, attrsJSON(req.Attributes),
		req.ContactName, req.ContactEmail, req.ImageAIGenerated, nextChangedAt(existingChangedAt), changedByUser, callerIDArg,
		previousStartTimeArg, req.AttendanceMode, req.AttendanceMode,
		// online_url follows the mode: given mode → its (possibly empty) link.
		req.AttendanceMode, req.OnlineURL,
		timetableTracksArg, timetableTracksArg, timetableRoomOrderArg, timetableRoomOrderArg, id,
	); err != nil {
		writeInternalError(w, err)
		return
	}

	if _, err := tx.Exec("DELETE FROM event_musicians WHERE event_id = ?", id); err != nil {
		writeError(w, "failed to update musicians", http.StatusInternalServerError)
		return
	}
	if err := batchInsertPairs(tx, "event_musicians", "event_id", "musician_id", id, req.Musicians); err != nil {
		writeError(w, "failed to update musicians", http.StatusInternalServerError)
		return
	}
	if _, err := tx.Exec("DELETE FROM event_instructors WHERE event_id = ?", id); err != nil {
		writeError(w, "failed to update instructors", http.StatusInternalServerError)
		return
	}
	if err := batchInsertPairs(tx, "event_instructors", "event_id", "instructor_id", id, req.Instructors); err != nil {
		writeError(w, "failed to update instructors", http.StatusInternalServerError)
		return
	}
	if _, err := tx.Exec("DELETE FROM event_dances WHERE event_id = ?", id); err != nil {
		writeError(w, "failed to update dances", http.StatusInternalServerError)
		return
	}
	if err := batchInsertPairs(tx, "event_dances", "event_id", "dance_id", id, req.Dances); err != nil {
		writeError(w, "failed to update dances", http.StatusInternalServerError)
		return
	}
	if err := syncEventTags(tx, id, req.Tags); err != nil {
		writeError(w, "failed to update tags", http.StatusInternalServerError)
		return
	}

	syncEventLocationGeohash(tx, id)
	if err := tx.Commit(); err != nil {
		writeInternalError(w, err)
		return
	}
	recheckDuplicatePair(db, id) // #1427: a by-hand fix of date/room/venue resolves the flag

	event, err := getEventByID(db, id)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	if musicians, err := fetchEventMusicians(id); err == nil {
		event.Musicians = musicians
	}
	if instructors, err := fetchEventInstructors(id); err == nil {
		event.Instructors = instructors
	}
	if timetable, err := fetchTimetable(db, id); err == nil {
		event.Timetable = timetable
	}

	emitEventStateWebhooks(id, existingIsPublished, existingIsCancelled, event.IsPublished, event.IsCancelled, callerID)
	writeJSON(w, event)
}

// PATCH /api/v1/events/{id} — partial event update (RFC 7396 JSON Merge Patch)
func patchEvent(w http.ResponseWriter, r *http.Request) {
	if ct := r.Header.Get("Content-Type"); ct != "application/merge-patch+json" {
		writeError(w, "PATCH requires Content-Type: application/merge-patch+json", http.StatusUnsupportedMediaType)
		return
	}
	callerID, userRole := callerFromRequest(r)
	if !requireRole(w, userRole, RoleAdmin, RoleUser, RolePublisher) {
		return
	}
	id, ok := requireIntPathValue(w, r, "id", "invalid id")
	if !ok {
		return
	}

	var req EventMergePatchRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.NoLiveMusic != nil && *req.NoLiveMusic && req.Musicians != nil && len(*req.Musicians) > 0 {
		writeError(w, errNoLiveMusicWithMusicians.Error(), http.StatusBadRequest)
		return
	}
	if req.Title != nil && *req.Title == "" {
		writeFieldError(w, "title", fieldRequired, "title is required", http.StatusBadRequest)
		return
	}
	if req.Tags != nil {
		if err := validateTags(*req.Tags); err != nil {
			writeError(w, "invalid tag: "+err.Error(), http.StatusBadRequest)
			return
		}
	}
	if req.Food != nil && !validFood(*req.Food) {
		writeError(w, "invalid food value", http.StatusBadRequest)
		return
	}
	if req.Drink != nil && !validDrink(*req.Drink) {
		writeError(w, "invalid drink value", http.StatusBadRequest)
		return
	}
	if req.FloorCondition != nil && !validFloorCondition(*req.FloorCondition) {
		writeError(w, "invalid floor_condition value", http.StatusBadRequest)
		return
	}
	if req.AttendanceMode != nil && *req.AttendanceMode == "" {
		writeError(w, "invalid attendance_mode value (offline, online or mixed)", http.StatusBadRequest)
		return
	}

	// The access check, If-Match and the write see one state (#2412): the
	// transaction takes the write lock here, so every read goes through tx.
	changedByUser := resolveDisplayName(callerID)
	tx, err := db.Begin()
	if err != nil {
		writeInternalError(w, err)
		return
	}
	defer tx.Rollback()

	var (
		title, description, url, workshopDifficulty, bookingURL, availability string
		food, drink, floorCondition, contactName, contactEmail, attrsRaw      string
		startUnix, endUnix                                                    int64
		hasBall, hasWorkshop, hasFestival, isCancelled, isPublished           bool
		bookingEnabled, reservationRequested                                  bool
		ticketsTotal                                                          int
		existingOrgID, existingLocationID                                     sql.NullInt64
		existingCreatedBy                                                     sql.NullInt64
		pricingRaw                                                            sql.NullString
		ttTracksRaw                                                           sql.NullString
		ttRoomOrderRaw                                                        sql.NullString
		existingChangedAt                                                     int64
		attendanceMode, onlineURL                                             string
	)
	err = tx.QueryRow(`SELECT title, description, start_time, end_time, location_id, organization_id,
		has_ball, has_workshop, has_festival, is_cancelled, is_published, COALESCE(url,''), json(pricing),
		COALESCE(workshop_difficulty,''), COALESCE(booking_url,''), COALESCE(availability,''), tickets_total, booking_enabled,
		COALESCE(food,''), COALESCE(drink,''), COALESCE(floor_condition,''), COALESCE(json(attributes),'{}'),
		COALESCE(contact_name,''), COALESCE(contact_email,''), created_by_id, COALESCE(changed_at,0), json(timetable_tracks), json(timetable_room_order),
		COALESCE(reservation_requested,0), COALESCE(attendance_mode,'offline'), COALESCE(online_url,'')
		FROM events WHERE id=?`, id).Scan(
		&title, &description, &startUnix, &endUnix, &existingLocationID, &existingOrgID,
		&hasBall, &hasWorkshop, &hasFestival, &isCancelled, &isPublished, &url, &pricingRaw,
		&workshopDifficulty, &bookingURL, &availability, &ticketsTotal, &bookingEnabled,
		&food, &drink, &floorCondition, &attrsRaw,
		&contactName, &contactEmail, &existingCreatedBy, &existingChangedAt, &ttTracksRaw, &ttRoomOrderRaw,
		&reservationRequested, &attendanceMode, &onlineURL,
	)
	if !rowOr404(w, err, "Event not found") {
		return
	}
	// Captured before startUnix/isPublished/isCancelled are overwritten below by
	// the patch fields, so isReschedule can compare old vs. new start_time (#927).
	oldStartUnix, wasPublished, wasCancelled := startUnix, isPublished, isCancelled

	newOrgID := existingOrgID
	if req.OrganizationID != nil {
		newOrgID = sql.NullInt64{Int64: int64(*req.OrganizationID), Valid: true}
	}
	var newOrgIDArg *int
	if newOrgID.Valid {
		v := int(newOrgID.Int64)
		newOrgIDArg = &v
	}
	// requireTarget=true unconditionally: newOrgIDArg already resolves to the
	// existing org when the request omits organization_id, so it's only nil
	// when the event has no org at all — in which case requireEventOrg
	// (#1275) still denies here too, since with no organization_id in the
	// PATCH body there's nothing for a non-admin to claim the event into.
	if !requireEventOrgQ(tx, w, userRole, callerID, existingOrgID, newOrgIDArg, true) {
		return
	}
	if checkIfMatchConflict(w, r, existingChangedAt) {
		return
	}

	if req.NoLiveMusic != nil && *req.NoLiveMusic && req.Musicians == nil {
		var n int
		if err := tx.QueryRow("SELECT COUNT(*) FROM event_musicians WHERE event_id=?", id).Scan(&n); err != nil {
			writeInternalError(w, err)
			return
		}
		if n > 0 {
			writeError(w, errNoLiveMusicWithMusicians.Error(), http.StatusBadRequest)
			return
		}
	}

	if req.Title != nil {
		title = decodeHTMLEntities(*req.Title)
	}
	if req.Description != nil {
		description = decodeHTMLEntities(*req.Description)
	}
	if req.StartTime != nil {
		startUnix, err = parseTimeToUnix(*req.StartTime)
		if err != nil {
			fe := timeFieldError("start_time", *req.StartTime, err)
			writeFieldError(w, fe.Field, fe.Code, "invalid start_time: "+err.Error(), http.StatusBadRequest)
			return
		}
	}
	if req.EndTime != nil {
		var fe *fieldError
		if endUnix, fe = parseEndTime(*req.EndTime, startUnix); fe != nil {
			writeFieldError(w, fe.Field, fe.Code, fe.Msg, http.StatusBadRequest)
			return
		}
	}
	if req.HasBall != nil {
		hasBall = *req.HasBall
	}
	if req.HasWorkshop != nil {
		hasWorkshop = *req.HasWorkshop
	}
	if req.HasFestival != nil {
		hasFestival = *req.HasFestival
	}
	if req.WorkshopDifficulty != nil {
		workshopDifficulty = *req.WorkshopDifficulty
	}
	if req.IsCancelled != nil {
		isCancelled = *req.IsCancelled
	}
	var nlmArg any
	if req.NoLiveMusic != nil {
		nlmArg = boolToInt(*req.NoLiveMusic)
	}
	if req.IsPublished != nil {
		isPublished = *req.IsPublished
	}
	if req.URL != nil {
		url = *req.URL
	}
	if req.BookingURL != nil {
		bookingURL = *req.BookingURL
	}
	if req.Availability != nil {
		availability = *req.Availability
	}
	if req.TicketsTotal != nil {
		ticketsTotal = *req.TicketsTotal
	}
	if req.BookingEnabled != nil {
		bookingEnabled = *req.BookingEnabled
	}
	if req.ReservationRequested != nil {
		reservationRequested = *req.ReservationRequested
	}
	if req.Food != nil {
		food = *req.Food
	}
	if req.Drink != nil {
		drink = *req.Drink
	}
	if req.FloorCondition != nil {
		floorCondition = *req.FloorCondition
	}
	if req.ContactName != nil {
		contactName = *req.ContactName
	}
	if req.ContactEmail != nil {
		contactEmail = *req.ContactEmail
	}
	if req.AttendanceMode != nil {
		attendanceMode = *req.AttendanceMode
	}
	if req.OnlineURL != nil {
		onlineURL = *req.OnlineURL
	}
	if msg := normalizeAttendance(&attendanceMode, &onlineURL); msg != "" {
		writeError(w, msg, http.StatusBadRequest)
		return
	}
	if req.Attributes != nil {
		attrsRaw = attrsJSON(*req.Attributes)
	}

	var locationIDArg any
	if req.LocationID != nil {
		if *req.LocationID > 0 {
			locationIDArg = *req.LocationID
		}
	} else if existingLocationID.Valid {
		locationIDArg = existingLocationID.Int64
	}

	var pricingArg any
	if req.Pricing != nil {
		if b, err := json.Marshal(req.Pricing); err == nil {
			pricingArg = string(b)
		}
	} else if pricingRaw.Valid && pricingRaw.String != "" {
		pricingArg = pricingRaw.String
	}

	var ttTracksArg any
	if req.TimetableTracks != nil {
		if b, err := json.Marshal(*req.TimetableTracks); err == nil {
			ttTracksArg = string(b)
		}
	} else if ttTracksRaw.Valid && ttTracksRaw.String != "" {
		ttTracksArg = ttTracksRaw.String
	}

	var ttRoomOrderArg any
	if req.TimetableRoomOrder != nil {
		if b, err := json.Marshal(*req.TimetableRoomOrder); err == nil {
			ttRoomOrderArg = string(b)
		}
	} else if ttRoomOrderRaw.Valid && ttRoomOrderRaw.String != "" {
		ttRoomOrderArg = ttRoomOrderRaw.String
	}

	var orgIDArg any
	if newOrgID.Valid {
		orgIDArg = newOrgID.Int64
	}

	// syncEventTypeTags derives tags like "bal-folk"/"workshop"/"festival" from
	// the has_ball/has_workshop/has_festival booleans, so re-run it whenever
	// either the tags or any of those booleans are part of this patch.
	var tagsToSync []string
	syncTags := req.Tags != nil || req.HasBall != nil || req.HasWorkshop != nil || req.HasFestival != nil
	if syncTags {
		if req.Tags != nil {
			tagsToSync = *req.Tags
		} else {
			// syncEventTags replaces all tags: a partial list would delete some.
			if tagsToSync, err = eventTags(tx, id); err != nil {
				writeInternalError(w, err)
				return
			}
		}
		tmp := EventWriteRequest{HasBall: hasBall, HasWorkshop: hasWorkshop, HasFestival: hasFestival, Tags: tagsToSync}
		syncEventTypeTags(&tmp)
		tagsToSync = tmp.Tags
	}

	var callerIDArg any
	if callerID > 0 {
		callerIDArg = callerID
	}

	var previousStartTimeArg any
	if isReschedule(oldStartUnix, startUnix, wasPublished, wasCancelled) {
		previousStartTimeArg = oldStartUnix
	}

	if _, err := tx.Exec(
		`UPDATE events SET title=?, description=?, start_time=?, end_time=?, location_id=?,
		 has_ball=?, has_workshop=?, has_festival=?, is_cancelled=?, no_live_music=COALESCE(?, no_live_music), is_published=?,
		 workshop_difficulty=?, url=?, booking_url=?, organization_id=?, pricing=jsonb(?),
		 availability=?, tickets_total=?, booking_enabled=?, reservation_requested=?, food=?, drink=?, floor_condition=?, attributes=jsonb(?),
		 contact_name=?, contact_email=?, changed_at=?, changed_by=?, changed_by_id=?,
		 previous_start_time=COALESCE(?,previous_start_time), timetable_tracks=jsonb(?), timetable_room_order=jsonb(?),
		 attendance_mode=?, online_url=? WHERE id=?`,
		title, description, startUnix, endUnix, locationIDArg,
		hasBall, hasWorkshop, hasFestival, isCancelled, nlmArg, isPublished,
		workshopDifficulty, urlVal(url), urlVal(bookingURL), orgIDArg, pricingArg,
		availability, ticketsTotal, bookingEnabled, reservationRequested, food, drink, floorCondition, attrsRaw,
		contactName, contactEmail, nextChangedAt(existingChangedAt), changedByUser, callerIDArg,
		previousStartTimeArg, ttTracksArg, ttRoomOrderArg,
		attendanceMode, onlineURL, id,
	); err != nil {
		writeInternalError(w, err)
		return
	}

	if req.Musicians != nil {
		if _, err := tx.Exec("DELETE FROM event_musicians WHERE event_id = ?", id); err != nil {
			writeError(w, "failed to update musicians", http.StatusInternalServerError)
			return
		}
		if err := batchInsertPairs(tx, "event_musicians", "event_id", "musician_id", id, *req.Musicians); err != nil {
			writeError(w, "failed to update musicians", http.StatusInternalServerError)
			return
		}
	}
	if req.Instructors != nil {
		if _, err := tx.Exec("DELETE FROM event_instructors WHERE event_id = ?", id); err != nil {
			writeError(w, "failed to update instructors", http.StatusInternalServerError)
			return
		}
		if err := batchInsertPairs(tx, "event_instructors", "event_id", "instructor_id", id, *req.Instructors); err != nil {
			writeError(w, "failed to update instructors", http.StatusInternalServerError)
			return
		}
	}
	if req.Dances != nil {
		if _, err := tx.Exec("DELETE FROM event_dances WHERE event_id = ?", id); err != nil {
			writeError(w, "failed to update dances", http.StatusInternalServerError)
			return
		}
		if err := batchInsertPairs(tx, "event_dances", "event_id", "dance_id", id, *req.Dances); err != nil {
			writeError(w, "failed to update dances", http.StatusInternalServerError)
			return
		}
	}
	if syncTags {
		if err := syncEventTags(tx, id, tagsToSync); err != nil {
			writeError(w, "failed to update tags", http.StatusInternalServerError)
			return
		}
	}

	syncEventLocationGeohash(tx, id)
	if err := tx.Commit(); err != nil {
		writeInternalError(w, err)
		return
	}
	recheckDuplicatePair(db, id) // #1427: a by-hand fix of date/room/venue resolves the flag

	event, err := getEventByID(db, id)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	if musicians, err := fetchEventMusicians(id); err == nil {
		event.Musicians = musicians
	}
	if instructors, err := fetchEventInstructors(id); err == nil {
		event.Instructors = instructors
	}
	if timetable, err := fetchTimetable(db, id); err == nil {
		event.Timetable = timetable
	}

	emitEventStateWebhooks(id, wasPublished, wasCancelled, event.IsPublished, event.IsCancelled, callerID)
	writeJSON(w, event)
}

// POST /api/v1/events/{id}/publish — set is_published=1.
// Admin/publisher: can publish any event. Regular user: only events assigned to their org.
func publishEvent(w http.ResponseWriter, r *http.Request) {
	callerID, userRole := callerFromRequest(r)
	id := r.PathValue("id")

	if (userRole == RoleAdmin || userRole == RoleUser || userRole == RolePublisher) && !requirePublishable(w, id) {
		return
	}

	if userRole == RoleAdmin {
		// suggester_email has served its purpose (rate-limiting + the
		// verification/manage-link email) once the event is published, and the
		// privacy notice promises minimal retention — clear it here (#944).
		result, err := db.Exec("UPDATE events SET is_published=1, import_rejected=0, email_verified=1, suggester_email='' WHERE id=?", id)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		if n, _ := result.RowsAffected(); n == 0 {
			writeError(w, "Event not found", http.StatusNotFound)
			return
		}
		if eid, err := strconv.Atoi(id); err == nil {
			go emitEventWebhook(eid, "publish", callerID)
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}

	// User and publisher: must belong to the event's org.
	if userRole == RoleUser || userRole == RolePublisher {
		var orgID sql.NullInt64
		if err := db.QueryRow("SELECT organization_id FROM events WHERE id=? AND is_published=0", id).Scan(&orgID); err == sql.ErrNoRows {
			writeError(w, "Event not found", http.StatusNotFound)
			return
		} else if err != nil {
			writeInternalError(w, err)
			return
		}
		if !requireExistingOrgMember(w, callerID, orgID) {
			return
		}
		db.Exec("UPDATE events SET is_published=1, import_rejected=0, email_verified=1, suggester_email='' WHERE id=?", id)
		if eid, err := strconv.Atoi(id); err == nil {
			go emitEventWebhook(eid, "publish", callerID)
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}

	writeError(w, "Forbidden", http.StatusForbidden)
}

// Publish refusal codes (#2366).
const (
	publishVenueUnchecked = "venue_unchecked"  // the venue the suggestion/import created is unchecked
	publishDuplicate      = "duplicate_review" // flagged as a possible duplicate
)

// requirePublishable answers 409 with a field error while the event's venue
// check (#2204, venueUncheckedSQL) or a duplicate review (#1427) is open —
// both are one click to resolve, so there is no override (#2366). An
// unknown event passes: the caller answers 404 as before.
func requirePublishable(w http.ResponseWriter, id string) bool {
	var unchecked, dup int
	var dupOf sql.NullInt64
	err := db.QueryRow(`SELECT `+venueUncheckedSQL+`, COALESCE(e.needs_duplicate_review,0), e.duplicate_of_id FROM events e WHERE e.id = ?`, id).
		Scan(&unchecked, &dup, &dupOf)
	switch {
	case err != nil:
		return true
	case unchecked == 1:
		writeFieldError(w, "location_id", publishVenueUnchecked, "the venue check is open: keep or replace the new venue first", http.StatusConflict)
		return false
	case dup == 1:
		writeFieldError(w, "duplicate_of_id", publishDuplicate, "the duplicate review is open: resolve it first", http.StatusConflict)
		return false
	}
	return true
}

// POST /api/v1/events/{id}/assign-org — deprecated alias (#1380) of
// PUT /api/v1/events/{id}/organization; its body {"org_id": N} is rewritten
// to that route's {"organization_id": N}. Claiming an orphaned event works
// the same way there: requireEventOrg only checks the existing org when the
// event has one.
var assignEventOrg = deprecatedAlias("/api/v1/events/{id}/organization", func(w http.ResponseWriter, r *http.Request) {
	var req struct {
		OrgID int `json:"org_id"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.OrgID == 0 {
		writeError(w, "org_id required", http.StatusBadRequest)
		return
	}
	body, _ := json.Marshal(EventOrganizationRefRequest{OrganizationID: req.OrgID})
	r.Body = io.NopCloser(bytes.NewReader(body))
	setEventOrganizationRef(w, r)
})

// DELETE /api/v1/events/{id}
// admin: unrestricted. user/publisher: own org, and only within a shrinking
// window after creation — see eventDeletionDeadline.
func deleteEvent(w http.ResponseWriter, r *http.Request) {
	callerID, userRole := callerFromRequest(r)
	id, ok := requireIntPathValue(w, r, "id", "invalid id")
	if !ok {
		return
	}

	switch userRole {
	case RoleAdmin:
		// unrestricted
	case RoleUser, RolePublisher:
		var orgID sql.NullInt64
		var startTime int64
		var createdAt time.Time
		if err := db.QueryRow("SELECT organization_id, start_time, created_at FROM events WHERE id=?", id).Scan(&orgID, &startTime, &createdAt); err == sql.ErrNoRows {
			writeError(w, "Event not found", http.StatusNotFound)
			return
		} else if err != nil {
			writeInternalError(w, err)
			return
		}
		if !requireExistingOrgMember(w, callerID, orgID) {
			return
		}
		deadline := eventDeletionDeadline(createdAt, time.Unix(startTime, 0))
		if time.Now().After(deadline) {
			writeError(w, "Forbidden: this event can no longer be deleted, only cancelled", http.StatusForbidden)
			return
		}
	default:
		writeError(w, "Forbidden", http.StatusForbidden)
		return
	}

	n, err := hardDeleteEvent(id, callerID)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	if n == 0 {
		writeError(w, "Event not found", http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// hardDeleteEvent removes an event row and its side-effects (duplicate-review
// cleanup, tombstone, delete webhook) and returns the number of rows deleted.
// Shared by DELETE /events/{id} and the suggested-event decline (#1463).
func hardDeleteEvent(id, callerID int) (int64, error) {
	// Clear duplicate-review flags on partners of this event, but only when
	// the partner has no OTHER flagged event still pointing to it.  If three
	// events are mutually flagged and one is deleted, the remaining two may
	// still be duplicates of each other and must keep their flags.
	// The FK ON DELETE SET NULL handles duplicate_of_id itself;
	// needs_duplicate_review must be cleared explicitly.
	db.Exec(`UPDATE events
	          SET needs_duplicate_review=0, duplicate_of_id=NULL
	          WHERE duplicate_of_id=?
	            AND NOT EXISTS (
	              SELECT 1 FROM events z
	              WHERE z.duplicate_of_id = events.id
	                AND z.id != ?
	                AND z.needs_duplicate_review = 1
	            )`, id, id)

	// Capture the org before the row is gone: a delete webhook still has to
	// reach that org's publishers.
	var deletedOrg sql.NullInt64
	db.QueryRow("SELECT organization_id FROM events WHERE id=?", id).Scan(&deletedOrg)

	insertEntityTombstone("event", id)
	result, err := db.Exec("DELETE FROM events WHERE id = ?", id)
	if err != nil {
		return 0, err
	}
	n, _ := result.RowsAffected()
	if deletedOrg.Valid {
		o := int(deletedOrg.Int64)
		go dispatchEventWebhooks(id, &o, "delete", callerID)
	}
	return n, nil
}

// POST /api/v1/events/{id}/decline — decline an unpublished suggested event:
// delete it and email the suggester the admin's statement of reasons (#1442,
// DSA Art. 17). Distinct from DELETE /events/{id}: the event must still be an
// unpublished suggestion and a non-empty reason is required.
func declineEventHandler(w http.ResponseWriter, r *http.Request) {
	callerID, userRole := callerFromRequest(r)
	id, ok := requireIntPathValue(w, r, "id", "invalid id")
	if !ok {
		return
	}

	reason := ""
	if r.Body != nil {
		var rb struct {
			Reason string `json:"reason"`
		}
		json.NewDecoder(r.Body).Decode(&rb)
		reason = strings.TrimSpace(rb.Reason)
	}

	var suggesterEmail, title string
	var orgID sql.NullInt64
	var isPublished int
	err := db.QueryRow("SELECT COALESCE(suggester_email,''), COALESCE(title,''), organization_id, is_published FROM events WHERE id=?", id).
		Scan(&suggesterEmail, &title, &orgID, &isPublished)
	if !rowOr404(w, err, "Event not found") {
		return
	}
	if userRole != RoleAdmin && !requireExistingOrgMember(w, callerID, orgID) {
		return
	}
	if reason == "" {
		writeError(w, "a reason is required to decline a suggestion", http.StatusBadRequest)
		return
	}
	if isPublished != 0 {
		writeError(w, "only unpublished suggestions can be declined", http.StatusConflict)
		return
	}

	n, err := hardDeleteEvent(id, callerID)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	if n == 0 {
		writeError(w, "Event not found", http.StatusNotFound)
		return
	}
	logging.Infof("events: declined suggestion %d (title=%q) — reason=%q", id, title, reason)
	sendDeclineNotice(suggesterEmail, "Your suggested event was not published",
		"Your suggested event was reviewed and not published.", reason)
	w.WriteHeader(http.StatusNoContent)
}

// sendDeclineNotice emails a submitter the admin's statement of reasons for a
// declined submission (#1442, DSA Art. 17). Sent from a goroutine so the HTTP
// handler never blocks on SMTP; no contact address or an empty reason is a
// no-op (DSA Art. 17(2): no notice where the recipient is unknown). The SMTP
// config is captured on the calling goroutine so it stays race-free.
func sendDeclineNotice(to, subject, intro, reason string) {
	if to == "" || reason == "" {
		return
	}
	body := intro + "\n\nReason: " + reason +
		"\n\nIf you believe this decision was made in error, please contact the site administrators."
	cfg := conf().SMTP
	go func() {
		if _, err := sendEmailWithConfig(cfg, to, subject, body, false); err != nil {
			logging.Errorf("decline notice to %s: %v", to, err)
		}
	}()
}

// eventDeletionDeadline computes the last moment a non-admin org member may
// hard-delete an event. Normally that's 1 month after creation, but never
// later than 1 month before the event starts (close-in events should be
// cancelled, not deleted). When those two limits collide — the event starts
// soon after creation — a 1 week floor guarantees a minimum deletion window.
// The result is never later than the event's own start time.
func eventDeletionDeadline(createdAt, startTime time.Time) time.Time {
	deadline := createdAt.AddDate(0, 1, 0)
	if beforeStart := startTime.AddDate(0, -1, 0); beforeStart.Before(deadline) {
		deadline = beforeStart
	}
	if floor := createdAt.AddDate(0, 0, 7); deadline.Before(floor) {
		deadline = floor
	}
	if deadline.After(startTime) {
		deadline = startTime
	}
	return deadline
}

// POST /api/v1/events/{id}/cancel — set is_cancelled=1.
// admin: any event. user/publisher: own orgs.
func cancelEvent(w http.ResponseWriter, r *http.Request) {
	callerID, userRole := callerFromRequest(r)
	id, ok := requireIntPathValue(w, r, "id", "invalid id")
	if !ok {
		return
	}

	switch userRole {
	case RoleAdmin:
		// unrestricted
	case RoleUser, RolePublisher:
		orgID, err := eventOrgID(db, id)
		if !rowOr404(w, err, "Event not found") {
			return
		}
		if !requireExistingOrgMember(w, callerID, orgID) {
			return
		}
	default:
		writeError(w, "Forbidden", http.StatusForbidden)
		return
	}

	result, err := db.Exec("UPDATE events SET is_cancelled=1 WHERE id=?", id)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	if n, _ := result.RowsAffected(); n == 0 {
		writeError(w, "Event not found", http.StatusNotFound)
		return
	}
	stampEvent(id, callerID)
	go emitEventWebhook(id, "cancel", callerID)
	w.WriteHeader(http.StatusNoContent)
}

// POST /api/v1/events/{id}/clone — create an unpublished pre-filled draft from an existing event.
// Timetable times are copied; description and musician links are not.
// start_time and end_time are cleared (user fills before publishing).
func cloneEvent(w http.ResponseWriter, r *http.Request) {
	callerID, userRole := callerFromRequest(r)
	if !requireRole(w, userRole, RoleAdmin, RoleUser) {
		return
	}

	srcID, ok := requireIntPathValue(w, r, "id", "invalid id")
	if !ok {
		return
	}

	var req struct {
		TargetOrgID *int `json:"target_org_id"`
	}
	json.NewDecoder(r.Body).Decode(&req)

	// Fetch the source event.
	src, err := getEventByID(db, srcID)
	if !rowOr404(w, err, "Event not found") {
		return
	}

	// Determine target org.
	var targetOrgID *int
	if userRole == RoleAdmin {
		targetOrgID = src.OrganizationID
	} else {
		if src.OrganizationID != nil && isOrgMember(callerID, *src.OrganizationID) {
			targetOrgID = src.OrganizationID
		} else {
			// Source org is foreign — resolve from caller's memberships.
			if req.TargetOrgID != nil {
				if !isOrgMember(callerID, *req.TargetOrgID) {
					writeError(w, "Forbidden: not a member of the specified target organization", http.StatusForbidden)
					return
				}
				targetOrgID = req.TargetOrgID
			} else {
				// Auto-assign if caller has exactly one org.
				orgs := userOrgSet(callerID)
				if len(orgs) == 1 {
					for id := range orgs {
						targetOrgID = &id
					}
				} else if len(orgs) > 1 {
					writeError(w, "target_org_id is required when you belong to multiple organizations", http.StatusBadRequest)
					return
				}
			}
		}
	}

	tx, err := db.Begin()
	if err != nil {
		writeInternalError(w, err)
		return
	}
	defer tx.Rollback()

	// Build create request from source, clearing time and publish state.
	cloneReq := EventCreateRequest{
		EventWriteRequest: EventWriteRequest{
			Title:              src.Title,
			Description:        src.Description,
			HasBall:            src.HasBall,
			HasWorkshop:        src.HasWorkshop,
			HasFestival:        src.HasFestival,
			WorkshopDifficulty: src.WorkshopDifficulty,
			BookingURL:         src.BookingURL,
			Food:               src.Food,
			Drink:              src.Drink,
			FloorCondition:     src.FloorCondition,
			Attributes:         src.Attributes,
			ContactName:        src.ContactName,
			ContactEmail:       src.ContactEmail,
			OrganizationID:     targetOrgID,
		},
	}
	if src.Pricing != nil {
		cloneReq.Pricing = src.Pricing
	}
	// Custom track palette (#1174) carries over to the clone; scanEventRow
	// already substitutes the default palette when src had none of its own,
	// so this is a no-op copy-of-default in that case, not a forced override.
	cloneReq.TimetableTracks = src.TimetableTracks
	// Tags.
	cloneReq.Tags = append([]string(nil), src.Tags...)

	// Location: re-use existing location_id directly without creating a new one.
	var locationID int64
	if src.LocationID != nil {
		locationID = int64(*src.LocationID)
	}

	// Insert the clone with no start/end time (zero = not set).
	cloneID, shortCode, _, err := insertEvent(tx, EventInput{
		Title:              cloneReq.Title,
		Description:        cloneReq.Description,
		StartTime:          0, // cleared
		EndTime:            0, // cleared
		LocationID:         locationID,
		HasBall:            cloneReq.HasBall,
		HasWorkshop:        cloneReq.HasWorkshop,
		HasFestival:        cloneReq.HasFestival,
		IsCancelled:        false,
		NoLiveMusic:        src.NoLiveMusic,
		WorkshopDifficulty: cloneReq.WorkshopDifficulty,
		BookingURL:         cloneReq.BookingURL,
		IsPublished:        false,
		OrganizationID:     targetOrgID,
		UID:                "", // cleared
		URL:                cloneReq.URL,
		Source:             "", // cleared
		SourceLastModified: 0,  // cleared
		Pricing:            cloneReq.Pricing,
		TimetableTracks:    cloneReq.TimetableTracks,
		FetchSourceID:      0,
		Food:               cloneReq.Food,
		Drink:              cloneReq.Drink,
		FloorCondition:     cloneReq.FloorCondition,
		Attributes:         cloneReq.Attributes,
		ContactName:        cloneReq.ContactName,
		ContactEmail:       cloneReq.ContactEmail,
		CreatedByID:        &callerID,
		ImageAIGenerated:   false,
		AttendanceMode:     src.AttendanceMode,
		OnlineURL:          src.OnlineURL,
	})
	if err != nil {
		writeInternalError(w, err)
		return
	}

	// Copy tags.
	syncEventTags(tx, cloneID, cloneReq.Tags)

	// Copy timetable times only (no description, no musicians).
	// Read first, insert after rows is closed (#2295).
	rows, err := tx.Query("SELECT start_time, end_time FROM timetable WHERE event_id=? ORDER BY start_time", srcID)
	if err == nil {
		var slots [][2]int64
		for rows.Next() {
			var st, et int64
			if rows.Scan(&st, &et) == nil {
				slots = append(slots, [2]int64{st, et})
			}
		}
		rows.Close()
		for _, sl := range slots {
			tx.Exec("INSERT INTO timetable (event_id, start_time, end_time) VALUES (?, ?, ?)", cloneID, sl[0], sl[1])
		}
	}

	if err := tx.Commit(); err != nil {
		writeInternalError(w, err)
		return
	}

	event, err := getEventByID(db, cloneID)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	event.ShortCode = shortCode

	writeJSONStatus(w, http.StatusCreated, event)
}
