package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

type EventPrefill struct {
	Title, Description, URL, BookingURL       string
	Date, EndDate                             string
	StartTime, EndTime                        string
	Location, Address, Zipcode, Town, Country string
	HasBall, HasWorkshop, HasFestival         bool
	WorkshopDifficulty                        string
	OrgID                                     int
	LocID                                     int
	PricingType                               string
	PricingAmount                             float64
	PricingCurrency                           string
	PricingLines                              []Price
	Tags                                      []string
	DanceIDs                                  []int
	Food                                      string
	Drink                                     string
	TicketsTotal                              int
	BookingEnabled                            bool
	Timetable                                 []TimetableEntry
	CloneMode                                 bool
	OriginalDate                              string // used in clone mode to enforce date change
}

type TagOption struct {
	Slug    string
	Name    string
	Checked bool
}

type TagGroup struct {
	Category string
	Tags     []TagOption
}

// AdminEventFormData backs the unified admin_event_form.html template used
// by both the new-event and edit-event pages. IsNew gates the handful of
// fields/sections that genuinely differ (Delete, series assign-vs-create,
// import source/UID, ticket fields that the create API doesn't support yet).
type AdminEventFormData struct {
	IsNew                 bool
	Event                 Event
	Org                   *Organization
	Organizations         []Organization
	Locations             []Location
	LocOrgFirst           []Location
	LocOthers             []Location
	Musicians             []Musician
	Instructors           []Instructor
	Dances                []Dance
	SelectedDanceNames    map[string]bool
	ErrorKey              string
	ErrorDetail           string // #1421: API validation message / reference
	ErrorField, ErrorCode string // #2217: the field the API refused, marked by base.js
	ErrorRef              string
	ErrorExistingID       int   // #1637: the event a create matched; 0 if not shown
	ErrorExistingStart    int64 // #1637: its start time
	UserOrgs              []Organization
	Templates             []EventTemplate
	Series                []EventSeries
	CurrentSeries         *EventSeries
	Prefill               *EventPrefill // new-event only: clone/suggestion prefill metadata for JS
	CanDelete             bool          // whether the current user is allowed to hard-delete this event
	TimetableError        string        // raw message when the timetable failed to save (see #808 follow-up)
	IsTemplateMode        bool          // rendering /admin/templates/new or /admin/templates/{id}/edit: hide event-only fields, save as a template instead of an event
	TplID                 int           // #1086: non-zero when editing an existing template (vs. /admin/templates/new)
	TplName               string        // #1086: prefills the template name field when editing
	TplOrgID              *int          // #1086: prefills the template's owning-org field when editing

	// ImageUploadError/ImageUploadWidget (#1285): a scoped notice for a
	// failed image upload — the event itself saved fine either way.
	ImageUploadError  string
	ImageUploadWidget string

	// VenueCheck (#2204): set when the event's venue was created by its
	// suggestion and nothing else uses it; VenueOutcome is the result of the
	// last decision (used, kept, error) shown once after the redirect.
	VenueCheck *VenueCheck
	// Fill (#2221): how complete an open suggestion is; nil otherwise.
	Fill         *FillState
	VenueOutcome string
}

// eventFromPrefill synthesizes an Event from prefill data so the unified
// new/edit template can read form values uniformly via .Event.X regardless
// of mode. pf may be nil (a blank new-event form).
func eventFromPrefill(pf *EventPrefill) Event {
	ev := Event{}
	if pf == nil {
		return ev
	}
	ev.Title = pf.Title
	ev.Description = pf.Description
	ev.URL = pf.URL
	ev.BookingURL = pf.BookingURL
	ev.HasBall = pf.HasBall
	ev.HasWorkshop = pf.HasWorkshop
	ev.HasFestival = pf.HasFestival
	ev.WorkshopDifficulty = pf.WorkshopDifficulty
	if pf.Date != "" && pf.StartTime != "" {
		ev.StartTime = pf.Date + "T" + pf.StartTime + ":00"
	}
	endDate := pf.EndDate
	if endDate == "" {
		endDate = pf.Date
	}
	if endDate != "" && pf.EndTime != "" {
		ev.EndTime = endDate + "T" + pf.EndTime + ":00"
	}
	if pf.Location != "" {
		ev.Location = &Location{Location: pf.Location, Address: pf.Address, Zipcode: pf.Zipcode, Town: pf.Town, Country: pf.Country}
	}
	if pf.OrgID > 0 {
		oid := pf.OrgID
		ev.OrganizationID = &oid
	}
	if pf.LocID > 0 {
		lid := pf.LocID
		ev.LocationID = &lid
	}
	if pf.PricingType != "" && pf.PricingType != "none" {
		p := &Pricing{Type: pf.PricingType, Amount: pf.PricingAmount, Currency: pf.PricingCurrency, Prices: pf.PricingLines}
		ev.Pricing = p
	}
	ev.Tags = pf.Tags
	ev.Food = pf.Food
	ev.Drink = pf.Drink
	ev.TicketsTotal = pf.TicketsTotal
	ev.BookingEnabled = pf.BookingEnabled
	ev.Timetable = pf.Timetable
	return ev
}

// prefillFromEvent builds an EventPrefill from an existing event for clone/template use.
// Date is intentionally omitted so the user must pick a new one; time-of-day is kept.
func prefillFromEvent(ev Event) *EventPrefill {
	pf := &EventPrefill{
		Title:              ev.Title,
		Description:        ev.Description,
		URL:                ev.URL,
		BookingURL:         ev.BookingURL,
		HasBall:            ev.HasBall,
		HasWorkshop:        ev.HasWorkshop,
		HasFestival:        ev.HasFestival,
		WorkshopDifficulty: ev.WorkshopDifficulty,
		StartTime:          isoTimeStr(ev.StartTime),
		EndTime:            isoTimeStr(ev.EndTime),
		Location: func() string {
			if ev.Location != nil {
				return ev.Location.Location
			}
			return ""
		}(),
		Town: func() string {
			if ev.Location != nil {
				return ev.Location.Town
			}
			return ""
		}(),
		Country: func() string {
			if ev.Location != nil {
				return ev.Location.Country
			}
			return ""
		}(),
		Tags:         ev.Tags,
		OriginalDate: isoDateStr(ev.StartTime),
	}
	if ev.OrganizationID != nil {
		pf.OrgID = *ev.OrganizationID
	}
	if ev.LocationID != nil {
		pf.LocID = *ev.LocationID
	}
	if p := ev.Pricing; p != nil {
		pf.PricingType = p.Type
		pf.PricingAmount = p.Amount
		pf.PricingCurrency = p.Currency
		pf.PricingLines = p.Prices
	}
	return pf
}

// isoDateStr extracts "YYYY-MM-DD" from "YYYY-MM-DDTHH:MM:SS".
func isoDateStr(t string) string {
	if len(t) >= 10 {
		return t[:10]
	}
	return ""
}

// isoTimeStr extracts "HH:MM" from "YYYY-MM-DDTHH:MM:SS".
func isoTimeStr(t string) string {
	if len(t) >= 16 {
		return t[11:16]
	}
	return ""
}

