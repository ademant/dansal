package main

// City page snippet and intro (#1891): the meta description names the next
// dates (today's or this weekend's events first), the page opens with
// "Heute" / "Dieses Wochenende" sections and a short generated intro. All of
// it is derived from the events and organisations the handler already has.

import (
	"html/template"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ademant/dansal/internal/logging"
)

// cityIntroMonths is the look-ahead of the intro's event count.
const cityIntroMonths = 3

// cityDescMaxDates is how many dates the description lists.
const cityDescMaxDates = 3

// cityOrgRef is an organisation active in a city, for the intro links.
type cityOrgRef struct {
	Name string
	Slug string
}

// CityIntro is the generated top of a city page (#1891).
type CityIntro struct {
	Upcoming   []Event // events that have not ended yet, in chronological order
	Today      []Event // events taking place today
	Weekend    []Event // events on the coming (or current) weekend, without today's
	SoonCount  int     // upcoming events in the next cityIntroMonths months
	Orgs       []cityOrgRef
	Venues     []string // distinct venue names of the upcoming events
	AgendaURL  string   // /agenda filtered to the city's venues; "" when none
	HasContent bool     // false when there is nothing to say (no upcoming events)
}

// eventSpan returns the start and end of e; the end falls back to the start.
func eventSpan(e Event) (time.Time, time.Time, bool) {
	start, ok := parseTime(e.StartTime)
	if !ok {
		return time.Time{}, time.Time{}, false
	}
	end, ok := parseTime(e.EndTime)
	if !ok || end.Before(start) {
		end = start
	}
	return start, end, true
}

// notEndedEvents returns the events that have not ended yet, in
// their original (chronological) order. The city list may include past
// events when "show past events" is on.
func notEndedEvents(events []Event, now time.Time) []Event {
	var out []Event
	for _, e := range events {
		_, end, ok := eventSpan(e)
		if !ok {
			// Dropped from the intro (fail-soft); Debug so a "missing intro"
			// report can be traced (#1919).
			logging.Debugf("city intro: event %d %q has an unparseable start_time %q, skipped", e.ID, e.Title, e.StartTime)
			continue
		}
		if !end.Before(now) {
			out = append(out, e)
		}
	}
	return out
}

// overlaps reports whether e takes place in [from, to).
func overlaps(e Event, from, to time.Time) bool {
	start, end, ok := eventSpan(e)
	return ok && start.Before(to) && !end.Before(from)
}

// weekendWindow returns the coming weekend, Friday 00:00 to Monday 00:00 in
// now's time zone. From Friday to Sunday it is the current weekend.
func weekendWindow(now time.Time) (time.Time, time.Time) {
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	var offset int
	switch now.Weekday() {
	case time.Saturday:
		offset = -1
	case time.Sunday:
		offset = -2
	default: // Monday (1) … Friday (5)
		offset = int(time.Friday - now.Weekday())
	}
	from := day.AddDate(0, 0, offset)
	return from, from.AddDate(0, 0, 3)
}

// todayAndWeekend splits upcoming into today's events and the weekend's
// events that are not already today's.
func todayAndWeekend(upcoming []Event, now time.Time) (today, weekend []Event) {
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	dayEnd := dayStart.AddDate(0, 0, 1)
	wFrom, wTo := weekendWindow(now)
	for _, e := range upcoming {
		if overlaps(e, dayStart, dayEnd) {
			today = append(today, e)
			continue
		}
		if overlaps(e, wFrom, wTo) {
			weekend = append(weekend, e)
		}
	}
	return today, weekend
}

