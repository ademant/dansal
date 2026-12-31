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

// TestRobotsTxtLangVariants covers #2133 and #2224: SEO tools and AI training crawlers
// get a named group that repeats every base disallow plus the ?lang= rules;
// the "*" group (search engines, AI search bots) keeps the language versions.
func TestRobotsTxtLangVariants(t *testing.T) {
	for _, noIndex := range []bool{false, true} {
		rec := httptest.NewRecorder()
		robotsTxtHandler(&Config{Domain: "example.org", NoIndex: noIndex})(rec, httptest.NewRequest(http.MethodGet, "/robots.txt", nil))
		named, star, ok := strings.Cut(rec.Body.String(), "User-agent: *\n")
		if !ok {
			t.Fatalf("noindex=%v: no \"User-agent: *\" group:\n%s", noIndex, rec.Body.String())
		}
		for _, ua := range append([]string{"PetalBot", "meta-webindexer", "ClaudeBot", "Amzn-SearchBot", "Claude-SearchBot", "SERankingBacklinksBot"}, robotsLangBots...) { // #2224, #2290, #2386
			if !strings.Contains(named, "User-agent: "+ua+"\n") {
				t.Errorf("noindex=%v: named group missing %s", noIndex, ua)
			}
		}
		for _, want := range append(strings.Split(strings.TrimSpace(robotsDisallowBlock), "\n"), "Disallow: /*?lang=", "Disallow: /*&lang=") {
			if !strings.Contains(named, want+"\n") {
				t.Errorf("noindex=%v: named group missing %q", noIndex, want)
			}
		}
		for _, ua := range []string{"Googlebot", "bingbot", "OAI-SearchBot", "PerplexityBot"} {
			if strings.Contains(named, ua) {
				t.Errorf("noindex=%v: %s must not be in the named group", noIndex, ua)
			}
		}
		if strings.Contains(star, "lang=") {
			t.Errorf("noindex=%v: \"*\" group must keep ?lang= crawlable:\n%s", noIndex, star)
		}
		if strings.Contains(star, "Disallow: /?\n") {
			t.Errorf("noindex=%v: \"*\" group must keep home page filters crawlable:\n%s", noIndex, star)
		}
	}
}

// TestRobotsTxtHomeFilterBots covers #2386: ElevenlabsCrawler gets its own
// group with the full disallow block plus "Disallow: /?" (home page filter
// combinations); "/" itself stays allowed, and no ?lang= rule is added.
func TestRobotsTxtHomeFilterBots(t *testing.T) {
	for _, noIndex := range []bool{false, true} {
		rec := httptest.NewRecorder()
		robotsTxtHandler(&Config{Domain: "example.org", NoIndex: noIndex})(rec, httptest.NewRequest(http.MethodGet, "/robots.txt", nil))
		var group string
		for g := range strings.SplitSeq(rec.Body.String(), "\n\n") {
			if strings.Contains(g, "User-agent: ElevenlabsCrawler\n") {
				group = g + "\n"
			}
		}
		if group == "" {
			t.Fatalf("noindex=%v: no ElevenlabsCrawler group:\n%s", noIndex, rec.Body.String())
		}
		for _, want := range append(strings.Split(strings.TrimSpace(robotsDisallowBlock), "\n"), "Disallow: /?") {
			if !strings.Contains(group, want+"\n") {
				t.Errorf("noindex=%v: ElevenlabsCrawler group missing %q:\n%s", noIndex, want, group)
			}
		}
		for _, bad := range []string{"Disallow: /\n", "lang=", "User-agent: *"} {
			if strings.Contains(group, bad) {
				t.Errorf("noindex=%v: ElevenlabsCrawler group must not contain %q", noIndex, bad)
			}
		}
		if strings.Count(rec.Body.String(), "User-agent: ElevenlabsCrawler") != 1 {
			t.Errorf("noindex=%v: ElevenlabsCrawler in more than one group", noIndex)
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
