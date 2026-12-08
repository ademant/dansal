package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Series date rules (#2037): fill a series' date list from a rule such as
// "every 2nd Thursday" or "every 3 weeks on Friday", optionally leaving out
// public holidays. Only a helper for the forms: dansal still stores no
// recurrence rule (#1185) — the generated dates land in the ordinary date
// table, the organiser edits them, and saving creates each one as an event
// through the existing add-date path.

// seriesRuleMaxDates caps the generated dates (one year of weekly dates).
const seriesRuleMaxDates = 52

// seriesRuleMaxSpan bounds how far a rule is searched, so a rule that
// matches nothing (e.g. day 31 with an until date in February) ends.
const seriesRuleMaxSpan = 3 * 366

// SeriesDateRule describes which dates to generate.
type SeriesDateRule struct {
	// Kind: "weekly" (every Interval weeks on Weekdays), "monthly_nth"
	// (the Nth occurrences of Weekdays in each month) or "monthly_day"
	// (day number Day of each month).
	Kind     string
	Interval int            // weekly: 1 = every week, 2 = every other week, …
	Weekdays []time.Weekday // weekly, monthly_nth
	Nth      []int          // monthly_nth: 1–4, or -1 for the last one
	Day      int            // monthly_day: 1–31; months without it are left out
	From     time.Time      // first possible date (only the date part counts)
	Until    time.Time      // last possible date; zero = no end date
	Count    int            // at most this many dates; 0 = no count limit
}

var (
	errRuleKind     = errors.New("unknown rule kind")
	errRuleWeekdays = errors.New("choose at least one weekday")
	errRuleNth      = errors.New("choose which weekday of the month")
	errRuleDay      = errors.New("day of month must be 1–31")
	errRuleRange    = errors.New("give an end date or a number of dates")
	errRuleOrder    = errors.New("end date is before the start date")
)

// generateSeriesDates lists the dates (YYYY-MM-DD) matching rule, at most
// seriesRuleMaxDates and at most rule.Count. A date for which isHoliday
// reports true is not listed but returned in skipped, and does not count
// towards Count — "10 dates without holidays" gives 10 dates. Dates are
// pure calendar dates (computed in UTC), so DST changes cannot move them;
// the start time is applied later per date in the series' local time.
func generateSeriesDates(rule SeriesDateRule, isHoliday func(date string) bool) (dates, skipped []string, err error) {
	switch rule.Kind {
	case "weekly":
		if len(rule.Weekdays) == 0 {
			return nil, nil, errRuleWeekdays
		}
		if rule.Interval < 1 {
			rule.Interval = 1
		}
	case "monthly_nth":
		if len(rule.Weekdays) == 0 {
			return nil, nil, errRuleWeekdays
		}
		if len(rule.Nth) == 0 {
			return nil, nil, errRuleNth
		}
	case "monthly_day":
		if rule.Day < 1 || rule.Day > 31 {
			return nil, nil, errRuleDay
		}
	default:
		return nil, nil, errRuleKind
	}
	if rule.Until.IsZero() && rule.Count <= 0 {
		return nil, nil, errRuleRange
	}
	from := dateOnly(rule.From)
	until := from.AddDate(0, 0, seriesRuleMaxSpan)
	if !rule.Until.IsZero() {
		u := dateOnly(rule.Until)
		if u.Before(from) {
			return nil, nil, errRuleOrder
		}
		if u.Before(until) {
			until = u
		}
	}
	limit := seriesRuleMaxDates
	if rule.Count > 0 && rule.Count < limit {
		limit = rule.Count
	}
	// Every-N-weeks counts weeks from the Monday of the start week, so
	// "every 2 weeks on Tue+Fri" keeps both days in the same week.
	anchor := from.AddDate(0, 0, -((int(from.Weekday()) + 6) % 7))

	for d := from; !d.After(until) && len(dates) < limit; d = d.AddDate(0, 0, 1) {
		if !rule.matches(d, anchor) {
			continue
		}
		s := d.Format("2006-01-02")
		if isHoliday != nil && isHoliday(s) {
			skipped = append(skipped, s)
			continue
		}
		dates = append(dates, s)
	}
	return dates, skipped, nil
}

func (rule SeriesDateRule) matches(d, anchor time.Time) bool {
	switch rule.Kind {
	case "weekly":
		weeks := int(d.Sub(anchor).Hours()/24) / 7
		return weeks%rule.Interval == 0 && slices.Contains(rule.Weekdays, d.Weekday())
	case "monthly_nth":
		if !slices.Contains(rule.Weekdays, d.Weekday()) {
			return false
		}
		nth := (d.Day()-1)/7 + 1
		last := d.AddDate(0, 0, 7).Month() != d.Month()
		return slices.Contains(rule.Nth, nth) || (last && slices.Contains(rule.Nth, -1))
	case "monthly_day":
		return d.Day() == rule.Day // a month without that day simply has no date
	}
	return false
}

func dateOnly(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// holidayChecker returns an isHoliday func for country, loading each year's
// holidays once; nil when dansal has no holiday calendar for the country.
func holidayChecker(country string) func(string) bool {
	if publicHolidays(country, 2000) == nil {
		return nil
	}
	years := map[int]map[string]struct{}{}
	return func(date string) bool {
		y, err := strconv.Atoi(date[:4])
		if err != nil {
			return false
		}
		h, ok := years[y]
		if !ok {
			h = publicHolidays(country, y)
			years[y] = h
		}
		_, hit := h[date]
		return hit
	}
}

// seriesRuleFromQuery reads a rule from the form fields the series pages
// send (rule_kind, rule_interval, rule_weekday…, rule_nth…, rule_day,
// rule_from, rule_until, rule_count).
func seriesRuleFromQuery(q map[string][]string) (SeriesDateRule, error) {
	get := func(k string) string {
		if v := q[k]; len(v) > 0 {
			return strings.TrimSpace(v[0])
		}
		return ""
	}
	atoi := func(k string) int { n, _ := strconv.Atoi(get(k)); return n }
	rule := SeriesDateRule{Kind: get("rule_kind"), Interval: atoi("rule_interval"), Day: atoi("rule_day"), Count: atoi("rule_count")}
	for _, v := range q["rule_weekday"] {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 && n <= 6 {
			rule.Weekdays = append(rule.Weekdays, time.Weekday(n))
		}
	}
	for _, v := range q["rule_nth"] {
		if n, err := strconv.Atoi(v); err == nil && (n == -1 || (n >= 1 && n <= 4)) {
			rule.Nth = append(rule.Nth, n)
		}
	}
	from, err := time.Parse("2006-01-02", get("rule_from"))
	if err != nil {
		return rule, errors.New("invalid start date")
	}
	rule.From = from
	if s := get("rule_until"); s != "" {
		if rule.Until, err = time.Parse("2006-01-02", s); err != nil {
			return rule, errors.New("invalid end date")
		}
	}
	return rule, nil
}

// adminSeriesDateRuleHandler serves GET /admin/api/series/date-rule: the
// dates a rule generates, for the series forms to put into their date table.
// With skip_holidays=1 the holiday country is the venue's
// (default_location_id), else the organisation's home country
// (organization_id), else the instance's holiday country.
func adminSeriesDateRuleHandler(client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := requireLogin(w, r); !ok {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.Query()
		rule, err := seriesRuleFromQuery(q)
		if err != nil {
			writeJSONError(w, r, http.StatusBadRequest, err.Error())
			return
		}
		resp := struct {
			Dates          []string `json:"dates"`
			Skipped        []string `json:"skipped"`
			Country        string   `json:"country,omitempty"`
			NoHolidayRules bool     `json:"no_holiday_rules,omitempty"`
			Capped         bool     `json:"capped,omitempty"`
		}{Dates: []string{}, Skipped: []string{}}
		var isHoliday func(string) bool
		if q.Get("skip_holidays") == "1" {
			resp.Country = seriesHolidayCountry(r, client, q.Get("default_location_id"), q.Get("organization_id"))
			if isHoliday = holidayChecker(resp.Country); isHoliday == nil {
				resp.NoHolidayRules = true
			}
		}
		dates, skipped, err := generateSeriesDates(rule, isHoliday)
		if err != nil {
			writeJSONError(w, r, http.StatusBadRequest, err.Error())
			return
		}
		if dates != nil {
			resp.Dates = dates
		}
		if skipped != nil {
			resp.Skipped = skipped
		}
		resp.Capped = len(dates) == seriesRuleMaxDates && (rule.Count == 0 || rule.Count > seriesRuleMaxDates)
		json.NewEncoder(w).Encode(resp)
	}
}

// seriesHolidayCountry picks the country whose public holidays apply:
// venue, then organisation, then the instance setting.
func seriesHolidayCountry(r *http.Request, client *DansalClient, locID, orgID string) string {
	if id, err := strconv.Atoi(locID); err == nil && id > 0 {
		if loc, err := client.GetLocation(r.Context(), id); err == nil && loc.CountryCode != "" {
			return strings.ToUpper(loc.CountryCode)
		}
	}
	if id, err := strconv.Atoi(orgID); err == nil && id > 0 {
		if org, err := client.GetOrganization(r.Context(), id); err == nil && org.HomeCountryCode != "" {
			return strings.ToUpper(org.HomeCountryCode)
		}
	}
	return strings.ToUpper(siteCfg.HolidayCountry())
}
