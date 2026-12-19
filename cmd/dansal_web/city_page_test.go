package main

import (
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ademant/dansal/internal/logging/logtest"
)

// TestCityPageNoUpcomingNearbyHint covers #1506: a town with no upcoming
// events renders 200 with city_no_upcoming + the #1436 nearby-radius hint,
// plus its recent past events shown directly (not behind the "show past
// events" button), instead of the search_no_results dead end.
func TestCityPageNoUpcomingNearbyHint(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	siteCfg = newSiteSettingsCache(db)

	tmpls := loadTemplates()
	i18n := loadI18n("")
	cfg := &Config{Domain: "example.test"}
	req := httptest.NewRequest(http.MethodGet, "/city/erding", nil)
	req.Header.Set("Accept-Language", "en")

	lat, lon := 48.3, 11.9
	data := CityData{
		City: City{Town: "Erding", Slug: "erding", Latitude: &lat, Longitude: &lon},
		PastEvents: []Event{
			{ID: 900, Title: "Sommerfest", StartTime: "2025-07-03T19:00:00Z"},
		},
		PastEventsTotal: 7,
		NearbyHint: &NearbyHint{
			Count: 4, RadiusKm: 100,
			SearchURL: "/search?from=2026-10-06&label=Erding&lat=48.3&lng=11.9&radius=100&to=2027-01-06",
		},
	}
	rec := httptest.NewRecorder()
	renderTemplate(rec, tmpls.city, tmplData(req, cfg, i18n, "Balfolk in Erding", data))
	body, _ := io.ReadAll(rec.Body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, body)
	}

	for _, want := range []string{
		"No upcoming events in Erding.",
		"4 event(s) within 100 km",
		"Sommerfest",
		"7 event(s) here",
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("no-upcoming render missing %q, body tail: %s", want, body[max(0, len(body)-600):])
		}
	}
	// The dead-end fallback this replaces must be gone — "search_no_results"
	// was never defined in i18n.yaml, so it rendered as the bare key name.
	if strings.Contains(string(body), "search_no_results") {
		t.Error("should not fall back to the undefined search_no_results key")
	}
	// Past events must render directly, not behind the on-demand button.
	if strings.Contains(string(body), `id="city-past-check"`) {
		t.Error("should not show the include-past checkbox when there are no upcoming events")
	}
}

// TestCityPageUpcomingKeepsPastEventsCheckbox covers the upcoming case: a
// town with upcoming events keeps the event list and offers past events
// behind an include-past checkbox (#1506 only changes the no-upcoming path).
func TestCityPageUpcomingKeepsPastEventsCheckbox(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	siteCfg = newSiteSettingsCache(db)

	tmpls := loadTemplates()
	i18n := loadI18n("")
	cfg := &Config{Domain: "example.test"}
	req := httptest.NewRequest(http.MethodGet, "/city/koeln", nil)
	req.Header.Set("Accept-Language", "en")

	data := CityData{
		City:   City{Town: "Köln", Slug: "koeln"},
		Events: []Event{{ID: 500, Title: "Herbstball", StartTime: "2033-05-18T03:33:20Z"}},
	}
	rec := httptest.NewRecorder()
	renderTemplate(rec, tmpls.city, tmplData(req, cfg, i18n, "Balfolk in Köln", data))
	body, _ := io.ReadAll(rec.Body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, body)
	}
	// #1675: the past-events button became an include-past checkbox that
	// reloads the page, and the Events tab stays open after the reload.
	for _, want := range []string{
		`id="city-past-check"`,
		`name="include_past" value="true"`,
		`<input type="hidden" name="tab" value="events">`,
		`<div class="mtab-panel" data-tab="calendar">`,
		"Herbstball",
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("upcoming city page missing %q", want)
		}
	}
}

