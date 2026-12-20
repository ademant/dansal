package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"github.com/ademant/dansal/internal/logging"
	"html/template"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// FestivalsData is the template payload for GET /festivals — a year-scoped
// overview of festival-tagged events, built as a planning tool (#1144): the
// map/calendar/list all share one dataset so an organizer scoping a new
// festival date can see the whole year's landscape at a glance, the same way
// the homepage's map/week/list share one dataset.
type FestivalsData struct {
	Year     int
	PrevYear int
	NextYear int
	// YearEvents are festivals whose start falls in Year, chronological.
	YearEvents []Event
	// FoldedEvents are festivals with no edition in Year: for each location
	// with no edition this year, its most recent past edition is shown
	// instead so the venue doesn't just disappear from the year view
	// (ported from wp-dansal's group_festivals(), see #1144).
	FoldedEvents []Event
	// MapEvents is YearEvents+FoldedEvents, fed to the existing eventsGeoJSON
	// template func so the map reuses the same marker/popup code as the
	// homepage and /search.
	MapEvents []Event
	OrgMap    map[int]Organization
	TagMap    map[string]Tag
	// Rows is YearEvents for the list (#1961): past festivals marked, the
	// upcoming ones with a countdown. The map, calendar and JSON-LD keep
	// using YearEvents.
	Rows []FestivalRow
	// PastCount is how many Rows are already over; ShowPastToggle is set
	// when the year has both past and upcoming festivals — only then are
	// the past rows hidden behind the checkbox.
	PastCount      int
	ShowPastToggle bool
	// Heading is the <h1> — the keyword title when the vocabulary has
	// synonyms (#1953).
	Heading string
	// ItemListJSON is the schema.org ItemList of YearEvents (#1953).
	ItemListJSON template.JS
}

// FestivalRow is one festival in the /festivals list (#1961).
type FestivalRow struct {
	Event Event
	// Past: the festival has ended. Hidden behind the checkbox only when
	// FestivalsData.ShowPastToggle is set.
	Past bool
	// Countdown is the localized "in 12 days" / "tomorrow" / "today" /
	// "running now" for festivals that haven't ended; CountdownKind is
	// running/today/tomorrow/days, for styling.
	Countdown     string
	CountdownKind string
	// Hidden/RowClass: set by markPastRows when the past rows go behind
	// the checkbox.
	Hidden   bool
	RowClass string
}

// markPastRows hides the past rows behind the checkbox (#1961) when the
// year has both past and upcoming festivals, and reports whether it did.
// A past year (all over) or a future one (nothing over) shows every row.
func markPastRows(rows []FestivalRow, pastCount int, hasUpcoming bool) bool {
	if pastCount == 0 || !hasUpcoming {
		return false
	}
	for i := range rows {
		if rows[i].Past {
			rows[i].Hidden = true
			rows[i].RowClass = "fest-past"
		}
	}
	return true
}

// festivalCountdown classifies a festival against now (#1961): "past" once
// it has ended, "running" once it has started, else "today", "tomorrow" or
// "days" with the number of calendar days until its start. Days are counted
// between calendar dates in now's location (the instance zone), not in 24 h
// steps, so a DST change or the time of day doesn't shift the count.
func festivalCountdown(start, end, now time.Time) (kind string, days int) {
	if end.Before(start) {
		end = start
	}
	switch {
	case end.Before(now):
		return "past", 0
	case !start.After(now):
		return "running", 0
	}
	loc := now.Location()
	sy, sm, sd := start.In(loc).Date()
	ny, nm, nd := now.Date()
	// Noon UTC on both dates: the difference is a whole number of days.
	days = int(time.Date(sy, sm, sd, 12, 0, 0, 0, time.UTC).Sub(time.Date(ny, nm, nd, 12, 0, 0, 0, time.UTC)).Hours() / 24)
	switch days {
	case 0:
		return "today", 0
	case 1:
		return "tomorrow", 1
	}
	return "days", days
}

