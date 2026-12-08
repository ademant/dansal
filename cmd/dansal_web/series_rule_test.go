package main

import (
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func ruleDate(s string) time.Time {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		panic(err)
	}
	return t
}

// TestGenerateSeriesDates is the #2037 generator table.
func TestGenerateSeriesDates(t *testing.T) {
	wd := func(d ...time.Weekday) []time.Weekday { return d }
	tests := []struct {
		name    string
		rule    SeriesDateRule
		holiday func(string) bool
		want    []string
		skipped []string
		err     error
	}{
		{name: "every week on Thursday",
			rule: SeriesDateRule{Kind: "weekly", Interval: 1, Weekdays: wd(time.Thursday), From: ruleDate("2026-01-01"), Count: 4},
			want: []string{"2026-01-01", "2026-01-08", "2026-01-15", "2026-01-22"}},
		{name: "every 2 weeks, two days in the same week",
			rule: SeriesDateRule{Kind: "weekly", Interval: 2, Weekdays: wd(time.Tuesday, time.Friday), From: ruleDate("2026-01-07"), Until: ruleDate("2026-02-01")},
			// week of Mon 5 Jan: Tue 6 is before From, Fri 9; week of 19 Jan: 20, 23.
			want: []string{"2026-01-09", "2026-01-20", "2026-01-23"}},
		{name: "every 3 weeks",
			rule: SeriesDateRule{Kind: "weekly", Interval: 3, Weekdays: wd(time.Sunday), From: ruleDate("2026-03-01"), Count: 3},
			want: []string{"2026-03-01", "2026-03-22", "2026-04-12"}},
		{name: "2nd Thursday",
			rule: SeriesDateRule{Kind: "monthly_nth", Nth: []int{2}, Weekdays: wd(time.Thursday), From: ruleDate("2026-01-01"), Count: 3},
			want: []string{"2026-01-08", "2026-02-12", "2026-03-12"}},
		{name: "1st and 3rd Friday",
			rule: SeriesDateRule{Kind: "monthly_nth", Nth: []int{1, 3}, Weekdays: wd(time.Friday), From: ruleDate("2026-05-01"), Until: ruleDate("2026-06-30")},
			want: []string{"2026-05-01", "2026-05-15", "2026-06-05", "2026-06-19"}},
		{name: "last Sunday, months with 4 and 5 Sundays",
			// Feb 2026 has 4 Sundays (last 22nd), Mar 2026 has 5 (last 29th), May 2026 has 5 (31st).
			rule: SeriesDateRule{Kind: "monthly_nth", Nth: []int{-1}, Weekdays: wd(time.Sunday), From: ruleDate("2026-02-01"), Until: ruleDate("2026-05-31")},
			want: []string{"2026-02-22", "2026-03-29", "2026-04-26", "2026-05-31"}},
		{name: "4th and last can be the same day",
			rule: SeriesDateRule{Kind: "monthly_nth", Nth: []int{4, -1}, Weekdays: wd(time.Sunday), From: ruleDate("2026-02-01"), Until: ruleDate("2026-03-31")},
			want: []string{"2026-02-22", "2026-03-22", "2026-03-29"}},
		{name: "day 31 left out in short months, not rolled over",
			rule: SeriesDateRule{Kind: "monthly_day", Day: 31, From: ruleDate("2026-01-01"), Until: ruleDate("2026-07-31")},
			want: []string{"2026-01-31", "2026-03-31", "2026-05-31", "2026-07-31"}},
		{name: "cap at 52",
			rule: SeriesDateRule{Kind: "weekly", Weekdays: wd(time.Monday, time.Tuesday), From: ruleDate("2026-01-01"), Until: ruleDate("2027-12-31")},
			want: nil /* length checked below */},
		{name: "holidays left out, not counted",
			rule:    SeriesDateRule{Kind: "weekly", Interval: 1, Weekdays: wd(time.Friday), From: ruleDate("2026-12-18"), Count: 3},
			holiday: holidayChecker("DE"),
			// Fri 25 Dec 2026 = Christmas; Fri 1 Jan 2027 = New Year.
			want:    []string{"2026-12-18", "2027-01-08", "2027-01-15"},
			skipped: []string{"2026-12-25", "2027-01-01"}},
		{name: "DST change keeps plain dates",
			// Europe switches to summer time on Sun 29 Mar 2026.
			rule: SeriesDateRule{Kind: "weekly", Interval: 1, Weekdays: wd(time.Saturday, time.Monday), From: ruleDate("2026-03-27"), Count: 3},
			want: []string{"2026-03-28", "2026-03-30", "2026-04-04"}},
		{name: "From with a time of day in another zone",
			rule: SeriesDateRule{Kind: "weekly", Weekdays: wd(time.Thursday), From: time.Date(2026, 1, 1, 23, 30, 0, 0, time.FixedZone("CET", 3600)), Count: 1},
			want: []string{"2026-01-01"}},
		{name: "no weekday", rule: SeriesDateRule{Kind: "weekly", From: ruleDate("2026-01-01"), Count: 2}, err: errRuleWeekdays},
		{name: "no nth", rule: SeriesDateRule{Kind: "monthly_nth", Weekdays: wd(time.Monday), From: ruleDate("2026-01-01"), Count: 2}, err: errRuleNth},
		{name: "bad day", rule: SeriesDateRule{Kind: "monthly_day", Day: 32, From: ruleDate("2026-01-01"), Count: 2}, err: errRuleDay},
		{name: "no range", rule: SeriesDateRule{Kind: "monthly_day", Day: 1, From: ruleDate("2026-01-01")}, err: errRuleRange},
		{name: "until before from", rule: SeriesDateRule{Kind: "monthly_day", Day: 1, From: ruleDate("2026-02-01"), Until: ruleDate("2026-01-01")}, err: errRuleOrder},
		{name: "unknown kind", rule: SeriesDateRule{Kind: "daily", From: ruleDate("2026-01-01"), Count: 1}, err: errRuleKind},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, skipped, err := generateSeriesDates(tc.rule, tc.holiday)
			if err != tc.err {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if tc.name == "cap at 52" {
				if len(got) != seriesRuleMaxDates {
					t.Fatalf("got %d dates, want the cap %d", len(got), seriesRuleMaxDates)
				}
				return
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("dates = %v, want %v", got, tc.want)
			}
			if !reflect.DeepEqual(skipped, tc.skipped) {
				t.Errorf("skipped = %v, want %v", skipped, tc.skipped)
			}
		})
	}
}

