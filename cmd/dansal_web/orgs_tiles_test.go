package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// #1954: org tiles count published upcoming events (with_event_counts), not
// the stats endpoint's all-time total, and show no fediverse handle.
func TestOrgsTilesFutureCount(t *testing.T) {
	var sawCounts bool
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/organizations", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("with_event_counts") == "true" {
			sawCounts = true
		}
		json.NewEncoder(w).Encode([]map[string]any{
			{"id": 5, "name": "Folk Club", "actor_name": "folkclub", "future_event_count": 3},
			{"id": 9, "name": "Quiet Society", "future_event_count": 0},
		})
	})
	mux.HandleFunc("GET /api/v1/organizations/stats", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]map[string]any{
			{"id": 5, "event_count": 200, "location_count": 2},
			{"id": 9, "event_count": 150, "location_count": 1},
		})
	})
	mux.HandleFunc("GET /api/v1/locations", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("[]"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	dbConn := initDB(":memory:")
	defer dbConn.Close()
	siteCfg = newSiteSettingsCache(dbConn)
	if _, err := ensureActor(dbConn, 5, "folkclub"); err != nil {
		t.Fatal(err)
	}

	i18n := loadI18n("")
	cfg := &Config{Domain: "example.test"}
	client := &DansalClient{BaseURL: srv.URL, HTTP: srv.Client()}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/organizations?lang=en", nil)
	orgsHandler(cfg, loadTemplates(), dbConn, client, i18n)(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	out := rec.Body.String()
	if !sawCounts {
		t.Error("organizations not fetched with with_event_counts=true")
	}
	upcoming := i18n.Strings("en").T("musician_future_events")
	if !strings.Contains(out, `<span class="chip">3 `+upcoming+`</span>`) {
		t.Errorf("Folk Club tile lacks the 3-upcoming chip")
	}
	if strings.Contains(out, ">200 ") || strings.Contains(out, ">150 ") {
		t.Errorf("tile shows the all-time stats count")
	}
	if strings.Contains(out, ">0 "+upcoming) {
		t.Errorf("chip shown for an org without upcoming events")
	}
	if strings.Contains(out, "@folkclub@example.test") || strings.Contains(out, "org-card-handle") {
		t.Errorf("fediverse handle still on the tile")
	}
	if !strings.Contains(out, `<span class="chip">2 `) {
		t.Errorf("location chip missing")
	}
}
