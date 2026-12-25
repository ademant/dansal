package main

import (
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestParsePageFilter(t *testing.T) {
	q, _ := url.ParseQuery("when=past&country=de&town=Freiburg&tag=bal-folk&musician=7&instructor=4&workshop=1&page=3")
	f := parsePageFilter(q)
	want := pageFilter{Past: true, Country: "DE", Town: "Freiburg", Tag: "bal-folk", Musician: 7, Instructor: 4, Page: 3}
	if f != want {
		t.Fatalf("got %+v, want %+v", f, want)
	}
	bad, _ := url.ParseQuery("country=Germany&tag=Bal%20Folk&musician=-1&instructor=x&page=0&when=soon")
	if f := parsePageFilter(bad); f != (pageFilter{Page: 1}) {
		t.Fatalf("invalid values not dropped: %+v", f)
	}
	if got := want.with("town", ""); got != "/?country=DE&instructor=4&musician=7&tag=bal-folk&when=past" {
		t.Errorf("with clear = %q", got)
	}
	if got := (pageFilter{Page: 1}).with("when", ""); got != "/" {
		t.Errorf("empty filter link = %q", got)
	}
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	p := want.apiParams(now, nil, nil)
	for k, v := range map[string]string{"include_past": "true", "order": "desc", "country": "DE", "town": "Freiburg", "tag": "bal-folk", "musician_id": "7", "offset": "600", "limit": "300", "with_musicians": "true", "with_instructors": "true", "instructor_id": "4", "end_time_before": strconv.FormatInt(now.Unix(), 10)} {
		if p.Get(k) != v {
			t.Errorf("api param %s = %q, want %q", k, p.Get(k), v)
		}
	}
}

func TestPageWhen(t *testing.T) {
	cases := []struct {
		start, end, date, clock string
		multi                   bool
	}{
		{"2026-12-26T20:00:00+01:00", "2026-12-26T23:30:00+01:00", "Sat 26", "20:00–23:30", false},
		// ends 01:30 next morning: still one evening
		{"2026-12-26T20:00:00+01:00", "2026-12-27T01:30:00+01:00", "Sat 26", "20:00–01:30", false},
		{"2026-12-26T14:00:00+01:00", "2027-01-01T14:00:00+01:00", "Sat 26 – Fri 1 Jan", "", true},
	}
	for _, c := range cases {
		d, cl, m := pageWhen(c.start, c.end, "en", "24h")
		if d != c.date || cl != c.clock || m != c.multi {
			t.Errorf("pageWhen(%s, %s) = %q %q %v, want %q %q %v", c.start, c.end, d, cl, m, c.date, c.clock, c.multi)
		}
	}
}

func TestPagePrice(t *testing.T) {
	strs := I18nStrings{"evt_free": "free", "evt_donation": "by donation"}
	cases := []struct {
		p    *Pricing
		want string
	}{
		{nil, ""},
		{&Pricing{Type: "free"}, "free"},
		{&Pricing{Type: "donation"}, "by donation"},
		{&Pricing{Type: "single", Amount: 12.5, Currency: "CHF"}, "12.5 CHF"},
		{&Pricing{Type: "multiple", Prices: []Price{{Amount: 15}, {Amount: 8}}}, "8–15 €"},
	}
	for _, c := range cases {
		if got := pagePrice(c.p, strs); got != c.want {
			t.Errorf("pagePrice(%+v) = %q, want %q", c.p, got, c.want)
		}
	}
}

func pageFixture() ([]Event, map[string]Tag) {
	loc := func(town, country, code string) *Location {
		return &Location{Town: town, Country: country, CountryCode: code}
	}
	events := []Event{
		{ID: 1, Title: "Folk Ball", StartTime: "2099-12-26T20:00:00+01:00", EndTime: "2099-12-27T01:00:00+01:00",
			URL: "https://example.org/ball", Tags: []string{"bal-folk"}, Location: loc("Freiburg", "Germany", "DE"),
			Pricing:   &Pricing{Type: "single", Amount: 10},
			Musicians: []Musician{{ID: 7, Bandname: "Duo Test"}}},
		{ID: 2, Title: "Winter Festival", StartTime: "2099-12-28T14:00:00+01:00", EndTime: "2100-01-02T12:00:00+01:00",
			URL: "javascript:alert(1)", Tags: []string{"workshop", "festival"}, Location: loc("Gent", "Belgium", "BE"),
			Instructors: []Instructor{{ID: 4, Name: "Anna Teach"}, {ID: 5}}},
		{ID: 3, Title: "Cancelled Session", StartTime: "2100-01-05T19:00:00+01:00", EndTime: "2100-01-05T22:00:00+01:00",
			IsCancelled: true, Tags: []string{"session"}, Location: loc("Zeist", "Netherlands", "NL")},
	}
	tags := map[string]Tag{
		"bal-folk": {Slug: "bal-folk", Name: "Bal folk", Color: "#7c3aed", SortOrder: 1, Emoji: "💃", HomeGroup: "ball"},
		"fest-noz": {Slug: "fest-noz", Name: "Fest-noz", SortOrder: 2, Emoji: "💃", HomeGroup: "ball"},
		"festival": {Slug: "festival", Name: "Festival", Color: "red;}", SortOrder: 5},
		"workshop": {Slug: "workshop", Name: "Workshop", SortOrder: 7, Emoji: "🎓", HomeGroup: "workshop"},
		"session":  {Slug: "session", Name: "Session", SortOrder: 3},
	}
	return events, tags
}

func TestBuildPageList(t *testing.T) {
	events, tags := pageFixture()
	f := pageFilter{Page: 1, Country: "DE", Musician: 7}
	d := buildPageList(f, events, 700, tags, nil, I18nStrings{}, "en", "24h", "https://main.example")
	if len(d.Months) != 2 || d.Months[0].Label != "Dec 2099" || len(d.Months[0].Rows) != 2 || d.Months[1].Label != "Jan 2100" {
		t.Fatalf("months = %+v", d.Months)
	}
	ball, fest, sess := d.Months[0].Rows[0], d.Months[0].Rows[1], d.Months[1].Rows[0]
	if ball.Href != "https://example.org/ball" || !ball.External {
		t.Errorf("origin link not used: %q", ball.Href)
	}
	if fest.Href != "https://main.example/events/2" || fest.External {
		t.Errorf("non-http url must fall back to the main domain: %q", fest.Href)
	}
	if !fest.MultiDay || !fest.Workshop || ball.MultiDay || ball.Workshop {
		t.Errorf("multi-day/workshop flags wrong: ball %+v fest %+v", ball, fest)
	}
	if !sess.Cancelled || sess.Href != "https://main.example/events/3" {
		t.Errorf("cancelled row wrong: %+v", sess)
	}
	if ball.Town == nil || ball.Town.Href != "/?country=DE&musician=7&town=Freiburg" {
		t.Errorf("town link = %+v", ball.Town)
	}
	if len(ball.Bands) != 1 || ball.Bands[0].Href != "/?country=DE&musician=7" || ball.Price != "10 €" {
		t.Errorf("bands/price wrong: %+v %q", ball.Bands, ball.Price)
	}
	if len(d.Active) != 2 || d.Active[0].Label != "Germany" || d.Active[0].Href != "/?musician=7" || d.Active[1].Label != "Duo Test" {
		t.Errorf("active filters = %+v", d.Active)
	}
	// Instructors (#2316): chips link to the instructor filter, unnamed ones are skipped.
	if len(fest.Instructors) != 1 || fest.Instructors[0].Label != "Anna Teach" || fest.Instructors[0].Href != "/?country=DE&instructor=4&musician=7" || len(ball.Instructors) != 0 {
		t.Errorf("instructors = fest %+v ball %+v", fest.Instructors, ball.Instructors)
	}
	if d.MoreURL != "/?country=DE&musician=7&page=2" {
		t.Errorf("more url = %q", d.MoreURL)
	}
	// Only valid colours reach the stylesheet.
	if len(d.TagCSS) != 1 || d.TagCSS[0].Class != "t-bal-folk" {
		t.Errorf("tag css = %+v", d.TagCSS)
	}

	// #2362: one button per format group, the current one toggles off.
	w := buildPageList(pageFilter{Page: 1, Type: "workshop", Country: "DE"}, events, 3, tags, nil, I18nStrings{}, "en", "24h", "https://main.example")
	if len(w.Types) != 2 || w.Types[0].Label != "💃 Bal folk" || w.Types[0].Href != "/?country=DE&type=ball" || w.Types[0].Current ||
		!w.Types[1].Current || w.Types[1].Href != "/?country=DE" {
		t.Errorf("types = %+v", w.Types)
	}
	if last := w.Active[len(w.Active)-1]; last.Label != "🎓 Workshop" || last.Href != "/?country=DE" {
		t.Errorf("type active = %+v", w.Active)
	}

	in := buildPageList(pageFilter{Page: 1, Instructor: 4}, events, 3, tags, nil, I18nStrings{}, "en", "24h", "https://main.example")
	if len(in.Active) != 1 || in.Active[0].Label != "Anna Teach" || in.Active[0].Href != "/" {
		t.Errorf("instructor active filter = %+v", in.Active)
	}
	if un := buildPageList(pageFilter{Page: 1, Instructor: 99}, nil, 0, tags, nil, I18nStrings{}, "en", "24h", "https://main.example"); len(un.Active) != 1 || un.Active[0].Label != "#99" {
		t.Errorf("unknown instructor label = %+v", un.Active)
	}
}

func TestPageVariantGuard(t *testing.T) {
	cfg := &Config{Domain: "main.example", UIVariants: map[string]string{"list.example": "page"}}
	h := uiVariantMiddleware(cfg)(pageVariantGuard(cfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})))
	cases := []struct {
		host, path string
		code       int
		loc        string
	}{
		{"list.example", "/?town=Gent", http.StatusTeapot, ""},
		{"list.example", "/robots.txt", http.StatusTeapot, ""},
		{"list.example", "/events/12?lang=de", http.StatusMovedPermanently, "https://main.example/events/12?lang=de"},
		{"list.example", "/login", http.StatusMovedPermanently, "https://main.example/login"},
		{"main.example", "/events/12", http.StatusTeapot, ""},
	}
	for _, c := range cases {
		req := httptest.NewRequest(http.MethodGet, "http://"+c.host+c.path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != c.code || rec.Header().Get("Location") != c.loc {
			t.Errorf("%s%s: %d %q, want %d %q", c.host, c.path, rec.Code, rec.Header().Get("Location"), c.code, c.loc)
		}
	}
}