// TestHolidayChecker covers the countries the issue names.
func TestHolidayChecker(t *testing.T) {
	cases := map[string]string{
		"DE": "2026-10-03", // Day of German Unity
		"NL": "2026-04-27", // King's Day
		"FR": "2026-07-14", // Bastille Day
		"BE": "2026-07-21", // National Day
	}
	for country, day := range cases {
		h := holidayChecker(country)
		if h == nil || !h(day) || h("2026-06-10") {
			t.Errorf("%s: holiday %s not recognised, or an ordinary day was", country, day)
		}
		if !h("2027-12-25") {
			t.Errorf("%s: Christmas 2027 missing (second year not loaded?)", country)
		}
	}
	if holidayChecker("XX") != nil || holidayChecker("") != nil {
		t.Error("unknown country should have no checker")
	}
}

// seriesRuleTestEnv fakes the API parts the rule endpoint and the add-dates
// form use: one location, the organisations list, and series add-date.
func seriesRuleTestEnv(t *testing.T) (*DansalClient, *[]map[string]any) {
	t.Helper()
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	siteCfg = newSiteSettingsCache(db)

	var mu sync.Mutex
	added := []map[string]any{}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/locations/7":
			io.WriteString(w, `{"id":7,"location":"Zaal","country_code":"nl"}`)
		case r.URL.Path == "/api/v1/organizations":
			io.WriteString(w, `[{"id":3,"name":"Folk FR","home_country_code":"FR"}]`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/series/5/add-date":
			var b map[string]any
			json.NewDecoder(r.Body).Decode(&b)
			mu.Lock()
			added = append(added, b)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(api.Close)
	return &DansalClient{BaseURL: api.URL, HTTP: api.Client()}, &added
}

// TestSeriesDateRuleHandler: the endpoint applies the venue's country, then
// the organisation's, and reports skipped holidays.
func TestSeriesDateRuleHandler(t *testing.T) {
	client, _ := seriesRuleTestEnv(t)
	h := adminSeriesDateRuleHandler(client)
	call := func(q string) (int, map[string]any) {
		r := withSessionUser(httptest.NewRequest(http.MethodGet, "/admin/api/series/date-rule?"+q, nil), &SessionUser{ID: 1, Role: "admin"})
		rec := httptest.NewRecorder()
		h(rec, r)
		var out map[string]any
		json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	// Mondays in late April 2026: King's Day (NL) is Mon 27 Apr.
	base := "rule_kind=weekly&rule_interval=1&rule_weekday=1&rule_from=2026-04-20&rule_count=2&skip_holidays=1"

	code, out := call(base + "&default_location_id=7&organization_id=3")
	if code != 200 || out["country"] != "NL" {
		t.Fatalf("venue country: code=%d out=%v", code, out)
	}
	if got := out["dates"].([]any); len(got) != 2 || got[0] != "2026-04-20" || got[1] != "2026-05-04" {
		t.Errorf("dates = %v", got)
	}
	if got := out["skipped"].([]any); len(got) != 1 || got[0] != "2026-04-27" {
		t.Errorf("skipped = %v", got)
	}

	// No venue: the organisation's country (FR has no holiday on 27 Apr).
	code, out = call(base + "&organization_id=3")
	if code != 200 || out["country"] != "FR" || len(out["skipped"].([]any)) != 0 {
		t.Errorf("org country: code=%d out=%v", code, out)
	}

	// Nothing known: no holiday calendar, said so, nothing skipped.
	code, out = call(base)
	if code != 200 || out["no_holiday_rules"] != true {
		t.Errorf("no country: code=%d out=%v", code, out)
	}

	if code, _ := call("rule_kind=weekly&rule_from=2026-04-20&rule_count=2"); code != http.StatusBadRequest {
		t.Errorf("rule without weekday: code=%d, want 400", code)
	}
	if code, _ := call("rule_kind=weekly&rule_weekday=1&rule_from=nope&rule_count=2"); code != http.StatusBadRequest {
		t.Errorf("bad date: code=%d, want 400", code)
	}
}

// TestSeriesAddDatesHandler: the edit form's table creates exactly the
// listed rows (a removed row is simply not posted), with per-row times.
func TestSeriesAddDatesHandler(t *testing.T) {
	client, added := seriesRuleTestEnv(t)
	form := url.Values{
		"series_date":  {"2026-05-01", "", "2026-05-15", "2026-06-05"},
		"series_start": {"", "", "19:30", ""},
		"series_end":   {"", "", "", ""},
	}
	r := httptest.NewRequest(http.MethodPost, "/admin/series/5/add-dates", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.SetPathValue("id", "5")
	r = withSessionUser(r, &SessionUser{ID: 1, Role: "admin"})
	rec := httptest.NewRecorder()
	adminSeriesAddDatesHandler(&Config{}, client)(rec, r)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	want := []map[string]any{
		{"date": "2026-05-01"},
		{"date": "2026-05-15", "start_time": "19:30"},
		{"date": "2026-06-05"},
	}
	if !reflect.DeepEqual(*added, want) {
		t.Errorf("added = %v, want %v", *added, want)
	}
}

// TestSeriesFormsRenderDateRule: both series forms carry the rule box and
// the date table it fills; the new form keeps prefilled (assigned) rows.
func TestSeriesFormsRenderDateRule(t *testing.T) {
	seriesRuleTestEnv(t)
	tmpls := loadTemplates()
	i18n := loadI18n("")
	cfg := &Config{Domain: "example.test"}
	render := func(tmpl string, data any) string {
		req := httptest.NewRequest(http.MethodGet, "/admin/series", nil)
		rec := httptest.NewRecorder()
		tt := tmpls.adminSeriesNew
		if tmpl == "edit" {
			tt = tmpls.adminSeriesEdit
		}
		renderTemplate(rec, tt, tmplData(req, cfg, i18n, "t", data))
		body := rec.Body.String()
		if rec.Code != http.StatusOK || strings.Contains(body, "template error") {
			t.Fatalf("%s: code=%d tail=%s", tmpl, rec.Code, body[max(0, len(body)-400):])
		}
		return body
	}
	newBody := render("new", AdminSeriesNewData{PrefillDateCount: 2})
	editBody := render("edit", AdminSeriesEditData{Series: EventSeries{ID: 5}})
	for name, body := range map[string]string{"new": newBody, "edit": editBody} {
		for _, want := range []string{`id="date-rule"`, `name="rule_kind"`, `value="monthly_nth"`, `name="rule_nth" value="-1"`, `id="sd-body"`, `function growSDTable`} {
			if !strings.Contains(body, want) {
				t.Errorf("%s form: missing %s", name, want)
			}
		}
	}
	if !strings.Contains(newBody, `data-keep="2"`) {
		t.Error("new form: prefilled rows not kept (data-keep)")
	}
	if !strings.Contains(editBody, `action="/admin/series/5/add-dates"`) {
		t.Error("edit form: add-dates form missing")
	}
}
