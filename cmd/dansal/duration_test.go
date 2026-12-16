package main

import (
	"strings"
	"testing"
	"time"
)

// DURATION goes through golang-ical (#2195). These are the inputs dansal's own
// parser accepted; a stricter library would show up here instead of as
// silently dropped end times.
func TestICalEventEndDuration(t *testing.T) {
	withInstanceZone(t)
	for _, tc := range []struct {
		dtstart, prop, want string
	}{
		{"20311101T200000", "DURATION:PT1H30M", "2031-11-01T21:30:00+01:00"},
		{"20311101T200000", "DURATION:P1D", "2031-11-02T20:00:00+01:00"},
		{"20311101T200000", "DURATION:-PT15M", "2031-11-01T19:45:00+01:00"},
		{"20311101T200000", "DURATION:P1W", "2031-11-08T20:00:00+01:00"},
		{"20311101T200000", "DURATION:+PT1H", "2031-11-01T21:00:00+01:00"},
		{"20311101T200000", "DURATION:P1DT2H", "2031-11-02T22:00:00+01:00"},
		{"20311101T200000", "DURATION:PT90M", "2031-11-01T21:30:00+01:00"},
		// A day is a calendar day: across the spring DST switch "P1D" keeps
		// 20:00, where adding 24 hours gave 21:00.
		{"20270327T200000", "DURATION:P1D", "2027-03-28T20:00:00+02:00"},
		// DTEND wins over DURATION; neither means the end is the start.
		{"20311101T200000", "DTEND:20311101T230000\r\nDURATION:PT1H", "2031-11-01T23:00:00+01:00"},
		{"20311101T200000", "X-NONE:1", "2031-11-01T20:00:00+01:00"},
		// A malformed DURATION is ignored, not fatal.
		{"20311101T200000", "DURATION:PT", "2031-11-01T20:00:00+01:00"},
	} {
		body := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\nBEGIN:VEVENT\r\nUID:d\r\nSUMMARY:x\r\n" +
			"DTSTART:" + tc.dtstart + "\r\n" + tc.prop + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
		cal, _, err := parseICalendar(strings.NewReader(body))
		if err != nil {
			t.Fatalf("%s: parse: %v", tc.prop, err)
		}
		ev := cal.Events()[0]
		start, err := ev.GetStartAt()
		if err != nil {
			t.Fatalf("%s: GetStartAt: %v", tc.prop, err)
		}
		if got := icalEventEnd(ev, start).In(instanceLoc()).Format(time.RFC3339); got != tc.want {
			t.Errorf("%s from %s: end = %s, want %s", tc.prop, tc.dtstart, got, tc.want)
		}
	}
}

// schema.org durations are ISO 8601: years and months exist, fractions are
// allowed on clock units, and "P1M" is a month — not a minute (#2195).
func TestJSONLDDurationEnd(t *testing.T) {
	withInstanceZone(t)
	start := time.Date(2031, 1, 31, 20, 0, 0, 0, instanceLoc())
	for _, tc := range []struct {
		in, want string
	}{
		{"PT2H", "2031-01-31T22:00:00+01:00"},
		{"PT1H30M", "2031-01-31T21:30:00+01:00"},
		{"PT1.5H", "2031-01-31T21:30:00+01:00"},
		{"PT0,5H", "2031-01-31T20:30:00+01:00"},
		{"P1D", "2031-02-01T20:00:00+01:00"},
		{"P0DT3H", "2031-01-31T23:00:00+01:00"},
		{"P1W", "2031-02-07T20:00:00+01:00"},
		{"P1M", "2031-03-03T20:00:00+01:00"}, // Jan 31 + 1 month normalises like AddDate
		{"P1Y", "2032-01-31T20:00:00+01:00"},
		{"P1DT2H30M15S", "2031-02-01T22:30:15+01:00"},
		{"-PT15M", "2031-01-31T19:45:00+01:00"},
		{"pt2h", "2031-01-31T22:00:00+01:00"},
	} {
		got, ok := jsonldDurationEnd(start, tc.in)
		if !ok {
			t.Errorf("%q: rejected", tc.in)
			continue
		}
		if s := got.Format(time.RFC3339); s != tc.want {
			t.Errorf("%q: end = %s, want %s", tc.in, s, tc.want)
		}
	}
	for _, bad := range []string{"", "P", "PT", "P1DT", "2H", "P1H", "PT1D", "P1.5D", "PT2M1H", "P1D1D", "PTXH", "P1"} {
		if got, ok := jsonldDurationEnd(start, bad); ok {
			t.Errorf("%q: accepted as %s, want rejected", bad, got.Format(time.RFC3339))
		}
	}
}
