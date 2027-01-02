package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/ademant/dansal/internal/logging"
	"github.com/ademant/dansal/internal/sqlitedb"
)

// ── Event Templates ───────────────────────────────────────────────────────────

type AdminTemplatesData struct {
	Templates []EventTemplate
	OrgMap    map[int]Organization
	PinnedIDs map[int]bool
}

func adminTemplatesHandler(cfg *Config, tmpls *Templates, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		ts, err := listTemplates(db, su.ID, orgIDsForTemplates(r, client, su))
		if err != nil {
			logging.Errorf("admin templates: could not load templates: %v", err)
		}
		orgs, err := client.GetOrganizations(r.Context())
		if err != nil {
			logging.Errorf("admin templates: could not load organizations: %v", err)
		}
		orgMap := buildOrgMap(orgs)
		pinnedIDs, err := listPinnedTemplateIDs(db, su.ID)
		if err != nil {
			logging.Errorf("admin templates: could not load pinned templates: %v", err)
		}
		title := i18n.T(r, "admin_templates_title")
		renderTemplate(w, tmpls.adminTemplates, tmplData(r, cfg, i18n, title, AdminTemplatesData{
			Templates: ts,
			OrgMap:    orgMap,
			PinnedIDs: pinnedIDs,
		}))
	}
}

// saveEventAsTemplate builds a template from ev's current field values and
// persists it. Shared by adminTemplateSaveHandler (event.html's standalone
// "save as template" action, operating on an already-fully-saved event) and
// the unified event form's intent=save-template path (which saves the main
// form first, then calls this against the freshly-saved event).
func saveEventAsTemplate(db *sql.DB, userID int, orgID *int, name string, ev Event) (int64, error) {
	data, err := json.Marshal(templateDataFromEvent(ev))
	if err != nil {
		logging.Errorf("save template: could not marshal template data: %v", err)
		return 0, err
	}
	return saveTemplate(db, userID, orgID, nil, nil, name, string(data))
}

func adminTemplateSaveHandler(cfg *Config, db *sql.DB, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		eventID, ok := intPathValueOr400(w, r, "id", "bad id")
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		name := strings.TrimSpace(r.FormValue("name"))
		if name == "" {
			http.Error(w, "name is required", http.StatusBadRequest)
			return
		}
		ev, err := client.GetEvent(r.Context(), eventID)
		if err != nil {
			http.Error(w, "event not found", http.StatusNotFound)
			return
		}
		var orgID *int
		if v := strings.TrimSpace(r.FormValue("org_id")); v != "" {
			if n, err2 := strconv.Atoi(v); err2 == nil && n > 0 {
				orgID = &n
			}
		}
		wantsJSON := r.Header.Get("Accept") == "application/json"
		jsonResp := func(status int, ok bool, errMsg string) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			if ok {
				json.NewEncoder(w).Encode(map[string]any{"ok": true})
			} else {
				json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": errMsg})
			}
		}
		if _, err := saveEventAsTemplate(db, su.ID, orgID, name, ev); err != nil {
			if sqlitedb.IsUnique(err) {
				if wantsJSON {
					jsonResp(http.StatusConflict, false, "a template with that name already exists")
				} else {
					http.Error(w, "a template with that name already exists", http.StatusConflict)
				}
			} else {
				if wantsJSON {
					jsonResp(http.StatusInternalServerError, false, "save failed")
				} else {
					http.Error(w, "save failed", http.StatusInternalServerError)
				}
			}
			return
		}
		if wantsJSON {
			jsonResp(http.StatusOK, true, "")
			return
		}
		http.Redirect(w, r, "/admin/templates", http.StatusSeeOther)
	}
}

func adminTemplateDeleteHandler(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		if err := deleteTemplate(db, id, su.ID, su.Role == "admin"); err != nil {
			logging.Errorf("delete template %d: %v", id, err)
		}
		http.Redirect(w, r, "/admin/templates", http.StatusSeeOther)
	}
}

// templatePinRedirectTarget lets both /admin/templates and the dashboard's
// "Your Presets" section post to the same pin/unpin endpoints and land back
// where the user started.
func templatePinRedirectTarget(r *http.Request) string {
	if r.URL.Query().Get("from") == "dashboard" {
		return "/dashboard"
	}
	return "/admin/templates"
}

