package main

import (
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// #2204: the event form shows the venue check only with a VenueCheck, with
// one "use" button per candidate tied to the separate decision form, and the
// decision's outcome once after the redirect.
func TestAdminEventFormVenueCheck(t *testing.T) {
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
	req := httptest.NewRequest(http.MethodGet, "/admin/events/42/edit", nil)
	req.AddCookie(&http.Cookie{Name: "dsw_lang", Value: "en"})
	req = withSessionUser(req, &SessionUser{ID: 1, Role: "admin"})
	render := func(data AdminEventFormData) string {
		rec := httptest.NewRecorder()
		renderTemplate(rec, tmpls.adminEventForm, tmplData(req, cfg, i18n, "test", data))
		body, _ := io.ReadAll(rec.Body)
		html := string(body)
		if strings.Contains(html, "template error") {
			t.Fatalf("template error: %s", html[max(0, len(html)-400):])
		}
		return html
	}
	locID := 9
	d := 120
	html := render(AdminEventFormData{
		Event: Event{ID: 42, LocationID: &locID},
		VenueCheck: &VenueCheck{
			NewVenue: true,
			Location: &VenueCandidate{ID: 9, Name: "SdF Testville", Town: "Testville"},
			Candidates: []VenueCandidate{
				{ID: 3, Name: "Salle des Fêtes", Town: "Testville", DistanceM: &d, Match: "nearby"},
				{ID: 4, Name: "Maison du Peuple", Match: "alias"},
			},
		},
	})
	for _, want := range []string{
		`id="venue-check"`,
		"New venue from the suggestion",
		`<form id="venue-check-form" method="post" action="/admin/events/42/venue-check" hidden>`,
		`form="venue-check-form" name="use_location_id" value="3"`,
		`form="venue-check-form" name="use_location_id" value="4"`,
		"120 m away",
		`name="keep" value="1"`,
		`href="/admin/locations/9/edit"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("venue check markup lacks %q", want)
		}
	}
	checkInlineJS(t, html)

	html = render(AdminEventFormData{Event: Event{ID: 42, LocationID: &locID}})
	if strings.Contains(html, `id="venue-check"`) || strings.Contains(html, "venue-check-form") {
		t.Errorf("venue check shown without a VenueCheck")
	}
	html = render(AdminEventFormData{Event: Event{ID: 42}, VenueOutcome: "used"})
	if !strings.Contains(html, "The event now uses the existing venue") {
		t.Errorf("outcome note missing")
	}
}

// The decision route passes use_location_id / keep to the API and lands back
// on the form with the outcome.
func TestAdminEventVenueResolveHandler(t *testing.T) {
	var got string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/events/42/venue-check" && r.Method == http.MethodPost {
			b, _ := io.ReadAll(r.Body)
			got = string(b)
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"location_id":3}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer api.Close()
	client := &DansalClient{BaseURL: api.URL, HTTP: api.Client()}
	h := adminEventVenueResolveHandler(client)
	post := func(form url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/admin/events/42/venue-check", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.SetPathValue("id", "42")
		req = withSessionUser(req, &SessionUser{ID: 1, Role: "admin"})
		rec := httptest.NewRecorder()
		h(rec, req)
		return rec
	}
	rec := post(url.Values{"use_location_id": {"3"}})
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "venue=used") || got != `{"use_location_id":3}` {
		t.Errorf("use: %d %q body %q", rec.Code, rec.Header().Get("Location"), got)
	}
	rec = post(url.Values{"keep": {"1"}})
	if !strings.Contains(rec.Header().Get("Location"), "venue=kept") || got != `{"keep":true}` {
		t.Errorf("keep: %q body %q", rec.Header().Get("Location"), got)
	}
	if rec := post(url.Values{}); rec.Code != http.StatusBadRequest {
		t.Errorf("empty: %d, want 400", rec.Code)
	}
}
