package main

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// #2006: the newcomer guide at /guide is editor-written Markdown from
// site_settings (guide_<lang>); without text it doesn't exist and isn't linked.

func guideTestSetup(t *testing.T, texts map[string]string) {
	t.Helper()
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	for k, v := range texts {
		setSiteSetting(db, k, v)
	}
	siteCfg = newSiteSettingsCache(db)
}

func getGuide(t *testing.T, target string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	guideHandler(&Config{Domain: "example.test"}, loadTemplates(), loadI18n(""))(rec, httptest.NewRequest(http.MethodGet, target, nil))
	return rec
}

const guideDE = "# Balfolk für Einsteiger\n\nBeim **Balfolk** tanzen alle zu [Live-Musik](https://example.org) – Paar-, Kreis- und Kettentänze.\n\n## Was passiert auf einem Ball?\n\n- Tanzen\n"

func TestGuideHiddenWithoutText(t *testing.T) {
	guideTestSetup(t, nil)
	if rec := getGuide(t, "/guide"); rec.Code != http.StatusNotFound {
		t.Errorf("status %d, want 404 without text", rec.Code)
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	if td := tmplData(req, &Config{Domain: "example.test"}, loadI18n(""), "x", nil); td.GuideURL != "" {
		t.Errorf("GuideURL = %q without text", td.GuideURL)
	}
}

func TestGuidePage(t *testing.T) {
	guideTestSetup(t, map[string]string{"guide_de": guideDE, "guide_en": "# Bal folk for newcomers\n\nAt a bal folk everyone dances to live music."})

	rec := getGuide(t, "/guide?lang=de")
	body := rec.Body.String()
	for _, want := range []string{
		"<title>Balfolk für Einsteiger",
		`<meta name="description" content="Beim Balfolk tanzen alle zu Live-Musik – Paar-, Kreis- und Kettentänze.">`,
		`<link rel="canonical" href="https://example.test/guide">`, // default language: bare path (#2226)
		"<h2", "Was passiert auf einem Ball?",
		`<a href="/guide">Neu hier?</a>`, // footer link
	} {
		if !strings.Contains(body, want) {
			t.Errorf("de page misses %q", want)
		}
	}

	// French has no text: the English fallback is shown, canonical points at it.
	body = getGuide(t, "/guide?lang=fr").Body.String()
	if !strings.Contains(body, "Bal folk for newcomers") || !strings.Contains(body, `<link rel="canonical" href="https://example.test/guide?lang=en">`) {
		t.Error("fr: want English text with canonical ?lang=en")
	}
}

func TestGuideTitleAndDescription(t *testing.T) {
	for _, tc := range []struct{ md, title, desc string }{
		{guideDE, "Balfolk für Einsteiger", "Beim Balfolk tanzen alle zu Live-Musik – Paar-, Kreis- und Kettentänze."},
		{"Only a paragraph\nover two lines.", "", "Only a paragraph over two lines."},
		{"## Sub\n\n- list\n\n> quote\n\nReal text.", "", "Real text."},
	} {
		title, desc := guideTitleAndDescription(tc.md)
		if title != tc.title || desc != tc.desc {
			t.Errorf("%q → (%q, %q), want (%q, %q)", tc.md[:10], title, desc, tc.title, tc.desc)
		}
	}
}

func TestGuideLinkedFromHelp(t *testing.T) {
	guideTestSetup(t, map[string]string{"guide_en": "# Guide\n\nText."})
	rec := httptest.NewRecorder()
	helpHandler(&Config{Domain: "example.test"}, loadTemplates(), loadI18n(""), newHelpSystem(""))(rec, httptest.NewRequest(http.MethodGet, "/help?lang=en", nil))
	if !strings.Contains(rec.Body.String(), `<p class="help-guide-link">Never danced before? The introduction explains what to expect. <a href="/guide">New here? →</a></p>`) {
		t.Error("help page lacks the guide link")
	}
}

func TestGuideInSitemapOnlyWithText(t *testing.T) {
	api := sitemapFakeAPI(t, map[string]any{})
	defer api.Close()
	client := &DansalClient{BaseURL: api.URL, HTTP: api.Client()}
	for _, withText := range []bool{false, true} {
		texts := map[string]string{}
		if withText {
			texts["guide_de"] = guideDE
		}
		guideTestSetup(t, texts)
		parts, err := buildSitemaps(httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil), &Config{BaseURL: "https://example.test"}, client)
		if err != nil {
			t.Fatal(err)
		}
		if got := contains(parseURLs(t, parts[sitemapCurrentName].data), "/guide"); got != withText {
			t.Errorf("text=%v: /guide in sitemap = %v", withText, got)
		}
	}
}