func (s *server) adminEventNewPageHandler() http.HandlerFunc {
	db, client := s.db, s.client
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		bundle := client.FetchRefBundle(r.Context())
		defaultDanceIDs := loadDefaultDanceIDs()
		selected := buildSelectedDanceNamesFromIDs(defaultDanceIDs, bundle.Dances)

		token := getSessionToken(r)
		var cachedUserOrgIDs []int
		getUserOrgs := func() []int {
			if cachedUserOrgIDs != nil {
				return cachedUserOrgIDs
			}
			if su.Role == "admin" {
				for _, o := range bundle.Orgs {
					cachedUserOrgIDs = append(cachedUserOrgIDs, o.ID)
				}
			} else {
				cachedUserOrgIDs = getUserOrgIDs(r.Context(), client, su.ID, token)
			}
			return cachedUserOrgIDs
		}

		var prefill *EventPrefill

		if cloneID := r.URL.Query().Get("clone_from"); cloneID != "" {
			if id, err := strconv.Atoi(cloneID); err == nil {
				if ev, err := client.GetEvent(r.Context(), id); err == nil {
					pf := prefillFromEvent(ev)
					// Non-admin cloning an event from an org they don't belong to:
					// clear org and location so it can't expose restricted data.
					if su.Role != "admin" && ev.OrganizationID != nil {
						member := false
						for _, oid := range getUserOrgs() {
							if oid == *ev.OrganizationID {
								member = true
								break
							}
						}
						if !member {
							pf.OrgID = 0
							pf.LocID = 0
							pf.Location = ""
							pf.Town = ""
							pf.Country = ""
						}
					}
					pf.CloneMode = true
					prefill = pf
				}
			}
		} else if tplIDStr := r.URL.Query().Get("tpl_id"); tplIDStr != "" {
			if tplID, err := strconv.Atoi(tplIDStr); err == nil {
				if tpl, err := getTemplate(db, tplID); err == nil && templateAccessible(tpl, su.ID, su.Role == "admin", getUserOrgs()) {
					var td templateEventData
					if json.Unmarshal([]byte(tpl.Data), &td) == nil {
						prefill = prefillFromTemplate(td)
					}
				}
			}
		} else if r.URL.Query().Get("title") != "" {
			prefillTags := r.URL.Query()["tags"]
			prefill = &EventPrefill{
				Title:       r.URL.Query().Get("title"),
				Description: r.URL.Query().Get("description"),
				URL:         r.URL.Query().Get("url"),
				Date:        r.URL.Query().Get("date"),
				EndDate:     r.URL.Query().Get("end_date"),
				StartTime:   r.URL.Query().Get("start_time"),
				EndTime:     r.URL.Query().Get("end_time"),
				Location:    r.URL.Query().Get("location"),
				Address:     r.URL.Query().Get("address"),
				Zipcode:     r.URL.Query().Get("zipcode"),
				Town:        r.URL.Query().Get("town"),
				Country:     r.URL.Query().Get("country"),
				Tags:        prefillTags,
			}
		}

		if prefill == nil {
			oid, _ := strconv.Atoi(r.URL.Query().Get("org_id"))
			lid, _ := strconv.Atoi(r.URL.Query().Get("loc_id"))
			if oid > 0 || lid > 0 {
				prefill = &EventPrefill{OrgID: oid, LocID: lid}
			}
		}

		var userOrgs []Organization
		if su.Role == "admin" {
			userOrgs = bundle.Orgs
		} else {
			orgIDSet := make(map[int]bool)
			for _, oid := range getUserOrgs() {
				orgIDSet[oid] = true
			}
			for _, o := range bundle.Orgs {
				if orgIDSet[o.ID] {
					userOrgs = append(userOrgs, o)
				}
			}
		}

		// #1331: a non-admin who belongs to exactly one org can only ever
		// create events for that org anyway (enforced server-side by
		// requireEventOrg) — default new events to it instead of making
		// them assign it manually every time.
		if su.Role != "admin" && len(userOrgs) == 1 && (prefill == nil || prefill.OrgID == 0) {
			if prefill == nil {
				prefill = &EventPrefill{}
			}
			prefill.OrgID = userOrgs[0].ID
		}

		s.renderEventNewForm(w, r, eventNewView{SU: su, Bundle: bundle, UserOrgs: userOrgs, Selected: selected, Prefill: prefill})
	}
}

// renderEventNewForm renders the /admin/events/new form once prefill data
// and the caller's accessible orgs have already been resolved. Factored out
// of adminEventNewPageHandler so a single-match feed import
// (adminImportEventsHandler) can render this same form directly from the
// already-fetched PreviewEvent, in-process via an *EventPrefill, instead of
// round-tripping every field (including the full description) through a
// redirect URL/query string — a long description there overflowed nginx's
// response-header buffer and 502'd (#1228).
// eventNewView is what renderEventNewForm shows (#2419).
type eventNewView struct {
	SU       *SessionUser
	Bundle   RefBundle
	UserOrgs []Organization
	Selected map[string]bool // dance names
	Prefill  *EventPrefill
}

func (s *server) renderEventNewForm(w http.ResponseWriter, r *http.Request, v eventNewView) {
	cfg, tmpls, db, i18n := s.cfg, s.tmpls, s.db, s.i18n
	su, bundle, userOrgs, selected, prefill := v.SU, v.Bundle, v.UserOrgs, v.Selected, v.Prefill
	var userOrgIDs []int
	for _, o := range userOrgs {
		userOrgIDs = append(userOrgIDs, o.ID)
	}
	tmpls2, _ := listTemplates(db, su.ID, userOrgIDs)

	event := eventFromPrefill(prefill)
	locOrgFirst, locOthers := splitEventLocations(bundle.Locations, event)
	var eventOrg *Organization
	if event.OrganizationID != nil {
		for i := range bundle.Orgs {
			if bundle.Orgs[i].ID == *event.OrganizationID {
				eventOrg = &bundle.Orgs[i]
				break
			}
		}
	}
	// Pre-select the instructor/musician the "+ New event" button on their
	// dashboard was launched from (mirrors org_id/loc_id prefill above).
	if iid, _ := strconv.Atoi(r.URL.Query().Get("instructor_id")); iid > 0 {
		for _, ins := range bundle.Instructors {
			if ins.ID == iid {
				event.Instructors = []Instructor{ins}
				break
			}
		}
	}
	if mid, _ := strconv.Atoi(r.URL.Query().Get("musician_id")); mid > 0 {
		for _, m := range bundle.Musicians {
			if m.ID == mid {
				event.Musicians = []Musician{m}
				break
			}
		}
	}

	title := i18n.T(r, "admin_event_new_title")
	renderTemplate(w, tmpls.adminEventForm, tmplData(r, cfg, i18n, title, AdminEventFormData{
		IsNew:              true,
		Event:              event,
		Org:                eventOrg,
		Organizations:      bundle.Orgs,
		Locations:          topLevelLocations(bundle.Locations),
		LocOrgFirst:        locOrgFirst,
		LocOthers:          locOthers,
		Musicians:          bundle.Musicians,
		Instructors:        bundle.Instructors,
		Dances:             bundle.Dances,
		SelectedDanceNames: selected,
		UserOrgs:           userOrgs,
		Templates:          tmpls2,
		Prefill:            prefill,
	}))
}

// userOrgsFor resolves the org list a template create/edit form should offer
// as the template's owner: every org for an admin, else only the caller's
// own memberships. Shared by the new/edit page and save handlers.
func userOrgsFor(r *http.Request, client *DansalClient, su *SessionUser, bundle RefBundle) []Organization {
	if su.Role == "admin" {
		return bundle.Orgs
	}
	orgIDSet := make(map[int]bool)
	for _, oid := range getUserOrgIDs(r.Context(), client, su.ID, getSessionToken(r)) {
		orgIDSet[oid] = true
	}
	var userOrgs []Organization
	for _, o := range bundle.Orgs {
		if orgIDSet[o.ID] {
			userOrgs = append(userOrgs, o)
		}
	}
	return userOrgs
}

