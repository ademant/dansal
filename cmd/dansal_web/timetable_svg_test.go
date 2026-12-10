package main

import (
	"encoding/json"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// ttTestEvent is a two-day festival: yesterday (over) with one room, and
// tomorrow with two rooms; one entry per day has a description.
func ttTestEvent(now time.Time) Event {
	y := now.AddDate(0, 0, -1).Format("2006-01-02")
	tm := now.AddDate(0, 0, 1).Format("2006-01-02")
	loc := 1
	return Event{
		ID: 1, Title: "Folk & Fest <2026>", IsPublished: true,
		StartTime: now.AddDate(0, 0, -1).Format("2006-01-02") + "T10:00:00+01:00",
		EndTime:   now.AddDate(0, 0, 1).Format("2006-01-02") + "T23:00:00+01:00",
		Location:  &Location{Location: "Kulturhaus", Town: "Leipzig"},
		Timetable: []TimetableEntry{
			{ID: 10, EntryDate: y, StartTime: "10:00", EndTime: "11:00", Title: "Gestern", Description: "Alt"},
			{ID: 20, EntryDate: tm, StartTime: "14:00", EndTime: "15:30", Title: "Bourrée-Workshop", Room: "Saal", EntryType: "dance-workshop", InstructorName: "Anna", Description: "Für **alle**"},
			{ID: 21, EntryDate: tm, StartTime: "14:30", EndTime: "15:00", Title: "Pause", Room: "Studio", EntryType: "break"},
			{ID: 22, EntryDate: tm, StartTime: "20:00", EndTime: "01:00", Title: "Ball", LocationID: &loc, LocationName: "Großer Saal", MusicianName: "Trio X"},
		},
	}
}

func TestBuildTTDays(t *testing.T) {
	now := time.Now()
	e := ttTestEvent(now)
	all := buildTTDays(e, "de", "example.org", "Sonst", now, false)
	if len(all) != 2 {
		t.Fatalf("days: %d", len(all))
	}
	future := buildTTDays(e, "de", "example.org", "Sonst", now, true)
	if len(future) != 1 || future[0].Date != now.AddDate(0, 0, 1).Format("2006-01-02") {
		t.Fatalf("past day not dropped: %+v", future)
	}
	d := future[0]
	if len(d.Columns) != 3 || d.StartAt >= d.EndAt || len(d.Marks) < 2 || d.Marks[0].Top != 0 {
		t.Fatalf("day layout: %d columns, %d..%d, marks %+v", len(d.Columns), d.StartAt, d.EndAt, d.Marks)
	}
	var ws, ball ttViewEntry
	for _, c := range d.Columns {
		for _, en := range c.Entries {
			switch en.ID {
			case 20:
				ws = en
			case 22:
				ball = en
			}
			if en.Top < 0 || en.Top+en.Height > 1.0001 || en.Width <= 0 {
				t.Errorf("entry %d out of range: %+v", en.ID, en)
			}
		}
	}
	if ws.URL != "https://example.org/events/1#tt-entry-20" || ws.Kind != "workshop" || ws.Who != "Anna" {
		t.Errorf("workshop entry %+v", ws)
	}
	if ball.URL != "" || ball.EndAt-ball.StartAt != 5*3600 || ball.Who != "Trio X" {
		t.Errorf("ball entry (crosses midnight, no description) %+v", ball)
	}
}

func TestTimetableSVG(t *testing.T) {
	now := time.Now()
	e := ttTestEvent(now)
	days := buildTTDays(e, "en", "example.org", "Other", now, false)
	for _, o := range []ttSVGOpts{{}, {Portrait: true, Dark: true, Banner: "https://example.org/api/v1/images/1?format=jpeg&x=<y>"}} {
		for _, d := range days {
			svg := renderTimetableSVG(e.Title, ttSubtitle(e, d), "example.org/events/1", d, o)
			dec := xml.NewDecoder(strings.NewReader(svg))
			for {
				if _, err := dec.Token(); err == io.EOF {
					break
				} else if err != nil {
					t.Fatalf("%+v %s: not well-formed: %v", o, d.Date, err)
				}
			}
			if !strings.Contains(svg, "Folk &amp; Fest &lt;2026&gt;") {
				t.Error("title not escaped as text")
			}
			want := `width="297mm" height="210mm"`
			if o.Portrait {
				want = `width="210mm" height="297mm"`
			}
			if !strings.Contains(svg, want) {
				t.Errorf("page size: want %s", want)
			}
			// QR codes only for entries with a description: one per day here.
			if n := strings.Count(svg, `class="tt-qr"`); n != 1 {
				t.Errorf("%s: %d QR codes, want 1", d.Date, n)
			}
		}
	}
	multi := renderTimetableSVG(e.Title, "x", "y", days[1], ttSVGOpts{})
	for _, want := range []string{"Bourrée-Workshop", "Pause", "Ball", ">Saal<", ">Studio<", ">Großer Saal<", `id="tt-entry-20"`} {
		if !strings.Contains(multi, want) {
			t.Errorf("multi-room SVG lacks %s", want)
		}
	}
	if strings.Contains(multi, "<image") {
		t.Error("banner without ?banner=1")
	}
}

func TestTimetableSVGAndPrintHandlers(t *testing.T) {
	now := time.Now()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/events/1", func(w http.ResponseWriter, r *http.Request) {
		e := ttTestEvent(now)
		e.ImageURL = "/api/v1/images/1"
		json.NewEncoder(w).Encode(e)
	})
	mux.HandleFunc("/api/v1/events/2", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(Event{ID: 2, Title: "No timetable", IsPublished: true, StartTime: now.Format(time.RFC3339)})
	})
	mux.HandleFunc("/api/v1/events/3", func(w http.ResponseWriter, r *http.Request) {
		e := ttTestEvent(now)
		e.IsPublished = false
		json.NewEncoder(w).Encode(e)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := &DansalClient{BaseURL: srv.URL, HTTP: srv.Client()}
	ttTestSite(t)
	cfg := &Config{Domain: "example.org"}
	i18n := loadI18n("")
	svgH := timetableSVGHandler(cfg, client, i18n)
	printH := timetablePrintHandler(cfg, loadTemplates(), client, i18n)
	get := func(h http.HandlerFunc, id, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		req.SetPathValue("id", id)
		rec := httptest.NewRecorder()
		h(rec, req)
		return rec
	}
	tomorrow := now.AddDate(0, 0, 1).Format("2006-01-02")

	rec := get(svgH, "1", "/events/1/timetable.svg?day="+tomorrow+"&orientation=portrait&theme=dark&banner=1")
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "image/svg+xml") {
		t.Fatalf("svg: %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	body := rec.Body.String()
	if !strings.HasPrefix(body, `<?xml`) || !strings.Contains(body, `href="https://example.org/api/v1/images/1?format=jpeg"`) || !strings.Contains(body, "Bourrée-Workshop") {
		t.Errorf("svg body: %.300s", body)
	}
	if rec := get(svgH, "1", "/events/1/timetable.svg"); !strings.Contains(rec.Body.String(), "Gestern") {
		t.Error("default day is not the first")
	}
	for _, c := range []struct{ id, q string }{{"1", "day=1999-01-01"}, {"2", ""}, {"3", ""}} {
		if rec := get(svgH, c.id, "/events/"+c.id+"/timetable.svg?"+c.q); rec.Code != 404 {
			t.Errorf("event %s %s: %d, want 404", c.id, c.q, rec.Code)
		}
	}

	rec = get(printH, "1", "/events/1/timetable/print?orientation=portrait&lang=en")
	if rec.Code != 200 {
		t.Fatalf("print: %d %s", rec.Code, rec.Body.String())
	}
	body = rec.Body.String()
	if n := strings.Count(body, `<div class="tt-page"><svg`); n != 2 {
		t.Errorf("print: %d pages, want 2", n)
	}
	if !strings.Contains(body, "size:A4 portrait") || !strings.Contains(body, "Folk &amp; Fest &lt;2026&gt;") || strings.Contains(body, `style="`) {
		t.Error("print page: size, escaping or inline style")
	}
	if rec := get(printH, "2", "/events/2/timetable/print"); rec.Code != 404 {
		t.Errorf("print without timetable: %d", rec.Code)
	}
}

func TestDisplayTimetableMode(t *testing.T) {
	now := time.Now()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/events/1", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(ttTestEvent(now))
	})
	mux.HandleFunc("/api/v1/events/9", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := &DansalClient{BaseURL: srv.URL, HTTP: srv.Client()}
	ttTestSite(t)
	cfg := &Config{Domain: "example.org", DarkMode: "auto"}
	i18n := loadI18n("")
	page := displayHandler(cfg, loadTemplates(), displayDB{}, client, i18n)
	feed := displayEventsHandler(cfg, displayDB{}, client, i18n)
	run := func(h http.HandlerFunc, q string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h(rec, httptest.NewRequest("GET", "/display?"+q, nil))
		return rec
	}

	rec := run(page, "event=1&mode=timetable&lang=en")
	if rec.Code != 200 {
		t.Fatalf("page: %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{`data-mode="timetable"`, `<h1>Folk &amp; Fest &lt;2026&gt; <span class="d-head-day" id="d-head-day"></span></h1>`, `"days":[`, `Bourrée-Workshop`} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %s", want)
		}
	}
	if strings.Contains(body, "Gestern") || strings.Contains(body, `<p class="d-empty">`) {
		t.Error("past day or empty state on the timetable page")
	}

	rec = run(feed, "event=1&mode=timetable")
	var v ttView
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil || v.Title == "" || len(v.Days) != 1 {
		t.Fatalf("feed: %v %s", err, rec.Body.String())
	}
	if rec := run(page, "event=9&mode=timetable"); rec.Code != 404 {
		t.Errorf("unknown event: %d", rec.Code)
	}
	// mode=timetable without an event falls back to the rotating events.
	if p := parseDisplayParams(map[string][]string{"mode": {"timetable"}}); p.Mode != "rotate" {
		t.Errorf("mode without event: %q", p.Mode)
	}
}

// ttTestSite gives the handlers a site settings cache.
func ttTestSite(t *testing.T) {
	t.Helper()
	db := initDB(":memory:")
	t.Cleanup(func() { db.Close() })
	old := siteCfg
	t.Cleanup(func() { siteCfg = old })
	siteCfg = newSiteSettingsCache(db)
}
