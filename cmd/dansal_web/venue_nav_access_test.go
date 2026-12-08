package main

import (
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// TestNavLinks covers #2033's URL building: every provider gets the
// coordinates, the place name is escaped (&, #, umlauts, spaces), and a
// place without coordinates gives nil.
func TestNavLinks(t *testing.T) {
	if navLinks(nil, nil, "x") != nil {
		t.Fatal("no coordinates: want nil")
	}
	lat, lon := 50.9375, 6.96
	n := navLinks(&lat, &lon, "Café & Bar #2")
	if n == nil {
		t.Fatal("got nil")
	}
	cases := map[string]string{
		"osm":    "https://www.openstreetmap.org/directions?engine=fossgis_osrm_car&to=50.9375%2C6.96",
		"apple":  "https://maps.apple.com/?ll=50.9375%2C6.96&q=Caf%C3%A9+%26+Bar+%232",
		"google": "https://www.google.com/maps/dir/?api=1&destination=50.9375%2C6.96",
		"geo":    "geo:50.9375,6.96?q=50.9375,6.96(Caf%C3%A9%20%26%20Bar%20%232)",
	}
	got := map[string]string{"osm": string(n.OSM), "apple": string(n.Apple), "google": string(n.Google), "geo": string(n.Geo)}
	for k, want := range cases {
		if got[k] != want {
			t.Errorf("%s = %q, want %q", k, got[k], want)
		}
	}
	if g := navLinks(&lat, &lon, " "); g == nil || strings.Contains(string(g.Geo), "(") {
		t.Errorf("blank name: geo = %v, want no label", g)
	}
}

// TestEventPageVenueNavAndAccess renders an event at a room and checks the
// "Navigate with…" choice (#2033: all four providers, no target on geo:), the
// building + room accessibility notes, the new attribute badges and the
// JSON-LD amenityFeature (#2027).
func TestEventPageVenueNavAndAccess(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	siteCfg = newSiteSettingsCache(db)

	tmpls := loadTemplates()
	i18n := loadI18n("")
	cfg := &Config{Domain: "example.test"}
	lat, lon := 50.9375, 6.96
	parent := 3
	loc := &Location{
		ID: 7, Location: "Small hall", ParentID: &parent, ParentName: "Folk house",
		Town: "Köln", Latitude: &lat, Longitude: &lon,
		Attributes:              map[string]bool{"smoke_free": true, "quiet_room": true},
		ParentAccessibilityNote: "Side door, ring the bell",
		AccessibilityNote:       "Gallery only by stairs",
	}
	req := httptest.NewRequest(http.MethodGet, "/events/1", nil)
	rec := httptest.NewRecorder()
	renderTemplate(rec, tmpls.event, tmplData(req, cfg, i18n, "Test", EventData{Event: Event{ID: 1, Title: "Bal", Location: loc}}))
	body, _ := io.ReadAll(rec.Body)
	html := string(body)
	if strings.Contains(html, "template error") {
		t.Fatalf("template execution error: %s", html[max(0, len(html)-300):])
	}
	for _, want := range []string{
		`<details class="nav-choice">`,
		`data-nav="osm"`, `data-nav="apple"`, `data-nav="google"`,
		// html/template percent-encodes the label parentheses; map apps decode them.
		`href="geo:50.9375,6.96?q=50.9375,6.96%28Small%20hall%29" rel="nofollow" data-nav="geo"`,
		`<div class="access-notes">`,
		`Side door, ring the bell`,
		`Gallery only by stairs`,
		`🚭`, `🤫`,
		`"amenityFeature": [`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("event page missing %s", want)
		}
	}
	if regexp.MustCompile(`<a [^>]*href="geo:[^"]*"[^>]*target=`).MatchString(html) {
		t.Error("geo: link must not carry a target attribute")
	}
	if strings.Index(html, "Side door, ring the bell") > strings.Index(html, "Gallery only by stairs") {
		t.Error("the building note must come before the room note")
	}
	if strings.Contains(html, `class="map-link map-link-nav"`) {
		t.Error("the old single navigate link is still rendered")
	}
}