// cityOrgs resolves the city's organisation IDs to names, sorted by name.
func cityOrgs(ids []int, orgs []Organization) []cityOrgRef {
	var out []cityOrgRef
	for _, o := range orgs {
		if o.Name != "" && slices.Contains(ids, o.ID) {
			out = append(out, cityOrgRef{Name: o.Name, Slug: effectiveSlug(o)})
		}
	}
	slices.SortFunc(out, func(a, b cityOrgRef) int {
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return out
}

// buildCityIntro assembles the generated intro of a city page.
func buildCityIntro(upcoming []Event, orgs []cityOrgRef, now time.Time) CityIntro {
	in := CityIntro{Upcoming: upcoming, Orgs: orgs}
	in.Today, in.Weekend = todayAndWeekend(upcoming, now)
	limit := now.AddDate(0, cityIntroMonths, 0)
	seenVenue := map[string]bool{}
	seenLoc := map[int]bool{}
	q := url.Values{}
	for _, e := range upcoming {
		if start, _, ok := eventSpan(e); ok && start.Before(limit) {
			in.SoonCount++
		}
		if e.Location == nil {
			continue
		}
		if name := e.Location.Location; name != "" && !seenVenue[name] {
			seenVenue[name] = true
			in.Venues = append(in.Venues, name)
		}
		if id := e.Location.ID; id > 0 && !seenLoc[id] {
			seenLoc[id] = true
			q.Add("location", strconv.Itoa(id))
		}
	}
	if len(q) > 0 {
		in.AgendaURL = "/agenda?" + q.Encode()
	}
	in.HasContent = len(upcoming) > 0
	return in
}

// joinList joins items with ", " and the language's "and" before the last.
func joinList(strs I18nStrings, items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	}
	return strs.TF("city_list_and", strings.Join(items[:len(items)-1], ", "), items[len(items)-1])
}

// joinListHTML is joinList for items that are already HTML (#1915): the
// language's "and" text is escaped, the items are inserted as they are.
func joinListHTML(strs I18nStrings, items []template.HTML) template.HTML {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	}
	// Placeholders that survive HTML escaping and never occur in i18n text.
	const head, last = "\x01head\x01", "\x01last\x01"
	s := template.HTMLEscapeString(strs.TF("city_list_and", head, last))
	rest := make([]string, len(items)-1)
	for i, it := range items[:len(items)-1] {
		rest[i] = string(it)
	}
	s = strings.Replace(s, head, strings.Join(rest, ", "), 1)
	s = strings.Replace(s, last, string(items[len(items)-1]), 1)
	return template.HTML(s)
}

// cityOrgLinks lists the organisations as links to their pages, joined like
// the descriptions ("A, B and C"), for the city page intro (#1915).
func cityOrgLinks(strs I18nStrings, orgs []cityOrgRef) template.HTML {
	links := make([]template.HTML, len(orgs))
	for i, o := range orgs {
		links[i] = template.HTML(`<a href="/org/` + template.HTMLEscapeString(url.PathEscape(o.Slug)) + `">` +
			template.HTMLEscapeString(o.Name) + `</a>`)
	}
	return joinListHTML(strs, links)
}

// cityOrgPhrase names one or two organisations, with "and others" when the
// city has more.
func cityOrgPhrase(strs I18nStrings, orgs []cityOrgRef) string {
	switch len(orgs) {
	case 0:
		return ""
	case 1:
		return orgs[0].Name
	case 2:
		return joinList(strs, []string{orgs[0].Name, orgs[1].Name})
	}
	return strs.TF("city_orgs_and_more", orgs[0].Name+", "+orgs[1].Name)
}

// orgsNameTown reports whether every organisation the city description names
// already has the town in its name (#2292). With more than two, the phrase
// ends in "and more", whose names are not shown: then the town stays.
func orgsNameTown(orgs []cityOrgRef, town string) bool {
	if len(orgs) == 0 || len(orgs) > 2 {
		return false
	}
	for _, o := range orgs {
		if !mentions(o.Name, town) {
			return false
		}
	}
	return true
}

