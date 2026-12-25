package main

import (
	"html/template"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// v2Get serves h for host "alt.example" (the v2 domain of v2Config) and
// returns the body; it fails on a non-200 status.
func v2Get(t *testing.T, cfg *Config, h http.Handler, path string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.Host = "alt.example"
	uiVariantMiddleware(cfg)(h).ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: status %d", path, rec.Code)
	}
	return rec.Body.String()
}

func wantAll(t *testing.T, page, body string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(body, w) {
			t.Errorf("%s lacks %q", page, w)
		}
	}
	if strings.Contains(body, "/static/base.css") {
		t.Errorf("%s links the v1 stylesheet", page)
	}
	if strings.Contains(body, "%!") {
		t.Errorf("%s has a broken format verb", page)
	}
}

// renderTemplate serves the variant's page for a handler that picked the v1
// template, and keeps v1 for the main domain (#2319).
func TestVariantTemplateLookup(t *testing.T) {
	tmpls := loadTemplates()
	if got := variantTemplate(tmpls.orgs, variantV2); got == tmpls.orgs || got != tmpls.resolvePage(variantV2, familyPages, "orgs") {
		t.Error("v2 request does not get the v2 orgs page")
	}
	if variantTemplate(tmpls.orgs, variantV1) != tmpls.orgs {
		t.Error("v1 request changed template")
	}
	if variantTemplate(tmpls.agenda, variantV2) != tmpls.agenda {
		t.Error("page without a v2 file must stay v1")
	}
	if variantTemplate(tmpls.adminUsers, variantV2) == tmpls.adminUsers {
		t.Error("admin page lacks its v2 admin frame version (#2368)")
	}
}

// v2FakeAPI answers the API paths in routes (path without query → JSON) and
// "[]" for any other request.
func v2FakeAPI(t *testing.T, routes map[string]string) *DansalClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if body, ok := routes[r.URL.Path]; ok {
			w.Write([]byte(body))
			return
		}
		w.Write([]byte("[]"))
	}))
	t.Cleanup(srv.Close)
	return &DansalClient{BaseURL: srv.URL, HTTP: srv.Client()}
}

func TestV2OrgsPage(t *testing.T) {
	cfg := v2Config(t)
	client := v2FakeAPI(t, map[string]string{
		"/api/v1/organizations":       `[{"id":5,"name":"Folk Club","actor_name":"folkclub","future_event_count":3},{"id":9,"name":"Quiet Society","future_event_count":0}]`,
		"/api/v1/organizations/stats": `[{"id":5,"event_count":200,"location_count":2},{"id":9,"event_count":150,"location_count":1}]`,
		"/api/v1/locations":           `[{"id":1,"location":"Hall","town":"Gent","latitude":51.05,"longitude":3.72,"organization_ids":[5]}]`,
	})
	dbConn := initDB(":memory:")
	defer dbConn.Close()
	siteCfg = newSiteSettingsCache(dbConn)
	body := v2Get(t, cfg, orgsHandler(cfg, loadTemplates(), dbConn, client, loadI18n("")), "/organizations?lang=en")
	wantAll(t, "orgs", body, `class="v2-band-title">Organizations</h1>`, "1 organizers with upcoming events.",
		`data-v2-dir`, `data-dir-item data-name="Folk Club"`, `data-upcoming="0"`, "3 events", "2 venues", "1 venue",
		`data-dir-view="map"`, `id="dir-pins"`, "1 entries without a location are not on the map.", "leaflet.markercluster.js")
}

func TestV2CitiesPage(t *testing.T) {
	cfg := v2Config(t)
	client := v2FakeAPI(t, map[string]string{
		"/api/v1/locations/cities": `[{"town":"Gent","slug":"gent","event_count":4,"latitude":51.05,"longitude":3.72,"next_event_start":"2099-01-02T20:00:00Z"},{"town":"Aachen","slug":"aachen","event_count":0}]`,
	})
	body := v2Get(t, cfg, citiesHandler(cfg, loadTemplates(), client, loadI18n("")), "/cities?lang=en")
	wantAll(t, "cities", body, `class="v2-band-title">Cities</h1>`, `data-dir-item data-name="Gent"`, `data-next="2099-01-02T20:00"`,
		`data-name="Aachen" data-text="Aachen" data-count="0" data-next="" data-upcoming="0"`, "4 events", "No upcoming events",
		`data-pin-url="/city/{slug}"`, `"town":"Gent"`)
}

