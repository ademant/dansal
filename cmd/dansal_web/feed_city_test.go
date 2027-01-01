package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// cityFeedAPI fakes the API for the town feed (#2388): the city list and
// /api/v1/events filtered by town, paged with X-Total-Count like the API.
func cityFeedAPI(t *testing.T) (*DansalClient, map[string]int) {
	t.Helper()
	start := time.Now().Add(48 * time.Hour).UTC()
	byTown := map[string][]Event{}
	nextID := 0
	add := func(town, venue string, n int) {
		for i := range n {
			nextID++
			id := nextID
			byTown[town] = append(byTown[town], Event{
				ID: id, Title: fmt.Sprintf("%s %d", venue, i), IsPublished: true,
				StartTime: start.Add(time.Duration(i) * time.Hour).Format(time.RFC3339),
				// A fixed changed_at: without one the feed's ETag falls
				// back to now, and two requests a second apart differ.
				ChangedAt: "2026-12-01T10:00:00Z",
			})
		}
	}
	add("Köln", "Bürgerhaus", 700)
	add("Köln", "Tanzsaal", 505) // 1205 in all: more than one API page
	add("Bad Homburg vor der Höhe", "Kurhaus", 3)
	byTown["Leerstadt"] = nil // known town, no upcoming events

	townQueries := map[string]int{}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/locations/cities", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("include_inactive") != "true" {
			t.Error("city list must include towns without upcoming events")
		}
		json.NewEncoder(w).Encode([]City{{Town: "Köln"}, {Town: "Bad Homburg vor der Höhe"}, {Town: "Leerstadt"}})
	})
	mux.HandleFunc("/api/v1/locations", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]Location{{ID: 7, Location: "Kurhaus", Town: "Bad Homburg vor der Höhe"}})
	})
	mux.HandleFunc("/api/v1/events", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("is_published") != "true" {
			t.Errorf("feed query without is_published=true: %s", r.URL.RawQuery)
		}
		var evs []Event
		switch {
		case q.Has("town"):
			townQueries[q.Get("town")]++
			evs = byTown[q.Get("town")]
		case q.Get("location_id") == "7":
			evs = byTown["Bad Homburg vor der Höhe"]
		}
		limit, _ := strconv.Atoi(q.Get("limit"))
		offset, _ := strconv.Atoi(q.Get("offset"))
		page := []Event{}
		if offset < len(evs) {
			page = evs[offset:min(len(evs), offset+limit)]
		}
		w.Header().Set("X-Total-Count", strconv.Itoa(len(evs)))
		json.NewEncoder(w).Encode(page)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &DansalClient{BaseURL: srv.URL, HTTP: srv.Client()}, townQueries
}

