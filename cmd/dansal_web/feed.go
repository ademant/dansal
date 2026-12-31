package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ademant/dansal/internal/httpcond"
	"github.com/ademant/dansal/internal/strutil"
	ics "github.com/arran4/golang-ical"
)

// feedUpdateMarkerThreshold is how long after creation changed_at must be to
// count as a genuine edit for the "Updated: <date>" iCal description marker
// (#1475) — insertEvent sets changed_at to the same instant as created_at,
// so a few seconds' difference is clock/rounding noise, not a real edit.
const feedUpdateMarkerThreshold = 5 * time.Minute

// feedCacheControl and feedRefreshInterval tune how calendar apps and HTTP
// caches treat a subscribed iCal/RSS/JSON feed (#1475): Webcal is pull-only
// (no push, no "calendar changed" notification), so freshness depends
// entirely on how often the client re-polls and how cheaply a no-change poll
// is answered.
const (
	feedCacheControl    = "public, max-age=300"
	feedRefreshInterval = "PT6H"
)

// feedEventChangedAt returns the timestamp to use for an event's
// DTSTAMP/LAST-MODIFIED/SEQUENCE and for conditional-GET freshness,
// falling back to created_at or now when changed_at is empty or
// unparseable (e.g. a legacy row from before changed_at existed).
func feedEventChangedAt(e Event) time.Time {
	if t, ok := strutil.ParseTime(e.ChangedAt); ok {
		return t
	}
	if t, ok := strutil.ParseTime(e.CreatedAt); ok {
		return t
	}
	return time.Now()
}

// feedCacheHeaders sets ETag/Last-Modified/Cache-Control for a feed response
// derived from the already-fetched events (fingerprint: event count + newest
// changed_at), and answers a matching If-None-Match/If-Modified-Since with
// 304. Returns true when the request was satisfied with 304 and the caller
// must not write anything else.
func feedCacheHeaders(w http.ResponseWriter, r *http.Request, events []Event) bool {
	w.Header().Set("Cache-Control", feedCacheControl)
	var newest time.Time
	for _, e := range events {
		if t := feedEventChangedAt(e); t.After(newest) {
			newest = t
		}
	}
	etag := fmt.Sprintf(`"%d-%d"`, len(events), newest.Unix())
	w.Header().Set("ETag", etag)
	if httpcond.ETagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return true
	}
	return checkLastModified(w, r, newest)
}

// feedEventICSHandler serves a single event as an iCal download.
func feedEventICSHandler(cfg *Config, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		event, err := client.GetEvent(r.Context(), id)
		if err != nil {
			if redir, rerr := client.GetEntityRedirect(r.Context(), "event", id); rerr == nil {
				http.Redirect(w, r, fmt.Sprintf("/events/%d.ics", redir.NewID), http.StatusMovedPermanently)
				return
			}
			if errors.Is(err, errExpired) {
				http.Error(w, "event is gone", http.StatusGone)
			} else {
				http.NotFound(w, r)
			}
			return
		}
		if feedCacheHeaders(w, r, []Event{event}) {
			return
		}
		strs := i18n.Strings(i18n.detectLang(r))
		cal := ics.NewCalendar()
		cal.SetMethod(ics.MethodPublish)
		feedSetCalendarMeta(cal, strs, feedEventChangedAt(event))
		feedAddEventToCalendar(cal, newICalBuilder(r.Context(), cfg, client, strs), event)
		w.Header().Set("Content-Type", "text/calendar; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="event-%d.ics"`, id))
		w.Write([]byte(cal.Serialize()))
	}
}

// feedMainHandler serves all upcoming events. Uses GetAllFutureEvents rather
// than GetEvents(ctx, "") so subscribers get every future event, not just the
// index page's first 100 (see #650/#651).
func feedMainHandler(cfg *Config, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		past, err := feedPastParams(r, cfg, time.Now())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		events, err := client.GetAllFutureEvents(r.Context(), past)
		if err != nil {
			http.Error(w, "could not load events", http.StatusBadGateway)
			return
		}
		if cfg.ShowFederatedEvents {
			if fes, err := listFederatedEvents(db); err == nil {
				for _, fe := range fes {
					events = append(events, federatedEventAsEvent(fe))
				}
			}
		}
		serveEventFeed(w, r, cfg, client, cfg.Domain+" events", "", events, i18n)
	}
}

