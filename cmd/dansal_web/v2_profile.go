package main

import (
	"encoding/json"
	"html/template"
	"sort"
	"strconv"
	"strings"
	"time"
)

// v2Venue is one venue of a profile page's events (org, town, collection,
// #2343/#2344/#2353), with how many of those events take place there.
type v2Venue struct {
	Location
	Count int
}

// v2Venues lists the distinct venues of events, most events first, then by
// name. Events without a location are skipped.
func v2Venues(events []Event) []v2Venue {
	idx := map[int]int{}
	var out []v2Venue
	for _, e := range events {
		if e.Location == nil || e.Location.ID == 0 {
			continue
		}
		if i, ok := idx[e.Location.ID]; ok {
			out[i].Count++
			continue
		}
		idx[e.Location.ID] = len(out)
		out = append(out, v2Venue{Location: *e.Location, Count: 1})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].PublicName() < out[j].PublicName()
	})
	return out
}

// v2VenuePins is the map data for V2.pinMap: one pin per venue with
// coordinates, n = number of events there, slug = location id.
func v2VenuePins(events []Event) template.JS {
	type pin struct {
		Lat   float64 `json:"lat"`
		Lng   float64 `json:"lng"`
		Title string  `json:"t"`
		Slug  string  `json:"slug"`
		N     int     `json:"n"`
	}
	pins := []pin{}
	for _, v := range v2Venues(events) {
		if v.Latitude == nil || v.Longitude == nil {
			continue
		}
		pins = append(pins, pin{Lat: *v.Latitude, Lng: *v.Longitude, Title: v.PublicName(), Slug: strconv.Itoa(v.ID), N: v.Count})
	}
	b, _ := json.Marshal(pins)
	return template.JS(b)
}

// v2Quick drives the town page's quick filters (#2344): per event the
// windows it falls in ("today", "weekend", "d30", space-separated, used as
// data-quick on its row) and how many events each window holds.
type v2Quick struct {
	Tokens               map[int]string
	Today, Weekend, Days int
}

// buildV2Quick sorts upcoming into today, the current or coming weekend
// (weekendWindow: today's events count too when today is in it) and the
// next 30 days.
func buildV2Quick(upcoming []Event, now time.Time) v2Quick {
	q := v2Quick{Tokens: map[int]string{}}
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	wFrom, wTo := weekendWindow(now)
	for _, e := range upcoming {
		var tok []string
		if overlaps(e, dayStart, dayStart.AddDate(0, 0, 1)) {
			tok = append(tok, "today")
			q.Today++
		}
		if overlaps(e, wFrom, wTo) {
			tok = append(tok, "weekend")
			q.Weekend++
		}
		if overlaps(e, now, now.AddDate(0, 0, 30)) {
			tok = append(tok, "d30")
			q.Days++
		}
		if len(tok) > 0 {
			q.Tokens[e.ID] = strings.Join(tok, " ")
		}
	}
	return q
}

// v2Initial is the first letter of name, upper-cased, for the members list
// (#2345); "" for an empty name.
func v2Initial(name string) string {
	for _, r := range strings.TrimSpace(name) {
		return strings.ToUpper(string(r))
	}
	return ""
}

// v2TagLabel is a tag's public name from the cached vocabulary, for pages
// that only hold slugs (collection filter, #2353).
func v2TagLabel(strs I18nStrings, slug string) string {
	t, _ := vocabTag(slug)
	return tagLabel(strs, slug, t.Name)
}
