package main

import (
	"github.com/ademant/dansal/internal/logging"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	ics "github.com/arran4/golang-ical"
)

// instanceLoc returns the zone every event time is anchored to — the
// configured server.timezone (#1394; defaults to Europe/Berlin), loaded into
// instanceTimezone at startup and re-validated on a config reload (main.go).
//
// events.start_time is an INTEGER epoch and epochToLocal renders it through
// this zone, so an event always displays as its instance-local wall clock.
// Making the anchoring zone a package-level variable keeps it injectable in
// tests instead of forcing every helper to dereference a nil instanceTimezone.
var instanceLoc = func() *time.Location {
	if instanceTimezone != nil {
		return instanceTimezone
	}
	// instanceTimezone is populated from config during start-up. Fall back
	// to UTC so helpers stay safe (and testable) when they run before that
	// or in a bare test binary.
	return time.UTC
}

// icalZones is the per-calendar timezone state behind parseICalendar's
// TimezoneMapper: the zones the feed defines in its own VTIMEZONE components
// (filled after parsing — golang-ical evaluates the mapper lazily, when a time
// is read) and a count of how often they had to stand in for a TZID neither
// Go nor the Windows-name table knows (#1392).
type icalZones struct {
	vt       map[string]*time.Location
	resolved map[string]*time.Location // per-TZID memo; nil = "not ours"
	hits     int
	lastTZID string
}

// mapTZID is the TimezoneMapper. golang-ical holds a single mapper and calls it
// before time.LoadLocation, so it has to keep the precedence itself:
//
//  1. Windows zone names (Outlook/Exchange, "W. Europe Standard Time") map to
//     their IANA zone, with real DST rules — the feed's own VTIMEZONE for them
//     is only a fixed offset.
//  2. Anything Go's tz database knows is left to it (nil).
//  3. Otherwise the feed's own VTIMEZONE, counted as a fallback.
func (z *icalZones) mapTZID(tzid string) *time.Location {
	if loc := ics.WindowsTimezoneToIANA(tzid); loc != nil {
		return loc
	}
	if z.vt == nil {
		// Still parsing: the feed's zones are not known yet, and a memoized
		// nil would stick.
		return nil
	}
	loc, seen := z.resolved[tzid]
	if !seen {
		if vt, ok := z.vt[tzid]; ok {
			if _, err := time.LoadLocation(tzid); err != nil {
				loc = vt
			}
		}
		z.resolved[tzid] = loc
	}
	if loc != nil {
		z.hits++
		z.lastTZID = tzid
	}
	return loc
}

// parseICalendar is the single entry point for parsing RFC 5545 text (#2192).
// Every import path goes through it so all of them resolve times alike:
//
//   - Floating DTSTART/DTEND values, all-day DATEs and EXDATEs are bare wall
//     clocks (RFC 5545 §3.3.5). golang-ical would read them in time.Local, so
//     the stored instant would depend on the host's TZ (#1391); the fallback
//     location makes them wall-clock times in the instance zone instead. UTC and
//     zoned values stay absolute instants.
//   - TZIDs resolve as described at icalZones.mapTZID.
//
// The returned icalZones reports TZID fallbacks; callers that do not count
// them may ignore it.
func parseICalendar(r io.Reader) (*ics.Calendar, *icalZones, error) {
	z := &icalZones{resolved: map[string]*time.Location{}}
	cal, err := ics.ParseCalendarWithOptions(r,
		ics.WithFallbackLocation(instanceLoc()),
		ics.WithTimezoneMapper(z.mapTZID),
	)
	if err != nil {
		return nil, nil, err
	}
	z.vt = icalVTimezoneLocs(cal) // non-nil from here on
	return cal, z, nil
}

// icalEventEnd returns a VEVENT's end: DTEND, else DTSTART + DURATION, else
// DTSTART itself. golang-ical's Duration.AddTo applies days as calendar days in
// start's zone before the clock part (RFC 5545 §3.3.6), so "P1D" across a DST
// switch keeps the wall clock instead of adding 24 hours (#2195).
func icalEventEnd(vevent *ics.VEvent, start time.Time) time.Time {
	if et, err := vevent.GetEndAt(); err == nil {
		return et
	}
	if d, err := vevent.GetDuration(); err == nil {
		return d.AddTo(start)
	}
	return start
}