// TestPageVariantGolden renders the page-variant list (#2314) and compares
// it with testdata/variants/page_home.html (-update-variants-golden).
func TestPageVariantGolden(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	siteCfg = newSiteSettingsCache(db)

	tmpls := loadTemplates()
	i18n := loadI18n("")
	cfg := &Config{Domain: "example.test", SiteName: "Example", UIVariants: map[string]string{"list.test": "page"}}
	events, tags := pageFixture()
	req := httptest.NewRequest(http.MethodGet, "http://list.test/", nil)
	req.AddCookie(&http.Cookie{Name: "dsw_lang", Value: "en"})
	req = withUIVariant(req, variantPage)
	strs := i18n.Strings("en")
	data := buildPageList(pageFilter{Page: 1}, events, 3, tags, pageFacetFixture(), strs, "en", "24h", cfg.publicBaseURL())
	td := tmplData(req, cfg, i18n, "Upcoming Events", data)
	td.Nonce = "fixed-nonce-for-golden-test"
	td.CanonicalURL = cfg.requestBaseURL(req) + "/"
	rec := httptest.NewRecorder()
	renderTemplate(rec, tmpls.page(req, "index"), td)
	body, _ := io.ReadAll(rec.Body)
	if rec.Code != http.StatusOK {
		t.Fatalf("render status %d", rec.Code)
	}
	for _, want := range []string{
		`<link rel="canonical" href="https://list.test/">`,
		`.t-bal-folk{background:#7c3aed}`,
		`href="https://example.org/ball" rel="noopener"`,
		`href="https://example.test/events/2"`,
		`pg-row pg-cancelled`,
		`href="https://example.test/feed/events.ics"`,
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("output lacks %q", want)
		}
	}
	if strings.Contains(string(body), "ZgotmplZ") || strings.Contains(string(body), "javascript:") {
		t.Error("unsafe value in output")
	}

	golden := filepath.Join("testdata", "variants", "page_home.html")
	if *updateVariantsGolden {
		if err := os.WriteFile(golden, body, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("read golden %s (run with -update-variants-golden first): %v", golden, err)
	}
	if string(body) != string(want) {
		t.Errorf("rendered output differs from %s", golden)
	}
}

