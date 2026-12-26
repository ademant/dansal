package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/ademant/dansal/internal/logging"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

func parseChangedAt(changedAt string) int64 {
	if changedAt == "" {
		return 0
	}
	if n, err := strconv.ParseInt(changedAt, 10, 64); err == nil {
		return n
	}
	// If it's not a Unix timestamp, try to parse as ISO timestamp
	if t, err := time.Parse(time.RFC3339, changedAt); err == nil {
		return t.Unix()
	}
	return 0
}

// ── Events ────────────────────────────────────────────────────────────────────

type AdminEventsData struct {
	// NewVenueEventIDs (#1414): unpublished events whose venue was created
	// together with the event — i.e. a suggestion that introduced a new
	// venue, flagged so the admin can rename/merge it right away.
	NewVenueEventIDs map[int]bool
	// Fill (#2221): the fill indicator of each open suggestion in the list.
	Fill map[int]FillState
	// UnpublishedPastCount/URL (#1413): on the unfiltered default view only,
	// how many unpublished events have a past date — the default view hides
	// past events, so these would otherwise be invisible.
	UnpublishedPastCount   int
	UnpublishedPastURL     string
	Events                 []Event
	Organizations          []Organization
	OrgMap                 map[int]string
	Locations              []Location
	LocationMap            map[int]Location
	Musicians              []Musician
	Dances                 []Dance
	AllTags                []Tag
	Series                 []EventSeries
	FilterIncludePast      bool
	FilterOrgID            int // -1 = no org assigned
	FilterOrgName          string
	FilterLocationID       int
	FilterLocationName     string
	FilterCity             string
	FilterDateFrom         string
	FilterDateTo           string
	FilterMusicianID       int
	FilterType             string // "ball", "workshop", "festival"
	FilterDance            string
	FilterCreatedAfter     string
	FilterSource           string
	FilterNotVerified      bool
	FilterFlagged          bool
	FilterEmailNotVerified bool
	FilterHasSource        bool
	FilterNoLocation       bool
	// FilterImportReview (#2026): "awaiting" or "rejected".
	FilterImportReview string
	// FilterSourceMissing (#2028): events no longer in their fetch source.
	FilterSourceMissing bool
	// NoVenue (#2003): for each listed event without a location, what its
	// page's structured data shows instead and any venue named in its
	// description.
	NoVenue    map[int]NoVenueInfo
	TotalCount int
	PrevURL    string
	NextURL    string
}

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

func buildGroupedTags(tags []Tag, checked map[string]bool) []TagGroup {
	order := []string{"format", "type", "level"}
	byCategory := make(map[string][]TagOption)
	for _, t := range tags {
		byCategory[t.Category] = append(byCategory[t.Category], TagOption{
			Slug:    t.Slug,
			Name:    t.Name,
			Checked: checked[t.Slug],
		})
	}
	var groups []TagGroup
	for _, cat := range order {
		if opts, ok := byCategory[cat]; ok {
			groups = append(groups, TagGroup{Category: cat, Tags: opts})
		}
	}
	return groups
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

func adminEventPublishHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		token := getSessionToken(r)
		if err := client.PublishEvent(r.Context(), id, token); err != nil {
			if code := publishBlockCode(err); code != "" {
				publishFlashRedirect(w, r, "/admin/events?unpublished=1", nil, publishBlocked(r.Context(), client, token, id, code))
				return
			}
			http.Error(w, "publish failed: "+err.Error(), http.StatusBadGateway)
			return
		}
		publishFlashRedirect(w, r, "/admin/events?unpublished=1", unusualPublished(r.Context(), client, token, []int{id}))
	}
}

// adminEventRejectHandler rejects (or un-rejects) an imported event (#2026):
// it stays unpublished and later imports keep it so.
func adminEventRejectHandler(client *DansalClient, reject bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := requireAdmin(w, r); !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		do := client.UnrejectEvent
		if reject {
			do = client.RejectEvent
		}
		if err := do(r.Context(), id, getSessionToken(r)); err != nil {
			http.Error(w, "reject failed: "+err.Error(), http.StatusBadGateway)
			return
		}
		http.Redirect(w, r, safeReferer(r, "/admin/events?import_review=1"), http.StatusSeeOther)
	}
}

// adminPendingEditHandler approves or rejects a suggester's post-publish
// edit proposal (#928), reusing the same admin/org authorization patchEvent
// already enforces on the API side.
func adminPendingEditHandler(cfg *Config, client *DansalClient, approve bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		token := getSessionToken(r)
		var actionErr error
		if approve {
			actionErr = client.ApprovePendingEdit(r.Context(), id, token)
		} else {
			r.ParseForm()
			actionErr = client.RejectPendingEdit(r.Context(), id, token, strings.TrimSpace(r.FormValue("reason")))
		}
		if actionErr != nil {
			http.Error(w, "pending edit action failed: "+actionErr.Error(), http.StatusBadGateway)
			return
		}
		http.Redirect(w, r, reviewReturn(r, fmt.Sprintf("/admin/events/%d/edit", id)), http.StatusSeeOther)
	}
}

func adminEventCancelHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		token := getSessionToken(r)
		if err := client.CancelEvent(r.Context(), id, token); err != nil {
			http.Error(w, "cancel failed: "+err.Error(), http.StatusBadGateway)
			return
		}
		go notifyIndexNow(cfg.publicBaseURL(), siteCfg.IndexNowKey(), []int{id})
		http.Redirect(w, r, safeReferer(r, fmt.Sprintf("/events/%d", id)), http.StatusSeeOther)
	}
}

func adminEventDeleteHandler(cfg *Config, db *sql.DB, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		event, fetchErr := client.GetEvent(r.Context(), id)
		if err := client.DeleteEvent(r.Context(), id, getSessionToken(r)); err != nil {
			logging.Errorf("delete event %d: %v", id, err)
		}
		invalidateAPEventCache(id) // #1471
		if fetchErr == nil && event.OrganizationID != nil {
			go deliverDeleteToFollowers(cfg, db, id, *event.OrganizationID)
		}
		http.Redirect(w, r, reviewReturn(r, "/admin/events"), http.StatusSeeOther)
	}
}

// adminEventDeclineHandler declines an unpublished suggested event (#1463): the
// API deletes it and emails the suggester the admin's reason (DSA Art. 17
// statement of reasons, #1442).
func adminEventDeclineHandler(client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		reason := strings.TrimSpace(r.FormValue("reason"))
		if err := client.DeclineEvent(r.Context(), id, getSessionToken(r), reason); err != nil {
			logging.Errorf("decline event %d: %v", id, err)
		}
		http.Redirect(w, r, reviewReturn(r, "/admin/events"), http.StatusSeeOther)
	}
}

func adminEventBulkPublishHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		token := getSessionToken(r)
		var publishedIDs []int
		var blocked []PublishBlockedEvent
		for _, s := range r.Form["event_ids"] {
			if id, err := strconv.Atoi(s); err == nil {
				err := client.PublishEvent(r.Context(), id, token)
				if err == nil {
					publishedIDs = append(publishedIDs, id)
				} else if code := publishBlockCode(err); code != "" {
					blocked = append(blocked, publishBlocked(r.Context(), client, token, id, code))
				}
			}
		}
		go notifyIndexNow(cfg.publicBaseURL(), siteCfg.IndexNowKey(), publishedIDs)
		publishFlashRedirect(w, r, "/admin/events/maintenance", unusualPublished(r.Context(), client, token, publishedIDs), blocked...)
	}
}

func adminEventBulkCancelHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		token := getSessionToken(r)
		var cancelledIDs []int
		for _, s := range r.Form["event_ids"] {
			if id, err := strconv.Atoi(s); err == nil {
				if client.CancelEvent(r.Context(), id, token) == nil {
					cancelledIDs = append(cancelledIDs, id)
				}
			}
		}
		go notifyIndexNow(cfg.publicBaseURL(), siteCfg.IndexNowKey(), cancelledIDs)
		http.Redirect(w, r, safeReferer(r, "/admin/events"), http.StatusSeeOther)
	}
}

// adminEventBulkRecheckSourceHandler re-fetches each selected event's
// import source URL and merges any changes (#1112). Best-effort: failures
// (dead link, no source, ambiguous match) are logged and skipped rather
// than aborting the whole batch.
func adminEventBulkRecheckSourceHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		token := getSessionToken(r)
		for _, s := range r.Form["event_ids"] {
			id, err := strconv.Atoi(s)
			if err != nil {
				continue
			}
			if _, err := client.RecheckEventSource(r.Context(), id, token); err != nil {
				logging.Errorf("recheck source for event %d: %v", id, err)
			}
		}
		http.Redirect(w, r, safeReferer(r, "/admin/events"), http.StatusSeeOther)
	}
}

