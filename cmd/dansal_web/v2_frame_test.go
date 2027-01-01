package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// v2Config is a main domain plus one v2 second domain (#2283/#2284).
func v2Config(t *testing.T) *Config {
	t.Helper()
	guideTestSetup(t, nil)
	cfg := &Config{Domain: "main.example", UIVariants: map[string]string{"alt.example": "v2"}, CommunityURL: "https://social.example/"}
	if err := cfg.validateUIVariants(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestWordmarkParts(t *testing.T) {
	for in, want := range map[string][2]string{
		"https://balfolk.jetzt":      {"balfolk", ".jetzt"},
		"https://www.balfolk.today":  {"balfolk", ".today"},
		"https://events.example.org": {"events", ".example.org"},
		"https://localhost":          {"localhost", ""},
	} {
		n, tld := wordmarkParts(in)
		if n != want[0] || tld != want[1] {
			t.Errorf("wordmarkParts(%q) = %q, %q; want %q, %q", in, n, tld, want[0], want[1])
		}
	}
	if got := communityName(&Config{CommunityURL: "https://www.social.example/about"}); got != "social.example" {
		t.Errorf("communityName = %q", got)
	}
}

// A v2-host request renders the v2 frame; the main domain keeps v1 (#2284).
func TestV2FrameHelpPage(t *testing.T) {
	cfg := v2Config(t)
	h := uiVariantMiddleware(cfg)(helpHandler(cfg, loadTemplates(), loadI18n(""), newHelpSystem("")))
	get := func(host string) string {
		rec := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/help?lang=de", nil)
		r.Host = host
		h.ServeHTTP(rec, r)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d", host, rec.Code)
		}
		return rec.Body.String()
	}
	alt := get("alt.example")
	for _, want := range []string{
		`class="v2`, `/static/v2/v2.css`, `/static/v2/v2.js`, `class="v2-header"`,
		`alt<span class="v2-brand-tld">.example</span>`, `<img class="v2-logo" src="/logo.avif" alt=""`,
		`<link rel="canonical" href="https://main.example/help">`,
		`class="footer-alt-view"`, `href="https://social.example/"`,
		`id="v2-dialog"`, `aria-current="page"`, `id="form-check-msgs"`,
	} {
		if !strings.Contains(alt, want) {
			t.Errorf("v2 help page lacks %q", want)
		}
	}
	if strings.Contains(alt, "/static/base.css") {
		t.Error("v2 page links the v1 stylesheet")
	}
	main := get("main.example")
	if strings.Contains(main, "/static/v2/") || !strings.Contains(main, "/static/base.css") {
		t.Error("main domain no longer renders v1")
	}
}

// Every v2 asset is served with its type; fonts are long-cached.
func TestV2StaticAssets(t *testing.T) {
	for file, ctype := range map[string]string{
		"v2.css": "text/css", "v2.js": "application/javascript",
		"fonts/inter-latin-wght-normal.woff2": "font/woff2", "fonts/fraunces-latin-opsz-normal.woff2": "font/woff2",
		"fonts/OFL-Inter.txt": "text/plain",
	} {
		mux := http.NewServeMux()
		registerStaticAssets(mux)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/static/v2/"+file, nil))
		if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), ctype) || rec.Body.Len() == 0 {
			t.Errorf("%s: %d %q (%d bytes)", file, rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
		}
	}
	mux := http.NewServeMux()
	registerStaticAssets(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/static/v2/nope.css", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown asset: %d", rec.Code)
	}
}

// v2Render runs render on a request to the v2 host (alt.example) through the
// variant middleware and returns the body.
func v2Render(t *testing.T, cfg *Config, target string, render func(w http.ResponseWriter, r *http.Request)) string {
	t.Helper()
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, target, nil)
	r.Host = "alt.example"
	uiVariantMiddleware(cfg)(http.HandlerFunc(render)).ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	return rec.Body.String()
}