// TestCityMapTabEmptyWithoutPoints covers #1680: a city whose events have no
// coordinates has GeoJSON "[]", which is truthy as a string. Its Map tab must
// still be marked empty.
func TestCityMapTabEmptyWithoutPoints(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	siteCfg = newSiteSettingsCache(db)

	tmpls := loadTemplates()
	i18n := loadI18n("")
	cfg := &Config{Domain: "example.test"}
	req := httptest.NewRequest(http.MethodGet, "/city/koeln", nil)
	req.Header.Set("Accept-Language", "en")

	render := func(data CityData) string {
		rec := httptest.NewRecorder()
		renderTemplate(rec, tmpls.city, tmplData(req, cfg, i18n, "Balfolk in Köln", data))
		body, _ := io.ReadAll(rec.Body)
		return string(body)
	}

	noPoints := render(CityData{
		City:    City{Town: "Köln", Slug: "koeln"},
		Events:  []Event{{ID: 500, Title: "Herbstball", StartTime: "2033-05-18T03:33:20Z"}},
		GeoJSON: "[]",
	})
	if !strings.Contains(noPoints, `class="mtab is-empty" data-tab="map"`) {
		t.Error("map tab must be empty when GeoJSON has no points")
	}

	withPoints := render(CityData{
		City:    City{Town: "Köln", Slug: "koeln"},
		Events:  []Event{{ID: 500, Title: "Herbstball", StartTime: "2033-05-18T03:33:20Z"}},
		GeoJSON: `[{"id":500,"lat":50.9,"lng":6.9}]`,
	})
	if strings.Contains(withPoints, `class="mtab is-empty" data-tab="map"`) {
		t.Error("map tab must not be empty when GeoJSON has points")
	}
}

// TestCityPageIntro covers #1891: the "Today" and "This weekend" sections,
// the intro lines and the organisation links render; an empty section is
// left out.
func TestCityPageIntro(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	siteCfg = newSiteSettingsCache(db)

	tmpls := loadTemplates()
	i18n := loadI18n("")
	cfg := &Config{Domain: "example.test"}
	req := httptest.NewRequest(http.MethodGet, "/city/koeln", nil)
	req.Header.Set("Accept-Language", "en")

	ev := Event{ID: 5, Title: "Saturday Ball", StartTime: "2026-11-28T19:00:00Z", Location: &Location{ID: 9, Location: "Bürgerhaus", Town: "Köln"}}
	data := CityData{
		City:   City{Town: "Köln", Slug: "koeln"},
		Events: []Event{ev},
		Intro: CityIntro{
			Weekend:    []Event{ev},
			SoonCount:  1,
			Orgs:       []cityOrgRef{{Name: "Folkclub Köln", Slug: "folkclub-koeln"}},
			Venues:     []string{"Bürgerhaus"},
			AgendaURL:  "/agenda?location=9",
			HasContent: true,
		},
	}
	rec := httptest.NewRecorder()
	renderTemplate(rec, tmpls.city, tmplData(req, cfg, i18n, "Balfolk in Köln", data))
	html, _ := io.ReadAll(rec.Body)
	body := string(html)
	if strings.Contains(body, "template error") {
		t.Fatalf("template error: %s", body[max(0, len(body)-400):])
	}
	for _, want := range []string{
		"This weekend",
		"Events in the next three months: 1",
		`<a href="/org/folkclub-koeln">Folkclub Köln</a>`,
		"Bürgerhaus",
		`href="/agenda?location=9"`,
		"Agenda for Köln",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("city page missing %q", want)
		}
	}
	if strings.Contains(body, `<h2 class="city-soon-title">Today</h2>`) {
		t.Error("empty Today section must be left out")
	}
}