func TestV2MusiciansPage(t *testing.T) {
	cfg := v2Config(t)
	client := v2FakeAPI(t, map[string]string{
		"/api/v1/musicians": `[{"id":3,"bandname":"Triaz","country":"DE","begin_year":2025,"future_event_count":1,"next_event_at":"2099-12-27T20:00:00Z"},{"id":4,"bandname":"Quiet Duo"}]`,
	})
	body := v2Get(t, cfg, musiciansHandler(cfg, loadTemplates(), client, loadI18n("")), "/musicians?lang=en")
	wantAll(t, "musicians", body, `class="v2-band-title">Musicians</h1>`, "1 bands and musicians with upcoming events.",
		`data-name="Triaz"`, "DE · since 2025", "1 event", `data-next="2099-12-27T20:00:00Z"`, `data-name="Quiet Duo"`, `data-upcoming="0"`)
}

func TestV2FestivalsPage(t *testing.T) {
	cfg := v2Config(t)
	client := v2FakeAPI(t, map[string]string{
		"/api/v1/events": `[{"id":7,"title":"Folk Camp","start_time":"2099-07-24T14:00:00+02:00","end_time":"2099-07-31T12:00:00+02:00","tags":["festival","bal-folk"],"is_published":true,"location_id":1,
			"location":{"id":1,"location":"Schloss","town":"Kolitzheim","latitude":49.9,"longitude":10.2}}]`,
	})
	body := v2Get(t, cfg, festivalsPageHandler(cfg, loadTemplates(), client, loadI18n("")), "/festivals?year=2099&lang=en")
	wantAll(t, "festivals", body, `class="v2-fest-cal"`, `data-fest-bar data-s="204" data-d="8" data-n="365"`, "Folk Camp",
		`href="/festivals?year=2100"`, `"t":"Folk Camp"`, `data-dir-view="map"`, ">Jan<", ">Dec<")
}

func TestFestBars(t *testing.T) {
	d := FestivalsData{Year: 2024, Rows: []FestivalRow{
		{Event: Event{StartTime: "2024-12-30T20:00:00+01:00", EndTime: "2025-01-02T02:00:00+01:00"}}, // clipped at 31 Dec
		{Event: Event{StartTime: "2024-03-01T20:00:00+01:00", EndTime: "2024-03-02T01:00:00+01:00"}}, // one evening
	}}
	b := d.V2Bars()
	if b[0].YearDays != 366 || b[0].Start != 364 || b[0].Days != 2 {
		t.Errorf("clipped bar = %+v", b[0])
	}
	if b[1].Start != 60 || b[1].Days != 1 {
		t.Errorf("evening bar = %+v", b[1])
	}
}

func TestV2LocationPage(t *testing.T) {
	cfg := v2Config(t)
	client := v2FakeAPI(t, map[string]string{
		"/api/v1/locations/4": `{"id":4,"location":"Landgasthof Schmid","address":"Chamerstr. 1","zipcode":"94377","town":"Steinach","latitude":48.95,"longitude":12.6,"parking":"free","attributes":{"wheelchair":true},
			"children":[{"id":5,"location":"Großer Saal","floor_condition":"parquet"}]}`,
		"/api/v1/events": `[{"id":7,"title":"Weihnachtstanz","start_time":"2099-12-26T19:30:00+01:00","end_time":"2099-12-26T23:30:00+01:00","is_published":true}]`,
	})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /location/{id}", locationPageHandler(cfg, loadTemplates(), client, loadI18n("")))
	body := v2Get(t, cfg, mux, "/location/4?lang=en")
	wantAll(t, "location", body, `class="v2-band-title">Landgasthof Schmid</h1>`, "Chamerstr. 1 · 94377 Steinach", `href="/city/steinach"`,
		`data-v2-point data-lat="48.95"`, `class="v2-nav-links"`, "Weihnachtstanz", `class="v2-table"`, "Großer Saal", "Getting there", "Good to know", "leaflet.js")
}

