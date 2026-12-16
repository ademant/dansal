package main

// JSON-LD event-page import (#1376): accept a schema.org/Event page URL
// (submitted through the public feed-suggestion form, where a human already
// does the discovery a generic crawler would otherwise need) rather than a
// classic iCal/JSON feed.
//
// dansal already *emits* schema.org/Event JSON-LD (openactive.go, and the
// ld+json blocks in the web templates), so a dansal event page is valid
// input here with no special casing.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/ademant/dansal/internal/logging"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"
)

// errNoMachineReadableEvents distinguishes "the page has no schema.org Event
// node at all" from "events were found but none survived filtering" (an
// empty-but-successful parse) — the suggest handlers surface it as a
// specific, translated error instead of the generic "no events found" one.
var errNoMachineReadableEvents = fmt.Errorf("no machine-readable events")

// jsonldEventTypes are schema.org's Event subclasses
// (https://schema.org/Event) — a page describing a concert or a festival
// should be accepted exactly like a bare Event.
var jsonldEventTypes = map[string]bool{
	"Event": true, "MusicEvent": true, "Festival": true, "SocialEvent": true,
	"BusinessEvent": true, "ExhibitionEvent": true, "ScreeningEvent": true,
	"EducationEvent": true, "PublicationEvent": true, "SaleEvent": true,
}

// extractJSONLDBlocks walks the HTML document with golang.org/x/net/html
// (already an indirect module dependency) and returns the text content of
// every <script type="application/ld+json"> element, in document order.
// Deliberately not a regex: nested quotes, escaped entities and CDATA inside
// ld+json are exactly what tecStripHTML's regex approach gets wrong.
func extractJSONLDBlocks(body []byte) []string {
	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return nil
	}
	var blocks []string
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "script" {
			for _, a := range n.Attr {
				if a.Key == "type" && strings.EqualFold(strings.TrimSpace(a.Val), "application/ld+json") {
					if n.FirstChild != nil && n.FirstChild.Type == html.TextNode {
						blocks = append(blocks, n.FirstChild.Data)
					}
					break
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return blocks
}

// jsonldEventNodes walks a decoded JSON-LD document for Event nodes (and its
// accepted subclasses), descending through the two wrapper shapes real event
// pages use: @graph (a flat list of nodes sharing one @context) and
// ItemList.itemListElement (a listing page, each entry usually a ListItem
// wrapping the real node in "item"). An Event node is a leaf — its own
// nested structure (offers, location, ...) is read by the caller, not walked
// for further Event nodes.
func jsonldEventNodes(doc any) []map[string]any {
	var out []map[string]any
	var walk func(any)
	walk = func(v any) {
		switch t := v.(type) {
		case []any:
			for _, e := range t {
				walk(e)
			}
		case map[string]any:
			if isJSONLDEventType(t["@type"]) {
				out = append(out, t)
				return
			}
			if graph, ok := t["@graph"]; ok {
				walk(graph)
			}
			if items, ok := t["itemListElement"]; ok {
				walk(items)
			}
			if item, ok := t["item"]; ok {
				walk(item)
			}
		}
	}
	walk(doc)
	return out
}

// jsonldIndexByID collects every node carrying an "@id" anywhere in the
// document, keyed by that id. Real event pages commonly factor a shared
// Place out of @graph and reference it from each Event as a bare
// {"@id": "..."} instead of repeating it — confirmed against dansal's own
// emitted output, which does exactly this — so an Event's location (or any
// other field) may be a reference rather than an inline object.
func jsonldIndexByID(doc any) map[string]map[string]any {
	index := make(map[string]map[string]any)
	var walk func(any)
	walk = func(v any) {
		switch t := v.(type) {
		case []any:
			for _, e := range t {
				walk(e)
			}
		case map[string]any:
			if id, ok := t["@id"].(string); ok {
				index[id] = t
			}
			if graph, ok := t["@graph"]; ok {
				walk(graph)
			}
			if items, ok := t["itemListElement"]; ok {
				walk(items)
			}
			if item, ok := t["item"]; ok {
				walk(item)
			}
		}
	}
	walk(doc)
	return index
}

// resolveJSONLDRef follows a bare {"@id": "..."} reference into index when v
// carries no other usable field itself (a node that inlines real data
// alongside its own @id is used as-is, not replaced).
func resolveJSONLDRef(v any, index map[string]map[string]any) any {
	m, ok := v.(map[string]any)
	if !ok || len(index) == 0 {
		return v
	}
	id, ok := m["@id"].(string)
	if !ok {
		return v
	}
	for k := range m {
		if k != "@id" && k != "@type" {
			return v // inlines real data alongside @id: not a bare reference
		}
	}
	if resolved, ok := index[id]; ok {
		return resolved
	}
	return v
}

func isJSONLDEventType(t any) bool {
	switch v := t.(type) {
	case string:
		return jsonldEventTypes[v]
	case []any:
		for _, e := range v {
			if s, ok := e.(string); ok && jsonldEventTypes[s] {
				return true
			}
		}
	}
	return false
}

// jsonldString reads a string field that is sometimes a plain string and
// sometimes an expanded {"@value": "..."} form.
func jsonldString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case map[string]any:
		if s, ok := t["@value"].(string); ok {
			return s
		}
	}
	return ""
}