func adminEventBulkDeleteHandler(cfg *Config, db *sql.DB, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireAdmin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		token := getSessionToken(r)
		for _, s := range r.Form["event_ids"] {
			if id, err := strconv.Atoi(s); err == nil {
				event, fetchErr := client.GetEvent(r.Context(), id)
				if err := client.DeleteEvent(r.Context(), id, token); err != nil {
					logging.Errorf("bulk delete event %d: %v", id, err)
				}
				invalidateAPEventCache(id) // #1471
				if fetchErr == nil && event.OrganizationID != nil {
					go deliverDeleteToFollowers(cfg, db, id, *event.OrganizationID)
				}
			}
		}
		http.Redirect(w, r, safeReferer(r, "/admin/events"), http.StatusSeeOther)
	}
}

func adminEventAssignSeriesHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		seriesID, _ := strconv.Atoi(r.FormValue("series_id"))
		token := getSessionToken(r)
		if seriesID > 0 {
			if err := client.AssignEventsToSeries(r.Context(), seriesID, []int{id}, token); err != nil {
				logging.Errorf("assign event %d to series %d: %v", id, seriesID, err)
			}
		}
		http.Redirect(w, r, fmt.Sprintf("/admin/events/%d/edit", id), http.StatusSeeOther)
	}
}

func adminEventRemoveFromSeriesHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		token := getSessionToken(r)
		if err := client.RemoveEventFromSeries(r.Context(), id, token); err != nil {
			logging.Errorf("remove event %d from series: %v", id, err)
		}
		http.Redirect(w, r, fmt.Sprintf("/admin/events/%d/edit", id), http.StatusSeeOther)
	}
}

func adminEventBulkAssignLocationHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		locationID, err := strconv.Atoi(r.FormValue("bulk_location_id"))
		if err != nil || locationID == 0 {
			http.Redirect(w, r, "/admin/events", http.StatusSeeOther)
			return
		}
		var ids []int
		for _, s := range r.Form["event_ids"] {
			if id, err := strconv.Atoi(s); err == nil {
				ids = append(ids, id)
			}
		}
		if len(ids) > 0 {
			if err := client.BulkSetEventLocation(r.Context(), ids, locationID, getSessionToken(r)); err != nil {
				logging.Errorf("bulk assign location %d to %d events: %v", locationID, len(ids), err)
			}
		}
		http.Redirect(w, r, safeReferer(r, "/admin/events"), http.StatusSeeOther)
	}
}

func adminEventBulkSetTimeHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		startTime := r.FormValue("bulk_start_time")
		endTime := r.FormValue("bulk_end_time")
		if startTime == "" && endTime == "" {
			http.Redirect(w, r, safeReferer(r, "/admin/events"), http.StatusSeeOther)
			return
		}
		var ids []int
		for _, s := range r.Form["event_ids"] {
			if id, err := strconv.Atoi(s); err == nil {
				ids = append(ids, id)
			}
		}
		if len(ids) > 0 {
			if err := client.BulkSetEventTime(r.Context(), ids, startTime, endTime, getSessionToken(r)); err != nil {
				logging.Errorf("bulk set time on %d events: %v", len(ids), err)
			}
		}
		http.Redirect(w, r, safeReferer(r, "/admin/events"), http.StatusSeeOther)
	}
}

func adminEventBulkAssignSeriesHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		var ids []int
		for _, s := range r.Form["event_ids"] {
			if id, err := strconv.Atoi(s); err == nil {
				ids = append(ids, id)
			}
		}
		if len(ids) == 0 {
			http.Redirect(w, r, "/admin/events", http.StatusSeeOther)
			return
		}

		token := getSessionToken(r)
		seriesIDStr := r.FormValue("bulk_series_id")
		seriesID, _ := strconv.Atoi(seriesIDStr)

		if seriesID > 0 {
			// Path A: assign to existing series
			if err := client.AssignEventsToSeries(r.Context(), seriesID, ids, token); err != nil {
				logging.Errorf("bulk assign %d events to series %d: %v", len(ids), seriesID, err)
			}
			http.Redirect(w, r, safeReferer(r, "/admin/events"), http.StatusSeeOther)
			return
		}

		// Path B: new series — validate common org
		orgIDSet := map[int]bool{}
		for _, id := range ids {
			orgStr := r.FormValue(fmt.Sprintf("event_org_%d", id))
			if orgID, err := strconv.Atoi(orgStr); err == nil && orgID > 0 {
				orgIDSet[orgID] = true
			}
		}
		if len(orgIDSet) > 1 {
			// conflicting orgs — show error
			series, _ := client.GetSeriesList(r.Context(), token)
			orgs, _ := client.GetOrganizations(r.Context())
			locs, _ := client.GetLocations(r.Context())
			title := i18n.T(r, "series_new")
			renderTemplate(w, tmpls.adminSeriesNew, tmplData(r, cfg, i18n, title, AdminSeriesNewData{
				Locations: locs,
				Orgs:      orgs,
				IsAdmin:   user.Role == "admin",
				ErrorKey:  "evt_bulk_series_org_error",
				Series:    series,
			}))
			return
		}

		// Build redirect to series/new with prefill
		commonOrgID := 0
		for id := range orgIDSet {
			commonOrgID = id
		}
		firstID := ids[0]
		idStrs := make([]string, len(ids))
		for i, id := range ids {
			idStrs[i] = strconv.Itoa(id)
		}
		q := url.Values{}
		q.Set("ids", strings.Join(idStrs, ","))
		q.Set("prefill_event_id", strconv.Itoa(firstID))
		if commonOrgID > 0 {
			q.Set("org_id", strconv.Itoa(commonOrgID))
		}
		http.Redirect(w, r, "/admin/series/new?"+q.Encode(), http.StatusSeeOther)
	}
}

func adminEventBulkSetAttributesHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		var ids []int
		for _, s := range r.Form["event_ids"] {
			if id, err := strconv.Atoi(s); err == nil {
				ids = append(ids, id)
			}
		}
		if len(ids) == 0 {
			http.Redirect(w, r, "/admin/events", http.StatusSeeOther)
			return
		}
		token := getSessionToken(r)
		// Location and series assignment are handled separately before the
		// generic attributes payload because they use dedicated API endpoints.
		if v := r.FormValue("location_id"); v != "" {
			if locID, err := strconv.Atoi(v); err == nil && locID > 0 {
				if err := client.BulkSetEventLocation(r.Context(), ids, locID, token); err != nil {
					logging.Errorf("bulk assign location %d to %d events: %v", locID, len(ids), err)
				}
			}
		}
		if v := r.FormValue("series_id"); v != "" {
			if seriesID, err := strconv.Atoi(v); err == nil && seriesID > 0 {
				if err := client.AssignEventsToSeries(r.Context(), seriesID, ids, token); err != nil {
					logging.Errorf("bulk assign %d events to series %d: %v", len(ids), seriesID, err)
				}
			}
		}
		payload := map[string]any{"ids": ids}
		// #1612: "no live music" (unchanged, yes or no) and how to resolve a clash
		// with musicians: skip the event (default) or overwrite.
		switch r.FormValue("no_live_music") {
		case "1":
			payload["no_live_music"] = true
		case "0":
			payload["no_live_music"] = false
		}
		if r.FormValue("conflict_mode") == "overwrite" {
			payload["conflict"] = "overwrite"
		} else {
			payload["conflict"] = "skip"
		}
		if v := r.FormValue("org_id"); v != "" {
			id, _ := strconv.Atoi(v)
			payload["org_id"] = id
		}
		if tags := r.Form["add_tags"]; len(tags) > 0 {
			payload["add_tags"] = tags
		}
		if tags := r.Form["remove_tags"]; len(tags) > 0 {
			payload["remove_tags"] = tags
		}
		if danceStrs := r.Form["add_dances"]; len(danceStrs) > 0 {
			var danceIDs []int
			for _, s := range danceStrs {
				if id, err := strconv.Atoi(s); err == nil {
					danceIDs = append(danceIDs, id)
				}
			}
			if len(danceIDs) > 0 {
				payload["add_dances"] = danceIDs
			}
		}
		if danceStrs := r.Form["remove_dances"]; len(danceStrs) > 0 {
			var danceIDs []int
			for _, s := range danceStrs {
				if id, err := strconv.Atoi(s); err == nil {
					danceIDs = append(danceIDs, id)
				}
			}
			if len(danceIDs) > 0 {
				payload["remove_dances"] = danceIDs
			}
		}
		if v := r.FormValue("musician_id"); v != "" {
			if id, err := strconv.Atoi(v); err == nil && id > 0 {
				payload["add_musicians"] = []int{id}
			}
		}
		if v := r.FormValue("instructor_id"); v != "" {
			if id, err := strconv.Atoi(v); err == nil && id > 0 {
				payload["add_instructors"] = []int{id}
			}
		}
		if v := r.FormValue("food"); v != "" && v != "__skip__" {
			s := v
			if s == radioUnset {
				s = ""
			}
			payload["food"] = s
		}
		if v := r.FormValue("drink"); v != "" && v != "__skip__" {
			s := v
			if s == radioUnset {
				s = ""
			}
			payload["drink"] = s
		}
		// #2103: every venue attribute, yes / no / clear; no radio picked
		// leaves it alone. Sent as the API's merging `attributes` map.
		attrs := map[string]*bool{}
		for _, attr := range locAttrKeys {
			switch r.FormValue("attr_" + attr) {
			case "1":
				attrs[attr] = new(true)
			case "0":
				attrs[attr] = new(false)
			case radioUnset:
				attrs[attr] = nil
			}
		}
		if len(attrs) > 0 {
			payload["attributes"] = attrs
		}
		if v := r.FormValue("pricing_type"); v != "" && v != "__skip__" {
			payload["pricing_type"] = v
		}
		if err := client.BulkSetEventAttributes(r.Context(), payload, token); err != nil {
			logging.Errorf("bulk set attributes on %d events: %v", len(ids), err)
		}
		http.Redirect(w, r, safeReferer(r, "/admin/events"), http.StatusSeeOther)
	}
}