// parseEventDateTimes returns ISO-style "YYYY-MM-DDTHH:MM:00" start/end times
// from the date/end_date/start_time/end_time fields; end_date defaults to date
// and either time may be left empty.
func parseEventDateTimes(r *http.Request) (startTime, endTime string) {
	date := r.FormValue("date")
	endDate := r.FormValue("end_date")
	if endDate == "" {
		endDate = date
	}
	startT := r.FormValue("start_time")
	endT := r.FormValue("end_time")
	if date != "" && startT != "" {
		startTime = date + "T" + startT + ":00"
	}
	if endDate != "" && endT != "" {
		endTime = endDate + "T" + endT + ":00"
	}
	return startTime, endTime
}

// parseOrgChoice resolves the org_choice field ("existing"/"new") to an org ID,
// creating the org inline for "new". The error from a failed org creation is
// returned so the caller can re-render the form.
func parseOrgChoice(r *http.Request, client *DansalClient) (*int, error) {
	var orgID *int
	switch r.FormValue("org_choice") {
	case "existing":
		if v := r.FormValue("org_id"); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				orgID = &n
			}
		}
	case "new":
		newOrg := Organization{Name: strings.TrimSpace(r.FormValue("new_org_name"))}
		if newOrg.Name != "" {
			created, err := client.CreateOrganization(r.Context(), newOrg, getSessionToken(r))
			if err != nil {
				return nil, err
			}
			orgID = &created.ID
		}
	}
	return orgID, nil
}

// parseLocChoice resolves the loc_choice field to a location request plus the
// selected existing location ID (0 when a new location name was typed).
func parseLocChoice(r *http.Request, bundle RefBundle) (EventLocReq, int) {
	var locReq EventLocReq
	var selectedLocID int
	if formOnlineOnly(r) {
		// #2044: an online-only event has no venue; the hidden picker may
		// still hold a previous choice.
		return locReq, 0
	}
	switch r.FormValue("loc_choice") {
	case "existing":
		if v := r.FormValue("loc_id"); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				for _, l := range bundle.Locations {
					if l.ID == n {
						selectedLocID = l.ID
						locReq = EventLocReq{
							Location:  l.Location,
							Address:   l.Address,
							Town:      l.Town,
							Country:   l.Country,
							Latitude:  l.Latitude,
							Longitude: l.Longitude,
						}
						break
					}
				}
			}
		}
	case "new":
		locReq = EventLocReq{
			Location:    strings.TrimSpace(r.FormValue("new_loc_name")),
			ShortName:   strings.TrimSpace(r.FormValue("new_loc_short_name")),
			Address:     strings.TrimSpace(r.FormValue("new_loc_address")),
			Zipcode:     strings.TrimSpace(r.FormValue("new_loc_zip")),
			Town:        strings.TrimSpace(r.FormValue("new_loc_town")),
			Country:     strings.TrimSpace(r.FormValue("new_loc_country")),
			CountryCode: strings.TrimSpace(r.FormValue("new_loc_country_code")),
			Region:      strings.TrimSpace(r.FormValue("new_loc_region")),
			Latitude:    parseLatLng(r.FormValue("new_loc_lat")),
			Longitude:   parseLatLng(r.FormValue("new_loc_lng")),
		}
	}
	return locReq, selectedLocID
}

// newLocNameMissing reports an inline "new location" (loc_choice=new) that
// carries an address, town or coordinates but no name (#1980). Without a name
// the API's ensureLocation and createStandaloneLocation both skip it, so the
// event used to save without a location and the typed address and coordinates
// were silently discarded. The form gates this in JS too; this is the
// backstop for a submit that bypasses the gate.
func newLocNameMissing(r *http.Request, locReq EventLocReq) bool {
	if r.FormValue("loc_choice") != "new" || locReq.Location != "" || formOnlineOnly(r) {
		return false
	}
	return locReq.Address != "" || locReq.Zipcode != "" || locReq.Town != "" ||
		locReq.ShortName != "" || locReq.Latitude != nil || locReq.Longitude != nil
}

// typedNewLocation turns the inline new-location fields back into a Location
// so a re-rendered form reopens the "new location" panel with what was typed.
func typedNewLocation(locReq EventLocReq) *Location {
	return &Location{
		Location:    locReq.Location,
		ShortName:   locReq.ShortName,
		Address:     locReq.Address,
		Zipcode:     locReq.Zipcode,
		Town:        locReq.Town,
		Country:     locReq.Country,
		CountryCode: locReq.CountryCode,
		Region:      locReq.Region,
		Latitude:    locReq.Latitude,
		Longitude:   locReq.Longitude,
	}
}

// parsePricing reads the pricing_type block, returning nil for "none" or when
// all multiple-price rows are empty.
func parsePricing(r *http.Request) *Pricing {
	pt := r.FormValue("pricing_type")
	if pt == "" || pt == "none" {
		return nil
	}
	p := &Pricing{Type: pt}
	switch pt {
	case "single":
		if amt := r.FormValue("pricing_amount"); amt != "" {
			if f, err := strconv.ParseFloat(amt, 64); err == nil {
				p.Amount = f
			}
		}
		p.Currency = strings.TrimSpace(r.FormValue("pricing_currency"))
	case "multiple":
		labels := r.Form["pl_label"]
		amounts := r.Form["pl_amount"]
		for i, lbl := range labels {
			lbl = strings.TrimSpace(lbl)
			if lbl == "" {
				continue
			}
			var amt float64
			if i < len(amounts) {
				if f, err := strconv.ParseFloat(strings.TrimSpace(amounts[i]), 64); err == nil {
					amt = f
				}
			}
			p.Prices = append(p.Prices, Price{Label: lbl, Amount: amt})
		}
		if len(p.Prices) == 0 {
			return nil
		}
	}
	return p
}

// roomIDFromForm returns the room_id field as an int pointer (nil when absent
// or invalid). A room is just a child location (#687).
func roomIDFromForm(r *http.Request) *int {
	if formOnlineOnly(r) {
		return nil // #2044: no venue, so no room either
	}
	if v := r.FormValue("room_id"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return &n
		}
	}
	return nil
}

