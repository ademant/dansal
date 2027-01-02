package main

import (
	"net/url"
	"testing"
)

// #2419: the admin event filter — query → API parameters → in-memory match.
func TestAdminEventFilterParams(t *testing.T) {
	for _, c := range []struct {
		query string
		want  map[string]string // "" value = must be absent
	}{
		{"", map[string]string{"include_past": "", "is_published": ""}},
		{"include_past=1", map[string]string{"include_past": "true"}},
		{"unpublished=1", map[string]string{"is_published": "false", "include_past": "true"}},
		{"not_verified=1", map[string]string{"not_verified": "true", "include_past": "true"}},
		{"flagged=1", map[string]string{"needs_duplicate_review": "true", "include_past": "true"}},
		{"no_location=1", map[string]string{"no_location": "true", "is_published": "true", "include_past": ""}},
		{"no_location=1&unpublished=1", map[string]string{"no_location": "true", "is_published": "false"}},
		{"import_review=1", map[string]string{"import_review": "awaiting", "include_past": "true"}},
		{"import_review=rejected", map[string]string{"import_review": "rejected"}},
		{"email_not_verified=1", map[string]string{"email_verified": "false", "include_past": "true"}},
		{"source_missing=1", map[string]string{"source_missing": "1", "include_past": ""}},
		{"location_id=5&musician_id=7&source=feed", map[string]string{"location_id": "5", "musician_id": "7", "source": "feed"}},
		{"org_id=3&type=ball&city=Kassel", map[string]string{"org_id": "", "type": "", "city": ""}},
	} {
		q, _ := url.ParseQuery(c.query)
		p := parseAdminEventFilter(q).apiParams()
		for k, v := range c.want {
			if got := p.Get(k); got != v {
				t.Errorf("%q: %s = %q, want %q (all: %v)", c.query, k, got, v, p)
			}
		}
	}
}

func TestAdminEventFilterActive(t *testing.T) {
	for q, want := range map[string][2]bool{ // active, clientSide
		"":                 {false, false},
		"include_past=1":   {true, false},
		"location_id=4":    {true, false},
		"org_id=-1":        {true, true},
		"type=ball":        {true, true},
		"flagged=1":        {true, true},
		"source_missing=1": {true, false},
	} {
		v, _ := url.ParseQuery(q)
		f := parseAdminEventFilter(v)
		if f.active() != want[0] || f.clientSide() != want[1] {
			t.Errorf("%q: active %v clientSide %v, want %v", q, f.active(), f.clientSide(), want)
		}
	}
}

func TestAdminEventFilterMatch(t *testing.T) {
	org3 := 3
	ball := Event{ID: 1, OrganizationID: &org3, Tags: []string{"bal-folk"}, DanceNames: []string{"Mazurka"},
		Location: &Location{Town: "Kassel"}, IsPublished: true, EmailVerified: true, Source: "feed"}
	workshop := Event{ID: 2, Tags: []string{"dance-workshop"}, IsPublished: false, NeedsDuplicateReview: true}
	for _, c := range []struct {
		query string
		want  []int
	}{
		{"", []int{1, 2}},
		{"org_id=3", []int{1}},
		{"org_id=-1", []int{2}},
		{"type=ball", []int{1}},
		{"type=workshop", []int{2}},
		{"type=festival", nil},
		{"dance=Mazurka", []int{1}},
		{"city=Kassel", []int{1}},
		{"not_verified=1", []int{2}},
		{"flagged=1", []int{2}},
		{"has_source=1", []int{1}},
		{"email_not_verified=1", []int{2}},
	} {
		q, _ := url.ParseQuery(c.query)
		got := parseAdminEventFilter(q).filterEvents([]Event{ball, workshop})
		var ids []int
		for _, e := range got {
			ids = append(ids, e.ID)
		}
		if len(ids) != len(c.want) || (len(ids) > 0 && ids[0] != c.want[0]) || (len(ids) > 1 && ids[1] != c.want[1]) {
			t.Errorf("%q: got %v, want %v", c.query, ids, c.want)
		}
	}
}