// adminEventMergeHandler merges two or more selected events into one.
// Among user-edited events the newest (by changed_at) is the base; otherwise
// the newest by created_at. Tags, musicians and dances are unioned; other empty
// fields are filled from non-base events. Non-base events are deleted.
func adminEventMergeHandler(cfg *Config, db *sql.DB, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireAdmin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		ids := parseFormIDs(r.Form, "event_ids")
		mergeBack := safeReferer(r, "/admin/events")
		if len(ids) < 2 {
			http.Redirect(w, r, mergeBack, http.StatusSeeOther)
			return
		}
		// Remove duplicate IDs
		idMap := make(map[int]bool)
		uniqueIDs := make([]int, 0, len(ids))
		for _, id := range ids {
			if !idMap[id] {
				idMap[id] = true
				uniqueIDs = append(uniqueIDs, id)
			}
		}
		if len(uniqueIDs) < 2 {
			http.Redirect(w, r, mergeBack, http.StatusSeeOther)
			return
		}
		ids = uniqueIDs
		ctx := r.Context()
		token := getSessionToken(r)

		// Determine base from API (newest user-edited, or newest by created_at).
		type evMeta struct {
			id        int
			changedAt int64
			changedBy string
			createdAt string
		}
		var evMetas []evMeta
		for _, id := range ids {
			ev, err := client.GetEventAuthed(ctx, id, token)
			if err != nil {
				logging.Errorf("Event merge: failed to get event %d: %v", id, err)
				continue
			}
			evMetas = append(evMetas, evMeta{
				id:        ev.ID,
				changedAt: parseChangedAt(ev.ChangedAt),
				changedBy: ev.ChangedBy,
				createdAt: ev.CreatedAt,
			})
		}
		if len(evMetas) < 2 {
			http.Redirect(w, r, mergeBack, http.StatusSeeOther)
			return
		}

		hasEdited := false
		for _, em := range evMetas {
			if em.changedBy != "" {
				hasEdited = true
				break
			}
		}
		baseMeta := evMetas[0]
		for _, em := range evMetas[1:] {
			if hasEdited {
				baseEdited := baseMeta.changedBy != ""
				emEdited := em.changedBy != ""
				if !baseEdited && emEdited {
					baseMeta = em
					continue
				}
				if baseEdited && !emEdited {
					continue
				}
				if em.changedAt > baseMeta.changedAt {
					baseMeta = em
				}
			} else {
				if em.createdAt > baseMeta.createdAt {
					baseMeta = em
				}
			}
		}
		baseID := baseMeta.id
		// #1427: the duplicate comparison page lets the admin choose which
		// event survives instead of the automatic pick above.
		var keepID int
		if _, err := fmt.Sscan(r.FormValue("keep_id"), &keepID); err == nil && idMap[keepID] {
			baseID = keepID
		}

		base, err := client.GetEventAuthed(ctx, baseID, token)
		if err != nil {
			http.Redirect(w, r, mergeBack, http.StatusSeeOther)
			return
		}

		tagSet := make(map[string]bool)
		for _, t := range base.Tags {
			tagSet[t] = true
		}
		musicianSet := make(map[int]bool)
		for _, m := range base.Musicians {
			musicianSet[m.ID] = true
		}
		danceNameSet := make(map[string]bool)
		for _, n := range base.DanceNames {
			danceNameSet[n] = true
		}
		// #1427: series are assigned by hand in dansal, the duplicate usually
		// comes from outside — the merged event keeps whichever series one of
		// the merged events had.
		var keepSeriesID *int

		for _, id := range ids {
			if id == baseID {
				continue
			}
			ev, err := client.GetEventAuthed(ctx, id, token)
			if err != nil {
				continue
			}
			if base.Description == "" {
				base.Description = ev.Description
			}
			if base.URL == "" {
				base.URL = ev.URL
			}
			if base.BookingURL == "" {
				base.BookingURL = ev.BookingURL
			}
			if base.Availability == "" {
				base.Availability = ev.Availability
			}
			if base.Pricing == nil {
				base.Pricing = ev.Pricing
			}
			if base.Food == "" {
				base.Food = ev.Food
			}
			if base.Drink == "" {
				base.Drink = ev.Drink
			}
			if base.WorkshopDifficulty == "" {
				base.WorkshopDifficulty = ev.WorkshopDifficulty
			}
			if base.SeriesID == nil && keepSeriesID == nil && ev.SeriesID != nil {
				keepSeriesID = ev.SeriesID
			}
			base.HasBall = base.HasBall || ev.HasBall
			base.HasWorkshop = base.HasWorkshop || ev.HasWorkshop
			base.HasFestival = base.HasFestival || ev.HasFestival
			for _, t := range ev.Tags {
				tagSet[t] = true
			}
			for _, m := range ev.Musicians {
				musicianSet[m.ID] = true
			}
			for _, n := range ev.DanceNames {
				danceNameSet[n] = true
			}
			// Prefer a richer location over a stub: coords beat no-coords;
			// a non-"Unknown" name beats "Unknown".
			if locationQuality(ev.Location) > locationQuality(base.Location) {
				base.LocationID = ev.LocationID
				base.Location = ev.Location
			}
		}

		tags := slices.Collect(maps.Keys(tagSet))
		mids := slices.Collect(maps.Keys(musicianSet))

		// event_dances lives only in the API's calendar.db, not in web.db.
		// Resolve dance names (already collected from each event above) to IDs
		// via the API. Abort if the lookup fails to avoid silently wiping dances.
		allDances, err := client.GetDances(ctx)
		if err != nil {
			logging.Errorf("merge events: could not load dance styles: %v", err)
			http.Error(w, "could not load dance styles", http.StatusBadGateway)
			return
		}
		danceByName := make(map[string]int, len(allDances))
		for _, d := range allDances {
			danceByName[d.Name] = d.ID
		}
		var danceIDs []int
		for name := range danceNameSet {
			if id, ok := danceByName[name]; ok {
				danceIDs = append(danceIDs, id)
			}
		}

		req := EventUpdateReq{
			Title:              base.Title,
			Description:        base.Description,
			StartTime:          base.StartTime,
			EndTime:            base.EndTime,
			HasBall:            base.HasBall,
			HasWorkshop:        base.HasWorkshop,
			HasFestival:        base.HasFestival,
			WorkshopDifficulty: base.WorkshopDifficulty,
			IsCancelled:        base.IsCancelled,
			IsPublished:        base.IsPublished,
			BookingURL:         base.BookingURL,
			Availability:       base.Availability,
			TicketsTotal:       base.TicketsTotal,
			BookingEnabled:     base.BookingEnabled,
			Food:               base.Food,
			Drink:              base.Drink,
			Attributes:         base.Attributes,
			ContactName:        base.ContactName,
			ContactEmail:       base.ContactEmail,
			Tags:               tags,
			URL:                base.URL,
			OrganizationID:     base.OrganizationID,
			Pricing:            base.Pricing,
			LocationID:         base.LocationID,
			Musicians:          mids,
			Dances:             danceIDs,
		}
		if _, err := client.UpdateEvent(ctx, baseID, req, token); err != nil {
			logging.Errorf("merge events: update base %d: %v", baseID, err)
		}
		if keepSeriesID != nil {
			if err := client.AssignEventsToSeries(ctx, *keepSeriesID, []int{baseID}, token); err != nil {
				logging.Errorf("merge events: keep series %d on %d: %v", *keepSeriesID, baseID, err)
			}
		}

		for _, id := range ids {
			if id != baseID {
				if err := client.CreateEntityRedirect(ctx, "event", id, baseID, token); err != nil {
					logging.Errorf("merge events: record redirect %d -> %d: %v", id, baseID, err)
					continue
				}
				if err := client.DeleteEvent(ctx, id, token); err != nil {
					logging.Errorf("merge events: delete %d: %v", id, err)
				}
			}
		}

		client.invalidateEvents()
		// Preserve filter params. They arrive as POST body fields (the JS on the
		// listing page copies window.location.search into hidden inputs), so
		// r.URL.Query() is empty — read from r.Form instead.
		filterKeys := []string{
			"include_past", "org_id", "city", "location_id", "musician_id",
			"type", "dance", "date_from", "date_to", "source",
			"unpublished", "flagged", "created_after", "has_source",
		}
		q := url.Values{}
		for _, k := range filterKeys {
			if v := r.FormValue(k); v != "" {
				q.Set(k, v)
			}
		}
		basePath := "/admin/events"
		if rp := safeReturnPath(r.FormValue("return_path")); rp != "" {
			if u, err := url.Parse(rp); err == nil {
				basePath = u.Path
			}
		}
		redirectURL := basePath
		if len(q) > 0 {
			redirectURL += "?" + q.Encode()
		}
		http.Redirect(w, r, redirectURL, http.StatusSeeOther)
	}
}

func adminEventImageDeleteHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		if err := client.DeleteEventImage(r.Context(), id, getSessionToken(r)); err != nil {
			logging.Errorf("delete event image %d: %v", id, err)
		}
		http.Redirect(w, r, fmt.Sprintf("/admin/events/%d/edit", id), http.StatusSeeOther)
	}
}

// orgIDSet converts a slice of org IDs to a set for O(1) membership tests.
func orgIDSet(ids []int) map[int]bool {
	m := make(map[int]bool, len(ids))
	for _, id := range ids {
		m[id] = true
	}
	return m
}

// getUserOrgIDs returns the IDs of all organisations the given user belongs to.
func getUserOrgIDs(ctx context.Context, client *DansalClient, userID int, token string) []int {
	ids, _ := client.GetUserOrganizationIDs(ctx, userID, token)
	return ids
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

func locationDisplayName(l Location) string {
	name := l.ShortName
	if name == "" {
		name = l.Location
	}
	if l.Town != "" {
		name += ", " + l.Town
	}
	return name
}

func adminEventsHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}

		q := r.URL.Query()
		includePast := q.Get("include_past") == "1"
		orgID, _ := strconv.Atoi(q.Get("org_id"))
		locationID, _ := strconv.Atoi(q.Get("location_id"))
		musicianID, _ := strconv.Atoi(q.Get("musician_id"))
		dateFrom := q.Get("date_from")
		dateTo := q.Get("date_to")
		filterType := q.Get("type")
		filterDance := q.Get("dance")
		filterCity := q.Get("city")
		createdAfter := q.Get("created_after")
		filterSource := q.Get("source")
		filterUnpublished := q.Get("unpublished") == "1"
		filterNotVerified := q.Get("not_verified") == "1"
		filterFlagged := q.Get("flagged") == "1"
		filterEmailNotVerified := q.Get("email_not_verified") == "1"
		filterHasSource := q.Get("has_source") == "1"
		filterNoLocation := q.Get("no_location") == "1"
		// #2026: ?import_review=1 awaiting review, =rejected the rejected ones.
		filterSourceMissing := q.Get("source_missing") == "1" // #2028
		filterImportReview := ""
		switch q.Get("import_review") {
		case "1":
			filterImportReview = "awaiting"
		case "rejected":
			filterImportReview = "rejected"
		}

		params := url.Values{}
		if includePast {
			params.Set("include_past", "true")
		}
		if dateFrom != "" {
			if t, ok := parseISODate(dateFrom); ok {
				params.Set("start_time_after", strconv.FormatInt(t.Unix()-1, 10))
			}
		}
		if dateTo != "" {
			if t, ok := parseISODate(dateTo); ok {
				params.Set("start_time_before", strconv.FormatInt(t.Add(24*time.Hour).Unix(), 10))
			}
		}
		if locationID != 0 {
			params.Set("location_id", strconv.Itoa(locationID))
		}
		if musicianID != 0 {
			params.Set("musician_id", strconv.Itoa(musicianID))
		}
		if createdAfter != "" {
			params.Set("created_after", createdAfter)
		}
		if filterSource != "" {
			params.Set("source", filterSource)
		}
		if filterUnpublished {
			params.Set("is_published", "false")
			if !includePast {
				params.Set("include_past", "true")
			}
		}
		if filterNotVerified {
			// #1986: filtered server-side so the page limit can't drop later
			// suggestions/pending edits; the in-memory filter below stays as a guard.
			params.Set("not_verified", "true")
			if !includePast {
				params.Set("include_past", "true")
			}
		}
		if filterFlagged {
			// #1427: filtered server-side so the page limit can't drop
			// flagged events; the in-memory filter below stays as a guard.
			params.Set("needs_duplicate_review", "true")
		}
		if filterFlagged && !includePast {
			params.Set("include_past", "true")
		}
		if filterHasSource {
			// #1986: the API's has_source filter (#1584) applies before LIMIT.
			params.Set("has_source", "true")
			if !includePast {
				params.Set("include_past", "true")
			}
		}
		if filterNoLocation {
			// #2003: published events without a real venue, filtered
			// server-side (before LIMIT).
			params.Set("no_location", "true")
			if !filterUnpublished {
				params.Set("is_published", "true")
			}
		}
		if filterSourceMissing {
			params.Set("source_missing", "1")
		}
		if filterImportReview != "" {
			params.Set("import_review", filterImportReview)
			if !includePast {
				params.Set("include_past", "true")
			}
		}
		if filterEmailNotVerified {
			// email_verified=0 events can predate today (stuck since a feed
			// import before the next server restart's backfill caught up), so
			// this shortcut also needs the full time range, not just future events.
			params.Set("email_verified", "false")
			if !includePast {
				params.Set("include_past", "true")
			}
		}

		// Fetch all events when any filter is active so in-memory filters
		// (org, type, dance, city, flagged) operate on the full result set.
		hasFilter := includePast || orgID != 0 || locationID != 0 || musicianID != 0 ||
			dateFrom != "" || dateTo != "" || filterType != "" || filterDance != "" ||
			filterCity != "" || createdAfter != "" || filterSource != "" ||
			filterUnpublished || filterNotVerified || filterFlagged || filterEmailNotVerified ||
			filterHasSource || filterNoLocation || filterImportReview != "" || filterSourceMissing
		limit := adminListPageSize
		if hasFilter {
			limit = apiListLimit
		}
		params.Set("limit", strconv.Itoa(limit))

		// org/type/dance/city/flagged are narrowed in-memory below (the API has
		// no matching query params for them), which decouples the API's `total`
		// from what's actually displayed. Offset-based pagination is therefore
		// only offered when none of those are active, so Prev/Next stay accurate.
		clientFilterActive := orgID != 0 || filterType != "" || filterDance != "" || filterCity != "" || filterFlagged || filterHasSource
		offset := 0
		if !clientFilterActive {
			if o, err := strconv.Atoi(q.Get("offset")); err == nil && o > 0 {
				offset = o
			}
		}
		if offset > 0 {
			params.Set("offset", strconv.Itoa(offset))
		}

		token := getSessionToken(r)
		events, total, err := client.GetAdminEventsWithTotal(r.Context(), token, params)
		if err != nil {
			http.Error(w, "could not load events", http.StatusBadGateway)
			return
		}
		var unpublishedPast int
		var unpublishedPastURL string
		if !hasFilter && offset == 0 {
			unpublishedPast, unpublishedPastURL = countUnpublishedPast(r.Context(), client, token)
		}
		// org filter: -1 = no org assigned, >0 = specific org
		if orgID == -1 {
			filtered := events[:0]
			for _, e := range events {
				if e.OrganizationID == nil {
					filtered = append(filtered, e)
				}
			}
			events = filtered
		} else if orgID != 0 {
			filtered := events[:0]
			for _, e := range events {
				if e.OrganizationID != nil && *e.OrganizationID == orgID {
					filtered = append(filtered, e)
				}
			}
			events = filtered
		}
		if filterType != "" {
			filtered := events[:0]
			for _, e := range events {
				var match bool
				switch filterType {
				case "ball":
					match = slices.Contains(e.Tags, "bal-folk") || slices.Contains(e.Tags, "fest-noz")
				case "workshop":
					match = slices.Contains(e.Tags, "workshop") || slices.Contains(e.Tags, "dance-workshop") ||
						slices.Contains(e.Tags, "musician-workshop") || slices.Contains(e.Tags, "music-course")
				case "festival":
					match = slices.Contains(e.Tags, "festival")
				}
				if match {
					filtered = append(filtered, e)
				}
			}
			events = filtered
		}
		if filterDance != "" {
			filtered := events[:0]
			for _, e := range events {
				for _, d := range e.DanceNames {
					if d == filterDance {
						filtered = append(filtered, e)
						break
					}
				}
			}
			events = filtered
		}
		if filterCity != "" {
			filtered := events[:0]
			for _, e := range events {
				if e.Location != nil && e.Location.Town == filterCity {
					filtered = append(filtered, e)
				}
			}
			events = filtered
		}
		if filterNotVerified {
			filtered := events[:0]
			for _, e := range events {
				if !e.IsPublished || e.PendingEditJSON != "" {
					filtered = append(filtered, e)
				}
			}
			events = filtered
		}
		if filterFlagged {
			filtered := events[:0]
			for _, e := range events {
				if e.NeedsDuplicateReview {
					filtered = append(filtered, e)
				}
			}
			events = filtered
		}
		if filterHasSource {
			filtered := events[:0]
			for _, e := range events {
				if e.Source != "" {
					filtered = append(filtered, e)
				}
			}
			events = filtered
		}
		if filterEmailNotVerified {
			filtered := events[:0]
			for _, e := range events {
				if !e.EmailVerified {
					filtered = append(filtered, e)
				}
			}
			events = filtered
		}

		var prevURL, nextURL string
		if !clientFilterActive {
			pageURL := func(off int) string {
				v := url.Values{}
				for k, vv := range r.URL.Query() {
					v[k] = vv
				}
				if off > 0 {
					v.Set("offset", strconv.Itoa(off))
				} else {
					v.Del("offset")
				}
				return "/admin/events?" + v.Encode()
			}
			if offset > 0 {
				p := offset - limit
				if p < 0 {
					p = 0
				}
				prevURL = pageURL(p)
			}
			if offset+len(events) < total {
				nextURL = pageURL(offset + limit)
			}
		}

		orgs, _ := client.GetOrganizations(r.Context())
		locs, _ := client.GetLocations(r.Context())
		musicians, _ := client.GetMusicians(r.Context())
		dances, _ := client.GetDances(r.Context())
		allTags, _ := client.GetTags(r.Context())
		series, _ := client.GetSeriesList(r.Context(), token)
		sort.Slice(locs, func(i, j int) bool {
			if locs[i].Town != locs[j].Town {
				return locs[i].Town < locs[j].Town
			}
			ni := locs[i].ShortName
			if ni == "" {
				ni = locs[i].Location
			}
			nj := locs[j].ShortName
			if nj == "" {
				nj = locs[j].Location
			}
			return ni < nj
		})

		title := i18n.T(r, "admin_events_title")
		orgMap := make(map[int]string, len(orgs))
		for _, o := range orgs {
			orgMap[o.ID] = o.Name
		}
		locMap := make(map[int]Location, len(locs))
		for _, l := range locs {
			locMap[l.ID] = l
		}
		var filterOrgName string
		if orgID == -1 {
			filterOrgName = i18n.T(r, "filter_no_org")
		} else if orgID != 0 {
			filterOrgName = orgMap[orgID]
		}
		var filterLocationName string
		if locationID != 0 {
			for _, l := range locs {
				if l.ID == locationID {
					filterLocationName = locationDisplayName(l)
					break
				}
			}
		}
		renderTemplate(w, tmpls.adminEvents, tmplData(r, cfg, i18n, title, AdminEventsData{
			Fill:                   listSuggestionFill(r.Context(), client, token, events),
			NewVenueEventIDs:       newVenueEventIDs(events, locs),
			UnpublishedPastCount:   unpublishedPast,
			UnpublishedPastURL:     unpublishedPastURL,
			Events:                 events,
			Organizations:          orgs,
			OrgMap:                 orgMap,
			Locations:              locs,
			LocationMap:            locMap,
			Musicians:              musicians,
			Dances:                 dances,
			AllTags:                allTags,
			Series:                 series,
			FilterIncludePast:      includePast,
			FilterOrgID:            orgID,
			FilterOrgName:          filterOrgName,
			FilterLocationID:       locationID,
			FilterLocationName:     filterLocationName,
			FilterCity:             filterCity,
			FilterDateFrom:         dateFrom,
			FilterDateTo:           dateTo,
			FilterMusicianID:       musicianID,
			FilterType:             filterType,
			FilterDance:            filterDance,
			FilterCreatedAfter:     createdAfter,
			FilterSource:           filterSource,
			FilterNotVerified:      filterNotVerified || filterUnpublished,
			FilterFlagged:          filterFlagged,
			FilterEmailNotVerified: filterEmailNotVerified,
			FilterHasSource:        filterHasSource,
			FilterNoLocation:       filterNoLocation,
			FilterImportReview:     filterImportReview,
			FilterSourceMissing:    filterSourceMissing,
			NoVenue:                noVenueInfo(events, orgs, locs),
			TotalCount:             total,
			PrevURL:                prevURL,
			NextURL:                nextURL,
		}))
	}
}

