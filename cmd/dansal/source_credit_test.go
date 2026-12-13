package main

import "testing"

// TestApplySourceCredit covers the #2151 fallback rule every output uses.
func TestApplySourceCredit(t *testing.T) {
	raw := func(srcURL, orgName, orgSite, fetched string) string {
		return srcURL + "\x1f" + orgName + "\x1f" + orgSite + "\x1f" + fetched
	}
	cases := []struct {
		name               string
		e                  Event
		raw                string
		wantName, wantLink string
	}{
		{"attribution wins", Event{FetchSourceID: 1, SourceAttribution: "Verein XY", URL: "https://club.example/e/1"},
			raw("https://club.example/feed.ics", "Org", "https://org.example", "0"), "Verein XY", "https://club.example/e/1"},
		{"source org name, org site", Event{FetchSourceID: 1},
			raw("https://calendar.google.com/calendar/ical/x/basic.ics", "Balfolk Hannover", "https://hannover.example", "0"), "Balfolk Hannover", "https://hannover.example"},
		{"host, site root", Event{FetchSourceID: 1},
			raw("https://www.boarisch-tanzen.de/Veranstaltungen/?ical=1", "", "", "0"), "boarisch-tanzen.de", "https://www.boarisch-tanzen.de/"},
		{"terms url before org site", Event{FetchSourceID: 1, SourceTermsURL: "https://club.example/terms"},
			raw("https://club.example/feed.ics", "Org", "https://org.example", "0"), "Org", "https://club.example/terms"},
		{"calendar host: no root link, host as last resort", Event{FetchSourceID: 1},
			raw("https://calendar.google.com/calendar/ical/x/basic.ics", "", "", "0"), "calendar.google.com", ""},
		{"not imported", Event{}, "", "", ""},
	}
	for _, c := range cases {
		e := c.e
		applySourceCredit(&e, c.raw)
		if e.SourceAttribution != c.wantName || e.SourceURL != c.wantLink {
			t.Errorf("%s: got (%q, %q), want (%q, %q)", c.name, e.SourceAttribution, e.SourceURL, c.wantName, c.wantLink)
		}
	}

	e := Event{FetchSourceID: 1}
	applySourceCredit(&e, raw("https://club.example/f.ics", "", "", "1797174002"))
	if e.SourceSyncedAt == "" {
		t.Error("SourceSyncedAt not set from last_fetched_at")
	}
}

// TestDefaultSourceAttribution: org name first, else host without www, none
// for calendar hosts.
func TestDefaultSourceAttribution(t *testing.T) {
	for _, c := range []struct{ url, org, want string }{
		{"https://www.example.org/feed", "", "example.org"},
		{"https://www.example.org/feed", "Club", "Club"},
		{"https://calendar.google.com/x.ics", "", ""},
		{"not a url", "", ""},
	} {
		if got := defaultSourceAttribution(c.url, c.org); got != c.want {
			t.Errorf("defaultSourceAttribution(%q, %q) = %q, want %q", c.url, c.org, got, c.want)
		}
	}
}
