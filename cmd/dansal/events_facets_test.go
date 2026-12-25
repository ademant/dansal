package main

import (
	"encoding/json"
	"net/http/httptest"
	"slices"
	"testing"
)

// facetFixture: a room in a Saxon building (region "Saxony" on the building
// only), a venue in Leipzig spelled "Sachsen", one in Paris, one without a
// country. Events carry tags bal-folk / concert / fest-noz.
func facetFixture(t *testing.T) map[string]int {
	t.Helper()
	loc := func(name, town, cc, region string, parent int64) int64 {
		res, err := db.Exec(`INSERT INTO locations (location, town, country_code, region, parent_id) VALUES (?, ?, ?, ?, NULLIF(?, 0))`,
			name, town, cc, region, parent)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	dresden := loc("Haus Dresden", "Dresden", "DE", "Saxony", 0)
	db.Exec("UPDATE locations SET country = 'Deutschland' WHERE country_code IN ('DE')")
	room := loc("Saal 1", "", "", "", dresden)
	leipzig := loc("Werk 2", "Leipzig", "DE", "Sachsen", 0)
	paris := loc("Maison", "Paris", "FR", "Île-de-France", 0)
	nowhere := loc("Somewhere", "", "", "", 0)
	ids := map[string]int{}
	const start = 2000000000
	for i, e := range []struct {
		name string
		loc  int64
		tag  string
	}{{"dresden", room, "bal-folk"}, {"leipzig", leipzig, "concert"}, {"leipzig2", leipzig, "fest-noz"}, {"paris", paris, "bal-folk"}, {"nowhere", nowhere, "bal-folk"}} {
		id, _, _, err := insertEvent(db, EventInput{Title: e.name, StartTime: start + int64(i)*86400, EndTime: start + int64(i)*86400 + 3600, IsPublished: true, LocationID: e.loc})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO event_tags (event_id, tag) VALUES (?, ?)`, id, e.tag); err != nil {
			t.Fatal(err)
		}
		ids[e.name] = id
	}
	return ids
}

func listIDs(t *testing.T, query string) []int {
	t.Helper()
	w := httptest.NewRecorder()
	getEvents(w, httptest.NewRequest("GET", "/api/v1/events?"+query, nil))
	if w.Code != 200 {
		t.Fatalf("%s: status %d %s", query, w.Code, w.Body)
	}
	var evs []Event
	json.Unmarshal(w.Body.Bytes(), &evs)
	var out []int
	for _, e := range evs {
		out = append(out, e.ID)
	}
	slices.Sort(out)
	return out
}

// #2362, #2363: tag= and region= take lists; region is case-insensitive and
// a room uses its building's.
func TestEventListTagAndRegionLists(t *testing.T) {
	setupDedupTestDB(t)
	ids := facetFixture(t)
	sorted := func(names ...string) []int {
		var out []int
		for _, n := range names {
			out = append(out, ids[n])
		}
		slices.Sort(out)
		return out
	}
	for q, want := range map[string][]int{
		"tag=concert":                 sorted("leipzig"),
		"tag=bal-folk,fest-noz":       sorted("dresden", "leipzig2", "paris", "nowhere"),
		"tag=bal-folk,,nope":          sorted("dresden", "paris", "nowhere"),
		"region=saxony":               sorted("dresden"),
		"region=Saxony,Sachsen":       sorted("dresden", "leipzig", "leipzig2"),
		"region=Sachsen&tag=fest-noz": sorted("leipzig2"),
		"country=DE&region=Bayern":    nil,
	} {
		if got := listIDs(t, q); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", q, got, want)
		}
	}
}

func TestEventFacets(t *testing.T) {
	setupDedupTestDB(t)
	facetFixture(t)
	get := func(query string) []EventPlaceFacet {
		w := httptest.NewRecorder()
		getEventFacets(w, httptest.NewRequest("GET", "/api/v1/events/facets?"+query, nil))
		if w.Code != 200 {
			t.Fatalf("%s: status %d %s", query, w.Code, w.Body)
		}
		var out []EventPlaceFacet
		json.Unmarshal(w.Body.Bytes(), &out)
		return out
	}
	want := []EventPlaceFacet{
		{"DE", "", "Sachsen", "Leipzig", 2},
		{"DE", "Deutschland", "Saxony", "Dresden", 1},
		{"FR", "", "Île-de-France", "Paris", 1},
	}
	if got := get(""); !slices.Equal(got, want) {
		t.Errorf("all: %+v", got)
	}
	if got := get("tag=bal-folk"); !slices.Equal(got, []EventPlaceFacet{{"DE", "Deutschland", "Saxony", "Dresden", 1}, {"FR", "", "Île-de-France", "Paris", 1}}) {
		t.Errorf("tag: %+v", got)
	}
	if got := get("country=FR"); !slices.Equal(got, []EventPlaceFacet{{"FR", "", "Île-de-France", "Paris", 1}}) {
		t.Errorf("country: %+v", got)
	}
	// Unpublished events don't count.
	db.Exec("UPDATE events SET is_published = 0 WHERE title = 'paris'")
	if got := get("country=FR"); len(got) != 0 {
		t.Errorf("unpublished counted: %+v", got)
	}
}