func adminTemplatePinHandler(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		if err := pinTemplate(db, su.ID, id); err != nil {
			logging.Errorf("pin template %d: %v", id, err)
		}
		http.Redirect(w, r, templatePinRedirectTarget(r), http.StatusSeeOther)
	}
}

func adminTemplateUnpinHandler(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		if err := unpinTemplate(db, su.ID, id); err != nil {
			logging.Errorf("unpin template %d: %v", id, err)
		}
		http.Redirect(w, r, templatePinRedirectTarget(r), http.StatusSeeOther)
	}
}

// canAccessTemplate reports whether su may read/apply t: its owner, a member
// of the org it's scoped to, or an admin. Mirrors the owner-or-org-member
// rule listTemplates already uses to decide what a user sees in the picker;
// enforced here too since ids are sequential and enumerable (#1001).
func canAccessTemplate(t EventTemplate, su *SessionUser, orgIDs []int) bool {
	if su.Role == "admin" || t.UserID == su.ID {
		return true
	}
	if t.OrgID != nil {
		for _, oid := range orgIDs {
			if oid == *t.OrgID {
				return true
			}
		}
	}
	return false
}

func adminTemplateDataHandler(db *sql.DB, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		t, err := getTemplate(db, id)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if !canAccessTemplate(t, su, memberOrgIDs(r, client, su)) {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(t.Data))
	}
}

type AdminTemplateAssignData struct {
	EventIDs  []int
	Templates []EventTemplate
}

func adminTemplateAssignPageHandler(cfg *Config, tmpls *Templates, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		var eventIDs []int
		for _, v := range r.URL.Query()["event_ids"] {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				eventIDs = append(eventIDs, n)
			}
		}
		if len(eventIDs) == 0 {
			http.Redirect(w, r, "/admin/events", http.StatusSeeOther)
			return
		}
		ts, err := listTemplates(db, su.ID, orgIDsForTemplates(r, client, su))
		if err != nil {
			logging.Errorf("admin template assign: could not load templates: %v", err)
		}
		title := i18n.T(r, "admin_template_assign_title")
		renderTemplate(w, tmpls.adminTemplateAssign, tmplData(r, cfg, i18n, title, AdminTemplateAssignData{
			EventIDs:  eventIDs,
			Templates: ts,
		}))
	}
}

