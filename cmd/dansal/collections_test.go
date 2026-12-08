package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// collectionFixture: three orgs, a building with a room, a far-away venue,
// and events with various tags — see the table in TestCollectionFilter.
func collectionFixture(t *testing.T) map[string]int {
	t.Helper()
	setupDedupTestDB(t)
	seedDefaultTags(db, "")
	db.Exec("INSERT INTO organizations (id, name) VALUES (1, 'Org A'), (2, 'Org B'), (3, 'Org C')")
	db.Exec(`INSERT INTO locations (id, location, town, country_code, region, latitude, longitude) VALUES
		(10, 'Hall', 'Köln', 'DE', 'NRW', 50.94, 6.96),
		(12, 'Club', 'Bonn', 'DE', 'NRW', 50.73, 7.10),
		(20, 'Salle', 'Paris', 'FR', 'Île-de-France', 48.86, 2.35)`)
	db.Exec(`INSERT INTO locations (id, location, parent_id) VALUES (11, 'Room 1', 10)`)

	now := time.Now().Unix()
	ids := map[string]int{}
	add := func(name string, day int, org int, loc int64, src int, tags ...string) {
		start := now + int64(day)*86400
		in := EventInput{Title: name, StartTime: start, EndTime: start + 3600, IsPublished: true, LocationID: loc, FetchSourceID: src}
		if org > 0 {
			o := org
			in.OrganizationID = &o
		}
		id, _, _, err := insertEvent(db, in)
		if err != nil {
			t.Fatalf("insert %s: %v", name, err)
		}
		for _, tg := range tags {
			db.Exec("INSERT INTO event_tags (event_id, tag) VALUES (?, ?)", id, tg)
		}
		ids[name] = id
	}
	add("ball-koeln", 1, 1, 10, 0, "bal-folk")
	add("ball-room", 2, 2, 11, 0, "bal-folk", "workshop")
	add("workshop-bonn", 3, 1, 12, 0, "workshop")
	add("ball-paris", 4, 3, 20, 0, "bal-folk")
	add("concert-late", 100, 1, 10, 0, "concert")
	add("no-venue", 5, 0, 0, 0, "bal-folk")
	return ids
}

func createTestCollection(t *testing.T, slug string, f CollectionFilter) {
	t.Helper()
	body, _ := json.Marshal(collectionRequest{Slug: slug, Name: slug, Filter: f})
	req := httptest.NewRequest("POST", "/api/v1/collections", bytes.NewReader(body))
	req.Header.Set("X-User-ID", "1")
	req.Header.Set("X-User-Role", RoleAdmin)
	w := httptest.NewRecorder()
	createCollection(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("create %s: %d %s", slug, w.Code, w.Body.String())
	}
}

func collectionEventTitles(t *testing.T, slug string) []string {
	t.Helper()
	w := httptest.NewRecorder()
	getEvents(w, httptest.NewRequest("GET", "/api/v1/events?collection="+slug, nil))
	if w.Code != 200 {
		t.Fatalf("events %s: %d %s", slug, w.Code, w.Body.String())
	}
	var evs []Event
	json.Unmarshal(w.Body.Bytes(), &evs)
	out := []string{}
	for _, e := range evs {
		out = append(out, e.Title)
	}
	sort.Strings(out)
	return out
}

