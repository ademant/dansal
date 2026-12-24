package main

import (
	"encoding/json"
	"html/template"
	"strconv"
	"time"
)

// v2 /festivals (#2322): the year timeline and the map pins.

// FestBar places one festival on the year timeline: Start is the 0-based day
// of the year its first day falls on, Days how many days of the year it
// covers (at least 1), YearDays the length of the year.
type FestBar struct {
	Row      FestivalRow
	Start    int
	Days     int
	YearDays int
}

// festSpan returns the first and last calendar day of an event; an end
// before 05:00 on a later day belongs to the day before (isoEndDate).
func festSpan(start, end string) (time.Time, time.Time, bool) {
	st, ok := parseTime(start)
	if !ok {
		return time.Time{}, time.Time{}, false
	}
	first := time.Date(st.Year(), st.Month(), st.Day(), 0, 0, 0, 0, time.UTC)
	last := first
	if et, ok := parseTime(end); ok {
		if et.Hour() < 5 && et.Format("2006-01-02") != st.Format("2006-01-02") {
			et = et.Add(-24 * time.Hour)
		}
		if l := time.Date(et.Year(), et.Month(), et.Day(), 0, 0, 0, 0, time.UTC); l.After(first) {
			last = l
		}
	}
	return first, last, true
}

// V2Bars is Rows placed on the timeline of Year; days outside the year are
// clipped.
func (d FestivalsData) V2Bars() []FestBar {
	jan1 := time.Date(d.Year, 1, 1, 0, 0, 0, 0, time.UTC)
	yearDays := int(jan1.AddDate(1, 0, 0).Sub(jan1).Hours() / 24)
	bars := make([]FestBar, 0, len(d.Rows))
	for _, r := range d.Rows {
		b := FestBar{Row: r, Days: 1, YearDays: yearDays}
		if first, last, ok := festSpan(r.Event.StartTime, r.Event.EndTime); ok {
			s := int(first.Sub(jan1).Hours() / 24)
			e := int(last.Sub(jan1).Hours() / 24)
			s, e = max(s, 0), min(e, yearDays-1)
			if e >= s {
				b.Start, b.Days = s, e-s+1
			}
		}
		bars = append(bars, b)
	}
	return bars
}

// V2PinsJSON is the map data of the year's festivals plus the folded ones
// (Muted: no edition announced this year), with the date range already
// formatted for the popup.
func (d FestivalsData) V2PinsJSON(lang, dateFormat string) template.JS {
	type pin struct {
		Lat   float64 `json:"lat"`
		Lng   float64 `json:"lng"`
		Title string  `json:"t"`
		Slug  string  `json:"slug"`
		When  string  `json:"when"`
		Muted bool    `json:"muted,omitempty"`
	}
	pins := []pin{}
	add := func(evs []Event, muted bool) {
		for _, e := range evs {
			if e.Location == nil || e.Location.Latitude == nil || e.Location.Longitude == nil {
				continue
			}
			pins = append(pins, pin{Lat: *e.Location.Latitude, Lng: *e.Location.Longitude, Title: e.Title,
				Slug: strconv.Itoa(e.ID), When: formatDateRange(lang, dateFormat, e.StartTime, e.EndTime), Muted: muted})
		}
	}
	add(d.YearEvents, false)
	add(d.FoldedEvents, true)
	b, _ := json.Marshal(pins)
	return template.JS(b)
}

// v2MonthNames are the short month names Jan…Dec in lang, for the timeline
// header.
func v2MonthNames(lang string) []string {
	out := make([]string, 12)
	for m := time.January; m <= time.December; m++ {
		out[m-1] = locMonth(lang, m)
	}
	return out
}