func federatedEventAsEvent(fe FederatedEvent) Event {
	ev := Event{
		ID:          int(fe.ID),
		Title:       fe.Name,
		StartTime:   fe.StartTime,
		EndTime:     fe.EndTime,
		URL:         fe.URL,
		IsPublished: true,
		SourceURL:   fe.URL,
		federated:   true,
	}
	if fe.LocationName != "" {
		ev.Location = &Location{Location: fe.LocationName}
	}
	return ev
}

// feedOrgHandler serves events for one organisation, identified by its AP slug.
func feedOrgHandler(cfg *Config, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := r.PathValue("slug")
		actor, err := getActorBySlug(db, slug)
		if err == sql.ErrNoRows {
			http.NotFound(w, r)
			return
		} else if err != nil {
			http.Error(w, "db error", http.StatusInternalServerError)
			return
		}
		org, err := client.GetOrganization(r.Context(), actor.OrgID)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		past, err := feedPastParams(r, cfg, time.Now())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		events, err := client.feedEventsQuery(r.Context(), withParams(fmt.Sprintf("is_published=true&organization_id=%d", actor.OrgID), past))
		if err != nil {
			http.Error(w, "could not load events", http.StatusBadGateway)
			return
		}
		serveEventFeed(w, r, cfg, client, org.Name, org.Name, events, i18n)
	}
}

// feedMusicianHandler serves events for one musician, identified by slug.
func feedMusicianHandler(cfg *Config, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := r.PathValue("slug")
		musicians, err := client.GetMusicians(r.Context())
		if err != nil {
			http.Error(w, "could not load musicians", http.StatusBadGateway)
			return
		}
		var found *Musician
		for i := range musicians {
			if orgSlug(musicians[i].Bandname) == slug {
				found = &musicians[i]
				break
			}
		}
		if found == nil {
			http.NotFound(w, r)
			return
		}
		past, err := feedPastParams(r, cfg, time.Now())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		events, err := client.feedEventsQuery(r.Context(), withParams(fmt.Sprintf("is_published=true&musician_id=%d", found.ID), past))
		if err != nil {
			http.Error(w, "could not load events", http.StatusBadGateway)
			return
		}
		serveEventFeed(w, r, cfg, client, found.Bandname, found.Bandname, events, i18n)
	}
}

// feedInstructorHandler serves events for one instructor, identified by numeric ID.
func feedInstructorHandler(cfg *Config, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		instructor, err := client.GetInstructor(r.Context(), id)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		past, err := feedPastParams(r, cfg, time.Now())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		events, err := client.feedEventsQuery(r.Context(), withParams(fmt.Sprintf("is_published=true&instructor_id=%d", id), past))
		if err != nil {
			http.Error(w, "could not load events", http.StatusBadGateway)
			return
		}
		serveEventFeed(w, r, cfg, client, instructor.Name, instructor.Name, events, i18n)
	}
}

// feedLocationHandler serves events at one location, identified by slug.
func feedLocationHandler(cfg *Config, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := r.PathValue("slug")
		locs, err := client.GetLocations(r.Context())
		if err != nil {
			http.Error(w, "could not load locations", http.StatusBadGateway)
			return
		}
		var found *Location
		for i := range locs {
			if orgSlug(locs[i].Location) == slug {
				found = &locs[i]
				break
			}
		}
		if found == nil {
			http.NotFound(w, r)
			return
		}
		// #1590: the location's events from the API, all pages. The old code
		// filtered the first 100 events of the whole list by venue name.
		past, err := feedPastParams(r, cfg, time.Now())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		events, err := client.feedEventsQuery(r.Context(), withParams(fmt.Sprintf("is_published=true&location_id=%d", found.ID), past))
		if err != nil {
			http.Error(w, "could not load events", http.StatusBadGateway)
			return
		}
		label := found.Location
		if found.Town != "" {
			label += ", " + found.Town
		}
		serveEventFeed(w, r, cfg, client, label, label, events, i18n)
	}
}

// feedCityHandler serves the events of one town, identified by its /city/
// slug (#2388): every venue in the town, all pages. A known town without
// upcoming events answers an empty calendar, not 404, so a subscription
// keeps working until the next event is announced.
func feedCityHandler(cfg *Config, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		city, ok, err := cityBySlug(r.Context(), client, r.PathValue("slug"))
		if err != nil {
			http.Error(w, "could not load cities", http.StatusBadGateway)
			return
		}
		if !ok {
			http.NotFound(w, r)
			return
		}
		past, err := feedPastParams(r, cfg, time.Now())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		events, err := client.feedEventsQuery(r.Context(), withParams("is_published=true&town="+url.QueryEscape(city.Town), past))
		if err != nil {
			http.Error(w, "could not load events", http.StatusBadGateway)
			return
		}
		serveEventFeed(w, r, cfg, client, city.Town, city.Town, events, i18n)
	}
}

