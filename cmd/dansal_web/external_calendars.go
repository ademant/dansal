package main

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ademant/dansal/internal/logging"
	"golang.org/x/text/language"
	"golang.org/x/text/language/display"
)

// Calendars abroad (#2392): feeds from other countries are deliberately not
// imported, but their next dates are listed on the home page, per country,
// collapsed. Fetched once a day through the API's preview endpoint (parser
// and duplicate check, shared with the map overlay), kept in memory only,
// never written to a DB, and kept out of JSON-LD, sitemap, search, feeds,
// ActivityPub, counts, filters and the map.

// ExternalCalendar is one entry of web.yaml external_calendars.
type ExternalCalendar struct {
	Name    string   `yaml:"name"`     // shown as the source, e.g. "AMTA"
	Country string   `yaml:"country"`  // ISO 3166-1 alpha-2, e.g. "FR"
	Lang    string   `yaml:"lang"`     // language of its titles, e.g. "fr"
	FeedURL string   `yaml:"feed_url"` // the feed the preview endpoint reads
	Type    string   `yaml:"type"`     // fetch type, e.g. "ical" (default) or "json"
	SiteURL string   `yaml:"site_url"` // "All dates" link, and the link of events without their own URL
	Include []string `yaml:"include"`  // keep only titles containing one of these (case-insensitive)
	Exclude []string `yaml:"exclude"`  // drop titles containing one of these
}

// valid: the fields the section can't do without.
func (c ExternalCalendar) valid() bool {
	return c.Name != "" && len(c.Country) == 2 && isHTTPURL(c.FeedURL) && isHTTPURL(c.SiteURL)
}

// keepTitle applies include/exclude.
func (c ExternalCalendar) keepTitle(title string) bool {
	t := strings.ToLower(title)
	for _, x := range c.Exclude {
		if x = strings.ToLower(strings.TrimSpace(x)); x != "" && strings.Contains(t, x) {
			return false
		}
	}
	if len(c.Include) == 0 {
		return true
	}
	for _, x := range c.Include {
		if x = strings.ToLower(strings.TrimSpace(x)); x != "" && strings.Contains(t, x) {
			return true
		}
	}
	return false
}

// extCalEvent is one listed date.
type extCalEvent struct {
	Title, Start, Place, URL string
	start, end               time.Time
}

// externalKeepFor is how long a source's last good result survives failed
// runs (#2392): three daily runs. The map overlay uses it too.
const externalKeepFor = 72 * time.Hour

// sourceCache keeps each external source's last good result (#2392).
type sourceCache[T any] struct {
	mu sync.RWMutex
	m  map[string]cachedResult[T]
}

type cachedResult[T any] struct {
	items []T
	at    time.Time
}

// update stores a good result; a failed one (err != nil) keeps the old.
func (c *sourceCache[T]) update(key string, items []T, err error, now time.Time) {
	if err != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]cachedResult[T]{}
	}
	c.m[key] = cachedResult[T]{items: items, at: now}
}

// get returns key's result unless it is older than externalKeepFor.
func (c *sourceCache[T]) get(key string, now time.Time) []T {
	c.mu.RLock()
	defer c.mu.RUnlock()
	r, ok := c.m[key]
	if !ok || now.Sub(r.at) > externalKeepFor {
		return nil
	}
	return r.items
}

var extCalCache sourceCache[extCalEvent]

// startExternalCalendars refreshes the calendars at start and once a day.
// No-op without calendars or without the overlay's API key.
func startExternalCalendars(cfg *Config, client *DansalClient) {
	if len(cfg.ExternalCalendars) == 0 || cfg.ExternalOverlayAPIKey == "" {
		return
	}
	refreshExternalCalendars(cfg, client, time.Now())
	ticker := time.NewTicker(24 * time.Hour)
	for range ticker.C {
		refreshExternalCalendars(cfg, client, time.Now())
	}
}

