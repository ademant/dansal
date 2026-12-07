package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// #2003: for an event without a location, the worklist shows the city-level
// JSON-LD fallback (or none) and a description "Ort:" hint, matched against
// existing locations by name or alias.
func TestNoVenueInfo(t *testing.T) {
	berlin, roaming := 1, 2
	locID := 7
	orgs := []Organization{{ID: berlin, Name: "Folkstanz", HomeTown: "Berlin"}, {ID: roaming, Name: "Bordun"}}
	locs := []Location{
		{ID: 7, Location: "Wasserturm Kreuzberg", Town: "Berlin", Aliases: []string{"Wasserturm"}},
		{ID: 8, Location: "Rathaus", Town: "Potsdam"},
	}
	events := []Event{
		{ID: 1, Title: "Skandia-Tanz", OrganizationID: &berlin, Description: "Musik: Duo, Ort: Wasserturm, 10 €"},
		{ID: 2, Title: "Tanz in Potsdam", OrganizationID: &berlin},                      // title guard: no fallback
		{ID: 3, Title: "Bal", OrganizationID: &roaming, Description: "Ort: Neue Halle"}, // no home town, unknown hint
		{ID: 4, Title: "Bal", OrganizationID: &berlin, LocationID: &locID, Location: &locs[0]},
	}
	got := noVenueInfo(events, orgs, locs)
	if _, ok := got[4]; ok {
		t.Error("an event with a location is not on the worklist")
	}
	if i := got[1]; i.Fallback == nil || i.Fallback.Town != "Berlin" || i.Hint != "Wasserturm" || i.HintMatch == nil || i.HintMatch.ID != 7 {
		t.Errorf("event 1 = %+v, want Berlin fallback and the alias matched to location 7", i)
	}
	if i := got[2]; i.Fallback != nil {
		t.Errorf("event 2: title names another known place, want no fallback, got %+v", i.Fallback)
	}
	if i := got[3]; i.Fallback != nil || i.Hint != "Neue Halle" || i.HintMatch != nil {
		t.Errorf("event 3 = %+v, want no fallback and an unmatched hint", i)
	}
}

func TestAdminEventsNoVenueRender(t *testing.T) {
	dupTestSetup(t)
	berlin := 1
	req := withSessionUser(httptest.NewRequest(http.MethodGet, "/admin/events?no_location=1", nil), &SessionUser{ID: 1, Role: "admin"})
	req.AddCookie(&http.Cookie{Name: "dsw_lang", Value: "en"})
	rec := httptest.NewRecorder()
	renderTemplate(rec, loadTemplates().adminEvents, tmplData(req, &Config{Domain: "example.test"}, loadI18n(""), "test", AdminEventsData{
		Events:           []Event{{ID: 1, Title: "Skandia-Tanz", OrganizationID: &berlin, EmailVerified: true, IsPublished: true}, {ID: 2, Title: "Bal", EmailVerified: true, IsPublished: true}},
		FilterNoLocation: true,
		NoVenue: map[int]NoVenueInfo{
			1: {Fallback: &OrgFallbackPlace{Town: "Berlin"}, Hint: "Wasserturm", HintMatch: &Location{ID: 7, Location: "Wasserturm Kreuzberg"}},
			2: {},
		},
	}))
	body := rec.Body.String()
	for _, want := range []string{
		`href="/admin/events" class="evt-hdr-btn evt-hdr-unpub evt-hdr-active"`,
		`<span class="nv-city" title="No venue assigned.`, `City only: Berlin`,
		`Description names: Wasserturm → <a href="/admin/locations/7/edit"`,
		`<span class="nv-none">No location</span>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page missing %s", want)
		}
	}
	if strings.Contains(body, "admin_no_venue") {
		t.Error("untranslated admin_no_venue_* key on page")
	}
}
