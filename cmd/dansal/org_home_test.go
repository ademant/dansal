package main

import (
	"testing"
	"time"
)

func TestResolveOrgHome(t *testing.T) {
	ev := func(town string, n int) orgHomeEventTown { return orgHomeEventTown{Town: town, Count: n} }
	for _, tc := range []struct {
		name   string
		venues []orgHomeVenue
		events []orgHomeEventTown
		want   OrgHome
		ok     bool
	}{
		{"single venue, events agree", []orgHomeVenue{{"Berlin", "Berlin", "DE"}},
			[]orgHomeEventTown{ev("Berlin", 20), ev("Potsdam", 1)}, OrgHome{"Berlin", "Berlin", "DE"}, true},
		{"venue conflict falls back to distribution",
			[]orgHomeVenue{{"Hannover", "", ""}, {"Celle", "", ""}},
			[]orgHomeEventTown{{Town: "Hannover", Region: "Niedersachsen", CountryCode: "de", Count: 226}},
			OrgHome{"Hannover", "", ""}, true}, // venues are the region source when they exist
		{"no venues, distribution", nil,
			[]orgHomeEventTown{{Town: "Hannover", Region: "Niedersachsen", CountryCode: "de", Count: 226}},
			OrgHome{"Hannover", "Niedersachsen", "DE"}, true},
		{"single venue, spread events (Bordun)", []orgHomeVenue{{"Bad Kreuznach", "", "DE"}},
			[]orgHomeEventTown{ev("Bad Kreuznach", 1), ev("Rothenfels am Main", 1)}, OrgHome{}, false},
		{"5+ events below 90%", []orgHomeVenue{{"Berlin", "", ""}},
			[]orgHomeEventTown{ev("Berlin", 8), ev("Potsdam", 2)}, OrgHome{}, false},
		{"distribution needs 3 events", nil, []orgHomeEventTown{ev("Kassel", 2)}, OrgHome{}, false},
		{"empty towns ignored", []orgHomeVenue{{"", "", ""}, {"Freiburg im Breisgau", "Baden-Württemberg", "DE"}},
			[]orgHomeEventTown{ev("", 5), ev("freiburg im breisgau", 2)},
			OrgHome{"Freiburg im Breisgau", "Baden-Württemberg", "DE"}, true},
		{"venue, no located events", []orgHomeVenue{{"Frankfurt am Main", "Hessen", "DE"}}, nil,
			OrgHome{"Frankfurt am Main", "Hessen", "DE"}, true},
		{"inconsistent region omitted", []orgHomeVenue{{"Frankfurt am Main", "Hessen", "DE"}, {"Frankfurt am Main", "Hesse", "DE"}, {"Frankfurt am Main", "", "DE"}},
			nil, OrgHome{"Frankfurt am Main", "", "DE"}, true},
		{"nothing at all", nil, nil, OrgHome{}, false},
	} {
		got, ok := resolveOrgHome(tc.venues, tc.events)
		if ok != tc.ok || got != tc.want {
			t.Errorf("%s: got %+v,%v want %+v,%v", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}

// TestLoadOrgHomes runs the grouped queries against a real schema, including
// a room that inherits its town from its building.
func TestLoadOrgHomes(t *testing.T) {
	defer setupDeleteEntityDB(t)()
	start := time.Now().Unix()
	berlin := mustExec(t, "INSERT INTO organizations (name) VALUES ('Folkstanz')")
	hannover := mustExec(t, "INSERT INTO organizations (name) VALUES ('Hannover')")
	bordun := mustExec(t, "INSERT INTO organizations (name) VALUES ('Bordun')")

	hall := mustExec(t, "INSERT INTO locations (location, town, region, country_code) VALUES ('Hall', 'Berlin', 'Berlin', 'DE')")
	room := mustExec(t, "INSERT INTO locations (location, parent_id) VALUES ('Room', ?)", hall)
	mustExec(t, "INSERT INTO location_organizations (location_id, organization_id) VALUES (?, ?)", room, berlin)
	han := mustExec(t, "INSERT INTO locations (location, town, country_code) VALUES ('Pavillon', 'Hannover', 'DE')")
	kreuz := mustExec(t, "INSERT INTO locations (location, town) VALUES ('Haus', 'Bad Kreuznach')")
	roth := mustExec(t, "INSERT INTO locations (location, town) VALUES ('Burg', 'Rothenfels am Main')")
	mustExec(t, "INSERT INTO location_organizations (location_id, organization_id) VALUES (?, ?)", kreuz, bordun)

	addEv := func(org, loc int64) {
		mustExec(t, "INSERT INTO events (title, start_time, end_time, organization_id, location_id, is_published) VALUES ('E', ?, ?, ?, ?, 1)", start, start, org, loc)
	}
	addEv(berlin, room)
	for range 3 {
		addEv(hannover, han)
	}
	addEv(bordun, kreuz)
	addEv(bordun, roth)

	homes := loadOrgHomes(db)
	if h := homes[int(berlin)]; h != (OrgHome{"Berlin", "Berlin", "DE"}) {
		t.Errorf("Folkstanz home = %+v", h)
	}
	if h := homes[int(hannover)]; h != (OrgHome{"Hannover", "", "DE"}) {
		t.Errorf("Hannover home = %+v", h)
	}
	if h, ok := homes[int(bordun)]; ok {
		t.Errorf("Bordun must have no home, got %+v", h)
	}
}
