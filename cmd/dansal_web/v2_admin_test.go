package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A v1 admin page on the v2 host renders inside the v2 admin frame
// (#2368): side menu with groups, current page marked, drawer button, the
// v2 admin stylesheet next to base.css; admin-only entries only for admins.
// The main domain keeps the v1 frame.
func TestV2AdminFrame(t *testing.T) {
	cfg := v2Config(t)
	tmpls, i18n := loadTemplates(), loadI18n("")
	render := func(role string) func(w http.ResponseWriter, r *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			td := tmplData(r, cfg, i18n, "Verwaltung", nil)
			td.User = &SessionUser{ID: 1, Role: role}
			renderTemplate(w, tmpls.adminManagement, td)
		}
	}
	body := v2Render(t, cfg, "/admin/series?lang=de", render("admin"))
	for _, want := range []string{
		`class="v2a`, `/static/base.css`, `/static/v2/admin.css`, `/static/v2/admin.js`,
		`id="v2a-menu-btn" aria-controls="v2a-side" aria-expanded="false"`,
		`<nav class="v2a-side" id="v2a-side" aria-label="Admin-Menü">`,
		`<h2>Termine</h2>`, `<h2>Verzeichnis</h2>`, `<h2>Import</h2>`, `<h2>System</h2>`,
		`<a href="/admin/series" aria-current="page">Terminserien</a>`,
		`<li><a href="/admin/oidc-providers"`, `id="form-check-msgs"`, `id="unusual-date-dialog"`,
		`<meta name="robots" content="noindex, nofollow">`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("v2 admin page lacks %q", want)
		}
	}
	if strings.Contains(body, `class="nav-hamburger"`) {
		t.Error("v2 admin page still has the v1 nav")
	}
	if user := v2Render(t, cfg, "/admin/events?lang=de", render("user")); strings.Contains(user, `<li><a href="/admin/oidc-providers"`) {
		t.Error("admin-only menu entry shown to a user")
	}
	rec := renderHost(t, cfg, "main.example", "/admin/series", render("admin"))
	if strings.Contains(rec, "v2a-side") || !strings.Contains(rec, `class="nav-hamburger"`) {
		t.Error("main domain no longer renders the v1 admin frame")
	}
}

// Every v1 admin page has a v2 version (#2368).
func TestV2AdminPagesLoaded(t *testing.T) {
	tmpls := loadTemplates()
	v1, v2 := tmpls.variantSets[variantV1][familyPages], tmpls.variantSets[variantV2][familyPages]
	for page := range v1 {
		if strings.HasPrefix(page, "admin_") && (v2[page] == nil || v2[page].Lookup("v2a-menu") == nil) {
			t.Errorf("%s has no v2 admin version", page)
		}
	}
}

// renderHost is v2Render for any host.
func renderHost(t *testing.T, cfg *Config, host, target string, render func(w http.ResponseWriter, r *http.Request)) string {
	t.Helper()
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, target, nil)
	r.Host = host
	uiVariantMiddleware(cfg)(http.HandlerFunc(render)).ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	return rec.Body.String()
}