func TestV2TagPage(t *testing.T) {
	cfg := v2Config(t)
	client := v2FakeAPI(t, map[string]string{
		"/api/v1/tags": `[{"slug":"fest-noz","name":"Fest-Noz","category":"format","sort_order":2},{"slug":"bal-folk","name":"Bal folk","category":"format","sort_order":1},{"slug":"beginners","name":"Beginners","category":"level"}]`,
		"/api/v1/events": `[{"id":7,"title":"Fest-Noz im Kulturhaus","start_time":"2099-01-09T20:00:00+01:00","tags":["fest-noz"],"is_published":true,"location":{"id":1,"location":"Kulturhaus","town":"Freiburg"}},
			{"id":8,"title":"Fest-Noz mit Live-Musik","start_time":"2099-02-13T20:00:00+01:00","tags":["fest-noz"],"is_published":true,"location":{"id":1,"location":"Kulturhaus","town":"Freiburg"}}]`,
	})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /tags/{slug}", tagHandler(cfg, loadTemplates(), client, loadI18n("")))
	body := v2Get(t, cfg, mux, "/tags/fest-noz?lang=en")
	wantAll(t, "tag", body, `class="v2-band-kicker">Event type</p>`, `href="/tags/fest-noz.atom"`, `class="v2-month">Jan 2099</h3>`,
		`class="v2-month">Feb 2099</h3>`, "Fest-Noz im Kulturhaus", `href="/tags/bal-folk"`, `href="/city/freiburg"`, "2 events", "@fest-noz@main.example")
}

func TestV2WatchlistPage(t *testing.T) {
	cfg := v2Config(t)
	body := v2Get(t, cfg, watchlistPageHandler(cfg, nil, loadTemplates(), loadI18n("")), "/watchlist?lang=en")
	// base.js drives these ids and attributes; they must stay.
	wantAll(t, "watchlist", body, `id="wl-list"`, `data-endpoint="/watchlist/events"`, `id="wl-empty"`, `id="wl-feed-btn"`,
		`id="wl-key-in"`, `id="wl-import"`, `id="wl-io-msg"`, `id="wl-offline-note"`, `class="wl-hp"`, "How the watchlist works", `v2-split v2-wl"`)
}

// v2RenderTpl renders the v1 page template tpl the way a handler does, for a
// request on the v2 domain, and returns the body.
func v2RenderTpl(t *testing.T, tpl *template.Template, data any) string {
	t.Helper()
	cfg := v2Config(t)
	r := withUIVariant(httptest.NewRequest(http.MethodGet, "/x?lang=en", nil), variantV2)
	r.Host = "alt.example"
	rec := httptest.NewRecorder()
	renderTemplate(rec, tpl, tmplData(r, cfg, loadI18n(""), "T", data))
	return rec.Body.String()
}

func TestV2ConfirmationPages(t *testing.T) {
	tm := loadTemplates()
	for _, c := range []struct {
		name string
		tpl  *template.Template
		data any
		want []string
	}{
		{"suggest done", tm.suggestDone, SuggestDoneData{}, []string{"Step 1: sent", `class="v2-steps"`, `href="/events/suggest?next=1"`}},
		{"suggest done review", tm.suggestDone, SuggestDoneData{NeedsReview: true}, []string{"is-bell"}},
		{"suggest verified", tm.suggestVerified, SuggestVerifiedData{}, []string{"Step 2: confirmed", "is-ok"}},
		{"suggest verified error", tm.suggestVerified, SuggestVerifiedData{Error: "x"}, []string{"is-error"}},
		{"register done tg", tm.registerDone, RegisterDoneData{Channel: "telegram", TelegramToken: "abc"}, []string{"/register abc"}},
		{"register verified", tm.registerVerified, true, []string{"is-ok"}},
		{"register verified fail", tm.registerVerified, false, []string{"is-error", "v2-msg-error"}},
		{"fetch done", tm.suggestFetchDone, FetchSuggestDoneData{RegisterURL: "/register?x=1"}, []string{`href="/register?x=1"`}},
		{"verify board", tm.verify, VerifyData{Success: true, BoardVerify: true}, []string{`data-fn="closeWindow"`}},
		{"verify error", tm.verify, VerifyData{ErrorKey: "verify_error_invalid"}, []string{`href="/login"`}},
		{"confirm link", tm.confirmLink, ConfirmLinkData{HeadingKey: "nav_login", IntroKey: "nav_login", ButtonKey: "nav_login", FormToken: "tok"}, []string{`name="_form_token" value="tok"`, `method="post"`}},
	} {
		body := v2RenderTpl(t, c.tpl, c.data)
		wantAll(t, c.name, body, append(c.want, `class="v2-card v2-state"`, `/static/v2/v2.css`)...)
	}
}

