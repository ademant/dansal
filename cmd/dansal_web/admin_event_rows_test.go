package main

import (
	"database/sql"
	"html/template"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestAdminEventRowPartial (#2146): the five admin event lists render the
// shared row; every row button's form="row-…" target exists and sits after
// #event-bulk-form (never nested in it), and page-specific columns follow
// the options.
func TestAdminEventRowPartial(t *testing.T) {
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
	req := withSessionUser(httptest.NewRequest(http.MethodGet, "/admin/events", nil), &SessionUser{ID: 1, Role: "admin"})
	org := 3
	room := 5
	ev := Event{ID: 42, Title: "Row Ball", StartTime: "2027-03-13T20:00:00+01:00", OrganizationID: &org, LocationID: &room,
		Location: &Location{ID: room, Location: "Saal", Town: "Köln"}, Editable: true, Cancelable: true, Deletable: true, EmailVerified: true}
	orgMap := map[int]string{3: "Folk e.V."}

	pages := []struct {
		name     string
		tmpl     *template.Template
		data     any
		want     []string
		dontWant []string
	}{
		{"events", tmpls.adminEvents, AdminEventsData{Events: []Event{ev}, OrgMap: orgMap, FilterImportReview: "awaiting"},
			[]string{"Folk e.V.", "Saal", `form="row-publish-42"`, `id="row-publish-42"`, `id="row-reject-42"`}, nil},
		{"org", tmpls.adminOrgDashboard, AdminOrgDashboardData{Events: []Event{ev}, OrgMap: orgMap},
			[]string{"Saal"}, []string{"Folk e.V.", `form="row-publish-42"`}},
		{"location", tmpls.adminLocationDashboard, AdminLocationDashboardData{Events: []Event{ev}, OrgMap: orgMap,
			Location: Location{ID: 4, Location: "Haus", Children: []Location{{ID: room, Location: "Großer Saal"}}}},
			[]string{"Folk e.V.", "Großer Saal"}, nil},
		{"musician", tmpls.adminMusicianDashboard, AdminMusicianDashboardData{Events: []Event{ev}, OrgMap: orgMap},
			[]string{"Folk e.V."}, nil},
		{"instructor", tmpls.adminInstructorDashboard, AdminInstructorDashboardData{Events: []Event{ev}, OrgMap: orgMap},
			[]string{"Folk e.V."}, nil},
	}
	for _, p := range pages {
		t.Run(p.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			renderTemplate(rec, p.tmpl, tmplData(req, cfg, i18n, "test", p.data))
			body := rec.Body.String()
			if strings.Contains(body, "template error") || !strings.Contains(body, "</html>") {
				t.Fatalf("render failed, tail: %s", body[max(0, len(body)-500):])
			}
			start := strings.Index(body, `id="event-bulk-form"`)
			end := start + strings.Index(body[start:], "</form>")
			if start < 0 || end < start {
				t.Fatal("no #event-bulk-form")
			}
			bulk := body[start:end]
			if !strings.Contains(bulk, `data-evt-id="42"`) || !strings.Contains(bulk, `form="row-cancel-42"`) {
				t.Error("row or its cancel button not inside the bulk form")
			}
			if strings.Contains(bulk, "<form") {
				t.Error("a form is nested in #event-bulk-form")
			}
			if !strings.Contains(body[end:], `id="row-cancel-42"`) {
				t.Error("row-cancel form missing after the bulk form")
			}
			for _, w := range p.want {
				if !strings.Contains(body, w) {
					t.Errorf("missing %q", w)
				}
			}
			for _, w := range p.dontWant {
				if strings.Contains(bulk, w) {
					t.Errorf("unexpected %q in the list", w)
				}
			}
		})
	}
}
