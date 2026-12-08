package main

import (
	"encoding/json"
	"fmt"
	"html/template"
	"net/url"
	"strconv"
	"strings"
)

// Location template functions — one slice of the merged tmplFuncMap, split
// out of frontend.go (#1031).

// locationOption is the flattened option entry shared by locationsJSON and
// timetableLocationOptionsJSON.
type locationOption struct {
	ID          int    `json:"id"`
	Label       string `json:"label"`
	Town        string `json:"town,omitempty"`
	OrgIDs      []int  `json:"orgIDs"`
	Country     string `json:"country,omitempty"`
	CountryCode string `json:"countryCode,omitempty"`
	Region      string `json:"region,omitempty"`
}

// flattenLocationOptions flattens top-level locations and their room children
// into one JS option list. Rooms are labelled "RoomName — BuildingName" to
// disambiguate when two buildings share a room name. Rooms inherit the
// parent's orgIDs for org-based filtering unless they carry their own.
// Country/region fields are also inherited by child rooms from their parent.
//
// Country/Region go through DisplayCountry/DisplayRegion (#1284) rather than
// the raw fields: this is the JSON search.html's Country→Region cascade
// filter builds its dropdown from (see the "locs" var in search.html), so
// normalizing here is what makes "Germany"/"Deutschland"/"de" collapse into
// one dropdown entry instead of three.
func flattenLocationOptions(locs []Location) []locationOption {
	items := make([]locationOption, 0, len(locs))
	for _, l := range locs {
		if l.ParentID != nil {
			continue // rooms appear as children of their building; skip here to avoid duplicates
		}
		label := l.Location
		if l.ShortName != "" {
			label = l.ShortName
		}
		bname := label
		if l.Town != "" {
			label += ", " + l.Town
		}
		orgIDs := l.OrganizationIDs
		if orgIDs == nil {
			orgIDs = []int{}
		}
		country, region := l.DisplayCountry(), l.DisplayRegion()
		items = append(items, locationOption{
			ID: l.ID, Label: label, Town: l.Town, OrgIDs: orgIDs,
			Country: country, CountryCode: l.CountryCode, Region: region,
		})
		for _, c := range l.Children {
			clabel := c.Location
			if c.ShortName != "" {
				clabel = c.ShortName
			}
			childOrgIDs := c.OrganizationIDs
			if len(childOrgIDs) == 0 {
				childOrgIDs = orgIDs
			}
			items = append(items, locationOption{
				ID: c.ID, Label: clabel + " — " + bname, Town: l.Town, OrgIDs: childOrgIDs,
				Country: country, CountryCode: l.CountryCode, Region: region,
			})
		}
	}
	return items
}