func TestV2ErrorPage(t *testing.T) {
	tm := loadTemplates()
	body := v2RenderTpl(t, tm.errorPage, ErrorPageData{Status: 404, Title: "Not here", Message: "Gone.", BackHome: "Home",
		Suggestions: []ErrorPageSuggestion{{Title: "Folk Ball", URL: "/events/3"}}, SuggestHeading: "Maybe"})
	wantAll(t, "error", body, "Error 404", `class="v2-error-title">Not here</h1>`, `href="/events/3"`, `action="/"`, `name="q"`, `href="/help"`)
}

func TestV2LoginPage(t *testing.T) {
	cfg := v2Config(t)
	prev := tokenThrottle
	tokenThrottle = newSubmissionThrottle(100, time.Minute)
	t.Cleanup(func() { tokenThrottle = prev })
	client := v2FakeAPI(t, nil)
	body := v2Get(t, cfg, loginPageHandler(cfg, loadTemplates(), client, loadI18n("")), "/login?lang=en")
	wantAll(t, "login", body, `class="v2-card v2-auth"`, `id="pw-form"`, `id="magic-form"`, `id="btn-login"`, `data-fn="submitMagic"`,
		"With an account", `class="v2-band-title">Login</h1>`)
	// #2333: passkeys only where the browser supports related origins.
	if !strings.Contains(body, `class="btn-alt btn-passkey-instant-alt" hidden data-related-origin`) {
		t.Error("v2 passkey button not gated by related origins")
	}
}

func TestV2RegisterPage(t *testing.T) {
	cfg := v2Config(t)
	prev := tokenThrottle
	tokenThrottle = newSubmissionThrottle(100, time.Minute)
	t.Cleanup(func() { tokenThrottle = prev })
	client := v2FakeAPI(t, map[string]string{"/api/v1/organizations": `[{"id":1,"name":"Folk Club"}]`, "/api/v1/info": `{"self_registration_enabled":true}`})
	body := v2Get(t, cfg, registerPageHandler(cfg, loadTemplates(), client, loadI18n("")), "/register?lang=en")
	wantAll(t, "register", body, `class="v2-card v2-auth v2-reg"`, `data-fn="submitRegForm"`, `id="actor-preview"`, "What happens next", `class="v2-steps"`, `href="/login"`)
}

func TestV2SearchPage(t *testing.T) {
	cfg := v2Config(t)
	client := v2FakeAPI(t, nil)
	body := v2Get(t, cfg, searchPageHandler(cfg, loadTemplates(), client, loadI18n("")), "/search?lang=en")
	// The shared script drives these ids.
	wantAll(t, "search", body, `class="v2-wrap v2-searchpage"`, `id="sf-date-btn"`, `id="sf-town"`, `id="map-container"`, `id="sf-event-tbody"`,
		`id="sf-towns"`, "leaflet.markercluster.js", `class="v2-band-title">Search`, "Tips")
}

func TestV2SuggestPage(t *testing.T) {
	cfg := v2Config(t)
	cfg.TelegramBotToken, cfg.FormTokenMaxAgeMins = "x", 30 // suggestAvailable
	prevT, prevE := tokenThrottle, globalEmailSendRate
	tokenThrottle = newSubmissionThrottle(100, time.Minute)
	globalEmailSendRate = newEmailSendThrottle(time.Minute, 1000, 2000)
	t.Cleanup(func() { tokenThrottle, globalEmailSendRate = prevT, prevE })
	client := v2FakeAPI(t, nil)
	body := v2Get(t, cfg, suggestPageHandler(cfg, loadTemplates(), client, loadI18n("")), "/events/suggest?lang=en")
	wantAll(t, "suggest", body, `class="v2-card v2-suggest suggest-wrap"`, `/static/v2/suggest.css`, `data-wiz-steps=`, `class="wiz-step`,
		`class="v2-band-title">`)
	checkInlineJS(t, body)
}

// The v2 suggest stylesheet is served like the other v2 assets.
func TestV2SuggestCSSServed(t *testing.T) {
	if _, ok := v2Assets["suggest.css"]; !ok {
		t.Fatal("static/v2/suggest.css not embedded")
	}
}