func adminTemplateAssignApplyHandler(cfg *Config, db *sql.DB, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		var eventIDs []int
		for _, v := range r.Form["event_ids"] {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				eventIDs = append(eventIDs, n)
			}
		}
		if len(eventIDs) == 0 {
			http.Redirect(w, r, "/admin/events", http.StatusSeeOther)
			return
		}
		templateID, err := strconv.Atoi(r.FormValue("template_id"))
		if err != nil || templateID == 0 {
			http.Error(w, "template_id required", http.StatusBadRequest)
			return
		}
		tpl, err := getTemplate(db, templateID)
		if err != nil {
			http.Error(w, "template not found", http.StatusNotFound)
			return
		}
		if !canAccessTemplate(tpl, su, memberOrgIDs(r, client, su)) {
			http.Error(w, "template not found", http.StatusNotFound)
			return
		}
		var td templateEventData
		if err := json.Unmarshal([]byte(tpl.Data), &td); err != nil {
			http.Error(w, "bad template data", http.StatusInternalServerError)
			return
		}
		fields := make(map[string]bool)
		for _, f := range r.Form["fields"] {
			fields[f] = true
		}

		// Pre-fetch locations if needed for template location resolution.
		var tplLocations []Location
		if fields["loc"] && td.LocID > 0 {
			tplLocations = client.FetchRefBundle(r.Context()).Locations
		}

		token := getSessionToken(r)
		for _, evID := range eventIDs {
			ev, err := client.GetEvent(r.Context(), evID)
			if err != nil {
				logging.Errorf("template assign get event %d: %v", evID, err)
				continue
			}
			var danceIDs []int
			drows, err := db.QueryContext(r.Context(), "SELECT dance_id FROM event_dances WHERE event_id = ?", evID)
			if err != nil {
				logging.Errorf("template assign event_dances query %d: %v", evID, err)
				continue
			}
			for drows.Next() {
				var did int
				if err := drows.Scan(&did); err != nil {
					drows.Close()
					logging.Errorf("template assign event_dances scan %d: %v", evID, err)
					continue
				}
				danceIDs = append(danceIDs, did)
			}
			drows.Close()
			var musicianIDs []int
			for _, m := range ev.Musicians {
				musicianIDs = append(musicianIDs, m.ID)
			}
			req := EventUpdateReq{
				Title:              ev.Title,
				Description:        ev.Description,
				StartTime:          ev.StartTime,
				EndTime:            ev.EndTime,
				HasBall:            ev.HasBall,
				HasWorkshop:        ev.HasWorkshop,
				HasFestival:        ev.HasFestival,
				WorkshopDifficulty: ev.WorkshopDifficulty,
				IsCancelled:        ev.IsCancelled,
				IsPublished:        ev.IsPublished,
				BookingURL:         ev.BookingURL,
				Availability:       ev.Availability,
				TicketsTotal:       ev.TicketsTotal,
				BookingEnabled:     ev.BookingEnabled,
				Food:               ev.Food,
				Drink:              ev.Drink,
				Attributes:         ev.Attributes,
				ContactName:        ev.ContactName,
				ContactEmail:       ev.ContactEmail,
				Tags:               ev.Tags,
				URL:                ev.URL,
				OrganizationID:     ev.OrganizationID,
				Pricing:            ev.Pricing,
				LocationID:         ev.LocationID,
				Musicians:          musicianIDs,
				Dances:             danceIDs,
			}
			applyTemplateFields(&req, &td, fields, tplLocations)
			if _, err := client.UpdateEvent(r.Context(), evID, req, token); err != nil {
				logging.Errorf("template assign update event %d: %v", evID, err)
			}
			if fields["timetable"] && len(td.Timetable) > 0 {
				var ttEntries []TimetableEntryReq
				for _, e := range td.Timetable {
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
				if err := client.ReplaceTimetable(r.Context(), evID, ttEntries, token); err != nil {
					logging.Errorf("template assign timetable event %d: %v", evID, err)
				}
			}
		}
		http.Redirect(w, r, "/admin/events", http.StatusSeeOther)
	}
}

type templateEventData struct {
	URL                string           `json:"url"`
	BookingURL         string           `json:"booking_url"`
	StartTime          string           `json:"start_time"`
	EndTime            string           `json:"end_time"`
	HasBall            bool             `json:"has_ball"`
	HasWorkshop        bool             `json:"has_workshop"`
	HasFestival        bool             `json:"has_festival"`
	WorkshopDifficulty string           `json:"workshop_difficulty"`
	OrgID              int              `json:"org_id"`
	LocID              int              `json:"loc_id"`
	PricingType        string           `json:"pricing_type"`
	PricingAmount      float64          `json:"pricing_amount"`
	PricingCurrency    string           `json:"pricing_currency"`
	PricingLines       []Price          `json:"pricing_lines"`
	Tags               []string         `json:"tags"`
	DanceIDs           []int            `json:"dance_ids"`
	Food               string           `json:"food"`
	Drink              string           `json:"drink"`
	FloorCondition     string           `json:"floor_condition"`
	Attributes         map[string]bool  `json:"attributes,omitempty"`
	ContactName        string           `json:"contact_name,omitempty"`
	ContactEmail       string           `json:"contact_email,omitempty"`
	TicketsTotal       int              `json:"tickets_total"`
	BookingEnabled     bool             `json:"booking_enabled"`
	Timetable          []TimetableEntry `json:"timetable"`
}

func templateDataFromEvent(ev Event) templateEventData {
	d := templateEventData{
		URL:                ev.URL,
		BookingURL:         ev.BookingURL,
		StartTime:          ev.StartTime,
		EndTime:            ev.EndTime,
		HasBall:            ev.HasBall,
		HasWorkshop:        ev.HasWorkshop,
		HasFestival:        ev.HasFestival,
		WorkshopDifficulty: ev.WorkshopDifficulty,
		Tags:               ev.Tags,
		Food:               ev.Food,
		Drink:              ev.Drink,
		FloorCondition:     ev.FloorCondition,
		Attributes:         ev.Attributes,
		ContactName:        ev.ContactName,
		ContactEmail:       ev.ContactEmail,
		TicketsTotal:       ev.TicketsTotal,
		BookingEnabled:     ev.BookingEnabled,
		Timetable:          ev.Timetable,
	}
	if ev.OrganizationID != nil {
		d.OrgID = *ev.OrganizationID
	}
	if ev.LocationID != nil {
		d.LocID = *ev.LocationID
	}
	if p := ev.Pricing; p != nil {
		d.PricingType = p.Type
		d.PricingAmount = p.Amount
		d.PricingCurrency = p.Currency
		d.PricingLines = p.Prices
	}
	return d
}

