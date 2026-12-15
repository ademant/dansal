package main

import (
	"encoding/json"
	"github.com/ademant/dansal/internal/logging"
	"html/template"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// embedSiteName returns the display name for the host instance, used in
// "Powered by …" attribution links inside embedded widgets.
func embedSiteName(cfg *Config) string {
	if n := siteCfg.SiteName(); n != "" {
		return n
	}
	if cfg.SiteName != "" {
		return cfg.SiteName
	}
	return cfg.Domain
}

// embedLang returns the display language for embed pages: prefer the ?lang=
// query param, fall back to cookie/default.
func embedLang(r *http.Request, i18n *I18n) string {
	if l := r.URL.Query().Get("lang"); l != "" {
		if i18n.HasLang(l) {
			return l
		}
	}
	return i18n.detectLang(r)
}

// upcomingEvents filters events to those starting from now, sorted ascending.
func upcomingEvents(events []Event) []Event {
	now := time.Now().UTC()
	var out []Event
	for _, e := range events {
		t, ok := parseTime(e.StartTime)
		if !ok || t.Before(now) {
			continue
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].StartTime < out[j].StartTime
	})
	return out
}

// resolveOrgSlugs maps a list of org slug query params to a set of org IDs.
// Returns nil map (= all orgs) if no slugs were requested.
func resolveOrgSlugs(orgs []Organization, slugs []string) map[int]bool {
	if len(slugs) == 0 {
		return nil
	}
	m := make(map[int]bool)
	for _, slug := range slugs {
		for _, o := range orgs {
			if strings.EqualFold(effectiveSlug(o), slug) {
				m[o.ID] = true
			}
		}
	}
	return m
}

// resolveLocationIDs maps a list of ?location= query params to a set of
// location IDs. Returns nil map (= all locations) if none were requested.
func resolveLocationIDs(values []string) map[int]bool {
	if len(values) == 0 {
		return nil
	}
	m := make(map[int]bool)
	for _, v := range values {
		if id, err := strconv.Atoi(v); err == nil {
			m[id] = true
		}
	}
	if len(m) == 0 {
		return nil
	}
	return m
}

// embedEventFilter parses the hard filters of /embed/events, /embed/next and
// /embed/calendar (#2163). The tag vocabulary is only fetched (cached) when
// tags= is given; if it can't be loaded the slugs are taken as given.
func embedEventFilter(r *http.Request, client *DansalClient, orgs []Organization) eventFilter {
	q := r.URL.Query()
	var vocab []Tag
	if len(q["tags"]) > 0 {
		vocab, _ = client.GetTags(r.Context())
	}
	return parseEventFilter(q, orgs, vocab)
}

// embedEventsHandler serves GET /embed/events — filterable upcoming event list.
func embedEventsHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		lang := embedLang(r, i18n)
		mode := r.URL.Query().Get("mode")
		if mode == "" {
			mode = "agenda"
		}

		allEvents, err := client.GetFutureEventsCached(r.Context()) // #2168: the whole future, not the first 100
		if err != nil {
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
		allOrgs, err := client.GetOrganizations(r.Context())
		if err != nil {
			logHTTPError(w, r, err, "could not load organizations", http.StatusBadGateway)
			return
		}
		// Shared with /embed/next, /embed/calendar and the /agenda page
		// (#1580, #2163).
		events := embedEventFilter(r, client, allOrgs).apply(upcomingEvents(allEvents))

		// Build org name lookup for display.
		orgNames := make(map[int]string, len(allOrgs))
		for _, o := range allOrgs {
			orgNames[o.ID] = o.Name
		}

		strs := i18n.Strings(lang)
		renderEmbed(w, tmpls.embedEvents, map[string]any{
			"Lang":     lang,
			"Nonce":    nonceFromRequest(r),
			"Mode":     mode,
			"Events":   events,
			"OrgNames": orgNames,
			"Strings":  strs,
			"BaseURL":  cfg.BaseURL,
			"SiteName": embedSiteName(cfg),
		})
	}
}

// embedEventHandler serves GET /embed/event/{id} — single event card.
func embedEventHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		event, err := client.GetEvent(r.Context(), id)
		if err != nil || !event.IsPublished {
			http.NotFound(w, r)
			return
		}

		lang := embedLang(r, i18n)
		var orgName string
		if event.OrganizationID != nil {
			if o, err := client.GetOrganization(r.Context(), *event.OrganizationID); err == nil {
				orgName = o.Name
			}
		}

		strs := i18n.Strings(lang)
		renderEmbed(w, tmpls.embedEvent, map[string]any{
			"Lang":     lang,
			"Nonce":    nonceFromRequest(r),
			"Event":    event,
			"OrgName":  orgName,
			"Strings":  strs,
			"BaseURL":  cfg.BaseURL,
			"SiteName": embedSiteName(cfg),
		})
	}
}