// The form-check messages reach base.js as text: an attribute named
// data-url would be URL-escaped by html/template to #ZgotmplZ.
func TestFormCheckMessagesNotURLEscaped(t *testing.T) {
	tm := loadTemplates()
	for _, variant := range []templateVariant{variantV1, variantV2} {
		cfg := v2Config(t)
		r := withUIVariant(httptest.NewRequest(http.MethodGet, "/login?lang=en", nil), variant)
		rec := httptest.NewRecorder()
		renderTemplate(rec, tm.login, tmplData(r, cfg, loadI18n(""), "T", LoginPageData{}))
		body := rec.Body.String()
		if strings.Contains(body, "ZgotmplZ") || !strings.Contains(body, `data-link="`+loadI18n("").Strings("en").T("sg_err_url")+`"`) {
			t.Errorf("%s: form-check URL message escaped or missing", variant)
		}
	}
}

// #2351, #2354, #2356, #2357: legal, offline, check-in, booking confirmed.
func TestV2SmallPages(t *testing.T) {
	tm := loadTemplates()
	for _, c := range []struct {
		name string
		tpl  *template.Template
		data any
		want []string
	}{
		{"legal", tm.impressum, template.HTML("<h2>Kontakt</h2><p>x</p>"), []string{`class="v2-wrap v2-legal"`, "<h2>Kontakt</h2>"}},
		{"offline", tm.offline, nil, []string{`data-v2-reload`, `href="/watchlist"`, "You are offline"}},
		{"checkin ready", tm.checkin, CheckinData{QRToken: "q", CanCheckin: true}, []string{`action="/checkin/q"`, "v2-checkin-btn", "door team"}},
		{"checkin done", tm.checkin, CheckinData{QRToken: "q", Done: true, Name: "Ana", Persons: "2", Status: "checked_in"}, []string{`is-green" role="status"`, "Ana", "Checked in"}},
		{"booking ok", tm.bookingVerify, BookingVerifyData{Success: true, CheckinURL: "https://x/checkin/q"}, []string{`data-v2-qr="https://x/checkin/q"`, "qrcode.min.js", "You&#39;re in"}},
		{"booking error", tm.bookingVerify, BookingVerifyData{ErrorKey: "book_verify_error"}, []string{"is-error", "Invalid or expired booking link."}},
	} {
		wantAll(t, c.name, v2RenderTpl(t, c.tpl, c.data), append(c.want, `/static/v2/v2.css`)...)
	}
}

// #2346, #2348, #2349: index pages.
func TestV2IndexPages(t *testing.T) {
	tm := loadTemplates()
	prev := tagVocab.Load()
	t.Cleanup(func() { tagVocab.Store(prev) })
	setTagVocab([]Tag{{Slug: "bal-folk", Name: "Bal folk", Category: "format", Emoji: "💃", SortOrder: 1}})
	for _, c := range []struct {
		name string
		tpl  *template.Template
		data any
		want []string
	}{
		{"dances", tm.dances, DancesIndexData{Styles: []DanceStyleItem{{Name: "Mazurka", Slug: "mazurka", Upcoming: 3, Description: "In three"}, {Name: "Scottish", Slug: "scottish"}}},
			[]string{`href="/dances/mazurka"`, "In three", "3 upcoming dates", "No dates at the moment", "3 upcoming dates</p>"}},
		{"tags", tm.tagsIndex, TagsIndexData{Groups: []TagCatalogGroup{{Category: "format", Tags: []Tag{{Slug: "bal-folk", Name: "Bal folk", EventCount: 5}}}, {Category: "level", Tags: []Tag{{Slug: "beginners", Name: "Beginners"}}}}},
			[]string{"Event type", "Level", `href="/tags/bal-folk"`, "<b>5</b>", "v2-dot", "own feed"}},
		{"instructors", tm.instructors, InstructorsPageData{Instructors: []Instructor{{ID: 2, Name: "Ana", FutureEventCount: 1}, {ID: 3, Name: "Ben"}}},
			[]string{`data-v2-dir`, `href="/instructors/2"`, "1 upcoming workshop", `data-name="Ben"`, `data-upcoming="0"`}},
	} {
		wantAll(t, c.name, v2RenderTpl(t, c.tpl, c.data), c.want...)
	}
}

// #2350: help topics as cards, first open, topic menu.
func TestV2HelpPage(t *testing.T) {
	data := helpPageData{PublicTopics: []renderedTopic{{ID: "a", Title: "First", Content: "<p>one</p>"}, {ID: "b", Title: "Second", Content: "<p>two</p>"}}}
	wantAll(t, "help", v2RenderTpl(t, loadTemplates().help, data), `data-v2-help`, `id="a" data-help-topic open>`, `id="b" data-help-topic>`, `href="#b"`, "How can we help?", "Search help")
}

