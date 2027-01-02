package main

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"time"
)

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
