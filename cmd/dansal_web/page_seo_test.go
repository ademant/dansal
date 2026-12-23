package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func seoEvent(id int, title, town string, start time.Time) Event {
	return Event{ID: id, Title: title, StartTime: start.Format(time.RFC3339), Location: &Location{Location: "Saal", Town: town}}
}

// checkDescription: within the length bounds, no zero count (#2230, #2294).
func checkDescription(t *testing.T, name, d string) {
	t.Helper()
	n := utf8.RuneCountInString(d)
	if n < metaDescMinLen || n > metaDescMaxLen {
		t.Errorf("%s: %d runes, want %d–%d: %q", name, n, metaDescMinLen, metaDescMaxLen, d)
	}
	if regexp.MustCompile(`(^|\D)0 `).MatchString(d) {
		t.Errorf("%s: zero count in %q", name, d)
	}
}

func TestTagAgendaSearchDescriptions(t *testing.T) {
	strs := loadI18n("").Strings("de")
	day := func(d int) time.Time { return time.Date(2027, 1, d, 20, 0, 0, 0, time.UTC) }
	events := []Event{
		seoEvent(1, "Ball A", "Köln", day(8)),
		seoEvent(2, "Ball B", "Bonn", day(9)),
		seoEvent(3, "Ball C", "Köln", day(9)),
		seoEvent(4, "Ball D", "Köln", day(15)),
		seoEvent(5, "Ball E", "Aachen", day(22)),
	}

	got := tagMetaDescription(strs, "de", "de", "Festival", events, 35)
	want := "Festival: 35 kommende Termine, nächste am 08.01.2027, 09.01.2027 und 15.01.2027 in Köln, Bonn und Aachen"
	if !strings.HasPrefix(got, want) {
		t.Errorf("tag:\n got %q\nwant prefix %q", got, want)
	}
	checkDescription(t, "tag", got)
	checkDescription(t, "tag one", tagMetaDescription(strs, "de", "de", "Festival", events[:1], 1))
	if got := tagMetaDescription(strs, "de", "de", "Festival", events[:1], 1); !strings.Contains(got, "1 kommender Termin,") {
		t.Errorf("singular: %q", got)
	}
	none := tagMetaDescription(strs, "de", "de", "Festival", nil, 0)
	if !strings.HasPrefix(none, "Festival: derzeit keine kommenden Termine") {
		t.Errorf("no events: %q", none)
	}
	checkDescription(t, "tag none", none)
	// A cancelled event is not advertised by date or town.
	c := seoEvent(9, "Abgesagt", "Trier", day(7))
	c.IsCancelled = true
	if got := tagMetaDescription(strs, "de", "de", "Festival", append([]Event{c}, events...), 6); strings.Contains(got, "07.01.") || strings.Contains(got, "Trier") {
		t.Errorf("cancelled advertised: %q", got)
	}

	if got := tagPageTitle(strs, "Festival", 35); got != "Festival: 35 Termine" {
		t.Errorf("title = %q", got)
	}
	if got := tagPageTitle(strs, "Festival", 1); got != "Festival: 1 Termin" {
		t.Errorf("title one = %q", got)
	}
	if got := tagPageTitle(strs, "Festival", 0); got != "Festival" {
		t.Errorf("title none = %q", got)
	}

	ag := agendaMetaDescription(strs, events)
	if !strings.HasPrefix(ag, "Diese Woche: 5 Termine in Köln, Bonn und Aachen") {
		t.Errorf("agenda: %q", ag)
	}
	checkDescription(t, "agenda", ag)
	checkDescription(t, "agenda empty", agendaMetaDescription(strs, nil))
	checkDescription(t, "search", searchMetaDescription(strs))

	// Every language stays within the bounds.
	for _, lang := range []string{"br", "ca", "cs", "de", "en", "es", "fr", "it", "nl", "pl", "pt", "uk"} {
		s := loadI18n("").Strings(lang)
		checkDescription(t, lang+" tag", tagMetaDescription(s, lang, "", "Festival", events, 35))
		checkDescription(t, lang+" tag none", tagMetaDescription(s, lang, "", "Festival", nil, 0))
		checkDescription(t, lang+" agenda", agendaMetaDescription(s, events))
		checkDescription(t, lang+" agenda empty", agendaMetaDescription(s, nil))
		checkDescription(t, lang+" search", searchMetaDescription(s))
	}
}

