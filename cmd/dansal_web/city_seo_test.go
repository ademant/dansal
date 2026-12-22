package main

import (
	"log/slog"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ademant/dansal/internal/logging/logtest"
)

func cityTestEvent(id int, title, venue string, start, end time.Time) Event {
	return Event{
		ID:        id,
		Title:     title,
		StartTime: start.Format(time.RFC3339),
		EndTime:   end.Format(time.RFC3339),
		Location:  &Location{ID: 100 + id, Location: venue, Town: "Köln"},
	}
}

func TestWeekendWindow(t *testing.T) {
	loc := time.FixedZone("CET", 3600)
	for _, tc := range []struct {
		now      time.Time
		wantFrom string
	}{
		{time.Date(2026, 11, 24, 15, 0, 0, 0, loc), "2026-11-27"}, // Tuesday → coming Friday
		{time.Date(2026, 11, 27, 9, 0, 0, 0, loc), "2026-11-27"},  // Friday → today
		{time.Date(2026, 11, 28, 9, 0, 0, 0, loc), "2026-11-27"},  // Saturday → yesterday
		{time.Date(2026, 11, 29, 23, 0, 0, 0, loc), "2026-11-27"}, // Sunday → current weekend
		{time.Date(2026, 11, 30, 1, 0, 0, 0, loc), "2026-12-04"},  // Monday → next Friday
	} {
		from, to := weekendWindow(tc.now)
		if got := from.Format("2006-01-02"); got != tc.wantFrom {
			t.Errorf("%s: from %s, want %s", tc.now.Weekday(), got, tc.wantFrom)
		}
		if to.Sub(from) != 72*time.Hour {
			t.Errorf("%s: window %v, want 72h", tc.now.Weekday(), to.Sub(from))
		}
	}
}

func TestTodayAndWeekend(t *testing.T) {
	loc := time.FixedZone("CET", 3600)
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, loc) // Friday noon
	at := func(d, h int) time.Time { return time.Date(2026, 11, d, h, 0, 0, 0, loc) }
	events := []Event{
		cityTestEvent(1, "Ball tonight", "Hall A", at(27, 20), at(27, 23)),      // today
		cityTestEvent(2, "Festival", "Castle", at(26, 10), at(29, 18)),          // running today
		cityTestEvent(3, "Saturday ball", "Hall B", at(28, 20), at(28, 23)),     // weekend
		cityTestEvent(4, "Next Tuesday", "Hall A", at(31, 20), at(31, 22)),      // neither (Dec 1 normalises)
		cityTestEvent(5, "Ended this morning", "Hall C", at(27, 1), at(27, 3)),  // over
		cityTestEvent(6, "Sunday session", "Pub", at(29, 15), at(29, 18)),       // weekend
		cityTestEvent(7, "Monday night", "Pub", at(30, 20), at(30, 23)),         // after the weekend
		cityTestEvent(8, "Late Sunday", "Pub", at(29, 23), at(30, 1)),           // weekend (starts Sunday)
		cityTestEvent(9, "Thursday", "Pub", at(26, 18), at(26, 20)),             // past
		cityTestEvent(10, "Saturday morning", "Hall A", at(28, 10), at(28, 12)), // weekend
	}
	upcoming := notEndedEvents(events, now)
	today, weekend := todayAndWeekend(upcoming, now)
	ids := func(es []Event) []int {
		var out []int
		for _, e := range es {
			out = append(out, e.ID)
		}
		return out
	}
	if got := ids(today); len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Errorf("today = %v, want [1 2]", got)
	}
	if got := ids(weekend); len(got) != 4 || got[0] != 3 || got[1] != 6 || got[2] != 8 || got[3] != 10 {
		t.Errorf("weekend = %v, want [3 6 8 10]", got)
	}
}