func TestCollectionFilter(t *testing.T) {
	collectionFixture(t)
	f64 := func(v float64) *float64 { return &v }
	for _, tc := range []struct {
		slug string
		f    CollectionFilter
		want string
	}{
		{"balls", CollectionFilter{TagsAny: []string{"bal-folk"}}, "ball-koeln,ball-paris,ball-room,no-venue"},
		{"balls-no-workshop", CollectionFilter{TagsAny: []string{"bal-folk"}, TagsNone: []string{"workshop"}}, "ball-koeln,ball-paris,no-venue"},
		{"not-org-a", CollectionFilter{OrgsNone: []int{1}}, "ball-paris,ball-room,no-venue"},
		{"org-a", CollectionFilter{OrgsAny: []int{1}, MaxDaysAhead: 30}, "ball-koeln,workshop-bonn"},
		{"hall-with-rooms", CollectionFilter{LocationsAny: []int{10}}, "ball-koeln,ball-room,concert-late"},
		{"france", CollectionFilter{Countries: []string{"fr"}}, "ball-paris"},
		{"idf", CollectionFilter{Regions: []string{"ÎLE-DE-FRANCE", "Île-de-France"}}, "ball-paris"},
		{"nrw", CollectionFilter{Regions: []string{"nrw"}, TagsAny: []string{"workshop"}}, "ball-room,workshop-bonn"},
		// Köln–Bonn is ~25 km: 15 km keeps only Köln (incl. the room, which
		// inherits the building's coordinates).
		{"around-koeln", CollectionFilter{Lat: f64(50.94), Lon: f64(6.96), RadiusKm: 15, Town: "Köln"}, "ball-koeln,ball-room,concert-late"},
		{"around-koeln-wide", CollectionFilter{Lat: f64(50.94), Lon: f64(6.96), RadiusKm: 40}, "ball-koeln,ball-room,concert-late,workshop-bonn"},
	} {
		t.Run(tc.slug, func(t *testing.T) {
			createTestCollection(t, tc.slug, tc.f)
			if got := strings.Join(collectionEventTitles(t, tc.slug), ","); got != tc.want {
				t.Errorf("got %s, want %s", got, tc.want)
			}
			c, err := getCollectionByRef(tc.slug)
			if err != nil {
				t.Fatal(err)
			}
			if n := strings.Count(tc.want, ",") + 1; tc.f.Lat == nil && collectionUpcomingCount(c.Filter, time.Now()) != n {
				t.Errorf("upcoming count = %d, want %d", collectionUpcomingCount(c.Filter, time.Now()), n)
			}
		})
	}
}

func TestCollectionUnknownSlug404(t *testing.T) {
	setupDedupTestDB(t)
	w := httptest.NewRecorder()
	getEvents(w, httptest.NewRequest("GET", "/api/v1/events?collection=nope", nil))
	if w.Code != 404 {
		t.Errorf("events: status %d, want 404", w.Code)
	}
	w = httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/v1/collections/nope", nil)
	req.SetPathValue("id", "nope")
	getCollection(w, req)
	if w.Code != 404 {
		t.Errorf("get: status %d, want 404", w.Code)
	}
}

func TestCollectionCRUDValidation(t *testing.T) {
	setupDedupTestDB(t)
	seedDefaultTags(db, "")
	post := func(role string, body string) int {
		req := httptest.NewRequest("POST", "/api/v1/collections", strings.NewReader(body))
		req.Header.Set("X-User-ID", "1")
		req.Header.Set("X-User-Role", role)
		w := httptest.NewRecorder()
		createCollection(w, req)
		return w.Code
	}
	for _, tc := range []struct {
		name, role, body string
		want             int
	}{
		{"ok", RoleAdmin, `{"slug":"balls","name":"Balls","filter":{"tags_any":["bal-folk"]}}`, 201},
		{"duplicate slug", RoleAdmin, `{"slug":"balls","name":"Other"}`, 409},
		{"not admin", RolePublisher, `{"slug":"x-y","name":"X"}`, 403},
		{"bad slug", RoleAdmin, `{"slug":"Bad Slug","name":"X"}`, 400},
		{"numeric slug", RoleAdmin, `{"slug":"123","name":"X"}`, 400},
		{"no name", RoleAdmin, `{"slug":"abc"}`, 400},
		{"unknown tag", RoleAdmin, `{"slug":"abc","name":"X","filter":{"tags_none":["nope"]}}`, 400},
		{"radius without centre", RoleAdmin, `{"slug":"abc","name":"X","filter":{"radius_km":10}}`, 400},
		{"centre without radius", RoleAdmin, `{"slug":"abc","name":"X","filter":{"lat":50,"lon":7}}`, 400},
		{"bad country", RoleAdmin, `{"slug":"abc","name":"X","filter":{"countries":["DEU"]}}`, 400},
		{"bad bbox", RoleAdmin, `{"slug":"abc","name":"X","filter":{"bbox":[7,50,6,51]}}`, 400},
		{"too far ahead", RoleAdmin, `{"slug":"abc","name":"X","filter":{"max_days_ahead":10000}}`, 400},
	} {
		if got := post(tc.role, tc.body); got != tc.want {
			t.Errorf("%s: status %d, want %d", tc.name, got, tc.want)
		}
	}

	c, err := getCollectionByRef("balls")
	if err != nil {
		t.Fatal(err)
	}
	put := func(id int, body string) int {
		req := httptest.NewRequest("PUT", "/api/v1/collections/"+strconv.Itoa(id), strings.NewReader(body))
		req.SetPathValue("id", strconv.Itoa(id))
		req.Header.Set("X-User-ID", "1")
		req.Header.Set("X-User-Role", RoleAdmin)
		w := httptest.NewRecorder()
		updateCollection(w, req)
		return w.Code
	}
	if got := put(c.ID, `{"slug":"balls-2","name":"Balls","show_on_home":true,"sort_order":2}`); got != 200 {
		t.Errorf("put: %d", got)
	}
	if got := put(999, `{"slug":"zz","name":"Z"}`); got != 404 {
		t.Errorf("put unknown: %d", got)
	}
	req := httptest.NewRequest("DELETE", "/", nil)
	req.SetPathValue("id", strconv.Itoa(c.ID))
	req.Header.Set("X-User-ID", "1")
	req.Header.Set("X-User-Role", RoleAdmin)
	w := httptest.NewRecorder()
	deleteCollection(w, req)
	if w.Code != 204 {
		t.Errorf("delete: %d", w.Code)
	}
}