// parseTimetableEntryReqs reads the tt_* rows into API timetable entries,
// auto-creating musicians/instructors from the free-text name columns.
func parseTimetableEntryReqs(r *http.Request, client *DansalClient) []TimetableEntryReq {
	starts := r.Form["tt_start"]
	ends := r.Form["tt_end"]
	titles := r.Form["tt_title"]
	descs := r.Form["tt_desc"]
	rooms := r.Form["tt_room"]
	ttTypes := r.Form["tt_type"]
	locIDs := r.Form["tt_loc_id"]
	musIDs := r.Form["tt_musician_id"]
	musNames := r.Form["tt_musician_name"]
	insIDs := r.Form["tt_instructor_id"]
	insNames := r.Form["tt_instructor_name"]
	dates := r.Form["tt_entry_date"]
	var ttEntries []TimetableEntryReq
	for i, s := range starts {
		s = strings.TrimSpace(s)
		if i >= len(titles) {
			break
		}
		t := strings.TrimSpace(titles[i])
		if s == "" && t == "" {
			continue
		}
		entry := TimetableEntryReq{StartTime: s, Title: t}
		if i < len(ends) {
			entry.EndTime = strings.TrimSpace(ends[i])
		}
		if i < len(descs) {
			entry.Description = strings.TrimSpace(descs[i])
		}
		if i < len(rooms) {
			entry.Room = strings.TrimSpace(rooms[i])
		}
		if i < len(ttTypes) {
			entry.EntryType = normalizeTimetableEntryType(ttTypes[i])
		}
		if i < len(locIDs) {
			if v, err := strconv.Atoi(strings.TrimSpace(locIDs[i])); err == nil && v > 0 {
				entry.LocationID = &v
			}
		}
		if i < len(musIDs) {
			if v, err := strconv.Atoi(strings.TrimSpace(musIDs[i])); err == nil && v > 0 {
				entry.MusicianID = &v
			}
		}
		if entry.MusicianID == nil && i < len(musNames) {
			if name := strings.TrimSpace(musNames[i]); name != "" {
				if m, merr := client.CreateMusician(r.Context(), Musician{Bandname: name}, getSessionToken(r)); merr == nil {
					entry.MusicianID = &m.ID
				} else {
					logging.Errorf("create musician %q: %v", name, merr)
				}
			}
		}
		if i < len(insIDs) {
			if v, err := strconv.Atoi(strings.TrimSpace(insIDs[i])); err == nil && v > 0 {
				entry.InstructorID = &v
			}
		}
		if entry.InstructorID == nil && i < len(insNames) {
			if name := strings.TrimSpace(insNames[i]); name != "" {
				if ins, ierr := client.CreateInstructor(r.Context(), Instructor{Name: name}, getSessionToken(r)); ierr == nil {
					entry.InstructorID = &ins.ID
				} else {
					logging.Errorf("create instructor %q: %v", name, ierr)
				}
			}
		}
		if i < len(dates) {
			entry.EntryDate = strings.TrimSpace(dates[i])
		}
		ttEntries = append(ttEntries, entry)
	}
	return ttEntries
}

// normalizeTimetableEntryType returns the entry type a submitted tt_type value
// stands for. The type is a free-text track slug drawn from the event's own
// palette (#1174 — e.g. meal, session, concert, dance-workshop or a custom
// one), so any non-empty value is kept; only a blank one falls back to "bal".
// (This used to accept just "workshop"/"break" and flattened every other type
// back to "bal" on each inline-editor save.)
func normalizeTimetableEntryType(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || len(v) > 64 {
		return "bal"
	}
	return v
}

// renderEventFormError re-renders the event form with errKey after a failed
// create/save, preserving the submitted state carried in ev. danceNames must be
// pre-computed via buildSelectedDanceNames or buildSelectedDanceNamesFromIDs.
// eventFormView is what renderEventFormError shows again (#2419).
type eventFormView struct {
	SU         *SessionUser
	Bundle     RefBundle
	Event      Event
	DanceNames map[string]bool
	IsNew      bool
	Err        SaveError
}

func (s *server) renderEventFormError(w http.ResponseWriter, r *http.Request, v eventFormView) {
	cfg, tmpls, client, i18n := s.cfg, s.tmpls, s.client, s.i18n
	bundle, su, ev, danceNames, isNew, se := v.Bundle, v.SU, v.Event, v.DanceNames, v.IsNew, v.Err
	locOrgFirst, locOthers := splitEventLocations(bundle.Locations, ev)
	var evtOrg *Organization
	if ev.OrganizationID != nil {
		for i := range bundle.Orgs {
			if bundle.Orgs[i].ID == *ev.OrganizationID {
				evtOrg = &bundle.Orgs[i]
				break
			}
		}
	}
	var userOrgs []Organization
	if su.Role == "admin" {
		userOrgs = bundle.Orgs
	} else {
		memberSet := orgIDSet(getUserOrgIDs(r.Context(), client, su.ID, getSessionToken(r)))
		for _, o := range bundle.Orgs {
			if memberSet[o.ID] {
				userOrgs = append(userOrgs, o)
			}
		}
	}
	titleKey := "admin_event_edit_title"
	if isNew {
		titleKey = "admin_event_new_title"
	}
	renderTemplate(w, tmpls.adminEventForm, tmplData(r, cfg, i18n, i18n.T(r, titleKey), AdminEventFormData{
		IsNew:              isNew,
		Event:              ev,
		Org:                evtOrg,
		Organizations:      bundle.Orgs,
		Locations:          topLevelLocations(bundle.Locations),
		LocOrgFirst:        locOrgFirst,
		LocOthers:          locOthers,
		Musicians:          bundle.Musicians,
		Instructors:        bundle.Instructors,
		Dances:             bundle.Dances,
		SelectedDanceNames: danceNames,
		UserOrgs:           userOrgs,
		ErrorKey:           se.Key,
		ErrorDetail:        se.Detail,
		ErrorField:         se.Field, ErrorCode: se.Code,
		ErrorRef:           se.Ref,
		ErrorExistingID:    se.ExistingID,
		ErrorExistingStart: se.ExistingStart,
	}))
}

