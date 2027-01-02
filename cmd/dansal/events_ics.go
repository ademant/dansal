package main

import (
	"fmt"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	ics "github.com/arran4/golang-ical"

	"github.com/ademant/dansal/internal/logging"
)

// addEventToCalendar appends one Event to an iCal calendar object.
func addEventToCalendar(cal *ics.Calendar, event Event) {
	vevent := cal.AddEvent(fmt.Sprintf("event-%d@go-calendar", event.ID))
	vevent.SetSummary(event.Title)
	if desc := icalDescriptionWithOnline(event.Description, event.AttendanceMode, event.OnlineURL); desc != "" {
		vevent.SetDescription(desc)
	}
	if start, err := time.Parse(time.RFC3339, event.StartTime); err == nil {
		vevent.SetProperty(ics.ComponentPropertyDtStart, start.UTC().Format("20060102T150405Z"))
	}
	if end, err := time.Parse(time.RFC3339, event.EndTime); err == nil {
		vevent.SetProperty(ics.ComponentPropertyDtEnd, end.UTC().Format("20060102T150405Z"))
	}
	if event.Location != nil && event.Location.Location != "" {
		vevent.SetLocation(event.Location.Location)
	} else if event.AttendanceMode == "online" {
		vevent.SetLocation("Online")
	}
	addICalConference(vevent, event.AttendanceMode, event.OnlineURL)
}

// addICalConference adds the RFC 7986 CONFERENCE property for an online or
// hybrid event's link (#2044).
func addICalConference(vevent *ics.VEvent, mode, onlineURL string) {
	if onlineURL == "" || (mode != "online" && mode != "mixed") {
		return
	}
	vevent.AddProperty(ics.ComponentProperty("CONFERENCE"), onlineURL,
		ics.WithValue("URI"), &ics.KeyValues{Key: "FEATURE", Value: []string{"VIDEO"}})
}

// icalDescriptionWithOnline appends the online link to the description, for
// calendar apps that ignore CONFERENCE (#2044).
func icalDescriptionWithOnline(desc, mode, onlineURL string) string {
	if onlineURL == "" || (mode != "online" && mode != "mixed") {
		return desc
	}
	line := "Online: " + onlineURL
	if desc == "" {
		return line
	}
	return desc + "\n\n" + line
}

// buildEventsCalendar assembles an ics.Calendar from events, shared by the
// text/calendar and application/calendar+json (jCal, #1153) GET response
// branches — the jCal branch just transcodes the same serialized text via
// icalTextToJCal instead of writing it out directly.
func buildEventsCalendar(events []Event) *ics.Calendar {
	cal := ics.NewCalendar()
	cal.SetMethod(ics.MethodPublish)
	for _, event := range events {
		addEventToCalendar(cal, event)
	}
	return cal
}

// eventRequestsFromICalText parses RFC 5545 calendar text into
// EventCreateRequests, writing badFormatMsg as a 400 on a parse failure or
// "No events found in iCal file" when parsing succeeds but yields nothing.
// Shared by the text/calendar and application/calendar+json (jCal, #1153)
// POST branches — the jCal branch transcodes to iCal text via
// jcalToICalText first, so both end up going through the identical
// extraction below rather than two parallel implementations.
func eventRequestsFromICalText(w http.ResponseWriter, r *http.Request, icsText, badFormatMsg string) ([]EventCreateRequest, []*ics.VEvent, bool) {
	cal, _, err := parseICalendar(strings.NewReader(icsText))
	if err != nil {
		writeError(w, badFormatMsg, http.StatusBadRequest)
		return nil, nil, false
	}
	var icalOrgID *int
	if s := r.URL.Query().Get("organization_id"); s != "" {
		if v, err2 := strconv.Atoi(s); err2 == nil {
			icalOrgID = &v
		}
	}
	requests, vevents := veventsToEventRequests(cal.Events(), icalOrgID)
	if len(requests) == 0 {
		writeError(w, "No events found in iCal file", http.StatusBadRequest)
		return nil, nil, false
	}
	return requests, vevents, true
}

