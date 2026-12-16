package main

import (
	"strings"
	"testing"
	"time"

	ics "github.com/arran4/golang-ical"
)

// Floating iCal timestamps are bare wall clocks. golang-ical resolves them in
// time.Local unless told otherwise, so the stored instant used to depend on the
// host's TZ and the preview and import paths disagreed (#1391); parseICalendar
// sets the instance zone as fallback location (#2192).

// withHostTZ points time.Local at loc for the duration of the test, mimicking a
// dansal instance running in a different zone from the developer machine.
func withHostTZ(t *testing.T, name string) {
	t.Helper()
	prev := time.Local
	tl, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("load %s: %v", name, err)
	}
	time.Local = tl
	t.Cleanup(func() { time.Local = prev })
}

func berlin() *time.Location {
	l, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		panic(err)
	}
	return l
}

// parseICalTestCal parses body through parseICalendar, failing the test on error.
func parseICalTestCal(t *testing.T, body string) *ics.Calendar {
	t.Helper()
	cal, _, err := parseICalendar(strings.NewReader(body))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return cal
}

// startsByUID returns every VEVENT's DTSTART (and DTEND when present).
func startsByUID(t *testing.T, cal *ics.Calendar) (starts, ends map[string]time.Time) {
	t.Helper()
	starts, ends = map[string]time.Time{}, map[string]time.Time{}
	for _, ev := range cal.Events() {
		uid := ev.GetProperty(ics.ComponentPropertyUniqueId).Value
		st, err := ev.GetStartAt()
		if err != nil {
			t.Fatalf("%s: GetStartAt: %v", uid, err)
		}
		starts[uid] = st
		if en, err := ev.GetEndAt(); err == nil {
			ends[uid] = en
		}
	}
	return starts, ends
}

// The three DTSTART forms of RFC 5545 §3.3.5 plus an all-day DATE: floating and
// all-day values are wall clocks in the instance zone, UTC and zoned values
// keep their instant — on any host (#1391, #2192).
func TestParseICalendarTimeForms(t *testing.T) {
	withInstanceZone(t)
	const body = `BEGIN:VCALENDAR
VERSION:2.0
PRODID:-//dansal//test//EN
BEGIN:VEVENT
UID:floating
SUMMARY:Floating
DTSTART:20261101T200000
END:VEVENT
BEGIN:VEVENT
UID:utc
SUMMARY:UTC
DTSTART:20261101T200000Z
END:VEVENT
BEGIN:VEVENT
UID:zoned
SUMMARY:Zoned
DTSTART;TZID=America/New_York:20261101T200000
END:VEVENT
BEGIN:VEVENT
UID:allday
SUMMARY:All day
DTSTART;VALUE=DATE:20261101
END:VEVENT
END:VCALENDAR`
	want := map[string]string{
		"floating": "2026-11-01T20:00:00+01:00",
		"utc":      "2026-11-01T21:00:00+01:00",
		"zoned":    "2026-11-02T02:00:00+01:00",
		"allday":   "2026-11-01T00:00:00+01:00",
	}
	for _, host := range []string{"UTC", "Europe/Berlin", "America/New_York", "Asia/Tokyo"} {
		withHostTZ(t, host)
		starts, _ := startsByUID(t, parseICalTestCal(t, body))
		for uid, w := range want {
			if got := starts[uid].In(instanceLoc()).Format(time.RFC3339); got != w {
				t.Errorf("host %s, %s: start = %s, want %s", host, uid, got, w)
			}
		}
	}
}