func (s *server) adminEventCreateHandler() http.HandlerFunc {
	cfg, db, client := s.cfg, s.db, s.client
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if err := parseMultipartWithLimit(w, r, maxEventImageMultipartSize); err != nil {
			http.Error(w, "bad request", multipartErrStatus(err))
			return
		}

		bundle := client.FetchRefBundle(r.Context())
		token := getSessionToken(r)
		renderErr := func(se SaveError) {
			s.renderEventFormError(w, r, eventFormView{SU: su, Bundle: bundle, Event: Event{},
				DanceNames: nil, IsNew: true, Err: se})
		}

		intent := r.FormValue("intent")
		form, err := parseEventForm(r, client, bundle)
		if err != nil {
			renderErr(adminSaveError(err))
			return
		}
		orgID, locReq := form.OrgID, form.LocReq
		createStandaloneLocation := form.NewLoc && locReq.Location != ""
		req := form.createReq()
		// #1254: the "Published" checkbox is meaningful on create too — an
		// admin can save a brand-new event as an unpublished draft in one
		// step, rather than having to create it (always published before
		// this) and then immediately edit it to uncheck the box.
		createIsPublished := r.FormValue("is_published") == "on"
		req.IsPublished = &createIsPublished

		// Apply template overrides if submitted (suggestion acceptance flow).
		if td, fields := loadTemplateOverride(r, db); td != nil {
			applyTemplateFieldsCreate(&req, td, fields, bundle.Locations)
		}

		formTimetable := parseTimetableFormEntries(r, bundle.Musicians, bundle.Instructors, bundle.Locations)
		renderErrFull := func(se SaveError) {
			ev := Event{
				Title:            req.Title,
				Description:      req.Description,
				StartTime:        req.StartTime,
				EndTime:          req.EndTime,
				HasBall:          req.HasBall,
				HasWorkshop:      req.HasWorkshop,
				HasFestival:      req.HasFestival,
				BookingURL:       req.BookingURL,
				Food:             req.Food,
				Drink:            req.Drink,
				FloorCondition:   req.FloorCondition,
				Attributes:       req.Attributes,
				ContactName:      req.ContactName,
				ContactEmail:     req.ContactEmail,
				Tags:             req.Tags,
				URL:              req.URL,
				OrganizationID:   req.OrganizationID,
				Pricing:          req.Pricing,
				Musicians:        musiciansByID(form.MusicianIDs, bundle.Musicians),
				Instructors:      instructorsByID(form.InstructorIDs, bundle.Instructors),
				Timetable:        formTimetable,
				ImageAIGenerated: req.ImageAIGenerated,
			}
			form.fillLocation(&ev)
			s.renderEventFormError(w, r, eventFormView{SU: su, Bundle: bundle, Event: ev,
				DanceNames: buildSelectedDanceNamesFromIDs(form.DanceIDs, bundle.Dances), IsNew: true, Err: se})
		}

		if req.Title == "" {
			renderErrFull(SaveError{Key: "evt_title_required"})
			return
		}
		if newLocNameMissing(r, req.Location) {
			renderErrFull(SaveError{Key: "evt_loc_name_required"})
			return
		}
		if err := validateURLDomain(r.Context(), req.URL); err != nil {
			renderErrFull(SaveError{Key: "url_domain_not_found"})
			return
		}

		// #1637: "create anyway" is the button shown after a URL and start-time
		// match was refused; without it the same match is refused again.
		req.CreateAnyway = intent == "create_anyway"
		event, err := client.CreateEvent(r.Context(), req, token)
		if err != nil {
			var dup *DuplicateEventError
			if errors.As(err, &dup) {
				renderErrFull(SaveError{
					Key: "admin_event_dup_url_text", Detail: dup.ExistingTitle,
					ExistingID: dup.ExistingID, ExistingStart: dup.ExistingStartTime,
				})
				return
			}
			logging.Errorf("create event error: %v", err)
			renderErrFull(adminSaveError(err))
			return
		}

		if createStandaloneLocation {
			newLoc := Location{
				Location:    locReq.Location,
				ShortName:   locReq.ShortName,
				Address:     locReq.Address,
				Zipcode:     locReq.Zipcode,
				Town:        locReq.Town,
				Country:     locReq.Country,
				CountryCode: locReq.CountryCode,
				Region:      locReq.Region,
				Latitude:    locReq.Latitude,
				Longitude:   locReq.Longitude,
			}
			if created, lerr := client.CreateLocation(r.Context(), newLoc, getSessionToken(r)); lerr == nil {
				if orgID != nil {
					if err := client.BulkAssignLocationOrg(r.Context(), []int{created.ID}, orgID, getSessionToken(r)); err != nil {
						logging.Errorf("assign org %d to new location %d: %v", *orgID, created.ID, err)
					}
				}
			} else {
				logging.Errorf("create standalone location error: %v", lerr)
			}
		}

		// #1285: the event itself already saved successfully at this point,
		// so an image upload failure rides along as a scoped flash rather
		// than being silently discarded — but it does take priority over
		// intent's usual redirect target (clone/create-series), since the
		// user needs to see and retry it before doing anything else.
		var flash FlashMsg
		if file, header, ferr := r.FormFile("image"); ferr == nil {
			defer file.Close()
			data, rerr := io.ReadAll(file)
			if rerr == nil {
				if uerr := client.UploadEventImage(r.Context(), event.ID, data, header.Filename, getSessionToken(r)); uerr != nil {
					logging.Errorf("upload image error: %v", uerr)
					flash = imageUploadErrorFlash("image", uerr)
				}
			}
		}

		ttEntries := parseTimetableEntryReqs(r, client)
		if len(ttEntries) > 0 {
			if terr := client.AddTimetableEntries(r.Context(), event.ID, ttEntries, getSessionToken(r)); terr != nil {
				logging.Errorf("add timetable error: %v", terr)
			}
		}

		if event.IsPublished {
			go notifyIndexNow(cfg.publicBaseURL(), siteCfg.IndexNowKey(), []int{event.ID})
		}

		if flash.ImageUploadError != "" {
			flashRedirect(w, r, fmt.Sprintf("/admin/events/%d/edit", event.ID), newErrorID(), flash)
			return
		}

		switch intent {
		case "clone":
			http.Redirect(w, r, fmt.Sprintf("/admin/events/new?clone_from=%d", event.ID), http.StatusSeeOther)
		case "save-template":
			name := strings.TrimSpace(r.FormValue("tpl_name"))
			if name != "" {
				var tplOrgID *int
				if v := strings.TrimSpace(r.FormValue("tpl_org_id")); v != "" {
					if n, err2 := strconv.Atoi(v); err2 == nil && n > 0 {
						tplOrgID = &n
					}
				}
				if saved, gerr := client.GetEvent(r.Context(), event.ID); gerr == nil {
					if _, terr := saveEventAsTemplate(db, su.ID, tplOrgID, name, saved); terr != nil {
						logging.Errorf("save as template error: %v", terr)
					}
				}
			}
			http.Redirect(w, r, fmt.Sprintf("/admin/events/%d/edit", event.ID), http.StatusSeeOther)
		case "create-series":
			seriesURL := fmt.Sprintf("/admin/series/new?ids=%d&prefill_event_id=%d", event.ID, event.ID)
			if orgID != nil {
				seriesURL += fmt.Sprintf("&org_id=%d", *orgID)
			}
			http.Redirect(w, r, seriesURL, http.StatusSeeOther)
		default:
			http.Redirect(w, r, fmt.Sprintf("/admin/events/%d/edit", event.ID), http.StatusSeeOther)
		}
	}
}

func musiciansByID(ids []int, all []Musician) []Musician {
	var out []Musician
	for _, id := range ids {
		for _, m := range all {
			if m.ID == id {
				out = append(out, m)
				break
			}
		}
	}
	return out
}

func instructorsByID(ids []int, all []Instructor) []Instructor {
	var out []Instructor
	for _, id := range ids {
		for _, in := range all {
			if in.ID == id {
				out = append(out, in)
				break
			}
		}
	}
	return out
}

// parseTimetableFormEntries reads the tt_* multi-value fields from a submitted
// multipart form and returns them as TimetableEntry values ready to be passed
// back to the event form template on a validation error, so the user does not
// lose timetable rows they typed before the error. Name fields are resolved
// from the supplied slices so the autocomplete inputs are also re-populated.
func parseTimetableFormEntries(r *http.Request, musicians []Musician, instructors []Instructor, locs []Location) []TimetableEntry {
	musMap := make(map[int]string, len(musicians))
	for _, m := range musicians {
		musMap[m.ID] = m.Bandname
	}
	insMap := make(map[int]string, len(instructors))
	for _, ins := range instructors {
		insMap[ins.ID] = ins.Name
	}
	locMap := make(map[int]string)
	for _, l := range locs {
		locMap[l.ID] = locationDisplayName(l)
		for _, c := range l.Children {
			locMap[c.ID] = locationDisplayName(c) + " — " + locationDisplayName(l)
		}
	}

	starts := r.Form["tt_start"]
	ends := r.Form["tt_end"]
	titles := r.Form["tt_title"]
	descs := r.Form["tt_desc"]
	rooms := r.Form["tt_room"]
	ttTypes := r.Form["tt_type"]
	locIDs := r.Form["tt_loc_id"]
	musIDs := r.Form["tt_musician_id"]
	insIDs := r.Form["tt_instructor_id"]
	dates := r.Form["tt_entry_date"]

	var entries []TimetableEntry
	for i, s := range starts {
		s = strings.TrimSpace(s)
		if i >= len(titles) {
			break
		}
		t := strings.TrimSpace(titles[i])
		if s == "" && t == "" {
			continue
		}
		entry := TimetableEntry{StartTime: s, Title: t}
		if i < len(ends) {
			entry.EndTime = strings.TrimSpace(ends[i])
		}
		if i < len(descs) {
			entry.Description = strings.TrimSpace(descs[i])
		}
		if i < len(rooms) {
			entry.Room = strings.TrimSpace(rooms[i])
		}
		if i < len(ttTypes) {
			entry.EntryType = normalizeTimetableEntryType(ttTypes[i])
		}
		if i < len(locIDs) {
			if v, err := strconv.Atoi(strings.TrimSpace(locIDs[i])); err == nil && v > 0 {
				entry.LocationID = &v
				entry.LocationName = locMap[v]
			}
		}
		if i < len(musIDs) {
			if v, err := strconv.Atoi(strings.TrimSpace(musIDs[i])); err == nil && v > 0 {
				entry.MusicianID = &v
				entry.MusicianName = musMap[v]
			}
		}
		if i < len(insIDs) {
			if v, err := strconv.Atoi(strings.TrimSpace(insIDs[i])); err == nil && v > 0 {
				entry.InstructorID = &v
				entry.InstructorName = insMap[v]
			}
		}
		if i < len(dates) {
			entry.EntryDate = strings.TrimSpace(dates[i])
		}
		entries = append(entries, entry)
	}
	return entries
}

