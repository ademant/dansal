package main

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

// adminEventFilter is the /admin/events filter from the query string
// (#2419): what goes to the API (apiParams) and what is narrowed in memory
// afterwards (match), because the API has no parameter for it.
type adminEventFilter struct {
	IncludePast                       bool
	OrgID, LocationID, MusicianID     int // OrgID -1 = no org assigned
	DateFrom, DateTo                  string
	Type, Dance, City                 string
	CreatedAfter, Source              string
	Unpublished, NotVerified, Flagged bool
	EmailNotVerified, HasSource       bool
	NoLocation, SourceMissing         bool
	ImportReview                      string // "", "awaiting", "rejected" (#2026)
}

func parseAdminEventFilter(q url.Values) adminEventFilter {
	f := adminEventFilter{
		IncludePast:      q.Get("include_past") == "1",
		DateFrom:         q.Get("date_from"),
		DateTo:           q.Get("date_to"),
		Type:             q.Get("type"),
		Dance:            q.Get("dance"),
		City:             q.Get("city"),
		CreatedAfter:     q.Get("created_after"),
		Source:           q.Get("source"),
		Unpublished:      q.Get("unpublished") == "1",
		NotVerified:      q.Get("not_verified") == "1",
		Flagged:          q.Get("flagged") == "1",
		EmailNotVerified: q.Get("email_not_verified") == "1",
		HasSource:        q.Get("has_source") == "1",
		NoLocation:       q.Get("no_location") == "1",
		SourceMissing:    q.Get("source_missing") == "1", // #2028
	}
	f.OrgID, _ = strconv.Atoi(q.Get("org_id"))
	f.LocationID, _ = strconv.Atoi(q.Get("location_id"))
	f.MusicianID, _ = strconv.Atoi(q.Get("musician_id"))
	// #2026: ?import_review=1 awaiting review, =rejected the rejected ones.
	switch q.Get("import_review") {
	case "1":
		f.ImportReview = "awaiting"
	case "rejected":
		f.ImportReview = "rejected"
	}
	return f
}

// active: any filter is set, so the whole result set is loaded (not one
// page) and the in-memory narrowing sees everything.
func (f adminEventFilter) active() bool {
	return f.IncludePast || f.OrgID != 0 || f.LocationID != 0 || f.MusicianID != 0 ||
		f.DateFrom != "" || f.DateTo != "" || f.Type != "" || f.Dance != "" ||
		f.City != "" || f.CreatedAfter != "" || f.Source != "" ||
		f.Unpublished || f.NotVerified || f.Flagged || f.EmailNotVerified ||
		f.HasSource || f.NoLocation || f.ImportReview != "" || f.SourceMissing
}

// clientSide: org/type/dance/city/flagged/has_source are narrowed in memory,
// which decouples the API's total from what's shown — offset paging is then
// not offered, so Prev/Next stay accurate.
func (f adminEventFilter) clientSide() bool {
	return f.OrgID != 0 || f.Type != "" || f.Dance != "" || f.City != "" || f.Flagged || f.HasSource
}

// apiParams are the query parameters for GET /api/v1/events (without limit
// and offset).
func (f adminEventFilter) apiParams() url.Values {
	params := url.Values{}
	if f.IncludePast {
		params.Set("include_past", "true")
	}
	if f.DateFrom != "" {
		if t, ok := parseISODate(f.DateFrom); ok {
			params.Set("start_time_after", strconv.FormatInt(t.Unix()-1, 10))
		}
	}
	if f.DateTo != "" {
		if t, ok := parseISODate(f.DateTo); ok {
			params.Set("start_time_before", strconv.FormatInt(t.Add(24*time.Hour).Unix(), 10))
		}
	}
	if f.LocationID != 0 {
		params.Set("location_id", strconv.Itoa(f.LocationID))
	}
	if f.MusicianID != 0 {
		params.Set("musician_id", strconv.Itoa(f.MusicianID))
	}
	if f.CreatedAfter != "" {
		params.Set("created_after", f.CreatedAfter)
	}
	if f.Source != "" {
		params.Set("source", f.Source)
	}
	// These filters reach back before today: they need the full range.
	needPast := false
	if f.Unpublished {
		params.Set("is_published", "false")
		needPast = true
	}
	if f.NotVerified {
		// #1986: filtered server-side so the page limit can't drop later
		// suggestions/pending edits; match keeps a guard.
		params.Set("not_verified", "true")
		needPast = true
	}
	if f.Flagged {
		// #1427: filtered server-side so the page limit can't drop
		// flagged events; match keeps a guard.
		params.Set("needs_duplicate_review", "true")
		needPast = true
	}
	if f.HasSource {
		// #1986: the API's has_source filter (#1584) applies before LIMIT.
		params.Set("has_source", "true")
		needPast = true
	}
	if f.NoLocation {
		// #2003: published events without a real venue, filtered
		// server-side (before LIMIT).
		params.Set("no_location", "true")
		if !f.Unpublished {
			params.Set("is_published", "true")
		}
	}
	if f.SourceMissing {
		params.Set("source_missing", "1")
	}
	if f.ImportReview != "" {
		params.Set("import_review", f.ImportReview)
		needPast = true
	}
	if f.EmailNotVerified {
		// email_verified=0 events can predate today (stuck since a feed
		// import before the next server restart's backfill caught up).
		params.Set("email_verified", "false")
		needPast = true
	}
	if needPast {
		params.Set("include_past", "true")
	}
	return params
}

