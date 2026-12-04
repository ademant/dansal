package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRobotsTxtDisallowsWastedCrawlerPaths(t *testing.T) {
	rec := httptest.NewRecorder()
	robotsTxtHandler(&Config{Domain: "example.org"})(rec, httptest.NewRequest(http.MethodGet, "/robots.txt", nil))
	body := rec.Body.String()
	for _, want := range []string{
		"User-agent: *", "Disallow: /admin/", "Disallow: /api/",
		"Disallow: /events-more", "Disallow: /events-past", "Disallow: /search/", "Disallow: /search?\n",
		"Disallow: /tiles/", "Disallow: /login", "Disallow: /events/*/board",
		"Disallow: /events/*.ics$", "Sitemap: ",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("robots.txt missing %q:\n%s", want, body)
		}
	}
	// Pages and feeds stay crawlable.
	for _, bad := range []string{"Disallow: /events/\n", "Disallow: /feed", "Disallow: /\n", "Disallow: /search\n"} {
		if strings.Contains(body, bad) {
			t.Errorf("robots.txt must not contain %q", bad)
		}
	}
}

// TestNoindexInstance covers web.yaml noindex (#1940): robots.txt stays
// crawlable but drops the Sitemap line, every response carries the header,
// sitemaps are empty, every page has the robots meta tag, and IndexNow is
// switched off.
func TestNoindexInstance(t *testing.T) {
	cfg := &Config{Domain: "dev.example.org", NoIndex: true}

	rec := httptest.NewRecorder()
	robotsTxtHandler(cfg)(rec, httptest.NewRequest(http.MethodGet, "/robots.txt", nil))
	body := rec.Body.String()
	if strings.Contains(body, "Sitemap:") || strings.Contains(body, "Disallow: /\n") {
		t.Errorf("noindex robots.txt must stay crawlable and announce no sitemap:\n%s", body)
	}
	rec = httptest.NewRecorder()
	robotsTxtHandler(&Config{Domain: "example.org"})(rec, httptest.NewRequest(http.MethodGet, "/robots.txt", nil))
	if !strings.Contains(rec.Body.String(), "Sitemap: ") {
		t.Error("a normal instance lost its Sitemap line")
	}

	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	for _, tc := range []struct {
		on   bool
		want string
	}{{true, "noindex, nofollow"}, {false, ""}} {
		rec := httptest.NewRecorder()
		noindexMiddleware(tc.on)(inner).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/feed/events.ics", nil))
		if got := rec.Header().Get("X-Robots-Tag"); got != tc.want {
			t.Errorf("noindex=%v: X-Robots-Tag = %q, want %q", tc.on, got, tc.want)
		}
	}

	// The sitemap is answered without touching the API (nil client).
	for _, name := range []string{sitemapIndexName, sitemapCurrentName, sitemapArchiveName} {
		rec := httptest.NewRecorder()
		sitemapHandler(cfg, nil, name)(rec, httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil))
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "<url>") || !strings.Contains(rec.Body.String(), "urlset") {
			t.Errorf("%s: status %d body %q, want an empty urlset", name, rec.Code, rec.Body.String())
		}
	}

	// IndexNow follows the flag; restore afterwards.
	defer indexNowDisabled.Store(false)
	indexNowDisabled.Store(true)
	notifyIndexNowURLs("https://dev.example.org", "key", []string{"https://dev.example.org/events/1"}) // must return without a request
}

// TestNoindexMetaTag: base.html carries noindex,nofollow on a noindex
// instance, and the stale-event noindex,follow tag (#1934) is not doubled.
func TestNoindexMetaTag(t *testing.T) {
	ev := Event{ID: 1, Title: "Old Ball", StartTime: "2020-07-01T20:00:00+02:00"}
	site := `<meta name="robots" content="noindex, nofollow">`
	stale := `<meta name="robots" content="noindex, follow">`

	body := renderEventPageWithConfig(t, &Config{Domain: "example.test", NoIndex: true}, ev, EventData{NoIndex: true})
	if strings.Count(body, site) != 1 || strings.Contains(body, stale) {
		t.Errorf("noindex instance: want exactly one %s and no %s", site, stale)
	}
	body = renderEventPageWithConfig(t, &Config{Domain: "example.test"}, ev, EventData{NoIndex: true})
	if strings.Contains(body, site) || !strings.Contains(body, stale) {
		t.Errorf("normal instance: want only the stale-event tag")
	}
}