// templateAccessible mirrors listTemplates' access rule (owner, or org member
// for an org-scoped template; admins see everything) for the single-template
// lookup used by the ?tpl_id= prefill path, so a guessed/stale template ID
// belonging to another user's personal or a foreign org's template can't leak
// its contents.
func templateAccessible(tpl EventTemplate, userID int, isAdmin bool, orgIDs []int) bool {
	if isAdmin || tpl.UserID == userID {
		return true
	}
	if tpl.OrgID == nil {
		return false
	}
	for _, oid := range orgIDs {
		if oid == *tpl.OrgID {
			return true
		}
	}
	return false
}

// prefillFromTemplate builds an EventPrefill from a saved template — the
// counterpart to prefillFromEvent for the dashboard's "+ New event" preset
// shortcut (/admin/events/new?tpl_id=...). Title/description are
// deliberately left blank: templates don't carry them (see
// templateEventData), unlike clone_from which copies an existing event's
// title as a starting point.
func prefillFromTemplate(td templateEventData) *EventPrefill {
	pf := &EventPrefill{
		URL:                td.URL,
		BookingURL:         td.BookingURL,
		HasBall:            td.HasBall,
		HasWorkshop:        td.HasWorkshop,
		HasFestival:        td.HasFestival,
		WorkshopDifficulty: td.WorkshopDifficulty,
		StartTime:          isoTimeStr(td.StartTime),
		EndTime:            isoTimeStr(td.EndTime),
		OrgID:              td.OrgID,
		LocID:              td.LocID,
		PricingType:        td.PricingType,
		PricingAmount:      td.PricingAmount,
		PricingCurrency:    td.PricingCurrency,
		PricingLines:       td.PricingLines,
		Tags:               td.Tags,
		DanceIDs:           td.DanceIDs,
		Food:               td.Food,
		Drink:              td.Drink,
		TicketsTotal:       td.TicketsTotal,
		BookingEnabled:     td.BookingEnabled,
		Timetable:          td.Timetable,
	}
	return pf
}

// templateTimeString wraps a bare "HH:MM" (from a <input type=time>) in a
// placeholder-date RFC3339 string, since templateEventData.StartTime/EndTime
// (unlike Timetable entries, which store bare "HH:MM") is read back via
// isoTimeStr, which expects a full timestamp of at least 16 characters.
func templateTimeString(hhmm string) string {
	if hhmm == "" {
		return ""
	}
	return "2000-01-01T" + hhmm + ":00Z"
}

// mergeTemplateTime handles both HH:MM (old template format) and full RFC3339
// (new format). For HH:MM it replaces the time portion of eventTime while
// keeping its date and timezone suffix, avoiding a 400 from the API.
func mergeTemplateTime(eventTime, templateTime string) string {
	if len(templateTime) == 5 && templateTime[2] == ':' && len(eventTime) >= 19 {
		// HH:MM — graft onto the event's date, preserving any timezone suffix
		suffix := ""
		if len(eventTime) > 19 {
			suffix = eventTime[19:]
		}
		return eventTime[:11] + templateTime + ":00" + suffix
	}
	return templateTime
}

// fetchTemplateData looks up a template's JSON from web.db by ID.
// Returns "" when templateID is nil or the template isn't found.
func fetchTemplateData(db *sql.DB, templateID *int) string {
	if templateID == nil {
		return ""
	}
	tpl, err := getTemplate(db, *templateID)
	if err != nil {
		return ""
	}
	return tpl.Data
}

// applyTemplateFields copies selected fields from td into req.
// locations is used to resolve td.LocID; passing nil skips the location lookup.
// templateFieldSet carries the subset of event fields the template-override
// path writes, so one implementation serves both EventCreateReq and
// EventUpdateReq.
type templateFieldSet struct {
	StartTime          string
	EndTime            string
	OrgID              *int
	Location           EventLocReq
	HasBall            bool
	HasWorkshop        bool
	HasFestival        bool
	WorkshopDifficulty string
	URL                string
	BookingURL         string
	Pricing            *Pricing
	Tags               []string
	Dances             []int
	Food               string
	Drink              string
	FloorCondition     string
	BookingEnabled     bool
	TicketsTotal       int
}