// feedTypeHandler serves events filtered by tag slug via the API.
func feedTypeHandler(cfg *Config, client *DansalClient, feedType string, i18n *I18n) http.HandlerFunc {
	tagMap := map[string]string{
		"ball":     "bal-folk",
		"workshop": "workshop",
		"festival": "festival",
	}
	return func(w http.ResponseWriter, r *http.Request) {
		tag := tagMap[feedType]
		// GetEvents(ctx, after) treats its argument as a start_time_after
		// cursor value, not a raw querystring — "?tag="+tag would have been
		// glued onto start_time_after= instead of becoming its own &tag=
		// param. GetEventsFiltered builds the query correctly (issue #949).
		past, err := feedPastParams(r, cfg, time.Now())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		events, err := client.feedEventsQuery(r.Context(), withParams("is_published=true&tag="+url.QueryEscape(tag), past))
		if err != nil {
			logHTTPError(w, r, err, "could not load feed events", http.StatusBadGateway)
			return
		}
		if events == nil {
			events = []Event{}
		}
		serveEventFeed(w, r, cfg, client, feedType+" events", "#"+tag, events, i18n)
	}
}

// serveEventFeed dispatches to the right format renderer based on the {format} route variable.
// title names RSS/JSON feeds; scope (#2042) names the iCal calendar
// ("<site> – <scope>", "" = all events).
func serveEventFeed(w http.ResponseWriter, r *http.Request, cfg *Config, client *DansalClient, title, scope string, events []Event, i18n *I18n) {
	if events == nil {
		events = []Event{}
	}
	// #1590: iCal responses honour ?days= and ?count= and the operator default
	// window. The window applies before the cache headers, so the ETag covers
	// exactly the events served.
	if format := r.PathValue("format"); format == "ical" || format == "ics" {
		win, err := parseFeedWindow(r.URL.Query(), cfg)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		events = applyFeedWindow(events, win, time.Now())
	}
	if feedCacheHeaders(w, r, events) {
		return
	}
	selfURL := "https://" + cfg.Domain + r.URL.Path
	switch r.PathValue("format") {
	case "ical", "ics":
		strs := i18n.Strings(i18n.detectLang(r))
		tz := ""
		if client != nil {
			tz = client.InstanceLocation(r.Context()).String()
		}
		serveICalFeed(w, cfg, newICalBuilder(r.Context(), cfg, client, strs), scope, tz, events)
	case "json":
		serveJSONFeed(w, events)
	case "rss":
		serveRSSFeed(w, cfg, title, selfURL, feedCreditLabel(i18n, r), events)
	default:
		http.NotFound(w, r)
	}
}