func adminEventNewPageHandler(cfg *Config, tmpls *Templates, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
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

		renderEventNewForm(w, r, cfg, tmpls, db, i18n, su, bundle, userOrgs, selected, prefill)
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
func renderEventNewForm(w http.ResponseWriter, r *http.Request, cfg *Config, tmpls *Templates, db *sql.DB, i18n *I18n, su *SessionUser, bundle RefBundle, userOrgs []Organization, selected map[string]bool, prefill *EventPrefill) {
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

// ── Dedicated template-creation mode (#841) ──────────────────────────────────
//
// /admin/templates/new reuses admin_event_form.html (IsTemplateMode:true hides
// Title/Description/Date and the apply-template panel, and promotes the
// name/org fields) but never calls client.CreateEvent — it builds a
// templateEventData directly from the submitted fields and saves it, so no
// draft event is created as a side effect the way the old "save as template"
// intent on a real event did.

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

// ── Shared event-form parsing ────────────────────────────────────────────────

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

// parseEventIDs reads the dance/musician/instructor multi-select fields into
// int slices.
func parseEventIDs(r *http.Request) (danceIDs, musicianIDs, instructorIDs []int) {
	for _, v := range r.Form["dance_ids"] {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			danceIDs = append(danceIDs, n)
		}
	}
	for _, v := range r.Form["musician_ids"] {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			musicianIDs = append(musicianIDs, n)
		}
	}
	for _, v := range r.Form["instructor_ids"] {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			instructorIDs = append(instructorIDs, n)
		}
	}
	return danceIDs, musicianIDs, instructorIDs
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
func renderEventFormError(w http.ResponseWriter, r *http.Request, cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n, bundle RefBundle, su *SessionUser, ev Event, danceNames map[string]bool, isNew bool, se SaveError) {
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

func adminEventCreateHandler(cfg *Config, tmpls *Templates, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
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
			renderEventFormError(w, r, cfg, tmpls, client, i18n, bundle, su, Event{}, nil, true, se)
		}

		intent := r.FormValue("intent")
		startTime, endTime := parseEventDateTimes(r)

		orgID, err := parseOrgChoice(r, client)
		if err != nil {
			renderErr(adminSaveError(err))
			return
		}

		locReq, selectedLocID := parseLocChoice(r, bundle)
		createStandaloneLocation := r.FormValue("loc_choice") == "new" && locReq.Location != ""

		pricing := parsePricing(r)

		tags := r.Form["tags"]
		danceIDs, musicianIDs, instructorIDs := parseEventIDs(r)

		// A room is just a child location (#687): if one was picked, point
		// location_id straight at it, taking precedence over the venue-name
		// match derived from locReq below.
		createLocationID := roomIDFromForm(r)
		// #1254: the "Published" checkbox is meaningful on create too — an
		// admin can save a brand-new event as an unpublished draft in one
		// step, rather than having to create it (always published before
		// this) and then immediately edit it to uncheck the box.
		createIsPublished := r.FormValue("is_published") == "on"
		req := EventCreateReq{
			Title:            strings.TrimSpace(r.FormValue("title")),
			Description:      strings.TrimSpace(r.FormValue("description")),
			StartTime:        startTime,
			EndTime:          endTime,
			HasBall:          slices.Contains(tags, "bal-folk"),
			HasWorkshop:      slices.Contains(tags, "dance-workshop") || slices.Contains(tags, "musician-workshop"),
			HasFestival:      slices.Contains(tags, "festival"),
			BookingURL:       strings.TrimSpace(r.FormValue("booking_url")),
			Food:             formRadio(r, "food"),
			Drink:            formRadio(r, "drink"),
			FloorCondition:   r.FormValue("floor_condition"),
			Attributes:       eventAttrsFromForm(r),
			ContactName:      strings.TrimSpace(r.FormValue("contact_name")),
			ContactEmail:     strings.TrimSpace(r.FormValue("contact_email")),
			Tags:             tags,
			URL:              strings.TrimSpace(r.FormValue("url")),
			OrganizationID:   orgID,
			Pricing:          pricing,
			Location:         locReq,
			Musicians:        musicianIDs,
			NoLiveMusic:      r.FormValue("no_live_music") == "1",
			Instructors:      instructorIDs,
			Dances:           danceIDs,
			LocationID:       createLocationID,
			ImageAIGenerated: r.FormValue("image_ai_generated") == "1",
			IsPublished:      &createIsPublished,
		}
		req.AttendanceMode, req.OnlineURL = attendanceFromForm(r) // #2044

		// Apply template overrides if submitted (suggestion acceptance flow).
		if tplIDStr := r.FormValue("tpl_id"); tplIDStr != "" {
			if tplID, err2 := strconv.Atoi(tplIDStr); err2 == nil && tplID > 0 {
				if tpl, err2 := getTemplate(db, tplID); err2 == nil {
					var td templateEventData
					if err2 := json.Unmarshal([]byte(tpl.Data), &td); err2 == nil {
						fieldsSet := make(map[string]bool)
						for _, f := range r.MultipartForm.Value["tpl_fields"] {
							fieldsSet[f] = true
						}
						applyTemplateFieldsCreate(&req, &td, fieldsSet, bundle.Locations)
					}
				}
			}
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
				Musicians:        musiciansByID(musicianIDs, bundle.Musicians),
				Instructors:      instructorsByID(instructorIDs, bundle.Instructors),
				Timetable:        formTimetable,
				ImageAIGenerated: req.ImageAIGenerated,
			}
			if selectedLocID > 0 {
				ev.LocationID = &selectedLocID
			} else if r.FormValue("loc_choice") == "new" {
				ev.Location = typedNewLocation(locReq)
			}
			renderEventFormError(w, r, cfg, tmpls, client, i18n, bundle, su, ev,
				buildSelectedDanceNamesFromIDs(danceIDs, bundle.Dances), true, se)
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

func adminEventEditPageHandler(cfg *Config, tmpls *Templates, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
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
				s, err := client.GetSeriesByID(r.Context(), *event.SeriesID, tok)
				if err == nil {
					currentSeries = &s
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

func adminEventSaveHandler(cfg *Config, tmpls *Templates, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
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
			renderEventFormError(w, r, cfg, tmpls, client, i18n, bundle, su, event,
				buildSelectedDanceNames(event), false, se)
		}

		startTime, endTime := parseEventDateTimes(r)

		orgID, err := parseOrgChoice(r, client)
		if err != nil {
			renderErr(adminSaveError(err))
			return
		}

		locReq, selectedLocID := parseLocChoice(r, bundle)

		pricing := parsePricing(r)

		tags := r.Form["tags"]
		danceIDs, musicianIDs, instructorIDs := parseEventIDs(r)

		// A room is just a child location (#687): if one was picked, point
		// location_id straight at it, taking precedence over the venue-name
		// match derived from locReq below.
		saveLocationID := roomIDFromForm(r)
		ticketsTotal, _ := strconv.Atoi(r.FormValue("tickets_total"))
		req := EventUpdateReq{
			Title:                strings.TrimSpace(r.FormValue("title")),
			Description:          strings.TrimSpace(r.FormValue("description")),
			StartTime:            startTime,
			EndTime:              endTime,
			HasBall:              slices.Contains(tags, "bal-folk"),
			HasWorkshop:          slices.Contains(tags, "dance-workshop") || slices.Contains(tags, "musician-workshop"),
			HasFestival:          slices.Contains(tags, "festival"),
			BookingURL:           strings.TrimSpace(r.FormValue("booking_url")),
			Food:                 formRadio(r, "food"),
			Drink:                formRadio(r, "drink"),
			FloorCondition:       r.FormValue("floor_condition"),
			Attributes:           eventAttrsFromForm(r),
			ContactName:          strings.TrimSpace(r.FormValue("contact_name")),
			ContactEmail:         strings.TrimSpace(r.FormValue("contact_email")),
			IsCancelled:          r.FormValue("is_cancelled") == "on",
			Availability:         r.FormValue("availability"),
			TicketsTotal:         ticketsTotal,
			BookingEnabled:       r.FormValue("booking_enabled") == "on",
			ReservationRequested: r.FormValue("reservation_requested") == "on",
			IsPublished:          r.FormValue("is_published") == "on",
			Tags:                 tags,
			URL:                  strings.TrimSpace(r.FormValue("url")),
			OrganizationID:       orgID,
			Pricing:              pricing,
			Location:             locReq,
			Musicians:            musicianIDs,
			NoLiveMusic:          r.FormValue("no_live_music") == "1",
			Instructors:          instructorIDs,
			Dances:               danceIDs,
			LocationID:           saveLocationID,
			ImageAIGenerated:     r.FormValue("image_ai_generated") == "1",
		}
		req.AttendanceMode, req.OnlineURL = attendanceFromForm(r) // #2044

		// Apply template overrides if submitted (suggestion acceptance flow).
		var tplOverride *templateEventData
		var tplFieldsSet map[string]bool
		if tplIDStr := r.FormValue("tpl_id"); tplIDStr != "" {
			if tplID, err2 := strconv.Atoi(tplIDStr); err2 == nil && tplID > 0 {
				if tpl, err2 := getTemplate(db, tplID); err2 == nil {
					var td templateEventData
					if err2 := json.Unmarshal([]byte(tpl.Data), &td); err2 == nil {
						tplOverride = &td
						tplFieldsSet = make(map[string]bool)
						for _, f := range r.MultipartForm.Value["tpl_fields"] {
							tplFieldsSet[f] = true
						}
					}
				}
			}
		}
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
			event.Musicians = musiciansByID(musicianIDs, bundle.Musicians)
			event.Instructors = instructorsByID(instructorIDs, bundle.Instructors)
			event.ImageAIGenerated = req.ImageAIGenerated
			if selectedLocID > 0 {
				event.LocationID = &selectedLocID
			} else if r.FormValue("loc_choice") == "new" {
				event.LocationID = nil
				event.Location = typedNewLocation(locReq)
			}
			renderEventFormError(w, r, cfg, tmpls, client, i18n, bundle, su, event,
				buildSelectedDanceNamesFromIDs(danceIDs, bundle.Dances), false, se)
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

// ── Admin org dashboard (/admin/organization/{slug}) ─────────────────────────

type AdminOrgDashboardData struct {
	Org                 Organization
	Slug                string
	Events              []Event
	OrgMap              map[int]string
	Locations           []Location
	Dances              []Dance
	AllTags             []Tag
	Series              []EventSeries
	FilterIncludePast   bool
	FilterType          string
	FilterDance         string
	FilterLocationIDs   []int
	FilterLocationIDSet map[int]bool
	FilterLocationNames []string
	TotalCount          int
	IsMember            bool   // admin or member of this org
	IsAdmin             bool   // merge is admin-only (org members cannot merge)
	NewEventOrgID       int    // org to pre-assign "new event" to
	NewEventOrgName     string // org name shown on the button when not a member
	OrgLocations        []Location
	LocEventCounts      map[int]int
	OrgTemplates        []EventTemplate
	OrgSeries           []EventSeries
	OrgFetchSources     []FetchSource
	Waiting             int // upcoming events of this org waiting for a decision (#2371)
}

// orgWaitingCount counts an org's upcoming events that the review inbox
// (#2369) lists: unpublished (not rejected), flagged duplicates, pending edits.
func orgWaitingCount(evs []Event, now time.Time) int {
	n := 0
	for _, e := range evs {
		if t, ok := parseTime(e.StartTime); ok && t.Before(now) {
			continue
		}
		if (!e.IsPublished && !e.ImportRejected) || e.NeedsDuplicateReview || e.PendingEditJSON != "" {
			n++
		}
	}
	return n
}

func adminOrgDashboardHandler(cfg *Config, tmpls *Templates, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		slug := r.PathValue("slug")

		org, found, err := client.OrgBySlug(r.Context(), slug)
		if err != nil {
			http.Error(w, "could not load organizations", http.StatusBadGateway)
			return
		}
		if !found {
			http.NotFound(w, r)
			return
		}

		token := getSessionToken(r)

		// Cached (and, after OrgBySlug's miss refresh, current) list.
		orgs, err := client.GetOrganizations(r.Context())
		if err != nil {
			http.Error(w, "could not load organizations", http.StatusBadGateway)
			return
		}
		orgMap := make(map[int]string, len(orgs))
		for _, o := range orgs {
			orgMap[o.ID] = o.Name
		}

		// Membership and new-event org determination.
		var isMember bool
		var newEventOrgID int
		var newEventOrgName string

		if su.Role == "admin" {
			isMember = true
			newEventOrgID = org.ID
			newEventOrgName = org.Name
		} else {
			userOrgIDs := getUserOrgIDs(r.Context(), client, su.ID, token)
			for _, oid := range userOrgIDs {
				if oid == org.ID {
					isMember = true
					break
				}
			}
			if isMember {
				newEventOrgID = org.ID
				newEventOrgName = org.Name
			} else if len(userOrgIDs) > 0 {
				newEventOrgID = userOrgIDs[0]
				newEventOrgName = orgMap[newEventOrgID]
			}
		}

		includePast := r.URL.Query().Get("include_past") == "1"
		filterType := r.URL.Query().Get("type")
		filterDance := r.URL.Query().Get("dance")
		var filterLocationIDs []int
		for _, v := range r.URL.Query()["location_id"] {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				filterLocationIDs = append(filterLocationIDs, n)
			}
		}
		filterLocationIDSet := make(map[int]bool, len(filterLocationIDs))
		for _, id := range filterLocationIDs {
			filterLocationIDSet[id] = true
		}

		baseParams := url.Values{}
		baseParams.Set("organization_id", strconv.Itoa(org.ID))
		baseParams.Set("limit", "1000")
		if includePast {
			baseParams.Set("include_past", "true")
		}

		// Fetched without the location filter so per-location event counts in
		// the "assigned locations" section stay stable regardless of which
		// location(s) the bottom list is currently filtered to.
		allOrgEvents, _, err := client.GetAdminEventsWithTotal(r.Context(), token, baseParams)
		if err != nil {
			http.Error(w, "could not load events", http.StatusBadGateway)
			return
		}

		locs, _ := client.GetLocations(r.Context())

		params := url.Values{}
		for k, v := range baseParams {
			params[k] = v
		}
		if len(filterLocationIDs) > 0 {
			// #2091: filtering by a building also lists the events in its
			// rooms. Only the API request is widened; the filter chips and
			// FilterLocationIDSet keep showing what the user selected.
			expanded := withDescendantLocations(filterLocationIDs, locs)
			ids := make([]string, len(expanded))
			for i, id := range expanded {
				ids[i] = strconv.Itoa(id)
			}
			params.Set("location_id", strings.Join(ids, ","))
		}
		events, total := allOrgEvents, len(allOrgEvents)
		if len(filterLocationIDs) > 0 {
			events, total, err = client.GetAdminEventsWithTotal(r.Context(), token, params)
			if err != nil {
				http.Error(w, "could not load events", http.StatusBadGateway)
				return
			}
		}

		// type/dance are narrowed in-memory (mirroring adminEventsHandler,
		// which has no matching API params for these either) since the API's
		// applyEventFilters already covers the server-safe filters above.
		if filterType != "" {
			filtered := events[:0]
			for _, e := range events {
				var match bool
				switch filterType {
				case "ball":
					match = slices.Contains(e.Tags, "bal-folk") || slices.Contains(e.Tags, "fest-noz")
				case "workshop":
					match = slices.Contains(e.Tags, "workshop") || slices.Contains(e.Tags, "dance-workshop") ||
						slices.Contains(e.Tags, "musician-workshop") || slices.Contains(e.Tags, "music-course")
				case "festival":
					match = slices.Contains(e.Tags, "festival")
				}
				if match {
					filtered = append(filtered, e)
				}
			}
			events = filtered
		}
		if filterDance != "" {
			filtered := events[:0]
			for _, e := range events {
				for _, d := range e.DanceNames {
					if d == filterDance {
						filtered = append(filtered, e)
						break
					}
				}
			}
			events = filtered
		}

		dances, _ := client.GetDances(r.Context())
		allTags, _ := client.GetTags(r.Context())
		series, _ := client.GetSeriesList(r.Context(), token)

		// #2091: a building's count includes the events in its rooms.
		locEventCounts := countEventsWithAncestors(allOrgEvents, locs)
		var orgLocations []Location
		for _, l := range locs {
			for _, oid := range l.OrganizationIDs {
				if oid == org.ID {
					orgLocations = append(orgLocations, l)
					break
				}
			}
		}
		var filterLocationNames []string
		for _, l := range orgLocations {
			if filterLocationIDSet[l.ID] {
				filterLocationNames = append(filterLocationNames, locationDisplayName(l))
			}
		}

		var orgTemplates []EventTemplate
		if tmpls2, err := listTemplatesForOrg(db, org.ID); err == nil {
			orgTemplates = tmpls2
		}
		var orgSeries []EventSeries
		for _, s := range series {
			if s.OrganizationID != nil && *s.OrganizationID == org.ID {
				orgSeries = append(orgSeries, s)
			}
		}

		// #1160/#1164: org.FetchSourceIDs is just the id set; fetch full
		// FetchSource rows (url/type/last_fetched_at/last_result) so the
		// "assigned fetch sources" section can show something meaningful
		// per row, same as OrgLocations/OrgTemplates/OrgSeries above.
		var orgFetchSources []FetchSource
		if len(org.FetchSourceIDs) > 0 {
			wantFS := make(map[int]bool, len(org.FetchSourceIDs))
			for _, id := range org.FetchSourceIDs {
				wantFS[id] = true
			}
			if allFS, err := client.GetFetchSources(r.Context(), token); err == nil {
				for _, fs := range allFS {
					if wantFS[fs.ID] {
						orgFetchSources = append(orgFetchSources, fs)
					}
				}
			}
		}

		renderTemplate(w, tmpls.adminOrgDashboard, tmplData(r, cfg, i18n, org.Name, AdminOrgDashboardData{
			Org:                 org,
			Slug:                slug,
			Events:              events,
			OrgMap:              orgMap,
			Locations:           locs,
			Dances:              dances,
			AllTags:             allTags,
			Series:              series,
			FilterIncludePast:   includePast,
			FilterType:          filterType,
			FilterDance:         filterDance,
			FilterLocationIDs:   filterLocationIDs,
			FilterLocationIDSet: filterLocationIDSet,
			FilterLocationNames: filterLocationNames,
			TotalCount:          total,
			IsMember:            isMember,
			IsAdmin:             su.Role == "admin",
			NewEventOrgID:       newEventOrgID,
			NewEventOrgName:     newEventOrgName,
			OrgLocations:        orgLocations,
			LocEventCounts:      locEventCounts,
			OrgTemplates:        orgTemplates,
			OrgSeries:           orgSeries,
			OrgFetchSources:     orgFetchSources,
			Waiting:             orgWaitingCount(allOrgEvents, time.Now()),
		}))
	}
}

// ── Admin location dashboard (/admin/location/{id}) ──────────────────────────

type AdminLocationDashboardData struct {
	Location          Location
	Parent            *Location // set when Location.ParentID is set — the building this room belongs to
	Events            []Event
	OrgMap            map[int]string
	Locations         []Location
	Dances            []Dance
	AllTags           []Tag
	Series            []EventSeries
	FilterIncludePast bool
	TotalCount        int
	NewEventOrgID     int         // org to pre-assign "new event" to
	NewEventOrgName   string      // shown on the button
	RoomEventCounts   map[int]int // room location ID -> future event count, for the Rooms section
	FilterRoomID      int         // >0 when the event list is narrowed to a single room via ?room_id=
}

func adminLocationDashboardHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}

		loc, err := client.GetLocation(r.Context(), id)
		if err != nil {
			http.NotFound(w, r)
			return
		}

		var parent *Location
		if loc.ParentID != nil {
			if p, err := client.GetLocation(r.Context(), *loc.ParentID); err == nil {
				parent = &p
			}
		}

		token := getSessionToken(r)

		orgs, _ := client.GetOrganizations(r.Context())
		orgMap := make(map[int]string, len(orgs))
		for _, o := range orgs {
			orgMap[o.ID] = o.Name
		}

		// Determine which org to pre-assign for new events.
		// Child rooms typically have no direct org associations; fall back to
		// the parent building's orgs so the button is still shown.
		effectiveOrgIDs := loc.OrganizationIDs
		if len(effectiveOrgIDs) == 0 && parent != nil {
			effectiveOrgIDs = parent.OrganizationIDs
		}

		var newEventOrgID int
		var newEventOrgName string

		if su.Role == "admin" {
			if len(effectiveOrgIDs) > 0 {
				newEventOrgID = effectiveOrgIDs[0]
				newEventOrgName = orgMap[newEventOrgID]
			}
		} else {
			userOrgIDs := getUserOrgIDs(r.Context(), client, su.ID, token)
			locOrgSet := make(map[int]bool, len(effectiveOrgIDs))
			for _, oid := range effectiveOrgIDs {
				locOrgSet[oid] = true
			}
			for _, oid := range userOrgIDs {
				if locOrgSet[oid] {
					newEventOrgID = oid
					newEventOrgName = orgMap[oid]
					break
				}
			}
			if newEventOrgID == 0 && len(userOrgIDs) > 0 {
				newEventOrgID = userOrgIDs[0]
				newEventOrgName = orgMap[newEventOrgID]
			}
		}

		includePast := r.URL.Query().Get("include_past") == "1"
		filterRoomID, _ := strconv.Atoi(r.URL.Query().Get("room_id"))

		// A building's dashboard aggregates its own events with all its rooms'
		// events (matching the public /location/{id} page's behavior, #876) —
		// ?room_id= narrows the same list down to a single room instead.
		locIDs := []string{strconv.Itoa(id)}
		if filterRoomID > 0 {
			locIDs = []string{strconv.Itoa(filterRoomID)}
		} else {
			for _, child := range loc.Children {
				locIDs = append(locIDs, strconv.Itoa(child.ID))
			}
		}

		params := url.Values{}
		params.Set("location_id", strings.Join(locIDs, ","))
		params.Set("limit", "1000")
		if includePast {
			params.Set("include_past", "true")
		}

		events, total, err := client.GetAdminEventsWithTotal(r.Context(), token, params)
		if err != nil {
			http.Error(w, "could not load events", http.StatusBadGateway)
			return
		}

		locs, err := client.GetLocations(r.Context())
		if err != nil {
			logging.Errorf("admin location: could not load locations: %v", err)
		}
		dances, err := client.GetDances(r.Context())
		if err != nil {
			logging.Errorf("admin location: could not load dances: %v", err)
		}
		allTags, err := client.GetTags(r.Context())
		if err != nil {
			logging.Errorf("admin location: could not load tags: %v", err)
		}
		series, err := client.GetSeriesList(r.Context(), token)
		if err != nil {
			logging.Errorf("admin location: could not load series: %v", err)
		}

		var roomEventCounts map[int]int
		if len(loc.Children) > 0 {
			roomEventCounts, err = client.GetLocationEventCounts(r.Context(), token)
			if err != nil {
				logging.Errorf("admin location: could not load room event counts: %v", err)
			}
		}

		locTitle := loc.ShortName
		if locTitle == "" {
			locTitle = loc.Location
		}

		renderTemplate(w, tmpls.adminLocationDashboard, tmplData(r, cfg, i18n, locTitle, AdminLocationDashboardData{
			Location:          loc,
			Parent:            parent,
			Events:            events,
			OrgMap:            orgMap,
			Locations:         locs,
			Dances:            dances,
			AllTags:           allTags,
			Series:            series,
			FilterIncludePast: includePast,
			TotalCount:        total,
			NewEventOrgID:     newEventOrgID,
			NewEventOrgName:   newEventOrgName,
			RoomEventCounts:   roomEventCounts,
			FilterRoomID:      filterRoomID,
		}))
	}
}

