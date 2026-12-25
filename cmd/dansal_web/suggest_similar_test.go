package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func similarTestSite(t *testing.T) {
	t.Helper()
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	siteCfg = newSiteSettingsCache(db)
}

// #2365: the wizard's fields go to the API; the answer becomes link cards
// with the public venue label ("Room — Building, Town").
func TestSuggestSimilarHandler(t *testing.T) {
	similarTestSite(t)
	var got SimilarQuery
	calls := 0
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/events/suggest/similar" {
			http.NotFound(w, r)
			return
		}
		calls++
		json.NewDecoder(r.Body).Decode(&got)
		json.NewEncoder(w).Encode([]SimilarEvent{{ID: 5, Title: "Weihnachtstanz", StartTime: "2099-12-25T19:00:00+01:00",
			Location: "Saal 2", ParentLocation: "Kulturhaus", Town: "Jena", Reasons: []string{"time", "nearby"}}})
	}))
	defer api.Close()
	searchThrottle = newSubmissionThrottle(100, time.Minute)
	h := suggestSimilarHandler(&Config{SMTPHost: "smtp.example.test"}, &DansalClient{BaseURL: api.URL, HTTP: api.Client()}, loadI18n(""))
	get := func(q string) []similarHint {
		rec := httptest.NewRecorder()
		h(rec, httptest.NewRequest(http.MethodGet, "/events/suggest/similar?"+q, nil))
		var out []similarHint
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("status %d, body %s", rec.Code, rec.Body.String())
		}
		return out
	}
	out := get("start=2099-12-25T19:00&title=Folktanz&location=Bienenmuseum&town=Weimar&latitude=50.97&longitude=11.32&osm_id=12&osm_type=way")
	if got.StartTime != "2099-12-25T19:00" || got.Title != "Folktanz" || got.Location["location"] != "Bienenmuseum" ||
		got.Location["latitude"] != 50.97 || got.Location["osm_id"] != float64(12) || got.Location["osm_type"] != "way" {
		t.Errorf("forwarded %+v", got)
	}
	if len(out) != 1 || out[0].URL != "/events/5" || out[0].Venue != "Saal 2 — Kulturhaus, Jena" || out[0].Title != "Weihnachtstanz" || !strings.Contains(out[0].When, "2099") {
		t.Errorf("hints = %+v", out)
	}
	// Without a date nothing is asked.
	if out := get("location=Bienenmuseum"); len(out) != 0 || calls != 1 {
		t.Errorf("no start: %+v, %d API calls", out, calls)
	}
}

// #2366: a refused publish is recognised by its code and shown with the
// link that resolves it.
func TestPublishBlocked(t *testing.T) {
	if c := publishBlockCode(&apiHTTPError{StatusCode: http.StatusConflict, ErrorCode: "venue_unchecked"}); c != "venue_unchecked" {
		t.Errorf("code = %q", c)
	}
	if c := publishBlockCode(&apiHTTPError{StatusCode: http.StatusConflict, ErrorCode: "duplicate"}); c != "" {
		t.Errorf("other 409 = %q", c)
	}
	similarTestSite(t)
	td := tmplData(httptest.NewRequest(http.MethodGet, "/admin/events", nil), &Config{Domain: "example.test"}, loadI18n(""), "test", SuggestPageData{})
	td.PublishBlocked = []PublishBlockedEvent{{ID: 7, Title: "Folk <Ball>", Code: "venue_unchecked"}, {ID: 8, Title: "Tanz", Code: "duplicate_review"}}
	rec := httptest.NewRecorder()
	renderTemplate(rec, loadTemplates().suggestEvent, td)
	b := rec.Body.String()
	for _, want := range []string{`class="publish-blocked-flash" role="alert"`, `Folk &lt;Ball&gt;`, `href="/admin/events/7/edit#venue-check"`, `href="/admin/duplicates/8"`} {
		if !strings.Contains(b, want) {
			t.Errorf("missing %q", want)
		}
	}
}