// jsonldFloat reads a float from a JSON number or a numeric string —
// GeoCoordinates latitude/longitude are sometimes serialized as strings.
func jsonldFloat(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		return f, err == nil
	}
	return 0, false
}

// jsonldLocation maps a schema.org Place (or, rarely, a bare string) to an
// EventLocationRequest: name, PostalAddress fields, and GeoCoordinates.
// index resolves a bare {"@id": "..."} reference (see resolveJSONLDRef).
func jsonldLocation(v any, index map[string]map[string]any) EventLocationRequest {
	v = resolveJSONLDRef(v, index)
	var loc EventLocationRequest
	switch t := v.(type) {
	case string:
		loc.Location = t
	case map[string]any:
		loc.Location = jsonldString(t["name"])
		switch a := resolveJSONLDRef(t["address"], index).(type) {
		case string:
			if loc.Location == "" {
				loc.Location = a
			} else {
				loc.Address = a
			}
		case map[string]any:
			loc.Address = jsonldString(a["streetAddress"])
			loc.Town = jsonldString(a["addressLocality"])
			loc.Zipcode = jsonldString(a["postalCode"])
			loc.Country = jsonldString(a["addressCountry"])
			loc.Region = jsonldString(a["addressRegion"])
			if loc.Location == "" {
				// No venue name at all: the locality is still a better
				// location signal than leaving this event unresolvable.
				loc.Location = loc.Town
			}
		}
		if geo, ok := resolveJSONLDRef(t["geo"], index).(map[string]any); ok {
			if lat, ok := jsonldFloat(geo["latitude"]); ok {
				loc.Latitude = &lat
			}
			if lon, ok := jsonldFloat(geo["longitude"]); ok {
				loc.Longitude = &lon
			}
		}
	}
	return loc
}

// jsonldAttendance reads an Event node's online information (#2044):
// eventAttendanceMode and a VirtualLocation (alone, or next to a Place in a
// location array). It returns the mode ("" when the node says nothing),
// the https link, and the physical location left for jsonldLocation.
func jsonldAttendance(node map[string]any, index map[string]map[string]any) (mode, onlineURL string, place any) {
	isVirtual := func(v any) (string, bool) {
		m, ok := resolveJSONLDRef(v, index).(map[string]any)
		if !ok {
			return "", false
		}
		var types []string
		switch t := m["@type"].(type) {
		case string:
			types = []string{t}
		case []any:
			for _, x := range t {
				types = append(types, jsonldString(x))
			}
		}
		for _, t := range types {
			if strings.TrimPrefix(t, "schema:") == "VirtualLocation" {
				return jsonldString(m["url"]), true
			}
		}
		return "", false
	}
	place = node["location"]
	var virtualURL string
	virtual := false
	switch l := node["location"].(type) {
	case []any:
		place = nil
		for _, item := range l {
			if u, ok := isVirtual(item); ok {
				virtual = true
				if virtualURL == "" {
					virtualURL = u
				}
			} else if place == nil {
				place = item
			}
		}
	default:
		if u, ok := isVirtual(l); ok {
			virtual, virtualURL, place = true, u, nil
		}
	}
	if u, err := url.Parse(strings.TrimSpace(virtualURL)); err == nil && u.Scheme == "https" && u.Host != "" {
		onlineURL = strings.TrimSpace(virtualURL)
	}
	am := jsonldString(node["eventAttendanceMode"])
	switch {
	case strings.Contains(am, "MixedEventAttendanceMode"):
		mode = "mixed"
	case strings.Contains(am, "OnlineEventAttendanceMode"):
		mode = "online"
	case strings.Contains(am, "OfflineEventAttendanceMode"):
		mode = "offline"
	case virtual && place != nil:
		mode = "mixed"
	case virtual:
		mode = "online"
	}
	if mode == "offline" {
		onlineURL = ""
	}
	return mode, onlineURL, place
}