// serveICalFeed writes a text/calendar (iCal) response.
func serveICalFeed(w http.ResponseWriter, cfg *Config, b icalBuilder, scope, tz string, events []Event) {
	cal := ics.NewCalendar()
	cal.SetMethod(ics.MethodPublish)
	var newest time.Time
	for _, e := range events {
		if t := feedEventChangedAt(e); t.After(newest) {
			newest = t
		}
	}
	feedSetCalendarMeta(cal, b.strs, newest)
	feedSetCalendarScope(cal, cfg, b.strs, scope, tz, newest)
	for _, e := range events {
		feedAddEventToCalendar(cal, b, e)
	}
	w.Header().Set("Content-Type", "text/calendar; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="events.ics"`)
	w.Write([]byte(cal.Serialize()))
}

// feedSetCalendarMeta sets calendar-level metadata (#1475) so clients show a
// description, know roughly how often to re-poll, and see our own product
// rather than the ics library's default PRODID.
func feedSetCalendarMeta(cal *ics.Calendar, strs I18nStrings, newest time.Time) {
	cal.SetProductId("-//dansal//iCal Feed//EN")
	cal.SetRefreshInterval(feedRefreshInterval)
	cal.SetXPublishedTTL(feedRefreshInterval)
	if !newest.IsZero() {
		cal.SetXWRCalDesc(strs.T("last_updated_label") + ": " + newest.UTC().Format("2006-01-02 15:04"))
	}
}

func feedAddEventToCalendar(cal *ics.Calendar, b icalBuilder, e Event) {
	domain, strs := b.domain, b.strs
	vevent := cal.AddEvent(fmt.Sprintf("event-%d@%s", e.ID, domain))
	vevent.SetSummary(e.Title)
	changedAt := feedEventChangedAt(e)
	vevent.SetDtStampTime(changedAt)
	vevent.SetModifiedAt(changedAt)
	vevent.SetSequence(int(changedAt.Unix()))
	if e.IsCancelled {
		vevent.SetStatus(ics.ObjectStatusCancelled)
	} else {
		vevent.SetStatus(ics.ObjectStatusConfirmed)
	}
	desc := e.Description
	if createdAt, ok := strutil.ParseTime(e.CreatedAt); ok && changedAt.Sub(createdAt) > feedUpdateMarkerThreshold {
		desc = strs.T("last_updated_label") + ": " + changedAt.UTC().Format("2006-01-02") + "\n\n" + desc
	}
	if onlineAttendance(e.AttendanceMode) && e.OnlineURL != "" {
		// #2044: also in the text, for calendar apps that ignore CONFERENCE.
		line := "Online: " + e.OnlineURL
		if desc != "" {
			desc += "\n\n" + line
		} else {
			desc = line
		}
	}
	desc = appendCredit(desc, sourceCreditText(strs.T("evt_import_credit"), e)) // #2151
	if desc != "" {
		vevent.SetDescription(desc)
	}
	tStart, startOK := time.Parse(time.RFC3339, e.StartTime)
	tEnd, endOK := time.Parse(time.RFC3339, e.EndTime)
	if startOK == nil && endOK == nil &&
		tStart.Format("20060102") != tEnd.Format("20060102") {
		// Multi-day event: use all-day DATE values so every calendar app
		// shows the full span. DTEND is exclusive, so add one day.
		vevent.SetProperty(ics.ComponentPropertyDtStart,
			tStart.Format("20060102"), ics.WithValue("DATE"))
		vevent.SetProperty(ics.ComponentPropertyDtEnd,
			tEnd.AddDate(0, 0, 1).Format("20060102"), ics.WithValue("DATE"))
	} else {
		if startOK == nil {
			vevent.SetProperty(ics.ComponentPropertyDtStart, tStart.UTC().Format("20060102T150405Z"))
		}
		if endOK == nil {
			vevent.SetProperty(ics.ComponentPropertyDtEnd, tEnd.UTC().Format("20060102T150405Z"))
		}
	}
	if l := e.Location; l != nil {
		loc := l.Location
		if loc == "" {
			loc = l.Town
		}
		if loc != "" {
			vevent.SetLocation(loc)
		}
		if l.Latitude != nil && l.Longitude != nil {
			ics.SetGeo(vevent, *l.Latitude, *l.Longitude)
		}
	}
	if e.Location == nil && e.AttendanceMode == "online" {
		vevent.SetLocation("Online")
	}
	if onlineAttendance(e.AttendanceMode) && e.OnlineURL != "" {
		// RFC 7986 CONFERENCE (#2044).
		vevent.AddProperty(ics.ComponentProperty("CONFERENCE"), e.OnlineURL,
			ics.WithValue("URI"), &ics.KeyValues{Key: "FEATURE", Value: []string{"VIDEO"}})
	}
	if e.URL != "" {
		vevent.SetProperty(ics.ComponentPropertyUrl, e.URL)
	}
	if len(e.Tags) > 0 {
		vevent.SetProperty(ics.ComponentPropertyCategories, strings.Join(e.Tags, ","))
	}
	b.addExtras(vevent, e) // #2042
}

// serveJSONFeed writes events as an application/json array.
func serveJSONFeed(w http.ResponseWriter, events []Event) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(events)
}

// RSS 2.0 output types (local to dansal_web, no conflict with dansal's input types).
type feedRSSRoot struct {
	XMLName xml.Name       `xml:"rss"`
	Version string         `xml:"version,attr"`
	Georss  string         `xml:"xmlns:georss,attr"`
	Channel feedRSSChannel `xml:"channel"`
}

type feedRSSChannel struct {
	Title       string        `xml:"title"`
	Link        string        `xml:"link"`
	Description string        `xml:"description"`
	Items       []feedRSSItem `xml:"item"`
}

type feedRSSItem struct {
	Title      string   `xml:"title"`
	Link       string   `xml:"link"`
	GUID       string   `xml:"guid"`
	PubDate    string   `xml:"pubDate"`
	Desc       string   `xml:"description,omitempty"`
	EventStart string   `xml:"eventStart,omitempty"`
	EventEnd   string   `xml:"eventEnd,omitempty"`
	Location   string   `xml:"location,omitempty"`
	GeoPoint   string   `xml:"georss:point,omitempty"`
	Categories []string `xml:"category"`
	// Source (#2151): RSS 2.0 <source url="…">name</source> — the import
	// source of an imported event and the page to check it on.
	Source *feedRSSSource `xml:"source,omitempty"`
}

