package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

// displayTestAPI fakes the API calls /display makes. /api/v1/events returns
// every event (the handler filters again in Go); the last events query is
// kept for assertions.
func displayTestAPI(t *testing.T) (*DansalClient, *url.Values) {
	t.Helper()
	now := time.Now()
	ts := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }
	f := func(v float64) *float64 { return &v }
	i := func(v int) *int { return &v }
	leipzig := &Location{ID: 10, Location: "Kulturhaus", Town: "Leipzig", Latitude: f(51.34), Longitude: f(12.37)}
	room := &Location{ID: 11, Location: "Saal 2", Town: "Leipzig", Latitude: f(51.34), Longitude: f(12.37), ParentID: i(10)}
	berlin := &Location{ID: 20, Location: "Tanzhalle", Town: "Berlin", Latitude: f(52.52), Longitude: f(13.40)}
	events := []Event{
		{ID: 1, Title: "Ball in Leipzig", Description: "**Live** music with a band that plays all night long. " + strings.Repeat("More text. ", 30), StartTime: ts(24 * time.Hour), EndTime: ts(28 * time.Hour), IsPublished: true, OrganizationID: i(1), LocationID: i(10), Location: leipzig, Tags: []string{"bal-folk"}, ImageURL: "/api/v1/images/1"},
		{ID: 2, Title: "Concert in room 2", StartTime: ts(48 * time.Hour), EndTime: ts(50 * time.Hour), IsPublished: true, IsCancelled: true, OrganizationID: i(2), LocationID: i(11), Location: room, Tags: []string{"concert"}},
		{ID: 3, Title: "Festival in Berlin", StartTime: ts(40 * 24 * time.Hour), EndTime: ts(42 * 24 * time.Hour), IsPublished: true, OrganizationID: i(1), LocationID: i(20), Location: berlin, Tags: []string{"festival"}, SeriesImageURL: "/api/v1/series-images/7"},
		{ID: 4, Title: "Over", StartTime: ts(-30 * time.Hour), EndTime: ts(-26 * time.Hour), IsPublished: true, OrganizationID: i(1), LocationID: i(10), Location: leipzig},
	}
	var last url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/events":
			last = r.URL.Query()
			json.NewEncoder(w).Encode(events)
		case r.URL.Path == "/api/v1/organizations":
			json.NewEncoder(w).Encode([]Organization{{ID: 1, Name: "Org One"}, {ID: 2, Name: "Zweite Gruppe", ActorName: "zwei"}})
		case r.URL.Path == "/api/v1/locations":
			l := *leipzig
			l.Children = []Location{*room}
			json.NewEncoder(w).Encode([]Location{l, *room, *berlin})
		case r.URL.Path == "/api/v1/tags":
			json.NewEncoder(w).Encode([]Tag{
				{Slug: "bal-folk", Name: "Bal folk", Category: "format", Emoji: "💃", Color: "#1a6eb5"},
				{Slug: "concert", Name: "Concert", Category: "format", Emoji: "🎵"},
				{Slug: "festival", Name: "Festival", Category: "format"},
			})
		default:
			w.Write([]byte("[]"))
		}
	}))
	t.Cleanup(srv.Close)
	return &DansalClient{BaseURL: srv.URL, HTTP: srv.Client()}, &last
}

func displayIDs(items []displayItem) []int {
	var ids []int
	for _, it := range items {
		ids = append(ids, it.ID)
	}
	return ids
}

