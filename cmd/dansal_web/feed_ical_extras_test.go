package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestICalExtras(t *testing.T) {
	setTagVocab([]Tag{{Slug: "bal-folk", Emoji: "💃", Color: "#c0392b"}, {Slug: "open-air", Color: "#00ff00"}})
	t.Cleanup(func() { tagVocab.Store(nil) })
	lat, lon := 53.08, 8.80
	org := 3
	events := []Event{
		{ID: 1, Title: "Full", StartTime: "2030-06-01T20:00:00Z", EndTime: "2030-06-01T23:00:00Z",
			ImageURL: "/api/v1/images/1", Tags: []string{"open-air", "bal-folk"}, OrganizationID: &org,
			// A room: the API already inherited the parent's coordinates.
			Location: &Location{Location: "Saal 2", ParentID: new(int), Latitude: &lat, Longitude: &lon}},
		{ID: 2, Title: "Bare", StartTime: "2030-06-02T20:00:00Z", Tags: []string{"open-air"}},
		{ID: 3, Title: "Remote", StartTime: "2030-06-03T20:00:00Z", RemoteImageURL: "https://cdn.example/" + strings.Repeat("x", 120) + ".png"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/organizations"):
			json.NewEncoder(w).Encode([]Organization{{ID: 3, Name: "Folk e.V.", ActorName: "folk", ContactEmail: "secret@folk.example"}})
		case r.URL.Path == "/api/v1/info":
			w.Write([]byte(`{"timezone":"Europe/Berlin"}`))
		default:
			json.NewEncoder(w).Encode(events)
		}
	}))
	t.Cleanup(srv.Close)
	client := &DansalClient{BaseURL: srv.URL, HTTP: srv.Client()}
	cfg := &Config{Domain: "example.test", SiteName: "dansal"}

	rec := httptest.NewRecorder()
	feedMainHandler(cfg, nil, client, loadI18n(""))(rec, feedICalRequest())
	body := rec.Body.String()
	unfolded := strings.ReplaceAll(strings.ReplaceAll(body, "\r\n ", ""), "\n ", "")

	full := feedVEventBlock(t, unfolded, 1)
	for _, want := range []string{
		"IMAGE;DISPLAY=BADGE,FULLSIZE;FMTTYPE=image/jpeg;VALUE=URI:https://example.test/api/v1/images/1?format=jpeg",
		"GEO:53.08;8.8", "COLOR:firebrick", "ORGANIZER;CN=Folk e.V.:https://example.test/org/folk",
	} {
		if !strings.Contains(full, want) {
			t.Errorf("event 1 lacks %q:\n%s", want, full)
		}
	}
	if strings.Contains(body, "secret@") {
		t.Error("org contact email leaked")
	}
	bare := feedVEventBlock(t, unfolded, 2)
	for _, no := range []string{"GEO", "COLOR", "ORGANIZER"} {
		if strings.Contains(bare, no) {
			t.Errorf("event 2 has %s:\n%s", no, bare)
		}
	}
	if !strings.Contains(bare, "IMAGE;DISPLAY=BADGE,FULLSIZE;FMTTYPE=image/jpeg;VALUE=URI:https://example.test/api/v1/event-banner/2?format=jpeg") {
		t.Errorf("event 2 lacks the banner image:\n%s", bare)
	}
	if !strings.Contains(feedVEventBlock(t, unfolded, 3), "FMTTYPE=image/png;VALUE=URI:https://cdn.example/") {
		t.Error("remote image missing")
	}
	// Folded at 75 octets.
	for _, line := range strings.Split(body, "\n") {
		if line = strings.TrimSuffix(line, "\r"); len(line) > 75 {
			t.Errorf("unfolded line (%d octets): %s", len(line), line)
		}
	}
	for _, want := range []string{"NAME:dansal", "X-WR-CALNAME:dansal", "X-WR-CALDESC:Upcoming events: dansal", "X-WR-TIMEZONE:Europe/Berlin"} {
		if !strings.Contains(unfolded, want) {
			t.Errorf("calendar lacks %q", want)
		}
	}
	// A scoped feed.
	r := httptest.NewRequest(http.MethodGet, "/feed/x.ics?lang=en", nil)
	r.SetPathValue("format", "ics")
	rec = httptest.NewRecorder()
	serveEventFeed(rec, r, cfg, nil, "t", "#bal-folk", events[:1], loadI18n(""))
	if !strings.Contains(rec.Body.String(), "X-WR-CALNAME:dansal – #bal-folk") {
		t.Errorf("scoped name missing:\n%s", rec.Body.String())
	}
	// Federated events: no banner, no organizer of ours.
	fe := federatedEventAsEvent(FederatedEvent{ID: 1, Name: "Fed", StartTime: "2030-06-01T20:00:00Z"})
	if u, _ := icalImage("example.test", fe); u != "" {
		t.Errorf("federated event got %s", u)
	}
}

