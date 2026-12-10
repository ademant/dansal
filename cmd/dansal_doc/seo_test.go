package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// docTestApp builds an App over a temporary wiki directory (#2111).
func docTestApp(t *testing.T, cfg Config, files map[string]string) *App {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mod := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	os.Chtimes(filepath.Join(dir, "Home.md"), mod, mod)
	cfg.ContentDir = dir
	if cfg.IndexPage == "" {
		cfg.IndexPage = "Home"
	}
	app, err := newApp(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return app
}

var docTestFiles = map[string]string{
	"Home.md": "# dansal\n\n![intro](images/intro.svg)\n\n**dansal** ist eine [Plattform](https://example.org) für Tanzgemeinschaften – " +
		"von Bal-folk und Fest-noz über Tango bis hin zu Salsa-Festivals und Workshops. Sie richtet sich sowohl an Besucher, " +
		"die Veranstaltungen finden möchten, als auch an Veranstalter.\n\nZweiter Absatz.\n",
	"FAQ.md":      "---\ndescription: Häufige Fragen zu \"dansal\"\n---\n# FAQ\n\nText.\n",
	"_Sidebar.md": "- [Home](Home)\n",
}

func get(t *testing.T, h http.HandlerFunc, path string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec.Code, rec.Body.String()
}

func TestDocPageLangDescriptionCanonical(t *testing.T) {
	app := docTestApp(t, Config{Domain: "doc.example.test", Lang: "de"}, docTestFiles)

	_, body := get(t, app.handlePage, "/")
	for _, want := range []string{
		`<html lang="de">`,
		`<link rel="canonical" href="https://doc.example.test/">`,
		`<meta name="description" content="dansal ist eine Plattform für Tanzgemeinschaften – von Bal-folk`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("home lacks %s", want)
		}
	}
	d := app.pages["Home"].Description
	if n := len([]rune(d)); n > maxDescription || !strings.HasSuffix(d, "…") || strings.Contains(d, "intro") || strings.Contains(d, "Zweiter") {
		t.Errorf("home description (%d runes) %q", n, d)
	}

	_, body = get(t, app.handlePage, "/FAQ")
	if !strings.Contains(body, `content="Häufige Fragen zu &#34;dansal&#34;"`) || !strings.Contains(body, `href="https://doc.example.test/FAQ"`) {
		t.Errorf("FAQ head:\n%s", body[:min(len(body), 600)])
	}

	// Default language stays en; base_url wins over domain.
	app = docTestApp(t, Config{Domain: "doc.example.test", BaseURL: "https://hilfe.example.test"}, docTestFiles)
	_, body = get(t, app.handlePage, "/FAQ")
	if !strings.Contains(body, `<html lang="en">`) || !strings.Contains(body, `href="https://hilfe.example.test/FAQ"`) {
		t.Errorf("defaults: %s", body[:min(len(body), 400)])
	}
}

func TestDocRobotsAndSitemap(t *testing.T) {
	app := docTestApp(t, Config{Domain: "doc.example.test", BaseURL: "https://hilfe.example.test"}, docTestFiles)

	code, body := get(t, app.handleRobots, "/robots.txt")
	if code != 200 || body != "User-agent: *\nAllow: /\n\nSitemap: https://hilfe.example.test/sitemap.xml\n" {
		t.Errorf("robots %d %q", code, body)
	}

	code, body = get(t, app.handleSitemap, "/sitemap.xml")
	if code != 200 || !strings.HasPrefix(body, "<?xml") || !strings.Contains(body, `<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`) {
		t.Fatalf("sitemap %d %s", code, body)
	}
	for _, want := range []string{
		"<loc>https://hilfe.example.test/</loc>\n    <lastmod>2026-11-03</lastmod>",
		"<loc>https://hilfe.example.test/FAQ</loc>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("sitemap lacks %q:\n%s", want, body)
		}
	}
	if strings.Count(body, "<url>") != 2 || strings.Contains(body, "Sidebar") {
		t.Errorf("sitemap should list exactly the two pages:\n%s", body)
	}
}

func TestTruncateWords(t *testing.T) {
	if got := truncateWords("kurz  und\nknapp", 160); got != "kurz und knapp" {
		t.Errorf("%q", got)
	}
	if got := truncateWords("eins zwei drei vier", 12); got != "eins zwei…" {
		t.Errorf("%q", got)
	}
}