func pageFacetFixture() []EventPlaceFacet {
	return []EventPlaceFacet{
		{CountryCode: "BE", Country: "Belgium", Region: "Flanders", Town: "Gent", Count: 1},
		{CountryCode: "DE", Country: "Germany", Region: "Sachsen", Town: "Leipzig", Count: 2},
		{CountryCode: "DE", Country: "Germany", Region: "Saxony", Town: "Dresden", Count: 1},
		{CountryCode: "DE", Country: "Germany", Region: "Bayern", Town: "München", Count: 3},
		{CountryCode: "NL", Country: "Netherlands", Town: "Zeist", Count: 1},
	}
}

// #2362/#2363: type and region parsing, tag ↔ type, place levels reset.
func TestParsePageFilterTypeRegion(t *testing.T) {
	q, _ := url.ParseQuery("country=DE&region=Sachsen&town=Leipzig&type=ball")
	f := parsePageFilter(q)
	if f.Region != "Sachsen" || f.Type != "ball" || f.Town != "Leipzig" {
		t.Fatalf("parsed %+v", f)
	}
	for key, want := range map[string]string{
		"country": "/?country=FR&type=ball",
		"region":  "/?country=DE&region=Bayern&type=ball",
		"tag":     "/?country=DE&region=Sachsen&tag=concert&town=Leipzig",
	} {
		val := map[string]string{"country": "FR", "region": "Bayern", "tag": "concert"}[key]
		if got := f.with(key, val); got != want {
			t.Errorf("with(%s) = %q, want %q", key, got, want)
		}
	}
	// A region needs a country; workshop=1 is type=workshop; a tag wins over a type.
	for raw, want := range map[string]pageFilter{
		"region=Sachsen":        {Page: 1},
		"workshop=1":            {Page: 1, Type: "workshop"},
		"tag=concert&type=ball": {Page: 1, Tag: "concert"},
		"type=Bad%20Key":        {Page: 1},
	} {
		q, _ := url.ParseQuery(raw)
		if got := parsePageFilter(q); got != want {
			t.Errorf("%s: %+v, want %+v", raw, got, want)
		}
	}
	p := f.apiParams(time.Now(), []string{"bal-folk", "fest-noz"}, []string{"Sachsen", "Saxony"})
	if p.Get("tag") != "bal-folk,fest-noz" || p.Get("region") != "Sachsen,Saxony" {
		t.Errorf("api params = %v", p)
	}
	if p := (pageFilter{Page: 1, Country: "DE", Region: "Sachsen"}).apiParams(time.Now(), nil, nil); p.Get("region") != "Sachsen" {
		t.Errorf("region without known spellings = %q", p.Get("region"))
	}
}

