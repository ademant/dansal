package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func enrichEv(id int, title, url, town, start string, musicians ...Musician) Event {
	return Event{ID: id, Title: title, URL: url, StartTime: start, Location: &Location{Town: town}, Musicians: musicians}
}

// #2235: a feed reusing one URL for every date must only match the event on
// that date, not the first event with that URL.
func TestEnrichURLMatchNeedsSameDate(t *testing.T) {
	const shared = "https://ka-balfolk.de/termine/"
	events := []Event{
		enrichEv(308, "Bal Folk Abend", shared, "Karlsruhe", "2026-09-26T19:00:00+02:00"),
		enrichEv(400, "KA-Balfolk", shared, "Karlsruhe", "2026-12-20T16:00:00+01:00"),
	}
	fdp := []FDPEvent{
		{Name: "KA-Balfolk", Links: []string{shared}, Start: "2026-12-20T16:00:00+01:00", City: "Karlsruhe", Bands: []string{"Bal de l'Aube"}},
		{Name: "KA-Balfolk", Links: []string{shared}, Start: "2027-01-24T16:00:00+01:00", City: "Karlsruhe", Bands: []string{"Avalanche"}},
	}
	rows := buildEnrichRows(fdp, events, nil, nil)
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1 (only the 20 Dec date has an event)", len(rows))
	}
	if rows[0].Event.ID != 400 || rows[0].MatchType != "url" {
		t.Errorf("matched event %d (%s), want 400 by url", rows[0].Event.ID, rows[0].MatchType)
	}
}

func TestEnrichCityDateFallbackAndAliases(t *testing.T) {
	events := []Event{
		enrichEv(1, "Bal", "", "Köln", "2027-01-10T19:00:00+01:00"),
		enrichEv(2, "Session", "", "Köln", "2027-01-10T20:00:00+01:00"),
	}
	fdp := []FDPEvent{{Name: "Bal folk", Start: "2027-01-10T19:30:00+01:00", City: "Cologne", Bands: []string{"X"}}}
	rows := buildEnrichRows(fdp, events, nil, map[string]string{"cologne": "Köln"})
	if len(rows) != 1 || rows[0].Event.ID != 1 || rows[0].MatchType != "city+date" {
		t.Fatalf("rows = %+v, want event 1 by city+date (best title)", rows)
	}
}

// Already linked bands are shown as such; a row with nothing left to add
// (all bands linked, pricing set or none proposed) is dropped.
func TestEnrichLinkedAndSimilar(t *testing.T) {
	naragonia := Musician{ID: 7, Bandname: "Naragonia"}
	theze := Musician{ID: 9, Bandname: "Duo THEZE-GRIMAULT"}
	plonk := Musician{ID: 11, Bandname: "Plonk", Aliases: []string{"Plønk"}}
	musicians := []Musician{naragonia, theze, plonk}
	events := []Event{
		enrichEv(1, "Naragonia", "https://a/1", "Berlin", "2027-02-01T20:00:00+01:00", naragonia),
		enrichEv(2, "TFFB", "https://a/2", "Berlin", "2027-02-19T18:00:00+01:00"),
	}
	fdp := []FDPEvent{
		{Name: "Naragonia", Links: []string{"https://a/1"}, Start: "2027-02-01T20:00:00+01:00", City: "Berlin", Bands: []string{"Naragonia"}},
		{Name: "TFFB", Links: []string{"https://a/2"}, Start: "2027-02-19T18:00:00+01:00", City: "Berlin", Bands: []string{"Duo Thézé-Grimault", "Plønk", "Richard"}},
	}
	rows := buildEnrichRows(fdp, events, musicians, nil)
	if len(rows) != 1 || rows[0].Event.ID != 2 {
		t.Fatalf("rows = %+v, want only event 2", rows)
	}
	opts := rows[0].Musicians
	if opts[0].SelectedID != 9 {
		t.Errorf("accent/case variant: SelectedID = %d, want 9 (exact after normalization)", opts[0].SelectedID)
	}
	if opts[1].SelectedID != 11 {
		t.Errorf("name variant: SelectedID = %d, want 11", opts[1].SelectedID)
	}
	if opts[2].SelectedID != 0 || len(opts[2].Similar) != 0 {
		t.Errorf("Richard: %+v, want new with no similar", opts[2])
	}
}