// TestCityHubOrgFetchFailureIsLoggedPageStillRenders covers #1913: when the
// organisations can't be loaded, the city page still renders (organisations
// are optional), and the failure is logged instead of silently dropped.
func TestCityHubOrgFetchFailureIsLoggedPageStillRenders(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	siteCfg = newSiteSettingsCache(db)

	start := time.Now().Add(72 * time.Hour).UTC().Format(time.RFC3339)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/locations/cities":
			io.WriteString(w, `[{"town":"Testville","slug":"testville","event_count":1,"org_ids":[5]}]`)
		case "/api/v1/events":
			io.WriteString(w, `[{"id":1,"title":"Bal de Testville","start_time":"`+start+`","is_published":true}]`)
		case "/api/v1/organizations":
			http.Error(w, `{"error":"Internal server error"}`, http.StatusInternalServerError)
		default:
			io.WriteString(w, `[]`)
		}
	}))
	defer api.Close()

	rec := logtest.Capture(t)
	h := cityHubHandler(&Config{Domain: "example.test"}, loadTemplates(), nil,
		&DansalClient{BaseURL: api.URL, HTTP: api.Client()}, loadI18n(""))
	req := httptest.NewRequest(http.MethodGet, "/city/testville", nil)
	req.SetPathValue("slug", "testville")
	req.Header.Set("Accept-Language", "en")
	rr := httptest.NewRecorder()
	h(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %.300s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "Bal de Testville") {
		t.Error("city page should still list its events")
	}
	if len(rec.Containing(`city "Testville": could not load organisations`)) == 0 {
		t.Errorf("organisation fetch failure not logged; got %v", rec.Records())
	}
}

// TestCityPageIntroListsUseAnd covers #1915: the organisation and venue
// lists in the intro are joined with the language's "and", like the
// descriptions, and organisation names stay escaped inside their links.
func TestCityPageIntroListsUseAnd(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	siteCfg = newSiteSettingsCache(db)

	req := httptest.NewRequest(http.MethodGet, "/city/koeln", nil)
	req.Header.Set("Accept-Language", "de")
	data := CityData{
		City: City{Town: "Köln", Slug: "koeln"},
		Intro: CityIntro{
			Orgs: []cityOrgRef{
				{Name: "Alpha", Slug: "alpha"},
				{Name: "Beta & Co", Slug: "beta"},
				{Name: "<Gamma>", Slug: "gamma"},
			},
			Venues:     []string{"Saal", "Kneipe", "Hof"},
			HasContent: true,
		},
	}
	rec := httptest.NewRecorder()
	renderTemplate(rec, loadTemplates().city, tmplData(req, &Config{Domain: "example.test"}, loadI18n(""), "Balfolk in Köln", data))
	body := rec.Body.String()
	for _, want := range []string{
		`<a href="/org/alpha">Alpha</a>, <a href="/org/beta">Beta &amp; Co</a> und <a href="/org/gamma">&lt;Gamma&gt;</a>`,
		"Saal, Kneipe und Hof",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("city intro missing %q", want)
		}
	}
}

// TestCityHubOrgCountWithoutOrgIDs covers #1915: a city whose API entry
// counts organisations but lists no org_ids renders without organisation
// links in the intro.
func TestCityHubOrgCountWithoutOrgIDs(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	siteCfg = newSiteSettingsCache(db)

	start := time.Now().Add(72 * time.Hour).UTC().Format(time.RFC3339)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/locations/cities":
			io.WriteString(w, `[{"town":"Testville","slug":"testville","event_count":1,"org_count":2}]`)
		case "/api/v1/events":
			io.WriteString(w, `[{"id":1,"title":"Bal de Testville","start_time":"`+start+`","is_published":true}]`)
		case "/api/v1/organizations":
			io.WriteString(w, `[{"id":5,"name":"Folkclub"}]`)
		default:
			io.WriteString(w, `[]`)
		}
	}))
	defer api.Close()

	h := cityHubHandler(&Config{Domain: "example.test"}, loadTemplates(), nil,
		&DansalClient{BaseURL: api.URL, HTTP: api.Client()}, loadI18n(""))
	req := httptest.NewRequest(http.MethodGet, "/city/testville", nil)
	req.SetPathValue("slug", "testville")
	req.Header.Set("Accept-Language", "en")
	rr := httptest.NewRecorder()
	h(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %.300s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	if !strings.Contains(body, "Bal de Testville") {
		t.Error("city page should list its events")
	}
	if strings.Contains(body, `href="/org/`) {
		t.Error("no organisation links expected without org_ids")
	}
}
