package main

import (
	"html/template"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestEventFill(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	future := "2027-01-15T20:00:00Z"
	org, loc := 3, 7
	complete := func() Event {
		return Event{
			Title: "Bal", StartTime: future, LocationID: &loc, Tags: []string{"bal-folk"},
			Description: "Nice", URL: "https://example.org", ContactEmail: "a@example.org",
			OrganizationID: &org, SuggesterEmail: "s@example.org",
		}
	}
	type want struct {
		level   string
		percent int
		notes   []string
	}
	cases := []struct {
		name string
		ev   func() Event
		want want
	}{
		{"key details complete", complete, want{"green", 8 * 100 / 14, nil}},
		{"organizer missing on the admin side", func() Event { e := complete(); e.OrganizationID = nil; return e },
			want{"yellow", 7 * 100 / 14, []string{"fill_item_organizer"}}},
		{"description and contact missing", func() Event { e := complete(); e.Description, e.ContactEmail = "", ""; return e },
			want{"yellow", 6 * 100 / 14, []string{"fill_item_description", "fill_item_contact"}}},
		{"no date", func() Event { e := complete(); e.StartTime = ""; return e },
			want{"red", 7 * 100 / 14, []string{"fill_item_date"}}},
		{"no date but a timetable: still red, percentage up", func() Event {
			e := complete()
			e.StartTime = ""
			e.Timetable = []TimetableEntry{{Title: "Bal"}}
			return e
		}, want{"red", 8 * 100 / 14, []string{"fill_item_date"}}},
		{"venue check open, duplicate review, past date", func() Event {
			e := complete()
			e.StartTime = "2026-12-01T20:00:00Z"
			e.VenueUnchecked, e.NeedsDuplicateReview = true, true
			return e
		}, want{"red", 8 * 100 / 14, []string{"fill_block_past", "fill_block_venue", "fill_block_duplicate"}}},
		{"everything", func() Event {
			e := complete()
			e.ImageURL = "/x.avif"
			e.Musicians = []Musician{{ID: 1}}
			e.DanceNames = []string{"Scottish"}
			e.Pricing = &Pricing{Type: "free"}
			e.Timetable = []TimetableEntry{{Title: "Bal"}}
			e.Food = "sold"
			return e
		}, want{"green", 100, nil}},
		{"pricing none does not count", func() Event { e := complete(); e.Pricing = &Pricing{Type: "none"}; return e },
			want{"green", 8 * 100 / 14, nil}},
	}
	for _, c := range cases {
		ev := c.ev()
		got := eventFill(&ev, now)
		if got.Level != c.want.level || got.Percent != c.want.percent || !reflect.DeepEqual(got.Notes, c.want.notes) {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}

	ev := complete()
	ev.IsPublished = true
	if suggestionFill(&ev, now) != nil {
		t.Errorf("a published event gets an indicator")
	}
	ev = complete()
	ev.SuggesterEmail = ""
	if suggestionFill(&ev, now) != nil {
		t.Errorf("an event that is no suggestion gets an indicator")
	}
}

// The partial shows colour and text: percentage plus the named items.
func TestFillMeterPartial(t *testing.T) {
	tmpls, i18n, _ := mergePageSetup(t)
	var b strings.Builder
	tm := template.Must(tmpls.adminEvents.Clone())
	tm = template.Must(tm.New("t").Parse(`{{template "fill-meter" (dict "F" .F "S" .S)}}`))
	strs := i18n.Strings("en")
	if err := tm.ExecuteTemplate(&b, "t", map[string]any{
		"F": &FillState{Percent: 57, Level: "yellow", Notes: []string{"fill_item_organizer", "fill_item_website"}},
		"S": strs,
	}); err != nil {
		t.Fatal(err)
	}
	html := b.String()
	for _, w := range []string{`class="fill-indicator fill-yellow"`, `value="57"`, `57% · missing: organiser, website`} {
		if !strings.Contains(html, w) {
			t.Errorf("partial lacks %q:\n%s", w, html)
		}
	}
}
