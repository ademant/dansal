package main

import (
	"database/sql"
	"encoding/json"
	"html/template"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func seoTestStrings(t *testing.T, lang string) I18nStrings {
	t.Helper()
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	siteCfg = newSiteSettingsCache(db)
	return loadI18n("").Strings(lang)
}

// #2227: dance styles for town/venue titles — upcoming events win over past
// ones, most frequent first, capped, cancelled events ignored.
func TestDanceStyles(t *testing.T) {
	strs := seoTestStrings(t, "de")
	ev := func(cancelled bool, names ...string) Event { return Event{DanceNames: names, IsCancelled: cancelled} }
	upcoming := []Event{ev(false, "Volkstanz"), ev(false, "Volkstanz", "balfolk"), ev(true, "tango")}
	past := []Event{ev(false, "swedish"), ev(false, "swedish")}

	if got := danceStyles(strs, upcoming, past); strings.Join(got, "|") != "Volkstanz|Balfolk" {
		t.Errorf("upcoming styles = %q", got)
	}
	if got := danceStyles(strs, nil, past); strings.Join(got, "|") != "Schwedische Tänze" {
		t.Errorf("past fallback = %q", got)
	}
	if got := danceStyles(strs, nil, nil); len(got) != 0 {
		t.Errorf("no events = %q", got)
	}
	many := []Event{ev(false, "a", "b", "c", "d")}
	if got := danceStyles(strs, many, nil); len(got) != maxSEOStyles {
		t.Errorf("cap: %q", got)
	}
	if got := stylesTitle(strs, []string{"Balfolk", "Volkstanz"}, "Nürnberg"); got != "Balfolk & Volkstanz in Nürnberg" {
		t.Errorf("stylesTitle = %q", got)
	}
	if got := stylesTitle(strs, nil, "Nürnberg"); got != "" {
		t.Errorf("stylesTitle without styles = %q", got)
	}
}

// #2227: short descriptions are padded to metaDescMinLen, never past
// metaDescMaxLen; venue descriptions are never just "name, town, country".
func TestSEODescriptionsPadded(t *testing.T) {
	strs := seoTestStrings(t, "de")
	if got := padDescription("Kurz", "Volkstanz", "Tail text"); got != "Kurz – Volkstanz – Tail text" {
		t.Errorf("pad = %q", got)
	}
	long := strings.Repeat("x ", 40)
	if got := padDescription(long, "tail"); got != long {
		t.Errorf("long text padded: %q", got)
	}
	if got := padDescription("Kurz", strings.Repeat("y", 200)); got != "Kurz" {
		t.Errorf("over-long part appended: %q", got)
	}

	loc := Location{Location: "Anker", Town: "Leipzig", Address: "Renftstraße 1", Zipcode: "04159"}
	past := []Event{{StartTime: "2026-10-03T19:00:00Z", DanceNames: []string{"balfolk"}}}
	got := venueMetaDescription(strs, "de", "de", "Anker, Leipzig", loc, nil, past)
	for _, want := range []string{"Anker, Leipzig", "noch keine neuen Termine", "letzte Veranstaltung am 03.10.2026", "Balfolk"} {
		if !strings.Contains(got, want) {
			t.Errorf("venue description misses %q: %q", want, got)
		}
	}
	if n := utf8.RuneCountInString(got); n < metaDescMinLen || n > metaDescMaxLen {
		t.Errorf("venue description length %d: %q", n, got)
	}
	bare := venueMetaDescription(strs, "de", "de", "Anker, Leipzig", loc, nil, nil)
	if n := utf8.RuneCountInString(bare); n < metaDescMinLen || !strings.Contains(bare, "Renftstraße 1, 04159 Leipzig") {
		t.Errorf("venue without events: %q", bare)
	}
}

// #2227: venue titles name the town once; long titles drop the site name;
// long event titles are trimmed, town and date kept.
func TestSEOTitles(t *testing.T) {
	strs := seoTestStrings(t, "de")
	if got := venueSEOTitle(strs, "Burgerwirt", "Helfenbrunn"); strings.Count(got, "Helfenbrunn") != 1 {
		t.Errorf("venue title = %q", got)
	}
	if got := venueSEOTitle(strs, "Kulturhaus Marburg", "Marburg"); strings.Count(got, "Marburg") != 1 {
		t.Errorf("venue title repeats town: %q", got)
	}

	td := TemplateData{Title: "Kurz", SiteName: "Balfolk Kalender"}
	if td.DocTitle() != "Kurz — Balfolk Kalender" {
		t.Errorf("short DocTitle = %q", td.DocTitle())
	}
	td.Title = strings.Repeat("Langer Titel ", 6)
	if td.DocTitle() != td.Title {
		t.Errorf("long DocTitle keeps suffix: %q", td.DocTitle())
	}

	e := Event{
		Title:     `20:00-23:30 *Tanzfete* im Pfälzer Schloss!! (Musik: Miriquidi / Tanzanleitung: Maren)`,
		StartTime: "2026-11-06T19:00:00Z",
		Location:  &Location{Town: "Groß-Umstadt"},
	}
	got := eventPageTitle(e, "de")
	if n := utf8.RuneCountInString(got); n > eventTitleMaxLen {
		t.Errorf("event title length %d: %q", n, got)
	}
	if !strings.HasSuffix(got, "– Groß-Umstadt, 06. Nov 2026") || !strings.Contains(got, "…") {
		t.Errorf("event title = %q", got)
	}
}

// #2230: the public styles are those with events; the sitemap lists only
// styles with upcoming events; shipped styles get translated names.
func TestDanceStylePublicLists(t *testing.T) {
	strs := seoTestStrings(t, "de")
	dances := []Dance{
		{ID: 1, Name: "balfolk", Slug: "balfolk", EventCount: 10, UpcomingCount: 4},
		{ID: 2, Name: "Volkstanz", Slug: "volkstanz", EventCount: 6, UpcomingCount: 9},
		{ID: 3, Name: "bretonic", Slug: "bretonic", EventCount: 2},
		{ID: 4, Name: "salsa", Slug: "salsa"},
	}
	styles := publicDanceStyles(strs, dances)
	var names []string
	for _, s := range styles {
		names = append(names, s.Name)
	}
	if strings.Join(names, "|") != "Volkstanz|Balfolk|Bretonische Tänze" {
		t.Errorf("public styles = %q", names)
	}
	var locs []string
	for _, u := range sitemapDanceURLs("https://x.test", dances) {
		locs = append(locs, u.Loc)
	}
	if strings.Join(locs, " ") != "https://x.test/dances https://x.test/dances/balfolk https://x.test/dances/volkstanz" {
		t.Errorf("sitemap = %q", locs)
	}
	if got := sitemapDanceURLs("https://x.test", dances[2:]); len(got) != 0 {
		t.Errorf("sitemap without upcoming styles = %v", got)
	}
}

// #2230: /dances/{slug} lists the style's upcoming events and towns; a style
// without events and an unknown slug are 404; no upcoming → past events.
func TestDanceStylePage(t *testing.T) {
	seoTestStrings(t, "de")
	future := time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/dances":
			json.NewEncoder(w).Encode([]Dance{
				{ID: 2, Name: "Volkstanz", Slug: "volkstanz", Description: "Tänze aus Bayern.", EventCount: 3, UpcomingCount: 1},
				{ID: 3, Name: "bretonic", Slug: "bretonic", EventCount: 1},
				{ID: 4, Name: "salsa", Slug: "salsa"},
			})
		case r.URL.Path == "/api/v1/tags":
			w.Write([]byte("[]"))
		case r.URL.Path == "/api/v1/events" && r.URL.Query().Get("dance_id") == "2":
			json.NewEncoder(w).Encode([]Event{{ID: 7, Title: "Kathreintanz", StartTime: future, DanceNames: []string{"Volkstanz"},
				Location: &Location{Location: "Gasthof", Town: "Dachau"}}})
		case r.URL.Path == "/api/v1/events" && r.URL.Query().Get("dance_id") == "3" && r.URL.Query().Get("include_past") == "true":
			json.NewEncoder(w).Encode([]Event{{ID: 8, Title: "Fest-noz 2025", StartTime: "2025-11-01T20:00:00Z"}})
		case r.URL.Path == "/api/v1/events":
			w.Write([]byte("[]"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	client := &DansalClient{BaseURL: api.URL, HTTP: api.Client()}
	h := danceStyleHandler(&Config{Domain: "example.test"}, loadTemplates(), client, loadI18n(""))
	get := func(slug string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/dances/"+slug+"?lang=de", nil)
		req.SetPathValue("slug", slug)
		rec := httptest.NewRecorder()
		h(rec, req)
		return rec
	}
	rec := get("volkstanz")
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("volkstanz: %d", rec.Code)
	}
	for _, want := range []string{"<h1>Volkstanz</h1>", `href="/events/7"`, `href="/city/dachau"`, "Tänze aus Bayern.", "<title>Volkstanz: Termine und Veranstaltungen"} {
		if !strings.Contains(body, want) {
			t.Errorf("volkstanz page misses %q", want)
		}
	}
	past := get("bretonic").Body.String()
	if !strings.Contains(past, "Bretonische Tänze") || !strings.Contains(past, `href="/events/8"`) || !strings.Contains(past, "Zurzeit keine kommenden Termine") {
		t.Error("bretonic: want past events and the no-upcoming note")
	}
	for _, slug := range []string{"salsa", "unknown"} {
		if rec := get(slug); rec.Code != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", slug, rec.Code)
		}
	}
}

// #2228: the next date on a past event's page — series first, then
// organiser + venue, organiser, venue; never the event itself, a cancelled,
// unpublished or already started event.
func TestPickNextDate(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	at := func(id int, d time.Duration) *Event {
		return &Event{ID: id, IsPublished: true, StartTime: now.Add(d).Format(time.RFC3339)}
	}
	series, orgVenue, org, venue := at(1, 24*time.Hour), at(2, 48*time.Hour), at(3, time.Hour), at(4, time.Hour)
	for _, tc := range []struct {
		name  string
		cands []*Event
		want  int
	}{
		{"series wins", []*Event{series, orgVenue, org, venue}, 1},
		{"no series → org+venue", []*Event{nil, orgVenue, org, venue}, 2},
		{"org", []*Event{nil, nil, org, venue}, 3},
		{"venue", []*Event{nil, nil, nil, venue}, 4},
		{"none", []*Event{nil, nil, nil, nil}, 0},
		{"self skipped", []*Event{at(99, time.Hour), nil, org, nil}, 3},
		{"started skipped", []*Event{at(5, -time.Hour), nil, nil, venue}, 4},
		{"cancelled skipped", []*Event{{ID: 6, IsPublished: true, IsCancelled: true, StartTime: series.StartTime}, nil, org, nil}, 3},
	} {
		got := pickNextDate(99, now, tc.cands...)
		if (got == nil && tc.want != 0) || (got != nil && got.ID != tc.want) {
			t.Errorf("%s: got %v, want %d", tc.name, got, tc.want)
		}
	}
	sib := []Event{{ID: 1, IsPublished: true, StartTime: "2026-01-01T19:00:00Z"}, *at(7, 72*time.Hour), *at(8, 96*time.Hour)}
	if got := firstUpcoming(sib, now); got == nil || got.ID != 7 {
		t.Errorf("firstUpcoming = %v, want 7", got)
	}
}

// #2228: the box renders on a past event with a next date; a future event
// has no box.
func TestEventNextDateBox(t *testing.T) {
	seoTestStrings(t, "de")
	render := func(ev Event, next *Event) string {
		req := httptest.NewRequest(http.MethodGet, "/events/1", nil)
		return renderPageHTML(t, func(ts *Templates) *template.Template { return ts.event }, req, "x", EventData{Event: ev, NextDate: next, TagMap: map[string]Tag{}})
	}
	next := &Event{ID: 42, Title: "Nächster Ball", StartTime: "2027-01-09T19:00:00Z", Location: &Location{Location: "Saal", Town: "Köln"}}
	past := Event{ID: 1, Title: "Alter Ball", StartTime: "2025-01-01T19:00:00Z", EndTime: "2025-01-01T23:00:00Z"}
	html := render(past, next)
	if !strings.Contains(html, `class="evt-next-date"`) || !strings.Contains(html, `href="/events/42"`) || !strings.Contains(html, "Nächster Termin") {
		t.Error("past event: next-date box missing")
	}
	future := Event{ID: 1, Title: "Ball", StartTime: "2099-01-01T19:00:00Z", EndTime: "2099-01-01T23:00:00Z"}
	if strings.Contains(render(future, nil), `class="evt-next-date"`) {
		t.Error("future event shows the box")
	}
}

// #2229: /festivals defaults to next year from October or once this year's
// festivals are all over; ?year= still overrides (handler).
func TestDefaultFestivalYear(t *testing.T) {
	fest := func(start, end string, cancelled bool) Event {
		return Event{StartTime: start, EndTime: end, IsCancelled: cancelled}
	}
	all := []Event{
		fest("2026-07-10T10:00:00Z", "2026-07-12T18:00:00Z", false),
		fest("2026-09-20T10:00:00Z", "2026-09-21T18:00:00Z", false),
		fest("2027-05-01T10:00:00Z", "2027-05-02T18:00:00Z", false),
	}
	for _, tc := range []struct {
		now  string
		evs  []Event
		want int
	}{
		{"2026-06-15T12:00:00Z", all, 2026}, // festivals still ahead
		{"2026-09-21T12:00:00Z", all, 2026}, // last one still running
		{"2026-09-25T12:00:00Z", all, 2027}, // all over before October
		{"2026-10-01T00:00:00Z", all, 2027}, // October: next year anyway
		{"2026-12-18T12:00:00Z", all, 2027}, // December
		{"2026-09-01T12:00:00Z", []Event{fest("2026-09-20T10:00:00Z", "2026-09-21T18:00:00Z", true)}, 2027}, // only a cancelled one left
	} {
		now, _ := time.Parse(time.RFC3339, tc.now)
		if got := defaultFestivalYear(now, tc.evs); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.now, got, tc.want)
		}
	}
}