func buildSelectedDanceNames(event Event) map[string]bool {
	m := make(map[string]bool, len(event.DanceNames))
	for _, n := range event.DanceNames {
		m[n] = true
	}
	return m
}

func buildSelectedDanceNamesFromIDs(ids []int, dances []Dance) map[string]bool {
	idSet := make(map[int]bool, len(ids))
	for _, id := range ids {
		idSet[id] = true
	}
	m := make(map[string]bool)
	for _, d := range dances {
		if idSet[d.ID] {
			m[d.Name] = true
		}
	}
	return m
}

// locationQuality returns a score for how complete a location is.
// Higher is better: coords are worth 2, a non-stub name is worth 1.
func locationQuality(loc *Location) int {
	if loc == nil {
		return 0
	}
	q := 0
	if loc.Latitude != nil {
		q += 2
	}
	if loc.Location != "" && !strings.Contains(loc.Location, "Unknown") {
		q += 1
	}
	return q
}

// loadDefaultDanceIDs returns the admin-configured dance presets for the
// event form, read via siteSettingsCache per the runtime-config rule.
func loadDefaultDanceIDs() []int {
	if siteCfg == nil {
		return nil
	}
	return siteCfg.DefaultDanceIDs()
}

func (s *server) adminEventEditPageHandler() http.HandlerFunc {
	cfg, tmpls, db, client, i18n := s.cfg, s.tmpls, s.db, s.client, s.i18n
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		var event Event
		var eventErr error
		var bundle RefBundle
		var venueCheck *VenueCheck
		var wg sync.WaitGroup
		wg.Add(3)
		tok := getSessionToken(r)
		go func() { defer wg.Done(); event, eventErr = client.GetEventAuthed(r.Context(), id, tok) }()
		go func() { defer wg.Done(); bundle = client.FetchRefBundle(r.Context()) }()
		go func() {
			defer wg.Done()
			// #2204: only a venue the suggestion created gets the notice; any
			// error just means no notice.
			if vc, err := client.GetVenueCheck(r.Context(), id, "", "", "", tok); err == nil && vc.NewVenue && vc.Location != nil {
				venueCheck = &vc
			}
		}()
		wg.Wait()
		if eventErr != nil {
			http.NotFound(w, r)
			return
		}
		var userOrgs []Organization
		if su := getSessionUser(r); su != nil {
			if su.Role == "admin" {
				userOrgs = bundle.Orgs
			} else {
				orgIDSet := make(map[int]bool)
				for _, oid := range getUserOrgIDs(r.Context(), client, su.ID, getSessionToken(r)) {
					orgIDSet[oid] = true
				}
				for _, o := range bundle.Orgs {
					if orgIDSet[o.ID] {
						userOrgs = append(userOrgs, o)
					}
				}
			}
		}
		locOrgFirst, locOthers := splitEventLocations(bundle.Locations, event)
		var editTemplates []EventTemplate
		if su := getSessionUser(r); su != nil {
			tok := getSessionToken(r)
			var orgIDs []int
			if su.Role == "admin" {
				for _, o := range bundle.Orgs {
					orgIDs = append(orgIDs, o.ID)
				}
			} else {
				orgIDs = getUserOrgIDs(r.Context(), client, su.ID, tok)
			}
			editTemplates, _ = listTemplates(db, su.ID, orgIDs)
		}
		var eventOrg *Organization
		if event.OrganizationID != nil {
			for i := range bundle.Orgs {
				if bundle.Orgs[i].ID == *event.OrganizationID {
					eventOrg = &bundle.Orgs[i]
					break
				}
			}
		}
		seriesList, _ := client.GetSeriesList(r.Context(), tok)
		var currentSeries *EventSeries
		if event.SeriesID != nil {
			for i := range seriesList {
				if seriesList[i].ID == *event.SeriesID {
					currentSeries = &seriesList[i]
					break
				}
			}
			// Series may belong to a different org than the user has access to;
			// fetch it directly if not found in the accessible list.
			if currentSeries == nil {
				ser, err := client.GetSeriesByID(r.Context(), *event.SeriesID, tok)
				if err == nil {
					currentSeries = &ser
				}
			}
		}
		title := i18n.T(r, "admin_event_edit_title")
		flash := flashTake(r.URL.Query().Get("msg"))
		renderTemplate(w, tmpls.adminEventForm, tmplData(r, cfg, i18n, title, AdminEventFormData{
			IsNew:              false,
			Event:              event,
			Org:                eventOrg,
			Organizations:      bundle.Orgs,
			Locations:          topLevelLocations(bundle.Locations),
			LocOrgFirst:        locOrgFirst,
			LocOthers:          locOthers,
			Musicians:          bundle.Musicians,
			Instructors:        bundle.Instructors,
			Dances:             bundle.Dances,
			SelectedDanceNames: buildSelectedDanceNames(event),
			UserOrgs:           userOrgs,
			Templates:          editTemplates,
			Series:             seriesList,
			CurrentSeries:      currentSeries,
			CanDelete:          event.Deletable,
			TimetableError:     r.URL.Query().Get("tt_error"),
			ImageUploadError:   flash.ImageUploadError,
			ImageUploadWidget:  flash.ImageUploadWidget,
			VenueCheck:         venueCheck,
			VenueOutcome:       venueOutcome(r.URL.Query().Get("venue")),
			Fill:               suggestionFill(&event, time.Now()),
		}))
	}
}

// venueOutcome keeps only the known values of ?venue= (#2204).
func venueOutcome(v string) string {
	switch v {
	case "used", "kept", "error":
		return v
	}
	return ""
}