// v2ProfileEvents: two upcoming events at one venue with coordinates.
func v2ProfileEvents() []Event {
	lat, lng := 50.1, 8.6
	loc := &Location{ID: 7, Location: "Saal", Town: "Ort", Latitude: &lat, Longitude: &lng}
	return []Event{
		{ID: 1, Title: "Bal A", StartTime: "2030-05-01T20:00:00Z", Location: loc, Tags: []string{"bal-folk"}},
		{ID: 2, Title: "Bal B", StartTime: "2030-06-01T20:00:00Z", Location: loc},
	}
}

// #2343: organisation page.
func TestV2OrgPage(t *testing.T) {
	evs := v2ProfileEvents()
	d := OrgData{Org: Organization{ID: 3, Name: "Folk e.V.", HomeTown: "Ort", Website: "https://folk.example", Description: "We dance.", Mastodon: "@folk@m.example"},
		UpcomingEvents: evs, AllEvents: evs, Slug: "folk-ev", Handle: "@folk-ev@alt.example", FollowerCount: 4,
		Musicians:       []Musician{{ID: 9, Bandname: "Trio"}},
		RecurringSeries: []SeriesCadenceEntry{{SeriesID: 1, Title: "Monthly bal", Cadence: "every 1st Friday", NextEventID: 1, NextStart: "2030-05-01T20:00:00Z"}}}
	out := v2RenderTpl(t, loadTemplates().org, d)
	wantAll(t, "org", out, "Organizer", "Folk e.V.", "2 upcoming dates", `webcal://`, `/feed/org/folk-ev/events.ics`, `href="#v2-fedi"`,
		`class="v2-tabs"`, `href="#v2-p-series"`, "every 1st Friday", "Next date:", `href="/location/7"`, `href="/musicians/9"`,
		`data-v2-pinmap`, `"slug":"7"`, `"n":2`, "We dance.", "@folk-ev@alt.example", "4 followers", `https://folk.example`)
}

// #2344: town page.
func TestV2CityPage(t *testing.T) {
	evs := v2ProfileEvents()
	d := CityData{City: City{Town: "Ort"}, Events: evs, Intro: CityIntro{Upcoming: evs, Orgs: []cityOrgRef{{Name: "Folk e.V.", Slug: "folk-ev"}}, AgendaURL: "/agenda?loc=7"},
		Aliases: []string{"Place"}, DanceLinks: []DanceLink{{Name: "Mazurka", Slug: "mazurka"}, {Name: "Rare"}},
		Quick: v2Quick{Tokens: map[int]string{1: "today d30"}, Today: 1, Days: 1}}
	out := v2RenderTpl(t, loadTemplates().city, d)
	wantAll(t, "city", out, "Balfolk in Ort", "2 upcoming dates · Mazurka, Rare", "also known as: Place", `href="/agenda?loc=7"`,
		`data-v2-quick="today"`, `data-v2-quick="d30"`, `data-quick="today d30"`, `href="/dances/mazurka"`, `<span class="v2-chip">Rare</span>`,
		`href="/location/7"`, "2 dates", `href="/org/folk-ev"`, `data-v2-pinmap`, `name="include_past"`)
	if strings.Contains(out, `data-v2-quick="weekend"`) {
		t.Error("weekend pill without weekend events")
	}
}

func TestBuildV2Quick(t *testing.T) {
	now := time.Date(2030, 5, 1, 12, 0, 0, 0, time.UTC) // a Wednesday
	evs := []Event{
		{ID: 1, StartTime: "2030-05-01T19:00:00Z"}, // today
		{ID: 2, StartTime: "2030-05-04T19:00:00Z"}, // Saturday
		{ID: 3, StartTime: "2030-05-20T19:00:00Z"}, // within 30 days
		{ID: 4, StartTime: "2030-07-01T19:00:00Z"}, // later
	}
	q := buildV2Quick(evs, now)
	if q.Today != 1 || q.Weekend != 1 || q.Days != 3 {
		t.Fatalf("counts = %d/%d/%d", q.Today, q.Weekend, q.Days)
	}
	if q.Tokens[1] != "today d30" || q.Tokens[2] != "weekend d30" || q.Tokens[3] != "d30" || q.Tokens[4] != "" {
		t.Fatalf("tokens = %v", q.Tokens)
	}
}