// refreshExternalCalendars fetches every calendar in turn.
func refreshExternalCalendars(cfg *Config, client *DansalClient, now time.Time) {
	for _, cal := range cfg.ExternalCalendars {
		if !cal.valid() {
			continue
		}
		evs, err := fetchExternalCalendar(cfg, client, cal, now)
		if err != nil {
			logging.Errorf("external calendars: fetch %s: %v", cal.Name, err)
		}
		extCalCache.update(cal.FeedURL, evs, err, now)
	}
}

// fetchExternalCalendar reads one calendar: "new" events only (dansal
// doesn't have them), filtered, duplicates collapsed, upcoming only.
func fetchExternalCalendar(cfg *Config, client *DansalClient, cal ExternalCalendar, now time.Time) ([]extCalEvent, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	events, err := previewExternalFeed(ctx, cfg, client, cal.FeedURL, cal.Type)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []extCalEvent
	for _, ev := range events {
		if ev.Status != "" && ev.Status != "new" {
			continue
		}
		title := strings.TrimSpace(ev.Title)
		if title == "" || !cal.keepTitle(title) {
			continue
		}
		start, ok := parseTime(ev.StartTime)
		if !ok {
			continue
		}
		end, ok := parseTime(ev.EndTime)
		if !ok || end.Before(start) {
			end = start
		}
		if end.Before(now) {
			continue
		}
		key := title + "\x00" + start.UTC().Format(time.RFC3339)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, extCalEvent{
			Title: title, Start: ev.StartTime, Place: extCalPlace(ev.Location),
			URL: ev.URL, start: start, end: end,
		})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].start.Before(out[j].start) })
	return out, nil
}

// extCalPlace: venue and town, without repeating the town.
func extCalPlace(l PreviewLoc) string {
	place, town := strings.TrimSpace(l.Location), strings.TrimSpace(l.Town)
	switch {
	case town == "" || strings.Contains(strings.ToLower(place), strings.ToLower(town)):
		return place
	case place == "":
		return town
	}
	return place + ", " + town
}

// AbroadCountry is one collapsed country of the home page section.
type AbroadCountry struct {
	Code, Name string
	Count      int // upcoming dates in all its calendars
	Calendars  []AbroadCalendar
}

// AbroadCalendar is one calendar with its next dates.
type AbroadCalendar struct {
	Name, Lang, SiteURL string
	Events              []AbroadEvent
	Total               int
}

// AbroadEvent is one listed date; Link is always http(s).
type AbroadEvent struct {
	Title, Start, Place, Link string
}

// abroadPerCalendar is how many dates a calendar lists.
const abroadPerCalendar = 5

// abroadCountries builds the section from the cache: past dates dropped at
// render time, countries in config order, empty ones hidden.
func abroadCountries(cfg *Config, lang string, now time.Time) []AbroadCountry {
	if len(cfg.ExternalCalendars) == 0 {
		return nil
	}
	names := display.Regions(language.Make(lang))
	var out []AbroadCountry
	idx := map[string]int{}
	for _, cal := range cfg.ExternalCalendars {
		if !cal.valid() {
			continue
		}
		var ac AbroadCalendar
		ac.Name, ac.Lang, ac.SiteURL = cal.Name, cal.Lang, cal.SiteURL
		for _, e := range extCalCache.get(cal.FeedURL, now) {
			if e.end.Before(now) {
				continue
			}
			ac.Total++
			if len(ac.Events) < abroadPerCalendar {
				link := cal.SiteURL
				if isHTTPURL(e.URL) {
					link = e.URL
				}
				ac.Events = append(ac.Events, AbroadEvent{Title: e.Title, Start: e.Start, Place: e.Place, Link: link})
			}
		}
		if ac.Total == 0 {
			continue
		}
		code := strings.ToUpper(cal.Country)
		i, ok := idx[code]
		if !ok {
			name := code
			if r, err := language.ParseRegion(code); err == nil {
				if n := names.Name(r); n != "" {
					name = n
				}
			}
			out = append(out, AbroadCountry{Code: code, Name: name})
			i = len(out) - 1
			idx[code] = i
		}
		out[i].Count += ac.Total
		out[i].Calendars = append(out[i].Calendars, ac)
	}
	return out
}