type feedRSSSource struct {
	URL  string `xml:"url,attr"`
	Name string `xml:",chardata"`
}

// serveRSSFeed writes an RSS 2.0 feed with eventStart/eventEnd extension elements.
func serveRSSFeed(w http.ResponseWriter, cfg *Config, title, selfURL, creditLabel string, events []Event) {
	items := make([]feedRSSItem, 0, len(events))
	for _, e := range events {
		link := e.URL
		if link == "" {
			link = fmt.Sprintf("https://%s/events/%d", cfg.Domain, e.ID)
		}
		var pubDate string
		if t, err := time.Parse(time.RFC3339, e.StartTime); err == nil {
			pubDate = t.UTC().Format(time.RFC1123Z)
		}
		var loc, geoPoint string
		if l := e.Location; l != nil {
			loc = l.Location
			if loc == "" {
				loc = l.Town
			}
			if l.Latitude != nil && l.Longitude != nil {
				geoPoint = fmt.Sprintf("%v %v", *l.Latitude, *l.Longitude)
			}
		}
		var src *feedRSSSource
		if e.FetchSourceID != 0 && e.SourceAttribution != "" && e.SourceURL != "" {
			src = &feedRSSSource{URL: e.SourceURL, Name: e.SourceAttribution}
		}
		items = append(items, feedRSSItem{
			Source:     src,
			Title:      e.Title,
			Link:       link,
			GUID:       fmt.Sprintf("https://%s/events/%d", cfg.Domain, e.ID),
			PubDate:    pubDate,
			Desc:       appendCredit(e.Description, sourceCreditText(creditLabel, e)),
			EventStart: e.StartTime,
			EventEnd:   e.EndTime,
			Location:   loc,
			GeoPoint:   geoPoint,
			Categories: e.Tags,
		})
	}

	root := feedRSSRoot{
		Version: "2.0",
		Georss:  "http://www.georss.org/georss",
		Channel: feedRSSChannel{
			Title:       title,
			Link:        selfURL,
			Description: title,
			Items:       items,
		},
	}

	w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
	w.Write([]byte(xml.Header))
	enc := xml.NewEncoder(w)
	enc.Indent("", "  ")
	enc.Encode(root)
}

// Atom 1.0 output types, used for per-tag feeds (issue #949). Other feed
// families (org/musician/instructor/location/ball/workshop/festival) only
// offer ical/rss/json via serveEventFeed; tags additionally get Atom and
// JSON Feed since those are the formats Fediverse tooling most commonly
// polls for hashtag-style discovery.
type feedAtomRoot struct {
	XMLName xml.Name        `xml:"http://www.w3.org/2005/Atom feed"`
	Title   string          `xml:"title"`
	ID      string          `xml:"id"`
	Updated string          `xml:"updated"`
	Links   []feedAtomLink  `xml:"link"`
	Entries []feedAtomEntry `xml:"entry"`
}

type feedAtomLink struct {
	Rel  string `xml:"rel,attr,omitempty"`
	Href string `xml:"href,attr"`
	Type string `xml:"type,attr,omitempty"`
}

type feedAtomEntry struct {
	Title      string             `xml:"title"`
	ID         string             `xml:"id"`
	Link       feedAtomLink       `xml:"link"`
	Updated    string             `xml:"updated"`
	Published  string             `xml:"published,omitempty"`
	Summary    string             `xml:"summary,omitempty"`
	Categories []feedAtomCategory `xml:"category"`
}

type feedAtomCategory struct {
	Term string `xml:"term,attr"`
}

// serveAtomFeed writes an Atom 1.0 feed. altURL is the feed's own HTML
// counterpart (rel="alternate"); selfURL is this feed document's own URL.
func serveAtomFeed(w http.ResponseWriter, cfg *Config, title, selfURL, altURL, creditLabel string, events []Event) {
	entries := make([]feedAtomEntry, 0, len(events))
	for _, e := range events {
		link := e.URL
		if link == "" {
			link = fmt.Sprintf("https://%s/events/%d", cfg.Domain, e.ID)
		}
		var updated string
		if t, err := time.Parse(time.RFC3339, e.StartTime); err == nil {
			updated = t.UTC().Format(time.RFC3339)
		}
		cats := make([]feedAtomCategory, 0, len(e.Tags))
		for _, tg := range e.Tags {
			cats = append(cats, feedAtomCategory{Term: tg})
		}
		entries = append(entries, feedAtomEntry{
			Title:      e.Title,
			ID:         fmt.Sprintf("https://%s/events/%d", cfg.Domain, e.ID),
			Link:       feedAtomLink{Href: link},
			Updated:    updated,
			Published:  updated,
			Summary:    appendCredit(e.Description, sourceCreditText(creditLabel, e)), // #2151
			Categories: cats,
		})
	}
	root := feedAtomRoot{
		Title:   title,
		ID:      altURL,
		Updated: time.Now().UTC().Format(time.RFC3339),
		Links: []feedAtomLink{
			{Rel: "self", Href: selfURL, Type: "application/atom+xml"},
			{Rel: "alternate", Href: altURL, Type: "text/html"},
		},
		Entries: entries,
	}
	w.Header().Set("Content-Type", "application/atom+xml; charset=utf-8")
	w.Write([]byte(xml.Header))
	enc := xml.NewEncoder(w)
	enc.Indent("", "  ")
	enc.Encode(root)
}