// #2363: countries → regions (spellings merged) → towns.
func TestPagePlaces(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE country_aliases (id INTEGER PRIMARY KEY, alias TEXT, canonical TEXT)`)
	db.Exec(`CREATE TABLE region_aliases (id INTEGER PRIMARY KEY, country_code TEXT, alias TEXT, canonical TEXT)`)
	db.Exec(`INSERT INTO region_aliases (country_code, alias, canonical) VALUES ('DE', 'Saxony', 'Sachsen')`)
	old := locAliasCache
	locAliasCache = newLocationAliasCache(db)
	t.Cleanup(func() { locAliasCache = old })

	strs := I18nStrings{"loc_country": "Country", "loc_region": "Region", "loc_town": "Town"}
	places := pageFacetFixture()
	line := func(f pageFilter) string {
		l := pagePlaces(f, places, strs)
		if l == nil {
			return ""
		}
		var parts []string
		for _, it := range l.Items {
			parts = append(parts, it.Label+"="+strconv.Itoa(it.Count)+"@"+it.Href)
		}
		return l.Heading + ": " + strings.Join(parts, " ")
	}
	for f, want := range map[pageFilter]string{
		{Page: 1}:                                                    "Country: Belgium=1@/?country=BE Germany=6@/?country=DE Netherlands=1@/?country=NL",
		{Page: 1, Country: "DE", Type: "ball"}:                       "Region: Bayern=3@/?country=DE&region=Bayern&type=ball Sachsen=3@/?country=DE&region=Sachsen&type=ball",
		{Page: 1, Country: "DE", Region: "Sachsen"}:                  "Town: Dresden=1@/?country=DE&region=Sachsen&town=Dresden Leipzig=2@/?country=DE&region=Sachsen&town=Leipzig",
		{Page: 1, Country: "NL"}:                                     "Town: Zeist=1@/?country=NL&town=Zeist",
		{Page: 1, Country: "DE", Region: "Sachsen", Town: "Leipzig"}: "",
	} {
		if got := line(f); got != want {
			t.Errorf("%+v:\n got %s\nwant %s", f, got, want)
		}
	}
	if got := rawRegions(places, "DE", "sachsen"); strings.Join(got, ",") != "Sachsen,Saxony" {
		t.Errorf("raw regions = %v", got)
	}
}