// match narrows in memory what the API can't filter (org, type, dance,
// city), and re-checks the server-side ones as a guard.
func (f adminEventFilter) match(e Event) bool {
	switch {
	case f.OrgID == -1 && e.OrganizationID != nil:
		return false
	case f.OrgID > 0 && (e.OrganizationID == nil || *e.OrganizationID != f.OrgID):
		return false
	case f.Type != "" && !eventHasType(e, f.Type):
		return false
	case f.Dance != "" && !slices.Contains(e.DanceNames, f.Dance):
		return false
	case f.City != "" && (e.Location == nil || e.Location.Town != f.City):
		return false
	case f.NotVerified && e.IsPublished && e.PendingEditJSON == "":
		return false
	case f.Flagged && !e.NeedsDuplicateReview:
		return false
	case f.HasSource && e.Source == "":
		return false
	case f.EmailNotVerified && e.EmailVerified:
		return false
	}
	return true
}

// eventHasType: the admin list's type filter on tags (not the has_* fields).
func eventHasType(e Event, typ string) bool {
	switch typ {
	case "ball":
		return slices.Contains(e.Tags, "bal-folk") || slices.Contains(e.Tags, "fest-noz")
	case "workshop":
		return slices.Contains(e.Tags, "workshop") || slices.Contains(e.Tags, "dance-workshop") ||
			slices.Contains(e.Tags, "musician-workshop") || slices.Contains(e.Tags, "music-course")
	case "festival":
		return slices.Contains(e.Tags, "festival")
	}
	return false
}

// filterEvents keeps the events f matches, in place.
func (f adminEventFilter) filterEvents(events []Event) []Event {
	out := events[:0]
	for _, e := range events {
		if f.match(e) {
			out = append(out, e)
		}
	}
	return out
}

// adminFilterOptions are the reference lists the filter form offers.
type adminFilterOptions struct {
	Orgs      []Organization
	Locations []Location // by town, then short name
	Musicians []Musician
	Dances    []Dance
	Tags      []Tag
	Series    []EventSeries
}

// loadFilterOptions loads the lists in parallel (#2425). They are optional:
// a failed one is logged and the form shows it empty.
func loadFilterOptions(ctx context.Context, client *DansalClient, token string) adminFilterOptions {
	var o adminFilterOptions
	fetchParallel(
		func() (err error) {
			o.Orgs, err = client.GetOrganizations(ctx)
			return optionalList("organizations", err)
		},
		func() (err error) { o.Locations, err = client.GetLocations(ctx); return optionalList("locations", err) },
		func() (err error) { o.Musicians, err = client.GetMusicians(ctx); return optionalList("musicians", err) },
		func() (err error) { o.Dances, err = client.GetDances(ctx); return optionalList("dances", err) },
		func() (err error) { o.Tags, err = client.GetTags(ctx); return optionalList("tags", err) },
		func() (err error) {
			o.Series, err = client.GetSeriesList(ctx, token)
			return optionalList("series", err)
		},
	)
	sortLocationsByTown(o.Locations)
	return o
}

// optionalList logs a failed optional list and lets the page render (#2425).
func optionalList(what string, err error) error {
	// A visitor leaving the page cancels the request: not worth a line.
	if err != nil && !errors.Is(err, context.Canceled) {
		logging.Warnf("admin page: %s list unavailable: %v", what, err)
	}
	return nil
}

// sortLocationsByTown orders locations by town, then short name (else name).
func sortLocationsByTown(locs []Location) {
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
}