// embedTimetableHandler serves GET /embed/timetable/{id} — a single event's
// full multi-room/multi-day timetable grid (#1175), for a festival that
// wants to embed just its own program elsewhere. Reuses the exact same
// timetableDays/timetableGrid rendering event.html already uses for its own
// public timetable section — see embed_timetable.html.
func embedTimetableHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		event, err := client.GetEvent(r.Context(), id)
		if err != nil || !event.IsPublished {
			http.NotFound(w, r)
			return
		}

		lang := embedLang(r, i18n)
		strs := i18n.Strings(lang)
		renderEmbed(w, tmpls.embedTimetable, map[string]any{
			"Lang":     lang,
			"Nonce":    nonceFromRequest(r),
			"Event":    event,
			"Strings":  strs,
			"BaseURL":  cfg.BaseURL,
			"SiteName": embedSiteName(cfg),
		})
	}
}

// embedOrgHandler serves GET /embed/org/{slug} — org profile card with upcoming events.
func embedOrgHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := r.PathValue("slug")
		lang := embedLang(r, i18n)

		count := 3
		if n, err := strconv.Atoi(r.URL.Query().Get("events")); err == nil && n >= 0 {
			count = n
		}

		allOrgs, err := client.GetOrganizations(r.Context())
		if err != nil {
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}

		var org *Organization
		for _, o := range allOrgs {
			if strings.EqualFold(effectiveSlug(o), slug) {
				org = &o
				break
			}
		}
		if org == nil {
			http.NotFound(w, r)
			return
		}

		var events []Event
		if count > 0 {
			all, err := client.GetEventsByOrg(r.Context(), org.ID)
			if err == nil {
				upcoming := upcomingEvents(all)
				if count < len(upcoming) {
					upcoming = upcoming[:count]
				}
				events = upcoming
			}
		}

		strs := i18n.Strings(lang)
		renderEmbed(w, tmpls.embedOrg, map[string]any{
			"Lang":     lang,
			"Nonce":    nonceFromRequest(r),
			"Org":      org,
			"Events":   events,
			"Strings":  strs,
			"BaseURL":  cfg.BaseURL,
			"SiteName": embedSiteName(cfg),
		})
	}
}

// embedNextHandler serves GET /embed/next — minimal upcoming events ticker.
func embedNextHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		lang := embedLang(r, i18n)

		count := 5
		if n, err := strconv.Atoi(r.URL.Query().Get("count")); err == nil && n > 0 {
			count = n
		}

		allEvents, err := client.GetFutureEventsCached(r.Context()) // #2168: the whole future, not the first 100
		if err != nil {
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
		allOrgs, err := client.GetOrganizations(r.Context())
		if err != nil {
			logHTTPError(w, r, err, "could not load organizations", http.StatusBadGateway)
			return
		}
		events := embedEventFilter(r, client, allOrgs).apply(upcomingEvents(allEvents))
		if count < len(events) {
			events = events[:count]
		}

		strs := i18n.Strings(lang)
		renderEmbed(w, tmpls.embedNext, map[string]any{
			"Lang":     lang,
			"Nonce":    nonceFromRequest(r),
			"Events":   events,
			"Strings":  strs,
			"BaseURL":  cfg.BaseURL,
			"SiteName": embedSiteName(cfg),
		})
	}
}

// locMarker is the compact per-location shape sent to the /embed/locations
// client for map markers.
type locMarker struct {
	ID     int     `json:"id"`
	Name   string  `json:"name"`
	Town   string  `json:"town,omitempty"`
	Lat    float64 `json:"lat"`
	Lng    float64 `json:"lng"`
	Future int     `json:"future"`
	Past   int     `json:"past"`
}

