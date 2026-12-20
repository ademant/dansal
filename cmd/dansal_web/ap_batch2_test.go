package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func actorsTestDB(t *testing.T, rows ...string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE actors (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		org_id INTEGER UNIQUE NOT NULL,
		org_slug TEXT UNIQUE NOT NULL,
		public_key_pem TEXT NOT NULL,
		private_key_pem TEXT NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	)`); err != nil {
		t.Fatal(err)
	}
	for i, slug := range rows {
		if _, err := db.Exec(`INSERT INTO actors (org_id, org_slug, public_key_pem, private_key_pem) VALUES (?, ?, 'pub', 'priv')`, i, slug); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

// #2252: Accept is parsed as media ranges with q values, case-insensitively.
func TestIsAPRequestQualities(t *testing.T) {
	cases := []struct {
		accept string
		want   bool
	}{
		{"application/activity+json", true},
		{"Application/Activity+Json", true},
		{`application/LD+JSON; profile="https://www.w3.org/ns/activitystreams"`, true},
		{"application/activity+json;q=0, text/html;q=1", false},
		{"application/activity+json; Q=0", false},
		{"text/html;q=0.9, application/activity+json", true},
		{"text/html, application/activity+json;q=0.5", false},
		{"application/activity+json, */*;q=0.1", true},
		{"text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8", false},
		{"*/*", false},
		{"", false},
		{"application/activity+json;q=abc", false},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, "/org/x", nil)
		if tc.accept != "" {
			req.Header.Set("Accept", tc.accept)
		}
		if got := isAPRequest(req); got != tc.want {
			t.Errorf("Accept %q: isAPRequest = %v, want %v", tc.accept, got, tc.want)
		}
	}
}

// #2253, #2254: the localpart and domain match case-insensitively, the
// answer names the canonical slug; the relay's profile page is the site.
func TestWebfingerCaseAndRelayProfile(t *testing.T) {
	db := actorsTestDB(t, "relay", "Folksaar")
	cfg := &Config{Domain: "example.com", RelayActorName: "relay", WebfingerAliases: map[string]string{"admin": "relay"}}
	h := webfingerHandler(cfg, db, nil)
	for resource, want := range map[string]string{
		"acct:Relay@Example.COM":           "acct:relay@example.com",
		"acct:folksaar@example.com":        "acct:Folksaar@example.com",
		"acct:ADMIN@example.com":           "acct:relay@example.com",
		"https://EXAMPLE.com/org/FOLKSAAR": "acct:Folksaar@example.com",
	} {
		rec := httptest.NewRecorder()
		h(rec, httptest.NewRequest(http.MethodGet, "/.well-known/webfinger?resource="+resource, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("%s: status %d %s", resource, rec.Code, rec.Body)
			continue
		}
		var wf WebFinger
		json.Unmarshal(rec.Body.Bytes(), &wf)
		if wf.Subject != want {
			t.Errorf("%s: subject %q, want %q", resource, wf.Subject, want)
		}
		for _, l := range wf.Links {
			if l.Rel != "http://webfinger.net/rel/profile-page" {
				continue
			}
			wantProfile := "https://example.com/org/Folksaar"
			if want == "acct:relay@example.com" {
				wantProfile = "https://example.com/"
			}
			if l.Href != wantProfile {
				t.Errorf("%s: profile-page %q, want %q", resource, l.Href, wantProfile)
			}
		}
	}
}

// #2253: /org/folksaar redirects to the canonical /org/Folksaar.
func TestOrgPathCaseRedirect(t *testing.T) {
	db := actorsTestDB(t, "relay", "Folksaar")
	cfg := &Config{Domain: "example.com", RelayActorName: "relay"}
	h := actorOrFrontendHandler(cfg, nil, db, nil, nil)
	for _, accept := range []string{"text/html", "application/activity+json"} {
		req := httptest.NewRequest(http.MethodGet, "/org/folksaar?lang=de", nil)
		req.SetPathValue("name", "folksaar")
		req.Header.Set("Accept", accept)
		rec := httptest.NewRecorder()
		h(rec, req)
		if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != "/org/Folksaar?lang=de" {
			t.Errorf("%s: %d Location=%q", accept, rec.Code, rec.Header().Get("Location"))
		}
	}
}

// #2247: the feed formats are listed as outbound services.
func TestNodeInfoOutboundFeeds(t *testing.T) {
	svc := nodeInfoJSON(t, "2.1", &Config{Domain: "example.test"}, DansalInfo{})["services"].(map[string]any)
	out, _ := json.Marshal(svc["outbound"])
	if string(out) != `["atom1.0","rss2.0"]` {
		t.Errorf("outbound = %s", out)
	}
	if in, _ := json.Marshal(svc["inbound"]); string(in) != `[]` {
		t.Errorf("inbound = %s", in)
	}
}

// #2256: public venue label = short name (room — building), town once.
func TestLocationPublicLabel(t *testing.T) {
	parent := 1
	cases := []struct {
		l    Location
		want string
	}{
		{Location{Location: "Burg Hohnstein, 1, Markt, Hohnstein, Sachsen, 01848, Deutschland", ShortName: "Burg Hohnstein", Town: "Hohnstein"}, "Burg Hohnstein"},
		{Location{Location: "Kulturhaus", Town: "Köln"}, "Kulturhaus, Köln"},
		{Location{Location: "Raum 316", Town: "Köln", ParentID: &parent, ParentName: "Bürgerzentrum Ehrenfeld", ParentShortName: "BüZe"}, "Raum 316 — BüZe, Köln"},
		{Location{Town: "Köln"}, "Köln"},
	}
	for _, tc := range cases {
		if got := tc.l.PublicLabel(); got != tc.want {
			t.Errorf("PublicLabel(%+v) = %q, want %q", tc.l, got, tc.want)
		}
	}
}

// #2256, #2265, #2257: the Note shows the short venue label and carries the
// venue as a Place with the full address; Note and Event declare a language.
func TestNotePlaceAndLanguage(t *testing.T) {
	lang := "de"
	apNoteLang.Store(&lang)
	t.Cleanup(func() { apNoteLang.Store(nil) })
	lat, lon := 50.9, 7.0
	cfg := testCfg()
	e := Event{ID: 21, Title: "Bal", StartTime: "2027-03-01T20:00:00Z", Location: &Location{
		Location: "Burg Hohnstein, 1, Markt, Sachsenbergsiedlung, Hohnstein, Deutschland", ShortName: "Burg Hohnstein",
		Address: "Markt 1", Zipcode: "01848", Town: "Hohnstein", Country: "Deutschland", Latitude: &lat, Longitude: &lon,
	}}
	note := buildNoteFromEvent(cfg, "org", e)
	if !strings.Contains(note.Content, "📍 Burg Hohnstein</p>") {
		t.Errorf("Note venue line: %s", note.Content)
	}
	if note.Location == nil || note.Location.Name != "Burg Hohnstein" || note.Location.Address == nil ||
		note.Location.Address.StreetAddress != "Markt 1" || note.Location.Latitude == nil {
		t.Errorf("Note location = %+v", note.Location)
	}
	if note.ContentMap["de"] != note.Content {
		t.Errorf("Note contentMap = %v", note.ContentMap)
	}
	ev := buildAPEvent(cfg, "org", e)
	if p, ok := ev.Location.(*APPlace); !ok || p.Name != "Burg Hohnstein" {
		t.Errorf("Event location = %+v", ev.Location)
	}
	if ev.NameMap["de"] != "Bal" || ev.ContentMap["de"] != ev.Content {
		t.Errorf("Event nameMap=%v contentMap=%v", ev.NameMap, ev.ContentMap)
	}

	e.AttendanceMode = "online"
	if n := buildNoteFromEvent(cfg, "org", e); n.Location != nil {
		t.Errorf("online event Note has a location: %+v", n.Location)
	}
}

// #2258: links become profile fields, the description an HTML summary.
func TestOrgActorProfileFields(t *testing.T) {
	cfg := &Config{Domain: "example.test"}
	org := Organization{ID: 1, Name: "Folk", Description: "Line one\r\n\r\n**Bold** line", Website: "www.folk.example",
		Mastodon: "@folk@social.example", Instagram: "folk_ig", CreatedAt: "2024-05-01T10:00:00Z"}
	a := actorFromOrg(cfg, org, &ActorRecord{OrgSlug: "folk"})
	if !strings.HasPrefix(a.Summary, "<p>Line one</p>") || !strings.Contains(a.Summary, "<strong>Bold</strong>") {
		t.Errorf("summary = %q", a.Summary)
	}
	if len(a.Attachment) != 3 {
		t.Fatalf("attachment = %+v", a.Attachment)
	}
	for i, wantHref := range []string{"https://www.folk.example", "https://social.example/@folk", "https://instagram.com/folk_ig"} {
		f := a.Attachment[i]
		if f.Type != "PropertyValue" || !strings.Contains(f.Value, `href="`+wantHref) || !strings.Contains(f.Value, `rel="me`) {
			t.Errorf("field %d = %+v", i, f)
		}
	}
	if a.Published != "2024-05-01T10:00:00Z" {
		t.Errorf("published = %q", a.Published)
	}
	// A value that is no usable address is left out.
	a = actorFromOrg(cfg, Organization{ID: 2, Name: "X", Website: "not a url"}, &ActorRecord{OrgSlug: "x"})
	if len(a.Attachment) != 0 {
		t.Errorf("bad website listed: %+v", a.Attachment)
	}
}
