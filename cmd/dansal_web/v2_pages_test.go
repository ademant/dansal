package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// v2Get serves h for host "alt.example" (the v2 domain of v2Config) and
// returns the body; it fails on a non-200 status.
func v2Get(t *testing.T, cfg *Config, h http.Handler, path string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.Host = "alt.example"
	uiVariantMiddleware(cfg)(h).ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: status %d", path, rec.Code)
	}
	return rec.Body.String()
}

func wantAll(t *testing.T, page, body string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(body, w) {
			t.Errorf("%s lacks %q", page, w)
		}
	}
	if strings.Contains(body, "/static/base.css") {
		t.Errorf("%s links the v1 stylesheet", page)
	}
	if strings.Contains(body, "%!") {
		t.Errorf("%s has a broken format verb", page)
	}
}

// renderTemplate serves the variant's page for a handler that picked the v1
// template, and keeps v1 for the main domain (#2319).
func TestVariantTemplateLookup(t *testing.T) {
	tmpls := loadTemplates()
	if got := variantTemplate(tmpls.orgs, variantV2); got == tmpls.orgs || got != tmpls.resolvePage(variantV2, familyPages, "orgs") {
		t.Error("v2 request does not get the v2 orgs page")
	}
	if variantTemplate(tmpls.orgs, variantV1) != tmpls.orgs {
		t.Error("v1 request changed template")
	}
	if variantTemplate(tmpls.adminUsers, variantV2) != tmpls.adminUsers {
		t.Error("page without a v2 file must stay v1")
	}
}

// v2FakeAPI answers the API paths in routes (path without query → JSON) and
// "[]" for any other request.
func v2FakeAPI(t *testing.T, routes map[string]string) *DansalClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if body, ok := routes[r.URL.Path]; ok {
			w.Write([]byte(body))
			return
		}
		w.Write([]byte("[]"))
	}))
	t.Cleanup(srv.Close)
	return &DansalClient{BaseURL: srv.URL, HTTP: srv.Client()}
}

func TestV2OrgsPage(t *testing.T) {
	cfg := v2Config(t)
	client := v2FakeAPI(t, map[string]string{
		"/api/v1/organizations":       `[{"id":5,"name":"Folk Club","actor_name":"folkclub","future_event_count":3},{"id":9,"name":"Quiet Society","future_event_count":0}]`,
		"/api/v1/organizations/stats": `[{"id":5,"event_count":200,"location_count":2},{"id":9,"event_count":150,"location_count":1}]`,
		"/api/v1/locations":           `[{"id":1,"location":"Hall","town":"Gent","latitude":51.05,"longitude":3.72,"organization_ids":[5]}]`,
	})
	dbConn := initDB(":memory:")
	defer dbConn.Close()
	siteCfg = newSiteSettingsCache(dbConn)
	body := v2Get(t, cfg, orgsHandler(cfg, loadTemplates(), dbConn, client, loadI18n("")), "/organizations?lang=en")
	wantAll(t, "orgs", body, `class="v2-band-title">Organizations</h1>`, "1 organizers with upcoming events.",
		`data-v2-dir`, `data-dir-item data-name="Folk Club"`, `data-upcoming="0"`, "3 events", "2 venues", "1 venue",
		`data-dir-view="map"`, `id="dir-pins"`, "1 entries without a location are not on the map.", "leaflet.markercluster.js")
}

func TestV2CitiesPage(t *testing.T) {
	cfg := v2Config(t)
	client := v2FakeAPI(t, map[string]string{
		"/api/v1/locations/cities": `[{"town":"Gent","slug":"gent","event_count":4,"latitude":51.05,"longitude":3.72,"next_event_start":"2099-01-02T20:00:00Z"},{"town":"Aachen","slug":"aachen","event_count":0}]`,
	})
	body := v2Get(t, cfg, citiesHandler(cfg, loadTemplates(), client, loadI18n("")), "/cities?lang=en")
	wantAll(t, "cities", body, `class="v2-band-title">Cities</h1>`, `data-dir-item data-name="Gent"`, `data-next="2099-01-02T20:00"`,
		`data-name="Aachen" data-text="Aachen" data-count="0" data-next="" data-upcoming="0"`, "4 events", "No upcoming events",
		`data-pin-url="/city/{slug}"`, `"town":"Gent"`)
}

func TestV2MusiciansPage(t *testing.T) {
	cfg := v2Config(t)
	client := v2FakeAPI(t, map[string]string{
		"/api/v1/musicians": `[{"id":3,"bandname":"Triaz","country":"DE","begin_year":2025,"future_event_count":1,"next_event_at":"2099-12-27T20:00:00Z"},{"id":4,"bandname":"Quiet Duo"}]`,
	})
	body := v2Get(t, cfg, musiciansHandler(cfg, loadTemplates(), client, loadI18n("")), "/musicians?lang=en")
	wantAll(t, "musicians", body, `class="v2-band-title">Musicians</h1>`, "1 bands and musicians with upcoming events.",
		`data-name="Triaz"`, "DE · since 2025", "1 event", `data-next="2099-12-27T20:00:00Z"`, `data-name="Quiet Duo"`, `data-upcoming="0"`)
}
