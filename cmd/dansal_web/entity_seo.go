package main

// Titles and descriptions for organisation, musician, instructor and venue
// pages (#1894). They reuse the city-page helpers in city_seo.go (#1891): the
// next dates come first, then the page's own text when it still fits.

import (
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// nonCancelled returns the events that are not cancelled.
func nonCancelled(events []Event) []Event {
	var out []Event
	for _, e := range events {
		if !e.IsCancelled {
			out = append(out, e)
		}
	}
	return out
}

// singleTown returns the one town all events' venues share, or "" when there
// is none or more than one.
func singleTown(events []Event) string {
	town := ""
	for _, e := range events {
		if e.Location == nil || e.Location.Town == "" {
			continue
		}
		if town == "" {
			town = e.Location.Town
		} else if town != e.Location.Town {
			return ""
		}
	}
	return town
}

// nextDatesPhrase joins the next distinct start dates of events (at most
// cityDescMaxDates), in the order given.
func nextDatesPhrase(strs I18nStrings, lang, dateFormat string, events []Event) string {
	var dates []string
	seen := map[string]bool{}
	for _, e := range events {
		d := formatDateStr(lang, dateFormat, e.StartTime)
		if seen[d] {
			continue
		}
		seen[d] = true
		dates = append(dates, d)
		if len(dates) == cityDescMaxDates {
			break
		}
	}
	return joinList(strs, dates)
}

// entityDescription builds "<name>: next dates on <dates> in <town>" from the
// entity's non-cancelled upcoming events, then appends own text when it fits
// within metaDescMaxLen. key picks the wording ("seo_entity_desc" or
// "seo_venue_desc"). It returns "" when there are no upcoming events and no
// own text, so the caller can fall back.
func entityDescription(strs I18nStrings, key, name string, upcoming []Event, lang, dateFormat, own string) string {
	own = plainTextDesc(own)
	// Only events that have not ended: a past date must never be named.
	active := nonCancelled(notEndedEvents(upcoming, time.Now()))
	if len(active) == 0 {
		return metaDesc(own, metaDescMaxLen)
	}
	dates := nextDatesPhrase(strs, lang, dateFormat, active)
	phrase := strs.TF("seo_next_dates", dates)
	if town := singleTown(active); town != "" && !mentions(name, town) { // a venue name with its town needs no "in <town>"
		phrase = strs.TF("seo_next_dates_town", dates, town)
	}
	s := strs.TF(key, name, phrase)
	if own != "" {
		s += " – " + own
	}
	return metaDesc(s, metaDescMaxLen)
}

// orgSEOTitle is "<Name> – Balfolk in <Town>" when the organisation's events
// take place in one town, else "<Name> – Balfolk".
func orgSEOTitle(strs I18nStrings, name string, events []Event) string {
	if town := singleTown(events); town != "" {
		return strs.TF("seo_title_in", name, town)
	}
	return strs.TF("seo_title_plain", name)
}

// venueSEOTitle is "<Name> (<Town>): events & dates" — the town left out
// when the name already names it (#2227: searches are "<venue> <town>" and
// "<venue> veranstaltungen").
func venueSEOTitle(strs I18nStrings, name, town string) string {
	if town == "" || mentions(name, town) {
		return strs.TF("seo_venue_title_plain", name)
	}
	return strs.TF("seo_venue_title", name, town)
}

// entitySEOLang returns the language and date format used for the dates in
// entity descriptions, matching the event meta descriptions.
func entitySEOLang(i18n *I18n, r *http.Request) (I18nStrings, string, string) {
	lang := i18n.detectLang(r)
	return i18n.Strings(lang), lang, siteCfg.DateFormat()
}

// #2227: search engines flag meta descriptions under ~70 characters and
// titles over ~60. These helpers lengthen short descriptions with real
// page facts first (dance styles, last date, address) and a generic tail
// last, and keep titles short.
const (
	metaDescMinLen   = 70 // below this a description is padded
	titleSiteMaxLen  = 60 // longer titles drop the " — <site name>" suffix
	eventTitleMaxLen = 65 // event page title cap (title – town, date)
	maxSEOStyles     = 3  // dance styles named in a town/venue title
)

// padDescription appends parts (each joined with " – ") while desc is
// shorter than metaDescMinLen, skipping empty parts and parts that would
// push it past metaDescMaxLen.
func padDescription(desc string, parts ...string) string {
	for _, p := range parts {
		if utf8.RuneCountInString(desc) >= metaDescMinLen {
			break
		}
		if p == "" || strings.Contains(desc, p) {
			continue
		}
		next := p
		if desc != "" {
			next = desc + " – " + p
		}
		if utf8.RuneCountInString(next) <= metaDescMaxLen {
			desc = next
		}
	}
	return desc
}

// danceStyles returns the dance style names of the events, most frequent
// first (ties in name order), at most maxSEOStyles. Events that have not
// ended win: past events count only when none of the upcoming ones names a
// style. Cancelled events never count. Names are shown through
// danceDisplayName.
func danceStyles(strs I18nStrings, upcoming, past []Event) []string {
	names := topDanceNames(upcoming, past)
	for i, d := range names {
		names[i] = danceDisplayName(strs, d)
	}
	return names
}

// topDanceNames is danceStyles without the display mapping: the stored
// dance names, for danceLinks (v2 town page, #2344).
func topDanceNames(upcoming, past []Event) []string {
	count := func(events []Event) map[string]int {
		n := map[string]int{}
		for _, e := range events {
			if e.IsCancelled {
				continue
			}
			for _, d := range e.DanceNames {
				if d = strings.TrimSpace(d); d != "" {
					n[d]++
				}
			}
		}
		return n
	}
	n := count(upcoming)
	if len(n) == 0 {
		n = count(past)
	}
	names := make([]string, 0, len(n))
	for d := range n {
		names = append(names, d)
	}
	sort.Slice(names, func(i, j int) bool {
		if n[names[i]] != n[names[j]] {
			return n[names[i]] > n[names[j]]
		}
		return names[i] < names[j]
	})
	if len(names) > maxSEOStyles {
		names = names[:maxSEOStyles]
	}
	return names
}

// stylesTitle is "Balfolk & Volkstanz in Nürnberg" — the dance styles
// before a place; "" without styles so the caller keeps its own wording.
func stylesTitle(strs I18nStrings, styles []string, place string) string {
	if len(styles) == 0 {
		return ""
	}
	return strs.TF("seo_styles_in", strings.Join(styles, " & "), place)
}

// shortEventTitle trims an event title at a word boundary so that
// "<title> – <suffix>" stays within eventTitleMaxLen; the title keeps at
// least 25 characters, the suffix (town, date) is never cut.
func shortEventTitle(title, suffix string) string {
	room := eventTitleMaxLen - utf8.RuneCountInString(suffix) - len([]rune(" – "))
	if room < 25 {
		room = 25
	}
	return truncate(title, room)
}

// lastEventPhrase names the newest start date of past (non-cancelled)
// events: "last event on 12 Oct 2026"; "" when there is none.
func lastEventPhrase(strs I18nStrings, lang, dateFormat string, past []Event) string {
	last := ""
	for _, e := range nonCancelled(past) {
		if e.StartTime > last {
			last = e.StartTime
		}
	}
	if last == "" {
		return ""
	}
	return strs.TF("seo_last_event", formatDateStr(lang, dateFormat, last))
}

// venueMetaDescription (#2227): next dates when there are any, else the
// last past date; then the dance styles and the address, padded with a
// generic tail. Never just "<name>, <town>, <country>".
func venueMetaDescription(strs I18nStrings, lang, dateFormat, venueName string, loc Location, upcoming, past []Event) string {
	desc := entityDescription(strs, "seo_venue_desc", venueName, upcoming, lang, dateFormat, "")
	if desc == "" {
		desc = strs.TF("seo_venue_desc", venueName, strs.T("seo_no_new_dates"))
		if last := lastEventPhrase(strs, lang, dateFormat, past); last != "" {
			desc += "; " + last
		}
	}
	var styles, address string
	if s := danceStyles(strs, upcoming, past); len(s) > 0 {
		styles = strings.Join(s, ", ")
	}
	if loc.Address != "" {
		address = strings.Join(strings.Fields(loc.Address), " ")
		if place := strings.Join(strings.Fields(loc.Zipcode+" "+loc.Town), " "); place != "" {
			address += ", " + place
		}
	}
	return padDescription(desc, styles, address, strs.T("seo_tail_venue"))
}

// orName is desc, or name when desc is empty — padDescription then adds a
// tail to a description that still names the page.
func orName(desc, name string) string {
	if desc == "" {
		return name
	}
	return desc
}

// appendIfFits appends suffix to desc when the result stays within
// metaDescMaxLen.
func appendIfFits(desc, suffix string) string {
	if utf8.RuneCountInString(desc+suffix) <= metaDescMaxLen {
		return desc + suffix
	}
	return desc
}