// veventsToEventRequests converts parsed VEVENTs into EventCreateRequests,
// expanding RRULE occurrences and falling back to icalOrgID when a VEVENT
// has no ORGANIZER dansal recognizes.
func veventsToEventRequests(events []*ics.VEvent, icalOrgID *int) ([]EventCreateRequest, []*ics.VEvent) {
	var requests []EventCreateRequest
	var vevents []*ics.VEvent
	for _, event := range events {
		startT, err := event.GetStartAt()
		if err != nil {
			continue
		}
		endT := icalEventEnd(event, startT)
		if p := event.GetProperty(ics.ComponentPropertySummary); p == nil || p.Value == "" {
			continue
		}

		orgID := icalOrgID
		if orgID == nil {
			// Not inside a transaction here, so the shared pool is the right querier.
			var err error
			orgID, err = ensureOrgFromOrganizer(db, event)
			if err != nil {
				logging.Warnf("iCal organiser for event %q not linked: %v", event.GetProperty(ics.ComponentPropertySummary).Value, err)
				orgID = nil
			}
		}
		var isCancelled bool
		if p := event.GetProperty(ics.ComponentPropertyStatus); p != nil {
			isCancelled = p.Value == "CANCELLED"
		}
		baseUID := event.GetProperty(ics.ComponentPropertyUniqueId)
		var baseUIDStr string
		if baseUID != nil {
			baseUIDStr = baseUID.Value
		}

		// DESCRIPTION is optional (RFC 5545); a VEVENT without one used to
		// panic here.
		var description string
		if p := event.GetProperty(ics.ComponentPropertyDescription); p != nil {
			description = p.Value
		}

		occs, _ := expandRRuleOccurrences(event, startT, endT)
		if occs == nil {
			occs = [][2]time.Time{{startT, endT}}
		}

		for _, occ := range occs {
			uid := baseUIDStr
			if len(occs) > 1 && !occ[0].Equal(startT) {
				uid = fmt.Sprintf("%s_%d", baseUIDStr, occ[0].UTC().Unix())
			}
			requests = append(requests, EventCreateRequest{
				UID: uid,
				EventWriteRequest: EventWriteRequest{
					Title:          event.GetProperty(ics.ComponentPropertySummary).Value,
					Description:    description,
					StartTime:      occ[0].UTC().Format(time.RFC3339),
					EndTime:        occ[1].UTC().Format(time.RFC3339),
					IsCancelled:    isCancelled,
					Tags:           parseICalCategories(event),
					URL:            attachURL(event),
					OrganizationID: orgID,
					// parseICalLocation is the same "Apple structured location,
					// else plain LOCATION+GEO" logic this used to reimplement
					// inline — but that copy had drifted from it (missing the
					// X-STREET-ADDRESS/X-POSTAL-CODE/X-LOCALITY extraction,
					// and the LOCATION value wasn't run through
					// icalUnescapeText), #1243.
					Location: parseICalLocation(event),
				},
			})
			last := &requests[len(requests)-1]
			last.AttendanceMode, last.OnlineURL = parseICalOnline(event, &last.Location)
			vevents = append(vevents, event)
		}
	}
	return requests, vevents
}

// GET /api/v1/events.ics — public iCal feed of future published events, filterable by tag and location
func getEventsICS(w http.ResponseWriter, r *http.Request) {
	now := time.Now().Unix()
	tag := r.URL.Query().Get("tag")
	loc := r.URL.Query().Get("location")

	if checkEventListETag(w, r) {
		return
	}

	query := eventListSelect + " WHERE e.is_published = 1 AND e.start_time >= ?"
	args := []any{now}

	if tag != "" {
		query += " AND EXISTS (SELECT 1 FROM event_tags et WHERE et.event_id = e.id AND et.tag = ?)"
		args = append(args, tag)
	}
	if loc != "" {
		query += ` AND l.location LIKE ? ESCAPE '\'`
		args = append(args, "%"+escapeLike(loc)+"%")
	}

	query += " ORDER BY e.start_time ASC"

	events, err := queryEventsContext(r.Context(), db, query, args...)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	cal := ics.NewCalendar()
	cal.SetMethod(ics.MethodPublish)
	for _, event := range events {
		addEventToCalendar(cal, event)
	}

	w.Header().Set("Content-Type", "text/calendar; charset=utf-8")
	w.Header().Set("Content-Disposition", "attachment; filename=events.ics")
	w.Write([]byte(cal.Serialize()))
}

// icsDisposition builds a Content-Disposition value for a .ics download whose
// filename is derived from user/URL-controlled text (a tag or town name).
// mime.FormatMediaType quotes/encodes it correctly — a raw concatenation
// broke on spaces ("Bad Homburg") and non-ASCII ("Köln"), and it also emits a
// filename* (RFC 5987) form so non-ASCII names survive (#1974).
func icsDisposition(name string) string {
	v := mime.FormatMediaType("attachment", map[string]string{"filename": name + ".ics"})
	if v == "" { // FormatMediaType returns "" if it can't encode; fall back safely
		return `attachment; filename="download.ics"`
	}
	return v
}

