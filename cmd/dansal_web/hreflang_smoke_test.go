package main

import (
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestSmokeHreflangTags: no <link rel="alternate" hreflang> on any page and a
// canonical without ?lang= or filter query (#2226): only the frame is
// translated, so each page has one indexed version.
func TestSmokeHreflangTags(t *testing.T) {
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

	for _, tc := range []struct{ url, canonical string }{
		{"/events/12?lang=fr", "https://example.test/events/12"},
		{"/location/7?lang=pl", "https://example.test/location/7"},
		{"/agenda?location=7&lang=de", "https://example.test/agenda"},
		{"/organizations", "https://example.test/organizations"},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.url, nil)
		rec := httptest.NewRecorder()
		renderTemplate(rec, tmpls.orgs, tmplData(req, cfg, i18n, "test", OrgsListData{}))
		body, _ := io.ReadAll(rec.Body)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status=%d", tc.url, rec.Code)
		}
		out := string(body)
		if want := `<link rel="canonical" href="` + tc.canonical + `">`; !strings.Contains(out, want) {
			t.Errorf("%s: want %s", tc.url, want)
		}
		if strings.Contains(out, `<link rel="alternate" hreflang=`) {
			t.Errorf("%s: hreflang alternates still emitted", tc.url)
		}
	}

	// #1953: every page links all language versions in the footer, always
	// from the base URL — a ?lang= in the request never chains; nofollow
	// since the versions are not indexed (#2226).
	t.Run("footer language links", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/festivals?lang=fr", nil)
		rec := httptest.NewRecorder()
		td := tmplData(req, cfg, i18n, "test", OrgsListData{})
		renderTemplate(rec, tmpls.orgs, td)
		body, _ := io.ReadAll(rec.Body)
		out := string(body)
		i := strings.Index(out, `<nav class="footer-langs"`)
		if i < 0 {
			t.Fatal("footer-langs nav missing")
		}
		nav := out[i : i+strings.Index(out[i:], "</nav>")]
		for _, code := range []string{"br", "ca", "cs", "de", "en", "es", "fr", "it", "nl", "pl", "pt", "uk"} {
			want := `href="https://example.test/festivals?lang=` + code + `" rel="nofollow" hreflang="` + code + `"`
			if !strings.Contains(nav, want) {
				t.Errorf("footer link for %s missing (want %s)", code, want)
			}
		}
		if strings.Contains(nav, "lang=fr?lang") || strings.Contains(nav, "lang=fr&") {
			t.Errorf("footer links chain ?lang=: %s", nav)
		}
	})
}