// #2345, #2347: musician and instructor pages.
func TestV2MusicianInstructorPages(t *testing.T) {
	tm := loadTemplates()
	evs := v2ProfileEvents()
	m := MusicianPageData{Musician: Musician{ID: 4, Bandname: "Trio Ö", Biography: "We play.", Genre: "Balfolk", Spotify: "https://open.spotify.example/x", Email: "b@example.org"},
		Events: evs, UpcomingEvents: evs, Slug: "trio", Members: []string{"Örjan (violin)", "Ana"}, Albums: []string{"First (2020)"}, HasPast: true}
	wantAll(t, "musician", v2RenderTpl(t, tm.musician, m), "Musicians", "Trio Ö", "2 members · Balfolk · 2 upcoming dates", "/feed/musician/trio/events.ics",
		`href="#v2-p-more"`, "About the band", "We play.", `aria-hidden="true">Ö</span>Örjan (violin)`, "Upcoming gigs", `name="include_past" value="1"`,
		"First (2020)", "Listen and follow", "Spotify", "Booking", "mailto:b@example.org")
	in := InstructorPageData{Instructor: Instructor{ID: 5, Name: "Ana", Bio: "I teach.", Website: "https://ana.example"},
		Events: evs[:1], UpcomingEvents: evs[:1], DanceLinks: []DanceLink{{Name: "Mazurka", Slug: "mazurka"}}}
	wantAll(t, "instructor", v2RenderTpl(t, tm.instructor, in), "Dance teacher", "Mazurka · 1 upcoming workshop", "/feed/instructor/5/events.ics",
		"About me", "I teach.", "Upcoming workshops", "Teaches", `href="/dances/mazurka"`, "https://ana.example")
}

// #2353: collection page.
func TestV2CollectionPage(t *testing.T) {
	d := CollectionData{Collection: Collection{Slug: "north", Name: "North", Filter: CollectionFilter{TagsAny: []string{"bal-folk"}, Town: "Ort"}},
		Paragraphs: []string{"Balls up north."}, Events: v2ProfileEvents(), Federated: []FederatedEvent{{Name: "Remote bal", URL: "https://r.example/e/1", StartTime: "2030-05-02T20:00:00Z"}}}
	wantAll(t, "collection", v2RenderTpl(t, loadTemplates().collection, d), "Collection", "North", "Balls up north. · 2 upcoming dates",
		"webcal://", "/c/north.ics", `href="#v2-p-fed"`, "Remote bal", "About this collection", "Contains", `href="/tags/bal-folk"`, `href="/city/`,
		"/embed/collection/north", "data-v2-pinmap")
}

// #2352: dashboard.
func TestV2DashboardPage(t *testing.T) {
	org := 3
	evs := v2ProfileEvents()
	evs[0].IsPublished, evs[0].Editable, evs[0].OrganizationID = true, true, &org
	evs[1].PendingEditJSON = "{}"
	d := DashboardData{Stats: MeStats{EventsCreated: 5, EventsLastEdited: 2}, Events: evs, OrgMap: map[int]string{3: "Folk e.V."},
		UserOrgs: []Organization{{ID: 3, Name: "Folk e.V.", ActorName: "folk-ev"}}, OrgFutureCount: map[int]int{3: 2},
		PinnedTemplates: []EventTemplate{{ID: 8, Name: "Monthly"}}, UnpinnedTemplates: []EventTemplate{{ID: 9, Name: "Other"}},
		Series: []EventSeries{{ID: 6, Title: "Monthly bal", EventCount: 4}}}
	wantAll(t, "dashboard", v2RenderTpl(t, loadTemplates().dashboard, d), "My area", `href="/admin/events/new"`, "<strong>2</strong>", "<strong>5</strong>",
		"My events", `class="k c">Published`, `class="k w">In review`, `href="/admin/events/1/edit"`, "Folk e.V.", `action="/admin/templates/8/unpin?from=dashboard"`,
		`id="dash-preset-add-form"`, `href="/admin/series/6"`, "4 dates", `href="/org/folk-ev"`, "Quick access", `href="/feeds/suggest"`)
}

