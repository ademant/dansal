package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// #2172: /embed/month.

func TestParseMonthParam(t *testing.T) {
	berlin, _ := time.LoadLocation("Europe/Berlin")
	now := time.Date(2026, 12, 15, 14, 0, 0, 0, berlin)
	cases := []struct {
		in     string
		want   string
		inside bool
	}{
		{"", "2026-12", true},
		{"garbage", "2026-12", true},
		{"2026-13", "2026-12", true},
		{"2026-1", "2026-12", true},
		{"2027-02", "2027-02", true},
		{"2028-12", "2028-12", true},  // +24
		{"2029-01", "2029-01", false}, // +25 → 404
		{"2024-12", "2024-12", true},  // -24
		{"2024-11", "2024-11", false}, // -25 → 404
	}
	for _, c := range cases {
		got, ok := parseMonthParam(c.in, now)
		if got.Format("2006-01") != c.want || ok != c.inside || got.Location() != berlin || got.Day() != 1 || got.Hour() != 0 {
			t.Errorf("parseMonthParam(%q) = %s (%v), %v; want %s, %v", c.in, got, got.Location(), ok, c.want, c.inside)
		}
	}
}

func TestMonthNavURLKeepsFilters(t *testing.T) {
	cur := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	q, _ := url.ParseQuery("org=a&org=b&tags=bal-folk,fest-noz&lat=50.6&lon=7.4&radius_km=50&lang=fr&month=2026-12")
	got, _ := url.ParseQuery(strings.TrimPrefix(monthNavURL(q, cur.AddDate(0, 1, 0), cur), "?"))
	want := url.Values{"org": {"a", "b"}, "tags": {"bal-folk,fest-noz"}, "lat": {"50.6"}, "lon": {"7.4"}, "radius_km": {"50"}, "lang": {"fr"}, "month": {"2027-01"}}
	if got.Encode() != want.Encode() {
		t.Errorf("next link query = %s, want %s", got.Encode(), want.Encode())
	}
	if q.Get("month") != "2026-12" {
		t.Error("monthNavURL changed the request's own query")
	}
	if u := monthNavURL(q, cur.AddDate(0, 25, 0), cur); u != "" {
		t.Errorf("link 25 months ahead = %q, want none", u)
	}
	if u := monthNavURL(q, cur.AddDate(0, -24, 0), cur); u == "" {
		t.Error("link 24 months back missing")
	}
}

