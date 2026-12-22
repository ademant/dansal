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
		`alt<span class="v2-brand-tld">.example</span>`,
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