func TestCollectionHomeOrder(t *testing.T) {
	setupDedupTestDB(t)
	seedDefaultTags(db, "")
	for _, c := range []struct {
		slug  string
		home  bool
		order int
	}{{"zeta", true, 1}, {"alpha", true, 2}, {"hidden", false, 0}} {
		body, _ := json.Marshal(collectionRequest{Slug: c.slug, Name: c.slug, ShowOnHome: c.home, SortOrder: c.order})
		req := httptest.NewRequest("POST", "/", bytes.NewReader(body))
		req.Header.Set("X-User-ID", "1")
		req.Header.Set("X-User-Role", RoleAdmin)
		createCollection(httptest.NewRecorder(), req)
	}
	w := httptest.NewRecorder()
	listCollections(w, httptest.NewRequest("GET", "/api/v1/collections?home=true", nil))
	var got []Collection
	json.Unmarshal(w.Body.Bytes(), &got)
	var slugs []string
	for _, c := range got {
		slugs = append(slugs, c.Slug)
	}
	if strings.Join(slugs, ",") != "zeta,alpha" {
		t.Errorf("home collections = %v, want zeta,alpha", slugs)
	}
}

func TestCollectionPreview(t *testing.T) {
	collectionFixture(t)
	req := httptest.NewRequest("POST", "/api/v1/collections/preview", strings.NewReader(`{"tags_any":["bal-folk"],"countries":["DE"]}`))
	req.Header.Set("X-User-ID", "1")
	req.Header.Set("X-User-Role", RoleAdmin)
	w := httptest.NewRecorder()
	previewCollection(w, req)
	var out struct {
		Count  int `json:"count"`
		Events []struct {
			Title string `json:"title"`
		} `json:"events"`
	}
	json.Unmarshal(w.Body.Bytes(), &out)
	if w.Code != 200 || out.Count != 2 || len(out.Events) != 2 || out.Events[0].Title != "ball-koeln" {
		t.Errorf("preview: %d %s", w.Code, w.Body.String())
	}
	req = httptest.NewRequest("POST", "/api/v1/collections/preview", strings.NewReader(`{"tags_any":["nope"]}`))
	req.Header.Set("X-User-ID", "1")
	req.Header.Set("X-User-Role", RoleAdmin)
	w = httptest.NewRecorder()
	previewCollection(w, req)
	if w.Code != 400 {
		t.Errorf("preview with unknown tag: %d", w.Code)
	}
}
