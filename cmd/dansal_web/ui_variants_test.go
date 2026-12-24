package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func variantTestConfig(t *testing.T) *Config {
	t.Helper()
	cfg := &Config{
		Domain:                 "main.example",
		UIVariants:             map[string]string{"Alt.Example": "v2"},
		UIVariantOIDCProviders: map[string][]int{"alt.example": {2}},
	}
	if err := cfg.validateUIVariants(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// variantRequest builds a request for host as it reaches the handlers, i.e.
// after uiVariantMiddleware.
func variantRequest(cfg *Config, method, host, target string) *http.Request {
	r := httptest.NewRequest(method, target, nil)
	r.Host = host
	return withUIVariant(r, cfg.uiVariantForHost(r.Host))
}

func TestUIVariantConfig(t *testing.T) {
	cfg := variantTestConfig(t)
	for host, want := range map[string]templateVariant{
		"main.example":      variantV1,
		"alt.example":       variantV2,
		"ALT.example:443":   variantV2,
		"alt.example.":      variantV2,
		"evil.example":      variantV1,
		"":                  variantV1,
		"main.example:8080": variantV1,
	} {
		if got := cfg.uiVariantForHost(host); got != want {
			t.Errorf("uiVariantForHost(%q) = %q, want %q", host, got, want)
		}
	}
	if got := strings.Join(cfg.allowedDomains(), ","); got != "main.example,alt.example" {
		t.Errorf("allowedDomains = %s", got)
	}
	for _, bad := range []map[string]string{
		{"alt.example": "v3"},
		{"no-dot": "v2"},
		{"alt.example/x": "v2"},
	} {
		c := &Config{Domain: "main.example", UIVariants: bad}
		if err := c.validateUIVariants(); err == nil {
			t.Errorf("validateUIVariants(%v) = nil, want error", bad)
		}
	}
	c := &Config{Domain: "main.example", UIVariantOIDCProviders: map[string][]int{"other.example": {1}}}
	if err := c.validateUIVariants(); err == nil {
		t.Error("ui_variant_oidc_providers for an unlisted host must be refused")
	}
}

// Links in mails use the requesting domain only when it is allowlisted;
// an arbitrary Host header falls back to the main domain.
func TestRequestBaseURL(t *testing.T) {
	cfg := variantTestConfig(t)
	for host, want := range map[string]string{
		"main.example":     "https://main.example",
		"alt.example":      "https://alt.example",
		"Alt.Example:8443": "https://alt.example",
		"evil.example":     "https://main.example",
		"":                 "https://main.example",
	} {
		r := httptest.NewRequest(http.MethodPost, "/magic", nil)
		r.Host = host
		if got := cfg.requestBaseURL(r); got != want {
			t.Errorf("requestBaseURL(Host=%q) = %q, want %q", host, got, want)
		}
	}
}

func TestUIVariantOIDCFilter(t *testing.T) {
	cfg := variantTestConfig(t)
	providers := []OIDCProvider{{ID: 1}, {ID: 2}, {ID: 3}}
	main := variantRequest(cfg, http.MethodGet, "main.example", "/login")
	if got := cfg.filterOIDCProviders(main, providers); len(got) != 3 {
		t.Errorf("main domain: %d providers, want 3", len(got))
	}
	alt := variantRequest(cfg, http.MethodGet, "alt.example", "/login")
	got := cfg.filterOIDCProviders(alt, providers)
	if len(got) != 1 || got[0].ID != 2 {
		t.Errorf("alt domain: %+v, want only provider 2", got)
	}
	if cfg.oidcProviderAllowed(alt, 1) || !cfg.oidcProviderAllowed(alt, 2) || !cfg.oidcProviderAllowed(main, 1) {
		t.Error("oidcProviderAllowed disagrees with ui_variant_oidc_providers")
	}
}

func TestUIVariantAPGuard(t *testing.T) {
	cfg := variantTestConfig(t)
	h := uiVariantMiddleware(cfg)(uiVariantAPGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})))
	refused := []string{
		"/.well-known/webfinger?resource=acct:x@alt.example", "/.well-known/nodeinfo", "/nodeinfo/2.1",
		"/.well-known/host-meta", "/actors", "/inbox", "/org/folk/inbox", "/org/folk/outbox",
		"/org/folk/followers", "/tags/bal-folk/inbox", "/events/12/ap-event",
		"/federation/u/folk/inbox", "/.well-known/passkey-endpoints", "/.well-known/webauthn",
	}
	// #2333: passkey sign-in works on a second domain through related origins.
	allowed := []string{"/", "/org/folk", "/events/12", "/login", "/robots.txt", "/tags/bal-folk",
		"/auth/webauthn/login/begin", "/settings/passkeys/register/begin", "/invites/abc/webauthn/begin"}
	for _, p := range refused {
		for host, want := range map[string]int{"alt.example": http.StatusNotFound, "main.example": http.StatusTeapot} {
			rec := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodGet, p, nil)
			r.Host = host
			h.ServeHTTP(rec, r)
			if rec.Code != want {
				t.Errorf("%s %s: %d, want %d", host, p, rec.Code, want)
			}
		}
	}
	for _, p := range allowed {
		rec := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, p, nil)
		r.Host = "alt.example"
		h.ServeHTTP(rec, r)
		if rec.Code != http.StatusTeapot {
			t.Errorf("alt.example %s: %d, want passed through", p, rec.Code)
		}
	}
}