// The v2 home page renders hero, kind chips and v2 rows; zero counts are
// left out (#2285).
func TestV2HomeRender(t *testing.T) {
	cfg := v2Config(t)
	tmpls, i18n := loadTemplates(), loadI18n("")
	lat, lng := 51.1, 12.8
	tagMap := map[string]Tag{
		"festival":  {Slug: "festival", Name: "Festival", Emoji: "🎪", HomeGroup: "festival", SortOrder: 1},
		"bal-folk":  {Slug: "bal-folk", Name: "Ball", Emoji: "💃", HomeGroup: "ball", SortOrder: 2},
		"beginners": {Slug: "beginners", Name: "Beginners", SortOrder: 3},
	}
	events := []Event{
		{ID: 7, Title: "Silvester Folk", StartTime: "2026-12-31T20:00:00+01:00", EndTime: "2027-01-02T02:00:00+01:00", Tags: []string{"festival", "bal-folk"},
			Pricing:  &Pricing{Type: "single"},
			Location: &Location{ID: 1, Location: "Schloss", Town: "Colditz", Country: "Germany", Latitude: &lat, Longitude: &lng}},
		{ID: 8, Title: "Tanzfete", StartTime: "2027-01-04T19:30:00+01:00", Tags: []string{"bal-folk"}, IsCancelled: true},
	}
	body := v2Render(t, cfg, "/?lang=de", func(w http.ResponseWriter, r *http.Request) {
		td := tmplData(r, cfg, i18n, "Home", IndexData{Events: events, TotalEvents: 2, TagMap: tagMap})
		renderTemplate(w, tmpls.page(r, "index"), td)
	})
	for _, want := range []string{
		`class="v2-hero-title">Wo wird heute Abend getanzt?</h1>`,
		`data-qf="beginners"`, `data-qf="festival"`,
		`<dd>2</dd>`, // events
		`<dd>1</dd>`, // towns
		`<tr class="v2-row" data-id="7"`, `data-kinds="festival ball "`,
		`<strong>31.12.</strong> <span>Donnerstag · 20:00</span>`,
		`<span class="k f"><i></i>Festival</span>`,
		`aria-label="Kostenpflichtig"`,
		`<tr class="v2-row is-cancelled" data-id="8"`, `<span class="k k-x">Abgesagt</span>`,
		`Schloss, Colditz`, `id="events-geo"`, `/static/leaflet/leaflet.js`,
		// Week calendar (#2286): view switch, the strings its script reads,
		// and the row fields the dialog shows.
		`data-view="calendar" aria-pressed="false">Kalender</button>`, `id="v2-cal" hidden`,
		`data-day-n="Tag %d von %d"`, `data-week="KW %d"`, `data-cal-title="Termine der Woche"`,
		`data-title="Silvester Folk" data-place="Schloss, Colditz"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("v2 home lacks %q", want)
		}
	}
	if !strings.Contains(body, `id="v2-more" hidden`) {
		t.Error("load-more shown although every event is loaded")
	}
	checkInlineJS(t, body)

	// No events: no zero stats.
	body = v2Render(t, cfg, "/?lang=de", func(w http.ResponseWriter, r *http.Request) {
		renderTemplate(w, tmpls.page(r, "index"), tmplData(r, cfg, i18n, "Home", IndexData{TagMap: tagMap}))
	})
	if strings.Contains(body, "<dd>0</dd>") {
		t.Error("v2 home prints a zero count")
	}

	// /events-more on the v2 host renders v2 rows through the page's set.
	var buf strings.Builder
	v2Render(t, cfg, "/events-more", func(w http.ResponseWriter, r *http.Request) {
		if err := tmpls.page(r, "index").ExecuteTemplate(&buf, "event-row", map[string]any{"Event": events[0], "TagMap": tagMap, "Strings": i18n.Strings("de"), "LangCode": "de"}); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(buf.String(), `class="v2-row"`) {
		t.Errorf("v2 event-row not used for more rows: %.200s", buf.String())
	}
}

// The v2 event page keeps every v1 feature reachable: timetable, booking,
// board form, JSON-LD, venue with navigation choice, source credit (#2287).
func TestV2EventRender(t *testing.T) {
	cfg := v2Config(t)
	tmpls, i18n := loadTemplates(), loadI18n("")
	lat, lng := 48.1, 11.5
	ev := Event{ID: 1, Title: "Rich Ball", StartTime: "2099-07-01T20:00:00+02:00", Tags: []string{"bal-folk"}, IsCancelled: true, IsPublished: true,
		Description: "**Hi**", URL: "https://x.example", BookingEnabled: true, MatrixChat: true, FetchSourceID: 3, SourceAttribution: "feed.example", SourceURL: "https://feed.example/e",
		RemoteImageURL: "https://photos.example/p.jpg",
		Pricing:        &Pricing{Type: "single", Amount: 10},
		Location:       &Location{ID: 2, Location: "Hall", Town: "Munich", Address: "Str 1", Zipcode: "80000", Latitude: &lat, Longitude: &lng},
		Timetable:      []TimetableEntry{{ID: 1, StartTime: "20:00", EndTime: "21:00", Title: "Workshop A", Room: "A"}},
	}
	tagMap := map[string]Tag{"bal-folk": {Slug: "bal-folk", Name: "Ball", Emoji: "💃", HomeGroup: "ball"}}
	data := EventData{Event: ev, TagMap: tagMap, ContactPosts: []ContactPost{{ID: 5, Type: "ride_offer", City: "Augsburg", Persons: 2, Nickname: "nick"}}}
	body := v2Render(t, cfg, "/events/1?lang=de", func(w http.ResponseWriter, r *http.Request) {
		renderTemplate(w, tmpls.page(r, "event"), tmplData(r, cfg, i18n, "Rich", data))
	})
	for _, want := range []string{
		`class="v2-evt-title">Rich Ball</h1>`, `<span class="k b"><i></i>Ball</span>`, `<span class="k k-x">Abgesagt</span>`,
		`application/ld+json`, `"@type":"`, // JSON-LD from the shared head
		`id="info"`, `id="details"`, `id="programm"`, `id="ort"`, `id="veranstalter"`, `id="pinnwand"`,
		`Workshop A`, `id="tt-detail-dialog"`, // shared timetable
		`data-form-name="booking-form"`, `data-form-name="board-post-form"`, `action="/events/1/matrix"`,
		`<details class="nav-choice" open>`, `id="evt-map"`, `/static/leaflet/leaflet.js`,
		`https://photos.example/p.jpg`, `feed.example`, `Kein Veranstalter angegeben. Der Eintrag stammt von feed.example.`,
		`<dd>10 €</dd>`, `href="/city/munich"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("v2 event page lacks %q", want)
		}
	}
	checkInlineJS(t, body)
}
