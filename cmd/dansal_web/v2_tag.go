package main

import (
	"sort"
	"strconv"
)

// v2 /tags/{slug} (#2328): month groups, related tags and frequent towns.

type tagMonth struct {
	Label  string
	Events []Event
}

// V2Months groups Events (chronological) by the month they start in.
func (d TagPageData) V2Months(lang string) []tagMonth {
	var out []tagMonth
	for _, e := range d.Events {
		label := ""
		if t, ok := parseTime(e.StartTime); ok {
			label = locMonth(lang, t.Month()) + " " + strconv.Itoa(t.Year())
		}
		if n := len(out); n == 0 || out[n-1].Label != label {
			out = append(out, tagMonth{Label: label})
		}
		out[len(out)-1].Events = append(out[len(out)-1].Events, e)
	}
	return out
}

// V2Related are the other tags of the same category, vocabulary order.
func (d TagPageData) V2Related() []Tag {
	var out []Tag
	for _, t := range d.TagMap {
		if t.Slug != d.Tag.Slug && t.Category == d.Tag.Category {
			out = append(out, t)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].SortOrder < out[j].SortOrder })
	return out
}

type tagTown struct {
	Town  string
	Count int
}

// V2Towns are the towns with the most of the listed events, at most n.
func (d TagPageData) V2Towns(n int) []tagTown {
	count := map[string]int{}
	for _, e := range d.Events {
		if e.Location != nil && e.Location.Town != "" {
			count[e.Location.Town]++
		}
	}
	out := make([]tagTown, 0, len(count))
	for t, c := range count {
		out = append(out, tagTown{t, c})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Town < out[j].Town
	})
	return out[:min(n, len(out))]
}
