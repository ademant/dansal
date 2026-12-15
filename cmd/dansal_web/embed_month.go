package main

import (
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"time"
)

// /embed/month (#2172): a classic month grid (Mon–Sun) for sites that showed
// one on WordPress (wp-dansal's calendar page). Server-rendered; the prev/next
// links are plain GET links that keep every filter parameter.

// embedMonthWindow is how many months /embed/month reaches either side of the
// current month. Further out is a 404, so the prev/next links don't form an
// endless crawl trap (wp-dansal had the same limit).
const embedMonthWindow = 24

// embedMonthCellMax is how many events a day cell lists before the rest go
// behind a "+N more" toggle.
const embedMonthCellMax = 3

// monthEntry is one event line in a day cell.
type monthEntry struct {
	ID        int
	Title     string
	Time      string // start time on the event's first day, "" on later days
	Cont      bool   // a later day of a multi-day event
	Cancelled bool
}

// monthDay is one cell of the month grid.
type monthDay struct {
	Date    string // YYYY-MM-DD
	Day     int
	Label   string // weekday + date, for the narrow-screen list
	InMonth bool
	Today   bool
	Entries []monthEntry // the first embedMonthCellMax
	More    []monthEntry // the rest
}

// monthGrid is the month's weeks (4–6 rows of 7 days, Monday first) and, for
// narrow screens, the month's days that have events.
type monthGrid struct {
	Weeks [][7]monthDay
	List  []monthDay
}

// parseMonthParam reads ?month=YYYY-MM. Empty or malformed → the current
// month; a valid month more than embedMonthWindow months away → ok=false
// (404). The result is the first day of the month at 00:00 in now's zone.
func parseMonthParam(s string, now time.Time) (time.Time, bool) {
	cur := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	t, err := time.ParseInLocation("2006-01", s, now.Location())
	if err != nil || len(s) != 7 {
		return cur, true
	}
	return t, monthsBetween(cur, t) <= embedMonthWindow && monthsBetween(t, cur) <= embedMonthWindow
}

// monthsBetween is how many months b lies after a (negative when before).
func monthsBetween(a, b time.Time) int {
	return (b.Year()-a.Year())*12 + int(b.Month()) - int(a.Month())
}

// monthNavURL is the link to another month that keeps every other query
// parameter (filters, lang). "" when that month is outside the window.
func monthNavURL(q url.Values, month, cur time.Time) string {
	if d := monthsBetween(cur, month); d > embedMonthWindow || d < -embedMonthWindow {
		return ""
	}
	v := url.Values{}
	for k, vals := range q {
		v[k] = append([]string(nil), vals...)
	}
	v.Set("month", month.Format("2006-01"))
	return "?" + v.Encode()
}

// eventDays returns the first and last calendar day (in loc) an event
// covers. An end before 05:00 on a later date counts as the night of the
// previous day, as on the event pages (isoEndDate).
func eventDays(e Event, loc *time.Location) (first, last time.Time, ok bool) {
	st, ok := parseTime(e.StartTime)
	if !ok {
		return time.Time{}, time.Time{}, false
	}
	st = st.In(loc)
	first = time.Date(st.Year(), st.Month(), st.Day(), 0, 0, 0, 0, loc)
	last = first
	if en, ok := parseTime(e.EndTime); ok {
		en = en.In(loc)
		day := time.Date(en.Year(), en.Month(), en.Day(), 0, 0, 0, 0, loc)
		if en.Hour() < 5 && day.After(first) {
			day = day.AddDate(0, 0, -1)
		}
		if day.After(first) {
			last = day
		}
	}
	return first, last, true
}