func (s *server) adminEventSaveHandler() http.HandlerFunc {
	cfg, db, client := s.cfg, s.db, s.client
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		if err := parseMultipartWithLimit(w, r, maxEventImageMultipartSize); err != nil {
			http.Error(w, "bad request", multipartErrStatus(err))
			return
		}

		bundle := client.FetchRefBundle(r.Context())
		saveTok := getSessionToken(r)
		intent := r.FormValue("intent")
		renderErr := func(se SaveError) {
			event, gerr := client.GetEventAuthed(r.Context(), id, saveTok)
			if gerr != nil {
				logging.Errorf("reload event %d after save error: %v", id, gerr)
				http.Error(w, "could not reload event", http.StatusBadGateway)
				return
			}
			s.renderEventFormError(w, r, eventFormView{SU: su, Bundle: bundle, Event: event,
				DanceNames: buildSelectedDanceNames(event), IsNew: false, Err: se})
		}

		form, err := parseEventForm(r, client, bundle)
		if err != nil {
			renderErr(adminSaveError(err))
			return
		}
		req := form.updateReq()
		req.TicketsTotal, _ = strconv.Atoi(r.FormValue("tickets_total"))
		req.IsCancelled = r.FormValue("is_cancelled") == "on"
		req.Availability = r.FormValue("availability")
		req.BookingEnabled = r.FormValue("booking_enabled") == "on"
		req.ReservationRequested = r.FormValue("reservation_requested") == "on"
		req.IsPublished = r.FormValue("is_published") == "on"

		// Apply template overrides if submitted (suggestion acceptance flow).
		tplOverride, tplFieldsSet := loadTemplateOverride(r, db)
		if tplOverride != nil {
			applyTemplateFields(&req, tplOverride, tplFieldsSet, bundle.Locations)
		}

		formTimetable := parseTimetableFormEntries(r, bundle.Musicians, bundle.Instructors, bundle.Locations)
		renderErrFull := func(se SaveError) {
			event, gerr := client.GetEventAuthed(r.Context(), id, saveTok)
			if gerr != nil {
				logging.Errorf("reload event %d after save error: %v", id, gerr)
				http.Error(w, "could not reload event", http.StatusBadGateway)
				return
			}
			event.Timetable = formTimetable
			event.Title = req.Title
			event.Description = req.Description
			event.StartTime = req.StartTime
			event.EndTime = req.EndTime
			event.HasBall = req.HasBall
			event.HasWorkshop = req.HasWorkshop
			event.HasFestival = req.HasFestival
			event.BookingURL = req.BookingURL
			event.Food = req.Food
			event.Drink = req.Drink
			event.FloorCondition = req.FloorCondition
			event.AttendanceMode, event.OnlineURL = req.AttendanceMode, req.OnlineURL
			event.Attributes = req.Attributes
			event.ContactName = req.ContactName
			event.ContactEmail = req.ContactEmail
			event.IsCancelled = req.IsCancelled
			event.Availability = req.Availability
			event.TicketsTotal = req.TicketsTotal
			event.BookingEnabled = req.BookingEnabled
			event.ReservationRequested = req.ReservationRequested
			event.IsPublished = req.IsPublished
			event.Tags = req.Tags
			event.URL = req.URL
			event.OrganizationID = req.OrganizationID
			event.Pricing = req.Pricing
			event.Musicians = musiciansByID(form.MusicianIDs, bundle.Musicians)
			event.Instructors = instructorsByID(form.InstructorIDs, bundle.Instructors)
			event.ImageAIGenerated = req.ImageAIGenerated
			form.fillLocation(&event)
			s.renderEventFormError(w, r, eventFormView{SU: su, Bundle: bundle, Event: event,
				DanceNames: buildSelectedDanceNamesFromIDs(form.DanceIDs, bundle.Dances), IsNew: false, Err: se})
		}

		if req.Title == "" {
			renderErrFull(SaveError{Key: "evt_title_required"})
			return
		}
		if newLocNameMissing(r, req.Location) {
			renderErrFull(SaveError{Key: "evt_loc_name_required"})
			return
		}
		if err := validateURLDomain(r.Context(), req.URL); err != nil {
			renderErrFull(SaveError{Key: "url_domain_not_found"})
			return
		}

		if _, err := client.UpdateEvent(r.Context(), id, req, saveTok); err != nil {
			logging.Errorf("update event error: %v", err)
			renderErrFull(adminSaveError(err))
			return
		}

		// #1285: the event itself already saved successfully at this point,
		// so an image upload failure rides along as a scoped flash rather
		// than being silently discarded.
		var imgFlash FlashMsg
		if file, header, ferr := r.FormFile("image"); ferr == nil {
			defer file.Close()
			data, rerr := io.ReadAll(file)
			if rerr == nil {
				if uerr := client.UploadEventImage(r.Context(), id, data, header.Filename, getSessionToken(r)); uerr != nil {
					logging.Errorf("upload image error: %v", uerr)
					imgFlash = imageUploadErrorFlash("image", uerr)
				}
			}
		}

		var ttEntries []TimetableEntryReq
		if tplOverride != nil && tplFieldsSet["timetable"] && len(tplOverride.Timetable) > 0 {
			for _, e := range tplOverride.Timetable {
				ttEntries = append(ttEntries, TimetableEntryReq{
					StartTime:    e.StartTime,
					EndTime:      e.EndTime,
					Title:        e.Title,
					Description:  e.Description,
					Room:         e.Room,
					EntryDate:    e.EntryDate,
					LocationID:   e.LocationID,
					MusicianID:   e.MusicianID,
					InstructorID: e.InstructorID,
				})
			}
		} else {
			ttEntries = parseTimetableEntryReqs(r, client)
		}
		// Only replace the timetable when the form signals it was touched.
		// Skipping when untouched prevents a parsing failure or premature
		// form submission from silently wiping existing entries.
		var ttError string
		if r.FormValue("timetable_edited") == "1" {
			if ttEntries == nil {
				ttEntries = []TimetableEntryReq{}
			}
			if err := client.ReplaceTimetable(r.Context(), id, ttEntries, getSessionToken(r)); err != nil {
				logging.Errorf("replace timetable error: %v", err)
				ttError = err.Error()
			}
		}

		invalidateAPEventCache(id) // #1471
		if req.IsPublished {
			go deliverUpdateToFollowers(cfg, db, client, id)
			go notifyIndexNow(cfg.publicBaseURL(), siteCfg.IndexNowKey(), []int{id})
		}

		// editRedirect appends a tt_error query param (surfacing a timetable
		// save failure — see #808 follow-up) to the standard edit-page
		// redirect target, when present.
		editRedirect := fmt.Sprintf("/admin/events/%d/edit", id)
		if ttError != "" {
			editRedirect += "?tt_error=" + url.QueryEscape(ttError)
		}

		if imgFlash.ImageUploadError != "" {
			// Takes priority over intent's usual redirect target
			// (clone/create-series) — the user needs to see and retry the
			// image before doing anything else.
			flashRedirect(w, r, editRedirect, newErrorID(), imgFlash)
			return
		}

		switch intent {
		case "clone":
			http.Redirect(w, r, fmt.Sprintf("/admin/events/new?clone_from=%d", id), http.StatusSeeOther)
		case "save-template":
			name := strings.TrimSpace(r.FormValue("tpl_name"))
			if name != "" {
				var tplOrgID *int
				if v := strings.TrimSpace(r.FormValue("tpl_org_id")); v != "" {
					if n, err2 := strconv.Atoi(v); err2 == nil && n > 0 {
						tplOrgID = &n
					}
				}
				if saved, gerr := client.GetEvent(r.Context(), id); gerr == nil {
					if _, terr := saveEventAsTemplate(db, su.ID, tplOrgID, name, saved); terr != nil {
						logging.Errorf("save as template error: %v", terr)
					}
				}
			}
			http.Redirect(w, r, editRedirect, http.StatusSeeOther)
		case "assign-series":
			if seriesID, serr := strconv.Atoi(r.FormValue("series_id")); serr == nil && seriesID > 0 {
				if err := client.AssignEventsToSeries(r.Context(), seriesID, []int{id}, getSessionToken(r)); err != nil {
					logging.Errorf("assign event %d to series %d: %v", id, seriesID, err)
				}
			}
			http.Redirect(w, r, editRedirect, http.StatusSeeOther)
		case "remove-series":
			if err := client.RemoveEventFromSeries(r.Context(), id, getSessionToken(r)); err != nil {
				logging.Errorf("remove event %d from series: %v", id, err)
			}
			http.Redirect(w, r, editRedirect, http.StatusSeeOther)
		case "create-series":
			seriesURL := fmt.Sprintf("/admin/series/new?ids=%d&prefill_event_id=%d", id, id)
			if req.OrganizationID != nil {
				seriesURL += fmt.Sprintf("&org_id=%d", *req.OrganizationID)
			}
			http.Redirect(w, r, seriesURL, http.StatusSeeOther)
		default:
			http.Redirect(w, r, editRedirect, http.StatusSeeOther)
		}
	}
}