func applyTemplateFieldsTo(t *templateFieldSet, td *templateEventData, fields map[string]bool, locations []Location) {
	if fields["timing"] {
		t.StartTime = mergeTemplateTime(t.StartTime, td.StartTime)
		t.EndTime = mergeTemplateTime(t.EndTime, td.EndTime)
	}
	if fields["org"] && td.OrgID > 0 {
		oid := td.OrgID
		t.OrgID = &oid
	}
	if fields["loc"] && td.LocID > 0 {
		for _, l := range locations {
			if l.ID == td.LocID {
				t.Location = EventLocReq{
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
	if fields["type_flags"] {
		t.HasBall = td.HasBall
		t.HasWorkshop = td.HasWorkshop
		t.HasFestival = td.HasFestival
		t.WorkshopDifficulty = td.WorkshopDifficulty
	}
	if fields["url"] {
		t.URL = td.URL
		t.BookingURL = td.BookingURL
	}
	if fields["pricing"] {
		if td.PricingType != "" && td.PricingType != "none" {
			p := &Pricing{Type: td.PricingType}
			switch td.PricingType {
			case "single":
				p.Amount = td.PricingAmount
				p.Currency = td.PricingCurrency
			case "multiple":
				p.Prices = td.PricingLines
			}
			t.Pricing = p
		} else {
			t.Pricing = nil
		}
	}
	if fields["tags"] {
		t.Tags = td.Tags
	}
	if fields["dances"] {
		t.Dances = td.DanceIDs
	}
	if fields["food_drink"] {
		t.Food = td.Food
		t.Drink = td.Drink
		t.FloorCondition = td.FloorCondition
	}
	if fields["booking"] {
		t.BookingEnabled = td.BookingEnabled
		t.TicketsTotal = td.TicketsTotal
	}
}

func applyTemplateFields(req *EventUpdateReq, td *templateEventData, fields map[string]bool, locations []Location) {
	t := templateFieldSet{
		StartTime: req.StartTime, EndTime: req.EndTime, OrgID: req.OrganizationID,
		Location: req.Location, HasBall: req.HasBall, HasWorkshop: req.HasWorkshop,
		HasFestival: req.HasFestival, WorkshopDifficulty: req.WorkshopDifficulty,
		URL: req.URL, BookingURL: req.BookingURL, Pricing: req.Pricing,
		Tags: req.Tags, Dances: req.Dances, Food: req.Food, Drink: req.Drink,
		FloorCondition: req.FloorCondition, BookingEnabled: req.BookingEnabled,
		TicketsTotal: req.TicketsTotal,
	}
	applyTemplateFieldsTo(&t, td, fields, locations)
	req.StartTime = t.StartTime
	req.EndTime = t.EndTime
	req.OrganizationID = t.OrgID
	req.Location = t.Location
	req.HasBall = t.HasBall
	req.HasWorkshop = t.HasWorkshop
	req.HasFestival = t.HasFestival
	req.WorkshopDifficulty = t.WorkshopDifficulty
	req.URL = t.URL
	req.BookingURL = t.BookingURL
	req.Pricing = t.Pricing
	req.Tags = t.Tags
	req.Dances = t.Dances
	req.Food = t.Food
	req.Drink = t.Drink
	req.FloorCondition = t.FloorCondition
	req.BookingEnabled = t.BookingEnabled
	req.TicketsTotal = t.TicketsTotal
}

// applyTemplateFieldsCreate mirrors applyTemplateFields for the create path.
// EventCreateReq has no BookingEnabled/TicketsTotal fields (the create API
// doesn't support them yet), so the "booking" field set is a no-op here.
func applyTemplateFieldsCreate(req *EventCreateReq, td *templateEventData, fields map[string]bool, locations []Location) {
	t := templateFieldSet{
		StartTime: req.StartTime, EndTime: req.EndTime, OrgID: req.OrganizationID,
		Location: req.Location, HasBall: req.HasBall, HasWorkshop: req.HasWorkshop,
		HasFestival: req.HasFestival, WorkshopDifficulty: req.WorkshopDifficulty,
		URL: req.URL, BookingURL: req.BookingURL, Pricing: req.Pricing,
		Tags: req.Tags, Dances: req.Dances, Food: req.Food, Drink: req.Drink,
		FloorCondition: req.FloorCondition,
	}
	applyTemplateFieldsTo(&t, td, fields, locations)
	req.StartTime = t.StartTime
	req.EndTime = t.EndTime
	req.OrganizationID = t.OrgID
	req.Location = t.Location
	req.HasBall = t.HasBall
	req.HasWorkshop = t.HasWorkshop
	req.HasFestival = t.HasFestival
	req.WorkshopDifficulty = t.WorkshopDifficulty
	req.URL = t.URL
	req.BookingURL = t.BookingURL
	req.Pricing = t.Pricing
	req.Tags = t.Tags
	req.Dances = t.Dances
	req.Food = t.Food
	req.Drink = t.Drink
	req.FloorCondition = t.FloorCondition
}

func adminTemplateNewPageHandler(cfg *Config, tmpls *Templates, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		bundle := client.FetchRefBundle(r.Context())
		userOrgs := userOrgsFor(r, client, su, bundle)

		var prefill *EventPrefill
		oid, _ := strconv.Atoi(r.URL.Query().Get("org_id"))
		if oid > 0 {
			prefill = &EventPrefill{OrgID: oid}
		}
		event := eventFromPrefill(prefill)
		locOrgFirst, locOthers := splitEventLocations(bundle.Locations, event)

		title := i18n.T(r, "admin_template_new_title")
		renderTemplate(w, tmpls.adminEventForm, tmplData(r, cfg, i18n, title, AdminEventFormData{
			IsNew:          true,
			IsTemplateMode: true,
			Event:          event,
			Organizations:  bundle.Orgs,
			Locations:      topLevelLocations(bundle.Locations),
			LocOrgFirst:    locOrgFirst,
			LocOthers:      locOthers,
			Dances:         bundle.Dances,
			UserOrgs:       userOrgs,
			Prefill:        prefill,
		}))
	}
}

// templateFormResult is what parseTemplateForm extracts from a submitted
// evt-form (in IsTemplateMode) — shared by both the create and edit
// handlers so the two can never drift on which fields a template captures.
type templateFormResult struct {
	Name     string
	OrgID    *int
	DataJSON string
	Err      SaveError // zero Key on success (#1421)
}

// parseTemplateForm reads tpl_name/tpl_org_id plus every regular event-form
// field submitted in template mode into a templateEventData blob ready to
// hand to saveTemplate/updateTemplate. r must already have had
// ParseMultipartForm called (evt-form is multipart, for the image upload
// field outside template mode).
func parseTemplateForm(r *http.Request, client *DansalClient, bundle RefBundle) templateFormResult {
	name := strings.TrimSpace(r.FormValue("tpl_name"))
	if name == "" {
		return templateFormResult{Err: SaveError{Key: "admin_template_name_required"}}
	}

	var tplOrgID *int
	if v := strings.TrimSpace(r.FormValue("tpl_org_id")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			tplOrgID = &n
		}
	}

	var orgID int
	if orgPtr, err := parseOrgChoice(r, client); err != nil {
		return templateFormResult{Err: adminSaveError(err)}
	} else if orgPtr != nil {
		orgID = *orgPtr
	}

	var locID int
	if r.FormValue("loc_choice") == "existing" {
		if v := r.FormValue("loc_id"); v != "" {
			locID, _ = strconv.Atoi(v)
		}
	}

	pricing := parsePricing(r)

	tags := r.Form["tags"]
	danceIDs, _, _ := parseEventIDs(r)

	ttEntries := parseTimetableFormEntries(r, bundle.Musicians, bundle.Instructors, bundle.Locations)

	td := templateEventData{
		URL:                strings.TrimSpace(r.FormValue("url")),
		BookingURL:         strings.TrimSpace(r.FormValue("booking_url")),
		StartTime:          templateTimeString(r.FormValue("start_time")),
		EndTime:            templateTimeString(r.FormValue("end_time")),
		HasBall:            slices.Contains(tags, "bal-folk"),
		HasWorkshop:        slices.Contains(tags, "dance-workshop") || slices.Contains(tags, "musician-workshop"),
		HasFestival:        slices.Contains(tags, "festival"),
		WorkshopDifficulty: r.FormValue("workshop_difficulty"),
		OrgID:              orgID,
		LocID:              locID,
		Tags:               tags,
		DanceIDs:           danceIDs,
		Food:               formRadio(r, "food"),
		Drink:              formRadio(r, "drink"),
		FloorCondition:     r.FormValue("floor_condition"),
		Attributes:         eventAttrsFromForm(r),
		ContactName:        strings.TrimSpace(r.FormValue("contact_name")),
		ContactEmail:       strings.TrimSpace(r.FormValue("contact_email")),
		BookingEnabled:     r.FormValue("booking_enabled") != "",
		Timetable:          ttEntries,
	}
	if pricing != nil {
		td.PricingType = pricing.Type
		td.PricingAmount = pricing.Amount
		td.PricingCurrency = pricing.Currency
		td.PricingLines = pricing.Prices
	}
	if n, err := strconv.Atoi(r.FormValue("tickets_total")); err == nil {
		td.TicketsTotal = n
	}

	data, err := json.Marshal(td)
	if err != nil {
		return templateFormResult{Err: adminSaveError(err)}
	}
	return templateFormResult{Name: name, OrgID: tplOrgID, DataJSON: string(data)}
}

// templateDataToEvent is the reverse of templateDataFromEvent: it rebuilds
// an Event from a template's stored JSON so /admin/templates/{id}/edit can
// prefill the same unified form used to create it (#1086). locByID backs
// the location picker/topLocationID (a template's location may be a room,
// which needs its parent resolved the same way a real event's does).
func templateDataToEvent(td templateEventData, locByID map[int]Location) Event {
	ev := Event{
		URL:                td.URL,
		BookingURL:         td.BookingURL,
		HasBall:            td.HasBall,
		HasWorkshop:        td.HasWorkshop,
		HasFestival:        td.HasFestival,
		WorkshopDifficulty: td.WorkshopDifficulty,
		Tags:               td.Tags,
		Food:               td.Food,
		Drink:              td.Drink,
		FloorCondition:     td.FloorCondition,
		Attributes:         td.Attributes,
		ContactName:        td.ContactName,
		ContactEmail:       td.ContactEmail,
		TicketsTotal:       td.TicketsTotal,
		BookingEnabled:     td.BookingEnabled,
		Timetable:          td.Timetable,
	}
	if td.OrgID > 0 {
		orgID := td.OrgID
		ev.OrganizationID = &orgID
	}
	if td.LocID > 0 {
		locID := td.LocID
		ev.LocationID = &locID
		if loc, ok := locByID[td.LocID]; ok {
			ev.Location = &loc
		}
	}
	if td.PricingType != "" {
		ev.Pricing = &Pricing{
			Type:     td.PricingType,
			Amount:   td.PricingAmount,
			Currency: td.PricingCurrency,
			Prices:   td.PricingLines,
		}
	}
	return ev
}

func adminTemplateCreateHandler(cfg *Config, tmpls *Templates, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		// evt-form is enctype="multipart/form-data" (it doubles as the image
		// upload form outside template mode); a plain r.ParseForm() never
		// reads a multipart body, so every field including tpl_name always
		// arrived empty here regardless of what was typed.
		if err := parseMultipartWithLimit(w, r, maxEventImageMultipartSize); err != nil {
			http.Error(w, "bad request", multipartErrStatus(err))
			return
		}
		bundle := client.FetchRefBundle(r.Context())
		userOrgs := userOrgsFor(r, client, su, bundle)

		renderErr := func(se SaveError) {
			title := i18n.T(r, "admin_template_new_title")
			renderTemplate(w, tmpls.adminEventForm, tmplData(r, cfg, i18n, title, AdminEventFormData{
				IsNew:          true,
				IsTemplateMode: true,
				Organizations:  bundle.Orgs,
				Locations:      topLevelLocations(bundle.Locations),
				Dances:         bundle.Dances,
				UserOrgs:       userOrgs,
				ErrorKey:       se.Key,
				ErrorDetail:    se.Detail,
				ErrorField:     se.Field, ErrorCode: se.Code,
				ErrorRef: se.Ref,
			}))
		}

		res := parseTemplateForm(r, client, bundle)
		if res.Err.Key != "" {
			renderErr(res.Err)
			return
		}
		if _, err := saveTemplate(db, su.ID, res.OrgID, nil, nil, res.Name, res.DataJSON); err != nil {
			logging.Errorf("save template error: %v", err)
			renderErr(adminSaveError(err))
			return
		}
		http.Redirect(w, r, "/admin/templates", http.StatusSeeOther)
	}
}

// adminTemplateEditPageHandler serves GET /admin/templates/{id}/edit,
// reusing admin_event_form.html the same way /admin/templates/new does
// (IsTemplateMode:true, IsNew:true — a template never has a real underlying
// Event, so every .IsNew-gated "existing event" feature in the shared form,
// e.g. the timetable editor link or additional-venues management, stays
// correctly hidden exactly as it already does for a brand new template),
// but prefills every field from the template's stored JSON (#1086).
func adminTemplateEditPageHandler(cfg *Config, tmpls *Templates, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		tpl, err := getTemplate(db, id)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if su.Role != "admin" && tpl.UserID != su.ID {
			http.NotFound(w, r)
			return
		}

		var td templateEventData
		if err := json.Unmarshal([]byte(tpl.Data), &td); err != nil {
			logging.Errorf("admin template edit: bad stored data for template %d: %v", id, err)
		}

		bundle := client.FetchRefBundle(r.Context())
		userOrgs := userOrgsFor(r, client, su, bundle)

		locByID := make(map[int]Location, len(bundle.Locations))
		for _, l := range bundle.Locations {
			locByID[l.ID] = l
		}
		event := templateDataToEvent(td, locByID)
		locOrgFirst, locOthers := splitEventLocations(bundle.Locations, event)

		title := i18n.T(r, "admin_template_edit_title")
		renderTemplate(w, tmpls.adminEventForm, tmplData(r, cfg, i18n, title, AdminEventFormData{
			IsNew:              true,
			IsTemplateMode:     true,
			Event:              event,
			Organizations:      bundle.Orgs,
			Locations:          topLevelLocations(bundle.Locations),
			LocOrgFirst:        locOrgFirst,
			LocOthers:          locOthers,
			Dances:             bundle.Dances,
			SelectedDanceNames: buildSelectedDanceNamesFromIDs(td.DanceIDs, bundle.Dances),
			UserOrgs:           userOrgs,
			TplID:              id,
			TplName:            tpl.Name,
			TplOrgID:           tpl.OrgID,
		}))
	}
}

