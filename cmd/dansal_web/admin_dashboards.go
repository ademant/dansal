package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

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