func TestCityMetaDescriptionVariants(t *testing.T) {
	strs := loadI18n("").Strings("de")
	loc := time.FixedZone("CET", 3600)
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, loc) // Tuesday
	at := func(m time.Month, d int) time.Time { return time.Date(2026, m, d, 20, 0, 0, 0, loc) }
	city := City{Town: "Köln", OrgCount: 3, LocationCount: 5}
	orgs := []cityOrgRef{{Name: "Alpha"}, {Name: "Beta"}, {Name: "Gamma"}}

	// No upcoming events: never a count (#2227), the last past date instead,
	// padded to the minimum length.
	pastEv := []Event{cityTestEvent(9, "Altes Ball", "Hall", at(10, 3), at(10, 3))}
	got0 := cityMetaDescription(strs, "de", "de", city, CityIntro{}, orgs, pastEv, nil)
	if strings.Contains(got0, "Organisationen") || !strings.Contains(got0, "noch keine neuen Termine") || !strings.Contains(got0, "letzte Veranstaltung am 03.10.2026") {
		t.Errorf("no events: %q", got0)
	}
	if n := utf8.RuneCountInString(got0); n < metaDescMinLen || n > metaDescMaxLen {
		t.Errorf("no events: length %d: %q", n, got0)
	}
	if got := cityMetaDescription(strs, "de", "de", City{Town: "Witten", LocationCount: 1}, CityIntro{}, nil, nil, nil); strings.Contains(got, "0 ") {
		t.Errorf("empty city names a zero count: %q", got)
	}

	// Next dates, organisations named in front.
	next := []Event{
		cityTestEvent(1, "Ball", "Hall", at(12, 12), at(12, 12)),
		cityTestEvent(2, "Ball", "Hall", at(12, 19), at(12, 19)),
		cityTestEvent(3, "Ball", "Hall", at(12, 19), at(12, 19)), // same day, listed once
		cityTestEvent(4, "Ball", "Hall", at(1, 9).AddDate(1, 0, 0), at(1, 9).AddDate(1, 0, 0)),
		cityTestEvent(5, "Ball", "Hall", at(1, 16).AddDate(1, 0, 0), at(1, 16).AddDate(1, 0, 0)),
	}
	got := cityMetaDescription(strs, "de", "de", city, CityIntro{Upcoming: next}, orgs, nil, nil)
	want := "Balfolk-Termine von Alpha, Beta und weitere in Köln: nächste Termine am 12.12.2026, 19.12.2026 und 09.01.2027"
	if got != want {
		t.Errorf("dates:\n got %q\nwant %q", got, want)
	}

	// Organisation names too long: dropped, the dates stay.
	long := []cityOrgRef{{Name: strings.Repeat("Sehr langer Vereinsname ", 4)}, {Name: strings.Repeat("Noch ein langer Name ", 4)}}
	got = cityMetaDescription(strs, "de", "de", city, CityIntro{Upcoming: next}, long, nil, nil)
	if want := "Balfolk in Köln: nächste Termine am 12.12.2026, 19.12.2026 und 09.01.2027"; got != want {
		t.Errorf("long orgs:\n got %q\nwant %q", got, want)
	}

	// Organisations whose names already carry the town: named once (#2292).
	dates := "nächste Termine am 12.12.2026, 19.12.2026 und 09.01.2027"
	for _, c := range []struct {
		town string
		orgs []string
		want string
	}{
		{"Köln", []string{"Folkstanz in Köln"}, "Balfolk-Termine von Folkstanz in Köln: " + dates},
		{"Köln", []string{"Folkstanz in köln", "Balfolk Köln"}, "Balfolk-Termine von Folkstanz in köln und Balfolk Köln: " + dates},
		{"Bonn", []string{"Balfolk Köln"}, "Balfolk-Termine von Balfolk Köln in Bonn: " + dates},
		{"Köln", []string{"Balfolk Köln", "Tanzhaus"}, "Balfolk-Termine von Balfolk Köln und Tanzhaus in Köln: " + dates},
		{"Köln", []string{"Kölner Folk"}, "Balfolk-Termine von Kölner Folk in Köln: " + dates},
	} {
		var refs []cityOrgRef
		for _, n := range c.orgs {
			refs = append(refs, cityOrgRef{Name: n})
		}
		ct := city
		ct.Town = c.town
		if got := cityMetaDescription(strs, "de", "de", ct, CityIntro{Upcoming: next}, refs, nil, nil); got != c.want {
			t.Errorf("orgs %v in %s:\n got %q\nwant %q", c.orgs, c.town, got, c.want)
		}
	}

	// Today first; a cancelled event is not advertised. Short texts are padded
	// with the generic tail (#2227).
	today := []Event{cityTestEvent(6, "Tanzabend", "Bürgerhaus", now, now)}
	cancelled := cityTestEvent(7, "Abgesagt", "Saal", now, now)
	cancelled.IsCancelled = true
	got = cityMetaDescription(strs, "de", "de", city, CityIntro{Upcoming: next, Today: append(today, cancelled)}, orgs, nil, nil)
	if want := "Heute Balfolk in Köln: Tanzabend, Bürgerhaus – Tanzabende, Festivals und Workshops – Orte, Veranstalter und Termine in der Nähe"; got != want {
		t.Errorf("today:\n got %q\nwant %q", got, want)
	}

	// Only a cancelled event today: fall through to the weekend.
	weekend := []Event{cityTestEvent(8, "Bal", "Saal", at(11, 28), at(11, 28)), cityTestEvent(9, "Session", "Kneipe", at(11, 29), at(11, 29))}
	got = cityMetaDescription(strs, "de", "de", city, CityIntro{Upcoming: next, Today: []Event{cancelled}, Weekend: weekend}, orgs, nil, nil)
	if want := "Dieses Wochenende Balfolk in Köln: Bal, Saal und Session, Kneipe – Tanzabende, Festivals und Workshops – Orte, Veranstalter und Termine in der Nähe"; got != want {
		t.Errorf("weekend:\n got %q\nwant %q", got, want)
	}
}

