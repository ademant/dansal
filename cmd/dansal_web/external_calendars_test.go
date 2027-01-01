package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakePreviewAPI answers POST /api/v1/events/preview per feed URL; a feed
// URL in fail gets a 502.
type fakePreviewAPI struct {
	feeds map[string][]PreviewEvent
	fail  map[string]bool
	calls atomic.Int32
}

func (f *fakePreviewAPI) server(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/events/preview", func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		form, err := multipart.NewReader(r.Body, params["boundary"]).ReadForm(1 << 20)
		if err != nil {
			t.Errorf("multipart: %v", err)
			return
		}
		u := form.Value["url"][0]
		if f.fail[u] {
			http.Error(w, `{"error":"remote returned 500"}`, http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(f.feeds[u])
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func resetExtCalCache(t *testing.T) {
	t.Helper()
	extCalCache = sourceCache[extCalEvent]{}
	t.Cleanup(func() { extCalCache = sourceCache[extCalEvent]{} })
}

func TestExternalCalendars(t *testing.T) {
	resetExtCalCache(t)
	now := time.Now().UTC().Truncate(time.Minute)
	at := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }

	api := &fakePreviewAPI{feeds: map[string][]PreviewEvent{
		"https://frisse.example/cal.ics": {
			{Title: "Bal <b>folk</b>", StartTime: at(48 * time.Hour), EndTime: at(51 * time.Hour), Location: PreviewLoc{Location: "Zaal Leuven"}, Status: "new"},
			{Title: "Bal <b>folk</b>", StartTime: at(48 * time.Hour), EndTime: at(51 * time.Hour), Location: PreviewLoc{Location: "Zaal Leuven"}, Status: "new"}, // exact duplicate
			{Title: "Already in dansal", StartTime: at(72 * time.Hour), Status: "exists"},
			{Title: "Script link", StartTime: at(96 * time.Hour), URL: "javascript:alert(1)", Status: "new"},
			{Title: "Soon over", StartTime: at(time.Hour), EndTime: at(2 * time.Hour), Status: "new"},
		},
		"https://amta.example/feed.ics": {
			{Title: "Bal trad à Clermont", StartTime: at(24 * time.Hour), URL: "https://amta.example/e/1", Location: PreviewLoc{Location: "Salle des fêtes", Town: "Clermont"}, Status: "new"},
			{Title: "Conférence sur la cabrette", StartTime: at(30 * time.Hour), Status: "new"},
			{Title: "Concert", StartTime: at(36 * time.Hour), Status: "new"},
		},
	}}
	srv := api.server(t)
	client := &DansalClient{BaseURL: srv.URL, HTTP: srv.Client()}
	cfg := &Config{ExternalOverlayAPIKey: "k", ExternalCalendars: []ExternalCalendar{
		{Name: "Frissefolk", Country: "BE", Lang: "nl", FeedURL: "https://frisse.example/cal.ics", SiteURL: "https://frisse.example/"},
		{Name: "AMTA", Country: "FR", Lang: "fr", FeedURL: "https://amta.example/feed.ics", SiteURL: "https://amta.example/agenda", Include: []string{"bal"}, Exclude: []string{"conférence"}},
		{Name: "Leer", Country: "PT", Lang: "pt", FeedURL: "https://empty.example/x.ics", SiteURL: "https://empty.example/"},
	}}
	refreshExternalCalendars(cfg, client, now)

	got := abroadCountries(cfg, "de", now)
	if len(got) != 2 {
		t.Fatalf("countries = %+v, want BE and FR (PT has no events)", got)
	}
	be, fr := got[0], got[1]
	if be.Name != "Belgien" || fr.Name != "Frankreich" {
		t.Fatalf("names %q %q", be.Name, fr.Name)
	}
	// BE: duplicate collapsed, "exists" dropped → 3 (ball, script link, soon over).
	if be.Count != 3 || len(be.Calendars[0].Events) != 3 {
		t.Fatalf("BE = %+v", be)
	}
	for _, e := range be.Calendars[0].Events {
		if e.Link != "https://frisse.example/" {
			t.Fatalf("event without an http URL links to %q, want site_url", e.Link)
		}
	}
	if fr.Count != 1 || fr.Calendars[0].Events[0].Link != "https://amta.example/e/1" || fr.Calendars[0].Events[0].Place != "Salle des fêtes, Clermont" {
		t.Fatalf("FR = %+v", fr)
	}

	// Past dates drop out at render time, without a new fetch.
	later := now.Add(3 * time.Hour)
	if got := abroadCountries(cfg, "en", later); got[0].Count != 2 {
		t.Fatalf("BE after the first event ended: %d", got[0].Count)
	}

	// A failed source keeps its last result for 72 h; others unaffected.
	api.fail = map[string]bool{"https://frisse.example/cal.ics": true}
	api.feeds["https://amta.example/feed.ics"] = append(api.feeds["https://amta.example/feed.ics"],
		PreviewEvent{Title: "Grand bal", StartTime: at(40 * time.Hour), Status: "new"})
	refreshExternalCalendars(cfg, client, now.Add(24*time.Hour))
	got = abroadCountries(cfg, "en", now.Add(25*time.Hour))
	// BE from the kept result; FR fresh (Clermont is over by now).
	if len(got) != 2 || got[0].Code != "BE" || got[1].Count != 1 || got[1].Calendars[0].Events[0].Title != "Grand bal" {
		t.Fatalf("after a failed BE fetch: %+v", got)
	}
	if got := abroadCountries(cfg, "en", now.Add(24*time.Hour+externalKeepFor+time.Minute)); len(got) != 0 {
		t.Fatalf("results older than 72 h still shown: %+v", got)
	}
}

func TestExternalCalendarsNotConfigured(t *testing.T) {
	resetExtCalCache(t)
	api := &fakePreviewAPI{}
	srv := api.server(t)
	client := &DansalClient{BaseURL: srv.URL, HTTP: srv.Client()}
	cfg := &Config{ExternalOverlayAPIKey: "k"}
	startExternalCalendars(cfg, client) // returns at once
	refreshExternalCalendars(cfg, client, time.Now())
	if api.calls.Load() != 0 {
		t.Fatal("requests without configured calendars")
	}
	if abroadCountries(cfg, "en", time.Now()) != nil {
		t.Fatal("section without configuration")
	}
	// An invalid entry (site_url not http) is skipped, not fetched.
	cfg.ExternalCalendars = []ExternalCalendar{{Name: "X", Country: "FR", FeedURL: "https://x.example/f.ics", SiteURL: "javascript:alert(1)"}}
	refreshExternalCalendars(cfg, client, time.Now())
	if api.calls.Load() != 0 {
		t.Fatal("invalid calendar fetched")
	}
}

// #2392: the overlay keeps a failed source's pins too.
func TestOverlayKeepsFailedSource(t *testing.T) {
	overlayCache = sourceCache[geoEvent]{}
	t.Cleanup(func() { overlayCache = sourceCache[geoEvent]{} })
	now := time.Now()
	overlayCache.update("a", []geoEvent{{Title: "A"}}, nil, now)
	overlayCache.update("a", nil, errors.New("boom"), now.Add(time.Hour))
	if got := overlayCache.get("a", now.Add(time.Hour)); len(got) != 1 {
		t.Fatalf("pins lost after a failed fetch: %v", got)
	}
	if got := overlayCache.get("a", now.Add(externalKeepFor+time.Minute)); got != nil {
		t.Fatal("pins kept past 72 h")
	}
}

// Both home templates render the section escaped; the page variant has none.
func TestAbroadSectionRenders(t *testing.T) {
	sdb, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer sdb.Close()
	sdb.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	oldSite := siteCfg
	siteCfg = newSiteSettingsCache(sdb)
	t.Cleanup(func() { siteCfg = oldSite })
	tmpls := loadTemplates()
	i18n := loadI18n("")
	cfg := &Config{Domain: "example.test", SiteName: "Example"}
	data := IndexData{Abroad: []AbroadCountry{{Code: "BE", Name: "Belgium", Count: 1, Calendars: []AbroadCalendar{{
		Name: "Frissefolk", Lang: "nl", SiteURL: "https://frisse.example/",
		Events: []AbroadEvent{{Title: "Bal <script>x</script>", Start: "2099-05-01T20:00:00+02:00", Link: "https://frisse.example/"}}, Total: 1,
	}}}}}
	page, err := templateFS.ReadFile("templates/page/index.html")
	if err != nil || strings.Contains(string(page), "abroad-calendars") {
		t.Fatalf("page variant index: %v / has the section", err)
	}
	for _, v := range []templateVariant{variantV1, variantV2} {
		req := withUIVariant(httptest.NewRequest(http.MethodGet, "/", nil), v)
		td := tmplData(req, cfg, i18n, "Test", data)
		rec := httptest.NewRecorder()
		renderTemplate(rec, tmpls.page(req, "index"), td)
		body := rec.Body.String()
		if !strings.Contains(body, `class="abroad"`) || !strings.Contains(body, `<summary>`) || !strings.Contains(body, `lang="nl"`) {
			t.Fatalf("%s: section missing", v)
		}
		if strings.Contains(body, "<script>x</script>") || !strings.Contains(body, "Bal &lt;script&gt;x&lt;/script&gt;") {
			t.Fatalf("%s: title not escaped", v)
		}
		if i := strings.Index(body, `class="abroad"`); strings.Contains(body[i:i+2000], ` style="`) {
			t.Fatalf("%s: inline style in the section", v)
		}
	}
}