var tmplFuncsLocation = template.FuncMap{
	// roomName looks up which of a building's rooms (children) an event's
	// LocationID refers to, for the Room column on /admin/location/{id} (#883).
	"roomName": func(children []Location, id *int) string {
		if id == nil {
			return ""
		}
		for _, c := range children {
			if c.ID == *id {
				return c.Location
			}
		}
		return ""
	},
	// derefInt also covers what a separate "intVal" (*int -> string) used to
	// do (#1518): html/template stringifies an int the same way
	// strconv.Itoa did, so {{derefInt .X}} in text or an attribute value
	// renders identically — a dedicated string-returning variant added
	// nothing. Keep it int-typed for callers like `index $map (derefInt .X)`
	// that need an actual int, not a formatted one.
	"derefInt": func(p *int) int {
		if p == nil {
			return 0
		}
		return *p
	},
	// locName returns the short_name when set, otherwise the full location name.
	// Useful for compact displays where town/address are shown separately.
	"locName": func(l Location) string {
		if l.ShortName != "" {
			return l.ShortName
		}
		return l.Location
	},
	"floatVal": func(f *float64) string {
		if f == nil {
			return ""
		}
		return strconv.FormatFloat(*f, 'f', -1, 64)
	},
	// pct renders a 0-1 fraction (e.g. Location.PlanX/PlanY) as a percentage
	// number for use in a CSS "%" value — floatVal alone would render 0.6 as
	// "0.6%" instead of "60%" (#880).
	"pct": func(f *float64) string {
		if f == nil {
			return ""
		}
		return strconv.FormatFloat(*f*100, 'f', -1, 64)
	},
	"int64Val": func(n *int64) string {
		if n == nil {
			return ""
		}
		return strconv.FormatInt(*n, 10)
	},
	// unplacedRooms/placedRooms split a building's Children (#877) by whether
	// they've been dragged onto the building's site-plan image yet.
	"unplacedRooms": func(children []Location) []Location {
		var out []Location
		for _, c := range children {
			if c.PlanX == nil || c.PlanY == nil {
				out = append(out, c)
			}
		}
		return out
	},
	"placedRooms": func(children []Location) []Location {
		var out []Location
		for _, c := range children {
			if c.PlanX != nil && c.PlanY != nil {
				out = append(out, c)
			}
		}
		return out
	},
	// topLocationID resolves the top-level (building) location ID for an
	// event whose location may itself be a room (#687): a room is a child
	// Location with ParentID set, but venue pickers only ever offer the
	// top-level building, so callers select against this instead of
	// Event.LocationID directly.
	"topLocationID": func(e Event) int {
		if e.Location == nil {
			return 0
		}
		if e.Location.ParentID != nil {
			return *e.Location.ParentID
		}
		return e.Location.ID
	},
	"placeAmenityJSON": placeAmenityJSON,
	"navLinks":         navLinks,
	// #2030: add-to-calendar links.
	"googleCalendarURL":  googleCalendarURL,
	"outlookCalendarURL": outlookCalendarURL,
	// #2044: online and hybrid events.
	"onlineAttendance": onlineAttendance,
	"attendanceSchema": attendanceSchema,
	// locationSameAsJSON builds a JSON array of sameAs URLs for a Place node
	// from the location's external identifiers: OSM (osm_type + osm_id),
	// Wikidata, and MusicBrainz Place. Returns empty string when none are set
	// so the template can gate on it with {{with locationSameAsJSON .}}.
	"locationSameAsJSON": func(loc Location) template.JS {
		var urls []string
		if loc.OsmID != nil {
			osmKind := ""
			switch strings.ToUpper(loc.OsmType) {
			case "N":
				osmKind = "node"
			case "W":
				osmKind = "way"
			case "R":
				osmKind = "relation"
			}
			if osmKind != "" {
				urls = append(urls, fmt.Sprintf("https://www.openstreetmap.org/%s/%d", osmKind, *loc.OsmID))
			}
		}
		if loc.WikidataID != "" {
			urls = append(urls, "https://www.wikidata.org/wiki/"+loc.WikidataID)
		}
		if loc.MBPlaceID != "" {
			urls = append(urls, "https://musicbrainz.org/place/"+loc.MBPlaceID)
		}
		if len(urls) == 0 {
			return ""
		}
		b, _ := json.Marshal(urls)
		return template.JS(b)
	},
	// locationsJSON flattens top-level locations and their room children into
	// one JS array (see flattenLocationOptions).
	"locationsJSON": func(locs []Location) template.JS {
		b, _ := json.Marshal(flattenLocationOptions(locs))
		return template.JS(b)
	},
	// timetableLocationOptionsJSON flattens every top-level location plus all
	// of their rooms (children) into one searchable option list for the
	// timetable's per-row location autocomplete (#889) — unlike locationsJSON,
	// this isn't restricted to the event's own building.
	"timetableLocationOptionsJSON": func(locs []Location) template.JS {
		b, _ := json.Marshal(flattenLocationOptions(locs))
		return template.JS(b)
	},
	"locAttrs": func(loc *Location) map[string]bool {
		if loc == nil {
			return nil
		}
		return loc.Attributes
	},
	"mergeAttrs": func(loc, evt map[string]bool) map[string]bool {
		merged := make(map[string]bool, len(loc)+len(evt))
		for k, v := range loc {
			merged[k] = v
		}
		for k, v := range evt {
			merged[k] = v
		}
		return merged
	},
	"attrState": func(attrs map[string]bool, key string) string {
		v, ok := attrs[key]
		if !ok {
			return ""
		}
		if v {
			return "1"
		}
		return "0"
	},
}

