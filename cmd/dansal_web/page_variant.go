package main

import (
	"cmp"
	"context"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

// The "page" ui variant (#2314): a plain, dense, server-rendered event list
// for a second domain (balfolk.page). Only "/" is served there; every other
// path is a 301 to the same path on the main domain (v1), so event, venue
// and band pages, login and feeds exist once. Filters are plain links.

// pageListLimit caps the rows per page; ?page=N pages through the rest.
const pageListLimit = 300

// pageVariantPaths are the paths a page-variant domain serves itself.
var pageVariantPaths = map[string]bool{
	"/": true, "/robots.txt": true, "/favicon.svg": true,
	"/favicon.ico": true, "/apple-touch-icon.png": true,
}

// pageVariantGuard redirects every request on a page-variant domain that is
// not in pageVariantPaths to the main domain.
func pageVariantGuard(cfg *Config) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if variantForRequest(r) == variantPage && !pageVariantPaths[r.URL.Path] {
				http.Redirect(w, r, cfg.publicBaseURL()+r.URL.RequestURI(), http.StatusMovedPermanently)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// pageFilter is the parsed query of the list page.
type pageFilter struct {
	Past       bool
	Country    string // ISO code, upper case
	Region     string // canonical region name (#2363)
	Town       string
	Tag        string
	Type       string // format group key from homeGroups (#2362)
	Musician   int
	Instructor int
	Page       int // 1-based
}

var (
	pageCountryRe = regexp.MustCompile(`^[A-Z]{2}$`)
	pageTagRe     = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)
)

// parsePageFilter reads the list filters; invalid values are dropped.
func parsePageFilter(q url.Values) pageFilter {
	f := pageFilter{Page: 1}
	f.Past = q.Get("when") == "past"
	if c := strings.ToUpper(strings.TrimSpace(q.Get("country"))); pageCountryRe.MatchString(c) {
		f.Country = c
	}
	if t := strings.TrimSpace(q.Get("region")); t != "" && len(t) <= 80 && f.Country != "" {
		f.Region = t
	}
	if t := strings.TrimSpace(q.Get("town")); t != "" && len(t) <= 80 {
		f.Town = t
	}
	if t := strings.TrimSpace(q.Get("tag")); pageTagRe.MatchString(t) {
		f.Tag = t
	}
	// A type and a single tag exclude each other; the tag is more specific.
	// workshop=1 is the old form of type=workshop.
	if t := strings.TrimSpace(q.Get("type")); pageTagRe.MatchString(t) && f.Tag == "" {
		f.Type = t
	} else if q.Get("workshop") == "1" && f.Tag == "" {
		f.Type = "workshop"
	}
	if n, err := strconv.Atoi(q.Get("musician")); err == nil && n > 0 {
		f.Musician = n
	}
	if n, err := strconv.Atoi(q.Get("instructor")); err == nil && n > 0 {
		f.Instructor = n
	}
	if n, err := strconv.Atoi(q.Get("page")); err == nil && n > 1 && n <= 100 {
		f.Page = n
	}
	return f
}

// values is the filter as a query, without the page number.
func (f pageFilter) values() url.Values {
	v := url.Values{}
	if f.Past {
		v.Set("when", "past")
	}
	if f.Country != "" {
		v.Set("country", f.Country)
	}
	if f.Region != "" {
		v.Set("region", f.Region)
	}
	if f.Town != "" {
		v.Set("town", f.Town)
	}
	if f.Tag != "" {
		v.Set("tag", f.Tag)
	}
	if f.Type != "" {
		v.Set("type", f.Type)
	}
	if f.Musician > 0 {
		v.Set("musician", strconv.Itoa(f.Musician))
	}
	if f.Instructor > 0 {
		v.Set("instructor", strconv.Itoa(f.Instructor))
	}
	return v
}

// with returns the list URL for f with one filter changed ("" clears it).
// A place level resets the levels below it (country → region → town), and
// tag and type replace each other.
func (f pageFilter) with(key, val string) string {
	v := f.values()
	switch key {
	case "country":
		v.Del("region")
		v.Del("town")
	case "region":
		v.Del("town")
	case "tag":
		v.Del("type")
	case "type":
		v.Del("tag")
	}
	if val == "" {
		v.Del(key)
	} else {
		v.Set(key, val)
	}
	return pageURL(v)
}

// place returns the list URL with the whole place set at once (a row's
// town link carries its country and region too).
func (f pageFilter) place(country, region, town string) string {
	v := f.values()
	for k, val := range map[string]string{"country": country, "region": region, "town": town} {
		if val == "" {
			v.Del(k)
		} else {
			v.Set(k, val)
		}
	}
	return pageURL(v)
}

func pageURL(v url.Values) string {
	if e := v.Encode(); e != "" {
		return "/?" + e
	}
	return "/"
}

// apiParams is the API query for f. typeTags are the tags of f.Type, any
// of which matches (#2362); rawRegions the stored spellings of f.Region
// (#2363), f.Region itself when none are known.
func (f pageFilter) apiParams(now time.Time, typeTags, rawRegions []string) url.Values {
	p := url.Values{}
	p.Set("is_published", "true")
	p.Set("with_musicians", "true")
	p.Set("with_instructors", "true")
	p.Set("limit", strconv.Itoa(pageListLimit))
	p.Set("offset", strconv.Itoa((f.Page-1)*pageListLimit))
	if f.Past {
		p.Set("include_past", "true")
		p.Set("end_time_before", strconv.FormatInt(now.Unix(), 10))
		p.Set("order", "desc")
	}
	if f.Country != "" {
		p.Set("country", f.Country)
	}
	if f.Region != "" {
		if len(rawRegions) == 0 {
			rawRegions = []string{f.Region}
		}
		p.Set("region", strings.Join(rawRegions, ","))
	}
	if f.Town != "" {
		p.Set("town", f.Town)
	}
	if f.Tag != "" {
		p.Set("tag", f.Tag)
	} else if len(typeTags) > 0 {
		p.Set("tag", strings.Join(typeTags, ","))
	}
	if f.Musician > 0 {
		p.Set("musician_id", strconv.Itoa(f.Musician))
	}
	if f.Instructor > 0 {
		p.Set("instructor_id", strconv.Itoa(f.Instructor))
	}
	return p
}

// pageLink is a filter link in a row or in the active-filter line.
type pageLink struct {
	Label string
	Href  string
	Class string // chip class for tags ("" = plain)
}

type pageRow struct {
	Date      string // "Sat 26" or "Sat 26 – Thu 31 Dec"
	Time      string // "20:00–23:30", "" for multi-day
	MultiDay  bool
	Title     string
	Href      string // origin page, else the main domain's event page
	External  bool
	Cancelled bool
	Town      *pageLink
	Country   *pageLink
	Price     string
	Workshop  bool
	Tags      []pageLink
	Bands     []pageLink
	// Instructors are the event's assigned teachers (#2316).
	Instructors []pageLink
}

// pageNavLink is a format button (#2362).
type pageNavLink struct {
	Label   string
	Href    string
	Current bool
}

// pagePlace is one choice of the place drill-down (#2363).
type pagePlace struct {
	Label string
	Href  string
	Count int
}

// pagePlaceLine is the drill-down's current level: countries, the regions
// of the chosen country, or the towns of the chosen region.
type pagePlaceLine struct {
	Heading string
	Items   []pagePlace
}

type pageMonth struct {
	Label string
	Rows  []pageRow
}

// PageListData is the data of templates/page/index.html.
type PageListData struct {
	Past        bool
	UpcomingURL string
	PastURL     string
	Types       []pageNavLink  // format buttons (#2362)
	Places      *pagePlaceLine // place drill-down (#2363)
	Active      []pageLink     // active filters, Href clears one
	Months      []pageMonth
	MoreURL     string
	MainURL     string // main domain
	MainHost    string
	FeedURL     string
	TagCSS      []pageTagCSS
}

type pageTagCSS struct {
	Class string
	Color string
}

var pageColorRe = regexp.MustCompile(`^#[0-9a-fA-F]{3,8}$`)

// workshopTags are the tags shown as the workshop marker.
var workshopTags = []string{"workshop", "dance-workshop", "musician-workshop", "music-course"}

func isWorkshopEvent(tags []string) bool { return tagsAnyOf(tags, workshopTags) }

// buildPageList turns the API result into the month-grouped rows. places
// are the facet counts for the drill-down (nil: no drill-down).
func buildPageList(f pageFilter, events []Event, total int, tagMap map[string]Tag, places []EventPlaceFacet, strs I18nStrings, lang, timeFormat, mainBase string) PageListData {
	d := PageListData{
		Past:        f.Past,
		MainURL:     mainBase + "/",
		MainHost:    strings.TrimPrefix(strings.TrimPrefix(mainBase, "https://"), "http://"),
		FeedURL:     mainBase + "/feed/events.ics",
		UpcomingURL: f.with("when", ""),
		PastURL:     f.with("when", "past"),
	}
	groups := homeGroups(strs, tagMap)
	var typeLabel string
	for _, g := range groups {
		cur := g.Key == f.Type
		href := f.with("type", g.Key)
		if cur {
			href = f.with("type", "")
			typeLabel = g.Emoji + " " + g.Label
		}
		d.Types = append(d.Types, pageNavLink{Label: g.Emoji + " " + g.Label, Href: href, Current: cur})
	}
	d.Places = pagePlaces(f, places, strs)

	usedTags := map[string]bool{}
	tagLink := func(slug string) pageLink {
		usedTags[slug] = true
		name := slug
		if t, ok := tagMap[slug]; ok {
			name = t.Name
		}
		return pageLink{Label: tagLabel(strs, slug, name), Href: f.with("tag", slug), Class: "t-" + slug}
	}

	var countryName, musicianName, instructorName string
	for _, ev := range events {
		row := pageRow{
			Title:     ev.Title,
			Cancelled: ev.IsCancelled,
			Workshop:  isWorkshopEvent(ev.Tags),
			Price:     pagePrice(ev.Pricing, strs),
		}
		if isHTTPURL(ev.URL) {
			row.Href, row.External = ev.URL, true
		} else {
			row.Href = mainBase + "/events/" + strconv.Itoa(ev.ID)
		}
		row.Date, row.Time, row.MultiDay = pageWhen(ev.StartTime, ev.EndTime, lang, timeFormat)
		if l := ev.Location; l != nil {
			cc := strings.ToUpper(l.CountryCode)
			region := ""
			if cc != "" {
				region = l.DisplayRegion()
			}
			if l.Town != "" {
				row.Town = &pageLink{Label: l.Town, Href: f.place(cc, region, l.Town)}
			}
			if cc != "" {
				label := cmp.Or(l.DisplayCountry(), cc)
				row.Country = &pageLink{Label: label, Href: f.place(cc, "", "")}
				if cc == f.Country {
					countryName = label
				}
			}
		}
		tags := append([]string(nil), ev.Tags...)
		sort.SliceStable(tags, func(i, j int) bool { return tagMap[tags[i]].SortOrder < tagMap[tags[j]].SortOrder })
		for _, slug := range tags {
			if pageTagRe.MatchString(slug) {
				row.Tags = append(row.Tags, tagLink(slug))
			}
		}
		for _, m := range ev.Musicians {
			name := m.Bandname
			if name == "" {
				continue
			}
			row.Bands = append(row.Bands, pageLink{Label: name, Href: f.with("musician", strconv.Itoa(m.ID))})
			if m.ID == f.Musician {
				musicianName = name
			}
		}
		for _, in := range ev.Instructors {
			if in.Name == "" {
				continue
			}
			row.Instructors = append(row.Instructors, pageLink{Label: in.Name, Href: f.with("instructor", strconv.Itoa(in.ID))})
			if in.ID == f.Instructor {
				instructorName = in.Name
			}
		}
		label := ""
		if t, ok := parseTime(ev.StartTime); ok {
			label = pageMonthLabel(t, lang)
		}
		if n := len(d.Months); n == 0 || d.Months[n-1].Label != label {
			d.Months = append(d.Months, pageMonth{Label: label})
		}
		m := &d.Months[len(d.Months)-1]
		m.Rows = append(m.Rows, row)
	}

	// Active filters, each with a link that clears it.
	if f.Country != "" {
		if n := facetCountryName(places, f.Country); n != "" {
			countryName = n
		}
		if countryName == "" {
			countryName = f.Country
		}
		d.Active = append(d.Active, pageLink{Label: countryName, Href: f.with("country", "")})
	}
	if f.Region != "" {
		d.Active = append(d.Active, pageLink{Label: f.Region, Href: f.with("region", "")})
	}
	if f.Town != "" {
		d.Active = append(d.Active, pageLink{Label: f.Town, Href: f.with("town", "")})
	}
	if f.Tag != "" {
		name := f.Tag
		if t, ok := tagMap[f.Tag]; ok {
			name = t.Name
		}
		d.Active = append(d.Active, pageLink{Label: tagLabel(strs, f.Tag, name), Href: f.with("tag", "")})
	}
	if typeLabel != "" {
		d.Active = append(d.Active, pageLink{Label: typeLabel, Href: f.with("type", "")})
	}
	if f.Musician > 0 {
		if musicianName == "" {
			musicianName = "#" + strconv.Itoa(f.Musician)
		}
		d.Active = append(d.Active, pageLink{Label: musicianName, Href: f.with("musician", "")})
	}
	if f.Instructor > 0 {
		if instructorName == "" {
			instructorName = "#" + strconv.Itoa(f.Instructor)
		}
		d.Active = append(d.Active, pageLink{Label: instructorName, Href: f.with("instructor", "")})
	}

	if total > f.Page*pageListLimit && f.Page < 100 {
		v := f.values()
		v.Set("page", strconv.Itoa(f.Page+1))
		d.MoreURL = "/?" + v.Encode()
	}

	slugs := make([]string, 0, len(usedTags))
	for s := range usedTags {
		slugs = append(slugs, s)
	}
	sort.Strings(slugs)
	for _, s := range slugs {
		if c := tagMap[s].Color; pageColorRe.MatchString(c) {
			d.TagCSS = append(d.TagCSS, pageTagCSS{Class: "t-" + s, Color: c})
		}
	}
	return d
}

// typeTags returns the tags of the format group key, nil if unknown.
func typeTags(key string, strs I18nStrings, tagMap map[string]Tag) []string {
	for _, g := range homeGroups(strs, tagMap) {
		if g.Key == key {
			return g.Members
		}
	}
	return nil
}

// facetCountryName is the display name of a country code from the facets.
func facetCountryName(places []EventPlaceFacet, cc string) string {
	for _, p := range places {
		if p.CountryCode == cc && p.Country != "" {
			return canonicalCountry(p.Country)
		}
	}
	return ""
}

// rawRegions returns the stored region spellings in country cc whose
// canonical name is region (#2363), so the API filter catches them all.
func rawRegions(places []EventPlaceFacet, cc, region string) []string {
	var out []string
	seen := map[string]bool{}
	for _, p := range places {
		if p.CountryCode != cc || p.Region == "" || seen[p.Region] {
			continue
		}
		if strings.EqualFold(canonicalRegion(p.Region, cc), region) {
			seen[p.Region] = true
			out = append(out, p.Region)
		}
	}
	sort.Strings(out)
	return out
}

// pagePlaces builds the drill-down line for f (#2363): the countries, the
// chosen country's regions (spellings merged by canonicalRegion; a country
// without any region data lists its towns), or the chosen region's towns.
// Nothing once a town is chosen. places must not be filtered by place.
func pagePlaces(f pageFilter, places []EventPlaceFacet, strs I18nStrings) *pagePlaceLine {
	if len(places) == 0 || f.Town != "" {
		return nil
	}
	type agg struct {
		label string
		value string
		count int
	}
	counts := map[string]*agg{}
	add := func(key, label, value string, n int) {
		a, ok := counts[key]
		if !ok {
			a = &agg{label: label, value: value}
			counts[key] = a
		}
		a.count += n
	}
	var heading, param string
	switch {
	case f.Country == "":
		heading, param = strs.T("loc_country"), "country"
		for _, p := range places {
			add(p.CountryCode, cmp.Or(canonicalCountry(p.Country), p.CountryCode), p.CountryCode, p.Count)
		}
	case f.Region == "":
		heading, param = strs.T("loc_region"), "region"
		for _, p := range places {
			if p.CountryCode == f.Country && p.Region != "" {
				name := canonicalRegion(p.Region, p.CountryCode)
				add(strings.ToLower(name), name, name, p.Count)
			}
		}
		if len(counts) == 0 { // no region data: towns of the country
			heading, param = strs.T("loc_town"), "town"
			for _, p := range places {
				if p.CountryCode == f.Country && p.Town != "" {
					add(strings.ToLower(p.Town), p.Town, p.Town, p.Count)
				}
			}
		}
	default:
		heading, param = strs.T("loc_town"), "town"
		for _, p := range places {
			if p.CountryCode == f.Country && p.Town != "" && strings.EqualFold(canonicalRegion(p.Region, p.CountryCode), f.Region) {
				add(strings.ToLower(p.Town), p.Town, p.Town, p.Count)
			}
		}
	}
	if len(counts) == 0 {
		return nil
	}
	line := &pagePlaceLine{Heading: heading}
	for _, a := range counts {
		line.Items = append(line.Items, pagePlace{Label: a.label, Href: f.with(param, a.value), Count: a.count})
	}
	sort.Slice(line.Items, func(i, j int) bool {
		return strings.ToLower(line.Items[i].Label) < strings.ToLower(line.Items[j].Label)
	})
	return line
}

// pageWhen formats the date column. A multi-day event shows its date span;
// an end before 05:00 on the next day still counts as one day (isoEndDate).
func pageWhen(start, end, lang, timeFormat string) (date, clock string, multiDay bool) {
	st, ok := parseTime(start)
	if !ok {
		return start, "", false
	}
	date = locWeekday(lang, st.Weekday()) + " " + strconv.Itoa(st.Day())
	et, ok := parseTime(end)
	if !ok {
		return date, fmtClock(timeFormat, st.Hour(), st.Minute()), false
	}
	endDay := et
	if et.Hour() < 5 && et.Format("2006-01-02") != st.Format("2006-01-02") {
		endDay = et.Add(-24 * time.Hour)
	}
	if endDay.Format("2006-01-02") != st.Format("2006-01-02") {
		date += " – " + locWeekday(lang, endDay.Weekday()) + " " + strconv.Itoa(endDay.Day()) + " " + locMonth(lang, endDay.Month())
		return date, "", true
	}
	return date, fmtClock(timeFormat, st.Hour(), st.Minute()) + "–" + fmtClock(timeFormat, et.Hour(), et.Minute()), false
}

func pageMonthLabel(t time.Time, lang string) string {
	return locMonth(lang, t.Month()) + " " + strconv.Itoa(t.Year())
}

// pagePrice is the short admission text: "free", "by donation", "12 €",
// "8–15 €".
func pagePrice(p *Pricing, strs I18nStrings) string {
	if p == nil {
		return ""
	}
	cur := p.Currency
	if cur == "" {
		cur = "€"
	}
	amount := func(a float64) string { return strconv.FormatFloat(a, 'f', -1, 64) }
	switch p.Type {
	case "free":
		return strs.T("evt_free")
	case "donation":
		if p.Amount > 0 {
			return "ca. " + amount(p.Amount) + " " + cur
		}
		return strs.T("evt_donation")
	case "single":
		if p.Amount > 0 {
			return amount(p.Amount) + " " + cur
		}
	case "multiple":
		lo, hi := 0.0, 0.0
		for i, pr := range p.Prices {
			if i == 0 || pr.Amount < lo {
				lo = pr.Amount
			}
			if pr.Amount > hi {
				hi = pr.Amount
			}
		}
		switch {
		case len(p.Prices) == 0:
		case lo == hi:
			return amount(lo) + " " + cur
		default:
			return amount(lo) + "–" + amount(hi) + " " + cur
		}
	}
	return ""
}

// pageIndex serves "/" on a page-variant domain.
func pageIndex(w http.ResponseWriter, r *http.Request, cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) {
	f := parsePageFilter(r.URL.Query())
	lang := i18n.detectLang(r)
	strs := i18n.Strings(lang)
	tagMap := pageTagMap(r.Context(), client)
	var types []string
	if f.Type != "" {
		if types = typeTags(f.Type, strs, tagMap); types == nil {
			f.Type = "" // unknown group
		}
	}
	now := time.Now()
	var (
		events []Event
		total  int
		places []EventPlaceFacet
	)
	// The facets ignore the place filters: the drill-down needs the whole
	// tree, and a region's stored spellings come from it.
	loadPlaces := func() error {
		fp := f
		fp.Country, fp.Region, fp.Town = "", "", ""
		var err error
		if places, err = client.GetEventFacets(r.Context(), fp.apiParams(now, types, nil)); err != nil {
			logging.Warnf("page variant: facets: %v", err)
			places = nil
		}
		return nil
	}
	loadEvents := func() error {
		var err error
		events, total, err = client.GetEventsFilteredWithTotal(r.Context(), f.apiParams(now, types, rawRegions(places, f.Country, f.Region)))
		return err
	}
	var err error
	if f.Region == "" {
		err = fetchParallel(loadPlaces, loadEvents)
	} else {
		loadPlaces()
		err = loadEvents()
	}
	if err != nil {
		logHTTPError(w, r, err, "could not load events", http.StatusBadGateway)
		return
	}
	title := strs.T("events_title")
	if f.Past {
		title = strs.T("city_past_events")
	}
	timeFormat := cfg.timeFormat()
	if tf := siteCfg.TimeFormatSite(); tf != "" {
		timeFormat = tf
	}
	data := buildPageList(f, events, total, tagMap, places, strs, lang, timeFormat, cfg.publicBaseURL())
	td := tmplData(r, cfg, i18n, title, data)
	// The list is this domain's own page, not a copy of the main one.
	td.CanonicalURL = cfg.requestBaseURL(r) + "/"
	renderTemplate(w, tmpls.page(r, "index"), td)
}

func pageTagMap(ctx context.Context, client *DansalClient) map[string]Tag {
	m, err := client.GetTagMap(ctx)
	if err != nil {
		return map[string]Tag{}
	}
	return m
}