func TestCityFeed(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	siteCfg = newSiteSettingsCache(db)

	client, townQueries := cityFeedAPI(t)
	cfg := &Config{Domain: "example.test"}
	notFound := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "next", http.StatusTeapot) })
	h := feedRouter(cfg, db, client, loadI18n(""))(notFound)
	get := func(path string, hdr ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	t.Run("all events of the town, all pages", func(t *testing.T) {
		rec := get("/feed/city/koeln/events.json")
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body)
		}
		var items []struct {
			Title string `json:"title"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &items); err != nil {
			t.Fatalf("decode: %v\n%.300s", err, rec.Body)
		}
		if len(items) != 1205 {
			t.Errorf("items = %d, want 1205 (two venues, two API pages)", len(items))
		}
		var b, ts bool
		for _, it := range items {
			b = b || strings.HasPrefix(it.Title, "Bürgerhaus")
			ts = ts || strings.HasPrefix(it.Title, "Tanzsaal")
			if strings.HasPrefix(it.Title, "Kurhaus") {
				t.Fatal("event of another town in the feed")
			}
		}
		if !b || !ts {
			t.Errorf("both venues expected: Bürgerhaus=%v Tanzsaal=%v", b, ts)
		}
		if townQueries["Köln"] < 2 {
			t.Errorf("API queried %d times for Köln, want every page", townQueries["Köln"])
		}
	})

	t.Run("umlaut and spaces; calendar named after the town", func(t *testing.T) {
		rec := get("/feed/city/bad-homburg-vor-der-hoehe/events.ics")
		body := rec.Body.String()
		if rec.Code != http.StatusOK || strings.Count(body, "BEGIN:VEVENT") != 3 {
			t.Fatalf("status %d, %d VEVENTs:\n%.400s", rec.Code, strings.Count(body, "BEGIN:VEVENT"), body)
		}
		if !strings.Contains(body, "Bad Homburg vor der Höhe") {
			t.Errorf("calendar name lacks the town:\n%.400s", body)
		}
	})

	t.Run("known town without events: empty calendar", func(t *testing.T) {
		rec := get("/feed/city/leerstadt/events.ics")
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "BEGIN:VCALENDAR") || strings.Contains(rec.Body.String(), "BEGIN:VEVENT") {
			t.Errorf("status %d:\n%s", rec.Code, rec.Body)
		}
	})

	t.Run("unknown town: 404", func(t *testing.T) {
		if rec := get("/feed/city/atlantis/events.ics"); rec.Code != http.StatusNotFound {
			t.Errorf("status %d", rec.Code)
		}
		if rec := get("/feed/city/koeln/events.pdf"); rec.Code != http.StatusNotFound {
			t.Errorf("unknown format: status %d", rec.Code)
		}
		if rec := get("/feed/city/koeln"); rec.Code != http.StatusTeapot {
			t.Errorf("no format: status %d, want passed on", rec.Code)
		}
	})

	t.Run("ETag revalidation", func(t *testing.T) {
		first := get("/feed/city/koeln/events.ics")
		etag := first.Header().Get("ETag")
		if etag == "" {
			t.Fatal("no ETag")
		}
		if rec := get("/feed/city/koeln/events.ics", "If-None-Match", etag); rec.Code != http.StatusNotModified {
			t.Errorf("If-None-Match: status %d, want 304", rec.Code)
		}
	})

	t.Run("content types match the venue feed", func(t *testing.T) {
		for _, f := range []string{"ics", "ical", "rss", "json"} {
			city := get("/feed/city/bad-homburg-vor-der-hoehe/events." + f)
			venue := get("/feed/location/kurhaus/events." + f)
			if city.Code != http.StatusOK || venue.Code != http.StatusOK {
				t.Fatalf("%s: city %d, venue %d", f, city.Code, venue.Code)
			}
			if c, v := city.Header().Get("Content-Type"), venue.Header().Get("Content-Type"); c != v {
				t.Errorf("%s: city %q, venue %q", f, c, v)
			}
		}
	})
}

// The city page links the town's own feed, with and without upcoming events,
// in both UI variants (#2388).
func TestCityPageSubscribeLink(t *testing.T) {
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

	soon := Event{ID: 1, Title: "Bal", IsPublished: true, StartTime: time.Now().Add(72 * time.Hour).Format(time.RFC3339)}
	for _, variant := range []templateVariant{variantV1, variantV2} {
		for _, events := range [][]Event{{soon}, {}} {
			req := withUIVariant(httptest.NewRequest(http.MethodGet, "/city/bad-homburg-vor-der-hoehe", nil), variant)
			rec := httptest.NewRecorder()
			renderTemplate(rec, tmpls.city, tmplData(req, cfg, i18n, "Bad Homburg", CityData{City: City{Town: "Bad Homburg vor der Höhe"}, Events: events}))
			body, _ := io.ReadAll(rec.Body)
			if rec.Code != http.StatusOK || strings.Contains(string(body), "template error") {
				t.Fatalf("%s: status %d %.300s", variant, rec.Code, body)
			}
			want := `href="webcal://example.test/feed/city/bad-homburg-vor-der-hoehe/events.ics"`
			if !strings.Contains(string(body), want) {
				t.Errorf("%s, %d events: missing %s", variant, len(events), want)
			}
			if !strings.Contains(string(body), "Bad Homburg vor der Höhe abonnieren") {
				t.Errorf("%s: subscribe label without the town", variant)
			}
		}
	}
}
