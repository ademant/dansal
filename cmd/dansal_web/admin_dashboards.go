package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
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
		// The rest of the page's lists don't depend on these events (#2425).
		var (
			allOrgEvents []Event
			locs         []Location
			dances       []Dance
			allTags      []Tag
			series       []EventSeries
			allFS        []FetchSource
		)
		err = fetchParallel(
			func() (err error) {
				allOrgEvents, _, err = client.GetAdminEventsWithTotal(r.Context(), token, baseParams)
				return err
			},
			func() (err error) {
				locs, err = client.GetLocations(r.Context())
				return optionalList("locations", err)
			},
			func() (err error) { dances, err = client.GetDances(r.Context()); return optionalList("dances", err) },
			func() (err error) { allTags, err = client.GetTags(r.Context()); return optionalList("tags", err) },
			func() (err error) {
				series, err = client.GetSeriesList(r.Context(), token)
				return optionalList("series", err)
			},
			func() (err error) {
				if len(org.FetchSourceIDs) == 0 {
					return nil
				}
				allFS, err = client.GetFetchSources(r.Context(), token)
				return optionalList("feeds", err)
			},
		)
		if err != nil {
			http.Error(w, "could not load events", http.StatusBadGateway)
			return
		}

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

		// type/dance are narrowed in-memory (as in adminEventsHandler; the
		// API has no parameters for them).
		events = adminEventFilter{Type: filterType, Dance: filterDance}.filterEvents(events)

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
			for _, fs := range allFS {
				if wantFS[fs.ID] {
					orgFetchSources = append(orgFetchSources, fs)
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

		token := getSessionToken(r)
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

		// Everything below depends only on the location: load it together
		// (#2425). Only the events are required.
		var (
			parent          *Location
			orgs            []Organization
			userOrgIDs      []int
			events          []Event
			total           int
			locs            []Location
			dances          []Dance
			allTags         []Tag
			series          []EventSeries
			roomEventCounts map[int]int
		)
		err = fetchParallel(
			func() (err error) {
				events, total, err = client.GetAdminEventsWithTotal(r.Context(), token, params)
				return err
			},
			func() error {
				if loc.ParentID != nil {
					if p, err := client.GetLocation(r.Context(), *loc.ParentID); err == nil {
						parent = &p
					} else {
						optionalList("parent location", err)
					}
				}
				return nil
			},
			func() (err error) {
				orgs, err = client.GetOrganizations(r.Context())
				return optionalList("organizations", err)
			},
			func() error {
				if su.Role != "admin" {
					userOrgIDs = getUserOrgIDs(r.Context(), client, su.ID, token)
				}
				return nil
			},
			func() (err error) {
				locs, err = client.GetLocations(r.Context())
				return optionalList("locations", err)
			},
			func() (err error) { dances, err = client.GetDances(r.Context()); return optionalList("dances", err) },
			func() (err error) { allTags, err = client.GetTags(r.Context()); return optionalList("tags", err) },
			func() (err error) {
				series, err = client.GetSeriesList(r.Context(), token)
				return optionalList("series", err)
			},
			func() (err error) {
				if len(loc.Children) == 0 {
					return nil
				}
				roomEventCounts, err = client.GetLocationEventCounts(r.Context(), token)
				return optionalList("room event counts", err)
			},
		)
		if err != nil {
			http.Error(w, "could not load events", http.StatusBadGateway)
			return
		}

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

		d, err := loadPersonDashboard(r, client, token, "instructor_id", id,
			func() ([]EventSeries, error) { return client.GetSeriesListForInstructor(r.Context(), id, token) })
		if err != nil {
			http.Error(w, "could not load events", http.StatusBadGateway)
			return
		}
		orgMap, events, total, locs, dances, allTags, series := d.orgMap, d.events, d.total, d.locs, d.dances, d.tags, d.series
		includePast := r.URL.Query().Get("include_past") == "1"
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

		d, err := loadPersonDashboard(r, client, token, "musician_id", id,
			func() ([]EventSeries, error) { return client.GetSeriesListForMusician(r.Context(), id, token) })
		if err != nil {
			http.Error(w, "could not load events", http.StatusBadGateway)
			return
		}
		orgMap, events, total, locs, dances, allTags, series := d.orgMap, d.events, d.total, d.locs, d.dances, d.tags, d.series
		includePast := r.URL.Query().Get("include_past") == "1"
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

// personDashboard is what the musician and instructor dashboards list.
type personDashboard struct {
	orgMap map[int]string
	events []Event
	total  int
	locs   []Location
	dances []Dance
	tags   []Tag
	series []EventSeries
}

// loadPersonDashboard loads a musician's or instructor's events (by the API
// filter param, e.g. "musician_id") together with the page's lists (#2425).
// Only the events are required; a failed list is logged.
func loadPersonDashboard(r *http.Request, client *DansalClient, token, param string, id int, seriesFn func() ([]EventSeries, error)) (personDashboard, error) {
	ctx := r.Context()
	params := url.Values{}
	params.Set(param, strconv.Itoa(id))
	params.Set("limit", "1000")
	if r.URL.Query().Get("include_past") == "1" {
		params.Set("include_past", "true")
	}
	var d personDashboard
	var orgs []Organization
	err := fetchParallel(
		func() (err error) {
			d.events, d.total, err = client.GetAdminEventsWithTotal(ctx, token, params)
			return err
		},
		func() (err error) {
			orgs, err = client.GetOrganizations(ctx)
			return optionalList("organizations", err)
		},
		func() (err error) { d.locs, err = client.GetLocations(ctx); return optionalList("locations", err) },
		func() (err error) { d.dances, err = client.GetDances(ctx); return optionalList("dances", err) },
		func() (err error) { d.tags, err = client.GetTags(ctx); return optionalList("tags", err) },
		func() (err error) { d.series, err = seriesFn(); return optionalList("series", err) },
	)
	d.orgMap = make(map[int]string, len(orgs))
	for _, o := range orgs {
		d.orgMap[o.ID] = o.Name
	}
	return d, err
}
