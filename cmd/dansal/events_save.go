package main

import (
	"database/sql"
	"encoding/json"
	"errors"
)

// Event writes shared by PUT (updateEvent) and PATCH (patchEvent), split out
// of the two handlers (#2418).

// eventWrite is one event row as saveEvent writes it. A nil `any` field keeps
// the stored value, and so does an empty AttendanceMode (with OnlineURL):
// PATCH passes the stored values for fields it doesn't change, PUT leaves the
// ones a form that doesn't know them must not wipe.
type eventWrite struct {
	Title, Description                      string
	Start, End                              int64
	LocationID                              any
	HasBall, HasWorkshop, HasFestival       bool
	IsCancelled, IsPublished                bool
	NoLiveMusic                             any // nil keeps
	WorkshopDifficulty, URL, BookingURL     string
	OrgID, Pricing                          any
	Availability                            string
	TicketsTotal                            int
	BookingEnabled, ReservationRequested    bool
	Food, Drink, FloorCondition, Attributes string
	ContactName, ContactEmail               string
	ImageAIGenerated                        any // nil keeps
	PreviousStart                           any // nil keeps
	AttendanceMode, OnlineURL               string
	TimetableTracks, TimetableRoomOrder     any // nil keeps
	ChangedAt                               int64
	ChangedBy                               string
	ChangedByID                             any
}

// saveEvent writes v to event id inside tx.
func saveEvent(tx *sql.Tx, id int, v eventWrite) error {
	_, err := tx.Exec(
		`UPDATE events SET title=?, description=?, start_time=?, end_time=?, location_id=?,
		 has_ball=?, has_workshop=?, has_festival=?, is_cancelled=?, no_live_music=COALESCE(?, no_live_music), is_published=?,
		 workshop_difficulty=?, url=?, booking_url=?, organization_id=?, pricing=jsonb(?),
		 availability=?, tickets_total=?, booking_enabled=?, reservation_requested=?, food=?, drink=?, floor_condition=?, attributes=jsonb(?),
		 contact_name=?, contact_email=?, image_ai_generated=COALESCE(?, image_ai_generated), changed_at=?, changed_by=?, changed_by_id=?,
		 previous_start_time=COALESCE(?,previous_start_time),
		 attendance_mode=CASE WHEN ?!='' THEN ? ELSE attendance_mode END,
		 online_url=CASE WHEN ?!='' THEN ? ELSE online_url END,
		 timetable_tracks=CASE WHEN ? IS NOT NULL THEN jsonb(?) ELSE timetable_tracks END,
		 timetable_room_order=CASE WHEN ? IS NOT NULL THEN jsonb(?) ELSE timetable_room_order END WHERE id=?`,
		v.Title, v.Description, v.Start, v.End, v.LocationID,
		v.HasBall, v.HasWorkshop, v.HasFestival, v.IsCancelled, v.NoLiveMusic, v.IsPublished,
		v.WorkshopDifficulty, urlVal(v.URL), urlVal(v.BookingURL), v.OrgID, v.Pricing,
		v.Availability, v.TicketsTotal, v.BookingEnabled, v.ReservationRequested, v.Food, v.Drink, v.FloorCondition, v.Attributes,
		v.ContactName, v.ContactEmail, v.ImageAIGenerated, v.ChangedAt, v.ChangedBy, v.ChangedByID,
		v.PreviousStart,
		v.AttendanceMode, v.AttendanceMode,
		// online_url follows the mode: given mode → its (possibly empty) link.
		v.AttendanceMode, v.OnlineURL,
		v.TimetableTracks, v.TimetableTracks, v.TimetableRoomOrder, v.TimetableRoomOrder, id,
	)
	return err
}

// eventLinks are the event's join rows; a nil list is left as it is.
type eventLinks struct {
	Musicians, Instructors, Dances *[]int
	Tags                           *[]string
}

// errLinkWrite carries the message the handlers answer with (500).
type errLinkWrite struct{ msg string }

func (e errLinkWrite) Error() string { return e.msg }

// replaceEventLinks replaces the given join rows of event id inside tx. The
// error is an errLinkWrite whose text the handler returns as is.
func replaceEventLinks(tx *sql.Tx, id int, l eventLinks) error {
	for _, p := range []struct {
		ids          *[]int
		table, other string
		what         string
	}{
		{l.Musicians, "event_musicians", "musician_id", "musicians"},
		{l.Instructors, "event_instructors", "instructor_id", "instructors"},
		{l.Dances, "event_dances", "dance_id", "dances"},
	} {
		if p.ids == nil {
			continue
		}
		if _, err := tx.Exec("DELETE FROM "+p.table+" WHERE event_id = ?", id); err != nil {
			return errLinkWrite{"failed to update " + p.what}
		}
		if err := batchInsertPairs(tx, p.table, "event_id", p.other, id, *p.ids); err != nil {
			return errLinkWrite{"failed to update " + p.what}
		}
	}
	if l.Tags != nil {
		if err := syncEventTags(tx, id, *l.Tags); err != nil {
			return errLinkWrite{"failed to update tags"}
		}
	}
	return nil
}

