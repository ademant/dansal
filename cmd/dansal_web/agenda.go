package main

import (
	"iter"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"
)

// The agenda (#1580): a printable, day-grouped view of the next seven days.
// It shares the organisation and location filtering with /embed/events, so the
// two can't drift apart.

// agendaWindowDays is how many days the agenda shows, today included.
const agendaWindowDays = 7

// filterEventsByOrgLoc keeps the events of the given organisations and
// locations. A nil map means "no filter on that dimension".
func filterEventsByOrgLoc(events []Event, orgFilter, locFilter map[int]bool) []Event {
	return eventFilter{orgs: orgFilter, locs: locFilter}.apply(events)
}

// eventFilter holds the hard filters of the list embeds (#2163) and the
// agenda. The filters AND-combine; a nil set means "no filter on that
// dimension". Tags and countries are any-of within their dimension.
type eventFilter struct {
	orgs, locs map[int]bool
	tags       map[string]bool // tag slugs
	countries  map[string]bool // upper-case ISO 3166-1 alpha-2
}

// parseEventFilter reads org=, location=, tags= and country= (each
// repeatable; tags= and country= also take comma lists). Values that resolve
// to nothing (unknown tag slug, malformed country code, non-numeric
// location) are ignored so a typo on a third-party page doesn't break the
// embed; when none is left, that filter is off. vocab is the tag vocabulary;
// when it is empty (API unavailable) tag slugs are taken as given.
func parseEventFilter(q url.Values, orgs []Organization, vocab []Tag) eventFilter {
	f := eventFilter{
		orgs: resolveOrgSlugs(orgs, q["org"]),
		locs: resolveLocationIDs(q["location"]),
	}
	known := make(map[string]bool, len(vocab))
	for _, t := range vocab {
		known[t.Slug] = true
	}
	for v := range splitParamValues(q["tags"]) {
		slug := strings.ToLower(v)
		if len(known) > 0 && !known[slug] {
			continue
		}
		if f.tags == nil {
			f.tags = map[string]bool{}
		}
		f.tags[slug] = true
	}
	for v := range splitParamValues(q["country"]) {
		cc := strings.ToUpper(v)
		if len(cc) != 2 || cc[0] < 'A' || cc[0] > 'Z' || cc[1] < 'A' || cc[1] > 'Z' {
			continue
		}
		if f.countries == nil {
			f.countries = map[string]bool{}
		}
		f.countries[cc] = true
	}
	return f
}

// splitParamValues yields the trimmed, non-empty parts of repeated and/or
// comma-separated query values.
func splitParamValues(values []string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for _, v := range values {
			for part := range strings.SplitSeq(v, ",") {
				if part = strings.TrimSpace(part); part != "" && !yield(part) {
					return
				}
			}
		}
	}
}

func (f eventFilter) apply(events []Event) []Event {
	if f.orgs == nil && f.locs == nil && f.tags == nil && f.countries == nil {
		return events
	}
	var out []Event
	for _, e := range events {
		if f.matches(e) {
			out = append(out, e)
		}
	}
	return out
}

func (f eventFilter) matches(e Event) bool {
	if f.orgs != nil && (e.OrganizationID == nil || !f.orgs[*e.OrganizationID]) {
		return false
	}
	if f.locs != nil && (e.LocationID == nil || !f.locs[*e.LocationID]) {
		return false
	}
	// Rooms carry their building's country: the API's event list falls back
	// to the parent location's country_code.
	if f.countries != nil && (e.Location == nil || !f.countries[strings.ToUpper(e.Location.CountryCode)]) {
		return false
	}
	if f.tags != nil && !slices.ContainsFunc(e.Tags, func(t string) bool { return f.tags[t] }) {
		return false
	}
	return true
}

// agendaEntry is one event line in the agenda.
type agendaEntry struct {
	ID          int
	Title       string
	TimeLabel   string
	Where       string
	Organizer   string
	IsCancelled bool
}

// agendaDay groups the entries of one local calendar day.
type agendaDay struct {
	Label   string
	Date    string
	Entries []agendaEntry
}

// agendaDays builds the day-grouped agenda for the window that starts today.
// Cancelled events are left out; entries are sorted by start time within each
// day. Times are read in the server's local zone, which is the instance zone.
func agendaDays(events []Event, orgNames map[int]string, now time.Time, lang, dateFormat string) []agendaDay {
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	end := today.AddDate(0, 0, agendaWindowDays)

	type timed struct {
		ev Event
		t  time.Time
	}
	var inWindow []timed
	for _, e := range events {
		if e.IsCancelled {
			continue
		}
		t, ok := parseTime(e.StartTime)
		if !ok {
			continue
		}
		t = t.In(now.Location())
		if t.Before(today) || !t.Before(end) {
			continue
		}
		inWindow = append(inWindow, timed{ev: e, t: t})
	}
	sort.SliceStable(inWindow, func(i, j int) bool { return inWindow[i].t.Before(inWindow[j].t) })

	var days []agendaDay
	index := map[string]int{}
	for _, item := range inWindow {
		date := item.t.Format("2006-01-02")
		i, ok := index[date]
		if !ok {
			i = len(days)
			index[date] = i
			days = append(days, agendaDay{
				Label: formatDateStr(lang, dateFormat, item.t.Format(time.RFC3339)),
				Date:  date,
			})
		}
		where := ""
		if item.ev.Location != nil {
			where = item.ev.Location.Location
			if item.ev.Location.Town != "" && item.ev.Location.Town != where {
				where = where + ", " + item.ev.Location.Town
			}
		}
		org := ""
		if item.ev.OrganizationID != nil {
			org = orgNames[*item.ev.OrganizationID]
		}
		days[i].Entries = append(days[i].Entries, agendaEntry{
			ID:        item.ev.ID,
			Title:     item.ev.Title,
			TimeLabel: item.t.Format("15:04"),
			Where:     where,
			Organizer: org,
		})
	}
	return days
}

// agendaPageData is the template data for /agenda.
type agendaPageData struct {
	Days []agendaDay
}

// agendaHandler serves GET /agenda. The filters are org (slug, repeatable),
// location (id, repeatable) and tag (one slug), so a filtered agenda can be
// shared as a link.
func agendaHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		allEvents, err := client.GetFutureEventsCached(r.Context()) // #2168: the whole future, not the first 100
		if err != nil {
			logHTTPError(w, r, err, "agenda: could not load events", http.StatusBadGateway)
			return
		}
		allOrgs, err := client.GetOrganizations(r.Context())
		if err != nil {
			logHTTPError(w, r, err, "agenda: could not load organisations", http.StatusBadGateway)
			return
		}
		q := r.URL.Query()
		events := filterEventsByOrgLoc(allEvents, resolveOrgSlugs(allOrgs, q["org"]), resolveLocationIDs(q["location"]))
		if tag := q.Get("tag"); tag != "" {
			var tagged []Event
			for _, e := range events {
				for _, t := range e.Tags {
					if t == tag {
						tagged = append(tagged, e)
						break
					}
				}
			}
			events = tagged
		}

		orgNames := make(map[int]string, len(allOrgs))
		for _, o := range allOrgs {
			orgNames[o.ID] = o.Name
		}
		lang := i18n.detectLang(r)
		days := agendaDays(events, orgNames, time.Now(), lang, siteCfg.DateFormat())
		title := i18n.T(r, "agenda_title")
		renderTemplate(w, tmpls.agenda, tmplData(r, cfg, i18n, title, agendaPageData{Days: days}))
	}
}
