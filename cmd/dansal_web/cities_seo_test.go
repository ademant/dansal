package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"html/template"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// #1588: the cities page order, day counts, ItemList, the city meta description,
// the banner fallback, and a render of the page.

var testNow = time.Date(2026, 10, 23, 10, 0, 0, 0, time.Local)

func TestCityTilesOrder(t *testing.T) {
	cities := []City{
		{Town: "Bonn", LocationCount: 2},
		{Town: "Köln", EventCount: 3, NextEventStart: "2026-10-26T19:00:00+02:00"},
		{Town: "Berlin", EventCount: 1, NextEventStart: "2026-10-24T20:00:00+02:00"},
		{Town: "Aachen"},
	}
	tiles := cityTiles(cities, testNow)
	var got []string
	for _, tl := range tiles {
		got = append(got, tl.Town)
	}
	want := []string{"Berlin", "Köln", "Aachen", "Bonn"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("order = %v, want %v", got, want)
	}
	if tiles[0].NextDays != 1 || tiles[1].NextDays != 3 {
		t.Errorf("NextDays = %d,%d, want 1,3", tiles[0].NextDays, tiles[1].NextDays)
	}
	if tiles[2].HasNext || tiles[3].HasNext {
		t.Error("cities without a future event must not report a next event")
	}
}

func TestCalendarDaysBetween(t *testing.T) {
	for _, tc := range []struct {
		at   string
		want int
	}{
		{"2026-10-23T20:00:00+02:00", 0},
		{"2026-10-24T08:00:00+02:00", 1},
		{"2026-10-26T19:00:00+02:00", 3},
	} {
		at, _ := time.Parse(time.RFC3339, tc.at)
		if got := calendarDaysBetween(testNow, at); got != tc.want {
			t.Errorf("days to %s = %d, want %d", tc.at, got, tc.want)
		}
	}
}

func TestItemListJSON(t *testing.T) {
	if got := itemListJSON(nil); got != "" {
		t.Errorf("empty list rendered %q, want nothing", got)
	}
	out := string(itemListJSON([]listItem{{Name: "Bonn", URL: "https://example.test/city/bonn"}}))
	var doc struct {
		Type     string `json:"@type"`
		Elements []struct {
			Position int    `json:"position"`
			Name     string `json:"name"`
			URL      string `json:"url"`
		} `json:"itemListElement"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("ItemList is not valid JSON: %v", err)
	}
	if doc.Type != "ItemList" || len(doc.Elements) != 1 || doc.Elements[0].Position != 1 || doc.Elements[0].URL != "https://example.test/city/bonn" {
		t.Errorf("ItemList = %s", out)
	}
}

// TestCityMetaDescription: a city without dates says so, never with a
// count of organisations or venues (#2227).
func TestCityMetaDescription(t *testing.T) {
	i18n := loadI18n("")
	got := i18n.Strings("de").TF("city_desc_none", "Bonn")
	if want := "Balfolk in Bonn: noch keine neuen Termine"; got != want {
		t.Errorf("city_desc_none = %q, want %q", got, want)
	}
}

func TestCityBannerFallsBackToSiteBanner(t *testing.T) {
	two := 2
	for _, c := range []City{
		{Town: "Köln", OrgCount: 0},
		{Town: "Bonn", OrgCount: 2, SingleOrgID: &two},
	} {
		// client is not used on these paths, so nil is safe.
		if got := cityBanner(context.Background(), nil, c); got != "/banner.avif" {
			t.Errorf("%s: banner = %q, want the site banner", c.Town, got)
		}
	}
}

func TestCitiesPageRenders(t *testing.T) {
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
	cities := []City{
		{Town: "Köln", EventCount: 3, NextEventStart: "2026-10-26T19:00:00+02:00"},
		{Town: "Bonn"},
	}
	tiles := cityTiles(cities, testNow)
	items := []listItem{{Name: "Köln", URL: "https://example.test/city/koeln"}}

	req := httptest.NewRequest(http.MethodGet, "/cities", nil)
	rec := httptest.NewRecorder()
	renderTemplate(rec, tmpls.cities, tmplData(req, cfg, i18n, "Städte", CitiesData{
		Tiles:        tiles,
		MapJSON:      template.JS("[]"),
		ItemListJSON: itemListJSON(items),
	}))
	body, _ := io.ReadAll(rec.Body)
	html := string(body)
	if strings.Contains(html, "template error") {
		t.Fatalf("template execution error: %s", html[max(0, len(html)-300):])
	}
	for _, want := range []string{
		`data-cities-sort="alpha"`,
		`class="city-card city-card-empty" data-name="Bonn"`,
		`"@type":"ItemList"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("cities page missing %s", want)
		}
	}
	if strings.Contains(html, "Bonn") && strings.Index(html, `data-name="Köln"`) > strings.Index(html, `data-name="Bonn"`) {
		t.Error("the city with a future event must come before the one without")
	}
}

