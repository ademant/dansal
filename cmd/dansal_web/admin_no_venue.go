package main

import (
	"strings"

	"github.com/ademant/dansal/internal/venuehint"
)

// NoVenueInfo (#2003) explains an event without a location on the admin
// events list: what its page's JSON-LD carries instead (the #1936 city-level
// fallback, never a venue) and the venue an explicit "Ort:" field in its
// description names, if any — with the existing location that name or alias
// matches, the way the feed import would match it.
type NoVenueInfo struct {
	Fallback  *OrgFallbackPlace // nil: the page has no location at all
	Hint      string
	HintMatch *Location
}

// noVenueInfo builds NoVenueInfo for every event in events that has no
// location. orgs and locs are the lists the page already loaded.
func noVenueInfo(events []Event, orgs []Organization, locs []Location) map[int]NoVenueInfo {
	out := map[int]NoVenueInfo{}
	orgByID := make(map[int]*Organization, len(orgs))
	for i := range orgs {
		orgByID[orgs[i].ID] = &orgs[i]
	}
	places := func() ([]Location, error) { return locs, nil }
	for _, e := range events {
		if e.Location != nil || (e.LocationID != nil && *e.LocationID != 0) || onlineOnly(e) {
			continue // #2044: an online-only event has no venue by design
		}
		var org *Organization
		if e.OrganizationID != nil {
			org = orgByID[*e.OrganizationID]
		}
		info := NoVenueInfo{Fallback: orgFallbackPlace(e, org, places), Hint: venuehint.FromDescription(e.Description)}
		if info.Hint != "" {
			info.HintMatch = locationByNameOrAlias(locs, info.Hint)
		}
		out[e.ID] = info
	}
	return out
}

// locationByNameOrAlias returns the location whose name or one of whose
// aliases equals name, like ensureLocation's exact-name and alias tiers.
func locationByNameOrAlias(locs []Location, name string) *Location {
	name = strings.TrimSpace(name)
	for i := range locs {
		if locs[i].Location == name {
			return &locs[i]
		}
	}
	for i := range locs {
		for _, a := range locs[i].Aliases {
			if a == name {
				return &locs[i]
			}
		}
	}
	return nil
}