// buildMonthGrid lays out the month that starts at month (first day, 00:00
// in its zone). events must be sorted by start time; each is listed on every
// day of the month it covers.
func buildMonthGrid(month time.Time, events []Event, today time.Time, lang, timeFormat string) monthGrid {
	loc := month.Location()
	next := month.AddDate(0, 1, 0)
	gridStart := month.AddDate(0, 0, -((int(month.Weekday()) + 6) % 7))
	todayISO := today.In(loc).Format("2006-01-02")

	byDay := map[string][]monthEntry{}
	for _, e := range events {
		first, last, ok := eventDays(e, loc)
		if !ok {
			continue
		}
		clock := ""
		if st, ok := parseTime(e.StartTime); ok {
			st = st.In(loc)
			clock = fmtClock(timeFormat, st.Hour(), st.Minute())
		}
		for d := first; !d.After(last); d = d.AddDate(0, 0, 1) {
			if d.Before(month) {
				continue
			}
			if !d.Before(next) {
				break
			}
			en := monthEntry{ID: e.ID, Title: e.Title, Cont: !d.Equal(first), Cancelled: e.IsCancelled}
			if !en.Cont {
				en.Time = clock
			}
			k := d.Format("2006-01-02")
			byDay[k] = append(byDay[k], en)
		}
	}

	var g monthGrid
	for d := gridStart; d.Before(next); { // whole weeks: d is a Monday here
		var week [7]monthDay
		for i := range week {
			iso := d.Format("2006-01-02")
			md := monthDay{Date: iso, Day: d.Day(), InMonth: !d.Before(month) && d.Before(next), Today: iso == todayISO}
			if md.InMonth {
				all := byDay[iso]
				// Continuations of earlier days first, then by start time
				// (events arrive sorted, so a stable sort keeps that order).
				sort.SliceStable(all, func(a, b int) bool { return all[a].Cont && !all[b].Cont })
				md.Entries = all
				if len(all) > embedMonthCellMax {
					md.Entries, md.More = all[:embedMonthCellMax], all[embedMonthCellMax:]
				}
				if len(all) > 0 {
					md.Label = locWeekday(lang, d.Weekday()) + " " + formatDateStr(lang, "", iso)
					g.List = append(g.List, md)
				}
			}
			week[i] = md
			d = d.AddDate(0, 0, 1)
		}
		g.Weeks = append(g.Weeks, week)
	}
	return g
}

// embedMonthHandler serves GET /embed/month — one month as a Mon–Sun grid
// (a day-grouped list below 600 px), with the shared embed filters.
func embedMonthHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		lang := embedLang(r, i18n)
		q := r.URL.Query()
		now := client.InstanceNow(r.Context())
		month, ok := parseMonthParam(q.Get("month"), now)
		if !ok {
			http.NotFound(w, r)
			return
		}
		// Every month is one more URL: keep them out of search indexes.
		w.Header().Set("X-Robots-Tag", "noindex")
		next := month.AddDate(0, 1, 0)

		filter := EventFilter{
			IsPublished:     true,
			IncludePast:     true,
			EndTimeAfter:    month.Unix(),
			StartTimeBefore: next.Unix(),
			Limit:           apiListLimit,
		}
		allEvents, err := client.GetEventsFiltered(r.Context(), filter.Values())
		if err != nil {
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
		allOrgs, err := client.GetOrganizations(r.Context())
		if err != nil {
			logHTTPError(w, r, err, "could not load organizations", http.StatusBadGateway)
			return
		}
		events := embedEventFilter(r, client, allOrgs).apply(allEvents)
		sort.SliceStable(events, func(i, j int) bool { return events[i].StartTime < events[j].StartTime })

		cur := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
		grid := buildMonthGrid(month, events, now, lang, siteCfg.TimeFormatSite())
		var weekdays [7]string
		for i := range weekdays {
			weekdays[i] = locWeekday(lang, time.Weekday((i+1)%7))
		}
		renderEmbed(w, tmpls.embedMonth, map[string]any{
			"Lang":       lang,
			"Nonce":      nonceFromRequest(r),
			"Strings":    i18n.Strings(lang),
			"BaseURL":    cfg.BaseURL,
			"SiteName":   embedSiteName(cfg),
			"Grid":       grid,
			"Weekdays":   weekdays,
			"MonthISO":   month.Format("2006-01"),
			"MonthLabel": locMonth(lang, month.Month()) + " " + strconv.Itoa(month.Year()),
			"PrevURL":    monthNavURL(q, month.AddDate(0, -1, 0), cur),
			"NextURL":    monthNavURL(q, next, cur),
		})
	}
}
