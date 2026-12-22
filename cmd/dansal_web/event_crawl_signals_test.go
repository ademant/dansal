package main

import (
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// renderEventPageForTest renders event.html for ev with data, the same way
// eventFrontendHandler does.
func renderEventPageForTest(t *testing.T, ev Event, data EventData) string {
	t.Helper()
	return renderEventPageWithConfig(t, &Config{Domain: "example.test"}, ev, data)
}

// renderEventPageWithConfig is renderEventPageForTest with a given config.
func renderEventPageWithConfig(t *testing.T, cfg *Config, ev Event, data EventData) string {
	t.Helper()
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	siteCfg = newSiteSettingsCache(db)

	req := httptest.NewRequest(http.MethodGet, "/events/1", nil)
	req.AddCookie(&http.Cookie{Name: "dsw_lang", Value: "en"})
	data.Event = ev
	td := tmplData(req, cfg, loadI18n(""), ev.Title, data)
	rec := httptest.NewRecorder()
	renderTemplate(rec, loadTemplates().event, td)
	body, _ := io.ReadAll(rec.Body)
	if rec.Code != http.StatusOK || strings.Contains(string(body), "template error") {
		t.Fatalf("render failed: status=%d tail=%s", rec.Code, body[max(0, len(body)-500):])
	}
	return string(body)
}

var (
	anchorRe     = regexp.MustCompile(`<a\s[^>]*>`)
	eventICSHref = regexp.MustCompile(`href="/events/[^"]*\.ics`)
)

// TestEventICSLinksAreNofollow (#1935): robots.txt disallows /events/*.ics,
// so every link into it carries rel="nofollow" — otherwise each crawled
// event page hands Google one more blocked URL.
func TestEventICSLinksAreNofollow(t *testing.T) {
	body := renderEventPageForTest(t, Event{ID: 7, Title: "Ball", StartTime: "2099-07-01T20:00:00+02:00"}, EventData{})
	found := 0
	for _, a := range anchorRe.FindAllString(body, -1) {
		if eventICSHref.MatchString(a) {
			found++
			if !strings.Contains(a, `rel="nofollow"`) {
				t.Errorf("per-event .ics anchor without rel=nofollow: %s", a)
			}
		}
	}
	if found == 0 {
		t.Fatal("no /events/*.ics anchor rendered; test no longer covers the add-to-calendar link")
	}

	// The timetable export anchor only renders with a timetable and gets its
	// .ics href from JS, so check the template source.
	for _, f := range []string{"templates/v1/partials_event.html", "templates/embed/embed_timetable.html"} {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		a := regexp.MustCompile(`<a id="tt-export-link"[^>]*>`).FindString(string(src))
		if a == "" || !strings.Contains(a, `rel="nofollow"`) {
			t.Errorf("%s: timetable export anchor lacks rel=nofollow: %q", f, a)
		}
	}
}

// TestStaleEventPageNoindex (#1934): an event older than staleEventMonths
// carries noindex,follow; a recent one does not.
func TestStaleEventPageNoindex(t *testing.T) {
	const meta = `<meta name="robots" content="noindex, follow">`
	old := time.Now().AddDate(0, -staleEventMonths-1, 0).Format(time.RFC3339)
	ev := Event{ID: 1, Title: "Old Ball", StartTime: old}
	if body := renderEventPageForTest(t, ev, EventData{NoIndex: eventIsStale(ev, time.Now())}); !strings.Contains(body, meta) {
		t.Error("stale event page lacks the noindex meta tag")
	}
	recent := Event{ID: 2, Title: "Recent Ball", StartTime: time.Now().AddDate(0, -1, 0).Format(time.RFC3339)}
	if body := renderEventPageForTest(t, recent, EventData{NoIndex: eventIsStale(recent, time.Now())}); strings.Contains(body, "noindex") {
		t.Error("recent event page must stay indexable")
	}
}
