package main

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"
)

var knownPlaces = []Location{
	{Town: "Berlin", Region: "Berlin"},
	{Town: "Potsdam", Region: "Brandenburg"},
	{Town: "Frankfurt", Region: "Hessen"},
	{Town: "Ulm", Region: "Baden-Württemberg"},
	{Town: "Essen", Region: "Nordrhein-Westfalen"},
}

func placesOK() ([]Location, error) { return knownPlaces, nil }

func TestTitleNamesOtherPlace(t *testing.T) {
	for _, tc := range []struct {
		title, home, region string
		want                bool
	}{
		{"Dick-Band & Schwenkhops in Potsdam-Babelsberg", "Berlin", "Berlin", true},
		{"Tanz Folk Festival Berlin", "Berlin", "Berlin", false},
		{"Balfolk in Neuenhagen", "Berlin", "Berlin", false}, // documented blind spot
		{"Balfolk Frankfurt am Main", "Frankfurt am Main", "Hessen", false},
		{"Ball in Ulm", "Berlin", "", false}, // shorter than orgPlaceMinLen
		{"Tanzessen mit Musik", "Berlin", "", false},
		{"Ball in ESSEN", "Berlin", "", true},
		{"Brandenburger Tor Ball", "Berlin", "Berlin", false}, // no word match
	} {
		if got := titleNamesOtherPlace(tc.title, tc.home, tc.region, knownPlaces); got != tc.want {
			t.Errorf("titleNamesOtherPlace(%q, %q) = %v, want %v", tc.title, tc.home, got, tc.want)
		}
	}
}

func TestOrgFallbackPlace(t *testing.T) {
	org := &Organization{HomeTown: "Berlin", HomeRegion: "Berlin"}
	if p := orgFallbackPlace(Event{Title: "Ball"}, org, placesOK); p == nil || *p != (OrgFallbackPlace{"Berlin", "Berlin", "DE"}) {
		t.Errorf("fallback = %+v, want Berlin/Berlin/DE", p)
	}
	if p := orgFallbackPlace(Event{Title: "Ball", Location: &Location{ID: 3}}, org, placesOK); p != nil {
		t.Error("event with a location must not get a fallback")
	}
	if p := orgFallbackPlace(Event{Title: "Ball"}, &Organization{}, placesOK); p != nil {
		t.Error("org without home town must not give a fallback")
	}
	if p := orgFallbackPlace(Event{Title: "Ball"}, nil, placesOK); p != nil {
		t.Error("event without org must not get a fallback")
	}
	if p := orgFallbackPlace(Event{Title: "Ball in Potsdam"}, org, placesOK); p != nil {
		t.Error("title guard must suppress the fallback")
	}
	failing := func() ([]Location, error) { return nil, errors.New("api down") }
	if p := orgFallbackPlace(Event{Title: "Ball"}, org, failing); p != nil {
		t.Error("no fallback when the guard cannot run")
	}
	called := false
	orgFallbackPlace(Event{Title: "Ball", Location: &Location{ID: 3}}, org, func() ([]Location, error) { called = true; return nil, nil })
	if called {
		t.Error("locations fetched for an event that has a location")
	}
}

var ldJSONRe = regexp.MustCompile(`(?s)<script type="application/ld\+json">(.*?)</script>`)

// eventLDLocation returns the "location" of the rendered Event JSON-LD node.
func eventLDLocation(t *testing.T, body string) (map[string]any, bool) {
	t.Helper()
	m := ldJSONRe.FindStringSubmatch(body)
	if m == nil {
		t.Fatal("no JSON-LD block rendered")
	}
	var doc struct {
		Graph []map[string]any `json:"@graph"`
	}
	if err := json.Unmarshal([]byte(m[1]), &doc); err != nil {
		t.Fatalf("JSON-LD does not parse: %v\n%s", err, m[1])
	}
	for _, n := range doc.Graph {
		if n["@type"] == "Event" {
			loc, ok := n["location"].(map[string]any)
			return loc, ok
		}
	}
	t.Fatal("no Event node in JSON-LD")
	return nil, false
}

func TestEventJSONLDOrgFallback(t *testing.T) {
	ev := Event{ID: 1192, Title: "Ball", StartTime: "2099-07-01T20:00:00+02:00", EndTime: "2099-07-01T23:00:00+02:00"}
	body := renderEventPageForTest(t, ev, EventData{OrgFallback: &OrgFallbackPlace{"Berlin", "Berlin", "DE"}})
	loc, ok := eventLDLocation(t, body)
	if !ok {
		t.Fatal("fallback location missing")
	}
	if loc["@type"] != "Place" || loc["name"] != "Berlin" {
		t.Errorf("location = %v", loc)
	}
	if _, has := loc["@id"]; has {
		t.Error("fallback Place must not carry @id")
	}
	if _, has := loc["geo"]; has {
		t.Error("fallback Place must not carry geo")
	}
	addr, _ := loc["address"].(map[string]any)
	if addr["addressLocality"] != "Berlin" || addr["addressRegion"] != "Berlin" || addr["addressCountry"] != "DE" {
		t.Errorf("address = %v", addr)
	}
	if n := strings.Count(ldJSONRe.FindStringSubmatch(body)[1], `"location"`); n != 1 {
		t.Errorf("want exactly one location key in JSON-LD, got %d", n)
	}

	// No region: the key is left out.
	body = renderEventPageForTest(t, ev, EventData{OrgFallback: &OrgFallbackPlace{Town: "Hannover", Country: "DE"}})
	loc, _ = eventLDLocation(t, body)
	if addr, _ := loc["address"].(map[string]any); addr == nil || addr["addressRegion"] != nil {
		t.Errorf("address = %v, want no addressRegion", loc["address"])
	}

	// No fallback: no location at all.
	if _, ok := eventLDLocation(t, renderEventPageForTest(t, ev, EventData{})); ok {
		t.Error("location emitted without a fallback")
	}

	// A real location wins; the fallback is ignored.
	ev.Location = &Location{ID: 7, Location: "Hall"}
	loc, _ = eventLDLocation(t, renderEventPageForTest(t, ev, EventData{OrgFallback: &OrgFallbackPlace{"Berlin", "", "DE"}}))
	if loc["@id"] != "https://example.test/location/7" {
		t.Errorf("venue location = %v", loc)
	}
}