// ── Admin instructor dashboard (/admin/instructor/{id}) ──────────────────────

type AdminInstructorDashboardData struct {
	Instructor        Instructor
	Events            []Event
	OrgMap            map[int]string
	Locations         []Location
	Dances            []Dance
	AllTags           []Tag
	Series            []EventSeries
	Templates         []EventTemplate
	FilterIncludePast bool
	TotalCount        int
}

func adminInstructorDashboardHandler(cfg *Config, tmpls *Templates, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}

		instructor, err := client.GetInstructor(r.Context(), id)
		if err != nil {
			http.NotFound(w, r)
			return
		}

		token := getSessionToken(r)

		orgs, _ := client.GetOrganizations(r.Context())
		orgMap := make(map[int]string, len(orgs))
		for _, o := range orgs {
			orgMap[o.ID] = o.Name
		}

		includePast := r.URL.Query().Get("include_past") == "1"
		params := url.Values{}
		params.Set("instructor_id", strconv.Itoa(id))
		params.Set("limit", "1000")
		if includePast {
			params.Set("include_past", "true")
		}

		events, total, err := client.GetAdminEventsWithTotal(r.Context(), token, params)
		if err != nil {
			http.Error(w, "could not load events", http.StatusBadGateway)
			return
		}

		locs, _ := client.GetLocations(r.Context())
		dances, _ := client.GetDances(r.Context())
		allTags, _ := client.GetTags(r.Context())
		series, _ := client.GetSeriesListForInstructor(r.Context(), id, token)
		templates, _ := listTemplatesForInstructor(db, id)

		renderTemplate(w, tmpls.adminInstructorDashboard, tmplData(r, cfg, i18n, instructor.Name, AdminInstructorDashboardData{
			Instructor:        instructor,
			Events:            events,
			OrgMap:            orgMap,
			Locations:         locs,
			Dances:            dances,
			AllTags:           allTags,
			Series:            series,
			Templates:         templates,
			FilterIncludePast: includePast,
			TotalCount:        total,
		}))
	}
}

