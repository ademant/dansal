package main

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	ics "github.com/arran4/golang-ical"

	"github.com/ademant/dansal/internal/venuehint"
)

// parseICalGeo splits a GEO property value ("lat;lon") into its components.
func parseICalGeo(s string) (lat, lon *float64) {
	if before, after, ok := strings.Cut(s, ";"); ok {
		if f, err := strconv.ParseFloat(strings.TrimSpace(before), 64); err == nil {
			v := f
			lat = &v
		}
		if f, err := strconv.ParseFloat(strings.TrimSpace(after), 64); err == nil {
			v := f
			lon = &v
		}
	}
	return
}

// parseGeoURI parses a "geo:lat,lon" URI into its components.
func parseGeoURI(s string) (lat, lon *float64) {
	s = strings.TrimPrefix(strings.ToLower(s), "geo:")
	if i := strings.IndexByte(s, ','); i >= 0 {
		if f, err := strconv.ParseFloat(strings.TrimSpace(s[:i]), 64); err == nil {
			v := f
			lat = &v
		}
		if f, err := strconv.ParseFloat(strings.TrimSpace(s[i+1:]), 64); err == nil {
			v := f
			lon = &v
		}
	}
	return
}

// icalUnescapeText unescapes iCal text-value escaping: \, \; \\ \n \N.
//
// golang-ical already unescapes property values on parse, so this is only for
// text it hands over still escaped: parameter values (X-APPLE-STRUCTURED-
// LOCATION's X-TITLE/X-ADDRESS), text lists (CATEGORIES) and jCal's own
// content-line transcoding. Running it on a property value unescapes twice
// (`C:\\new` became "C:" + newline + "ew", #2193).
func icalUnescapeText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			switch s[i] {
			case ',':
				b.WriteByte(',')
			case ';':
				b.WriteByte(';')
			case '\\':
				b.WriteByte('\\')
			case 'n', 'N':
				b.WriteByte('\n')
			default:
				b.WriteByte('\\')
				b.WriteByte(s[i])
			}
		} else {
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// fillAddressFromApple parses Apple's X-ADDRESS string (already unescaped)
// into the structured fields of loc. Parts are separated by ", " or by line
// breaks (Apple writes "Street\\n10719 Berlin\\nGermany", #2193). Typical
// shapes: "street, city[, state, zip, country]" and "street\nzip city\ncountry".
func fillAddressFromApple(addr string, loc *EventLocationRequest) {
	if addr == "" {
		return
	}
	var parts []string
	for line := range strings.Lines(addr) {
		for p := range strings.SplitSeq(line, ", ") {
			if p = strings.TrimSpace(p); p != "" {
				parts = append(parts, p)
			}
		}
	}
	n := len(parts)
	if n >= 1 {
		loc.Address = parts[0]
	}
	if n >= 2 {
		loc.Town = parts[1]
		// European "10719 Berlin": the postcode leads the town.
		if zip, town, ok := strings.Cut(parts[1], " "); ok && looksLikeZipCode(zip) {
			loc.Zipcode, loc.Town = zip, strings.TrimSpace(town)
		}
	}
	// Scan remaining parts for zip code; treat the last non-zip part as country.
	for i := 2; i < n; i++ {
		if looksLikeZipCode(parts[i]) {
			loc.Zipcode = parts[i]
		}
	}
	if n >= 3 && !looksLikeZipCode(parts[n-1]) {
		loc.Country = parts[n-1]
	}
}

// xprop returns the value of an arbitrary X-* iCal property, or "" when absent.
func xprop(vevent *ics.VEvent, name string) string {
	if v := vevent.GetProperty(ics.ComponentProperty(name)); v != nil {
		return v.Value
	}
	return ""
}

// parseICalLocation builds an EventLocationRequest from a VEVENT, trying
// X-APPLE-STRUCTURED-LOCATION first, then IONAS/TVM X-STREET-ADDRESS /
// X-POSTAL-CODE / X-LOCALITY extensions, then falling back to the plain
// LOCATION string and an optional GEO property.
func parseICalLocation(vevent *ics.VEvent) EventLocationRequest {
	name := func() string { // helper: plain LOCATION value
		if v := vevent.GetProperty(ics.ComponentPropertyLocation); v != nil {
			return v.Value
		}
		return ""
	}()
	lat, lon := parseICalGeo(func() string {
		if v := vevent.GetProperty(ics.ComponentPropertyGeo); v != nil {
			return v.Value
		}
		return ""
	}())

	if apple := parseAppleStructuredLocation(vevent); apple != nil {
		if apple.Location == "" {
			apple.Location = name
		}
		if apple.Latitude == nil {
			apple.Latitude, apple.Longitude = lat, lon
		}
		return *apple
	}

	loc := EventLocationRequest{Location: name, Latitude: lat, Longitude: lon}
	if street := xprop(vevent, "X-STREET-ADDRESS"); street != "" {
		loc.Address = street
	}
	if zip := xprop(vevent, "X-POSTAL-CODE"); zip != "" {
		loc.Zipcode = zip
	}
	if locality := xprop(vevent, "X-LOCALITY"); locality != "" {
		loc.Town = locality
	}
	// #2003: no location at all (e.g. folkstanz.in-berlin.de) — use an
	// explicit "Ort: …" field in DESCRIPTION, match-only (see matchOnly).
	if loc.Location == "" && loc.Address == "" && loc.Town == "" && loc.Latitude == nil {
		if v := vevent.GetProperty(ics.ComponentPropertyDescription); v != nil {
			if venue := venuehint.FromDescription(v.Value); venue != "" {
				loc.Location, loc.matchOnly = venue, true
			}
		}
	}
	return loc
}

// parseICalOnline reads a VEVENT's online information (#2044): the link from
// CONFERENCE (RFC 7986), X-GOOGLE-CONFERENCE, or a LOCATION that is only a
// URL; a LOCATION of just "online" marks an online event without a link.
// A URL-only or "online" LOCATION is cleared from loc so it never becomes a
// venue. mode is "online" when no physical place remains, "mixed" when one
// does, "" when the event shows no online sign.
func parseICalOnline(vevent *ics.VEvent, loc *EventLocationRequest) (mode, onlineURL string) {
	httpsURL := func(v string) string {
		v = strings.TrimSpace(v)
		if u, err := url.Parse(v); err == nil && u.Scheme == "https" && u.Host != "" && !strings.ContainsAny(v, " \t\n") {
			return v
		}
		return ""
	}
	for _, p := range vevent.Properties {
		if p.IANAToken == "CONFERENCE" {
			if onlineURL = httpsURL(p.Value); onlineURL != "" {
				break
			}
		}
	}
	if onlineURL == "" {
		onlineURL = httpsURL(xprop(vevent, "X-GOOGLE-CONFERENCE"))
	}
	online := onlineURL != ""
	if u := httpsURL(loc.Location); u != "" {
		if onlineURL == "" {
			onlineURL = u
		}
		loc.Location, online = "", true
	} else if strings.EqualFold(strings.TrimSpace(loc.Location), "online") {
		loc.Location, online = "", true
	}
	if !online {
		return "", ""
	}
	if loc.Location != "" || loc.Address != "" || loc.Town != "" || loc.Latitude != nil {
		return "mixed", onlineURL
	}
	return "online", onlineURL
}

// parseAppleStructuredLocation extracts location data from the non-standard
// X-APPLE-STRUCTURED-LOCATION property.  Returns nil when the property is absent.
func parseAppleStructuredLocation(vevent *ics.VEvent) *EventLocationRequest {
	prop := vevent.GetProperty(ics.ComponentProperty("X-APPLE-STRUCTURED-LOCATION"))
	if prop == nil {
		return nil
	}
	loc := &EventLocationRequest{}
	if v := prop.ICalParameters["X-TITLE"]; len(v) > 0 {
		loc.Location = icalUnescapeText(v[0])
	}
	if v := prop.ICalParameters["X-ADDRESS"]; len(v) > 0 {
		fillAddressFromApple(icalUnescapeText(v[0]), loc)
	}
	if lat, lon := parseGeoURI(prop.Value); lat != nil {
		loc.Latitude = lat
		loc.Longitude = lon
	}
	if loc.Location == "" && loc.Address == "" {
		return nil
	}
	return loc
}

// parseICalCategories extracts all CATEGORIES values from a vevent,
// splitting comma-separated entries and deduplicating.
//
// golang-ical v0.4.0+ hands text lists over still escaped (#2123). We
// unescape first and then split on every comma, escaped or not: producers
// that escape the separators themselves (dansal before #2123, built with
// golang-ical v0.3.8, wrote "bal-folk\,festival") would otherwise arrive as
// one category. A category containing a real comma is split too, which is
// harmless for tag matching.
func parseICalCategories(event *ics.VEvent) []string {
	seen := make(map[string]bool)
	var tags []string
	for _, prop := range event.GetProperties(ics.ComponentPropertyCategories) {
		for cat := range strings.SplitSeq(icalUnescapeText(prop.Value), ",") {
			cat = strings.TrimSpace(cat)
			if cat != "" && !seen[cat] {
				seen[cat] = true
				tags = append(tags, cat)
			}
		}
	}
	return tags
}

// eventCategoriesMatchFilter reports whether an event's feed-provided
// categories satisfy a fetch source's CategoryFilter (#1187). An empty
// filter always matches (default: import everything). Matching is
// case-insensitive since feeds are inconsistent about capitalization.
func eventCategoriesMatchFilter(eventCategories, filter []string) bool {
	if len(filter) == 0 {
		return true
	}
	want := make(map[string]bool, len(filter))
	for _, f := range filter {
		want[strings.ToLower(strings.TrimSpace(f))] = true
	}
	for _, c := range eventCategories {
		if want[strings.ToLower(strings.TrimSpace(c))] {
			return true
		}
	}
	return false
}

// parseICalToRequests converts a parsed iCal calendar to EventCreateRequests
// without touching the database. Used by the preview endpoint.
func parseICalToRequests(cal *ics.Calendar, zones *icalZones, src FetchSource, rep *icalParseReport) []EventCreateRequest {
	var reqs []EventCreateRequest
	now := time.Now().UTC()

	for _, vevent := range cal.Events() {
		d, ok := deriveICalEvent(vevent, zones, src, rep)
		if !ok {
			continue
		}
		for _, occ := range d.occs {
			if occ[1].Before(now) {
				continue
			}
			uid := d.baseUID
			if len(d.occs) > 1 && !occ[0].Equal(d.startT) {
				uid = fmt.Sprintf("%s_%d", d.baseUID, occ[0].UTC().Unix())
			}

			reqs = append(reqs, EventCreateRequest{
				UID:                uid,
				Source:             src.URL,
				SourceLastModified: d.sourceLastModified,
				ICalSequence:       d.icalSequence,
				FetchSourceID:      src.ID,
				// A preview-only per-event display flag (events.go); the
				// import path (parseICalBody) deliberately never sets this —
				// it aggregates fallbacks via icalParseReport/ImportCounts
				// instead, see deriveICalEvent's usedFallback.
				TimezoneFallback: d.usedFallback,
				EventWriteRequest: EventWriteRequest{
					Title:          d.title,
					Description:    d.description,
					StartTime:      occ[0].In(instanceLoc()).Format(time.RFC3339),
					EndTime:        occ[1].In(instanceLoc()).Format(time.RFC3339),
					IsCancelled:    d.isCancelled,
					Tags:           d.tags,
					URL:            d.url,
					OrganizationID: src.OrganizationID,
					Dances:         src.DanceIDs,
					Location:       d.loc,
					AttendanceMode: d.attendanceMode,
					OnlineURL:      d.onlineURL,
				},
			})
		}
	}
	return reqs
}

// icalEventDerived is everything deriveICalEvent works out from one VEVENT,
// shared by parseICalToRequests (preview) and parseICalBody (import) so
// neither hand-copies the sequence (#1403).
type icalEventDerived struct {
	title              string
	description        string
	tags               []string
	baseUID            string
	sourceLastModified int64
	icalSequence       int
	url                string
	loc                EventLocationRequest
	attendanceMode     string // #2044, see parseICalOnline
	onlineURL          string
	isCancelled        bool
	// usedFallback (#1392) is true when startT's TZID was resolved from the
	// feed's own VTIMEZONE (icalZones.mapTZID). Only
	// parseICalToRequests puts this on its EventCreateRequest — see the
	// comment at that call site.
	usedFallback bool
	occs         [][2]time.Time
	// startT is the un-expanded base occurrence's start, needed by both
	// callers' "is this a recurrence past the base?" UID check.
	startT time.Time
}

// deriveICalEvent computes an icalEventDerived from one VEVENT: the TZID
// fallback (#1392), end-time/duration fallback,
// title/category-filter/tag resolution, and RRULE expansion. ok is false
// when the event should be skipped entirely (unparseable, untitled, or
// filtered by src.CategoryFilter) — the caller's zero-value icalEventDerived
// is otherwise unused.
func deriveICalEvent(vevent *ics.VEvent, zones *icalZones, src FetchSource, rep *icalParseReport) (icalEventDerived, bool) {
	prop := func(p ics.ComponentProperty) string {
		if v := vevent.GetProperty(p); v != nil {
			return v.Value
		}
		return ""
	}
	evUID := prop(ics.ComponentPropertyUniqueId)

	// A TZID neither Go nor the Windows-name table knows used to drop the
	// event silently (#1392). parseICalendar's mapper recovers it from the
	// feed's own VTIMEZONE; count that instead of hiding it.
	hits := zones.hits
	startT, err := vevent.GetStartAt()
	if err != nil {
		rep.unparsed(evUID, err)
		return icalEventDerived{}, false
	}
	usedFallback := zones.hits > hits
	if usedFallback {
		rep.fallback(evUID, zones.lastTZID)
	}
	endT := icalEventEnd(vevent, startT)
	title := prop(ics.ComponentPropertySummary)
	if title == "" {
		return icalEventDerived{}, false
	}

	eventCategories := parseICalCategories(vevent)
	if !eventCategoriesMatchFilter(eventCategories, src.CategoryFilter) {
		if rep != nil {
			rep.Filtered = append(rep.Filtered, prop(ics.ComponentPropertyUniqueId))
		}
		return icalEventDerived{}, false
	}
	tags := mergeTags(eventCategories, src.Tags)
	baseUID := prop(ics.ComponentPropertyUniqueId)
	sourceLastModified := icalLastModified(vevent)
	icalSequence := icalSequence(vevent)

	// Expand RRULE if present; fall back to the single base occurrence.
	occs, _ := expandRRuleOccurrences(vevent, startT, endT)
	if occs == nil {
		occs = [][2]time.Time{{startT, endT}}
	}

	loc := parseICalLocation(vevent)
	attendanceMode, onlineURL := parseICalOnline(vevent, &loc)
	return icalEventDerived{
		title:              title,
		description:        prop(ics.ComponentPropertyDescription),
		tags:               tags,
		baseUID:            baseUID,
		sourceLastModified: sourceLastModified,
		icalSequence:       icalSequence,
		url:                attachURL(vevent),
		loc:                loc,
		attendanceMode:     attendanceMode,
		onlineURL:          onlineURL,
		isCancelled:        prop(ics.ComponentPropertyStatus) == "CANCELLED",
		usedFallback:       usedFallback,
		occs:               occs,
		startT:             startT,
	}, true
}

// icalImportEntry pairs an iCal event request with its source vevent so the
// importer can attach images after a successful insert.
type icalImportEntry struct {
	req    EventCreateRequest
	vevent *ics.VEvent
}

// vcalendarBegin/vcalendarEnd delimit an embedded VCALENDAR block; see
// extractVCalendarBody.
var vcalendarBegin = []byte("BEGIN:VCALENDAR")

var vcalendarEnd = []byte("END:VCALENDAR")

// extractVCalendarBody returns body unchanged when it already starts with
// BEGIN:VCALENDAR (the common case). Otherwise it looks for a VCALENDAR
// block embedded in a larger wrapper — some CMS plugins render an .ics
// export inside their own HTML page instead of serving it standalone (#1387)
// — and returns just that slice. ics.ParseCalendar requires BEGIN:VCALENDAR
// at the very start, so without this a perfectly valid feed fails to parse
// for a reason that has nothing to do with the calendar data itself. When no
// BEGIN/END pair is found, body is returned unchanged so the original parse
// error (a real malformed-calendar case) is preserved.
func extractVCalendarBody(body []byte) []byte {
	if bytes.HasPrefix(bytes.TrimLeft(body, " \t\r\n\ufeff"), vcalendarBegin) {
		return body
	}
	start := bytes.Index(body, vcalendarBegin)
	if start < 0 {
		return body
	}
	end := bytes.LastIndex(body, vcalendarEnd)
	if end < start {
		return body
	}
	return body[start : end+len(vcalendarEnd)]
}

// icalBodyForParse is the body handed to the iCal parser: the VCALENDAR block.
// Calendar-level properties after VTIMEZONE (REFRESH-INTERVAL, X-PUBLISHED-TTL,
// X-MS-OLK-*, #1926) used to be stripped here first; golang-ical v0.4.0
// accepts them (#2123).
func icalBodyForParse(body []byte) []byte {
	return extractVCalendarBody(body)
}

// parseICalBody parses an iCal body into event requests, expanding RRULE
// occurrences, without touching the database.
func parseICalBody(body []byte, src FetchSource, rep *icalParseReport) ([]icalImportEntry, error) {
	cal, zones, err := parseICalendar(bytes.NewReader(icalBodyForParse(body)))
	if err != nil {
		return nil, fmt.Errorf("parse iCal: %w", err)
	}

	var entries []icalImportEntry
	now := time.Now().UTC()

	for _, vevent := range cal.Events() {
		d, ok := deriveICalEvent(vevent, zones, src, rep)
		if !ok {
			continue
		}
		for _, occ := range d.occs {
			if occ[1].Before(now) {
				continue
			}
			// Recurring occurrences after the base get a timestamp-qualified UID
			// so each instance deduplicates independently across re-imports.
			uid := d.baseUID
			if len(d.occs) > 1 && !occ[0].Equal(d.startT) {
				uid = fmt.Sprintf("%s_%d", d.baseUID, occ[0].UTC().Unix())
			}

			entries = append(entries, icalImportEntry{
				req: EventCreateRequest{
					UID:                uid,
					Source:             src.URL,
					SourceLastModified: d.sourceLastModified,
					ICalSequence:       d.icalSequence,
					FetchSourceID:      src.ID,
					// d.usedFallback deliberately not set here: it's a
					// preview-only display flag (see parseICalToRequests);
					// the import path aggregates fallbacks via
					// icalParseReport/ImportCounts instead.
					EventWriteRequest: EventWriteRequest{
						Title:          d.title,
						Description:    d.description,
						StartTime:      occ[0].In(instanceLoc()).Format(time.RFC3339),
						EndTime:        occ[1].In(instanceLoc()).Format(time.RFC3339),
						IsCancelled:    d.isCancelled,
						Tags:           d.tags,
						URL:            d.url,
						OrganizationID: src.OrganizationID,
						Dances:         src.DanceIDs,
						Location:       d.loc,
						AttendanceMode: d.attendanceMode,
						OnlineURL:      d.onlineURL,
					},
				},
				vevent: vevent,
			})
		}
	}
	return entries, nil
}

// importFromICalSource fetches an iCal URL and imports its events into the DB.
func importFromICalSource(ctx context.Context, src FetchSource) ([]Event, ImportCounts, error) {
	body, err := fetchFeedBody(ctx, src)
	if err != nil {
		return nil, ImportCounts{}, err
	}
	return importICalBody(ctx, src, body)
}

// importFromJcalSource fetches a jCal (application/calendar+json, RFC 7265,
// #1377) URL, converts it to iCal text via jcalToICalText, and imports it
// through the identical iCal path — dansal already emits this exact format
// (icalTextToJCal, jcal.go), so this is reading back a format it already
// writes rather than a new parser. fetchFeedBody sends the Accept header a
// content-negotiated source (a dansal instance's own /api/v1/events, for one)
// needs to answer with jCal instead of its default representation.
func importFromJcalSource(ctx context.Context, src FetchSource) ([]Event, ImportCounts, error) {
	body, err := fetchFeedBody(ctx, src)
	if err != nil {
		return nil, ImportCounts{}, err
	}
	icsText, err := jcalToICalText(body)
	if err != nil {
		return nil, ImportCounts{}, fmt.Errorf("parse jCal: %w", err)
	}
	return importICalBody(ctx, src, []byte(icsText))
}

// importICalBody is the shared tail of importFromICalSource and
// importFromJcalSource once each has produced RFC 5545 calendar text: parse,
// then hand every VEVENT through the same dedup/merge machinery.
func importICalBody(ctx context.Context, src FetchSource, body []byte) ([]Event, ImportCounts, error) {
	rep := &icalParseReport{}
	entries, err := parseICalBody(body, src, rep)
	if err != nil {
		return nil, ImportCounts{}, err
	}
	evs, counts, err := importICalEntries(ctx, src, entries)
	rep.fold(&counts)
	return evs, counts, err
}

// importICalEntries imports parsed VEVENTs: organizer org, then the shared
// import; images after the commit. Also used by sitemap-ical (#2391).
func importICalEntries(ctx context.Context, src FetchSource, entries []icalImportEntry) ([]Event, ImportCounts, error) {
	return importEntriesAfterCommit(ctx, src, entries,
		func(e icalImportEntry) EventCreateRequest { return e.req },
		func(tx querier, e icalImportEntry, td *templateImportData, counts *ImportCounts, allEvents *[]Event) error {
			req := e.req
			if req.OrganizationID == nil {
				orgID, err := ensureOrgFromOrganizer(tx, e.vevent)
				if err != nil {
					return err
				}
				req.OrganizationID = orgID
			}
			_, err := importSingleEvent(tx, req, td, src.TemplateMode, counts, allEvents)
			return err
		},
		// Images are fetched after the commit (#1708): a failed or slow image
		// never rolls back its event or holds the import's write lock.
		func(e icalImportEntry, created []Event) {
			for _, ev := range created {
				attachImagesFromICalEvent(ctx, ev.ID, e.vevent)
			}
		})
}
