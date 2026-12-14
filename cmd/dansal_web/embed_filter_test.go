package main

import (
	"net/url"
	"slices"
	"testing"
)

// TestEventFilter (#2163): tags= and country= hard filters of the list embeds,
// AND-combined with org= and location=.
func TestEventFilter(t *testing.T) {
	ip := func(i int) *int { return &i }
	orgs := []Organization{{ID: 1, Name: "Balfolk Köln", ActorName: "balfolkkoeln"}, {ID: 2, Name: "Other", ActorName: "other"}}
	vocab := []Tag{{Slug: "bal-folk"}, {Slug: "fest-noz"}, {Slug: "workshop"}}
	events := []Event{
		{ID: 1, OrganizationID: ip(1), LocationID: ip(10), Tags: []string{"bal-folk"}, Location: &Location{CountryCode: "DE"}},
		{ID: 2, OrganizationID: ip(1), LocationID: ip(11), Tags: []string{"workshop"}, Location: &Location{CountryCode: "de"}},
		{ID: 3, OrganizationID: ip(2), LocationID: ip(12), Tags: []string{"fest-noz", "concert"}, Location: &Location{CountryCode: "FR"}},
		{ID: 4, OrganizationID: ip(2), Tags: []string{"bal-folk"}},                     // no venue
		{ID: 5, LocationID: ip(13), Tags: nil, Location: &Location{CountryCode: "NL"}}, // no org, no tags
	}
	cases := []struct {
		name, query string
		want        []int
	}{
		{"no filter", "", []int{1, 2, 3, 4, 5}},
		{"one tag", "tags=bal-folk", []int{1, 4}},
		{"tags any-of, repeated", "tags=bal-folk&tags=fest-noz", []int{1, 3, 4}},
		{"tags comma list, case and spaces", "tags=BAL-FOLK,%20fest-noz", []int{1, 3, 4}},
		{"unknown tag ignored", "tags=bal-folk&tags=typo", []int{1, 4}},
		{"only unknown tags → no tag filter", "tags=typo", []int{1, 2, 3, 4, 5}},
		{"country, case-insensitive both sides", "country=de", []int{1, 2}},
		{"countries any-of", "country=DE&country=fr", []int{1, 2, 3}},
		{"invalid country ignored", "country=Germany&country=fr", []int{3}},
		{"only invalid countries → no country filter", "country=D1", []int{1, 2, 3, 4, 5}},
		{"event without venue never matches a country", "country=DE,NL", []int{1, 2, 5}},
		{"AND with org", "org=balfolkkoeln&tags=bal-folk&tags=fest-noz", []int{1}},
		{"AND with location", "location=12&country=FR&tags=fest-noz", []int{3}},
		{"AND, empty result", "org=other&country=DE", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q, err := url.ParseQuery(c.query)
			if err != nil {
				t.Fatal(err)
			}
			var got []int
			for _, e := range parseEventFilter(q, orgs, vocab).apply(events) {
				got = append(got, e.ID)
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}

	t.Run("no vocabulary: slugs taken as given", func(t *testing.T) {
		q, _ := url.ParseQuery("tags=concert")
		var got []int
		for _, e := range parseEventFilter(q, orgs, nil).apply(events) {
			got = append(got, e.ID)
		}
		if !slices.Equal(got, []int{3}) {
			t.Errorf("got %v, want [3]", got)
		}
	})
}

// TestEventFilterRadius (#2170): lat=/lon=/radius_km= keep events whose venue
// lies within the circle; all three must be valid or the filter is off.
func TestEventFilterRadius(t *testing.T) {
	fp := func(f float64) *float64 { return &f }
	ip := func(i int) *int { return &i }
	at := func(lat, lon float64) *Location { return &Location{Latitude: fp(lat), Longitude: fp(lon)} }
	// Centre (50, 7); along a meridian one degree is 6371·π/180 ≈ 111.195 km.
	room := at(50.2, 7) // the API sends a room with its building's coordinates
	room.ParentID = ip(99)
	events := []Event{
		{ID: 1, Location: at(50.1, 7.1), Tags: []string{"bal-folk"}}, // ≈ 13 km
		{ID: 2, Location: at(50.5, 7)},                               // 55.597 km, the boundary
		{ID: 3, Location: at(51, 7)},                                 // ≈ 111 km
		{ID: 4, Location: room},                                      // ≈ 22 km
		{ID: 5, Location: &Location{Location: "no coordinates"}},
		{ID: 6},                        // no venue
		{ID: 7, Location: at(54.5, 7)}, // ≈ 500 km
	}
	all := []int{1, 2, 3, 4, 5, 6, 7}
	cases := []struct {
		name, query string
		want        []int
	}{
		{"inside, room, no-coordinate events out", "lat=50&lon=7&radius_km=30", []int{1, 4}},
		{"boundary included", "lat=50&lon=7&radius_km=55.6", []int{1, 2, 4}},
		{"just short of the boundary", "lat=50&lon=7&radius_km=55.59", []int{1, 4}},
		{"wider", "lat=50&lon=7&radius_km=120", []int{1, 2, 3, 4}},
		{"capped at 500 km", "lat=50&lon=7&radius_km=20000", []int{1, 2, 3, 4}},
		{"AND with tags", "lat=50&lon=7&radius_km=120&tags=bal-folk", []int{1}},
		{"missing radius → off", "lat=50&lon=7", all},
		{"missing lon → off", "lat=50&radius_km=30", all},
		{"zero radius → off", "lat=50&lon=7&radius_km=0", all},
		{"negative radius → off", "lat=50&lon=7&radius_km=-5", all},
		{"latitude out of range → off", "lat=91&lon=7&radius_km=30", all},
		{"longitude out of range → off", "lat=50&lon=181&radius_km=30", all},
		{"not a number → off", "lat=fifty&lon=7&radius_km=30", all},
		{"NaN → off", "lat=NaN&lon=7&radius_km=30", all},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q, err := url.ParseQuery(c.query)
			if err != nil {
				t.Fatal(err)
			}
			var got []int
			for _, e := range parseEventFilter(q, nil, []Tag{{Slug: "bal-folk"}}).apply(events) {
				got = append(got, e.ID)
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}
