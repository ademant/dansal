package main

import (
	"encoding/json"
	"html/template"
	"sort"
	"strconv"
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