// festivalRows builds the list rows for the year's festivals (#1961).
func festivalRows(events []Event, now time.Time, strs I18nStrings) (rows []FestivalRow, pastCount int, hasUpcoming bool) {
	rows = make([]FestivalRow, 0, len(events))
	for _, e := range events {
		row := FestivalRow{Event: e}
		if start, end, ok := eventSpan(e); ok {
			kind, days := festivalCountdown(start, end, now)
			switch kind {
			case "past":
				row.Past = true
				pastCount++
			case "running":
				row.Countdown = strs.T("fest_countdown_running")
			case "today":
				row.Countdown = strs.T("fest_countdown_today")
			case "tomorrow":
				row.Countdown = strs.T("fest_countdown_tomorrow")
			default:
				row.Countdown = strs.TF("fest_countdown_days", days)
			}
			if kind != "past" {
				row.CountdownKind = kind
				hasUpcoming = true
			}
		}
		rows = append(rows, row)
	}
	return rows, pastCount, hasUpcoming
}

// festivalItemListJSON renders the year's festivals as a schema.org ItemList
// of Events (#1953). Folded entries are past editions and stay out. "" when
// there is nothing to list.
func festivalItemListJSON(domain string, events []Event) template.JS {
	if len(events) == 0 {
		return ""
	}
	elements := make([]map[string]any, 0, len(events))
	for i, e := range events {
		ev := map[string]any{
			"@type":     "Event",
			"name":      e.Title,
			"startDate": e.StartTime,
			"url":       fmt.Sprintf("https://%s/events/%d", domain, e.ID),
		}
		if e.EndTime != "" {
			ev["endDate"] = e.EndTime
		}
		if e.IsCancelled {
			ev["eventStatus"] = "https://schema.org/EventCancelled"
		}
		if l := e.Location; l != nil {
			place := map[string]any{"@type": "Place", "name": cmp.Or(l.PublicName(), l.Town)} // #2256
			addr := map[string]any{"@type": "PostalAddress"}
			if l.Town != "" {
				addr["addressLocality"] = l.Town
			}
			if c := l.CountryCode; c != "" {
				addr["addressCountry"] = strings.ToUpper(c)
			} else if l.Country != "" {
				addr["addressCountry"] = l.Country
			}
			if len(addr) > 1 {
				place["address"] = addr
			}
			ev["location"] = place
		}
		elements = append(elements, map[string]any{
			"@type":    "ListItem",
			"position": i + 1,
			"item":     ev,
		})
	}
	b, err := json.Marshal(map[string]any{
		"@context":        "https://schema.org",
		"@type":           "ItemList",
		"numberOfItems":   len(elements),
		"itemListElement": elements,
	})
	if err != nil {
		return ""
	}
	return template.JS(b)
}

// groupFoldedFestivals splits all festival-tagged events into those starting
// in the selected year and, for every location with no edition that year, a
// single folded fallback entry: its most recent edition before that year
// (#1963 — a venue whose only editions are later is not "not yet announced",
// it simply shows up in its own year).
// Mirrors wp-dansal's group_festivals() (includes/class-wpd-frontend.php),
// grouped by location only for v1 (see #1144 — style-bucket grouping can be
// added later if a venue ever hosts distinct festival series).
func groupFoldedFestivals(all []Event, year int) (yearEvents, folded []Event) {
	type locGroup struct {
		yearEvents  []Event
		latestPast  *Event // most recent edition starting before year
		latestStart time.Time
	}
	groups := map[int]*locGroup{}
	var order []int

	for i := range all {
		e := all[i]
		if e.LocationID == nil {
			continue
		}
		start, err := time.Parse(time.RFC3339, e.StartTime)
		if err != nil {
			continue
		}
		loc := *e.LocationID
		g, ok := groups[loc]
		if !ok {
			g = &locGroup{}
			groups[loc] = g
			order = append(order, loc)
		}
		y := start.UTC().Year()
		if y == year {
			g.yearEvents = append(g.yearEvents, e)
		}
		if y < year && (g.latestPast == nil || start.After(g.latestStart)) {
			cp := e
			g.latestPast = &cp
			g.latestStart = start
		}
	}

	for _, loc := range order {
		g := groups[loc]
		if len(g.yearEvents) > 0 {
			yearEvents = append(yearEvents, g.yearEvents...)
			continue
		}
		if g.latestPast != nil {
			folded = append(folded, *g.latestPast)
		}
	}

	sort.Slice(yearEvents, func(i, j int) bool { return yearEvents[i].StartTime < yearEvents[j].StartTime })
	sort.Slice(folded, func(i, j int) bool { return folded[i].StartTime > folded[j].StartTime })
	return yearEvents, folded
}