func TestAgendaWindowEvents(t *testing.T) {
	now := time.Date(2027, 1, 4, 15, 0, 0, 0, time.UTC)
	c := seoEvent(3, "c", "X", now.Add(time.Hour))
	c.IsCancelled = true
	got := agendaWindowEvents([]Event{
		seoEvent(1, "later", "X", now.AddDate(0, 0, 3)),
		seoEvent(2, "earlier today", "X", now.Add(-5*time.Hour)),
		c,
		seoEvent(4, "too late", "X", now.AddDate(0, 0, 7)),
		seoEvent(5, "yesterday", "X", now.AddDate(0, 0, -1)),
	}, now)
	var ids []int
	for _, e := range got {
		ids = append(ids, e.ID)
	}
	if fmt.Sprint(ids) != "[2 1]" {
		t.Errorf("window = %v, want [2 1]", ids)
	}
}

// ldItemList returns the url list of the page's ItemList JSON-LD, and
// fails when any JSON-LD block does not parse.
func ldItemList(t *testing.T, body string) []string {
	t.Helper()
	var urls []string
	for _, m := range regexp.MustCompile(`(?s)<script type="application/ld\+json">(.*?)</script>`).FindAllStringSubmatch(body, -1) {
		var doc map[string]any
		if err := json.Unmarshal([]byte(m[1]), &doc); err != nil {
			t.Fatalf("JSON-LD does not parse: %v\n%s", err, m[1])
		}
		if doc["@type"] != "ItemList" {
			continue
		}
		for _, el := range doc["itemListElement"].([]any) {
			urls = append(urls, el.(map[string]any)["url"].(string))
		}
	}
	return urls
}

// City and tag pages list their upcoming events as a schema.org ItemList
// (#2293), capped and in page order; none without events.
func TestCityAndTagEventItemList(t *testing.T) {
	setupSiteCfg(t)
	tmpls, i18n := loadTemplates(), loadI18n("")
	cfg := &Config{Domain: "example.test"}
	var events []Event
	for i := 1; i <= 25; i++ {
		events = append(events, seoEvent(i, fmt.Sprintf("Ball %d", i), "Köln", time.Date(2027, 1, i, 20, 0, 0, 0, time.UTC)))
	}
	if js := eventItemListJSON(cfg.Domain, nil); js != "" {
		t.Errorf("empty list rendered %q", js)
	}
	render := func(path string, data any, tpl func() string) string {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		td := tmplData(req, cfg, i18n, "T", data)
		switch tpl() {
		case "city":
			renderTemplate(rec, tmpls.city, td)
		default:
			renderTemplate(rec, tmpls.tag, td)
		}
		return rec.Body.String()
	}
	city := func(evs []Event) string {
		return render("/city/koeln", CityData{City: City{Town: "Köln", Slug: "koeln"}, Events: evs, EventListJSON: eventItemListJSON(cfg.Domain, evs)}, func() string { return "city" })
	}
	tag := func(evs []Event) string {
		return render("/tags/festival", TagPageData{Tag: Tag{Slug: "festival", Name: "Festival"}, Events: evs, EventListJSON: eventItemListJSON(cfg.Domain, evs)}, func() string { return "tag" })
	}
	for name, page := range map[string]func([]Event) string{"city": city, "tag": tag} {
		urls := ldItemList(t, page(events))
		if len(urls) != eventItemListMax || urls[0] != "https://example.test/events/1" || urls[19] != "https://example.test/events/20" {
			t.Errorf("%s: ItemList urls = %v", name, urls)
		}
		if urls := ldItemList(t, page(nil)); len(urls) != 0 {
			t.Errorf("%s without events: ItemList %v", name, urls)
		}
	}
}
