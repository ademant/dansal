package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ademant/dansal/internal/logging"
	"github.com/ademant/dansal/internal/places"
)

// Display mode for screens (#2035): GET /display is a full-screen page for
// an unattended screen in a foyer or at a bar. Everything is set by URL
// parameters (one bookmark per screen); the page rotates through the
// upcoming events, each with a QR code to its page, or pages through them
// as a list. GET /display/events.json returns the same filtered set for the
// page's refresh every 10 minutes.

const (
	displayDefaultDays    = 30
	displayMaxDays        = 365
	displayDefaultSeconds = 20
	displayDefaultRadius  = 30.0
	displayMaxEvents      = 200
	// displayDescWords caps the slide's description (#2105); CSS cuts it
	// to the space the screen has.
	displayDescWords = 500
	// displayMaxNames names per group (musicians, instructors) before
	// "+ N more" (#2105).
	displayMaxNames = 2
)

// displayParams is the parsed URL configuration.
type displayParams struct {
	Orgs      []string
	Tags      []string
	Town      string
	Lat, Lon  float64
	HasCoords bool
	RadiusKm  float64
	Locations []int
	Days      int
	Seconds   int
	Mode      string // rotate | list | timetable
	// Event is the event whose timetable mode=timetable shows (#2104).
	Event int
	Theme string // light | dark | "" (site default)
	// Collection (#2043): a saved collection's slug; its filter is applied
	// by the API, the other parameters narrow it further.
	Collection string
}

func parseDisplayParams(q url.Values) displayParams {
	p := displayParams{
		Orgs:       nonEmpty(q["org"]),
		Tags:       nonEmpty(q["tag"]),
		Town:       strings.TrimSpace(q.Get("town")),
		Collection: strings.TrimSpace(q.Get("collection")),
		RadiusKm:   displayDefaultRadius,
		Days:       displayDefaultDays,
		Seconds:    displayDefaultSeconds,
		Mode:       "rotate",
	}
	if lat, err1 := strconv.ParseFloat(q.Get("lat"), 64); err1 == nil {
		if lon, err2 := strconv.ParseFloat(q.Get("lon"), 64); err2 == nil && math.Abs(lat) <= 90 && math.Abs(lon) <= 180 {
			p.Lat, p.Lon, p.HasCoords = lat, lon, true
		}
	}
	if r, err := strconv.ParseFloat(q.Get("radius"), 64); err == nil && r > 0 {
		p.RadiusKm = min(r, 500)
	}
	for _, v := range q["location"] {
		if id, err := strconv.Atoi(v); err == nil && id > 0 {
			p.Locations = append(p.Locations, id)
		}
	}
	if d, err := strconv.Atoi(q.Get("days")); err == nil && d > 0 {
		p.Days = min(d, displayMaxDays)
	}
	if s, err := strconv.Atoi(q.Get("seconds")); err == nil && s > 0 {
		p.Seconds = max(5, min(s, 600))
	}
	switch q.Get("mode") {
	case "list":
		p.Mode = "list"
	case "timetable":
		if id, err := strconv.Atoi(q.Get("event")); err == nil && id > 0 {
			p.Mode, p.Event = "timetable", id
		}
	}
	switch q.Get("theme") {
	case "light", "dark":
		p.Theme = q.Get("theme")
	}
	return p
}

func nonEmpty(in []string) []string {
	var out []string
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// displayTag is a badge on a slide.
type displayTag struct {
	Name  string `json:"name"`
	Emoji string `json:"emoji,omitempty"`
	Color string `json:"color,omitempty"`
}

// displayItem is one event as the page shows it. URL is absolute: it is
// the QR target, scanned by a phone that knows nothing of this page.
type displayItem struct {
	ID    int    `json:"id"`
	URL   string `json:"url"`
	Title string `json:"title"`
	Day   string `json:"day"`  // "Fr 11.12."
	Time  string `json:"time"` // "20:00–23:30" or a date range
	Venue string `json:"venue,omitempty"`
	// Musicians and Instructors are display lines ("A, B + 2 more"),
	// Description the plain-text description, paragraphs kept (#2105).
	Musicians   string       `json:"musicians,omitempty"`
	Instructors string       `json:"instructors,omitempty"`
	Description string       `json:"description,omitempty"`
	Image       string       `json:"image"`
	Tags        []displayTag `json:"tags,omitempty"`
	Cancelled   bool         `json:"cancelled,omitempty"`
}

// displayNames joins up to displayMaxNames names and summarises the rest
// with the "names_more" string ("+ %d more"), shared with the social images
// (#2105, #2106).
func displayNames(strs I18nStrings, names []string) string {
	var out []string
	for _, n := range names {
		if n = strings.TrimSpace(n); n != "" {
			out = append(out, n)
		}
	}
	if len(out) <= displayMaxNames {
		return strings.Join(out, ", ")
	}
	return strings.Join(out[:displayMaxNames], ", ") + " " + fmt.Sprintf(strs.T("names_more"), len(out)-displayMaxNames)
}

// displayDescription is the description as plain text with its paragraphs
// kept, at most displayDescWords words (#2105).
func displayDescription(md string) string {
	var paras []string
	words := 0
	for _, para := range strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n\n") {
		p := plainTextDesc(para)
		if p == "" {
			continue
		}
		f := strings.Fields(p)
		if words+len(f) > displayDescWords {
			if rest := displayDescWords - words; rest > 0 {
				paras = append(paras, strings.Join(f[:rest], " ")+" …")
			}
			break
		}
		words += len(f)
		paras = append(paras, p)
	}
	return strings.Join(paras, "\n\n")
}

