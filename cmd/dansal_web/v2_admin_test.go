package main

import (
	"context"
	"html/template"
	"net/http"
	"net/http/httptest"
	"net/url"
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

// The review inbox (#2369): queue tabs with counts, the open queue's items
// with their actions (return= back to the inbox), admin-only queues hidden
// for users, the empty state, and the frame's menu group and badge.
func TestAdminReviewInbox(t *testing.T) {
	cfg := v2Config(t)
	dbConn := initDB(":memory:")
	defer dbConn.Close()
	siteCfg = newSiteSettingsCache(dbConn)
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/events" {
			gotQuery = r.URL.RawQuery
			w.Write([]byte(`[{"id":7,"title":"Bal Folk mit Duo B","start_time":"2020-01-22T20:00:00+01:00","suggester_email":"a@example.org","email_verified":true,"created_at":"2026-12-20T10:00:00Z"}]`))
			return
		}
		w.Write([]byte("[]"))
	}))
	defer srv.Close()
	client := &DansalClient{BaseURL: srv.URL, HTTP: srv.Client()}
	h := adminReviewHandler(cfg, loadTemplates(), client, loadI18n(""))
	att := DashboardAttention{Suggestions: 1, PossibleDuplicates: 2, ImportReview: 3, RemoteImages: 1}
	get := func(target, role string) string {
		return v2Render(t, cfg, target, func(w http.ResponseWriter, r *http.Request) {
			r = withSessionUser(r, &SessionUser{ID: 1, Role: role})
			r = r.WithContext(context.WithValue(r.Context(), ctxDashboardAttention, att))
			h(w, r)
		})
	}
	body := get("/admin/review?q=suggestions&lang=de", "admin")
	if !strings.Contains(gotQuery, "review_queue=suggestions") {
		t.Errorf("suggestions queue query = %q", gotQuery)
	}
	for _, want := range []string{
		`<h1>Zu prüfen</h1>`, `7 Einträge warten`,
		`<a href="/admin/review?q=suggestions" aria-current="page">Vorschläge <span class="rv-n">1</span></a>`,
		`<a href="/admin/review?q=imports">Importe <span class="rv-n">3</span></a>`,
		`<a href="/admin/events/7/edit">Bal Folk mit Duo B</a>`, `Datum liegt in der Vergangenheit`,
		`action="/admin/events/7/publish"`, `action="/admin/events/7/decline"`,
		`<input type="hidden" name="return" value="/admin/review?q=suggestions">`,
		`action="/admin/events/bulk-publish"`,
		`<h2>Zu prüfen</h2>`, `<a href="/admin/review?q=suggestions" aria-current="page">Vorschläge<span class="v2a-n">1</span></a>`,
		`href="/admin/review" aria-label="Admin: 7 Einträge warten">Admin <span class="v2a-count" aria-hidden="true">7</span>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("inbox lacks %q", want)
		}
	}
	user := get("/admin/review?q=imports&lang=de", "user")
	if strings.Contains(user, `q=imports"`) || strings.Contains(user, `q=photos"`) {
		t.Error("admin-only queues shown to a user")
	}
	empty := get("/admin/review?q=bookings&lang=de", "admin")
	if !strings.Contains(empty, `<strong>Alles geprüft</strong>`) {
		t.Error("empty queue lacks the empty state")
	}
}

// return= only sends an action back to the inbox, never elsewhere.
func TestReviewReturn(t *testing.T) {
	for in, want := range map[string]string{
		"/admin/review?q=imports":                   "/admin/review?q=imports",
		"/admin/review?q=photos&history=1":          "/admin/review?q=photos&history=1",
		"/admin/review?q=edits&history=1":           "/admin/review?q=edits", // history only for imports/photos
		"/admin/review?q=nope":                      "/admin/review",
		"/admin/review?q=edits&next=//evil":         "/admin/review?q=edits",
		"/admin/review":                             "/admin/review",
		"/admin/reviewer":                           "/fallback",
		"/admin/review/../events":                   "/fallback",
		"/admin/review\\evil.example":               "/fallback",
		"//evil.example/admin/review":               "/fallback",
		"/\\evil.example/admin/review":              "/fallback",
		"https://evil.example/admin/review?q=edits": "/fallback",
		"javascript:alert(1)":                       "/fallback",
		"/admin/events":                             "/fallback",
		"":                                          "/fallback",
	} {
		r := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(url.Values{"return": {in}}.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if got := reviewReturn(r, "/fallback"); got != want {
			t.Errorf("reviewReturn(%q) = %q, want %q", in, got, want)
		}
	}
}

// v2 admin pages (#2370–#2374): users filter row and stats, Feeds area
// tabs, org "waiting" notice, accessible section-nav toggles; the event
// form renders new/edit in the v2 frame.
func TestV2AdminPageAdditions(t *testing.T) {
	cfg := v2Config(t)
	tmpls := loadTemplates()
	users := AdminUsersData{IsAdmin: true, Users: []UserInfo{{ID: 3, DisplayName: "Anna", Email: "anna@example.org", Role: "admin"}, {ID: 4, Email: "bo@example.org", Role: "user", Disabled: true}},
		Orgs: []Organization{{ID: 5, Name: "Folk Club"}}, OrgMap: map[int]Organization{5: {ID: 5, Name: "Folk Club"}}, UserOrgs: map[int][]int{3: {5}}, MyOrgIDs: map[int]bool{}}
	users.Stats = userStats(users.Users, users.UserOrgs)
	body := v2RenderTmpl(t, cfg, "/admin/users?lang=de", tmpls.adminUsers, users, "admin")
	for _, want := range []string{`2 Nutzer · 1 Admins · 1 gesperrt · 1 ohne Organisation`, `id="uf-q"`, `<option value="none">Ohne Organisation</option>`,
		`id="uf-disabled"`, `data-q="anna anna@example.org #3" data-role="admin" data-orgs=" 5 " data-disabled="false"`, `data-orgs=" " data-disabled="true"`} {
		if !strings.Contains(body, want) {
			t.Errorf("users page lacks %q", want)
		}
	}
	feeds := v2RenderTmpl(t, cfg, "/admin/category-mappings?lang=de", tmpls.adminCategoryMappings, nil, "admin")
	for _, want := range []string{`<nav class="sub-tabs"`, `<a href="/admin/category-mappings" aria-current="page">`, `>Abgleich &amp; Aliase</a>`} {
		if !strings.Contains(feeds, want) {
			t.Errorf("feeds tabs lack %q", want)
		}
	}
	if user := v2RenderTmpl(t, cfg, "/admin/enrich?lang=de", tmpls.adminEnrich, AdminEnrichData{}, "user"); strings.Contains(user, `href="/admin/category-mappings"`) {
		t.Error("category mappings tab shown to a user")
	}
	for _, target := range []string{"/admin/events/new?lang=de", "/admin/events/7/edit?lang=de"} {
		form := v2RenderTmpl(t, cfg, target, tmpls.adminEventForm, AdminEventFormData{IsNew: strings.HasSuffix(target, "new?lang=de"), Event: Event{ID: 7, Title: "Bal"}}, "admin")
		for _, want := range []string{`v2a-side`, `id="evt-nav-toggle" aria-expanded="false" aria-controls="evt-nav"`, `id="sec-basic"`} {
			if !strings.Contains(form, want) {
				t.Errorf("%s lacks %q", target, want)
			}
		}
	}
}

func TestOrgWaitingCount(t *testing.T) {
	now, _ := parseTime("2026-12-25T12:00:00Z")
	evs := []Event{
		{StartTime: "2027-01-02T20:00:00Z"},                    // unpublished draft
		{StartTime: "2027-01-02T20:00:00Z", IsPublished: true}, // fine
		{StartTime: "2027-01-02T20:00:00Z", IsPublished: true, PendingEditJSON: "{}"},
		{StartTime: "2027-01-02T20:00:00Z", ImportRejected: true}, // decided
		{StartTime: "2026-12-01T20:00:00Z"},                       // past
		{StartTime: "2027-01-02T20:00:00Z", IsPublished: true, NeedsDuplicateReview: true},
	}
	if n := orgWaitingCount(evs, now); n != 3 {
		t.Errorf("orgWaitingCount = %d, want 3", n)
	}
}

// v2RenderTmpl renders one page template with data on the v2 host.
func v2RenderTmpl(t *testing.T, cfg *Config, target string, tmpl *template.Template, data any, role string) string {
	t.Helper()
	i18n := loadI18n("")
	return v2Render(t, cfg, target, func(w http.ResponseWriter, r *http.Request) {
		r = withSessionUser(r, &SessionUser{ID: 1, Role: role})
		td := tmplData(r, cfg, i18n, "t", data)
		renderTemplate(w, tmpl, td)
	})
}