func TestBuildMonthGrid(t *testing.T) {
	berlin, _ := time.LoadLocation("Europe/Berlin")
	ev := func(id int, start, end string) Event {
		return Event{ID: id, Title: "E" + string(rune('0'+id%10)), StartTime: start, EndTime: end}
	}
	t.Run("month starting on Monday: 4 full weeks, no leading days", func(t *testing.T) {
		feb := time.Date(2027, 2, 1, 0, 0, 0, 0, berlin) // a Monday, 28 days
		g := buildMonthGrid(feb, nil, feb, "en", "")
		if len(g.Weeks) != 4 || g.Weeks[0][0].Date != "2027-02-01" || g.Weeks[3][6].Date != "2027-02-28" {
			t.Fatalf("weeks = %d, first %s, last %s", len(g.Weeks), g.Weeks[0][0].Date, g.Weeks[len(g.Weeks)-1][6].Date)
		}
		if !g.Weeks[0][0].Today || g.Weeks[0][1].Today {
			t.Error("today should be marked on 2027-02-01 only")
		}
	})
	t.Run("month starting on Sunday: 6 weeks, greyed neighbours", func(t *testing.T) {
		mar := time.Date(2026, 3, 1, 0, 0, 0, 0, berlin) // a Sunday
		g := buildMonthGrid(mar, nil, mar, "en", "")
		if len(g.Weeks) != 6 || g.Weeks[0][0].Date != "2026-02-23" || g.Weeks[5][6].Date != "2026-04-05" {
			t.Fatalf("weeks = %d, first %s, last %s", len(g.Weeks), g.Weeks[0][0].Date, g.Weeks[len(g.Weeks)-1][6].Date)
		}
		if g.Weeks[0][5].InMonth || !g.Weeks[0][6].InMonth || g.Weeks[5][2].InMonth || !g.Weeks[5][1].InMonth {
			t.Error("in-month flags wrong at the month edges")
		}
	})
	t.Run("multi-day across the month start, night end, overflow", func(t *testing.T) {
		feb := time.Date(2027, 2, 1, 0, 0, 0, 0, berlin)
		events := []Event{
			ev(1, "2027-01-30T19:00:00+01:00", "2027-02-02T18:00:00+01:00"), // spans into February
			ev(2, "2027-02-05T20:00:00+01:00", "2027-02-06T02:00:00+01:00"), // ends in the night: Feb 5 only
			ev(3, "2027-02-10T10:00:00+01:00", ""),
			ev(4, "2027-02-10T11:00:00+01:00", ""),
			ev(5, "2027-02-10T12:00:00+01:00", ""),
			ev(6, "2027-02-10T13:00:00+01:00", ""),
			ev(7, "2027-02-10T14:00:00+01:00", ""),
			ev(8, "2027-02-27T22:00:00Z", "2027-03-02T10:00:00Z"), // Feb 27 23:00 Berlin, runs past the month
		}
		g := buildMonthGrid(feb, events, time.Date(2027, 2, 10, 9, 0, 0, 0, berlin), "en", "")
		day := map[string]monthDay{}
		for _, w := range g.Weeks {
			for _, d := range w {
				day[d.Date] = d
			}
		}
		for _, d := range []string{"2027-02-01", "2027-02-02"} {
			if e := day[d].Entries; len(e) != 1 || e[0].ID != 1 || !e[0].Cont || e[0].Time != "" {
				t.Errorf("%s entries = %+v, want event 1 as continuation", d, e)
			}
		}
		if e := day["2027-02-03"].Entries; len(e) != 0 {
			t.Errorf("2027-02-03 = %+v, want empty", e)
		}
		if e := day["2027-02-05"].Entries; len(e) != 1 || e[0].ID != 2 || e[0].Cont || e[0].Time != "20:00" {
			t.Errorf("2027-02-05 = %+v, want event 2 at 20:00", e)
		}
		if e := day["2027-02-06"].Entries; len(e) != 0 {
			t.Errorf("2027-02-06 = %+v, want empty (night end)", e)
		}
		if d := day["2027-02-10"]; len(d.Entries) != 3 || len(d.More) != 2 || d.Entries[0].ID != 3 || d.More[1].ID != 7 || !d.Today {
			t.Errorf("2027-02-10 = %d shown %d more, today %v", len(d.Entries), len(d.More), d.Today)
		}
		if e := day["2027-02-27"].Entries; len(e) != 1 || e[0].ID != 8 || e[0].Time != "23:00" {
			t.Errorf("2027-02-27 = %+v, want event 8 at 23:00 Berlin", e)
		}
		if e := day["2027-02-28"].Entries; len(e) != 1 || !e[0].Cont {
			t.Errorf("2027-02-28 = %+v, want event 8 continuing", e)
		}
		var listDays []string
		for _, d := range g.List {
			listDays = append(listDays, d.Date)
		}
		if strings.Join(listDays, ",") != "2027-02-01,2027-02-02,2027-02-05,2027-02-10,2027-02-27,2027-02-28" {
			t.Errorf("list days = %v", listDays)
		}
		if g.List[0].Label == "" {
			t.Error("list day without label")
		}
	})
}

func TestEmbedMonthHandler(t *testing.T) {
	db := initDB(":memory:")
	t.Cleanup(func() { db.Close() })
	oldSite := siteCfg
	t.Cleanup(func() { siteCfg = oldSite })
	siteCfg = newSiteSettingsCache(db)

	now := time.Now().In(time.Local)
	inMonth := time.Date(now.Year(), now.Month(), 15, 20, 0, 0, 0, time.Local)
	var eventCalls int
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/info":
			w.Write([]byte(`{}`))
		case "/api/v1/events":
			eventCalls++
			var out []Event
			for i := 1; i <= 5; i++ {
				out = append(out, Event{ID: i, Title: "Bal " + string(rune('0'+i)), StartTime: inMonth.Add(time.Duration(i) * time.Minute).Format(time.RFC3339)})
			}
			json.NewEncoder(w).Encode(out)
		default:
			w.Write([]byte("[]"))
		}
	}))
	t.Cleanup(api.Close)
	h := embedMonthHandler(&Config{BaseURL: "https://example.test"}, loadTemplates(),
		&DansalClient{BaseURL: api.URL, HTTP: api.Client()}, loadI18n(""))

	get := func(q string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h(rec, httptest.NewRequest(http.MethodGet, "/embed/month"+q, nil))
		return rec
	}
	if rec := get("?month=2099-01"); rec.Code != http.StatusNotFound || eventCalls != 0 {
		t.Errorf("out of window: %d, %d event fetches; want 404 and none", rec.Code, eventCalls)
	}
	rec := get("?month=nonsense&keep=1&lang=en")
	body := rec.Body.String()
	if rec.Code != 200 || rec.Header().Get("X-Robots-Tag") != "noindex" {
		t.Fatalf("status %d, X-Robots-Tag %q", rec.Code, rec.Header().Get("X-Robots-Tag"))
	}
	for _, want := range []string{
		`data-month="` + now.Format("2006-01") + `"`,
		`rel="nofollow"`, `keep=1`, `target="_top"`,
		`href="https://example.test/events/1"`, "2 more</summary>", "dansal-embed-height", // "+" is escaped as &#43;
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q", want)
		}
	}
}
