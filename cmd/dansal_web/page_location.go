package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

type LocationPageData struct {
	Location        Location
	Events          []Event // upcoming
	PastEvents      []Event // #1437: most recent past events at this location, newest first
	PastEventsTotal int     // #1437: total past events ever held here (X-Total-Count), for the trust-signal count
	NearbyHint      *NearbyHint
}

// NearbyHint is the venue page's "no upcoming events here, but N within
// X km" fallback (#1436) — nil unless the venue has no upcoming events, has
// coordinates, and at least one radius around it has >=1 event in the next
// locationNearbyMonths.
type NearbyHint struct {
	Count     int
	RadiusKm  int
	SearchURL string
}

// locationPastEventsLimit caps the venue page's "recent past events" teaser
// (#1437) — a short list, not a full history.
const locationPastEventsLimit = 5

// locationNearbyMonths is the lookahead window the nearby-radius fallback
// (#1436) checks for events — matches the proposal's "next 3 months".
const locationNearbyMonths = 3

// nearbyHint computes the "no upcoming events here, but N within X km"
// fallback (#1436) around (lat, lon) — nil unless at least one radius has
// >=1 published event in the next locationNearbyMonths. label is the town
// or venue name shown on the /search deep link this builds. Shared by
// locationHandler (venue pages) and cityHubHandler (#1506 — town pages with
// no upcoming events).
func nearbyHint(ctx context.Context, client *DansalClient, lat, lon float64, label string) *NearbyHint {
	from := time.Now().Format("2006-01-02")
	to := time.Now().AddDate(0, locationNearbyMonths, 0).Format("2006-01-02")
	nc, err := client.GetNearbyCounts(ctx, lat, lon, from, to)
	if err != nil {
		logging.Errorf("nearbyHint(%s): could not load nearby counts: %v", label, err)
		return nil
	}
	for _, radius := range nc.RadiiKm {
		if n := nc.Counts[strconv.Itoa(radius)]; n >= 1 {
			qs := url.Values{
				"lat":    {strconv.FormatFloat(lat, 'f', -1, 64)},
				"lng":    {strconv.FormatFloat(lon, 'f', -1, 64)},
				"radius": {strconv.Itoa(radius)},
				"from":   {from},
				"to":     {to},
				"label":  {label},
			}
			return &NearbyHint{Count: n, RadiusKm: radius, SearchURL: "/search?" + qs.Encode()}
		}
	}
	return nil
}

func locationPageHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// #1457: some crawlers resolve the geo: navigation link
		// (location.html) as if it were relative, requesting
		// /location/geo:lat,lon -- a 410 drains their retry queue faster
		// than a plain 404 would.
		if strings.HasPrefix(r.PathValue("id"), "geo:") {
			htmlError(w, r, http.StatusGone)
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		loc, err := client.GetLocation(r.Context(), id)
		if err != nil {
			if errors.Is(err, errNotFound) || errors.Is(err, errExpired) {
				if redir, rerr := client.GetEntityRedirect(r.Context(), "location", id); rerr == nil {
					http.Redirect(w, r, fmt.Sprintf("/location/%d", redir.NewID), http.StatusMovedPermanently)
					return
				}
				if errors.Is(err, errExpired) {
					htmlError(w, r, http.StatusGone)
				} else {
					http.NotFound(w, r)
				}
			} else {
				logHTTPError(w, r, err, "could not load location", http.StatusBadGateway)
			}
			return
		}
		// A parent (building) page aggregates events across all its rooms
		// (#687) — a room is a child Location, so its events live under its
		// own location_id and wouldn't otherwise show up on the building page.
		// Fetch the parent and every room in parallel instead of one N+1
		// round-trip per child (perf #1032).
		ids := []int{id}
		for _, child := range loc.Children {
			ids = append(ids, child.ID)
		}
		eventsByLoc := make([][]Event, len(ids))
		fns := make([]func() error, len(ids))
		for i, lid := range ids {
			i, lid := i, lid
			fns[i] = func() error {
				ev, eErr := client.GetEventsByLocation(r.Context(), lid)
				if eErr != nil {
					return eErr
				}
				eventsByLoc[i] = ev
				return nil
			}
		}
		if err := fetchParallel(fns...); err != nil {
			logHTTPError(w, r, err, "could not load location events", http.StatusBadGateway)
			return
		}
		var events []Event
		for _, ev := range eventsByLoc {
			events = append(events, ev...)
		}
		if len(loc.Children) > 0 {
			sort.Slice(events, func(i, j int) bool { return events[i].StartTime < events[j].StartTime })
		}

		title := loc.ShortName
		if title == "" {
			title = loc.Location
		}

		// #1437: recent past events at this location (not aggregated across
		// a building's rooms the way upcoming Events is above — a room's own
		// past-events teaser is a smaller, separate concern than this page's
		// "is this venue still active" signal).
		pastEvents, pastTotal, pErr := client.GetPastEventsByLocationWithTotal(r.Context(), id, locationPastEventsLimit)
		if pErr != nil {
			logging.Errorf("location %d: could not load past events: %v", id, pErr)
		}

		// #1436: when there's nothing upcoming, offer the nearest radius
		// with at least one event instead of a dead end.
		var hint *NearbyHint
		if len(events) == 0 && loc.Latitude != nil && loc.Longitude != nil {
			hint = nearbyHint(r.Context(), client, *loc.Latitude, *loc.Longitude, title)
		}

		// #1894: title and description name the town and the next dates.
		seoStrs, seoLang, seoDateFormat := entitySEOLang(i18n, r)
		td := tmplData(r, cfg, i18n, venueSEOTitle(seoStrs, title, loc.Town), LocationPageData{
			Location:        loc,
			Events:          events,
			PastEvents:      pastEvents,
			PastEventsTotal: pastTotal,
			NearbyHint:      hint,
		})
		venueName := title
		if loc.Town != "" && !mentions(title, loc.Town) {
			venueName = title + ", " + loc.Town
		}
		renderPage(w, cfg, tmpls.location, td, venueMetaDescription(seoStrs, seoLang, seoDateFormat, venueName, loc, events, pastEvents), "")
	}
}