// #2355: invite page — the shared form in both frames.
func TestV2InvitePage(t *testing.T) {
	tm := loadTemplates()
	d := InvitePageData{Token: "tok", PresetEmail: "ana@example.org"}
	out := v2RenderTpl(t, tm.invite, d)
	wantAll(t, "invite v2", out, `class="v2-card v2-auth v2-invite"`, "How you will sign in", `id="btn-register-passkey"`, `id="inv-pw-form"`, `value="ana@example.org"`, `"tok"`)
	wantAll(t, "invite expired", v2RenderTpl(t, tm.invite, InvitePageData{Expired: true}), `class="invite-err invite-expired"`)
	cfg := v2Config(t)
	r := httptest.NewRequest(http.MethodGet, "/invites/tok?lang=en", nil)
	rec := httptest.NewRecorder()
	renderTemplate(rec, tm.invite, tmplData(r, cfg, loadI18n(""), "T", d))
	if v1 := rec.Body.String(); !strings.Contains(v1, `id="inv-pw-form"`) || strings.Contains(v1, "v2-invite") {
		t.Errorf("v1 invite page lost the shared form or got the v2 frame")
	}
}

// #2358: board entry management — the shared form in both frames.
func TestV2ContactManagePage(t *testing.T) {
	tm := loadTemplates()
	d := ContactManageData{Token: "tk", FormToken: "ft", ShowRemember: true,
		Post: ContactManageResult{ID: 2, EventID: 11, Type: "lost_item", City: "Ort"}}
	out := v2RenderTpl(t, tm.contactManage, d)
	wantAll(t, "manage v2", out, `class="v2-card v2-auth v2-manage"`, `href="/events/11#board"`, `data-form-name="contact-manage"`,
		`class="manage-persons"`, `action="/contact-posts/manage/tk/images"`, `action="/contact-posts/manage/tk/remember"`, `data-confirm=`, "keepFormTokensFresh")
	if strings.Count(out, "<h1") != 1 {
		t.Errorf("v2 manage page: want one h1, got %d", strings.Count(out, "<h1"))
	}
	cfg := v2Config(t)
	rec := httptest.NewRecorder()
	renderTemplate(rec, tm.contactManage, tmplData(httptest.NewRequest(http.MethodGet, "/contact-posts/manage/tk?lang=en", nil), cfg, loadI18n(""), "T", d))
	if v1 := rec.Body.String(); !strings.Contains(v1, `<h1>Manage`) && !strings.Contains(v1, "<h1>") {
		t.Errorf("v1 manage page lost its heading")
	}
}

// #2359: series dates.
func TestV2SeriesTokenPage(t *testing.T) {
	s := EventSeries{Title: "Monthly bal", DefaultStartTime: "20:00", DefaultEndTime: "23:00",
		Events: []SeriesEvent{{ID: 5, StartTime: "2030-05-01T20:00:00Z", EndTime: "2030-05-01T23:00:00Z", LocationName: "Saal", Description: "Live"}}}
	wantAll(t, "series", v2RenderTpl(t, loadTemplates().seriesToken, map[string]any{"Series": s, "Token": "st"}),
		"Manage dates", "Monthly bal · Default Times: 20:00 – 23:00", `data-v2-series`, `data-start="2030-05-01T20:00:00Z"`,
		`action="/series_token/st/events/5/description"`, `<label for="sd-5">`, ">Live</textarea>", "Saal")
}

// #2360: feed suggestion — the shared form in both frames.
func TestV2FeedSuggestPage(t *testing.T) {
	tm := loadTemplates()
	d := FetchSuggestPageData{FormToken: "ft", Orgs: []Organization{{ID: 3, Name: "Folk e.V."}}, OrgChoice: "new"}
	out := v2RenderTpl(t, tm.suggestFetch, d)
	wantAll(t, "feed suggest v2", out, `class="v2-card v2-auth v2-feedsug"`, "Join in", `data-form-name="feed-suggest"`, `id="field-feed-url"`,
		`id="org-existing-fields" data-disable-hidden hidden`, `function switchOrgTab`, `class="hp-field" tabindex="-1"`)
	if strings.Contains(out, `style="display:none!important"`) {
		t.Error("honeypot inline style still there")
	}
	cfg := v2Config(t)
	rec := httptest.NewRecorder()
	renderTemplate(rec, tm.suggestFetch, tmplData(httptest.NewRequest(http.MethodGet, "/feeds/suggest?lang=en", nil), cfg, loadI18n(""), "T", d))
	if v1 := rec.Body.String(); !strings.Contains(v1, `id="field-feed-url"`) || !strings.Contains(v1, `class="suggest-wrap"`) {
		t.Errorf("v1 feed suggest page lost the shared form")
	}
}
