package main

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestGroupFoldedFestivals covers the wp-dansal-derived folding rule (#1144):
// a location with an edition in the selected year keeps it; a location with
// none falls back to its single most recent edition from any year.
func TestGroupFoldedFestivals(t *testing.T) {
	events := []Event{
		{ID: 1, LocationID: intPtr(10), StartTime: "2026-07-10T10:00:00Z"}, // venue 10, in-year
		{ID: 2, LocationID: intPtr(10), StartTime: "2025-07-10T10:00:00Z"}, // venue 10, past (superseded)
		{ID: 3, LocationID: intPtr(20), StartTime: "2024-08-01T10:00:00Z"}, // venue 20, only past edition
		{ID: 4, LocationID: intPtr(20), StartTime: "2023-08-01T10:00:00Z"}, // venue 20, older past edition
		{ID: 5, LocationID: intPtr(30), StartTime: "2026-09-01T10:00:00Z"}, // venue 30, in-year
	}

	yearEvents, folded := groupFoldedFestivals(events, 2026)

	if len(yearEvents) != 2 {
		t.Fatalf("expected 2 year events, got %d: %+v", len(yearEvents), yearEvents)
	}
	gotIDs := map[int]bool{}
	for _, e := range yearEvents {
		gotIDs[e.ID] = true
	}
	if !gotIDs[1] || !gotIDs[5] {
		t.Errorf("expected year events to include IDs 1 and 5, got %+v", yearEvents)
	}

	if len(folded) != 1 {
		t.Fatalf("expected 1 folded event (venue 20's latest), got %d: %+v", len(folded), folded)
	}
	if folded[0].ID != 3 {
		t.Errorf("expected folded event to be the most recent edition (ID 3), got ID %d", folded[0].ID)
	}
}

// #1963: only editions before the selected year are folded — a venue whose
// only edition is later is not "not yet announced" for this year.
func TestGroupFoldedFestivalsIgnoresLaterEditions(t *testing.T) {
	events := []Event{
		{ID: 1, LocationID: intPtr(10), StartTime: "2027-07-10T10:00:00Z"}, // venue 10: only a later edition
		{ID: 2, LocationID: intPtr(20), StartTime: "2025-08-01T10:00:00Z"}, // venue 20: earlier ...
		{ID: 3, LocationID: intPtr(20), StartTime: "2027-08-01T10:00:00Z"}, // ... and later edition
	}
	yearEvents, folded := groupFoldedFestivals(events, 2026)
	if len(yearEvents) != 0 {
		t.Errorf("year events = %+v, want none", yearEvents)
	}
	if len(folded) != 1 || folded[0].ID != 2 {
		t.Fatalf("folded = %+v, want only venue 20's 2025 edition (ID 2)", folded)
	}
}

// TestGroupFoldedFestivalsSkipsMissingLocation ensures events with no
// location_id (which the map/calendar can't place anyway) don't panic and
// are simply excluded from both buckets.
func TestGroupFoldedFestivalsSkipsMissingLocation(t *testing.T) {
	events := []Event{
		{ID: 1, LocationID: nil, StartTime: "2026-07-10T10:00:00Z"},
	}
	yearEvents, folded := groupFoldedFestivals(events, 2026)
	if len(yearEvents) != 0 || len(folded) != 0 {
		t.Errorf("expected both buckets empty, got yearEvents=%+v folded=%+v", yearEvents, folded)
	}
}

// TestFestivalsFoldedTableNotFaded covers #1426: the "not yet scheduled"
// table used opacity:.75, which pushed its links and type badges below WCAG
// AA contrast. It must render without any opacity on the folded table.
func TestFestivalsFoldedTableNotFaded(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	siteCfg = newSiteSettingsCache(db)

	req := httptest.NewRequest(http.MethodGet, "/festivals", nil)
	rec := httptest.NewRecorder()
	renderTemplate(rec, loadTemplates().festivals, tmplData(req, &Config{Domain: "example.test"}, loadI18n(""), "test", FestivalsData{
		Year:         2026,
		FoldedEvents: []Event{{ID: 2745, Title: "Winneweh", StartTime: "2025-07-30T00:00:00+02:00", Tags: []string{"festival", "bal-folk"}}},
	}))
	body := rec.Body.String()
	if !strings.Contains(body, `class="event-table fest-folded"`) || !strings.Contains(body, "Winneweh") {
		t.Fatal("folded festivals table not rendered")
	}
	if regexp.MustCompile(`fest-folded[^{]*\{[^}]*opacity`).MatchString(body) {
		t.Error("folded festivals table is faded with opacity again — breaks WCAG contrast (#1426)")
	}
}

// #1961: countdown by calendar day in the instance zone.
func TestFestivalCountdown(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skip("no tzdata")
	}
	at := func(s string) time.Time {
		v, err := time.ParseInLocation("2006-01-02 15:04", s, berlin)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	now := at("2026-07-01 22:00")
	cases := []struct {
		name       string
		start, end time.Time
		kind       string
		days       int
	}{
		{"ended yesterday", at("2026-06-28 18:00"), at("2026-06-30 14:00"), "past", 0},
		{"running weekend", at("2026-06-30 18:00"), at("2026-07-02 14:00"), "running", 0},
		{"later today", at("2026-07-01 23:00"), at("2026-07-02 02:00"), "today", 0},
		{"tomorrow morning (2h away)", at("2026-07-02 00:30"), at("2026-07-02 18:00"), "tomorrow", 1},
		{"in 9 days", at("2026-07-10 18:00"), at("2026-07-12 14:00"), "days", 9},
		{"no end, started", at("2026-07-01 20:00"), time.Time{}, "past", 0},
		// Across the October DST change: still whole calendar days.
		{"across DST", at("2026-10-26 10:00"), at("2026-10-26 18:00"), "days", 117},
	}
	for _, c := range cases {
		kind, days := festivalCountdown(c.start, c.end, now)
		if kind != c.kind || days != c.days {
			t.Errorf("%s: got %s/%d, want %s/%d", c.name, kind, days, c.kind, c.days)
		}
	}
	// DST night itself: from the evening before the change to the next day.
	kind, days := festivalCountdown(at("2026-10-26 10:00"), at("2026-10-26 12:00"), at("2026-10-24 23:30"))
	if kind != "days" || days != 2 {
		t.Errorf("DST night: got %s/%d, want days/2", kind, days)
	}
}

// #1961: rows split around now; past rows only hidden when the year also
// has upcoming festivals.
func TestFestivalRowsAndToggle(t *testing.T) {
	strs := loadI18n("").Strings("en")
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	events := []Event{
		{ID: 1, StartTime: "2026-05-01T10:00:00Z", EndTime: "2026-05-03T10:00:00Z"}, // past
		{ID: 2, StartTime: "2026-06-30T10:00:00Z", EndTime: "2026-07-02T10:00:00Z"}, // running
		{ID: 3, StartTime: "2026-07-11T10:00:00Z", EndTime: "2026-07-12T10:00:00Z"}, // in 10 days
	}
	rows, past, upcoming := festivalRows(events, now, strs)
	if past != 1 || !upcoming {
		t.Fatalf("past=%d upcoming=%v, want 1/true", past, upcoming)
	}
	if !rows[0].Past || rows[0].Countdown != "" {
		t.Errorf("row 1 = %+v, want past without countdown", rows[0])
	}
	if rows[1].Countdown != strs.T("fest_countdown_running") || rows[2].Countdown != strs.TF("fest_countdown_days", 10) {
		t.Errorf("countdowns = %q, %q", rows[1].Countdown, rows[2].Countdown)
	}
	if !markPastRows(rows, past, upcoming) || !rows[0].Hidden || rows[0].RowClass != "fest-past" || rows[1].Hidden {
		t.Errorf("markPastRows: rows = %+v", rows)
	}

	// A past year: everything is over, nothing hidden, no toggle.
	old, past2, up2 := festivalRows(events[:1], now, strs)
	if markPastRows(old, past2, up2) || old[0].Hidden {
		t.Errorf("all-past year must show every row without a toggle")
	}
}

// #1961: the page renders the checkbox and hides past rows only with the
// toggle; countdown chips appear on upcoming rows.
func TestFestivalsPastToggleRender(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	siteCfg = newSiteSettingsCache(db)
	i18n := loadI18n("")
	strs := i18n.Strings("en")
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	events := []Event{
		{ID: 11, Title: "Spring Fest", StartTime: "2026-05-01T10:00:00Z", EndTime: "2026-05-03T10:00:00Z"},
		{ID: 12, Title: "Summer Fest", StartTime: "2026-07-11T10:00:00Z", EndTime: "2026-07-12T10:00:00Z"},
	}
	render := func(evs []Event) string {
		rows, past, up := festivalRows(evs, now, strs)
		show := markPastRows(rows, past, up)
		req := httptest.NewRequest(http.MethodGet, "/festivals?lang=en", nil)
		rec := httptest.NewRecorder()
		renderTemplate(rec, loadTemplates().festivals, tmplData(req, &Config{Domain: "example.test"}, i18n, "test", FestivalsData{
			Year: 2026, YearEvents: evs, Rows: rows, PastCount: past, ShowPastToggle: show,
		}))
		return rec.Body.String()
	}

	body := render(events)
	if !strings.Contains(body, `id="fest-show-past"`) || !strings.Contains(body, strs.TF("festivals_show_past", 1)) {
		t.Error("checkbox with past count missing")
	}
	if !regexp.MustCompile(`class="event-row fest-past"\s+hidden`).MatchString(body) {
		t.Error("past row not rendered hidden with class fest-past")
	}
	if !strings.Contains(body, `fest-cd-days">`+strs.TF("fest_countdown_days", 10)+`<`) {
		t.Error("countdown chip missing on the upcoming row")
	}

	body = render(events[:1]) // only past: no toggle, row visible
	if strings.Contains(body, `id="fest-show-past"`) || strings.Contains(body, `class="event-row fest-past"`) {
		t.Error("all-past year must render without toggle and without hidden rows")
	}
}
