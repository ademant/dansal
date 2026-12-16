package main

import (
	"strings"
	"testing"
)

// golang-ical unescapes TEXT property values on parse; dansal used to unescape
// them a second time, so a literal backslash sequence was mangled (#2193).
func TestICalTextValuesUnescapedOnce(t *testing.T) {
	withInstanceZone(t)
	const body = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\n" +
		"BEGIN:VEVENT\r\nUID:esc\r\nDTSTART:20311101T200000Z\r\nSUMMARY:Bal\r\n" +
		"LOCATION:Saal C:\\\\new\\, Hof\r\n" +
		"X-STREET-ADDRESS:Weg 1\\\\n\r\n" +
		"END:VEVENT\r\nEND:VCALENDAR\r\n"
	cal, _, err := parseICalendar(strings.NewReader(body))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	ev := cal.Events()[0]
	loc := parseICalLocation(ev)
	if want := `Saal C:\new, Hof`; loc.Location != want {
		t.Errorf("LOCATION = %q, want %q", loc.Location, want)
	}
	if got, want := xprop(ev, "X-STREET-ADDRESS"), `Weg 1\n`; got != want {
		t.Errorf("X-STREET-ADDRESS = %q, want %q", got, want)
	}
}

// X-APPLE-STRUCTURED-LOCATION parameters arrive still escaped; Apple separates
// the address lines with an escaped newline, older producers with ", ".
func TestAppleStructuredLocationAddress(t *testing.T) {
	for _, tc := range []struct {
		name, param                    string
		title, address, zip, town, cty string
	}{
		{
			name:    "newline-separated, zip before town",
			param:   `X-ADDRESS="Kurfürstendamm 26\\n10719 Berlin\\nGermany";X-TITLE="Saal\\, oben"`,
			title:   "Saal, oben",
			address: "Kurfürstendamm 26", zip: "10719", town: "Berlin", cty: "Germany",
		},
		{
			name:    "comma-separated",
			param:   `X-ADDRESS="Hauptstr. 1, Leipzig, 04109, Deutschland";X-TITLE=Halle`,
			title:   "Halle",
			address: "Hauptstr. 1", zip: "04109", town: "Leipzig", cty: "Deutschland",
		},
		{
			name:    "US state and zip stay out of the town",
			param:   `X-ADDRESS="1 Infinite Loop, Cupertino, CA 95014, United States";X-TITLE=HQ`,
			title:   "HQ",
			address: "1 Infinite Loop", town: "Cupertino", cty: "United States",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\n" +
				"BEGIN:VEVENT\r\nUID:apple\r\nDTSTART:20311101T200000Z\r\nSUMMARY:Bal\r\n" +
				"X-APPLE-STRUCTURED-LOCATION;VALUE=URI;" + tc.param + ":geo:52.5,13.3\r\n" +
				"END:VEVENT\r\nEND:VCALENDAR\r\n"
			cal, _, err := parseICalendar(strings.NewReader(body))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			loc := parseAppleStructuredLocation(cal.Events()[0])
			if loc == nil {
				t.Fatal("no structured location")
			}
			got := [5]string{loc.Location, loc.Address, loc.Zipcode, loc.Town, loc.Country}
			want := [5]string{tc.title, tc.address, tc.zip, tc.town, tc.cty}
			if got != want {
				t.Errorf("got (title, address, zip, town, country) = %q, want %q", got, want)
			}
		})
	}
}