// ── Admin musician dashboard (/admin/musician/{id}) ──────────────────────────

type AdminMusicianDashboardData struct {
	Musician          Musician
	Events            []Event
	OrgMap            map[int]string
	Locations         []Location
	Dances            []Dance
	AllTags           []Tag
	Series            []EventSeries
	Templates         []EventTemplate
	FilterIncludePast bool
	TotalCount        int
}

func adminMusicianDashboardHandler(cfg *Config, tmpls *Templates, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}

		musician, err := client.GetMusician(r.Context(), id)
		if err != nil {
			http.NotFound(w, r)
			return
		}

		token := getSessionToken(r)

		orgs, _ := client.GetOrganizations(r.Context())
		orgMap := make(map[int]string, len(orgs))
		for _, o := range orgs {
			orgMap[o.ID] = o.Name
		}

		includePast := r.URL.Query().Get("include_past") == "1"
		params := url.Values{}
		params.Set("musician_id", strconv.Itoa(id))
		params.Set("limit", "1000")
		if includePast {
			params.Set("include_past", "true")
		}

		events, total, err := client.GetAdminEventsWithTotal(r.Context(), token, params)
		if err != nil {
			http.Error(w, "could not load events", http.StatusBadGateway)
			return
		}

		locs, _ := client.GetLocations(r.Context())
		dances, _ := client.GetDances(r.Context())
		allTags, _ := client.GetTags(r.Context())
		series, _ := client.GetSeriesListForMusician(r.Context(), id, token)
		templates, _ := listTemplatesForMusician(db, id)

		renderTemplate(w, tmpls.adminMusicianDashboard, tmplData(r, cfg, i18n, musician.Bandname, AdminMusicianDashboardData{
			Musician:          musician,
			Events:            events,
			OrgMap:            orgMap,
			Locations:         locs,
			Dances:            dances,
			AllTags:           allTags,
			Series:            series,
			Templates:         templates,
			FilterIncludePast: includePast,
			TotalCount:        total,
		}))
	}
}

