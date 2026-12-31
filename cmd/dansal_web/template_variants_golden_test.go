package main

import (
	"database/sql"
	"flag"
	"html/template"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

var updateVariantsGolden = flag.Bool("update-variants-golden", false, "rewrite template variant golden files")

func TestTemplateVariantsGolden(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	siteCfg = newSiteSettingsCache(db)

	tmpls := loadTemplates()
	i18n := loadI18n("")
	cfg := &Config{Domain: "example.test", SiteName: "Example"}

	cases := []struct {
		name string
		path string
		tmpl *template.Template
		data any
	}{
		{"home", "/", tmpls.index, IndexData{}},
		{"event", "/events/1", tmpls.event, EventData{Event: Event{ID: 1, Title: "Test Ball", StartTime: "2099-07-01T20:00:00+02:00"}}},
		{"org", "/org/test", tmpls.org, OrgData{Org: Organization{Name: "Test Org"}, Slug: "test"}},
		{"location", "/location/1", tmpls.location, LocationPageData{}},
		{"festivals", "/festivals", tmpls.festivals, FestivalsData{}},
		{"calendar", "/agenda", tmpls.agenda, agendaPageData{}},
		{"login", "/login", tmpls.login, LoginPageData{FormToken: "tok"}},
		{"admin_event_form", "/admin/events/new", tmpls.adminEventForm, AdminEventFormData{IsNew: true}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.AddCookie(&http.Cookie{Name: "dsw_lang", Value: "en"})
			td := tmplData(req, cfg, i18n, "Test", tc.data)
			td.Nonce = "fixed-nonce-for-golden-test"
			rec := httptest.NewRecorder()
			renderTemplate(rec, tc.tmpl, td)
			body, _ := io.ReadAll(rec.Body)
			if rec.Code != http.StatusOK {
				t.Fatalf("render status %d", rec.Code)
			}

			golden := filepath.Join("testdata", "variants", tc.name+".html")
			if *updateVariantsGolden {
				if err := os.MkdirAll(filepath.Dir(golden), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(golden, body, 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatalf("read golden %s (run with -update-variants-golden first): %v", golden, err)
			}
			if string(body) != string(want) {
				t.Errorf("%s: rendered output differs from %s (%d bytes vs %d bytes)", tc.name, golden, len(body), len(want))
			}
		})
	}
}