// displayHaversineKm is the great-circle distance between two points.
func displayHaversineKm(lat1, lon1, lat2, lon2 float64) float64 {
	const r = 6371.0
	dLat := (lat2 - lat1) * math.Pi / 180
	dLon := (lon2 - lon1) * math.Pi / 180
	a := math.Sin(dLat/2)*math.Sin(dLat/2) + math.Cos(lat1*math.Pi/180)*math.Cos(lat2*math.Pi/180)*math.Sin(dLon/2)*math.Sin(dLon/2)
	return 2 * r * math.Asin(math.Sqrt(a))
}

// displayResolveTown finds coordinates for ?town=: the local place table
// /search's type-ahead uses, else a known venue in that town.
func displayResolveTown(ctx context.Context, client *DansalClient, d displayDB, town string) (float64, float64, bool) {
	if siteCfg != nil && d.db != nil {
		if countries := siteCfg.PlaceCountries(); len(countries) > 0 {
			if found, err := places.Search(d.db, countries, town, 5); err == nil {
				for _, f := range found {
					if strings.EqualFold(f.Name, town) {
						return f.Lat, f.Lng, true
					}
				}
				if len(found) > 0 {
					return found[0].Lat, found[0].Lng, true
				}
			}
		}
	}
	locs, err := client.GetLocations(ctx)
	if err != nil {
		return 0, 0, false
	}
	var latSum, lonSum float64
	n := 0
	for _, l := range locs {
		if strings.EqualFold(strings.TrimSpace(l.Town), town) && l.Latitude != nil && l.Longitude != nil {
			latSum += *l.Latitude
			lonSum += *l.Longitude
			n++
		}
	}
	if n == 0 {
		return 0, 0, false
	}
	return latSum / float64(n), lonSum / float64(n), true
}

// displayLocationSet expands venue ids with their rooms.
func displayLocationSet(ctx context.Context, client *DansalClient, ids []int) map[int]bool {
	set := map[int]bool{}
	for _, id := range ids {
		set[id] = true
	}
	locs, err := client.GetLocations(ctx)
	if err != nil {
		return set
	}
	var walk func([]Location)
	walk = func(ls []Location) {
		for _, l := range ls {
			if l.ParentID != nil && set[*l.ParentID] {
				set[l.ID] = true
			}
			walk(l.Children)
		}
	}
	walk(locs)
	return set
}

// displayDB carries the web DB for the town lookup (the place table);
// nil in tests without one.
type displayDB struct{ db *sql.DB }