func TestNearestCSSColor(t *testing.T) {
	for in, want := range map[string]string{"#c0392b": "firebrick", "#f00": "red", "#2E86C1": "steelblue", "#7d7d00": "olive", "nope": "", "#123": ""} {
		if got := nearestCSSColor(in); got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
}

func TestCalendarLinks(t *testing.T) {
	page := "https://example.test/events/5"
	summer := Event{ID: 5, Title: "Bal & Fest #1 – Grüße", StartTime: "2030-07-01T20:00:00+02:00", EndTime: "2030-07-01T23:30:00+02:00",
		Description: "Line one\nline **two**", Location: &Location{Location: "Halle", Address: "Weg 1", Zipcode: "28195", Town: "Bremen"}}
	q := func(raw string) url.Values {
		t.Helper()
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return u.Query()
	}
	g := q(googleCalendarURL(summer, page))
	if g.Get("dates") != "20300701T180000Z/20300701T213000Z" || g.Get("text") != summer.Title || g.Get("action") != "TEMPLATE" {
		t.Errorf("google summer: %v", g)
	}
	if g.Get("location") != "Halle, Weg 1, 28195 Bremen" || !strings.HasSuffix(g.Get("details"), "\n\n"+page) || strings.Contains(g.Get("details"), "**") {
		t.Errorf("google details/location: %q %q", g.Get("location"), g.Get("details"))
	}
	winter := summer
	winter.StartTime, winter.EndTime = "2030-01-10T20:00:00+01:00", ""
	if g := q(googleCalendarURL(winter, page)); g.Get("dates") != "20300110T190000Z/20300110T220000Z" {
		t.Errorf("google winter, default duration: %s", g.Get("dates"))
	}
	o := q(outlookCalendarURL(winter, page))
	if o.Get("startdt") != "2030-01-10T19:00:00Z" || o.Get("enddt") != "2030-01-10T22:00:00Z" || o.Get("subject") != summer.Title {
		t.Errorf("outlook: %v", o)
	}
	multi := summer
	multi.EndTime = "2030-07-03T02:00:00+02:00"
	if g := q(googleCalendarURL(multi, page)); g.Get("dates") != "20300701/20300704" {
		t.Errorf("multi-day: %s", g.Get("dates"))
	}
	if o := q(outlookCalendarURL(multi, page)); o.Get("allday") != "true" || o.Get("startdt") != "2030-07-01" {
		t.Errorf("outlook multi-day: %v", o)
	}
	long := summer
	long.Description = strings.Repeat("word ", 300)
	if d := q(googleCalendarURL(long, page)).Get("details"); len([]rune(d)) > calendarLinkDescMax+len(page)+5 || !strings.HasSuffix(d, page) {
		t.Errorf("long description: %d runes", len([]rune(d)))
	}
	if !strings.Contains(googleCalendarURL(summer, page), "%26") {
		t.Error("& not escaped")
	}
	cancelled := summer
	cancelled.IsCancelled = true
	if googleCalendarURL(cancelled, page) != "" || outlookCalendarURL(cancelled, page) != "" {
		t.Error("links for a cancelled event")
	}

	body := renderEventPageForTest(t, summer, EventData{})
	if !strings.Contains(body, `href="https://calendar.google.com/calendar/render?`) || !strings.Contains(body, `href="https://outlook.live.com/calendar/0/action/compose?`) ||
		!strings.Contains(body, `target="_blank" rel="nofollow noopener noreferrer">Add to Google Calendar`) {
		t.Error("event page lacks the links")
	}
	if body := renderEventPageForTest(t, cancelled, EventData{}); strings.Contains(body, "calendar.google.com") || !strings.Contains(body, ".ics") {
		t.Error("cancelled event page: links shown or .ics missing")
	}
}