// #1911: calendar days are counted in the zone of now. An event at 01:00 on
// the 27th in Los Angeles, seen at 22:00 on the 26th there, is tomorrow;
// the same instants read in UTC (06:00 and 09:00 on the 27th) would call
// it today.
func TestCityTilesUseInstanceZone(t *testing.T) {
	la, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Skipf("no tzdata: %v", err)
	}
	nowLA := time.Date(2026, 11, 26, 22, 0, 0, 0, la)
	ev := "2026-11-27T09:00:00Z" // 01:00 on the 27th in LA

	tiles := cityTiles([]City{{Town: "Testville", Slug: "testville", NextEventStart: ev}}, nowLA)
	if len(tiles) != 1 || !tiles[0].HasNext || tiles[0].NextDays != 1 {
		t.Fatalf("in LA the event is tomorrow, got %+v", tiles)
	}
	if got := calendarDaysBetween(nowLA.UTC(), mustParse(t, ev)); got != 0 {
		t.Fatalf("control: in UTC the same instants are the same day, got %d", got)
	}
}

// parseTime is the one parser (#1911): it also takes the naive layouts
// parseEventStart rejected, and still rejects "".
func TestCityTilesAcceptAllEventTimeLayouts(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	tiles := cityTiles([]City{
		{Town: "A", NextEventStart: "2026-11-28T19:00:00"},
		{Town: "B", NextEventStart: ""},
	}, now)
	if !tiles[0].HasNext || tiles[0].Town != "A" || tiles[0].NextDays != 2 {
		t.Errorf("naive timestamp not parsed: %+v", tiles[0])
	}
	if tiles[1].HasNext {
		t.Errorf("empty start should have no next event: %+v", tiles[1])
	}
}

func mustParse(t *testing.T, s string) time.Time {
	t.Helper()
	v, ok := parseTime(s)
	if !ok {
		t.Fatalf("parse %q", s)
	}
	return v
}

// #1911: the web takes the instance zone from /api/v1/info and falls back to
// the process zone when the API doesn't report one (older API) or names one
// it can't load.
func TestInstanceLocationFromServiceInfo(t *testing.T) {
	for _, tc := range []struct {
		tz   string
		want string
	}{
		{"America/Los_Angeles", "America/Los_Angeles"},
		{"", time.Local.String()},
		{"Not/AZone", time.Local.String()},
	} {
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"service": "dansal", "timezone": tc.tz})
		}))
		c := &DansalClient{BaseURL: api.URL, HTTP: api.Client()}
		if got := c.InstanceLocation(context.Background()).String(); got != tc.want {
			t.Errorf("timezone %q: location = %q, want %q", tc.tz, got, tc.want)
		}
		if tc.tz == "America/Los_Angeles" {
			info, err := c.GetServiceInfo(context.Background())
			if err != nil || info.Timezone != tc.tz {
				t.Errorf("DansalInfo.Timezone = %q (err %v), want %q", info.Timezone, err, tc.tz)
			}
			if got := c.InstanceNow(context.Background()).Location().String(); got != tc.tz {
				t.Errorf("InstanceNow zone = %q, want %q", got, tc.tz)
			}
		}
		api.Close()
	}
}