// JSON Feed v1.1 (https://www.jsonfeed.org/version/1.1/) output types.
type jsonFeedDoc struct {
	Version     string         `json:"version"`
	Title       string         `json:"title"`
	HomePageURL string         `json:"home_page_url,omitempty"`
	FeedURL     string         `json:"feed_url,omitempty"`
	Items       []jsonFeedItem `json:"items"`
}

type jsonFeedItem struct {
	ID            string   `json:"id"`
	URL           string   `json:"url,omitempty"`
	Title         string   `json:"title,omitempty"`
	ContentHTML   string   `json:"content_html,omitempty"`
	ExternalURL   string   `json:"external_url,omitempty"` // #2151: original page of an imported event
	DatePublished string   `json:"date_published,omitempty"`
	Tags          []string `json:"tags,omitempty"`
}

// serveJSONFeedSpec writes a JSON Feed 1.1 document — distinct from
// serveJSONFeed, which dumps the raw Event array used by the org/musician/
// etc. feeds.
func serveJSONFeedSpec(w http.ResponseWriter, cfg *Config, title, selfURL, altURL, creditLabel string, events []Event) {
	items := make([]jsonFeedItem, 0, len(events))
	for _, e := range events {
		link := e.URL
		if link == "" {
			link = fmt.Sprintf("https://%s/events/%d", cfg.Domain, e.ID)
		}
		var published string
		if t, err := time.Parse(time.RFC3339, e.StartTime); err == nil {
			published = t.UTC().Format(time.RFC3339)
		}
		items = append(items, jsonFeedItem{
			ID:            fmt.Sprintf("https://%s/events/%d", cfg.Domain, e.ID),
			URL:           link,
			Title:         e.Title,
			ContentHTML:   e.Description + creditHTML(sourceCreditText(creditLabel, e)), // #2151
			ExternalURL:   creditExternalURL(e),
			DatePublished: published,
			Tags:          e.Tags,
		})
	}
	doc := jsonFeedDoc{
		Version:     "https://jsonfeed.org/version/1.1",
		Title:       title,
		HomePageURL: altURL,
		FeedURL:     selfURL,
		Items:       items,
	}
	w.Header().Set("Content-Type", "application/feed+json; charset=utf-8")
	json.NewEncoder(w).Encode(doc)
}

// tagFeedEvents resolves a tag slug to its Tag record and current matching
// events for the /tags/{slug}.atom and /tags/{slug}.jsonfeed handlers.
// ok is false for an unknown slug, so callers 404 rather than serving an
// always-empty feed for arbitrary input.
func tagFeedEvents(ctx context.Context, client *DansalClient, slug string) (tag Tag, events []Event, ok bool, err error) {
	tagMap, err := client.GetTagMap(ctx)
	if err != nil {
		return Tag{}, nil, false, err
	}
	tag, ok = tagMap[slug]
	if !ok {
		return Tag{}, nil, false, nil
	}
	events, err = client.feedEventsQuery(ctx, "is_published=true&tag="+url.QueryEscape(slug))
	if err != nil {
		return Tag{}, nil, false, err
	}
	if events == nil {
		events = []Event{}
	}
	return tag, events, true, nil
}

func tagAtomHandler(cfg *Config, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := r.PathValue("slug")
		tag, events, ok, err := tagFeedEvents(r.Context(), client, slug)
		if err != nil {
			logHTTPError(w, r, err, "could not load tag feed", http.StatusBadGateway)
			return
		}
		if !ok {
			http.NotFound(w, r)
			return
		}
		if feedCacheHeaders(w, r, events) {
			return
		}
		title := tag.Name
		if title == "" {
			title = slug
		}
		selfURL := "https://" + cfg.Domain + r.URL.Path
		altURL := "https://" + cfg.Domain + "/tags/" + slug
		serveAtomFeed(w, cfg, title, selfURL, altURL, feedCreditLabel(i18n, r), events)
	}
}