// embedLocationsHandler serves GET /embed/locations — a map of all locations
// with future/past event counts, linking to each location's public page.
// Optional ?org= filters to locations associated with the given org slug(s).
func embedLocationsHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		lang := embedLang(r, i18n)
		q := r.URL.Query()

		allLocations, err := client.GetLocationsWithEventCounts(r.Context())
		if err != nil {
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
		allOrgs, err := client.GetOrganizations(r.Context())
		if err != nil {
			logHTTPError(w, r, err, "could not load organizations", http.StatusBadGateway)
			return
		}
		orgFilter := resolveOrgSlugs(allOrgs, q["org"])

		markers := make([]locMarker, 0, len(allLocations))
		for _, l := range allLocations {
			if l.Latitude == nil || l.Longitude == nil {
				continue
			}
			if orgFilter != nil {
				match := false
				for _, oid := range l.OrganizationIDs {
					if orgFilter[oid] {
						match = true
						break
					}
				}
				if !match {
					continue
				}
			}
			markers = append(markers, locMarker{
				ID: l.ID, Name: l.Location, Town: l.Town,
				Lat: *l.Latitude, Lng: *l.Longitude,
				Future: l.FutureEventCount, Past: l.PastEventCount,
			})
		}
		locJSON, _ := json.Marshal(markers)

		strs := i18n.Strings(lang)
		renderEmbed(w, tmpls.embedLocations, map[string]any{
			"Lang":      lang,
			"Nonce":     nonceFromRequest(r),
			"LocData":   template.JS(locJSON),
			"Strings":   strs,
			"BaseURL":   cfg.BaseURL,
			"SiteName":  embedSiteName(cfg),
			"TileToken": siteCfg.TileToken(),
		})
	}
}

// calEvent is the compact per-event shape sent to the /embed/calendar client
// for map markers and client-side date/tag filtering.
type calEvent struct {
	ID        int      `json:"id"`
	Title     string   `json:"t"`
	Start     string   `json:"s"`
	End       string   `json:"e,omitempty"`
	Location  string   `json:"loc,omitempty"`
	Town      string   `json:"town,omitempty"`
	Lat       float64  `json:"lat,omitempty"`
	Lng       float64  `json:"lng,omitempty"`
	URL       string   `json:"url,omitempty"`
	Tags      []string `json:"tags,omitempty"`
	Org       string   `json:"org,omitempty"`
	Cancelled bool     `json:"x,omitempty"`
}

// embedOrgOption is one entry in the embed's org-checkbox filter, shown only
// when the embed was itself scoped to 2+ orgs via repeated ?org= params —
// lets a page embedding several organizers' events (e.g. a regional
// aggregator) let the viewer toggle which of *those* orgs to show, without
// exposing every org on the instance.
type embedOrgOption struct {
	ID   int
	Name string
}

// embedCalendarHandler serves GET /embed/calendar — map + filterable event list
// with a client-side date-range, event-type (tag), and (when the embed itself
// is scoped to 2+ orgs) per-org checkbox filter.
func embedCalendarHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		lang := embedLang(r, i18n)
		q := r.URL.Query()

		now := time.Now().UTC()
		from := now.Truncate(24 * time.Hour)
		to := from.AddDate(0, 0, 14)
		if v, ok := parseISODate(q.Get("from")); ok {
			from = v
		}
		if v, ok := parseISODate(q.Get("to")); ok {
			to = v
		}
		if !to.After(from) || to.Sub(from) > 366*24*time.Hour {
			to = from.AddDate(0, 0, 180)
		}

		filter := EventFilter{
			IsPublished:     true,
			IncludePast:     !from.After(now),
			StartTimeAfter:  from.Add(-time.Second).Unix(),
			StartTimeBefore: to.AddDate(0, 0, 1).Unix(),
			Limit:           apiListLimit,
		}
		allEvents, err := client.GetEventsFiltered(r.Context(), filter.Values())
		if err != nil {
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
		sort.Slice(allEvents, func(i, j int) bool { return allEvents[i].StartTime < allEvents[j].StartTime })

		allOrgs, err := client.GetOrganizations(r.Context())
		if err != nil {
			logHTTPError(w, r, err, "could not load organizations", http.StatusBadGateway)
			return
		}
		ef := embedEventFilter(r, client, allOrgs)
		orgFilter := ef.orgs
		orgNames := make(map[int]string, len(allOrgs))
		for _, o := range allOrgs {
			orgNames[o.ID] = o.Name
		}
		var orgOptions []embedOrgOption
		if len(orgFilter) > 1 {
			for _, o := range allOrgs {
				if orgFilter[o.ID] {
					orgOptions = append(orgOptions, embedOrgOption{ID: o.ID, Name: o.Name})
				}
			}
			sort.Slice(orgOptions, func(i, j int) bool { return orgOptions[i].Name < orgOptions[j].Name })
		}

		events := ef.apply(allEvents)

		cal := make([]calEvent, 0, len(events))
		for _, e := range events {
			ce := calEvent{
				ID: e.ID, Title: e.Title, Start: e.StartTime, End: e.EndTime,
				URL: e.URL, Tags: e.Tags, Cancelled: e.IsCancelled,
			}
			if e.Location != nil {
				ce.Location = e.Location.Location
				ce.Town = e.Location.Town
				if e.Location.Latitude != nil && e.Location.Longitude != nil {
					ce.Lat = *e.Location.Latitude
					ce.Lng = *e.Location.Longitude
				}
			}
			if e.OrganizationID != nil {
				ce.Org = orgNames[*e.OrganizationID]
			}
			cal = append(cal, ce)
		}
		calJSON, _ := json.Marshal(cal)

		allTags, err := client.GetTags(r.Context())
		if err != nil {
			logging.Errorf("embed calendar: could not load tags: %v", err)
		}

		// fpLocales maps a dansal language code to the flatpickr locale file
		// name vendored under static/flatpickr/l10n (#1448) -- en needs no
		// locale file at all (flatpickr's default).
		fpLocales := map[string]string{
			"de": "de", "fr": "fr", "es": "es", "it": "it",
			"nl": "nl", "uk": "uk", "ca": "cat", "pt": "pt",
			"pl": "pl", "cs": "cs", "br": "fr",
		}

		strs := i18n.Strings(lang)
		renderEmbed(w, tmpls.embedCalendar, map[string]any{
			"Lang":        lang,
			"Nonce":       nonceFromRequest(r),
			"Events":      events,
			"CalData":     template.JS(calJSON),
			"Tags":        allTags,
			"OrgNames":    orgNames,
			"OrgOptions":  orgOptions,
			"From":        from.Format("2006-01-02"),
			"To":          to.Format("2006-01-02"),
			"SelectedTag": q.Get("tag"),
			"FPLocale":    fpLocales[lang],
			"Strings":     strs,
			"BaseURL":     cfg.BaseURL,
			"SiteName":    embedSiteName(cfg),
			"TileToken":   siteCfg.TileToken(),
		})
	}
}