// eventForm is what the admin create and save forms share (#2419): parsed
// once by parseEventForm, turned into the API request by createReq /
// updateReq, and put back into an Event by fill when the form is shown
// again with an error.
type eventForm struct {
	Title, Description, StartTime, EndTime  string
	Tags                                    []string
	BookingURL, Food, Drink, FloorCondition string
	Attributes                              map[string]bool
	ContactName, ContactEmail, URL          string
	OrgID                                   *int
	Pricing                                 *Pricing
	LocReq                                  EventLocReq
	SelectedLocID                           int
	NewLoc                                  bool // "loc_choice" = new
	LocationID                              *int // a picked room (#687)
	DanceIDs, MusicianIDs, InstructorIDs    []int
	NoLiveMusic, ImageAIGenerated           bool
	AttendanceMode, OnlineURL               string // #2044
}

// parseEventForm reads the shared fields. The only error is an unusable
// organization choice.
func parseEventForm(r *http.Request, client *DansalClient, bundle RefBundle) (eventForm, error) {
	orgID, err := parseOrgChoice(r, client)
	if err != nil {
		return eventForm{}, err
	}
	f := eventForm{
		Title:            strings.TrimSpace(r.FormValue("title")),
		Description:      strings.TrimSpace(r.FormValue("description")),
		Tags:             r.Form["tags"],
		BookingURL:       strings.TrimSpace(r.FormValue("booking_url")),
		Food:             formRadio(r, "food"),
		Drink:            formRadio(r, "drink"),
		FloorCondition:   r.FormValue("floor_condition"),
		Attributes:       eventAttrsFromForm(r),
		ContactName:      strings.TrimSpace(r.FormValue("contact_name")),
		ContactEmail:     strings.TrimSpace(r.FormValue("contact_email")),
		URL:              strings.TrimSpace(r.FormValue("url")),
		OrgID:            orgID,
		Pricing:          parsePricing(r),
		NewLoc:           r.FormValue("loc_choice") == "new",
		NoLiveMusic:      r.FormValue("no_live_music") == "1",
		ImageAIGenerated: r.FormValue("image_ai_generated") == "1",
		// A room is just a child location (#687): if one was picked, point
		// location_id straight at it, taking precedence over the venue-name
		// match derived from LocReq.
		LocationID: roomIDFromForm(r),
	}
	f.StartTime, f.EndTime = parseEventDateTimes(r)
	f.LocReq, f.SelectedLocID = parseLocChoice(r, bundle)
	f.DanceIDs, f.MusicianIDs, f.InstructorIDs = parseEventIDs(r)
	f.AttendanceMode, f.OnlineURL = attendanceFromForm(r)
	return f, nil
}

func (f eventForm) hasBall() bool { return slices.Contains(f.Tags, "bal-folk") }
func (f eventForm) hasWorkshop() bool {
	return slices.Contains(f.Tags, "dance-workshop") || slices.Contains(f.Tags, "musician-workshop")
}
func (f eventForm) hasFestival() bool { return slices.Contains(f.Tags, "festival") }

func (f eventForm) createReq() EventCreateReq {
	return EventCreateReq{
		Title: f.Title, Description: f.Description, StartTime: f.StartTime, EndTime: f.EndTime,
		HasBall: f.hasBall(), HasWorkshop: f.hasWorkshop(), HasFestival: f.hasFestival(),
		BookingURL: f.BookingURL, Food: f.Food, Drink: f.Drink, FloorCondition: f.FloorCondition,
		AttendanceMode: f.AttendanceMode, OnlineURL: f.OnlineURL, Attributes: f.Attributes,
		ContactName: f.ContactName, ContactEmail: f.ContactEmail, Tags: f.Tags, URL: f.URL,
		OrganizationID: f.OrgID, Pricing: f.Pricing, LocationID: f.LocationID, Location: f.LocReq,
		Musicians: f.MusicianIDs, NoLiveMusic: f.NoLiveMusic, Instructors: f.InstructorIDs,
		Dances: f.DanceIDs, ImageAIGenerated: f.ImageAIGenerated,
	}
}

func (f eventForm) updateReq() EventUpdateReq {
	return EventUpdateReq{
		Title: f.Title, Description: f.Description, StartTime: f.StartTime, EndTime: f.EndTime,
		HasBall: f.hasBall(), HasWorkshop: f.hasWorkshop(), HasFestival: f.hasFestival(),
		BookingURL: f.BookingURL, Food: f.Food, Drink: f.Drink, FloorCondition: f.FloorCondition,
		AttendanceMode: f.AttendanceMode, OnlineURL: f.OnlineURL, Attributes: f.Attributes,
		ContactName: f.ContactName, ContactEmail: f.ContactEmail, Tags: f.Tags, URL: f.URL,
		OrganizationID: f.OrgID, Pricing: f.Pricing, LocationID: f.LocationID, Location: f.LocReq,
		Musicians: f.MusicianIDs, NoLiveMusic: f.NoLiveMusic, Instructors: f.InstructorIDs,
		Dances: f.DanceIDs, ImageAIGenerated: f.ImageAIGenerated,
	}
}

// fillLocation puts the chosen or typed venue into ev for the re-shown form.
func (f eventForm) fillLocation(ev *Event) {
	if f.SelectedLocID > 0 {
		id := f.SelectedLocID
		ev.LocationID = &id
	} else if f.NewLoc {
		ev.LocationID = nil
		ev.Location = typedNewLocation(f.LocReq)
	}
}

// loadTemplateOverride reads the template a suggestion acceptance applies
// (tpl_id, tpl_fields); nil when none or unreadable.
func loadTemplateOverride(r *http.Request, db *sql.DB) (*templateEventData, map[string]bool) {
	tplID, err := strconv.Atoi(r.FormValue("tpl_id"))
	if err != nil || tplID <= 0 {
		return nil, nil
	}
	tpl, err := getTemplate(db, tplID)
	if err != nil {
		return nil, nil
	}
	var td templateEventData
	if err := json.Unmarshal([]byte(tpl.Data), &td); err != nil {
		return nil, nil
	}
	fields := make(map[string]bool)
	if r.MultipartForm != nil {
		for _, f := range r.MultipartForm.Value["tpl_fields"] {
			fields[f] = true
		}
	}
	return &td, fields
}