func tagJSONFeedHandler(cfg *Config, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := r.PathValue("slug")
		tag, events, ok, err := tagFeedEvents(r.Context(), client, slug)
		if err != nil {
			logHTTPError(w, r, err, "could not load tag feed", http.StatusBadGateway)
			return
		}
		if !ok {
			http.NotFound(w, r)
			return
		}
		if feedCacheHeaders(w, r, events) {
			return
		}
		title := tag.Name
		if title == "" {
			title = slug
		}
		selfURL := "https://" + cfg.Domain + r.URL.Path
		altURL := "https://" + cfg.Domain + "/tags/" + slug
		serveJSONFeedSpec(w, cfg, title, selfURL, altURL, feedCreditLabel(i18n, r), events)
	}
}

// feedURL builds the canonical feed URL for a given path and format extension.
func feedURL(cfg *Config, path, format string) string {
	return "https://" + cfg.Domain + path + "/events." + format
}

// feedRouter is an HTTP middleware that intercepts GET and HEAD requests whose
// paths match feed or ICS URL patterns that Go's net/http ServeMux rejects at
// startup because the wildcard is not the whole path segment (e.g. "{id}.ics",
// "events.{format}"). HEAD (#1431) runs the same handler — net/http drops the
// body — since calendar clients, feed readers and link checkers probe with
// HEAD before subscribing, and a 404 there made the feeds look dead.
func feedRouter(cfg *Config, db *sql.DB, client *DansalClient, i18n *I18n) func(http.Handler) http.Handler {
	icsH := feedEventICSHandler(cfg, client, i18n)
	timetableICSH := feedEventTimetableICSHandler(cfg, client)
	timetableCSVH := feedEventTimetableExportHandler(client, "csv")
	timetableJSONH := feedEventTimetableExportHandler(client, "json")
	mainH := feedMainHandler(cfg, db, client, i18n)
	orgH := feedOrgHandler(cfg, db, client, i18n)
	musicianH := feedMusicianHandler(cfg, client, i18n)
	instructorH := feedInstructorHandler(cfg, client, i18n)
	locationH := feedLocationHandler(cfg, client, i18n)
	cityH := feedCityHandler(cfg, client, i18n)
	ballH := feedTypeHandler(cfg, client, "ball", i18n)
	workshopH := feedTypeHandler(cfg, client, "workshop", i18n)
	festivalH := feedTypeHandler(cfg, client, "festival", i18n)
	tagAtomH := tagAtomHandler(cfg, client, i18n)
	tagJSONFeedH := tagJSONFeedHandler(cfg, client, i18n)

	const evDot = "/events."

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				next.ServeHTTP(w, r)
				return
			}
			p := r.URL.Path
			switch {
			// Must precede the plain "/events/{id}.ics" case below — both
			// match strings.HasSuffix(p, ".ics"), and this one is more
			// specific ("/events/{id}/timetable.ics").
			case strings.HasPrefix(p, "/events/") && strings.HasSuffix(p, "/timetable.ics"):
				r.SetPathValue("id", strings.TrimSuffix(strings.TrimPrefix(p, "/events/"), "/timetable.ics"))
				timetableICSH.ServeHTTP(w, r)
			// Same precedence requirement as timetable.ics above — both are
			// more specific suffixes of paths that also end in a shorter
			// generic case elsewhere ("/events/{id}.ics" for .ics; there is
			// no generic /events/{id}.csv or .json today, but keeping them
			// alongside timetable.ics for consistency).
			case strings.HasPrefix(p, "/events/") && strings.HasSuffix(p, "/timetable.csv"):
				r.SetPathValue("id", strings.TrimSuffix(strings.TrimPrefix(p, "/events/"), "/timetable.csv"))
				timetableCSVH.ServeHTTP(w, r)
			case strings.HasPrefix(p, "/events/") && strings.HasSuffix(p, "/timetable.json"):
				r.SetPathValue("id", strings.TrimSuffix(strings.TrimPrefix(p, "/events/"), "/timetable.json"))
				timetableJSONH.ServeHTTP(w, r)
			case strings.HasPrefix(p, "/events/") && strings.HasSuffix(p, ".ics"):
				r.SetPathValue("id", strings.TrimSuffix(strings.TrimPrefix(p, "/events/"), ".ics"))
				icsH.ServeHTTP(w, r)
			case strings.HasPrefix(p, "/feed/org/"):
				rest := strings.TrimPrefix(p, "/feed/org/")
				if slug, format, ok := strings.CutLast(rest, evDot); ok {
					r.SetPathValue("slug", slug)
					r.SetPathValue("format", format)
					orgH.ServeHTTP(w, r)
				} else {
					next.ServeHTTP(w, r)
				}
			case strings.HasPrefix(p, "/feed/musician/"):
				rest := strings.TrimPrefix(p, "/feed/musician/")
				if slug, format, ok := strings.CutLast(rest, evDot); ok {
					r.SetPathValue("slug", slug)
					r.SetPathValue("format", format)
					musicianH.ServeHTTP(w, r)
				} else {
					next.ServeHTTP(w, r)
				}
			case strings.HasPrefix(p, "/feed/instructor/"):
				rest := strings.TrimPrefix(p, "/feed/instructor/")
				if id, format, ok := strings.CutLast(rest, evDot); ok {
					r.SetPathValue("id", id)
					r.SetPathValue("format", format)
					instructorH.ServeHTTP(w, r)
				} else {
					next.ServeHTTP(w, r)
				}
			case strings.HasPrefix(p, "/feed/location/"):
				rest := strings.TrimPrefix(p, "/feed/location/")
				if slug, format, ok := strings.CutLast(rest, evDot); ok {
					r.SetPathValue("slug", slug)
					r.SetPathValue("format", format)
					locationH.ServeHTTP(w, r)
				} else {
					next.ServeHTTP(w, r)
				}
			case strings.HasPrefix(p, "/feed/city/"):
				rest := strings.TrimPrefix(p, "/feed/city/")
				if slug, format, ok := strings.CutLast(rest, evDot); ok {
					r.SetPathValue("slug", slug)
					r.SetPathValue("format", format)
					cityH.ServeHTTP(w, r)
				} else {
					next.ServeHTTP(w, r)
				}
			case strings.HasPrefix(p, "/feed/ball/events."):
				r.SetPathValue("format", strings.TrimPrefix(p, "/feed/ball/events."))
				ballH.ServeHTTP(w, r)
			case strings.HasPrefix(p, "/feed/workshop/events."):
				r.SetPathValue("format", strings.TrimPrefix(p, "/feed/workshop/events."))
				workshopH.ServeHTTP(w, r)
			case strings.HasPrefix(p, "/feed/festival/events."):
				r.SetPathValue("format", strings.TrimPrefix(p, "/feed/festival/events."))
				festivalH.ServeHTTP(w, r)
			case strings.HasPrefix(p, "/feed/events."):
				r.SetPathValue("format", strings.TrimPrefix(p, "/feed/events."))
				mainH.ServeHTTP(w, r)
			case strings.HasPrefix(p, "/tags/") && strings.HasSuffix(p, ".atom"):
				r.SetPathValue("slug", strings.TrimSuffix(strings.TrimPrefix(p, "/tags/"), ".atom"))
				tagAtomH.ServeHTTP(w, r)
			case strings.HasPrefix(p, "/tags/") && strings.HasSuffix(p, ".jsonfeed"):
				r.SetPathValue("slug", strings.TrimSuffix(strings.TrimPrefix(p, "/tags/"), ".jsonfeed"))
				tagJSONFeedH.ServeHTTP(w, r)
			case strings.HasPrefix(p, "/veranstaltungen/") && strings.Contains(p, "/ical"):
				// Redirect old WordPress per-event and category iCal URLs.
				rest := strings.TrimPrefix(p, "/veranstaltungen/")
				parts := strings.SplitN(rest, "/", 3)
				switch {
				case len(parts) >= 2 && parts[0] == "tags":
					switch parts[1] {
					case "balfolk", "bal-folk":
						http.Redirect(w, r, "/feed/ball/events.ics", http.StatusMovedPermanently)
					case "festival":
						http.Redirect(w, r, "/feed/festival/events.ics", http.StatusMovedPermanently)
					case "workshop", "workshops":
						http.Redirect(w, r, "/feed/workshop/events.ics", http.StatusMovedPermanently)
					default:
						http.Redirect(w, r, "/feed/events.ics", http.StatusMovedPermanently)
					}
				case len(parts) >= 1 && parts[0] == "kategorie":
					http.Redirect(w, r, "/feed/events.ics", http.StatusMovedPermanently)
				default:
					http.Redirect(w, r, "/events/"+parts[0]+".ics", http.StatusMovedPermanently)
				}
			default:
				next.ServeHTTP(w, r)
			}
		})
	}
}