func TestBuildCityIntro(t *testing.T) {
	loc := time.FixedZone("CET", 3600)
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, loc)
	soon := now.AddDate(0, 0, 10)
	later := now.AddDate(0, 4, 0)
	events := []Event{
		cityTestEvent(1, "A", "Hall", soon, soon),
		cityTestEvent(2, "B", "Hall", soon, soon), // same venue name, other location id
		cityTestEvent(3, "C", "Pub", later, later),
	}
	in := buildCityIntro(events, nil, now)
	if in.SoonCount != 2 {
		t.Errorf("SoonCount = %d, want 2", in.SoonCount)
	}
	if len(in.Venues) != 2 || in.Venues[0] != "Hall" || in.Venues[1] != "Pub" {
		t.Errorf("Venues = %v", in.Venues)
	}
	if in.AgendaURL != "/agenda?location=101&location=102&location=103" {
		t.Errorf("AgendaURL = %q", in.AgendaURL)
	}
	if !in.HasContent {
		t.Error("HasContent = false")
	}
	if empty := buildCityIntro(nil, nil, now); empty.HasContent || empty.AgendaURL != "" {
		t.Errorf("empty intro: %+v", empty)
	}
}

func TestCityOrgs(t *testing.T) {
	all := []Organization{{ID: 1, Name: "zeta"}, {ID: 2, Name: "Alpha"}, {ID: 3, Name: "Beta", ActorName: "beta-ev"}, {ID: 4, Name: "Other"}}
	got := cityOrgs([]int{1, 2, 3}, all)
	if len(got) != 3 || got[0].Name != "Alpha" || got[1].Name != "Beta" || got[2].Name != "zeta" {
		t.Fatalf("order = %+v", got)
	}
	if got[1].Slug != "beta-ev" {
		t.Errorf("slug = %q, want the actor name", got[1].Slug)
	}
}

func TestEventPageTitleTownInTitle(t *testing.T) {
	e := Event{Title: "Folkfest Hohnstein", StartTime: "2026-06-12T18:00:00Z", Location: &Location{Town: "Hohnstein"}}
	if got := eventPageTitle(e, "de"); strings.Count(got, "Hohnstein") != 1 {
		t.Errorf("town repeated: %q", got)
	}
	e.Location.Town = "Dresden"
	if got := eventPageTitle(e, "de"); !strings.Contains(got, "– Dresden") {
		t.Errorf("town missing: %q", got)
	}
	// #1912: case-insensitive, and a town that is only a word prefix in the
	// title is still named.
	e = Event{Title: "folkfest hohnstein", StartTime: "2026-06-12T18:00:00Z", Location: &Location{Town: "Hohnstein"}}
	if got := eventPageTitle(e, "de"); strings.Contains(got, "– Hohnstein") {
		t.Errorf("lowercase town in title repeated: %q", got)
	}
	e = Event{Title: "Saalburgfest", StartTime: "2026-06-12T18:00:00Z", Location: &Location{Town: "Saal"}}
	if got := eventPageTitle(e, "de"); !strings.Contains(got, "– Saal") {
		t.Errorf("prefix collision suppressed the town: %q", got)
	}
}

