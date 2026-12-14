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