func TestSimilarMusicians(t *testing.T) {
	musicians := []Musician{{ID: 1, Bandname: "Duo Bow"}, {ID: 2, Bandname: "Lottes Flausen"}, {ID: 3, Bandname: "Other"}}
	got := similarMusicians("Lottes Flausn", musicians)
	if len(got) != 1 || got[0].ID != 2 {
		t.Errorf("typo: got %+v, want Lottes Flausen", got)
	}
	got = similarMusicians("Bow", musicians)
	if len(got) != 1 || got[0].ID != 1 {
		t.Errorf("word containment: got %+v, want Duo Bow", got)
	}
}

func TestEnrichAliasToAdd(t *testing.T) {
	m := Musician{Bandname: "Fork & Fiddle", ShortName: "F&F", Aliases: []string{"ForkandFiddle"}}
	for name, want := range map[string]bool{
		"Fork and Fiddle": false, // & == and
		"FORK & FIDDLE":   false,
		"forkandfiddle":   false,
		"F&F":             false,
		"Fork-and-Fiddle": true,
		"":                false,
	} {
		if got := enrichAliasToAdd(m, name); got != want {
			t.Errorf("enrichAliasToAdd(%q) = %v, want %v", name, got, want)
		}
	}
}

// #2235: more events than one API page are all loaded, past ones excluded by
// the request (end_time_after), and with_musicians requested.
func TestLoadEnrichEventsPages(t *testing.T) {
	const total = apiListLimit + 250
	var mu sync.Mutex
	var queries []url.Values
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		mu.Lock()
		queries = append(queries, q)
		mu.Unlock()
		off, _ := strconv.Atoi(q.Get("offset"))
		lim, _ := strconv.Atoi(q.Get("limit"))
		var page []Event
		for i := off; i < min(off+lim, total); i++ {
			page = append(page, Event{ID: i + 1})
		}
		w.Header().Set("X-Total-Count", strconv.Itoa(total))
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(page)
	}))
	defer api.Close()
	client := &DansalClient{BaseURL: api.URL, HTTP: api.Client()}
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	evs, err := loadEnrichEvents(context.Background(), client, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != total {
		t.Fatalf("loaded %d events, want %d", len(evs), total)
	}
	for _, q := range queries {
		if lim, _ := strconv.Atoi(q.Get("limit")); lim > apiListLimit {
			t.Errorf("limit %d over the API cap %d", lim, apiListLimit)
		}
		if q.Get("with_musicians") != "true" || q.Get("end_time_after") != fmt.Sprint(now.Add(-enrichEventGrace).Unix()) {
			t.Errorf("query %v: want with_musicians=true and end_time_after a day back", q)
		}
	}
}

func TestEnrichPricingGuess(t *testing.T) {
	events := []Event{enrichEv(1, "Bal", "https://a", "X", "2027-01-01T20:00:00+01:00")}
	rows := buildEnrichRows([]FDPEvent{{Name: "Bal", Links: []string{"https://a"}, Start: "2027-01-01T20:00:00+01:00", Price: "€15-€32"}}, events, nil, nil)
	if len(rows) != 1 || !rows[0].PricingGuess {
		t.Fatalf("range price: rows = %+v, want PricingGuess", rows)
	}
	if !strings.Contains(rows[0].PricingStr, "15") {
		t.Errorf("PricingStr = %q", rows[0].PricingStr)
	}
}