// placeAmenityNames maps the location attribute keys (locAttrKeys) to the
// English names used for schema.org LocationFeatureSpecification (#2027).
var placeAmenityNames = map[string]string{
	"wheelchair":     "Wheelchair accessible",
	"hearing_loop":   "Hearing loop",
	"visual_support": "Visual support",
	"toilet":         "Toilets",
	"smoke_free":     "Smoke-free",
	"quiet_room":     "Quiet room",
	"bar":            "Bar",
	"kitchen":        "Kitchen",
}

// placeAmenityJSON builds the JSON-LD amenityFeature array for a Place: one
// LocationFeatureSpecification per attribute that is set (yes or no; unset
// means unknown and is left out), plus the free-text accessibility notes
// (building first, then the room's own). Returns "" when there is nothing,
// so templates can gate on {{with placeAmenityJSON .}}. json.Marshal escapes
// <, > and &, so the free text is safe inside the <script> element.
func placeAmenityJSON(loc Location) template.JS {
	type feature struct {
		Type  string `json:"@type"`
		Name  string `json:"name"`
		Value any    `json:"value"`
	}
	var out []feature
	for _, k := range locAttrKeys {
		v, set := loc.Attributes[k]
		if !set {
			continue
		}
		out = append(out, feature{"LocationFeatureSpecification", placeAmenityNames[k], v})
	}
	var notes []string
	for _, n := range []string{loc.ParentAccessibilityNote, loc.AccessibilityNote} {
		if n = strings.TrimSpace(n); n != "" {
			notes = append(notes, n)
		}
	}
	if len(notes) > 0 {
		out = append(out, feature{"LocationFeatureSpecification", "Accessibility notes", strings.Join(notes, "\n\n")})
	}
	if len(out) == 0 {
		return ""
	}
	b, _ := json.Marshal(out)
	return template.JS(b)
}

// NavLinks are the "Navigate with…" targets for one place (#2033). Plain
// links: nothing is loaded from Apple or Google until a visitor clicks.
type NavLinks struct {
	OSM, Apple, Google template.URL
	// Geo is the geo: URI for Android map apps (OsmAnd, Organic Maps, …).
	// iOS doesn't handle geo:, hence the other entries.
	Geo template.URL
}

// navLinks builds the navigation URLs for a place. Returns nil without
// coordinates so templates can gate on {{with navLinks …}}. The name labels
// the pin in the geo: and Apple Maps links; everything is escaped here, and
// the results are template.URL because html/template would otherwise reject
// the geo: scheme.
func navLinks(lat, lon *float64, name string) *NavLinks {
	if lat == nil || lon == nil {
		return nil
	}
	ll := strconv.FormatFloat(*lat, 'f', -1, 64) + "," + strconv.FormatFloat(*lon, 'f', -1, 64)
	geo := "geo:" + ll + "?q=" + ll
	if name = strings.TrimSpace(name); name != "" {
		geo += "(" + strings.ReplaceAll(url.QueryEscape(name), "+", "%20") + ")"
	}
	apple := url.Values{"ll": {ll}}
	if name != "" {
		apple.Set("q", name)
	}
	return &NavLinks{
		OSM:    template.URL("https://www.openstreetmap.org/directions?" + url.Values{"engine": {"fossgis_osrm_car"}, "to": {ll}}.Encode()),
		Apple:  template.URL("https://maps.apple.com/?" + apple.Encode()),
		Google: template.URL("https://www.google.com/maps/dir/?" + url.Values{"api": {"1"}, "destination": {ll}}.Encode()),
		Geo:    template.URL(geo),
	}
}