// jsonldPricing maps a schema.org Offer (or the first of an array of Offers)
// to a Pricing. Best-effort: a page with a complex multi-tier offers list
// just doesn't get pricing populated rather than guessing which tier to use.
func jsonldPricing(v any) *Pricing {
	var offer map[string]any
	switch t := v.(type) {
	case map[string]any:
		offer = t
	case []any:
		if len(t) == 0 {
			return nil
		}
		m, ok := t[0].(map[string]any)
		if !ok {
			return nil
		}
		offer = m
	default:
		return nil
	}
	var amount float64
	switch p := offer["price"].(type) {
	case float64:
		amount = p
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
		if err != nil {
			return nil
		}
		amount = f
	default:
		return nil
	}
	if amount == 0 {
		return &Pricing{Type: "free"}
	}
	return &Pricing{Type: "single", Amount: amount, Currency: jsonldString(offer["priceCurrency"])}
}

// jsonldParseTime parses a schema.org Date or DateTime value. dateOnly is
// true when the value carried no time component at all (a bare Date, e.g.
// "2026-10-03") — the caller must flag the resulting request rather than
// silently guessing midnight (#1376). A DateTime with an explicit offset or
// "Z" keeps its unambiguous absolute instant; one with neither (legal per
// schema.org, which has no TZID-equivalent) is anchored in the instance zone,
// the same treatment floating iCal DTSTART values get (#1391).
func jsonldParseTime(s string) (t time.Time, dateOnly bool, ok bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false, false
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05Z0700"} {
		if pt, err := time.Parse(layout, s); err == nil {
			return pt, false, true
		}
	}
	if pt, err := time.ParseInLocation("2006-01-02T15:04:05", s, instanceLoc()); err == nil {
		return pt, false, true
	}
	if d, err := time.ParseInLocation("2006-01-02", s, instanceLoc()); err == nil {
		return d, true, true
	}
	return time.Time{}, false, false
}

// jsonldFallbackSpan is used when an event has neither endDate nor duration —
// the same 2h default the RSS importer falls back to (rssEventDates).
const jsonldFallbackSpan = 2 * time.Hour

// parseJSONLDBody extracts EventCreateRequests from an HTML page's
// schema.org/JSON-LD Event markup. rep tracks date-only startDate/endDate
// fallbacks the same way the iCal path tracks TZID fallbacks, so a degraded
// parse is visible in the admin run summary instead of importing silently.
func parseJSONLDBody(body []byte, src FetchSource, rep *icalParseReport) ([]EventCreateRequest, error) {
	// index is per-block: a {"@id": ...} reference only ever points within
	// the same <script> block's own @graph, never across blocks.
	type found struct {
		node  map[string]any
		index map[string]map[string]any
	}
	var nodes []found
	for _, block := range extractJSONLDBlocks(body) {
		var doc any
		if err := json.Unmarshal([]byte(block), &doc); err != nil {
			continue // one malformed <script> block must not sink the whole page
		}
		index := jsonldIndexByID(doc)
		for _, n := range jsonldEventNodes(doc) {
			nodes = append(nodes, found{node: n, index: index})
		}
	}
	if len(nodes) == 0 {
		return nil, errNoMachineReadableEvents
	}

	now := time.Now().UTC()
	var reqs []EventCreateRequest
	for i, f := range nodes {
		node, index := f.node, f.index
		title := jsonldString(node["name"])
		if title == "" {
			continue
		}
		label := fmt.Sprintf("%s#%d", src.URL, i)

		startT, startDateOnly, ok := jsonldParseTime(jsonldString(node["startDate"]))
		if !ok {
			rep.unparsed(label, fmt.Errorf("missing or unparseable startDate"))
			continue
		}

		var endT time.Time
		endDateOnly := false
		if endStr := jsonldString(node["endDate"]); endStr != "" {
			if et, eDateOnly, ok := jsonldParseTime(endStr); ok {
				endT, endDateOnly = et, eDateOnly
			}
		}
		if endT.IsZero() {
			if durStr := jsonldString(node["duration"]); durStr != "" {
				if et, ok := jsonldDurationEnd(startT, durStr); ok {
					endT = et
				}
			}
		}
		if endT.IsZero() {
			endT = startT.Add(jsonldFallbackSpan)
		}
		if endT.Before(now) {
			continue
		}

		usedFallback := startDateOnly || endDateOnly
		if usedFallback {
			rep.fallback(label, "")
		}

		attendanceMode, onlineURL, place := jsonldAttendance(node, index)
		reqs = append(reqs, EventCreateRequest{
			Source:           src.URL,
			FetchSourceID:    src.ID,
			TimezoneFallback: usedFallback,
			EventWriteRequest: EventWriteRequest{
				Title:          title,
				Description:    jsonldString(node["description"]),
				StartTime:      startT.In(instanceLoc()).Format(time.RFC3339),
				EndTime:        endT.In(instanceLoc()).Format(time.RFC3339),
				URL:            jsonldString(node["url"]),
				OrganizationID: src.OrganizationID,
				Dances:         src.DanceIDs,
				Location:       jsonldLocation(place, index),
				Pricing:        jsonldPricing(node["offers"]),
				AttendanceMode: attendanceMode,
				OnlineURL:      onlineURL,
			},
		})
	}
	return reqs, nil
}

