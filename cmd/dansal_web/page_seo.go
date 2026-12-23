package main

import (
	"html/template"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Descriptions and structured data for list landing pages (#2293, #2294):
// tag pages, /agenda and /search. Same rules as the entity pages (#2230):
// built from page facts, never a zero count, padded with a seo_tail_* text.

// eventItemListMax caps the schema.org ItemList of a city or tag page.
const eventItemListMax = 20

// eventItemListJSON is a schema.org ItemList of the page's events, in page
// order (#2293): a summary of links only — the event page stays the one
// place with the full Event markup. "" without events.
func eventItemListJSON(domain string, events []Event) template.JS {
	items := make([]listItem, 0, min(len(events), eventItemListMax))
	for _, e := range events {
		if len(items) == eventItemListMax {
			break
		}
		items = append(items, listItem{Name: e.Title, URL: "https://" + domain + "/events/" + strconv.Itoa(e.ID)})
	}
	return itemListJSON(items)
}

// nextDates are the first distinct start dates of events (in their order),
// at most cityDescMaxDates; cancelled events are not advertised.
func nextDates(lang, dateFormat string, events []Event) []string {
	var out []string
	seen := map[string]bool{}
	for _, e := range events {
		if e.IsCancelled {
			continue
		}
		d := formatDateStr(lang, dateFormat, e.StartTime)
		if !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
		if len(out) == cityDescMaxDates {
			break
		}
	}
	return out
}

// topTowns are the towns of events, most events first (ties by first
// appearance), at most three; cancelled events do not count.
func topTowns(events []Event) []string {
	count := map[string]int{}
	var order []string
	for _, e := range events {
		if e.IsCancelled || e.Location == nil || e.Location.Town == "" {
			continue
		}
		t := e.Location.Town
		if count[t] == 0 {
			order = append(order, t)
		}
		count[t]++
	}
	sort.SliceStable(order, func(i, j int) bool { return count[order[i]] > count[order[j]] })
	if len(order) > 3 {
		order = order[:3]
	}
	return order
}

// factsDescription is "<lead>, next on <dates> in <towns>", dropping the
// towns, then the dates, when the text would be too long.
func factsDescription(strs I18nStrings, lead string, dates, towns []string) string {
	fits := func(s string) bool { return utf8.RuneCountInString(s) <= metaDescMaxLen }
	if len(dates) > 0 {
		withDates := lead + ", " + strs.TF("seo_next_on", joinList(strs, dates))
		if len(towns) > 0 {
			if s := withDates + " " + strs.TF("seo_in_places", joinList(strs, towns)); fits(s) {
				return s
			}
		}
		if fits(withDates) {
			return withDates
		}
	}
	return metaDesc(lead, metaDescMaxLen)
}

// tagPageTitle is "<label>: <n> dates" while events are coming up, else the
// label alone (#2294).
func tagPageTitle(strs I18nStrings, label string, upcoming int) string {
	if upcoming <= 0 {
		return label
	}
	return strs.TNF("tag_title_count", upcoming, label, upcoming)
}

// tagMetaDescription: tag name, upcoming count, next dates and towns (#2294).
func tagMetaDescription(strs I18nStrings, lang, dateFormat, label string, upcoming []Event, total int) string {
	if total < len(upcoming) {
		total = len(upcoming)
	}
	var desc string
	if total == 0 {
		desc = strs.TF("tag_desc_none", label)
	} else {
		lead := label + ": " + strs.TNF("tag_desc_count", total, total)
		desc = factsDescription(strs, lead, nextDates(lang, dateFormat, upcoming), topTowns(upcoming))
	}
	return padDescription(desc, strs.T("seo_tail_tag"))
}

// agendaMetaDescription: "This week: <n> events in <towns>" (#2294); with
// nothing in the window the agenda's own empty text, never "0 events".
func agendaMetaDescription(strs I18nStrings, window []Event) string {
	var desc string
	if len(window) == 0 {
		desc = strs.T("agenda_empty")
	} else {
		desc = strs.TNF("agenda_desc_count", len(window), len(window))
		if towns := topTowns(window); len(towns) > 0 {
			if s := desc + " " + strs.TF("seo_in_places", joinList(strs, towns)); utf8.RuneCountInString(s) <= metaDescMaxLen {
				desc = s
			}
		}
	}
	return padDescription(desc, strs.T("seo_tail_agenda"))
}

// searchMetaDescription says what the search page can do (#2294).
func searchMetaDescription(strs I18nStrings) string {
	return padDescription(strings.TrimSpace(strs.T("search_meta_desc")), strs.T("seo_tail_search"))
}