// setIf copies *src to *dst when the patch carries the field.
func setIf[T any](dst *T, src *T) {
	if src != nil {
		*dst = *src
	}
}

// eventRow is the stored state PATCH starts from.
type eventRow struct {
	Title, Description, URL, WorkshopDifficulty, BookingURL, Availability string
	Food, Drink, FloorCondition, ContactName, ContactEmail, Attributes    string
	Start, End                                                            int64
	HasBall, HasWorkshop, HasFestival, IsCancelled, IsPublished           bool
	BookingEnabled, ReservationRequested                                  bool
	TicketsTotal                                                          int
	OrgID, LocationID, CreatedBy                                          sql.NullInt64
	Pricing, TimetableTracks, TimetableRoomOrder                          sql.NullString
	ChangedAt                                                             int64
	AttendanceMode, OnlineURL                                             string
}

// loadEventForUpdate reads event id inside tx; sql.ErrNoRows when missing.
func loadEventForUpdate(tx *sql.Tx, id int) (eventRow, error) {
	var e eventRow
	err := tx.QueryRow(`SELECT title, description, start_time, end_time, location_id, organization_id,
		has_ball, has_workshop, has_festival, is_cancelled, is_published, COALESCE(url,''), json(pricing),
		COALESCE(workshop_difficulty,''), COALESCE(booking_url,''), COALESCE(availability,''), tickets_total, booking_enabled,
		COALESCE(food,''), COALESCE(drink,''), COALESCE(floor_condition,''), COALESCE(json(attributes),'{}'),
		COALESCE(contact_name,''), COALESCE(contact_email,''), created_by_id, COALESCE(changed_at,0), json(timetable_tracks), json(timetable_room_order),
		COALESCE(reservation_requested,0), COALESCE(attendance_mode,'offline'), COALESCE(online_url,'')
		FROM events WHERE id=?`, id).Scan(
		&e.Title, &e.Description, &e.Start, &e.End, &e.LocationID, &e.OrgID,
		&e.HasBall, &e.HasWorkshop, &e.HasFestival, &e.IsCancelled, &e.IsPublished, &e.URL, &e.Pricing,
		&e.WorkshopDifficulty, &e.BookingURL, &e.Availability, &e.TicketsTotal, &e.BookingEnabled,
		&e.Food, &e.Drink, &e.FloorCondition, &e.Attributes,
		&e.ContactName, &e.ContactEmail, &e.CreatedBy, &e.ChangedAt, &e.TimetableTracks, &e.TimetableRoomOrder,
		&e.ReservationRequested, &e.AttendanceMode, &e.OnlineURL,
	)
	return e, err
}

// validateEventPatch checks what the patch alone decides. A *fieldError
// names the field; any other error is a plain 400 message.
func validateEventPatch(req *EventMergePatchRequest) error {
	if req.NoLiveMusic != nil && *req.NoLiveMusic && req.Musicians != nil && len(*req.Musicians) > 0 {
		return errNoLiveMusicWithMusicians
	}
	if req.Title != nil && *req.Title == "" {
		return &fieldError{Field: "title", Code: fieldRequired, Msg: "title is required"}
	}
	if req.Tags != nil {
		if err := validateTags(*req.Tags); err != nil {
			return errors.New("invalid tag: " + err.Error())
		}
	}
	if req.Food != nil && !validFood(*req.Food) {
		return errors.New("invalid food value")
	}
	if req.Drink != nil && !validDrink(*req.Drink) {
		return errors.New("invalid drink value")
	}
	if req.FloorCondition != nil && !validFloorCondition(*req.FloorCondition) {
		return errors.New("invalid floor_condition value")
	}
	if req.AttendanceMode != nil && *req.AttendanceMode == "" {
		return errors.New("invalid attendance_mode value (offline, online or mixed)")
	}
	return nil
}

// patchOrgID is the org the event ends up in: the patch's, else the stored one.
func patchOrgID(row eventRow, req *EventMergePatchRequest) sql.NullInt64 {
	if req.OrganizationID != nil {
		return sql.NullInt64{Int64: int64(*req.OrganizationID), Valid: true}
	}
	return row.OrgID
}