// embedParam describes one query parameter accepted by an embed widget, for
// the machine-readable manifest served at /embed/manifest.json.
type embedParam struct {
	Type        string `json:"type"`
	Repeatable  bool   `json:"repeatable,omitempty"`
	Default     string `json:"default,omitempty"`
	Description string `json:"description"`
}

// embedWidget describes one /embed/* route for the manifest.
type embedWidget struct {
	Path        string                `json:"path"`
	Description string                `json:"description"`
	Params      map[string]embedParam `json:"params"`
}

// embedManifest is the static, hand-maintained source of truth for
// /embed/manifest.json — kept next to the handlers it documents so a change
// to a handler's query params is a visible diff against this struct.
var embedManifest = map[string]embedWidget{
	"events": {
		Path:        "/embed/events",
		Description: "Filterable upcoming event list",
		Params: map[string]embedParam{
			"org":       {Type: "string", Repeatable: true, Description: "org slug filter; repeatable, e.g. ?org=a&org=b"},
			"location":  {Type: "number", Repeatable: true, Description: "location ID filter; repeatable"},
			"tags":      {Type: "string", Repeatable: true, Description: "tag slug filter, any-of; repeatable or comma-separated; unknown slugs are ignored"},
			"country":   {Type: "string", Repeatable: true, Description: "venue country, ISO 3166-1 alpha-2 (case-insensitive); repeatable or comma-separated"},
			"lat":       {Type: "number", Description: "radius centre latitude (-90..90); needs lon and radius_km"},
			"lon":       {Type: "number", Description: "radius centre longitude (-180..180); needs lat and radius_km"},
			"radius_km": {Type: "number", Description: "keep events whose venue lies within this many km of lat/lon (> 0, capped at 500); events without coordinates are left out"},
			"mode":      {Type: "string", Default: "agenda", Description: "display mode"},
			"lang":      {Type: "string", Description: "override display language (2-letter code)"},
		},
	},
	"event": {
		Path:        "/embed/event/{id}",
		Description: "Single event card",
		Params: map[string]embedParam{
			"lang": {Type: "string", Description: "override display language (2-letter code)"},
		},
	},
	"timetable": {
		Path:        "/embed/timetable/{id}",
		Description: "Single event's full multi-room/multi-day timetable grid",
		Params: map[string]embedParam{
			"lang": {Type: "string", Description: "override display language (2-letter code)"},
		},
	},
	"org": {
		Path:        "/embed/org/{slug}",
		Description: "Organization profile card with upcoming events",
		Params: map[string]embedParam{
			"events": {Type: "number", Default: "3", Description: "number of upcoming events to show (0 to hide the list)"},
			"lang":   {Type: "string", Description: "override display language (2-letter code)"},
		},
	},
	"next": {
		Path:        "/embed/next",
		Description: "Minimal upcoming events ticker",
		Params: map[string]embedParam{
			"org":       {Type: "string", Repeatable: true, Description: "org slug filter; repeatable"},
			"location":  {Type: "number", Repeatable: true, Description: "location ID filter; repeatable"},
			"tags":      {Type: "string", Repeatable: true, Description: "tag slug filter, any-of; repeatable or comma-separated; unknown slugs are ignored"},
			"country":   {Type: "string", Repeatable: true, Description: "venue country, ISO 3166-1 alpha-2 (case-insensitive); repeatable or comma-separated"},
			"lat":       {Type: "number", Description: "radius centre latitude (-90..90); needs lon and radius_km"},
			"lon":       {Type: "number", Description: "radius centre longitude (-180..180); needs lat and radius_km"},
			"radius_km": {Type: "number", Description: "keep events whose venue lies within this many km of lat/lon (> 0, capped at 500); events without coordinates are left out"},
			"count":     {Type: "number", Default: "5", Description: "max number of events to show"},
			"lang":      {Type: "string", Description: "override display language (2-letter code)"},
		},
	},
	"locations": {
		Path:        "/embed/locations",
		Description: "Map of all locations with future/past event counts",
		Params: map[string]embedParam{
			"org":  {Type: "string", Repeatable: true, Description: "org slug filter; repeatable"},
			"lang": {Type: "string", Description: "override display language (2-letter code)"},
		},
	},
	"calendar": {
		Path:        "/embed/calendar",
		Description: "Combined map + filterable event list with client-side date-range and tag filter. When org is given 2+ times, the embed also shows one checkbox per configured org so the viewer can toggle which of them to display.",
		Params: map[string]embedParam{
			"org":       {Type: "string", Repeatable: true, Description: "org slug filter; repeatable"},
			"location":  {Type: "number", Repeatable: true, Description: "location ID filter; repeatable"},
			"tags":      {Type: "string", Repeatable: true, Description: "tag slug filter, any-of; repeatable or comma-separated; unknown slugs are ignored"},
			"country":   {Type: "string", Repeatable: true, Description: "venue country, ISO 3166-1 alpha-2 (case-insensitive); repeatable or comma-separated"},
			"lat":       {Type: "number", Description: "radius centre latitude (-90..90); needs lon and radius_km"},
			"lon":       {Type: "number", Description: "radius centre longitude (-180..180); needs lat and radius_km"},
			"radius_km": {Type: "number", Description: "keep events whose venue lies within this many km of lat/lon (> 0, capped at 500); events without coordinates are left out"},
			"from":      {Type: "string", Description: "start date, YYYY-MM-DD (default: today)"},
			"to":        {Type: "string", Description: "end date, YYYY-MM-DD (default: 14 days after from)"},
			"tag":       {Type: "string", Description: "pre-select a tag slug in the client-side filter"},
			"lang":      {Type: "string", Description: "override display language (2-letter code)"},
		},
	},
	"month": {
		Path:        "/embed/month",
		Description: "One month as a Monday-first calendar grid (a day-grouped list below 600 px wide), with prev/next month links that keep the filters. Months more than 24 away from the current one are 404.",
		Params: map[string]embedParam{
			"month":     {Type: "string", Description: "YYYY-MM (default: the current month in the instance time zone; malformed values fall back to it)"},
			"org":       {Type: "string", Repeatable: true, Description: "org slug filter; repeatable"},
			"location":  {Type: "number", Repeatable: true, Description: "location ID filter; repeatable"},
			"tags":      {Type: "string", Repeatable: true, Description: "tag slug filter, any-of; repeatable or comma-separated; unknown slugs are ignored"},
			"country":   {Type: "string", Repeatable: true, Description: "venue country, ISO 3166-1 alpha-2 (case-insensitive); repeatable or comma-separated"},
			"lat":       {Type: "number", Description: "radius centre latitude (-90..90); needs lon and radius_km"},
			"lon":       {Type: "number", Description: "radius centre longitude (-180..180); needs lat and radius_km"},
			"radius_km": {Type: "number", Description: "keep events whose venue lies within this many km of lat/lon (> 0, capped at 500); events without coordinates are left out"},
			"lang":      {Type: "string", Description: "override display language (2-letter code)"},
		},
	},
}

// embedManifestHandler serves GET /embed/manifest.json — a machine-readable
// description of every /embed/* widget and its query params, so integrators
// (e.g. the wp-dansal WordPress plugin) can introspect embed options at
// runtime instead of hardcoding them.
func embedManifestHandler(cfg *Config) http.HandlerFunc {
	data, _ := json.MarshalIndent(map[string]any{"widgets": embedManifest}, "", "  ")
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.Write(data)
	}
}
