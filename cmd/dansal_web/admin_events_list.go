package main

import (
	"context"
	"net/http"
	"net/url"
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
		f := parseAdminEventFilter(q)
		params := f.apiParams()

		// Fetch all events when any filter is active so the in-memory
		// narrowing (match) operates on the full result set.
		hasFilter := f.active()
		limit := adminListPageSize
		if hasFilter {
			limit = apiListLimit
		}
		params.Set("limit", strconv.Itoa(limit))
		offset := 0
		if !f.clientSide() {
			if o, err := strconv.Atoi(q.Get("offset")); err == nil && o > 0 {
				offset = o
			}
		}
		if offset > 0 {
			params.Set("offset", strconv.Itoa(offset))
		}

		// The list, the "unpublished past" hint and the form's reference
		// lists don't depend on each other: load them together (#2425).
		token := getSessionToken(r)
		var (
			events             []Event
			total              int
			unpublishedPast    int
			unpublishedPastURL string
			opts               adminFilterOptions
		)
		err := fetchParallel(
			func() (err error) {
				events, total, err = client.GetAdminEventsWithTotal(r.Context(), token, params)
				return err
			},
			func() error {
				if !hasFilter && offset == 0 {
					unpublishedPast, unpublishedPastURL = countUnpublishedPast(r.Context(), client, token)
				}
				return nil
			},
			func() error { opts = loadFilterOptions(r.Context(), client, token); return nil },
		)
		if err != nil {
			http.Error(w, "could not load events", http.StatusBadGateway)
			return
		}
		events = f.filterEvents(events)

		var prevURL, nextURL string
		if !f.clientSide() {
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
				prevURL = pageURL(max(offset-limit, 0))
			}
			if offset+len(events) < total {
				nextURL = pageURL(offset + limit)
			}
		}

		orgs, locs := opts.Orgs, opts.Locations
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
		if f.OrgID == -1 {
			filterOrgName = i18n.T(r, "filter_no_org")
		} else if f.OrgID != 0 {
			filterOrgName = orgMap[f.OrgID]
		}
		var filterLocationName string
		if l, ok := locMap[f.LocationID]; ok && f.LocationID != 0 {
			filterLocationName = locationDisplayName(l)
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
			Musicians:              opts.Musicians,
			Dances:                 opts.Dances,
			AllTags:                opts.Tags,
			Series:                 opts.Series,
			FilterIncludePast:      f.IncludePast,
			FilterOrgID:            f.OrgID,
			FilterOrgName:          filterOrgName,
			FilterLocationID:       f.LocationID,
			FilterLocationName:     filterLocationName,
			FilterCity:             f.City,
			FilterDateFrom:         f.DateFrom,
			FilterDateTo:           f.DateTo,
			FilterMusicianID:       f.MusicianID,
			FilterType:             f.Type,
			FilterDance:            f.Dance,
			FilterCreatedAfter:     f.CreatedAfter,
			FilterSource:           f.Source,
			FilterNotVerified:      f.NotVerified || f.Unpublished,
			FilterFlagged:          f.Flagged,
			FilterEmailNotVerified: f.EmailNotVerified,
			FilterHasSource:        f.HasSource,
			FilterNoLocation:       f.NoLocation,
			FilterImportReview:     f.ImportReview,
			FilterSourceMissing:    f.SourceMissing,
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