// mentions reports whether hay contains needle as a whole word or phrase,
// ignoring case (#1912): "Folkfest hohnstein" mentions "Hohnstein", but
// "Saalburgfest" does not mention "Saal". A word is a run of letters and
// digits in any script, so the check is not limited to ASCII. An empty
// needle is never mentioned.
func mentions(hay, needle string) bool {
	if needle == "" {
		return false
	}
	h, n := strings.ToLower(hay), strings.ToLower(needle)
	isWord := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	for i := 0; i < len(h); {
		j := strings.Index(h[i:], n)
		if j < 0 {
			return false
		}
		start, end := i+j, i+j+len(n)
		before, _ := utf8.DecodeLastRuneInString(h[:start])
		after, _ := utf8.DecodeRuneInString(h[end:])
		if (start == 0 || !isWord(before)) && (end == len(h) || !isWord(after)) {
			return true
		}
		_, size := utf8.DecodeRuneInString(h[start:])
		i = start + size
	}
	return false
}

// eventLabel is "Title, Venue" for a description.
func eventLabel(e Event) string {
	if e.Location != nil && e.Location.Location != "" && !mentions(e.Title, e.Location.Location) {
		return e.Title + ", " + e.Location.Location
	}
	return e.Title
}

// cityMetaDescription builds the city page description (#1891). Order of
// preference: today's events, this weekend's, the next dates (with the
// organisations named in front when they fit), and for a city with no
// upcoming events "no new dates yet" with the last past date — never a
// "0 organisations" count (#2227). The events come from intro (#1914).
// styles (#2227, danceStyles) are appended when they fit, and a short text
// is padded to metaDescMinLen.
func cityMetaDescription(strs I18nStrings, lang, dateFormat string, city City, intro CityIntro, orgs []cityOrgRef, past []Event, styles []string) string {
	desc := cityMetaDescriptionBase(strs, lang, dateFormat, city, intro, orgs, past)
	if len(styles) > 0 {
		if s := desc + " · " + strings.Join(styles, ", "); utf8.RuneCountInString(s) <= metaDescMaxLen {
			desc = s
		}
	}
	return padDescription(desc, strs.T("seo_tail_city"))
}

func cityMetaDescriptionBase(strs I18nStrings, lang, dateFormat string, city City, intro CityIntro, orgs []cityOrgRef, past []Event) string {
	fits := func(s string) bool { return utf8.RuneCountInString(s) <= metaDescMaxLen }
	active := func(events []Event) []Event {
		var out []Event
		for _, e := range events {
			if !e.IsCancelled {
				out = append(out, e)
			}
		}
		return out
	}
	labels := func(events []Event) []string {
		var out []string
		for _, e := range events {
			out = append(out, eventLabel(e))
		}
		return out
	}

	if t := active(intro.Today); len(t) > 0 {
		return metaDesc(strs.TF("city_desc_today", city.Town, joinList(strs, labels(t))), metaDescMaxLen)
	}
	if wk := active(intro.Weekend); len(wk) > 0 {
		return metaDesc(strs.TF("city_desc_weekend", city.Town, joinList(strs, labels(wk))), metaDescMaxLen)
	}
	next := active(intro.Upcoming)
	if len(next) == 0 {
		s := strs.TF("city_desc_none", city.Town)
		if last := lastEventPhrase(strs, lang, dateFormat, past); last != "" {
			s += "; " + last
		}
		return metaDesc(s, metaDescMaxLen)
	}
	var dates []string
	seen := map[string]bool{}
	for _, e := range next {
		d := formatDateStr(lang, dateFormat, e.StartTime)
		if !seen[d] {
			seen[d] = true
			dates = append(dates, d)
		}
		if len(dates) == cityDescMaxDates {
			break
		}
	}
	dateList := joinList(strs, dates)
	// The organisation names are dropped before the dates when the text
	// would be too long.
	if p := cityOrgPhrase(strs, orgs); p != "" {
		// "Folkstanz in Berlin in Berlin" (#2292): name the town once.
		s := strs.TF("city_desc_dates_orgs", p, city.Town, dateList)
		if orgsNameTown(orgs, city.Town) {
			s = strs.TF("city_desc_dates_orgs_only", p, dateList)
		}
		if fits(s) {
			return metaDesc(s, metaDescMaxLen)
		}
	}
	return metaDesc(strs.TF("city_desc_dates", city.Town, dateList), metaDescMaxLen)
}
