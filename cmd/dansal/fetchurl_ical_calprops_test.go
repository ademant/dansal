package main

import (
	"strings"
	"testing"
	"time"

	ics "github.com/arran4/golang-ical"
)

// calPropsFixture is shaped like the Spreefolk feed (#1926): calendar-level
// RFC 7986 properties sit after VTIMEZONE, which golang-ical before v0.4.0
// rejected (we stripped them until #2123).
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

// Guards the removal of our strip workaround (#2123): a golang-ical version
// that rejects these again would fail whole feeds.
func TestGolangICalAcceptsCalendarLevelProps(t *testing.T) {
	if _, err := ics.ParseCalendar(strings.NewReader(calPropsFixture)); err != nil {
		t.Fatalf("golang-ical rejects calendar-level properties after VTIMEZONE: %v", err)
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

// golang-ical v0.4.0 leaves CATEGORIES escaped (#2123): \; and \\ are
// unescaped, every comma separates (also an escaped one, as dansal before
// #2123 wrote them), separate CATEGORIES lines and duplicates are merged.
func TestParseICalCategoriesEscapes(t *testing.T) {
	body := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:c1\r\nDTSTART:20991212T200000Z\r\nSUMMARY:Bal\r\n" +
		`CATEGORIES:bal-folk\,festival\,workshop` + "\r\n" +
		`CATEGORIES:Konzert\; Ball,C:\\x,bal-folk` + "\r\n" +
		"END:VEVENT\r\nEND:VCALENDAR\r\n"
	cal, err := ics.ParseCalendar(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	got := parseICalCategories(cal.Events()[0])
	want := []string{"bal-folk", "festival", "workshop", "Konzert; Ball", `C:\x`}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("categories %q, want %q", got, want)
	}
}
