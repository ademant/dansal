package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Venue quick picks on the event form (#2038): one-tap chips for the venues an
// organisation actually uses, so a regular venue doesn't have to be searched
// for every time.

// venuePicksMax caps the chips shown above the venue picker.
const venuePicksMax = 6

// venuePicksWindow is how far back "recently used" looks.
const venuePicksWindow = 365 * 24 * time.Hour

// VenuePick is one quick-pick chip. BuildingID is what the form's venue
// select takes; RoomID is set (and then picked in the room field) when the
// chip stands for a room.
type VenuePick struct {
	BuildingID   int    `json:"building_id"`
	BuildingName string `json:"building_name"`
	Town         string `json:"town,omitempty"`
	RoomID       int    `json:"room_id,omitempty"`
	RoomName     string `json:"room_name,omitempty"`
	Label        string `json:"label"`
	Kind         string `json:"kind"` // "org": linked to the organisation; "recent": used by its events
}

// venuePicks orders an organisation's venues for the chips: first the
// locations linked to it (location_organizations; rooms labelled
// "Room — Building"), by name; then the venues of its events in the given
// list, most used first, without the ones already listed. At most max.
func venuePicks(locs []Location, events []Event, orgID, max int) []VenuePick {
	type entry struct {
		loc    Location
		parent *Location
	}
	byID := map[int]entry{}
	var add func(l Location, parent *Location)
	add = func(l Location, parent *Location) {
		if _, seen := byID[l.ID]; seen && parent == nil {
			return
		}
		byID[l.ID] = entry{l, parent}
		for _, c := range l.Children {
			p := l
			add(c, &p)
		}
	}
	for _, l := range locs {
		add(l, nil)
	}
	// A flat list may carry a room as its own top-level entry: attach its parent.
	for id, e := range byID {
		if e.parent == nil && e.loc.ParentID != nil {
			if p, ok := byID[*e.loc.ParentID]; ok {
				pl := p.loc
				byID[id] = entry{e.loc, &pl}
			}
		}
	}
	name := func(l Location) string {
		if l.ShortName != "" {
			return l.ShortName
		}
		return l.Location
	}
	pick := func(e entry, kind string) VenuePick {
		if e.parent != nil {
			return VenuePick{
				BuildingID: e.parent.ID, BuildingName: name(*e.parent), Town: e.parent.Town,
				RoomID: e.loc.ID, RoomName: e.loc.Location,
				Label: e.loc.Location + " — " + name(*e.parent), Kind: kind,
			}
		}
		return VenuePick{BuildingID: e.loc.ID, BuildingName: name(e.loc), Town: e.loc.Town, Label: name(e.loc), Kind: kind}
	}

	var out []VenuePick
	used := map[int]bool{}

	var linked []entry
	for _, e := range byID {
		if slices.Contains(e.loc.OrganizationIDs, orgID) {
			linked = append(linked, e)
		}
	}
	sort.Slice(linked, func(i, j int) bool {
		a, b := pick(linked[i], ""), pick(linked[j], "")
		if la, lb := strings.ToLower(a.Label), strings.ToLower(b.Label); la != lb {
			return la < lb
		}
		return linked[i].loc.ID < linked[j].loc.ID
	})
	for _, e := range linked {
		out = append(out, pick(e, "org"))
		used[e.loc.ID] = true
	}

	counts := map[int]int{}
	for _, ev := range events {
		if ev.OrganizationID == nil || *ev.OrganizationID != orgID || ev.LocationID == nil {
			continue
		}
		counts[*ev.LocationID]++
	}
	var recent []int
	for id := range counts {
		if _, known := byID[id]; known && !used[id] {
			recent = append(recent, id)
		}
	}
	sort.Slice(recent, func(i, j int) bool {
		if counts[recent[i]] != counts[recent[j]] {
			return counts[recent[i]] > counts[recent[j]]
		}
		return recent[i] < recent[j]
	})
	for _, id := range recent {
		out = append(out, pick(byID[id], "recent"))
	}
	if len(out) > max {
		out = out[:max]
	}
	return out
}

// adminVenuePicksHandler serves GET /admin/api/org/{id}/venue-picks for the
// event form's quick-pick chips. Built only from public data (locations and
// the organisation's published events of the last 12 months), but kept
// behind login like the rest of /admin/api.
func adminVenuePicksHandler(client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := requireLogin(w, r); !ok {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		orgID, ok := intPathValueOrJSON400(w, r, "id", "invalid organization id")
		if !ok {
			return
		}
		ctx := r.Context()
		var locs []Location
		var events []Event
		err := fetchParallel(
			func() error { var err error; locs, err = client.GetLocations(ctx); return err },
			func() error {
				params := url.Values{
					"organization_id": {strconv.Itoa(orgID)},
					"include_past":    {"true"},
					"end_time_after":  {strconv.FormatInt(time.Now().Add(-venuePicksWindow).Unix(), 10)},
					"limit":           {"1000"},
				}
				var err error
				events, err = client.GetEventsFiltered(ctx, params)
				return err
			},
		)
		if err != nil {
			writeJSONError(w, r, http.StatusBadGateway, "could not load venues")
			return
		}
		picks := venuePicks(locs, events, orgID, venuePicksMax)
		if picks == nil {
			picks = []VenuePick{}
		}
		w.Header().Set("Cache-Control", "private, max-age=60")
		json.NewEncoder(w).Encode(picks)
	}
}
