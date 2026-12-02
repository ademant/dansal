package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	ics "github.com/arran4/golang-ical"
)

// calPropsFixture is shaped like the Spreefolk feed (#1926): calendar-level
// RFC 7986 properties sit after VTIMEZONE, which golang-ical rejects.
const calPropsFixture = "BEGIN:VCALENDAR\r\n" +
	"VERSION:2.0\r\n" +
	"PRODID:-//Test//EN\r\n" +
	"BEGIN:VTIMEZONE\r\n" +
	"TZID:Europe/Berlin\r\n" +
	"BEGIN:STANDARD\r\n" +
	"DTSTART:19701025T030000\r\n" +
	"TZOFFSETFROM:+0200\r\n" +
	"TZOFFSETTO:+0100\r\n" +
	"END:STANDARD\r\n" +
	"END:VTIMEZONE\r\n" +
	"REFRESH-INTERVAL;VALUE=DURATION:PT1H\r\n" +
	"X-PUBLISHED-TTL:PT1H\r\n" +
	"X-MS-OLK-FORCEINSPECTOROPEN:TRUE\r\n" +
	"BEGIN:VEVENT\r\n" +
	"UID:spree-1926-1\r\n" +
	"DTSTAMP:20261001T000000Z\r\n" +
	"DTSTART;TZID=Europe/Berlin:20991201T190000\r\n" +
	"DTEND;TZID=Europe/Berlin:20991201T230000\r\n" +
	"SUMMARY:Spree Ball\r\n" +
	"X-MS-OLK-CONFTYPE:0\r\n" +
	"END:VEVENT\r\n" +
	"END:VCALENDAR\r\n"

func TestCalendarLevelPropsBreakParserWithoutStrip(t *testing.T) {
	// Documents the upstream behaviour the strip works around.
	if _, err := ics.ParseCalendar(strings.NewReader(calPropsFixture)); err == nil {
		t.Skip("golang-ical now accepts these properties; the strip can be dropped")
	}
}

func TestParseICalBodyAcceptsCalendarLevelProps(t *testing.T) {
	if instanceTimezone == nil {
		instanceTimezone, _ = time.LoadLocation("Europe/Berlin")
	}
	entries, err := parseICalBody([]byte(calPropsFixture), FetchSource{Type: "ical", URL: "https://spreefolk.de/"}, nil)
	if err != nil {
		t.Fatalf("parseICalBody: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("got %d entries, want 1", len(entries))
	}
	if got := entries[0].req.Title; got != "Spree Ball" {
		t.Errorf("Title = %q, want %q", got, "Spree Ball")
	}
}

func TestStripCalendarLevelPropsKeepsComponentProps(t *testing.T) {
	in := []byte("BEGIN:VCALENDAR\r\n" +
		"REFRESH-INTERVAL;VALUE=DURATION:PT1H\r\n" +
		"X-MS-OLK-WKHRSTART:09:00:00\r\n" +
		" folded continuation\r\n" +
		"X-WR-CALNAME:Keep me\r\n" +
		"BEGIN:VEVENT\r\n" +
		"X-MS-OLK-CONFTYPE:0\r\n" +
		"REFRESH-INTERVAL:inside an event stays\r\n" +
		"END:VEVENT\r\n" +
		"END:VCALENDAR\r\n")
	got := stripCalendarLevelProps(in)
	want := "BEGIN:VCALENDAR\r\n" +
		"X-WR-CALNAME:Keep me\r\n" +
		"BEGIN:VEVENT\r\n" +
		"X-MS-OLK-CONFTYPE:0\r\n" +
		"REFRESH-INTERVAL:inside an event stays\r\n" +
		"END:VEVENT\r\n" +
		"END:VCALENDAR\r\n"
	if string(got) != want {
		t.Errorf("stripped body mismatch\n got: %q\nwant: %q", got, want)
	}
}

func TestStripCalendarLevelPropsNoopWithoutMatches(t *testing.T) {
	in := []byte("BEGIN:VCALENDAR\r\nX-WR-CALNAME:x\r\nEND:VCALENDAR\r\n")
	if got := stripCalendarLevelProps(in); !bytes.Equal(got, in) {
		t.Errorf("body without matching properties must be unchanged, got %q", got)
	}
}