// festivalSeasonEnd is the month from which /festivals shows next year by
// default, even with festivals of this year still ahead (#2229).
const festivalSeasonEnd = time.October

// defaultFestivalYear is the year /festivals shows without ?year= (#2229):
// next year from festivalSeasonEnd on, or as soon as none of this year's
// published, non-cancelled festivals is still ahead; else this year.
func defaultFestivalYear(now time.Time, festivals []Event) int {
	year := now.Year()
	if now.Month() >= festivalSeasonEnd {
		return year + 1
	}
	for _, e := range festivals {
		if e.IsCancelled {
			continue
		}
		start, end, ok := eventSpan(e)
		if ok && start.UTC().Year() == year && !end.Before(now) { // same year rule as groupFoldedFestivals
			return year
		}
	}
	return year + 1
}

// festivalsPageHandler serves GET /festivals?year=YYYY — a year-scoped
// festival overview (map, 12-month calendar, list) — see #1144.
func festivalsPageHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		year := 0
		if v := r.URL.Query().Get("year"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 1970 && n <= 2100 {
				year = n
			}
		}

		// Fetch the whole instance's festival history (bounded by
		// apiListLimit like other whole-table lists), not just the selected
		// year, so groupFoldedFestivals can find each venue's latest edition
		// even when it falls outside Year.
		params := url.Values{}
		params.Set("tag", "festival")
		params.Set("is_published", "true")
		params.Set("include_past", "true")
		params.Set("limit", strconv.Itoa(apiListLimit))

		var all []Event
		var orgs []Organization
		var tagMap map[string]Tag
		err := fetchParallel(
			func() error {
				var err error
				all, _, err = client.GetEventsFilteredWithTotal(r.Context(), params)
				return err
			},
			func() error {
				var err error
				orgs, err = client.GetOrganizations(r.Context())
				if err != nil {
					logging.Errorf("festivals: could not load organizations: %v", err)
				}
				return nil
			},
			func() error {
				var err error
				tagMap, err = client.GetTagMap(r.Context())
				if err != nil {
					logging.Errorf("festivals: could not load tag map: %v", err)
				}
				return nil
			},
		)
		if err != nil {
			logHTTPError(w, r, err, "could not load festivals", http.StatusBadGateway)
			return
		}

		if year == 0 {
			year = defaultFestivalYear(client.InstanceNow(r.Context()), all) // #2229
		}
		yearEvents, folded := groupFoldedFestivals(all, year)
		mapEvents := make([]Event, 0, len(yearEvents)+len(folded))
		mapEvents = append(mapEvents, yearEvents...)
		mapEvents = append(mapEvents, folded...)

		lang := i18n.detectLang(r)
		strs := i18n.Strings(lang)
		// #1892/#1953: title and <h1> name the topic in the visitor's
		// language ("Festivals de bal folk & bal trad 2026"); the description
		// adds the "also known as" spellings.
		title, heading := festivalsHeading(strs, lang, year)
		desc := strs.TF("meta_desc_festivals", len(yearEvents), year, year+1)
		if line := siteSynonymsLine(strs, lang); line != "" {
			desc += ". " + line
		}
		td := tmplData(r, cfg, i18n, title, FestivalsData{})
		td.MetaDescription = metaDesc(desc, metaDescMaxLen)
		rows, pastCount, hasUpcoming := festivalRows(yearEvents, client.InstanceNow(r.Context()), strs)
		showPast := markPastRows(rows, pastCount, hasUpcoming)
		td.Data = FestivalsData{
			Year:           year,
			PrevYear:       year - 1,
			NextYear:       year + 1,
			YearEvents:     yearEvents,
			FoldedEvents:   folded,
			MapEvents:      mapEvents,
			OrgMap:         orgMapByID(orgs),
			TagMap:         tagMap,
			Rows:           rows,
			PastCount:      pastCount,
			ShowPastToggle: showPast,
			Heading:        heading,
			ItemListJSON:   festivalItemListJSON(cfg.Domain, yearEvents),
		}
		renderTemplate(w, tmpls.festivals, td)
	}
}