// icalVTimezoneLocs maps the TZIDs a feed defines in its own VTIMEZONE
// components to fixed-offset locations.
//
// golang-ical resolves a TZID with time.LoadLocation (plus our mapper) and
// does not evaluate VTIMEZONE, so a feed using a custom identifier (some CMS
// plugins) would fail to parse times that the feed itself fully specified.
// parseICalendar's mapper falls back to these locations. Windows zone names
// never get here — they map to their IANA zone first (#2192).
//
// The offset is taken from the STANDARD sub-component only. A custom zone that
// observes DST will be an hour off for part of the year; handling that
// properly means evaluating each sub-component's RRULE, which re-implements
// timezone rule evaluation. Accepted for now because the alternative is
// dropping the event entirely.
func icalVTimezoneLocs(cal *ics.Calendar) map[string]*time.Location {
	if cal == nil {
		return nil
	}
	locs := map[string]*time.Location{}
	for _, c := range cal.Components {
		tz, ok := c.(*ics.VTimezone)
		if !ok {
			continue
		}
		prop := tz.GetProperty(ics.ComponentPropertyTzid)
		if prop == nil || prop.Value == "" {
			continue
		}
		// Prefer STANDARD; a DAYLIGHT-only VTIMEZONE still gives us an offset.
		var off string
		for _, sub := range tz.SubComponents() {
			g, ok := sub.(interface {
				GetProperty(ics.ComponentProperty) *ics.IANAProperty
			})
			if !ok {
				continue
			}
			p := g.GetProperty(ics.ComponentProperty(ics.PropertyTzoffsetto))
			if p == nil || p.Value == "" {
				continue
			}
			if _, isDaylight := sub.(*ics.Daylight); isDaylight && off != "" {
				continue
			}
			off = p.Value
		}
		if off == "" {
			continue
		}
		if secs, ok := parseICalUTCOffset(off); ok {
			locs[prop.Value] = time.FixedZone(prop.Value, secs)
		}
	}
	return locs
}

// icalUTCOffsetRe matches the RFC 5545 UTC-OFFSET form, e.g. "+0530" or "-08:00".
var icalUTCOffsetRe = regexp.MustCompile(`^([+-])(\d{1,2}):?(\d{2})$`)

// parseICalUTCOffset converts an RFC 5545 UTC-OFFSET value to seconds.
func parseICalUTCOffset(s string) (int, bool) {
	m := icalUTCOffsetRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, false
	}
	hh, err1 := strconv.Atoi(m[2])
	mm, err2 := strconv.Atoi(m[3])
	if err1 != nil || err2 != nil || hh > 23 || mm > 59 {
		return 0, false
	}
	secs := hh*3600 + mm*60
	if m[1] == "-" {
		secs = -secs
	}
	return secs, true
}

// icalParseReport tallies events a parse could not turn into a request, so a
// degraded feed is visible instead of importing as if it were empty (#1392).
// Pass nil where the caller does not care; every method is nil-safe.
type icalParseReport struct {
	// TimezoneFallback counts events imported after their TZID was resolved
	// from the feed's VTIMEZONE or the instance zone.
	TimezoneFallback int
	// Unparsed counts events dropped for a reason other than time — a
	// malformed DTSTART, say. They are still dropped; there is no defensible
	// instant to invent, but they are no longer silent.
	Unparsed int
	// Kind labels the log lines below ("iCal", "JSON-LD", #1376's jsonld
	// importer reuses this same counter/report shape for its own
	// date-only-startDate fallback). Empty defaults to "iCal" so every
	// existing caller's log output is unchanged.
	Kind string
	// Filtered (#2028): UIDs dropped by the source's category filter.
	Filtered []string
}

func (r *icalParseReport) kind() string {
	if r.Kind == "" {
		return "iCal"
	}
	return r.Kind
}

func (r *icalParseReport) fallback(uid, tzid string) {
	if r == nil {
		return
	}
	r.TimezoneFallback++
	if tzid != "" {
		logging.Infof("%s: event %q has unresolvable TZID %q; anchored its start time in the feed's VTIMEZONE or the instance zone", r.kind(), uid, tzid)
	} else {
		logging.Infof("%s: event %q has an unresolvable timezone; anchored its start time in the feed's VTIMEZONE or the instance zone", r.kind(), uid)
	}
}

func (r *icalParseReport) unparsed(uid string, reason any) {
	if r == nil {
		return
	}
	r.Unparsed++
	logging.Warnf("%s: skipping event %q: %v", r.kind(), uid, reason)
}

// fold adds the report into the import counters returned to the admin.
func (r *icalParseReport) fold(c *ImportCounts) {
	if r == nil || c == nil {
		return
	}
	c.TimezoneFallback += r.TimezoneFallback
	c.Unparsed += r.Unparsed
	c.Filtered = append(c.Filtered, r.Filtered...)
}