// displayEvents fetches and filters the events for p, soonest first.
func displayEvents(ctx context.Context, client *DansalClient, d displayDB, p displayParams, now time.Time) ([]Event, error) {
	q := url.Values{}
	q.Set("is_published", "true")
	q.Set("end_time_after", strconv.FormatInt(now.Unix(), 10))
	q.Set("start_time_before", strconv.FormatInt(now.Add(time.Duration(p.Days)*24*time.Hour).Unix(), 10))
	q.Set("limit", strconv.Itoa(displayMaxEvents*2))
	q.Set("with_musicians", "true")
	q.Set("with_instructors", "true")
	if len(p.Tags) == 1 {
		q.Set("tag", p.Tags[0])
	}
	if p.Collection != "" {
		q.Set("collection", p.Collection)
	}
	lat, lon, hasCoords := p.Lat, p.Lon, p.HasCoords
	if !hasCoords && p.Town != "" {
		lat, lon, hasCoords = displayResolveTown(ctx, client, d, p.Town)
		if !hasCoords {
			return nil, nil // unknown town: nothing nearby rather than everything
		}
	}
	if hasCoords {
		q.Set("lat", strconv.FormatFloat(lat, 'f', 5, 64))
		q.Set("lon", strconv.FormatFloat(lon, 'f', 5, 64))
		q.Set("radius_km", strconv.FormatFloat(p.RadiusKm, 'f', 1, 64))
	}
	var orgSet map[int]bool
	if len(p.Orgs) > 0 {
		orgs, err := client.GetOrganizations(ctx)
		if err != nil {
			return nil, err
		}
		orgSet = resolveOrgSlugs(orgs, p.Orgs)
		if len(orgSet) == 0 {
			return nil, nil
		}
		if len(orgSet) == 1 {
			for id := range orgSet {
				q.Set("organization_id", strconv.Itoa(id))
			}
		}
	}
	var locSet map[int]bool
	if len(p.Locations) > 0 {
		locSet = displayLocationSet(ctx, client, p.Locations)
		ids := make([]string, 0, len(locSet))
		for id := range locSet {
			ids = append(ids, strconv.Itoa(id))
		}
		sort.Strings(ids)
		q.Set("location_id", strings.Join(ids, ","))
	}
	events, err := client.GetEventsFiltered(ctx, q)
	if errors.Is(err, errNotFound) && p.Collection != "" {
		return nil, nil // unknown collection: an empty screen, like an unknown town
	}
	if err != nil {
		return nil, err
	}
	out := events[:0]
	for _, e := range events {
		if !e.IsPublished || eventIsOver(e.EndTime) {
			continue
		}
		if t, ok := parseTime(e.StartTime); !ok || t.After(now.Add(time.Duration(p.Days)*24*time.Hour)) {
			continue
		}
		if orgSet != nil && (e.OrganizationID == nil || !orgSet[*e.OrganizationID]) {
			continue
		}
		if len(p.Tags) > 0 && !slices.ContainsFunc(p.Tags, func(t string) bool { return slices.Contains(e.Tags, t) }) {
			continue
		}
		if locSet != nil && (e.LocationID == nil || !locSet[*e.LocationID]) {
			continue
		}
		if hasCoords {
			if e.Location == nil || e.Location.Latitude == nil || e.Location.Longitude == nil ||
				displayHaversineKm(lat, lon, *e.Location.Latitude, *e.Location.Longitude) > p.RadiusKm {
				continue
			}
		}
		out = append(out, e)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].StartTime < out[j].StartTime })
	if len(out) > displayMaxEvents {
		out = out[:displayMaxEvents]
	}
	return out, nil
}

// displayItems turns events into what the page draws.
func displayItems(cfg *Config, strs I18nStrings, lang, timeFormat string, events []Event, tags []Tag) []displayItem {
	tagMap := make(map[string]Tag, len(tags))
	for _, t := range tags {
		tagMap[t.Slug] = t
	}
	items := make([]displayItem, 0, len(events))
	for _, e := range events {
		it := displayItem{
			ID:          e.ID,
			URL:         "https://" + cfg.Domain + "/events/" + strconv.Itoa(e.ID),
			Title:       e.Title,
			Description: displayDescription(e.Description),
			Cancelled:   e.IsCancelled,
			Image:       "/api/v1/event-banner/" + strconv.Itoa(e.ID),
		}
		var names []string
		for _, m := range e.Musicians {
			names = append(names, m.Bandname)
		}
		it.Musicians = displayNames(strs, names)
		names = nil
		for _, in := range e.Instructors {
			names = append(names, in.Name)
		}
		it.Instructors = displayNames(strs, names)
		switch {
		case e.ImageURL != "":
			it.Image = e.ImageURL
		case e.SeriesImageURL != "":
			it.Image = e.SeriesImageURL
		}
		if st, ok := parseTime(e.StartTime); ok {
			it.Day = fmt.Sprintf("%s %02d.%02d.", locWeekday(lang, st.Weekday()), st.Day(), int(st.Month()))
			it.Time = fmtClock(timeFormat, st.Hour(), st.Minute())
			if et, ok := parseTime(e.EndTime); ok && et.After(st) {
				if et.Sub(st) > 24*time.Hour {
					// Several days: the start day is already in Day.
					it.Time += " – " + fmt.Sprintf("%s %02d.%02d.", locWeekday(lang, et.Weekday()), et.Day(), int(et.Month()))
				} else {
					it.Time += "–" + fmtClock(timeFormat, et.Hour(), et.Minute())
				}
			}
		}
		if e.Location != nil {
			parts := []string{}
			if e.Location.Location != "" {
				parts = append(parts, e.Location.Location)
			}
			if e.Location.Town != "" && !strings.Contains(e.Location.Location, e.Location.Town) {
				parts = append(parts, e.Location.Town)
			}
			it.Venue = strings.Join(parts, ", ")
		}
		for _, slug := range e.Tags {
			t, ok := tagMap[slug]
			if !ok || t.Category == "level" {
				continue
			}
			it.Tags = append(it.Tags, displayTag{Name: tagLabel(strs, slug, t.Name), Emoji: t.Emoji, Color: t.Color})
		}
		items = append(items, it)
	}
	return items
}

