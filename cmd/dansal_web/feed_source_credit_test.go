package main

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestFeedsCarrySourceCredit (#2151): every export format names an imported
// event's source and links the page to check it on; manual events get none.
func TestFeedsCarrySourceCredit(t *testing.T) {
	i18n := loadI18n("")
	setAPNoteStrings(i18n)
	cfg := &Config{Domain: "example.test"}
	imported := Event{ID: 1, Title: "Bal", StartTime: "2027-03-13T20:00:00+01:00", EndTime: "2027-03-13T23:00:00+01:00",
		CreatedAt: "2026-12-01T10:00:00Z", FetchSourceID: 7, SourceAttribution: "Folk & Co",
		SourceURL: "https://club.example/bal"}
	manual := Event{ID: 2, Title: "Manual", StartTime: "2027-03-14T20:00:00+01:00", CreatedAt: "2026-12-01T10:00:00Z"}
	events := []Event{imported, manual}

	body := func(f func(*httptest.ResponseRecorder)) string {
		rec := httptest.NewRecorder()
		f(rec)
		return rec.Body.String()
	}

	ics := body(func(w *httptest.ResponseRecorder) {
		serveICalFeed(w, cfg, icalBuilder{domain: cfg.Domain, strs: i18n.Strings("en")}, "all", "", events)
	})
	if !strings.Contains(strings.ReplaceAll(ics, "\r\n ", ""), `Source: Folk & Co – https://club.example/bal`) {
		t.Errorf("ICS DESCRIPTION lacks the credit:\n%s", ics)
	}

	rss := body(func(w *httptest.ResponseRecorder) {
		serveRSSFeed(w, cfg, "t", "https://example.test/feed", "Source", events)
	})
	if !strings.Contains(rss, `<source url="https://club.example/bal">Folk &amp; Co</source>`) {
		t.Errorf("RSS lacks <source>:\n%s", rss)
	}
	if strings.Count(rss, "<source ") != 1 {
		t.Error("RSS: the manual event must not get a <source>")
	}

	atom := body(func(w *httptest.ResponseRecorder) {
		serveAtomFeed(w, cfg, "t", "https://example.test/feed", "https://example.test/", "Source", events)
	})
	if !strings.Contains(atom, "Source: Folk &amp; Co – https://club.example/bal") {
		t.Errorf("Atom summary lacks the credit:\n%s", atom)
	}

	jf := body(func(w *httptest.ResponseRecorder) {
		serveJSONFeedSpec(w, cfg, "t", "https://example.test/feed", "https://example.test/", "Source", events)
	})
	var doc struct {
		Items []struct {
			ExternalURL string `json:"external_url"`
			ContentHTML string `json:"content_html"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(jf), &doc); err != nil || len(doc.Items) != 2 {
		t.Fatalf("JSON Feed: %v\n%s", err, jf)
	}
	if doc.Items[0].ExternalURL != "https://club.example/bal" || !strings.Contains(doc.Items[0].ContentHTML, "Folk &amp; Co") {
		t.Errorf("JSON Feed item 0 = %+v", doc.Items[0])
	}
	if doc.Items[1].ExternalURL != "" || strings.Contains(doc.Items[1].ContentHTML, "Source") {
		t.Errorf("JSON Feed manual item got a credit: %+v", doc.Items[1])
	}

	note := buildNoteContent(cfg, imported)
	if !strings.Contains(note, `href="https://club.example/bal"`) || !strings.Contains(note, "Folk &amp; Co") {
		t.Errorf("Note lacks the credit: %s", note)
	}
	if strings.Contains(buildNoteContent(cfg, manual), "ℹ️") {
		t.Error("Note of a manual event got a credit")
	}
	ev := buildAPEvent(cfg, "org", imported)
	if !strings.Contains(ev.Content, "Folk &amp; Co") {
		t.Errorf("Event content lacks the credit: %s", ev.Content)
	}
	b, _ := json.Marshal(ev.Attachment)
	if !strings.Contains(string(b), `"rel":"via"`) {
		t.Errorf("Event lacks the rel=via link: %s", b)
	}
}