// markFetchSourceImportedOnce flags src as done: a jsonld source is a
// one-shot import of a single event page, not a subscription, so
// adminFetchAll's periodic refresh loop skips it after this — see
// FetchSource.ImportedOnce.
func markFetchSourceImportedOnce(id int) {
	if _, err := db.Exec("UPDATE fetch_sources SET imported_once=1 WHERE id=?", id); err != nil {
		logging.Errorf("jsonld: mark source %d imported_once: %v", id, err)
	}
}

// importFromJSONLDSource fetches a jsonld source's page and imports its
// event(s), reusing importParsedFeed's shared fetch/import-transaction
// skeleton (the same one RSS and gancio use) since a JSON-LD event page
// needs none of the iCal path's per-VEVENT enrichment (organizer-based org
// resolution, ATTACH image download).
func importFromJSONLDSource(ctx context.Context, src FetchSource) ([]Event, ImportCounts, error) {
	rep := &icalParseReport{Kind: "JSON-LD"}
	events, counts, err := importParsedFeed(ctx, src, func(body []byte) ([]EventCreateRequest, error) {
		return parseJSONLDBody(body, src, rep)
	})
	rep.fold(&counts)
	if err == nil {
		markFetchSourceImportedOnce(src.ID)
	}
	return events, counts, err
}

// jsonldDurationEnd adds a schema.org duration to start. schema.org durations
// are ISO 8601, not RFC 5545 DURATION (#2195): they also have years and
// months — "P1M" is one month, where an iCal parser would read a minute or
// reject it — and may carry a decimal fraction on a clock unit ("PT1.5H").
// Calendar units (Y, M, W, D) go through AddDate in start's zone, so a day
// keeps the wall clock across a DST switch; the clock part is added after.
// ok is false for anything that is not a well-formed duration.
func jsonldDurationEnd(start time.Time, s string) (time.Time, bool) {
	s = strings.ToUpper(strings.TrimSpace(s))
	sign := 1
	switch {
	case strings.HasPrefix(s, "-"):
		sign, s = -1, s[1:]
	case strings.HasPrefix(s, "+"):
		s = s[1:]
	}
	if !strings.HasPrefix(s, "P") || len(s) == 1 {
		return time.Time{}, false
	}
	s = s[1:]

	var years, months, days int
	var clock time.Duration
	units, last := "YMWD", -1 // allowed units in order; T switches to "HMS"
	inTime := false
	for len(s) > 0 {
		if s[0] == 'T' {
			if inTime || len(s) == 1 {
				return time.Time{}, false
			}
			inTime, units, last = true, "HMS", -1
			s = s[1:]
			continue
		}
		i := 0
		for i < len(s) && (s[i] >= '0' && s[i] <= '9' || s[i] == '.' || s[i] == ',') {
			i++
		}
		if i == 0 || i >= len(s) {
			return time.Time{}, false
		}
		num := strings.Replace(s[:i], ",", ".", 1)
		pos := strings.IndexByte(units, s[i])
		if pos <= last {
			return time.Time{}, false // unknown, repeated or out-of-order unit
		}
		last = pos
		s = s[i+1:]
		if !inTime {
			n, err := strconv.Atoi(num) // no fractions on calendar units
			if err != nil {
				return time.Time{}, false
			}
			switch units[pos] {
			case 'Y':
				years = n
			case 'M':
				months = n
			case 'W':
				days += 7 * n
			case 'D':
				days += n
			}
			continue
		}
		f, err := strconv.ParseFloat(num, 64)
		if err != nil {
			return time.Time{}, false
		}
		unit := map[byte]time.Duration{'H': time.Hour, 'M': time.Minute, 'S': time.Second}[units[pos]]
		clock += time.Duration(f * float64(unit))
	}
	return start.AddDate(sign*years, sign*months, sign*days).Add(time.Duration(sign) * clock), true
}