// #2236: apply skips "" picks, creates new names once, adds the fd.p spelling
// as a name variant (merge-patch) only when it differs, and links the rest.
func TestEnrichApplyVariantsAndSkip(t *testing.T) {
	var mu sync.Mutex
	var patches []string
	var enrichBody EnrichEventReq
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/musicians/9":
			json.NewEncoder(w).Encode(Musician{ID: 9, Bandname: "Duo Theze Grimault"})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/musicians/7":
			json.NewEncoder(w).Encode(Musician{ID: 7, Bandname: "Naragonia"})
		case r.Method == http.MethodPatch:
			if ct := r.Header.Get("Content-Type"); ct != "application/merge-patch+json" {
				t.Errorf("PATCH content type %q", ct)
			}
			var b map[string]any
			json.NewDecoder(r.Body).Decode(&b)
			patches = append(patches, fmt.Sprintf("%s %v", r.URL.Path, b["aliases"]))
			json.NewEncoder(w).Encode(map[string]any{})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/musicians":
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode([]Musician{{ID: 50, Bandname: "Plønk"}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/events/2/enrich":
			json.NewDecoder(r.Body).Decode(&enrichBody)
			json.NewEncoder(w).Encode(map[string]any{"ok": true})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	client := &DansalClient{BaseURL: api.URL, HTTP: api.Client()}

	form := url.Values{
		"include":     {"2"},
		"musician_2":  {"9", "7", "new:Plønk", ""},
		"fdpname_2":   {"Duo Thézé-Grimault (FR)", "Naragonia", "Plønk", "Richard"},
		"fdp_price_2": {"€15-€32"},
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/enrich/apply", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req = withSessionUser(req, &SessionUser{ID: 1, Role: "admin"})
	rec := httptest.NewRecorder()
	adminEnrichApplyHandler(&Config{}, client)(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status %d", rec.Code)
	}
	if len(patches) != 1 || patches[0] != "/api/v1/musicians/9 [Duo Thézé-Grimault (FR)]" {
		t.Errorf("patches = %v, want one variant on musician 9", patches)
	}
	if fmt.Sprint(enrichBody.AddMusicianIDs) != "[9 7 50]" || enrichBody.Pricing != nil {
		t.Errorf("enrich body = %+v, want musicians [9 7 50], no pricing (unticked)", enrichBody)
	}
}

// The preview renders linked bands as text, a skip option, similar musicians
// first, the fd.p spelling as a hidden field, and Pricing unticked (#2236).
func TestEnrichPreviewTemplate(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	prev := siteCfg
	siteCfg = newSiteSettingsCache(db)
	t.Cleanup(func() { siteCfg = prev })
	tmpls, i18n := loadTemplates(), loadI18n("")
	sim := Musician{ID: 9, Bandname: "Duo Theze Grimault"}
	data := AdminEnrichData{
		FeedFetched:  true,
		AllMusicians: []Musician{sim, {ID: 7, Bandname: "Naragonia"}},
		Rows: []EnrichRow{{
			Event:    Event{ID: 2, Title: "TFFB", ShortCode: "abc"},
			FDPEvent: FDPEvent{Name: "TFFB", Price: "€15-€32"},
			Musicians: []MusicianOption{
				{Name: "Naragonia", SelectedID: 7, Linked: true},
				{Name: "Duo Thézé Grimaud", Similar: []Musician{sim}},
			},
			PricingStr: "€15-€32", ProposedPricing: &Pricing{Type: "multiple"}, PricingGuess: true,
		}},
	}
	req := httptest.NewRequest(http.MethodGet, "/admin/enrich", nil)
	req = withSessionUser(req, &SessionUser{ID: 1, Role: "admin"})
	rec := httptest.NewRecorder()
	renderTemplate(rec, tmpls.adminEnrich, tmplData(req, &Config{}, i18n, "Enrich", data))
	body := rec.Body.String()
	for _, want := range []string{
		"Naragonia (already linked)",
		`name="fdpname_2" value="Duo Thézé Grimaud"`,
		"— skip: Duo Thézé Grimaud —",
		`<optgroup label="Similar existing musicians">`,
		"(guess: reduced/normal)",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Count(body, `name="fdpname_2"`) != 1 {
		t.Errorf("want one fdpname field (linked band not submitted)")
	}
	if strings.Contains(body, `name="apply_pricing_2" value="1" checked`) {
		t.Errorf("pricing must be unticked by default")
	}
}