// A floating 20:00 must stay 20:00 across the DST switch: CEST +02:00 in
// summer, CET +01:00 in winter — not a fixed offset.
func TestParseICalendarFloatingRespectsDST(t *testing.T) {
	withInstanceZone(t)
	withHostTZ(t, "UTC")
	starts, _ := startsByUID(t, parseICalTestCal(t, `BEGIN:VCALENDAR
VERSION:2.0
PRODID:-//dansal//test//EN
BEGIN:VEVENT
UID:summer
SUMMARY:s
DTSTART:20260601T200000
END:VEVENT
BEGIN:VEVENT
UID:winter
SUMMARY:w
DTSTART:20261101T200000
END:VEVENT
END:VCALENDAR`))
	for uid, w := range map[string]string{
		"summer": "2026-06-01T20:00:00+02:00",
		"winter": "2026-11-01T20:00:00+01:00",
	} {
		if got := starts[uid].In(instanceLoc()).Format(time.RFC3339); got != w {
			t.Errorf("%s: start = %s, want %s", uid, got, w)
		}
	}
}

// DTEND may be floating while DTSTART is zoned; each resolves on its own.
func TestParseICalendarMixedStartEnd(t *testing.T) {
	withInstanceZone(t)
	withHostTZ(t, "Asia/Tokyo")
	starts, ends := startsByUID(t, parseICalTestCal(t, `BEGIN:VCALENDAR
VERSION:2.0
PRODID:-//dansal//test//EN
BEGIN:VEVENT
UID:mixed
SUMMARY:Mixed zones
DTSTART;TZID=Europe/London:20261101T190000
DTEND:20261101T230000
END:VEVENT
END:VCALENDAR`))
	if got := starts["mixed"].In(instanceLoc()).Format(time.RFC3339); got != "2026-11-01T20:00:00+01:00" {
		t.Errorf("start = %s, want 2026-11-01T20:00:00+01:00", got)
	}
	if got := ends["mixed"].In(instanceLoc()).Format(time.RFC3339); got != "2026-11-01T23:00:00+01:00" {
		t.Errorf("end = %s, want 2026-11-01T23:00:00+01:00", got)
	}
}

// A floating EXDATE must resolve in the same zone as the floating occurrences
// it removes, whatever the host zone.
func TestParseICalendarFloatingExdate(t *testing.T) {
	withInstanceZone(t)
	withHostTZ(t, "America/New_York")
	const body = `BEGIN:VCALENDAR
VERSION:2.0
PRODID:-//dansal//test//EN
BEGIN:VEVENT
UID:weekly-2027
SUMMARY:Weekly
DTSTART:20271103T200000
DTEND:20271103T230000
RRULE:FREQ=WEEKLY;COUNT=3
EXDATE:20271110T200000
END:VEVENT
END:VCALENDAR`
	entries, err := parseICalBody([]byte(body), FetchSource{URL: "https://example.org/cal.ics", ID: 1}, nil)
	if err != nil {
		t.Fatalf("parseICalBody: %v", err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.req.StartTime)
	}
	want := []string{"2027-11-03T20:00:00+01:00", "2027-11-17T20:00:00+01:00"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("occurrences = %v, want %v", got, want)
	}
}

// The POST text/calendar path (veventsToEventRequests) did not re-anchor
// floating times at all, so it stored a host-dependent instant (#2192).
func TestICalPostFloatingIsHostIndependent(t *testing.T) {
	withInstanceZone(t)
	const body = `BEGIN:VCALENDAR
VERSION:2.0
PRODID:-//dansal//test//EN
BEGIN:VEVENT
UID:post-floating
SUMMARY:Floating ball
DTSTART:20311101T200000
DTEND:20311101T230000
END:VEVENT
END:VCALENDAR`
	for _, host := range []string{"UTC", "America/New_York", "Asia/Tokyo"} {
		withHostTZ(t, host)
		reqs, _ := veventsToEventRequests(parseICalTestCal(t, body).Events(), new(int))
		if len(reqs) != 1 {
			t.Fatalf("host %s: got %d requests, want 1", host, len(reqs))
		}
		if got := reqs[0].StartTime; got != "2031-11-01T19:00:00Z" {
			t.Errorf("host %s: start = %s, want 2031-11-01T19:00:00Z", host, got)
		}
	}
}

// withInstanceZone points the instance zone at Europe/Berlin for the test.
// instanceTimezone is normally populated from config during start-up.
func withInstanceZone(t *testing.T) {
	t.Helper()
	prev := instanceTimezone
	instanceTimezone = berlin()
	t.Cleanup(func() { instanceTimezone = prev })
}