// #1912: eventLabel uses the same check as eventPageTitle.
func TestEventLabelMentions(t *testing.T) {
	cases := []struct{ title, venue, want string }{
		{"Ball im Bürgerhaus", "Bürgerhaus", "Ball im Bürgerhaus"},
		{"ball im bürgerhaus", "Bürgerhaus", "ball im bürgerhaus"},
		{"Saalburgfest", "Saal", "Saalburgfest, Saal"},
		{"Tanzabend", "Saal", "Tanzabend, Saal"},
	}
	for _, c := range cases {
		e := Event{Title: c.title, Location: &Location{Location: c.venue}}
		if got := eventLabel(e); got != c.want {
			t.Errorf("eventLabel(%q, %q) = %q, want %q", c.title, c.venue, got, c.want)
		}
	}
}

func TestMentions(t *testing.T) {
	cases := []struct {
		hay, needle string
		want        bool
	}{
		{"Folkfest Hohnstein", "Hohnstein", true},
		{"folkfest hohnstein", "Hohnstein", true},
		{"Saalburgfest", "Saal", false},
		{"Kulturhaus Marburg", "Marburg", true},
		{"Bal (Köln)", "köln", true},
		{"Kölner Tanzabend", "Köln", false},
		{"Saalburg im Saal", "Saal", true}, // second occurrence is a word
		{"Bad Homburg Ball", "Bad Homburg", true},
		{"Tanz", "", false},
	}
	for _, c := range cases {
		if got := mentions(c.hay, c.needle); got != c.want {
			t.Errorf("mentions(%q, %q) = %v, want %v", c.hay, c.needle, got, c.want)
		}
	}
}

// #1919: an event with an unparseable start is dropped from the intro (as
// before) and leaves a Debug line to trace a "missing intro" report.
func TestNotEndedEventsLogsUnparseableStart(t *testing.T) {
	rec := logtest.Capture(t)
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	good := cityTestEvent(1, "Bal", "Saal", now.Add(24*time.Hour), now.Add(27*time.Hour))
	bad := Event{ID: 2, Title: "Broken", StartTime: "not-a-date"}

	got := notEndedEvents([]Event{good, bad}, now)
	if len(got) != 1 || got[0].ID != 1 {
		t.Fatalf("notEndedEvents = %+v, want only event 1", got)
	}
	dbg := rec.At(slog.LevelDebug)
	if len(dbg) != 1 || !strings.Contains(dbg[0], "event 2") || !strings.Contains(dbg[0], `"not-a-date"`) {
		t.Fatalf("want 1 Debug line naming event 2 and its start, got %q", dbg)
	}
}

// #1911: today/weekend are the calendar days of now's zone. Late Thursday
// evening in Los Angeles is already Friday in UTC: an event at Friday 01:00
// LA time is not "today" in LA, but belongs to the weekend.
func TestTodayAndWeekendInstanceZone(t *testing.T) {
	la, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Skipf("no tzdata: %v", err)
	}
	nowLA := time.Date(2026, 11, 26, 22, 0, 0, 0, la) // Thursday 22:00 LA = Friday 06:00 UTC
	ev := cityTestEvent(1, "Bal", "Saal",
		time.Date(2026, 11, 27, 1, 0, 0, 0, la), time.Date(2026, 11, 27, 4, 0, 0, 0, la))

	today, weekend := todayAndWeekend([]Event{ev}, nowLA)
	if len(today) != 0 {
		t.Errorf("Friday 01:00 is not today on Thursday evening in LA: %+v", today)
	}
	if len(weekend) != 1 {
		t.Errorf("Friday 01:00 belongs to the coming weekend: %+v", weekend)
	}

	// Control: read in UTC (the process-zone bug), it is "today".
	if today, _ := todayAndWeekend([]Event{ev}, nowLA.UTC()); len(today) != 1 {
		t.Errorf("control: in UTC it is the same day, got today=%+v", today)
	}
}
