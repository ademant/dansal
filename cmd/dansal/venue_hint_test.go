package main

import (
	"strings"
	"testing"

	ics "github.com/arran4/golang-ical"
)

func parseOneVEvent(t *testing.T, props string) *ics.VEvent {
	t.Helper()
	cal, err := ics.ParseCalendar(strings.NewReader("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:x\r\n" + props + "DTSTART:20270101T190000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	return cal.Events()[0]
}

// #2003: the description is only consulted when the feed gives no location,
// and only as a match-only hint.
func TestParseICalLocationDescriptionHint(t *testing.T) {
	loc := parseICalLocation(parseOneVEvent(t, "DESCRIPTION:Tanz\\, Ort: Wasserturm Kreuzberg\\, 10 €\r\n"))
	if loc.Location != "Wasserturm Kreuzberg" || !loc.matchOnly {
		t.Errorf("no LOCATION: got %q matchOnly=%v, want the Ort: value, match-only", loc.Location, loc.matchOnly)
	}
	loc = parseICalLocation(parseOneVEvent(t, "LOCATION:Kulturhaus\r\nDESCRIPTION:Ort: Woanders\r\n"))
	if loc.Location != "Kulturhaus" || loc.matchOnly {
		t.Errorf("with LOCATION: got %q matchOnly=%v, want LOCATION as usual", loc.Location, loc.matchOnly)
	}
	loc = parseICalLocation(parseOneVEvent(t, "DESCRIPTION:Tänze im Nachbarschaftshaus\r\n"))
	if loc.Location != "" {
		t.Errorf("prose description: got %q, want no location", loc.Location)
	}
}

// A match-only name resolves to an existing location by name or alias, and
// otherwise gives no location — it never creates one.
func TestEnsureLocationMatchOnly(t *testing.T) {
	setupDedupTestDB(t)
	db.Exec(`INSERT INTO locations (id, location, town) VALUES (5, 'Wasserturm Kreuzberg', 'Berlin')`)
	db.Exec(`INSERT INTO location_aliases (location_id, alias) VALUES (5, 'Wasserturm')`)
	for name, want := range map[string]int64{"Wasserturm Kreuzberg": 5, "Wasserturm": 5, "Unbekannter Saal": 0} {
		id, err := ensureLocation(db, EventLocationRequest{Location: name, matchOnly: true})
		if err != nil || id != want {
			t.Errorf("ensureLocation(%q, matchOnly) = %d, %v; want %d", name, id, err, want)
		}
	}
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM locations`).Scan(&n)
	if n != 1 {
		t.Errorf("locations = %d, want 1 (no location created from a description hint)", n)
	}
	if id, _ := ensureLocation(db, EventLocationRequest{Location: "Unbekannter Saal"}); id == 0 {
		t.Error("a real LOCATION value must still create the location as before")
	}
}