func TestUIVariantNoAPNegotiation(t *testing.T) {
	cfg := variantTestConfig(t)
	for host, want := range map[string]bool{"main.example": true, "alt.example": false} {
		r := variantRequest(cfg, http.MethodGet, host, "/org/folk")
		r.Header.Set("Accept", "application/activity+json")
		if got := negotiateAP(httptest.NewRecorder(), r); got != want {
			t.Errorf("%s: negotiateAP = %v, want %v", host, got, want)
		}
	}
}

func TestUIVariantCanonical(t *testing.T) {
	cfg := variantTestConfig(t)
	r := variantRequest(cfg, http.MethodGet, "alt.example", "/events/12?lang=fr")
	td := tmplData(r, cfg, loadI18n(""), "test", nil)
	if td.CanonicalURL != "https://main.example/events/12" {
		t.Errorf("canonical = %q, want the main domain", td.CanonicalURL)
	}
	if td.HreflangBaseURL != "https://alt.example/events/12" {
		t.Errorf("language links base = %q, want the visitor's domain", td.HreflangBaseURL)
	}
	if td.UIVariant != variantV2 {
		t.Errorf("UIVariant = %q", td.UIVariant)
	}
	main := tmplData(variantRequest(cfg, http.MethodGet, "main.example", "/events/12"), cfg, loadI18n(""), "test", nil)
	if main.CanonicalURL != main.HreflangBaseURL || main.UIVariant != variantV1 {
		t.Errorf("main domain changed: canonical %q, base %q, variant %q", main.CanonicalURL, main.HreflangBaseURL, main.UIVariant)
	}
}

func TestUIVariantRobotsSitemapLLMs(t *testing.T) {
	cfg := variantTestConfig(t)

	rec := httptest.NewRecorder()
	robotsTxtHandler(cfg)(rec, variantRequest(cfg, http.MethodGet, "alt.example", "/robots.txt"))
	body := rec.Body.String()
	if strings.Contains(body, "Sitemap:") {
		t.Errorf("alt robots.txt announces a sitemap:\n%s", body)
	}
	if strings.Contains(body, "Disallow: /\n") {
		t.Errorf("alt robots.txt must stay crawlable:\n%s", body)
	}

	rec = httptest.NewRecorder()
	sitemapHandler(cfg, nil, "index")(rec, variantRequest(cfg, http.MethodGet, "alt.example", "/sitemap.xml"))
	if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != "https://main.example/sitemap.xml" {
		t.Errorf("alt sitemap: %d %q, want 301 to the main domain", rec.Code, rec.Header().Get("Location"))
	}

	rec = httptest.NewRecorder()
	llmsTxtHandler(cfg)(rec, variantRequest(cfg, http.MethodGet, "alt.example", "/llms.txt"))
	body = rec.Body.String()
	if !strings.HasPrefix(body, "> Alternative view of https://main.example") {
		t.Errorf("alt llms.txt does not start with the pointer to the main domain:\n%.200s", body)
	}
	if strings.Contains(body, "alt.example") {
		t.Error("alt llms.txt lists second-domain URLs")
	}
	rec = httptest.NewRecorder()
	llmsTxtHandler(cfg)(rec, variantRequest(cfg, http.MethodGet, "main.example", "/llms.txt"))
	if strings.Contains(rec.Body.String(), "Alternative view") {
		t.Error("main llms.txt changed")
	}
}

func TestUIVariantAdminOrigin(t *testing.T) {
	old := allowedAdminHosts()
	t.Cleanup(func() { adminAllowedHosts.Store(old) })
	setAdminAllowedDomains(variantTestConfig(t))
	for origin, want := range map[string]bool{
		"https://main.example": true,
		"https://alt.example":  true,
		"https://ALT.example":  true,
		"https://evil.example": false,
	} {
		r := httptest.NewRequest(http.MethodPost, "/admin/x", nil)
		r.Header.Set("Origin", origin)
		if got := checkAdminOrigin(r); got != want {
			t.Errorf("Origin %s: %v, want %v", origin, got, want)
		}
	}
}

// The footer note links the same page on the main domain, and the passkey
// buttons start hidden for base.js's related-origins check (#2333), only on
// the second domain.
func TestUIVariantLoginPage(t *testing.T) {
	cfg := variantTestConfig(t)
	tmpls := loadTemplates()
	i18n := loadI18n("")
	for host, alt := range map[string]bool{"alt.example": true, "main.example": false} {
		r := variantRequest(cfg, http.MethodGet, host, "/login")
		rec := httptest.NewRecorder()
		renderTemplate(rec, tmpls.login, tmplData(r, cfg, i18n, "test", LoginPageData{TelegramLogin: true}))
		body := rec.Body.String()
		if got := strings.Contains(body, `class="footer-alt-view"><a href="https://main.example/login"`); got != alt {
			t.Errorf("%s: footer note present = %v, want %v", host, got, alt)
		}
		if !strings.Contains(body, `id="btn-passkey-instant"`) {
			t.Errorf("%s: passkey button missing", host)
		}
		if got := strings.Contains(body, `hidden data-related-origin`); got != alt {
			t.Errorf("%s: passkey button gated by related origins = %v, want %v", host, got, alt)
		}
		if !strings.Contains(body, `data-args='["telegram"]'`) {
			t.Errorf("%s: Telegram magic link missing", host)
		}
	}
}