// DisplayPageData is display.html's data (a standalone page, like the
// embeds: no navigation, no cookie notice).
type DisplayPageData struct {
	Lang, Nonce, SiteName, Domain, Theme, Mode string
	Seconds                                    int
	Strings                                    I18nStrings
	Items                                      []displayItem
	FeedURL                                    string // the JSON refresh URL
	// Header above the list (#2100): HeaderImage is the org banner when
	// exactly one org is shown, else HeaderText names the selection.
	HeaderImage, HeaderText string
	// Timetable is mode=timetable's data (#2104), in place of Items.
	Timetable *ttView
	// AppVersion busts the browser cache of display.js (#2096): screens
	// that once got a 404 for it must not keep that cached.
	AppVersion string
	// ManifestURL is this screen's own manifest (#2129), same query.
	ManifestURL string
}

func displayTimeFormat(cfg *Config) string {
	if siteCfg != nil {
		if tf := siteCfg.TimeFormatSite(); tf != "" {
			return tf
		}
	}
	return cfg.timeFormat()
}

func displayLoad(r *http.Request, cfg *Config, d displayDB, client *DansalClient, i18n *I18n) (displayParams, string, []displayItem, error) {
	p := parseDisplayParams(r.URL.Query())
	lang := embedLang(r, i18n)
	events, err := displayEvents(r.Context(), client, d, p, time.Now())
	if err != nil {
		return p, lang, nil, err
	}
	tags, err := client.GetTags(r.Context())
	if err != nil {
		logging.Warnf("display: tags: %v", err)
	}
	return p, lang, displayItems(cfg, i18n.Strings(lang), lang, displayTimeFormat(cfg), events, tags), nil
}

// displayHeader says whose events the screen shows (#2100): one org →
// its banner, else its name; otherwise the collection's name, the town or
// the venue; "" when nothing identifies the selection.
func displayHeader(ctx context.Context, client *DansalClient, p displayParams) (image, text string) {
	if len(p.Orgs) > 0 {
		if orgs, err := client.GetOrganizations(ctx); err == nil {
			set := resolveOrgSlugs(orgs, p.Orgs)
			var names []string
			for _, o := range orgs {
				if set[o.ID] {
					if len(set) == 1 && o.ImageURL != "" {
						return o.ImageURL, o.Name
					}
					names = append(names, o.Name)
				}
			}
			if len(names) > 0 && len(names) <= 3 {
				return "", strings.Join(names, " · ")
			}
		}
	}
	if p.Collection != "" {
		if c, err := client.GetCollection(ctx, p.Collection); err == nil && c.Name != "" {
			return "", c.Name
		}
	}
	if p.Town != "" {
		return "", p.Town
	}
	if len(p.Locations) == 1 {
		if locs, err := client.GetLocations(ctx); err == nil {
			var find func([]Location) string
			find = func(ls []Location) string {
				for _, l := range ls {
					if l.ID == p.Locations[0] {
						return l.Location
					}
					if n := find(l.Children); n != "" {
						return n
					}
				}
				return ""
			}
			return "", find(locs)
		}
	}
	return "", ""
}