// #2231: the city page names the town's other-language names (display = 1)
// in a line and in Place.alternateName; a spelling variant (display = 0)
// is not shown; a town without aliases gets neither.
func TestCityAliasesShown(t *testing.T) {
	db := initDB(filepath.Join(t.TempDir(), "web.db"))
	defer db.Close()
	siteCfg = newSiteSettingsCache(db)
	db.Exec("INSERT INTO city_aliases(alias, canonical, display) VALUES ('Ratisbonne', 'Regensburg', 1), ('Ratisbona', 'Regensburg', 1), ('Regensbourg', 'Regensburg', 0)")
	if got := strings.Join(cityDisplayAliases(db, "regensburg"), "|"); got != "Ratisbona|Ratisbonne" {
		t.Errorf("display aliases = %q", got)
	}

	start := time.Now().Add(72 * time.Hour).UTC().Format(time.RFC3339)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/locations/cities":
			w.Write([]byte(`[{"town":"Regensburg","slug":"regensburg","event_count":1},{"town":"Passau","slug":"passau","event_count":1}]`))
		case "/api/v1/events":
			w.Write([]byte(`[{"id":1,"title":"Bal","start_time":"` + start + `","is_published":true}]`))
		default:
			w.Write([]byte(`[]`))
		}
	}))
	defer api.Close()
	h := cityHubHandler(&Config{Domain: "example.test"}, loadTemplates(), db, &DansalClient{BaseURL: api.URL, HTTP: api.Client()}, loadI18n(""))
	get := func(slug string) string {
		req := httptest.NewRequest(http.MethodGet, "/city/"+slug+"?lang=fr", nil)
		req.SetPathValue("slug", slug)
		rec := httptest.NewRecorder()
		h(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d", slug, rec.Code)
		}
		return rec.Body.String()
	}
	body := get("regensburg")
	if !strings.Contains(body, `<p class="city-aka">aussi appelée : Ratisbona, Ratisbonne</p>`) {
		t.Error("aka line missing")
	}
	if !strings.Contains(body, `"alternateName":["Ratisbona","Ratisbonne"]`) || !strings.Contains(body, `"@type":"Place"`) {
		t.Error("Place JSON-LD with alternateName missing")
	}
	if strings.Contains(body, "Regensbourg") {
		t.Error("hidden spelling variant shown")
	}
	plain := get("passau")
	if strings.Contains(plain, "city-aka") || strings.Contains(plain, "alternateName") {
		t.Error("town without aliases shows aka/alternateName")
	}
}