// applyEventPatch merges req into the stored row (pure). Errors as in
// validateEventPatch.
func applyEventPatch(row eventRow, req *EventMergePatchRequest) (eventWrite, error) {
	e := row
	if req.Title != nil {
		e.Title = decodeHTMLEntities(*req.Title)
	}
	if req.Description != nil {
		e.Description = decodeHTMLEntities(*req.Description)
	}
	if req.StartTime != nil {
		start, err := parseTimeToUnix(*req.StartTime)
		if err != nil {
			fe := timeFieldError("start_time", *req.StartTime, err)
			return eventWrite{}, &fieldError{Field: fe.Field, Code: fe.Code, Msg: "invalid start_time: " + err.Error()}
		}
		e.Start = start
	}
	if req.EndTime != nil {
		end, fe := parseEndTime(*req.EndTime, e.Start)
		if fe != nil {
			return eventWrite{}, fe
		}
		e.End = end
	}
	setIf(&e.HasBall, req.HasBall)
	setIf(&e.HasWorkshop, req.HasWorkshop)
	setIf(&e.HasFestival, req.HasFestival)
	setIf(&e.WorkshopDifficulty, req.WorkshopDifficulty)
	setIf(&e.IsCancelled, req.IsCancelled)
	setIf(&e.IsPublished, req.IsPublished)
	setIf(&e.URL, req.URL)
	setIf(&e.BookingURL, req.BookingURL)
	setIf(&e.Availability, req.Availability)
	setIf(&e.TicketsTotal, req.TicketsTotal)
	setIf(&e.BookingEnabled, req.BookingEnabled)
	setIf(&e.ReservationRequested, req.ReservationRequested)
	setIf(&e.Food, req.Food)
	setIf(&e.Drink, req.Drink)
	setIf(&e.FloorCondition, req.FloorCondition)
	setIf(&e.ContactName, req.ContactName)
	setIf(&e.ContactEmail, req.ContactEmail)
	setIf(&e.AttendanceMode, req.AttendanceMode)
	setIf(&e.OnlineURL, req.OnlineURL)
	if msg := normalizeAttendance(&e.AttendanceMode, &e.OnlineURL); msg != "" {
		return eventWrite{}, errors.New(msg)
	}
	if req.Attributes != nil {
		e.Attributes = attrsJSON(*req.Attributes)
	}

	v := eventWrite{
		Title: e.Title, Description: e.Description, Start: e.Start, End: e.End,
		HasBall: e.HasBall, HasWorkshop: e.HasWorkshop, HasFestival: e.HasFestival,
		IsCancelled: e.IsCancelled, IsPublished: e.IsPublished,
		WorkshopDifficulty: e.WorkshopDifficulty, URL: e.URL, BookingURL: e.BookingURL,
		Availability: e.Availability, TicketsTotal: e.TicketsTotal,
		BookingEnabled: e.BookingEnabled, ReservationRequested: e.ReservationRequested,
		Food: e.Food, Drink: e.Drink, FloorCondition: e.FloorCondition, Attributes: e.Attributes,
		ContactName: e.ContactName, ContactEmail: e.ContactEmail,
		AttendanceMode: e.AttendanceMode, OnlineURL: e.OnlineURL,
	}
	if req.NoLiveMusic != nil {
		v.NoLiveMusic = boolToInt(*req.NoLiveMusic)
	}
	if req.LocationID != nil {
		if *req.LocationID > 0 {
			v.LocationID = *req.LocationID
		}
	} else if row.LocationID.Valid {
		v.LocationID = row.LocationID.Int64
	}
	v.Pricing = patchJSONArg(req.Pricing != nil, req.Pricing, row.Pricing)
	if req.TimetableTracks != nil {
		v.TimetableTracks = patchJSONArg(true, *req.TimetableTracks, row.TimetableTracks)
	} else {
		v.TimetableTracks = patchJSONArg(false, nil, row.TimetableTracks)
	}
	if req.TimetableRoomOrder != nil {
		v.TimetableRoomOrder = patchJSONArg(true, *req.TimetableRoomOrder, row.TimetableRoomOrder)
	} else {
		v.TimetableRoomOrder = patchJSONArg(false, nil, row.TimetableRoomOrder)
	}
	if org := patchOrgID(row, req); org.Valid {
		v.OrgID = org.Int64
	}
	if isReschedule(row.Start, v.Start, row.IsPublished, row.IsCancelled) {
		v.PreviousStart = row.Start
	}
	return v, nil
}

// patchJSONArg is the JSON argument for a jsonb column: the patch value when
// given, else the stored text, else nil.
func patchJSONArg(given bool, val any, stored sql.NullString) any {
	if given {
		if b, err := json.Marshal(val); err == nil {
			return string(b)
		}
		return nil
	}
	if stored.Valid && stored.String != "" {
		return stored.String
	}
	return nil
}