func TestDisplayFilters(t *testing.T) {
	client, last := displayTestAPI(t)
	cfg := &Config{Domain: "example.org"}
	i18n := loadI18n("")
	h := displayEventsHandler(cfg, displayDB{}, client, i18n)

	get := func(q string) []displayItem {
		t.Helper()
		rec := httptest.NewRecorder()
		h(rec, httptest.NewRequest("GET", "/display/events.json?"+q, nil))
		if rec.Code != 200 {
			t.Fatalf("%s: status %d", q, rec.Code)
		}
		if !strings.Contains(rec.Header().Get("X-Robots-Tag"), "noindex") {
			t.Errorf("%s: no noindex", q)
		}
		var items []displayItem
		if err := json.Unmarshal(rec.Body.Bytes(), &items); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return items
	}
	for _, c := range []struct {
		q    string
		want []int
	}{
		{"", []int{1, 2}},                         // 30 days, ended event gone
		{"days=60", []int{1, 2, 3}},               // window
		{"org=org-one", []int{1}},                 // name-derived slug
		{"org=org-one&days=60", []int{1, 3}},      //
		{"org=zwei&org=org-one", []int{1, 2}},     // repeatable, actor_name slug
		{"org=nobody", nil},                       // unknown org: nothing
		{"tag=concert", []int{2}},                 //
		{"tag=bal-folk&tag=concert", []int{1, 2}}, // any of
		{"location=10", []int{1, 2}},              // venue incl. its room
		{"location=11", []int{2}},                 // the room alone
		{"town=leipzig&radius=20&days=60", []int{1, 2}},
		{"town=Nowhere", nil}, // unknown town: nothing, not everything
		{"lat=52.52&lon=13.40&radius=10&days=60", []int{3}},
	} {
		if got := displayIDs(get(c.q)); !slices.Equal(got, c.want) {
			t.Errorf("%q: got %v, want %v", c.q, got, c.want)
		}
	}

	// Single org and location go to the API as filters too.
	get("org=org-one&location=10")
	if last.Get("organization_id") != "1" || last.Get("location_id") != "10,11" || last.Get("is_published") != "true" {
		t.Errorf("api query: %v", *last)
	}

	items := get("days=60")
	if items[0].URL != "https://example.org/events/1" {
		t.Errorf("qr url %q", items[0].URL)
	}
	if !items[1].Cancelled || items[0].Cancelled {
		t.Errorf("cancelled flags: %v %v", items[0].Cancelled, items[1].Cancelled)
	}
	if items[0].Image != "/api/v1/images/1" || items[1].Image != "/api/v1/event-banner/2" || items[2].Image != "/api/v1/series-images/7" {
		t.Errorf("images: %q %q %q", items[0].Image, items[1].Image, items[2].Image)
	}
	if ex := items[0].Excerpt; strings.Contains(ex, "**") || len([]rune(ex)) > displayExcerptLen+1 || !strings.HasPrefix(ex, "Live music") {
		t.Errorf("excerpt %q", ex)
	}
	if len(items[0].Tags) != 1 || items[0].Tags[0].Color != "#1a6eb5" || items[0].Tags[0].Emoji != "💃" {
		t.Errorf("tags %+v", items[0].Tags)
	}
	if items[0].Venue != "Kulturhaus, Leipzig" || items[0].Day == "" || !strings.Contains(items[0].Time, "–") {
		t.Errorf("venue/day/time %q %q %q", items[0].Venue, items[0].Day, items[0].Time)
	}
}

func TestDisplayPage(t *testing.T) {
	client, _ := displayTestAPI(t)
	db := initDB(":memory:")
	t.Cleanup(func() { db.Close() })
	oldSite := siteCfg
	t.Cleanup(func() { siteCfg = oldSite })
	siteCfg = newSiteSettingsCache(db)
	cfg := &Config{Domain: "example.org", DarkMode: "auto"}
	i18n := loadI18n("")
	h := displayHandler(cfg, loadTemplates(), displayDB{}, client, i18n)
	get := func(q string) (*httptest.ResponseRecorder, string) {
		rec := httptest.NewRecorder()
		h(rec, httptest.NewRequest("GET", "/display?"+q, nil))
		if rec.Code != 200 {
			t.Fatalf("%s: status %d: %s", q, rec.Code, rec.Body.String())
		}
		return rec, rec.Body.String()
	}

	rec, body := get("org=org-one&lang=en&seconds=12")
	if !strings.Contains(rec.Header().Get("X-Robots-Tag"), "noindex") || !strings.Contains(body, `<meta name="robots" content="noindex, nofollow">`) {
		t.Error("page not noindex")
	}
	for _, want := range []string{
		`data-mode="rotate"`, `data-seconds="12"`,
		`data-feed="/display/events.json?org=org-one&amp;lang=en&amp;seconds=12"`,
		`"url":"https://example.org/events/1"`, // the QR target, in the JSON blob
		`/static/qrcode.min.js`, `/static/display.js`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %s", want)
		}
	}
	if strings.Contains(body, `<p class="d-empty">`) {
		t.Error("empty state shown with events")
	}
	if strings.Contains(body, `style="`) {
		t.Error("inline style attribute")
	}

	_, body = get("mode=list&theme=dark")
	if !strings.Contains(body, `data-mode="list"`) || !strings.Contains(body, `<html lang="de" class="dark">`) {
		t.Error("list mode / dark theme not set")
	}

	_, body = get("org=nobody&lang=en")
	if !strings.Contains(body, `<p class="d-empty">No upcoming events</p>`) {
		t.Error("no empty state")
	}
}