// adminTemplateEditSaveHandler serves POST /admin/templates/{id}/edit.
func adminTemplateEditSaveHandler(cfg *Config, tmpls *Templates, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		tpl, err := getTemplate(db, id)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if su.Role != "admin" && tpl.UserID != su.ID {
			http.NotFound(w, r)
			return
		}
		if err := parseMultipartWithLimit(w, r, maxEventImageMultipartSize); err != nil {
			http.Error(w, "bad request", multipartErrStatus(err))
			return
		}
		bundle := client.FetchRefBundle(r.Context())
		userOrgs := userOrgsFor(r, client, su, bundle)

		renderErr := func(se SaveError) {
			title := i18n.T(r, "admin_template_edit_title")
			renderTemplate(w, tmpls.adminEventForm, tmplData(r, cfg, i18n, title, AdminEventFormData{
				IsNew:          true,
				IsTemplateMode: true,
				Organizations:  bundle.Orgs,
				Locations:      topLevelLocations(bundle.Locations),
				Dances:         bundle.Dances,
				UserOrgs:       userOrgs,
				ErrorKey:       se.Key,
				ErrorDetail:    se.Detail,
				ErrorField:     se.Field, ErrorCode: se.Code,
				ErrorRef: se.Ref,
				TplID:    id,
				TplName:  r.FormValue("tpl_name"),
			}))
		}

		res := parseTemplateForm(r, client, bundle)
		if res.Err.Key != "" {
			renderErr(res.Err)
			return
		}
		if err := updateTemplate(db, id, su.ID, su.Role == "admin", res.OrgID, res.Name, res.DataJSON); err != nil {
			logging.Errorf("update template error: %v", err)
			renderErr(adminSaveError(err))
			return
		}
		http.Redirect(w, r, "/admin/templates", http.StatusSeeOther)
	}
}
