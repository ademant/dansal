package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// collectionTestAPI fakes the API: one collection "balfolk-west"; the event
// list answers with its two events only when asked with ?collection=.
func collectionTestAPI(t *testing.T) (*DansalClient, *[]url.Values) {
	t.Helper()
	now := time.Now()
	ts := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }
	f := func(v float64) *float64 { return &v }
	i := func(v int) *int { return &v }
	koeln := &Location{ID: 10, Location: "Kulturhaus", Town: "Köln", Latitude: f(50.94), Longitude: f(6.96)}
	inColl := []Event{
		{ID: 1, Title: "Ball <West>", StartTime: ts(24 * time.Hour), EndTime: ts(28 * time.Hour), IsPublished: true, LocationID: i(10), Location: koeln, Tags: []string{"bal-folk"}},
		{ID: 2, Title: "Workshop West", StartTime: ts(48 * time.Hour), EndTime: ts(50 * time.Hour), IsPublished: true, LocationID: i(10), Location: koeln, Tags: []string{"workshop"}},
	}
	other := Event{ID: 3, Title: "Elsewhere", StartTime: ts(72 * time.Hour), EndTime: ts(74 * time.Hour), IsPublished: true}
	coll := Collection{ID: 5, Slug: "balfolk-west", Name: "Balfolk West", Description: "Balls in the west.\n\nSecond paragraph.", UpcomingCount: 2, ShowOnHome: true}
	var queries []url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/collections":
			empty := Collection{ID: 6, Slug: "empty", Name: "Empty", ShowOnHome: true}
			json.NewEncoder(w).Encode([]Collection{coll, empty})
		case r.URL.Path == "/api/v1/collections/balfolk-west" || r.URL.Path == "/api/v1/collections/5":
			json.NewEncoder(w).Encode(coll)
		case strings.HasPrefix(r.URL.Path, "/api/v1/collections/"):
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"error":"Collection not found"}`))
		case r.URL.Path == "/api/v1/events":
			q := r.URL.Query()
			queries = append(queries, q)
			switch q.Get("collection") {
			case "balfolk-west":
				w.Header().Set("X-Total-Count", "2")
				json.NewEncoder(w).Encode(inColl)
			case "":
				w.Header().Set("X-Total-Count", "3")
				json.NewEncoder(w).Encode(append(append([]Event{}, inColl...), other))
			default:
				w.WriteHeader(http.StatusNotFound)
				w.Write([]byte(`{"error":"Collection not found"}`))
			}
		case r.URL.Path == "/api/v1/organizations":
			json.NewEncoder(w).Encode([]Organization{{ID: 1, Name: "Org One"}})
		case r.URL.Path == "/api/v1/tags":
			json.NewEncoder(w).Encode([]Tag{{Slug: "bal-folk", Name: "Bal folk", Category: "format"}})
		case r.URL.Path == "/api/v1/info":
			w.Write([]byte(`{}`))
		default:
			w.Write([]byte("[]"))
		}
	}))
	t.Cleanup(srv.Close)
	return &DansalClient{BaseURL: srv.URL, HTTP: srv.Client()}, &queries
}

func TestCollectionOutputsListSameEvents(t *testing.T) {
	client, queries := collectionTestAPI(t)
	db := initDB(":memory:")
	t.Cleanup(func() { db.Close() })
	oldSite := siteCfg
	t.Cleanup(func() { siteCfg = oldSite })
	siteCfg = newSiteSettingsCache(db)
	cfg := &Config{Domain: "example.org"}
	i18n := loadI18n("")
	tmpls := loadTemplates()
	page := collectionHandler(cfg, tmpls, db, client, i18n)
	embed := embedCollectionHandler(cfg, tmpls, client, i18n)

	get := func(h http.HandlerFunc, path, slug string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		req.SetPathValue("slug", slug)
		rec := httptest.NewRecorder()
		h(rec, req)
		return rec
	}

	rec := get(page, "/c/balfolk-west?lang=en", "balfolk-west")
	if rec.Code != 200 {
		t.Fatalf("page: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		"<h1>Balfolk West</h1>", "<p>Second paragraph.</p>",
		`href="/events/1"`, `href="/events/2"`, "Ball &lt;West&gt;",
		`"@type":"ItemList"`, `"url":"https://example.org/c/balfolk-west"`,
		`href="/c/balfolk-west.rss"`, `/embed/collection/balfolk-west`, `/display?collection=balfolk-west`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %s", want)
		}
	}
	if strings.Contains(body, "Elsewhere") {
		t.Error("page shows an event outside the collection")
	}

	for _, ext := range []string{"json", "rss", "ics"} {
		rec := get(page, "/c/balfolk-west."+ext, "balfolk-west."+ext)
		if rec.Code != 200 {
			t.Fatalf("%s feed: %d %s", ext, rec.Code, rec.Body.String())
		}
		b := rec.Body.String()
		if !strings.Contains(b, "Ball ") || !strings.Contains(b, "Workshop West") || strings.Contains(b, "Elsewhere") {
			t.Errorf("%s feed: wrong events:\n%s", ext, b)
		}
	}

	rec = get(embed, "/embed/collection/balfolk-west", "balfolk-west")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Workshop West") || strings.Contains(rec.Body.String(), "Elsewhere") {
		t.Errorf("embed: %d, wrong events", rec.Code)
	}

	for _, q := range *queries {
		if q.Get("collection") != "balfolk-west" || q.Get("is_published") != "true" {
			t.Errorf("events asked without the collection: %v", q)
		}
	}

	// The screen display passes the collection on.
	*queries = nil
	items, err := displayEvents(t.Context(), client, displayDB{}, parseDisplayParams(url.Values{"collection": {"balfolk-west"}}), time.Now())
	if err != nil || len(items) != 2 || len(*queries) != 1 || (*queries)[0].Get("collection") != "balfolk-west" {
		t.Errorf("display: %d events, err %v, queries %v", len(items), err, *queries)
	}
	if items, err := displayEvents(t.Context(), client, displayDB{}, parseDisplayParams(url.Values{"collection": {"nope"}}), time.Now()); err != nil || len(items) != 0 {
		t.Errorf("display, unknown collection: %d events, err %v", len(items), err)
	}
}

func TestCollectionUnknown404(t *testing.T) {
	client, _ := collectionTestAPI(t)
	cfg := &Config{Domain: "example.org"}
	i18n := loadI18n("")
	tmpls := loadTemplates()
	for _, tc := range []struct {
		h          http.HandlerFunc
		path, slug string
	}{
		{collectionHandler(cfg, tmpls, nil, client, i18n), "/c/nope", "nope"},
		{collectionHandler(cfg, tmpls, nil, client, i18n), "/c/nope.ics", "nope.ics"},
		// An id resolves in the API but is not a page address.
		{collectionHandler(cfg, tmpls, nil, client, i18n), "/c/5", "5"},
		{embedCollectionHandler(cfg, tmpls, client, i18n), "/embed/collection/nope", "nope"},
	} {
		req := httptest.NewRequest("GET", tc.path, nil)
		req.SetPathValue("slug", tc.slug)
		rec := httptest.NewRecorder()
		tc.h(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", tc.path, rec.Code)
		}
	}
}

func TestHomeCollectionsSkipEmpty(t *testing.T) {
	client, _ := collectionTestAPI(t)
	got := homeCollections(t.Context(), client)
	if len(got) != 1 || got[0].Slug != "balfolk-west" {
		t.Errorf("home collections = %+v, want only balfolk-west", got)
	}
}

func TestCollectionFilterFromForm(t *testing.T) {
	form := url.Values{
		"tags_any": {"bal-folk", "fest-noz"}, "tags_none": {"workshop"},
		"orgs_any": {"1", "x", "0"}, "orgs_none": {"3"}, "locations_any": {"10"},
		"town": {" Köln "}, "lat": {"50,94"}, "lon": {"6.96"}, "radius_km": {"30"},
		"countries": {"de, nl ,"}, "regions": {"NRW"}, "max_days_ahead": {"60"}, "include_federated": {"1"},
	}
	req := httptest.NewRequest("POST", "/admin/collections/preview", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.ParseForm()
	f := collectionFilterFromForm(req)
	if strings.Join(f.TagsAny, ",") != "bal-folk,fest-noz" || strings.Join(f.TagsNone, ",") != "workshop" {
		t.Errorf("tags: %v / %v", f.TagsAny, f.TagsNone)
	}
	if len(f.OrgsAny) != 1 || f.OrgsAny[0] != 1 || f.OrgsNone[0] != 3 || f.LocationsAny[0] != 10 {
		t.Errorf("ids: %v %v %v", f.OrgsAny, f.OrgsNone, f.LocationsAny)
	}
	if f.Lat == nil || *f.Lat != 50.94 || *f.Lon != 6.96 || f.RadiusKm != 30 || f.Town != "Köln" {
		t.Errorf("area: %+v", f)
	}
	if strings.Join(f.Countries, ",") != "de,nl" || f.MaxDaysAhead != 60 || !f.IncludeFederated {
		t.Errorf("rest: %+v", f)
	}
}

func TestCollectionFederated(t *testing.T) {
	now := time.Now()
	ts := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }
	all := []FederatedEvent{
		{Name: "tagged", StartTime: ts(time.Hour), EndTime: ts(2 * time.Hour), Tags: []string{"#BalFolk"}},
		{Name: "untagged", StartTime: ts(time.Hour), EndTime: ts(2 * time.Hour)},
		{Name: "far", StartTime: ts(90 * 24 * time.Hour), EndTime: ts(91 * 24 * time.Hour), Tags: []string{"balfolk"}},
		{Name: "over", StartTime: ts(-3 * time.Hour), EndTime: ts(-2 * time.Hour), Tags: []string{"BalFolk"}},
	}
	got := collectionFederated(CollectionFilter{IncludeFederated: true, TagsAny: []string{"bal-folk"}, MaxDaysAhead: 30}, all, now)
	if len(got) != 1 || got[0].Name != "tagged" {
		t.Errorf("got %+v", got)
	}
	if collectionFederated(CollectionFilter{TagsAny: []string{"bal-folk"}}, all, now) != nil {
		t.Error("federated events without include_federated")
	}
}

func TestSmokeRenderAdminCollections(t *testing.T) {
	client, _ := collectionTestAPI(t)
	db := initDB(":memory:")
	t.Cleanup(func() { db.Close() })
	oldSite := siteCfg
	t.Cleanup(func() { siteCfg = oldSite })
	siteCfg = newSiteSettingsCache(db)
	tmpls := loadTemplates()
	i18n := loadI18n("")
	cfg := &Config{Domain: "example.test", ShowFederatedEvents: true}

	req := withSessionUser(httptest.NewRequest("GET", "/admin/collections", nil), &SessionUser{ID: 1, Role: "admin"})
	rec := httptest.NewRecorder()
	adminCollectionsHandler(cfg, tmpls, client, i18n)(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `href="/c/balfolk-west"`) {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	checkInlineJS(t, rec.Body.String())

	lat, lon := 50.94, 6.96
	c := Collection{ID: 5, Slug: "balfolk-west", Name: "Balfolk West", Filter: CollectionFilter{
		TagsAny: []string{"bal-folk"}, OrgsNone: []int{1}, Lat: &lat, Lon: &lon, RadiusKm: 30, Countries: []string{"DE", "NL"}, IncludeFederated: true,
	}}
	req = withSessionUser(httptest.NewRequest("GET", "/admin/collections/5/edit", nil), &SessionUser{ID: 1, Role: "admin"})
	rec = httptest.NewRecorder()
	renderCollectionEdit(rec, req, cfg, tmpls, client, i18n, c, false, "slug already in use")
	body := rec.Body.String()
	if rec.Code != http.StatusBadRequest || strings.Contains(body, "template error") {
		t.Fatalf("edit: %d %s", rec.Code, body)
	}
	for _, want := range []string{
		`action="/admin/collections/5"`, `name="tags_any" value="bal-folk" aria-label="Eines davon: Ball" checked`,
		`<option value="1" selected>Org One</option>`, `value="50.94"`, `value="6.96"`, `value="30"`, `value="DE, NL"`,
		`name="include_federated" value="1" checked`, "slug already in use", `action="/admin/collections/5/delete"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("edit form lacks %s", want)
		}
	}
	checkInlineJS(t, body)
}