// GET /api/v1/events/{id}.ics — single-event iCal download
func getEventICS(w http.ResponseWriter, r *http.Request) {
	id, err := intPathValue(r, "id")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	event, err := getEventByID(db, id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	cal := ics.NewCalendar()
	cal.SetMethod(ics.MethodPublish)
	addEventToCalendar(cal, event)
	w.Header().Set("Content-Type", "text/calendar; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="event-%d.ics"`, id))
	w.Write([]byte(cal.Serialize()))
}

// GET /api/v1/events/tag/{tag}.ics — public iCal feed of future published events for a specific tag
func getEventsByTagICS(w http.ResponseWriter, r *http.Request) {
	tag := r.PathValue("tag")
	now := time.Now().Unix()
	if checkEventListETag(w, r) {
		return
	}
	query := eventListSelect + " WHERE e.is_published = 1 AND e.start_time >= ? AND EXISTS (SELECT 1 FROM event_tags et WHERE et.event_id = e.id AND et.tag = ?) ORDER BY e.start_time ASC"
	events, err := queryEventsContext(r.Context(), db, query, now, tag)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	cal := ics.NewCalendar()
	cal.SetMethod(ics.MethodPublish)
	for _, event := range events {
		addEventToCalendar(cal, event)
	}

	w.Header().Set("Content-Type", "text/calendar; charset=utf-8")
	w.Header().Set("Content-Disposition", icsDisposition(tag))
	w.Write([]byte(cal.Serialize()))
}

// GET /api/v1/events/town/{town}.ics — public iCal feed of future published events for a specific town
func getEventsByTownICS(w http.ResponseWriter, r *http.Request) {
	town := r.PathValue("town")
	now := time.Now().Unix()
	escapedTown := "%" + escapeLike(town) + "%"
	if checkEventListETag(w, r) {
		return
	}
	// #2175: a room's events count for the building's town.
	query := eventListSelect + ` WHERE e.is_published = 1 AND e.start_time >= ? AND ` + evTownSQL + ` LIKE ? ESCAPE '\' ORDER BY e.start_time ASC`
	events, err := queryEventsContext(r.Context(), db, query, now, escapedTown)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	cal := ics.NewCalendar()
	cal.SetMethod(ics.MethodPublish)
	for _, event := range events {
		addEventToCalendar(cal, event)
	}

	w.Header().Set("Content-Type", "text/calendar; charset=utf-8")
	w.Header().Set("Content-Disposition", icsDisposition(town))
	w.Write([]byte(cal.Serialize()))
}

// icsRoutes are the paths icsRouter serves outside the mux, spelled as in
// openapi.yaml; the OpenAPI drift test adds them to the mux's patterns
// (#1970). Keep in step with the switch below.
var icsRoutes = []string{
	"GET /api/v1/events.ics",
	"GET /api/v1/events/tag/{tag}.ics",
	"GET /api/v1/events/town/{town}.ics",
	"GET /api/v1/events/{id}.ics",
}

// icsRouter wraps a handler to intercept GET requests whose path ends with ".ics".
// Go's net/http ServeMux requires wildcard segments to span the whole path segment,
// so patterns like {id}.ics are rejected at startup. This wrapper dispatches those
// paths manually before they reach the mux.
func icsRouter(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// HEAD too (#1383): the mux has no pattern for these paths, so a HEAD
		// falling through 404'd while the GET worked.
		if (r.Method != http.MethodGet && r.Method != http.MethodHead) || !strings.HasSuffix(r.URL.Path, ".ics") {
			next.ServeHTTP(w, r)
			return
		}
		p := r.URL.Path
		switch {
		case p == "/api/v1/events.ics":
			getEventsICS(w, r)
		case strings.HasPrefix(p, "/api/v1/events/tag/"):
			r.SetPathValue("tag", strings.TrimSuffix(strings.TrimPrefix(p, "/api/v1/events/tag/"), ".ics"))
			getEventsByTagICS(w, r)
		case strings.HasPrefix(p, "/api/v1/events/town/"):
			r.SetPathValue("town", strings.TrimSuffix(strings.TrimPrefix(p, "/api/v1/events/town/"), ".ics"))
			getEventsByTownICS(w, r)
		case strings.HasPrefix(p, "/api/v1/events/"):
			r.SetPathValue("id", strings.TrimSuffix(strings.TrimPrefix(p, "/api/v1/events/"), ".ics"))
			getEventICS(w, r)
		default:
			next.ServeHTTP(w, r)
		}
	})
}
