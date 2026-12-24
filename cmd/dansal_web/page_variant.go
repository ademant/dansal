package main

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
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
	Town       string
	Tag        string
	Musician   int
	Instructor int
	Workshop   bool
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
	if t := strings.TrimSpace(q.Get("town")); t != "" && len(t) <= 80 {
		f.Town = t
	}
	if t := strings.TrimSpace(q.Get("tag")); pageTagRe.MatchString(t) {
		f.Tag = t
	}
	if n, err := strconv.Atoi(q.Get("musician")); err == nil && n > 0 {
		f.Musician = n
	}
	if n, err := strconv.Atoi(q.Get("instructor")); err == nil && n > 0 {
		f.Instructor = n
	}
	f.Workshop = q.Get("workshop") == "1"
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
	if f.Town != "" {
		v.Set("town", f.Town)
	}
	if f.Tag != "" {
		v.Set("tag", f.Tag)
	}
	if f.Musician > 0 {
		v.Set("musician", strconv.Itoa(f.Musician))
	}
	if f.Instructor > 0 {
		v.Set("instructor", strconv.Itoa(f.Instructor))
	}
	if f.Workshop {
		v.Set("workshop", "1")
	}
	return v
}

// with returns the list URL for f with one filter changed ("" clears it).
func (f pageFilter) with(key, val string) string {
	v := f.values()
	if val == "" {
		v.Del(key)
	} else {
		v.Set(key, val)
	}
	if e := v.Encode(); e != "" {
		return "/?" + e
	}
	return "/"
}

// apiParams is the API query for f. The workshop filter is applied to the
// result (several tags count), the rest by the API.
func (f pageFilter) apiParams(now time.Time) url.Values {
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
	if f.Town != "" {
		p.Set("town", f.Town)
	}
	if f.Tag != "" {
		p.Set("tag", f.Tag)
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

type pageMonth struct {
	Label string
	Rows  []pageRow
}

// PageListData is the data of templates/page/index.html.
type PageListData struct {
	Past        bool
	UpcomingURL string
	PastURL     string
	WorkshopURL string // toggles the workshop filter
	Workshop    bool
	Active      []pageLink // active filters, Href clears one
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

// buildPageList turns the API result into the month-grouped rows.
func buildPageList(f pageFilter, events []Event, total int, tagMap map[string]Tag, strs I18nStrings, lang, timeFormat, mainBase string) PageListData {
	d := PageListData{
		Past:        f.Past,
		Workshop:    f.Workshop,
		MainURL:     mainBase + "/",
		MainHost:    strings.TrimPrefix(strings.TrimPrefix(mainBase, "https://"), "http://"),
		FeedURL:     mainBase + "/feed/events.ics",
		UpcomingURL: f.with("when", ""),
		PastURL:     f.with("when", "past"),
	}
	if f.Workshop {
		d.WorkshopURL = f.with("workshop", "")
	} else {
		d.WorkshopURL = f.with("workshop", "1")
	}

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
		if f.Workshop && !isWorkshopEvent(ev.Tags) {
			continue
		}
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
			if l.Town != "" {
				row.Town = &pageLink{Label: l.Town, Href: f.with("town", l.Town)}
			}
			if l.CountryCode != "" {
				label := l.Country
				if label == "" {
					label = l.CountryCode
				}
				row.Country = &pageLink{Label: label, Href: f.with("country", strings.ToUpper(l.CountryCode))}
				if strings.EqualFold(l.CountryCode, f.Country) {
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
		if countryName == "" {
			countryName = f.Country
		}
		d.Active = append(d.Active, pageLink{Label: countryName, Href: f.with("country", "")})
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
	var (
		events []Event
		total  int
		tagMap map[string]Tag
	)
	err := fetchParallel(
		func() error {
			var err error
			events, total, err = client.GetEventsFilteredWithTotal(r.Context(), f.apiParams(time.Now()))
			return err
		},
		func() error { tagMap = pageTagMap(r.Context(), client); return nil },
	)
	if err != nil {
		logHTTPError(w, r, err, "could not load events", http.StatusBadGateway)
		return
	}
	lang := i18n.detectLang(r)
	strs := i18n.Strings(lang)
	title := strs.T("events_title")
	if f.Past {
		title = strs.T("city_past_events")
	}
	timeFormat := cfg.timeFormat()
	if tf := siteCfg.TimeFormatSite(); tf != "" {
		timeFormat = tf
	}
	data := buildPageList(f, events, total, tagMap, strs, lang, timeFormat, cfg.publicBaseURL())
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