// The regression itself: parseICalToRequests (preview) and parseICalBody
// (import) resolved the same VEVENT differently, so the time an admin approved
// in the preview was not the time that got stored.
func TestICalPreviewAndImportAgreeOnFloatingTime(t *testing.T) {
	const body = `BEGIN:VCALENDAR
VERSION:2.0
PRODID:-//dansal//test//EN
CALSCALE:GREGORIAN
BEGIN:VEVENT
UID:floating-2031
SUMMARY:Floating ball
DTSTAMP:20260926T194910Z
DTSTART:20311101T200000
DTEND:20311101T230000
LOCATION:Saal
END:VEVENT
BEGIN:VEVENT
UID:utc-2031
SUMMARY:UTC ball
DTSTAMP:20260926T194910Z
DTSTART:20311101T200000Z
DTEND:20311101T230000Z
END:VEVENT
END:VCALENDAR`

	withInstanceZone(t)
	src := FetchSource{URL: "https://example.org/cal.ics", ID: 1}

	cal, zones, err := parseICalendar(strings.NewReader(body))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	preview := parseICalToRequests(cal, zones, src, nil)

	entries, err := parseICalBody([]byte(body), src, nil)
	if err != nil {
		t.Fatalf("parseICalBody: %v", err)
	}

	if len(preview) != 2 || len(entries) != 2 {
		t.Fatalf("got %d preview / %d import entries, want 2 each", len(preview), len(entries))
	}

	// Floating: 20:00 wall clock anchored in Berlin (CET, +01:00) in November.
	// UTC: the same instant rendered in the instance zone, i.e. 21:00 Berlin —
	// what the event will actually display. The stored epoch is unchanged
	// either way, since parseTimeToUnix normalises the offset away.
	want := map[string]string{
		"floating-2031": "2031-11-01T20:00:00+01:00",
		"utc-2031":      "2031-11-01T21:00:00+01:00",
	}
	for i, uid := range []string{"floating-2031", "utc-2031"} {
		p, im := preview[i].StartTime, entries[i].req.StartTime
		if p != im {
			t.Errorf("%s: preview %s != import %s", uid, p, im)
		}
		if p != want[uid] {
			t.Errorf("%s: start = %s, want %s", uid, p, want[uid])
		}
		if pEnd, iEnd := preview[i].EndTime, entries[i].req.EndTime; pEnd != iEnd {
			t.Errorf("%s: end preview %s != import %s", uid, pEnd, iEnd)
		}
	}
}

// A floating event must store the same epoch no matter where the instance runs.
func TestICalFloatingImportIsHostIndependent(t *testing.T) {
	const body = `BEGIN:VCALENDAR
VERSION:2.0
PRODID:-//dansal//test//EN
BEGIN:VEVENT
UID:floating-2031
SUMMARY:Floating ball
DTSTAMP:20260926T194910Z
DTSTART:20311101T200000
DTEND:20311101T230000
END:VEVENT
END:VCALENDAR`

	withInstanceZone(t)
	src := FetchSource{URL: "https://example.org/cal.ics", ID: 1}

	var first string
	for i, host := range []string{"UTC", "Europe/Berlin", "America/New_York", "Asia/Tokyo"} {
		withHostTZ(t, host)
		entries, err := parseICalBody([]byte(body), src, nil)
		if err != nil {
			t.Fatalf("%s: parseICalBody: %v", host, err)
		}
		if len(entries) != 1 {
			t.Fatalf("%s: got %d entries, want 1", host, len(entries))
		}
		got := entries[0].req.StartTime
		if got != "2031-11-01T20:00:00+01:00" {
			t.Errorf("host %s: start = %s, want 2031-11-01T20:00:00+01:00", host, got)
		}
		if i == 0 {
			first = got
		} else if got != first {
			t.Errorf("host %s: start = %s, want %s (host-dependent import)", host, got, first)
		}
	}
}