// POST /admin/api/instructor/quick-create — inline instructor creation from event form.
// Normalises the requested name, returns an existing instructor on a name match, or creates a new one.
func adminInstructorQuickCreateHandler(client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := requireLogin(w, r); !ok {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var req struct {
			Name string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Name) == "" {
			writeJSONError(w, r, http.StatusBadRequest, "invalid")
			return
		}
		name := strings.TrimSpace(req.Name)
		normName := normalizeForMatch(name)

		instructors, _ := client.GetInstructors(r.Context())
		for _, inst := range instructors {
			if normalizeForMatch(inst.Name) == normName {
				json.NewEncoder(w).Encode(map[string]any{"id": inst.ID, "name": inst.Name, "existing": true})
				return
			}
		}

		inst, err := client.CreateInstructor(r.Context(), Instructor{Name: name}, getSessionToken(r))
		if err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "create failed")
			return
		}
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{"id": inst.ID, "name": inst.Name, "existing": false})
	}
}

// POST /admin/api/musician/quick-create — inline musician creation from event form.
// Normalises the requested bandname, returns an existing musician on a name match
// (using the same normalizeForMatch logic as enrichment), or creates a new one.
func adminMusicianQuickCreateHandler(client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := requireLogin(w, r); !ok {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var req struct {
			Bandname string `json:"bandname"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Bandname) == "" {
			writeJSONError(w, r, http.StatusBadRequest, "invalid")
			return
		}
		name := strings.TrimSpace(req.Bandname)
		normName := normalizeForMatch(name)

		musicians, _ := client.GetMusicians(r.Context())
		for _, m := range musicians {
			if normalizeForMatch(m.Bandname) == normName {
				json.NewEncoder(w).Encode(map[string]any{"id": m.ID, "bandname": m.Bandname, "existing": true})
				return
			}
		}
		for _, m := range musicians { // #2202: a known name variant
			for _, a := range m.Aliases {
				if normalizeForMatch(a) == normName {
					json.NewEncoder(w).Encode(map[string]any{"id": m.ID, "bandname": m.Bandname, "existing": true})
					return
				}
			}
		}

		m, err := client.CreateMusician(r.Context(), Musician{Bandname: name}, getSessionToken(r))
		if err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "create failed")
			return
		}
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{"id": m.ID, "bandname": m.Bandname, "existing": false})
	}
}

// countUnpublishedPast (#1413) returns how many unpublished events visible to
// the caller start before today, plus the /admin/events filter URL listing
// them. Only the X-Total-Count is needed, so it asks for a single row.
// Errors are swallowed (count 0): the notice is advisory.
func countUnpublishedPast(ctx context.Context, client *DansalClient, token string) (int, string) {
	now := time.Now()
	startOfToday := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	params := url.Values{
		"is_published":      {"false"},
		"include_past":      {"true"},
		"start_time_before": {strconv.FormatInt(startOfToday.Unix(), 10)},
		"limit":             {"1"},
	}
	_, n, err := client.GetAdminEventsWithTotal(ctx, token, params)
	if err != nil || n == 0 {
		return 0, ""
	}
	return n, "/admin/events?unpublished=1&include_past=1&date_to=" + startOfToday.AddDate(0, 0, -1).Format("2006-01-02")
}

// newVenueEventIDs (#1414) marks unpublished events whose venue row was
// created within two minutes of the event itself — the venue came in with
// this suggestion/import rather than being an existing one. Both created_at
// values are SQLite UTC timestamps, so comparing them directly is safe.
func newVenueEventIDs(events []Event, locs []Location) map[int]bool {
	created := make(map[int]time.Time, len(locs))
	for _, l := range locs {
		if t, ok := parseTime(l.CreatedAt); ok {
			created[l.ID] = t
		}
	}
	out := map[int]bool{}
	for _, e := range events {
		if e.IsPublished || e.LocationID == nil {
			continue
		}
		lt, ok := created[*e.LocationID]
		if !ok {
			continue
		}
		if et, ok := parseTime(e.CreatedAt); ok && et.Sub(lt).Abs() <= 2*time.Minute {
			out[e.ID] = true
		}
	}
	return out
}