// displayTimetable loads mode=timetable's data: the event's timetable days
// from today on (#2104). nil when the event isn't published or has no
// timetable.
func displayTimetable(r *http.Request, cfg *Config, client *DansalClient, i18n *I18n, p displayParams) (*ttView, error) {
	e, err := client.GetEvent(r.Context(), p.Event)
	if errors.Is(err, errNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !e.IsPublished {
		return nil, nil
	}
	lang := embedLang(r, i18n)
	v := &ttView{Title: e.Title, Days: buildTTDays(e, lang, cfg.Domain, i18n.Strings(lang).T("evt_timetable_other_room"), time.Now(), true)}
	if v.Days == nil {
		v.Days = []ttViewDay{}
	}
	return v, nil
}

// displayHandler serves GET /display.
func displayHandler(cfg *Config, tmpls *Templates, d displayDB, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Robots-Tag", "noindex, nofollow")
		var (
			p     = parseDisplayParams(r.URL.Query())
			lang  = embedLang(r, i18n)
			items []displayItem
			tt    *ttView
			err   error
		)
		if p.Mode == "timetable" {
			tt, err = displayTimetable(r, cfg, client, i18n, p)
			if err == nil && tt == nil {
				http.NotFound(w, r)
				return
			}
		} else {
			p, lang, items, err = displayLoad(r, cfg, d, client, i18n)
		}
		if err != nil {
			logHTTPError(w, r, err, "could not load events", http.StatusBadGateway)
			return
		}
		theme := p.Theme
		if theme == "" && cfg.DarkMode != "auto" {
			theme = cfg.DarkMode
		}
		var hImg, hText string
		switch p.Mode {
		case "list":
			hImg, hText = displayHeader(r.Context(), client, p)
		case "timetable":
			hText = tt.Title
		}
		feed := url.URL{Path: "/display/events.json", RawQuery: r.URL.RawQuery}
		w.Header().Set("Cache-Control", "no-store")
		renderEmbed(w, tmpls.display, DisplayPageData{
			Lang:        lang,
			Nonce:       nonceFromRequest(r),
			SiteName:    embedSiteName(cfg),
			Domain:      cfg.Domain,
			Theme:       theme,
			Mode:        p.Mode,
			Seconds:     p.Seconds,
			Strings:     i18n.Strings(lang),
			Items:       items,
			FeedURL:     feed.String(),
			AppVersion:  Version,
			HeaderImage: hImg,
			HeaderText:  hText,
			Timetable:   tt,
			ManifestURL: (&url.URL{Path: "/display/manifest.json", RawQuery: r.URL.RawQuery}).String(),
		})
	}
}

// displayManifest is the web app manifest of one configured screen (#2129).
type displayManifest struct {
	Name            string         `json:"name"`
	ShortName       string         `json:"short_name"`
	ID              string         `json:"id"`
	StartURL        string         `json:"start_url"`
	Scope           string         `json:"scope"`
	Display         string         `json:"display"`
	DisplayOverride []string       `json:"display_override"`
	Orientation     string         `json:"orientation"`
	ThemeColor      string         `json:"theme_color"`
	BackgroundColor string         `json:"background_color"`
	Icons           []manifestIcon `json:"icons"`
}

type manifestIcon struct {
	Src   string `json:"src"`
	Type  string `json:"type"`
	Sizes string `json:"sizes"`
}

// displayManifestHandler serves GET /display/manifest.json (#2129): opening
// the installed app goes straight to /display with the screen's own query,
// full screen and without a tap, which Android browsers otherwise can't do.
// The id is that start URL, so differently configured screens install as
// separate apps. The query is kept as it came; start_url is always a
// same-origin path under /display.
func displayManifestHandler(cfg *Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := (&url.URL{Path: "/display", RawQuery: r.URL.RawQuery}).String()
		name := effectiveSiteName(cfg)
		m := displayManifest{
			Name:            name + " – Display",
			ShortName:       name,
			ID:              start,
			StartURL:        start,
			Scope:           "/display",
			Display:         "fullscreen",
			DisplayOverride: []string{"fullscreen", "standalone"},
			Orientation:     "any",
			ThemeColor:      "#1a6eb5",
			BackgroundColor: "#0e1014",
			Icons: []manifestIcon{
				{Src: "/favicon.svg", Type: "image/svg+xml", Sizes: "any"},
				{Src: "/icon-192.png", Type: "image/png", Sizes: "192x192"},
				{Src: "/icon-512.png", Type: "image/png", Sizes: "512x512"},
			},
		}
		w.Header().Set("Content-Type", "application/manifest+json")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.Header().Set("X-Robots-Tag", "noindex")
		json.NewEncoder(w).Encode(m)
	}
}

// displayEventsHandler serves GET /display/events.json: the same filtered
// set, for the page's periodic refresh.
func displayEventsHandler(cfg *Config, d displayDB, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Robots-Tag", "noindex")
		var out any
		if p := parseDisplayParams(r.URL.Query()); p.Mode == "timetable" {
			tt, err := displayTimetable(r, cfg, client, i18n, p)
			if err != nil {
				logHTTPError(w, r, err, "could not load timetable", http.StatusBadGateway)
				return
			}
			if tt == nil {
				http.NotFound(w, r)
				return
			}
			out = tt
		} else {
			_, _, items, err := displayLoad(r, cfg, d, client, i18n)
			if err != nil {
				logHTTPError(w, r, err, "could not load events", http.StatusBadGateway)
				return
			}
			out = items
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=120")
		json.NewEncoder(w).Encode(out)
	}
}
