package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/ademant/dansal/internal/logging"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	ics "github.com/arran4/golang-ical"

	"github.com/ademant/dansal/internal/netutil"
	"github.com/ademant/dansal/internal/venuehint"
)

type FetchURLRequest struct {
	URL            string   `json:"url"`
	Type           string   `json:"type" enum:"ical,json,folkdance-json,gancio-json,rss,kufer,jcal,jsonld,activitypub,sitemap-ical"`
	Tags           []string `json:"tags"`
	Organization   string   `json:"organization,omitempty"`    // find-or-create by name
	OrganizationID *int     `json:"organization_id,omitempty"` // takes precedence over Organization
	TemplateID     *int     `json:"template_id,omitempty"`
	TemplateMode   string   `json:"template_mode,omitempty" enum:"fetch_master,template_master"`
	TemplateData   string   `json:"template_data,omitempty"`
	KuferConfig    string   `json:"kufer_config,omitempty"`
	CategoryFilter []string `json:"category_filter,omitempty"`
	// RobotsAck (#1545): the caller accepts that robots.txt restricts this
	// URL. Required to save a robots-disallowed feed; the source is then
	// fetched on manual action only, never by fetch-all.
	RobotsAck       bool   `json:"robots_ack"`
	RobotsAckReason string `json:"robots_ack_reason"`
	// MaxPastDays / MaxFutureDays (#1578): optional; default 1 and 365.
	MaxPastDays   *int `json:"max_past_days,omitempty"`
	MaxFutureDays *int `json:"max_future_days,omitempty"`
	// PublishMode (#2026): "auto" (default) or "review".
	PublishMode string `json:"publish_mode,omitempty" enum:"auto,review"`
	// MissingAction (#2028): "flag" (default) or "cancel".
	MissingAction string `json:"missing_action,omitempty" enum:"flag,cancel"`
	// SitemapPath (#2391): required for type sitemap-ical.
	SitemapPath string `json:"sitemap_path,omitempty"`
	// FetchIntervalHours (#2395): 1–168, default 1.
	FetchIntervalHours *int `json:"fetch_interval_hours,omitempty"`
}

// FetchSourcePatchRequest is the body accepted by PATCH /api/v1/fetchurl/{id}.
type FetchSourcePatchRequest struct {
	Type           string   `json:"type" enum:"ical,json,folkdance-json,gancio-json,rss,kufer,jcal,jsonld,activitypub,sitemap-ical"`
	Tags           []string `json:"tags"`
	DanceIDs       []int    `json:"dance_ids"`
	OrganizationID *int     `json:"organization_id"`
	TemplateID     *int     `json:"template_id"`
	TemplateMode   string   `json:"template_mode" enum:"fetch_master,template_master"`
	TemplateData   string   `json:"template_data"`
	KuferConfig    string   `json:"kufer_config"`
	CategoryFilter []string `json:"category_filter"`
	Licence        string   `json:"licence"`
	Attribution    string   `json:"attribution"`
	TermsURL       string   `json:"terms_url"`
	OptOut         bool     `json:"opt_out"`
	// MaxPastDays / MaxFutureDays (#1578): nil leaves the setting as it is.
	MaxPastDays   *int `json:"max_past_days"`
	MaxFutureDays *int `json:"max_future_days"`
	// PublishMode (#2026): "" leaves the setting as it is.
	PublishMode string `json:"publish_mode,omitempty" enum:"auto,review"`
	// MissingAction (#2028): "" leaves the setting as it is.
	MissingAction string `json:"missing_action,omitempty" enum:"flag,cancel"`
	// SitemapPath (#2391): nil leaves it as it is.
	SitemapPath *string `json:"sitemap_path,omitempty"`
	// FetchIntervalHours (#2395): nil leaves it as it is.
	FetchIntervalHours *int `json:"fetch_interval_hours,omitempty"`
}

type FetchSource struct {
	ID             int      `json:"id"`
	URL            string   `json:"url"`
	Type           string   `json:"type"`
	Tags           []string `json:"tags"`
	DanceIDs       []int    `json:"dance_ids,omitempty"`
	OrganizationID *int     `json:"organization_id,omitempty"`
	LastFetchedAt  string   `json:"last_fetched_at,omitempty"`
	LastResult     string   `json:"last_result,omitempty"`
	CreatedAt      string   `json:"created_at"`
	TemplateID     *int     `json:"template_id,omitempty"`
	TemplateMode   string   `json:"template_mode,omitempty"`
	TemplateData   string   `json:"template_data,omitempty"`
	KuferConfig    string   `json:"kufer_config,omitempty"`
	// CategoryFilter (#1187), iCal sources only: when non-empty, only
	// VEVENTs whose CATEGORIES intersect this list (case-insensitively) are
	// imported; others are skipped entirely (not merely excluded from
	// tags). Empty/unset imports everything, as before. See
	// eventCategoriesMatchFilter in fetchurl.go.
	CategoryFilter []string `json:"category_filter,omitempty"`
	// ImportedOnce (#1376) marks a one-shot source (currently only "jsonld":
	// a single event page, not a subscription) that has already completed
	// its first successful import. adminFetchAll's periodic refresh loop
	// skips such a source instead of re-fetching a page that will 404 once
	// the event has passed, which would otherwise fail forever and inflate
	// consecutive_failures for no benefit.
	ImportedOnce bool `json:"imported_once,omitempty"`
	// Licence/Attribution/TermsURL (#1483, compliance G9): evidence of the
	// basis on which this source's content is republished, and the text/link
	// shown as public "imported from" credit (see event.html, phase-67).
	Licence     string `json:"licence,omitempty"`
	Attribution string `json:"attribution,omitempty"`
	TermsURL    string `json:"terms_url,omitempty"`
	// AttributionDefault (#2151, read-only) is the credit used while
	// Attribution is empty: the source's organization, else its host. The
	// admin form prefills Attribution with it.
	AttributionDefault string `json:"attribution_default,omitempty"`
	// OptOut (#1483): set when the publisher has asked to stop being
	// fetched. The recurring importer (fetch-all) skips opted-out sources;
	// already-imported events and their attribution are left as-is.
	OptOut bool `json:"opt_out,omitempty"`
	// RobotsAck* (#1545): recorded acceptance that robots.txt restricts this
	// feed. Empty RobotsAckAt = not acknowledged. Acknowledged sources are
	// fetched only by an explicit manual action, never by fetch-all.
	RobotsAckAt     string `json:"robots_ack_at,omitempty"`
	RobotsAckBy     string `json:"robots_ack_by,omitempty"`
	RobotsAckReason string `json:"robots_ack_reason,omitempty"`
	RobotsAckRule   string `json:"robots_ack_rule,omitempty"`
	// MaxPastDays / MaxFutureDays (#1578): the import window; see fetch_window.go.
	MaxPastDays   int `json:"max_past_days"`
	MaxFutureDays int `json:"max_future_days"`
	// PublishMode (#2026): "auto" publishes imported events at once;
	// "review" stores new ones unpublished until an admin publishes or
	// rejects them. Updates never change an event's publish state.
	PublishMode string `json:"publish_mode"`
	// MissingAction (#2028): what happens to an upcoming event missing
	// from two successful runs in a row: "flag" or "cancel".
	MissingAction string `json:"missing_action"`
	// SitemapPath (#2391), type sitemap-ical: the path prefix of the event
	// pages in the sitemap (e.g. /Veranstaltung/).
	SitemapPath string `json:"sitemap_path,omitempty"`
	// FetchIntervalHours (#2395): the scheduled fetch (fetch-all) takes the
	// source at most this often; "run now" ignores it. Default 1.
	FetchIntervalHours int `json:"fetch_interval_hours"`
	// RobotsRule is the robots.txt rule that disallows this URL right now.
	// Not stored: set only on the single-source GET (see getFetchSource).
	RobotsRule string `json:"robots_rule,omitempty"`
}

// KuferConfig is the JSON stored in fetch_sources.kufer_config for type="kufer"
// sources (#932). The site's base domain is derived from fetch_sources.url
// itself (the admin-supplied single example event URL, e.g.
// https://www.vhs-delmenhorst.de/fileadmin/kuferweb/webbasys/ics.php?knr=26B8902) —
// the same "url" field every other fetch type already uses. Keywords drive the
// per-source course search. SearchURL/SearchMethod are an optional manual
// override used when none of the known search-endpoint conventions can be
// auto-probed successfully.
type KuferConfig struct {
	Keywords     []string `json:"keywords"`
	SearchURL    string   `json:"search_url,omitempty"`
	SearchMethod string   `json:"search_method,omitempty"`
}

// fetchSourceCols is the SELECT column list for fetch_sources rows.
const fetchSourceCols = "id, url, type, tags, COALESCE((SELECT GROUP_CONCAT(dance_id) FROM fetch_source_dances WHERE fetch_source_id = id),''), organization_id, last_fetched_at, last_result, created_at, template_id, template_mode, COALESCE(template_data,''), COALESCE(kufer_config,''), COALESCE(category_filter,''), imported_once, licence, attribution, terms_url, opt_out, robots_ack_at, robots_ack_by, robots_ack_reason, robots_ack_rule, max_past_days, max_future_days, publish_mode, missing_action, sitemap_path, fetch_interval_hours, COALESCE((SELECT o.name FROM organizations o WHERE o.id = organization_id), '')"

// templateImportData mirrors the JSON stored in event_templates.data.
// Timetable uses the same TimetableEntryRequest as the direct API and event
// series (#890), so location_id/musician_id/entry_type survive template
// application instead of being silently dropped by a narrower one-off type.
type templateImportData struct {
	URL             string                  `json:"url"`
	BookingURL      string                  `json:"booking_url"`
	HasBall         bool                    `json:"has_ball"`
	HasWorkshop     bool                    `json:"has_workshop"`
	HasFestival     bool                    `json:"has_festival"`
	WorkshopDiff    string                  `json:"workshop_difficulty"`
	OrgID           int                     `json:"org_id"`
	LocID           int                     `json:"loc_id"`
	LocName         string                  `json:"-"` // populated at load time, not stored in JSON
	PricingType     string                  `json:"pricing_type"`
	PricingAmount   float64                 `json:"pricing_amount"`
	PricingCurrency string                  `json:"pricing_currency"`
	PricingLines    []Price                 `json:"pricing_lines"`
	Tags            []string                `json:"tags"`
	DanceIDs        []int                   `json:"dance_ids"`
	Food            string                  `json:"food"`
	Drink           string                  `json:"drink"`
	TicketsTotal    int                     `json:"tickets_total"`
	BookingEnabled  bool                    `json:"booking_enabled"`
	Timetable       []TimetableEntryRequest `json:"timetable,omitempty"`
}

type uaTransport struct{ rt http.RoundTripper }

func (t uaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get("User-Agent") == "" {
		req = req.Clone(req.Context())
		req.Header.Set("User-Agent", "dansal/1.0 (calendar feed importer; +https://github.com/ademant/dansal)")
	}
	return t.rt.RoundTrip(req)
}

var fetchClient = &http.Client{
	Timeout:   30 * time.Second,
	Transport: uaTransport{rt: http.DefaultTransport},
}

// safeClient is used for user-supplied URLs; it blocks requests to private,
// loopback, and link-local addresses to prevent SSRF.
var safeClient = &http.Client{
	Timeout:   30 * time.Second,
	Transport: uaTransport{rt: &http.Transport{DialContext: safeDialContext}},
}

// fetchTypeHeaders returns the fixed request headers a fetch type needs to
// get the right representation back from a content-negotiated server — e.g.
// a "jcal" source must ask for jCal explicitly (#1377), since without an
// Accept header a source that also serves other formats (a dansal instance's
// own /api/v1/events, for one) answers with its default representation
// instead. Static, admin-chosen-type-derived values only — dansal never
// stores feed credentials, so this must never grow into a place to stash an
// arbitrary or interpolated header.
func fetchTypeHeaders(fetchType string) map[string]string {
	if fetchType == "jcal" {
		return map[string]string{"Accept": "application/calendar+json"}
	}
	return nil
}

// getWithRetry performs a GET request via client, retrying on HTTP 429 with
// exponential backoff (1s, 2s, 4s, 8s). A Retry-After header, if present and
// between 1–300 seconds, overrides the computed delay. At most 5 attempts are
// made; the final 429 response is returned as-is so callers can log the status.
// headers (typically from fetchTypeHeaders) are set on every attempt; nil is fine.
func getWithRetry(ctx context.Context, client *http.Client, rawURL string, headers map[string]string) (*http.Response, error) {
	delays := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}
	retriedTransient := false
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, err
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		// #2395: one retry for a timeout, a refused/reset connection or a
		// 502/503/504, after a short pause; never for other 4xx/5xx.
		if !retriedTransient && ctx.Err() == nil && (transientFetchError(err) || (err == nil && transientStatus(resp.StatusCode))) {
			retriedTransient = true
			what := "error"
			if err != nil {
				what = err.Error()
			} else {
				what = resp.Status
				resp.Body.Close()
			}
			logging.Infof("fetch: %s from %s, retrying once in %s", what, rawURL, transientRetryPause)
			select {
			case <-time.After(transientRetryPause):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			attempt--
			continue
		}
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusTooManyRequests || attempt >= len(delays) {
			return resp, nil
		}
		delay := delays[attempt]
		if ra := resp.Header.Get("Retry-After"); ra != "" {
			if secs, err := strconv.Atoi(ra); err == nil && secs >= 1 && secs <= 300 {
				delay = time.Duration(secs) * time.Second
			}
		}
		resp.Body.Close()
		logging.Warnf("fetch: 429 from %s, retrying in %s (attempt %d)", rawURL, delay, attempt+1)
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

var privateRanges = func() []*net.IPNet {
	cidrs := []string{
		"127.0.0.0/8",    // loopback
		"::1/128",        // IPv6 loopback
		"10.0.0.0/8",     // private
		"172.16.0.0/12",  // private
		"192.168.0.0/16", // private
		"169.254.0.0/16", // link-local (AWS metadata etc.)
		"fe80::/10",      // IPv6 link-local
		"fc00::/7",       // IPv6 unique-local
		"0.0.0.0/8",      // unspecified
		"100.64.0.0/10",  // shared address space (RFC 6598)
	}
	var nets []*net.IPNet
	for _, c := range cidrs {
		_, n, _ := net.ParseCIDR(c)
		nets = append(nets, n)
	}
	return nets
}()

func isPrivateIP(ip net.IP) bool {
	for _, n := range privateRanges {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func safeDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	for _, ip := range ips {
		if isPrivateIP(ip.IP) {
			return nil, fmt.Errorf("request to private/internal address denied")
		}
	}
	// Dial the checked addresses explicitly, so we connect to what we checked.
	return netutil.DialAddrsInTurn(ctx, network, port, ips, (&net.Dialer{}).DialContext)
}

// ensureLocation returns the id of an existing location matching loc.Location,
// or inserts a new one. Returns 0 with no error when loc.Location is empty.
func ensureLocation(q querier, loc EventLocationRequest) (int64, error) {
	id, _, err := ensureLocationCreated(q, loc)
	return id, err
}

// ensureLocationCreated is ensureLocation that also reports whether the row
// was inserted by this call (#2204: a suggestion remembers the venue it
// created, for the approval form).
func ensureLocationCreated(q querier, loc EventLocationRequest) (int64, bool, error) {
	if loc.Location == "" {
		return 0, false, nil
	}
	// #1405: decode HTML entities a producer may have mistakenly baked into
	// plain-text fields (e.g. a WordPress get_the_title()-style filter run
	// on a venue name before it reached the feed/API).
	loc.Location = decodeHTMLEntities(loc.Location)
	loc.ShortName = decodeHTMLEntities(loc.ShortName)
	loc.Address = decodeHTMLEntities(loc.Address)
	loc.Town = decodeHTMLEntities(loc.Town)
	id, matchedByOSM, err := findLocationID(q, loc)

	if !matchedByOSM && err == sql.ErrNoRows && loc.matchOnly {
		return 0, false, nil // #2003: a description hint never creates a venue
	}
	if matchedByOSM || err == nil {
		// Update coordinates whenever the feed supplies them — not only when
		// the DB has NULL. This lets corrected geodata flow in from the source.
		if loc.Latitude != nil || loc.Longitude != nil {
			// #2187: only on a real change, then re-sync the events' geohash.
			if res, err := q.Exec("UPDATE locations SET latitude=?, longitude=? WHERE id=? AND (latitude IS NOT ? OR longitude IS NOT ?)",
				loc.Latitude, loc.Longitude, id, loc.Latitude, loc.Longitude); err == nil {
				if n, _ := res.RowsAffected(); n > 0 {
					syncLocationEventsGeohash(q, int(id))
				}
			}
		}
		// For text fields keep the backfill-only policy to preserve manual edits.
		if loc.ShortName != "" || loc.Address != "" || loc.Town != "" || loc.Zipcode != "" || loc.Country != "" || loc.CountryCode != "" || loc.Region != "" {
			q.Exec(`UPDATE locations SET
				short_name   = COALESCE(NULLIF(short_name,''),   ?),
				address      = COALESCE(NULLIF(address,''),      ?),
				town         = COALESCE(NULLIF(town,''),         ?),
				zipcode      = COALESCE(NULLIF(zipcode,''),      ?),
				country      = COALESCE(NULLIF(country,''),      ?),
				country_code = COALESCE(NULLIF(country_code,''), ?),
				region       = COALESCE(NULLIF(region,''),       ?)
				WHERE id = ?`,
				loc.ShortName, loc.Address, loc.Town, loc.Zipcode, loc.Country, loc.CountryCode, loc.Region, id)
		}
		// Name-matched row: backfill OSM identity so future lookups hit tier 1.
		if !matchedByOSM && loc.OsmID != nil && loc.OsmType != "" {
			q.Exec("UPDATE locations SET osm_id=?, osm_type=? WHERE id=? AND osm_id IS NULL",
				*loc.OsmID, loc.OsmType, id)
		}
		return id, false, nil
	}
	if err != sql.ErrNoRows {
		return 0, false, err
	}
	gh := ""
	if loc.Latitude != nil && loc.Longitude != nil {
		gh = geohashEncode(*loc.Latitude, *loc.Longitude, 7)
	}
	result, err := q.Exec(
		"INSERT INTO locations (location, short_name, address, zipcode, town, country, country_code, region, latitude, longitude, internetsite, osm_id, osm_type, geohash) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		// nullIfEmpty(gh): geo-less → NULL, not "" (#1087).
		loc.Location, loc.ShortName, loc.Address, loc.Zipcode, loc.Town, loc.Country, loc.CountryCode, loc.Region, loc.Latitude, loc.Longitude, loc.Eventsite, loc.OsmID, loc.OsmType, nullIfEmpty(gh),
	)
	if err != nil {
		return 0, false, err
	}
	newID, err := result.LastInsertId()
	return newID, err == nil, err
}

// findLocationID is ensureLocation's read-only lookup: the existing
// location loc names, by OSM identity, exact name, "name - address" or an
// alias. err is sql.ErrNoRows when none matches. loc must already be
// entity-decoded.
func findLocationID(q querier, loc EventLocationRequest) (id int64, matchedByOSM bool, err error) {
	// Tier 1: OSM identity — most reliable, beats any name variation.
	if loc.OsmID != nil && loc.OsmType != "" {
		if q.QueryRow("SELECT id FROM locations WHERE osm_type=? AND osm_id=?", loc.OsmType, *loc.OsmID).Scan(&id) == nil {
			return id, true, nil
		}
	}
	// Tier 2/3: name-based lookups.
	err = q.QueryRow("SELECT id FROM locations WHERE location = ?", loc.Location).Scan(&id)
	if err == sql.ErrNoRows && loc.Address != "" {
		// Gancio's iCal export stores LOCATION as "name - address". When the
		// same data arrives via the JSON API (name and address separate), the
		// exact lookup above misses. Try the composite format as a fallback so
		// that JSON imports match locations originally created from the iCal feed.
		composite := loc.Location + " - " + loc.Address
		err = q.QueryRow("SELECT id FROM locations WHERE location = ?", composite).Scan(&id)
	}
	// Tier 4: alias lookup — feed may use a known alternate name for a venue.
	if err == sql.ErrNoRows {
		err = q.QueryRow("SELECT location_id FROM location_aliases WHERE alias=? LIMIT 1", loc.Location).Scan(&id)
	}
	return id, false, err
}

// parseICalGeo splits a GEO property value ("lat;lon") into its components.
func parseICalGeo(s string) (lat, lon *float64) {
	if before, after, ok := strings.Cut(s, ";"); ok {
		if f, err := strconv.ParseFloat(strings.TrimSpace(before), 64); err == nil {
			v := f
			lat = &v
		}
		if f, err := strconv.ParseFloat(strings.TrimSpace(after), 64); err == nil {
			v := f
			lon = &v
		}
	}
	return
}

// parseGeoURI parses a "geo:lat,lon" URI into its components.
func parseGeoURI(s string) (lat, lon *float64) {
	s = strings.TrimPrefix(strings.ToLower(s), "geo:")
	if i := strings.IndexByte(s, ','); i >= 0 {
		if f, err := strconv.ParseFloat(strings.TrimSpace(s[:i]), 64); err == nil {
			v := f
			lat = &v
		}
		if f, err := strconv.ParseFloat(strings.TrimSpace(s[i+1:]), 64); err == nil {
			v := f
			lon = &v
		}
	}
	return
}

// icalUnescapeText unescapes iCal text-value escaping: \, \; \\ \n \N.
//
// golang-ical already unescapes property values on parse, so this is only for
// text it hands over still escaped: parameter values (X-APPLE-STRUCTURED-
// LOCATION's X-TITLE/X-ADDRESS), text lists (CATEGORIES) and jCal's own
// content-line transcoding. Running it on a property value unescapes twice
// (`C:\\new` became "C:" + newline + "ew", #2193).
func icalUnescapeText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			switch s[i] {
			case ',':
				b.WriteByte(',')
			case ';':
				b.WriteByte(';')
			case '\\':
				b.WriteByte('\\')
			case 'n', 'N':
				b.WriteByte('\n')
			default:
				b.WriteByte('\\')
				b.WriteByte(s[i])
			}
		} else {
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// looksLikeZipCode returns true for purely numeric strings of 4–10 digits.
func looksLikeZipCode(s string) bool {
	if len(s) < 4 || len(s) > 10 {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// fillAddressFromApple parses Apple's X-ADDRESS string (already unescaped)
// into the structured fields of loc. Parts are separated by ", " or by line
// breaks (Apple writes "Street\\n10719 Berlin\\nGermany", #2193). Typical
// shapes: "street, city[, state, zip, country]" and "street\nzip city\ncountry".
func fillAddressFromApple(addr string, loc *EventLocationRequest) {
	if addr == "" {
		return
	}
	var parts []string
	for line := range strings.Lines(addr) {
		for p := range strings.SplitSeq(line, ", ") {
			if p = strings.TrimSpace(p); p != "" {
				parts = append(parts, p)
			}
		}
	}
	n := len(parts)
	if n >= 1 {
		loc.Address = parts[0]
	}
	if n >= 2 {
		loc.Town = parts[1]
		// European "10719 Berlin": the postcode leads the town.
		if zip, town, ok := strings.Cut(parts[1], " "); ok && looksLikeZipCode(zip) {
			loc.Zipcode, loc.Town = zip, strings.TrimSpace(town)
		}
	}
	// Scan remaining parts for zip code; treat the last non-zip part as country.
	for i := 2; i < n; i++ {
		if looksLikeZipCode(parts[i]) {
			loc.Zipcode = parts[i]
		}
	}
	if n >= 3 && !looksLikeZipCode(parts[n-1]) {
		loc.Country = parts[n-1]
	}
}

// xprop returns the value of an arbitrary X-* iCal property, or "" when absent.
func xprop(vevent *ics.VEvent, name string) string {
	if v := vevent.GetProperty(ics.ComponentProperty(name)); v != nil {
		return v.Value
	}
	return ""
}

// parseICalLocation builds an EventLocationRequest from a VEVENT, trying
// X-APPLE-STRUCTURED-LOCATION first, then IONAS/TVM X-STREET-ADDRESS /
// X-POSTAL-CODE / X-LOCALITY extensions, then falling back to the plain
// LOCATION string and an optional GEO property.
func parseICalLocation(vevent *ics.VEvent) EventLocationRequest {
	name := func() string { // helper: plain LOCATION value
		if v := vevent.GetProperty(ics.ComponentPropertyLocation); v != nil {
			return v.Value
		}
		return ""
	}()
	lat, lon := parseICalGeo(func() string {
		if v := vevent.GetProperty(ics.ComponentPropertyGeo); v != nil {
			return v.Value
		}
		return ""
	}())

	if apple := parseAppleStructuredLocation(vevent); apple != nil {
		if apple.Location == "" {
			apple.Location = name
		}
		if apple.Latitude == nil {
			apple.Latitude, apple.Longitude = lat, lon
		}
		return *apple
	}

	loc := EventLocationRequest{Location: name, Latitude: lat, Longitude: lon}
	if street := xprop(vevent, "X-STREET-ADDRESS"); street != "" {
		loc.Address = street
	}
	if zip := xprop(vevent, "X-POSTAL-CODE"); zip != "" {
		loc.Zipcode = zip
	}
	if locality := xprop(vevent, "X-LOCALITY"); locality != "" {
		loc.Town = locality
	}
	// #2003: no location at all (e.g. folkstanz.in-berlin.de) — use an
	// explicit "Ort: …" field in DESCRIPTION, match-only (see matchOnly).
	if loc.Location == "" && loc.Address == "" && loc.Town == "" && loc.Latitude == nil {
		if v := vevent.GetProperty(ics.ComponentPropertyDescription); v != nil {
			if venue := venuehint.FromDescription(v.Value); venue != "" {
				loc.Location, loc.matchOnly = venue, true
			}
		}
	}
	return loc
}

// parseICalOnline reads a VEVENT's online information (#2044): the link from
// CONFERENCE (RFC 7986), X-GOOGLE-CONFERENCE, or a LOCATION that is only a
// URL; a LOCATION of just "online" marks an online event without a link.
// A URL-only or "online" LOCATION is cleared from loc so it never becomes a
// venue. mode is "online" when no physical place remains, "mixed" when one
// does, "" when the event shows no online sign.
func parseICalOnline(vevent *ics.VEvent, loc *EventLocationRequest) (mode, onlineURL string) {
	httpsURL := func(v string) string {
		v = strings.TrimSpace(v)
		if u, err := url.Parse(v); err == nil && u.Scheme == "https" && u.Host != "" && !strings.ContainsAny(v, " \t\n") {
			return v
		}
		return ""
	}
	for _, p := range vevent.Properties {
		if p.IANAToken == "CONFERENCE" {
			if onlineURL = httpsURL(p.Value); onlineURL != "" {
				break
			}
		}
	}
	if onlineURL == "" {
		onlineURL = httpsURL(xprop(vevent, "X-GOOGLE-CONFERENCE"))
	}
	online := onlineURL != ""
	if u := httpsURL(loc.Location); u != "" {
		if onlineURL == "" {
			onlineURL = u
		}
		loc.Location, online = "", true
	} else if strings.EqualFold(strings.TrimSpace(loc.Location), "online") {
		loc.Location, online = "", true
	}
	if !online {
		return "", ""
	}
	if loc.Location != "" || loc.Address != "" || loc.Town != "" || loc.Latitude != nil {
		return "mixed", onlineURL
	}
	return "online", onlineURL
}

// parseAppleStructuredLocation extracts location data from the non-standard
// X-APPLE-STRUCTURED-LOCATION property.  Returns nil when the property is absent.
func parseAppleStructuredLocation(vevent *ics.VEvent) *EventLocationRequest {
	prop := vevent.GetProperty(ics.ComponentProperty("X-APPLE-STRUCTURED-LOCATION"))
	if prop == nil {
		return nil
	}
	loc := &EventLocationRequest{}
	if v := prop.ICalParameters["X-TITLE"]; len(v) > 0 {
		loc.Location = icalUnescapeText(v[0])
	}
	if v := prop.ICalParameters["X-ADDRESS"]; len(v) > 0 {
		fillAddressFromApple(icalUnescapeText(v[0]), loc)
	}
	if lat, lon := parseGeoURI(prop.Value); lat != nil {
		loc.Latitude = lat
		loc.Longitude = lon
	}
	if loc.Location == "" && loc.Address == "" {
		return nil
	}
	return loc
}

// parseICalCategories extracts all CATEGORIES values from a vevent,
// splitting comma-separated entries and deduplicating.
//
// golang-ical v0.4.0+ hands text lists over still escaped (#2123). We
// unescape first and then split on every comma, escaped or not: producers
// that escape the separators themselves (dansal before #2123, built with
// golang-ical v0.3.8, wrote "bal-folk\,festival") would otherwise arrive as
// one category. A category containing a real comma is split too, which is
// harmless for tag matching.
func parseICalCategories(event *ics.VEvent) []string {
	seen := make(map[string]bool)
	var tags []string
	for _, prop := range event.GetProperties(ics.ComponentPropertyCategories) {
		for cat := range strings.SplitSeq(icalUnescapeText(prop.Value), ",") {
			cat = strings.TrimSpace(cat)
			if cat != "" && !seen[cat] {
				seen[cat] = true
				tags = append(tags, cat)
			}
		}
	}
	return tags
}

// eventCategoriesMatchFilter reports whether an event's feed-provided
// categories satisfy a fetch source's CategoryFilter (#1187). An empty
// filter always matches (default: import everything). Matching is
// case-insensitive since feeds are inconsistent about capitalization.
func eventCategoriesMatchFilter(eventCategories, filter []string) bool {
	if len(filter) == 0 {
		return true
	}
	want := make(map[string]bool, len(filter))
	for _, f := range filter {
		want[strings.ToLower(strings.TrimSpace(f))] = true
	}
	for _, c := range eventCategories {
		if want[strings.ToLower(strings.TrimSpace(c))] {
			return true
		}
	}
	return false
}

func scanFetchSource(s scanner) (FetchSource, error) {
	var src FetchSource
	var tagsJSON, danceIDsCSV, categoryFilterJSON string
	var lastFetched, lastResult sql.NullString
	var orgID, templateID sql.NullInt64
	var templateMode sql.NullString
	var orgName string
	if err := s.Scan(&src.ID, &src.URL, &src.Type, &tagsJSON, &danceIDsCSV, &orgID, &lastFetched, &lastResult, &src.CreatedAt, &templateID, &templateMode, &src.TemplateData, &src.KuferConfig, &categoryFilterJSON, &src.ImportedOnce, &src.Licence, &src.Attribution, &src.TermsURL, &src.OptOut, &src.RobotsAckAt, &src.RobotsAckBy, &src.RobotsAckReason, &src.RobotsAckRule, &src.MaxPastDays, &src.MaxFutureDays, &src.PublishMode, &src.MissingAction, &src.SitemapPath, &src.FetchIntervalHours, &orgName); err != nil {
		return FetchSource{}, err
	}
	src.AttributionDefault = defaultSourceAttribution(src.URL, orgName) // #2151
	if tagsJSON != "" {
		json.Unmarshal([]byte(tagsJSON), &src.Tags)
	}
	if categoryFilterJSON != "" {
		json.Unmarshal([]byte(categoryFilterJSON), &src.CategoryFilter)
	}
	if danceIDsCSV != "" {
		for part := range strings.SplitSeq(danceIDsCSV, ",") {
			if id, err := strconv.Atoi(strings.TrimSpace(part)); err == nil {
				src.DanceIDs = append(src.DanceIDs, id)
			}
		}
	}
	if orgID.Valid {
		id := int(orgID.Int64)
		src.OrganizationID = &id
	}
	if lastFetched.Valid {
		src.LastFetchedAt = epochStrToRFC3339(lastFetched.String)
	}
	if lastResult.Valid {
		src.LastResult = lastResult.String
	}
	if templateID.Valid {
		id := int(templateID.Int64)
		src.TemplateID = &id
	}
	if templateMode.Valid {
		src.TemplateMode = templateMode.String
	}
	return src, nil
}

// upsertFetchSource inserts or updates a fetch source by URL, returning its id.
func upsertFetchSource(rawURL, typ string, tags []string, orgID *int, callerID int) (int64, error) {
	tagsJSON, _ := json.Marshal(tags)
	var id int64
	err := db.QueryRow("SELECT id FROM fetch_sources WHERE url = ?", rawURL).Scan(&id)
	if err == sql.ErrNoRows {
		var orgVal any
		if orgID != nil {
			orgVal = *orgID
		}
		result, err := db.Exec(
			"INSERT INTO fetch_sources (url, type, tags, organization_id, created_by_id) VALUES (?, ?, ?, ?, ?)",
			rawURL, typ, string(tagsJSON), orgVal, callerID,
		)
		if err != nil {
			return 0, err
		}
		return result.LastInsertId()
	}
	if err != nil {
		return 0, err
	}
	var orgVal any
	if orgID != nil {
		orgVal = *orgID
	}
	_, err = db.Exec("UPDATE fetch_sources SET type = ?, tags = ?, organization_id = ? WHERE id = ?", typ, string(tagsJSON), orgVal, id)
	return id, err
}

func setFetchSourceDances(id int, danceIDs []int) error {
	if _, err := db.Exec("DELETE FROM fetch_source_dances WHERE fetch_source_id = ?", id); err != nil {
		return err
	}
	for _, danceID := range danceIDs {
		if _, err := db.Exec("INSERT OR IGNORE INTO fetch_source_dances (fetch_source_id, dance_id) VALUES (?, ?)", id, danceID); err != nil {
			return err
		}
	}
	return nil
}

// GET /api/v1/fetchurl
func getFetchSources(w http.ResponseWriter, r *http.Request) {
	callerID, callerRole := callerFromRequest(r)
	if callerRole == RolePublisher {
		writeError(w, "Forbidden: publishers may not access fetch sources", http.StatusForbidden)
		return
	}

	query := "SELECT " + fetchSourceCols + " FROM fetch_sources"
	var args []any
	if callerRole != RoleAdmin {
		query += " WHERE organization_id IN (SELECT organization_id FROM organization_members WHERE user_id = ?)"
		args = append(args, callerID)
	}
	writeTotalCountHeader(w, query, args)
	applyListPagination(r, "id ASC", &query, &args)

	rows, err := db.Query(query, args...)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	defer rows.Close()

	var sources []FetchSource
	for rows.Next() {
		src, err := scanFetchSource(rows)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		sources = append(sources, src)
	}

	writeJSON(w, sources)
}

// GET /api/v1/fetchurl/{id}
func getFetchSource(w http.ResponseWriter, r *http.Request) {
	callerID, callerRole := callerFromRequest(r)
	if callerRole == RolePublisher {
		writeError(w, "Forbidden: publishers may not access fetch sources", http.StatusForbidden)
		return
	}
	id := r.PathValue("id")
	src, err := scanFetchSource(db.QueryRow(
		"SELECT "+fetchSourceCols+" FROM fetch_sources WHERE id = ?", id,
	))
	if !rowOr404(w, err, "Fetch source not found") {
		return
	}
	if callerRole != RoleAdmin {
		if !requireExistingOrgMember(w, callerID, nullIntFromPtr(src.OrganizationID)) {
			return
		}
	}

	// The restriction is shown on the single-source view only: listing every
	// feed would look up robots.txt for each host on every page load.
	if rule := robotsDisallowRule(r.Context(), src.URL); rule != "" {
		src.RobotsRule = rule
	}
	writeJSON(w, src)
}

// POST /api/v1/feeds/{id}/robots-ack — an admin or member of the source's
// organization accepts that robots.txt restricts this feed (#1545). The feed
// is then fetched on manual action only. Stores who accepted, when, why and
// against which rule. Does nothing when robots.txt does not restrict the feed.
func robotsAckFetchSource(w http.ResponseWriter, r *http.Request) {
	callerID, callerRole := callerFromRequest(r)
	if callerRole == RolePublisher {
		writeError(w, "Forbidden: publishers may not trigger fetch sources", http.StatusForbidden)
		return
	}
	id := r.PathValue("id")
	src, err := scanFetchSource(db.QueryRow(
		"SELECT "+fetchSourceCols+" FROM fetch_sources WHERE id = ?", id,
	))
	if !rowOr404(w, err, "Fetch source not found") {
		return
	}
	if callerRole != RoleAdmin {
		if !requireExistingOrgMember(w, callerID, nullIntFromPtr(src.OrganizationID)) {
			return
		}
	}
	var ack robotsAckRequest
	if !decodeJSONBody(w, r, &ack) {
		return
	}
	rule := robotsDisallowRule(r.Context(), src.URL)
	if rule == "" {
		writeJSON(w, src)
		return
	}
	recordRobotsAck(&src, rule, ack.RobotsAckReason, resolveDisplayName(callerID))
	logging.Infof("robots-ack: source_id=%d url=%q rule=%q caller=%d", src.ID, src.URL, rule, callerID)
	writeJSON(w, src)
}

// PATCH /api/v1/fetchurl/{id}
func patchFetchSource(w http.ResponseWriter, r *http.Request) {
	callerID, callerRole := callerFromRequest(r)
	if callerRole == RolePublisher {
		writeError(w, "Forbidden: publishers may not modify fetch sources", http.StatusForbidden)
		return
	}
	id := r.PathValue("id")
	src, err := scanFetchSource(db.QueryRow(
		"SELECT "+fetchSourceCols+" FROM fetch_sources WHERE id = ?", id,
	))
	if !rowOr404(w, err, "not found") {
		return
	}
	if callerRole != RoleAdmin {
		if !requireExistingOrgMember(w, callerID, nullIntFromPtr(src.OrganizationID)) {
			return
		}
	}

	var req FetchSourcePatchRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if err := validateFetchWindow(req.MaxPastDays, req.MaxFutureDays); err != nil {
		writeError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.MissingAction != "" && !validMissingAction(req.MissingAction) {
		writeError(w, errMissingAction, http.StatusBadRequest)
		return
	}
	if !validPublishMode(req.PublishMode) {
		writeError(w, errPublishMode, http.StatusBadRequest)
		return
	}

	if req.Type != "" {
		src.Type = req.Type
	}
	if src.Type == fetchTypeActivityPub {
		if _, role := callerFromRequest(r); role != RoleAdmin {
			writeError(w, "Forbidden: only admins may edit fediverse accounts", http.StatusForbidden)
			return
		}
		if req.OrganizationID == nil {
			writeError(w, "a fediverse account needs an organization to follow it from", http.StatusBadRequest)
			return
		}
	}
	if req.SitemapPath != nil {
		src.SitemapPath = strings.TrimSpace(*req.SitemapPath)
	}
	if req.FetchIntervalHours != nil {
		if !validFetchInterval(*req.FetchIntervalHours) {
			writeFieldError(w, "fetch_interval_hours", "invalid", errFetchInterval, http.StatusBadRequest)
			return
		}
		src.FetchIntervalHours = *req.FetchIntervalHours
	}
	if src.Type == fetchTypeSitemapICal && !validSitemapPath(src.SitemapPath) {
		writeFieldError(w, "sitemap_path", "required", errSitemapPathRequired, http.StatusBadRequest)
		return
	}
	if req.Tags != nil {
		src.Tags = req.Tags
	}
	if req.CategoryFilter != nil {
		src.CategoryFilter = req.CategoryFilter
	}
	src.DanceIDs = req.DanceIDs
	src.OrganizationID = req.OrganizationID
	src.TemplateID = req.TemplateID
	src.TemplateMode = req.TemplateMode
	src.TemplateData = req.TemplateData
	src.KuferConfig = req.KuferConfig
	src.Licence = req.Licence
	src.Attribution = req.Attribution
	src.TermsURL = req.TermsURL
	src.OptOut = req.OptOut
	if src.TemplateID == nil {
		src.TemplateData = ""
	}

	tagsJSON, _ := json.Marshal(src.Tags)
	categoryFilterJSON, _ := json.Marshal(src.CategoryFilter)
	var orgVal any
	if src.OrganizationID != nil {
		orgVal = *src.OrganizationID
	}
	var tplVal any
	if src.TemplateID != nil {
		tplVal = *src.TemplateID
	}
	var tplDataVal any
	if src.TemplateData != "" {
		tplDataVal = src.TemplateData
	}
	var kuferVal any
	if src.KuferConfig != "" {
		kuferVal = src.KuferConfig
	}
	if _, err := db.Exec(
		"UPDATE fetch_sources SET type = ?, tags = ?, organization_id = ?, template_id = ?, template_mode = ?, template_data = ?, kufer_config = ?, category_filter = ?, licence = ?, attribution = ?, terms_url = ?, opt_out = ?, sitemap_path = ?, fetch_interval_hours = ?, updated_at = strftime('%s','now'), updated_by = ? WHERE id = ?",
		src.Type, string(tagsJSON), orgVal, tplVal, src.TemplateMode, tplDataVal, kuferVal, string(categoryFilterJSON), src.Licence, src.Attribution, src.TermsURL, src.OptOut, src.SitemapPath, src.FetchIntervalHours, resolveDisplayName(callerID), src.ID,
	); err != nil {
		writeInternalError(w, err)
		return
	}
	if err := setFetchSourceDances(src.ID, src.DanceIDs); err != nil {
		writeInternalError(w, err)
		return
	}
	if err := setFetchSourceWindow(src.ID, req.MaxPastDays, req.MaxFutureDays); err != nil {
		writeInternalError(w, err)
		return
	}
	if req.PublishMode != "" {
		if _, err := db.Exec("UPDATE fetch_sources SET publish_mode = ? WHERE id = ?", req.PublishMode, src.ID); err != nil {
			writeInternalError(w, err)
			return
		}
		src.PublishMode = req.PublishMode
	}
	if req.MissingAction != "" {
		if _, err := db.Exec("UPDATE fetch_sources SET missing_action = ? WHERE id = ?", req.MissingAction, src.ID); err != nil {
			writeInternalError(w, err)
			return
		}
		src.MissingAction = req.MissingAction
	}
	if req.MaxPastDays != nil {
		src.MaxPastDays = *req.MaxPastDays
	}
	if req.MaxFutureDays != nil {
		src.MaxFutureDays = *req.MaxFutureDays
	}

	writeJSON(w, src)
}

// fetchFailureAlertThreshold is the number of consecutive failed runs a fetch
// source must accumulate before admins are alerted. Transient network
// hiccups (one-off timeouts, momentary TLS issues) resolve on their own
// within a run or two and shouldn't page anyone.
const fetchFailureAlertThreshold = 3

// recordFetchResult persists the outcome of a fetch-source run (last_result,
// consecutive_failures) and, when a source crosses fetchFailureAlertThreshold
// consecutive failures, notifies admins exactly once — not on every
// subsequent failed run — so a persistently broken feed is surfaced without
// spamming on every retry. The counter (and alert eligibility) resets to 0 on
// the next successful run.
func recordFetchResult(src FetchSource, events int, fetchErr error) {
	// Serialized with the imports' writes (#1561) so this bookkeeping write
	// doesn't lose a race for SQLite's write lock.
	if fetchErr != nil {
		var failures int
		importWriteMu.Lock()
		db.QueryRow("UPDATE fetch_sources SET last_result = ?, consecutive_failures = consecutive_failures + 1 WHERE id = ? RETURNING consecutive_failures",
			"error: "+fetchErr.Error(), src.ID).Scan(&failures)
		importWriteMu.Unlock()
		if failures == fetchFailureAlertThreshold {
			notifyAdminsFetchFailure(src, failures, fetchErr)
		}
		return
	}
	importWriteMu.Lock()
	result := fmt.Sprintf("%d", events)
	if _, ok := notModifiedRuns.LoadAndDelete(src.ID); ok { // #2395
		result = "not modified (HTTP 304)"
	}
	if note, ok := missingNotes.LoadAndDelete(src.ID); ok { // #2028, #2391
		result += "; " + note.(string)
	}
	db.Exec("UPDATE fetch_sources SET last_result = ?, consecutive_failures = 0 WHERE id = ?",
		result, src.ID)
	importWriteMu.Unlock()
}

// notifyAdminsFetchFailure alerts admin users that a fetch source has failed
// fetchFailureAlertThreshold times in a row.
func notifyAdminsFetchFailure(src FetchSource, failures int, fetchErr error) {
	msg := fmt.Sprintf("Fetch source #%d (%s) has failed %d times in a row: %v — check /admin/fetchurls.", src.ID, src.URL, failures, fetchErr)
	forEachAdmin(func(id int, email, chatID, matrixID string, matrixVerified bool) {
		notifyUser(chatID, matrixID, matrixVerified, email, "Fetch source failing", msg)
	})
}

// importFromSource dispatches to the correct importer based on src.Type.
func importFromSource(ctx context.Context, src FetchSource) ([]Event, ImportCounts, error) {
	events, counts, err := importFromSourceDispatch(ctx, src)
	// #2395: 304 = a successful run with nothing to do. No events were
	// delivered, which doesn't mean they are gone: no missing check.
	if errors.Is(err, errNotModified) {
		notModifiedRuns.Store(src.ID, true)
		db.Exec("UPDATE fetch_sources SET last_fetched_at = ? WHERE id = ?", time.Now().UTC().Unix(), src.ID)
		return nil, ImportCounts{}, nil
	}
	noteReviewRun(src, counts)
	if err == nil {
		commitFeedValidators(src.ID)
		reconcileMissing(src, events, counts) // #2028
	} else {
		dropFeedValidators(src.ID)
	}
	return events, counts, err
}

// importFromSourceDispatch validates the source URL, applies robots.txt and
// hands the source to its type's importer.
func importFromSourceDispatch(ctx context.Context, src FetchSource) ([]Event, ImportCounts, error) {
	// Defense-in-depth: re-validate scheme even though the URL was validated at
	// storage time, guarding against any future path that bypasses the handler check.
	if u, err := url.Parse(src.URL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, ImportCounts{}, fmt.Errorf("fetch URL must use http or https: %q", src.URL)
	}
	if skipScheduledFetch(src) {
		return nil, ImportCounts{}, errActivityPubPushOnly // #2024
	}
	// robots.txt (#1484, #1545). A feed robots.txt disallows is refused unless
	// someone has recorded an acknowledgement; an acknowledged feed is fetched
	// on manual action only (fetch-all skips it before it gets here). The
	// Crawl-delay spacing applies to every fetch. Only the importer's dispatch
	// point is gated, not fetchFeedBody, so the suggest-a-feed preview and the
	// single-event recheck stay exempt (see checkRobots' doc comment).
	if rule := robotsDisallowRule(ctx, src.URL); rule != "" && src.RobotsAckAt == "" {
		return nil, ImportCounts{}, fmt.Errorf("%w: %s", errRobotsNotAcknowledged, rule)
	}
	if allowed, reason := checkCrawlDelay(ctx, src.URL); !allowed {
		return nil, ImportCounts{}, fmt.Errorf("%s", reason)
	}
	noteRobotsFetchAttempt(src.URL)
	switch src.Type {
	case "json":
		return importFromJSONSource(ctx, src)
	case "folkdance-json":
		return importFromFolkdanceJSON(ctx, src)
	case "gancio-json":
		return importFromGancioJSON(ctx, src)
	case "rss":
		return importFromRSSSource(ctx, src)
	case "kufer":
		return importFromKuferSource(ctx, src)
	case "jcal":
		return importFromJcalSource(ctx, src)
	case "jsonld":
		return importFromJSONLDSource(ctx, src)
	case fetchTypeSitemapICal:
		return importFromSitemapICal(ctx, src)
	default:
		return importFromICalSource(ctx, src)
	}
}

// importFromJSONSource auto-detects the JSON feed format from the URL and dispatches
// to the appropriate internal importer.
func importFromJSONSource(ctx context.Context, src FetchSource) ([]Event, ImportCounts, error) {
	if gancioJSONProbe(src.URL) {
		return importFromGancioJSON(ctx, src)
	}
	if tecJSONProbe(src.URL) {
		return importFromTECJSON(ctx, src)
	}
	return importFromFolkdanceJSON(ctx, src)
}

// parseTemplateData parses template JSON stored in fetch_sources.template_data.
// Returns nil when the JSON is empty or invalid. This replaces the old
// loadTemplateForSource which incorrectly queried event_templates from
// calendar.db — that table only exists in the web process's web.db.
func parseTemplateData(jsonStr string) *templateImportData {
	if jsonStr == "" {
		return nil
	}
	var td templateImportData
	if err := json.Unmarshal([]byte(jsonStr), &td); err != nil {
		return nil
	}
	if td.LocID != 0 {
		db.QueryRow("SELECT COALESCE(location,'') FROM locations WHERE id = ?", td.LocID).Scan(&td.LocName)
	}
	return &td
}

// normalizeLocStr lowercases s and replaces non-alphanumeric runes with spaces.
func normalizeLocStr(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		} else {
			b.WriteRune(' ')
		}
	}
	return strings.TrimSpace(b.String())
}

func wordSet(s string) map[string]bool {
	m := make(map[string]bool)
	for w := range strings.FieldsSeq(s) {
		if w != "" {
			m[w] = true
		}
	}
	return m
}

// locationSimilar returns true when the Jaccard word-overlap of a and b is ≥ 0.5.
// Used to decide whether the feed's location string matches the template's location.
func locationSimilar(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	wa := wordSet(normalizeLocStr(a))
	wb := wordSet(normalizeLocStr(b))
	if len(wa) == 0 || len(wb) == 0 {
		return false
	}
	inter := 0
	for w := range wa {
		if wb[w] {
			inter++
		}
	}
	union := len(wa) + len(wb) - inter
	return float64(inter)/float64(union) >= 0.5
}

// resolveTemplateLocation returns the template's loc_id when the feed location
// string is similar enough (Jaccard ≥ 0.5), avoiding duplicate location records.
// Falls back to ensureLocation otherwise.
// The bool reports whether the venue was created by this call (#2238).
func resolveTemplateLocation(q querier, feedLoc EventLocationRequest, td *templateImportData) (int64, bool, error) {
	if td != nil && td.LocID != 0 && locationSimilar(feedLoc.Location, td.LocName) {
		return int64(td.LocID), false, nil
	}
	return ensureLocationCreated(q, feedLoc)
}

// nearbyVenue returns another top-level venue in the same geohash cell as
// locID (~150 m), or 0 (#2238).
func nearbyVenue(q querier, locID int64) int64 {
	var other int64
	q.QueryRow(`SELECT o.id FROM locations n JOIN locations o
		ON o.geohash = n.geohash AND o.id != n.id AND o.parent_id IS NULL
		WHERE n.id = ? AND n.geohash IS NOT NULL AND n.parent_id IS NULL
		ORDER BY o.id LIMIT 1`, locID).Scan(&other)
	return other
}

// flagImportedVenue: a feed import created venue locID next to an existing
// one (same geohash cell). Nothing is merged -- two venues can share a cell
// -- but the events get the venue check of #2204 (suggested_location_id), so
// the approval/edit form offers "use the existing venue" (#2238). A feed
// imports one event at a time, so the later events of a series find the
// venue by name (created = false): while the venue's check is still open
// (some event still carries the flag), they get it too.
func flagImportedVenue(q querier, locID int64, created bool, evs []Event) {
	if locID <= 0 {
		return
	}
	var other int64
	if created {
		other = nearbyVenue(q, locID)
	} else {
		var open int
		q.QueryRow("SELECT COUNT(*) FROM events WHERE suggested_location_id=? AND location_id=?", locID, locID).Scan(&open)
		if open > 0 {
			other = nearbyVenue(q, locID)
		}
	}
	if other == 0 {
		return
	}
	for _, ev := range evs {
		if ev.LocationID != nil && int64(*ev.LocationID) == locID {
			q.Exec("UPDATE events SET suggested_location_id=? WHERE id=? AND suggested_location_id IS NULL", locID, ev.ID)
			logging.Infof("import: event=%d new venue=%d next to existing venue=%d, flagged for the venue check", ev.ID, locID, other)
		}
	}
}

// applyTemplateTimetable inserts template timetable entries for eventID.
// fetch_master: only when the event has no existing entries.
// template_master: always replaces.
func applyTemplateTimetable(q querier, eventID int, entries []TimetableEntryRequest, mode string) {
	if len(entries) == 0 {
		return
	}
	if mode == "template_master" {
		q.Exec("DELETE FROM timetable_entries WHERE event_id = ?", eventID)
	} else {
		var count int
		q.QueryRow("SELECT COUNT(*) FROM timetable_entries WHERE event_id = ?", eventID).Scan(&count)
		if count > 0 {
			return
		}
	}
	for _, e := range entries {
		insertEntry(q, eventID, e)
	}
}

// importSingleEvent applies template overrides, resolves the location, persists
// the event, and applies the timetable. It appends created events to *allEvents
// and tallies the outcome into *counts. The returned slice lets callers do
// per-event post-processing (e.g. image attachment in the iCal importer).
func importSingleEvent(tx querier, req EventCreateRequest, td *templateImportData, mode string, counts *ImportCounts, allEvents *[]Event) ([]Event, error) {
	if td != nil {
		applyTemplateToRequest(&req, *td, mode)
	}
	req.Tags = resolveFeedTags(req.Tags)
	locationID, locCreated, err := resolveTemplateLocation(tx, req.Location, td)
	if err != nil {
		return nil, err
	}
	evs, evCounts, err := createEventFromRequest(tx, req, locationID, sourcePublishesAtOnce(tx, req.FetchSourceID), nil)
	if err != nil {
		return nil, err
	}
	flagImportedVenue(tx, locationID, locCreated, evs)
	counts.Merge(evCounts)
	if td != nil {
		for _, ev := range evs {
			applyTemplateTimetable(tx, ev.ID, td.Timetable, mode)
		}
	}
	*allEvents = append(*allEvents, evs...)
	return evs, nil
}

// withEntrySavepoint runs fn inside a SQLite SAVEPOINT so a single failing
// import entry rolls back only its own writes, letting the rest of the
// feed's shared transaction commit normally instead of the whole fetch
// producing zero events (see #923). Savepoints are scoped to the connection
// the transaction runs on, so reusing the same name across entries (each
// pair fully completes before the next begins) and across concurrently
// fetched sources (each on its own connection) is safe.
func withEntrySavepoint(tx querier, fn func() error) error {
	if _, err := tx.Exec("SAVEPOINT import_entry"); err != nil {
		return fn()
	}
	if err := fn(); err != nil {
		tx.Exec("ROLLBACK TO SAVEPOINT import_entry")
		tx.Exec("RELEASE SAVEPOINT import_entry")
		return err
	}
	_, err := tx.Exec("RELEASE SAVEPOINT import_entry")
	return err
}

// logFailedImportEntry logs a per-entry fetch import failure so admins can
// see what happened via journalctl without needing to re-fetch the source.
// The always-on line stays short; config.Server.Debug additionally dumps the
// full event request that failed to import (see #923).
func logFailedImportEntry(src FetchSource, req EventCreateRequest, err error) {
	logging.Warnf("fetch import: skipping entry from %s (title=%q, uid=%s): %v", src.URL, req.Title, req.UID, err)
	if config != nil && config.Server.Debug {
		if b, mErr := json.Marshal(req); mErr == nil {
			logging.Warnf("fetch import: failed entry detail: %s", b)
		}
	}
}

// maxFeedBodySize caps how much of a remote feed fetchFeedBody reads into
// memory. The old per-parser 10 MiB LimitReader silently truncated larger
// bodies mid-event, so the fetch stage now reads the whole body up to a
// generous shared limit and each parser decides how much of it to consume
// (see #1006).
const maxFeedBodySize = 64 << 20

// fetchFeedBody fetches src.URL and returns the body bytes, handling the
// shared status-code check and the overall size cap. A stored source (ID > 0)
// asks conditionally (#2395): 304 returns errNotModified; new validators are
// kept pending until the run succeeds (commitFeedValidators).
func fetchFeedBody(ctx context.Context, src FetchSource) ([]byte, error) {
	headers := fetchTypeHeaders(src.Type)
	if src.ID > 0 {
		headers = withConditionalHeaders(headers, src.ID)
	}
	for attempt := 0; ; attempt++ {
		resp, err := getWithRetry(ctx, safeClient, src.URL, headers)
		if err != nil {
			return nil, fmt.Errorf("fetch: %w", err)
		}
		if resp.StatusCode == http.StatusNotModified && src.ID > 0 {
			resp.Body.Close()
			return nil, errNotModified
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			resp.Body.Close()
			return nil, fmt.Errorf("remote returned %d", resp.StatusCode)
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxFeedBodySize))
		resp.Body.Close()
		if err != nil {
			// A body cut off mid-transfer: one more try (#2395).
			if attempt == 0 && ctx.Err() == nil && transientFetchError(err) {
				logging.Infof("fetch: body of %s cut off (%v), retrying once", src.URL, err)
				continue
			}
			return nil, fmt.Errorf("read body: %w", err)
		}
		if src.ID > 0 {
			noteFeedValidators(src.ID, resp.Header.Get("ETag"), resp.Header.Get("Last-Modified"))
		}
		return body, nil
	}
}

// importEntries runs the shared import skeleton for a batch of pre-built
// entries: it updates last_fetched_at, opens a transaction, imports every
// entry through importSingleEvent inside a per-entry savepoint, and commits.
// The finalize callback runs inside each savepoint so formats can do
// per-entry database work (e.g. iCal image attachment or folkdance musician
// resolution) around the importSingleEvent call. reqOf extracts the event
// request from an entry for failure logging.
// importWriteMu serializes the database work of every feed import (#1561).
// Each import holds SQLite's write lock for its whole transaction (the DSN
// uses _txlock=immediate), so parallel imports from fetch-all just queue on
// _busy_timeout and fail with "database is locked". HTTP fetches stay
// parallel: only the write step goes through this mutex.
var importWriteMu sync.Mutex

// importBusyRetries bounds how many times an import that hit lock contention
// is retried before its error is reported (#1561). A busy error is transient,
// so retrying keeps it out of consecutive_failures and the admin alert.
const importBusyRetries = 3

// isDBBusy reports whether err is SQLite's lock-contention error. SQLite says
// "database is locked" for the write lock (SQLITE_BUSY) and "database table is
// locked" for a shared-cache table lock (SQLITE_LOCKED); both are transient.
func isDBBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "database is locked") || strings.Contains(msg, "database table is locked")
}

func importEntries[T any](ctx context.Context, src FetchSource, entries []T, reqOf func(T) EventCreateRequest, finalize func(tx querier, entry T, td *templateImportData, counts *ImportCounts, allEvents *[]Event) error) ([]Event, ImportCounts, error) {
	return importEntriesAfterCommit(ctx, src, entries, reqOf, finalize, nil)
}

// importEntriesAfterCommit is importEntries with a hook for work that must not
// run inside the import transaction (#1708): afterCommit runs once per entry
// that committed, after the transaction is committed, with the events that
// entry created. Network I/O such as feed images belongs there, so it never
// holds SQLite's write lock.
func importEntriesAfterCommit[T any](ctx context.Context, src FetchSource, entries []T, reqOf func(T) EventCreateRequest, finalize func(tx querier, entry T, td *templateImportData, counts *ImportCounts, allEvents *[]Event) error, afterCommit func(entry T, evs []Event)) ([]Event, ImportCounts, error) {
	entries = filterEntriesToWindow(src, entries, reqOf, time.Now())
	importWriteMu.Lock()
	db.Exec("UPDATE fetch_sources SET last_fetched_at = ? WHERE id = ?", time.Now().UTC().Unix(), src.ID)
	importWriteMu.Unlock()

	td := parseTemplateData(src.TemplateData)
	importStart := time.Now().Unix()

	for attempt := 0; ; attempt++ {
		allEvents, counts, committed, err := importEntriesTx(ctx, src, entries, reqOf, finalize, td)
		if err == nil {
			if afterCommit != nil {
				for _, c := range committed {
					afterCommit(c.entry, c.events)
				}
			}
			go emitImportedEventWebhooks(allEvents, importStart)
			return allEvents, counts, nil
		}
		if !isDBBusy(err) || attempt >= importBusyRetries {
			return nil, ImportCounts{}, err
		}
		select {
		case <-ctx.Done():
			return nil, ImportCounts{}, ctx.Err()
		case <-time.After(time.Duration(attempt+1) * 500 * time.Millisecond):
		}
	}
}

// committedEntry is one import entry that committed, with the events it created.
type committedEntry[T any] struct {
	entry  T
	events []Event
}

// importEntriesTx runs one import attempt in a single transaction, under
// importWriteMu. It returns a fresh result each call, so a retry after a busy
// error starts from nothing (the transaction was rolled back). It logs the
// time spent waiting for the write lock and the transaction time separately
// (debug), so a slow import can be told apart from a contended one.
func importEntriesTx[T any](ctx context.Context, src FetchSource, entries []T, reqOf func(T) EventCreateRequest, finalize func(tx querier, entry T, td *templateImportData, counts *ImportCounts, allEvents *[]Event) error, td *templateImportData) ([]Event, ImportCounts, []committedEntry[T], error) {
	waitStart := time.Now()
	importWriteMu.Lock()
	defer importWriteMu.Unlock()
	lockWait := time.Since(waitStart)
	txStart := time.Now()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, ImportCounts{}, nil, err
	}
	defer tx.Rollback()

	var allEvents []Event
	var counts ImportCounts
	var committed []committedEntry[T]

	for _, entry := range entries {
		before := len(allEvents)
		if err := withEntrySavepoint(tx, func() error {
			return finalize(tx, entry, td, &counts, &allEvents)
		}); err != nil {
			counts.Failed++
			logFailedImportEntry(src, reqOf(entry), err)
			continue
		}
		if len(allEvents) > before {
			committed = append(committed, committedEntry[T]{entry: entry, events: append([]Event(nil), allEvents[before:]...)})
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, ImportCounts{}, nil, err
	}
	logging.Debugf("import tx: source=%d entries=%d lock_wait_ms=%d tx_ms=%d", src.ID, len(entries), lockWait.Milliseconds(), time.Since(txStart).Milliseconds())
	return allEvents, counts, committed, nil
}

// importParsedFeed fetches src.URL, converts the body into event requests via
// parse, then imports them through the shared transaction skeleton.
func importParsedFeed(ctx context.Context, src FetchSource, parse func([]byte) ([]EventCreateRequest, error)) ([]Event, ImportCounts, error) {
	body, err := fetchFeedBody(ctx, src)
	if err != nil {
		return nil, ImportCounts{}, err
	}
	reqs, err := parse(body)
	if err != nil {
		return nil, ImportCounts{}, err
	}
	return importEntries(ctx, src, reqs,
		func(r EventCreateRequest) EventCreateRequest { return r },
		func(tx querier, req EventCreateRequest, td *templateImportData, counts *ImportCounts, allEvents *[]Event) error {
			_, err := importSingleEvent(tx, req, td, src.TemplateMode, counts, allEvents)
			return err
		})
}

// mergeTags merges per-feed tags with source-level tags, deduplicating while
// preserving order (feed tags first, source tags after). Shared by the RSS,
// Atom, iCal, gancio and folkdance importers.
func mergeTags(feedTags, srcTags []string) []string {
	seen := make(map[string]bool)
	tags := make([]string, 0, len(feedTags)+len(srcTags))
	for _, t := range feedTags {
		t = strings.TrimSpace(t)
		if t != "" && !seen[t] {
			seen[t] = true
			tags = append(tags, t)
		}
	}
	for _, t := range srcTags {
		t = strings.TrimSpace(t)
		if t != "" && !seen[t] {
			seen[t] = true
			tags = append(tags, t)
		}
	}
	return tags
}

// locationRequestByID returns an EventLocationRequest populated from a stored location.
func locationRequestByID(id int) (EventLocationRequest, bool) {
	var loc EventLocationRequest
	err := db.QueryRow(
		`SELECT COALESCE(location,''), COALESCE(short_name,''), COALESCE(address,''), COALESCE(zipcode,''),
		 COALESCE(town,''), COALESCE(country,''), latitude, longitude
		 FROM locations WHERE id = ?`, id,
	).Scan(&loc.Location, &loc.ShortName, &loc.Address, &loc.Zipcode,
		&loc.Town, &loc.Country, &loc.Latitude, &loc.Longitude)
	if err != nil {
		return EventLocationRequest{}, false
	}
	return loc, true
}

// applyTemplateToRequest applies template data to an EventCreateRequest.
// mode "fetch_master": template fills in only zero/empty fields.
// mode "template_master": template overrides all fields.
func applyTemplateToRequest(req *EventCreateRequest, td templateImportData, mode string) {
	override := mode == "template_master"

	if td.OrgID != 0 && (override || req.OrganizationID == nil) {
		id := td.OrgID
		req.OrganizationID = &id
	}
	if td.LocID != 0 && (override || req.Location.Location == "") {
		if loc, ok := locationRequestByID(td.LocID); ok {
			req.Location = loc
		}
	}
	if td.URL != "" && (override || req.URL == "") {
		req.URL = td.URL
	}
	if td.BookingURL != "" && (override || req.BookingURL == "") {
		req.BookingURL = td.BookingURL
	}
	if override || (!req.HasBall && !req.HasWorkshop && !req.HasFestival) {
		req.HasBall = td.HasBall
		req.HasWorkshop = td.HasWorkshop
		req.HasFestival = td.HasFestival
	}
	if td.WorkshopDiff != "" && (override || req.WorkshopDifficulty == "") {
		req.WorkshopDifficulty = td.WorkshopDiff
	}
	if td.Food != "" && (override || req.Food == "") {
		req.Food = td.Food
	}
	if td.Drink != "" && (override || req.Drink == "") {
		req.Drink = td.Drink
	}
	if len(td.Tags) > 0 && (override || len(req.Tags) == 0) {
		if override {
			req.Tags = td.Tags
		} else {
			req.Tags = mergeTags(req.Tags, td.Tags)
		}
	}
	if len(td.DanceIDs) > 0 && (override || len(req.Dances) == 0) {
		req.Dances = td.DanceIDs
	}
	if td.PricingType != "" && (override || req.Pricing == nil) {
		req.Pricing = &Pricing{
			Type:     td.PricingType,
			Amount:   td.PricingAmount,
			Currency: td.PricingCurrency,
			Prices:   td.PricingLines,
		}
	}
}

// parseICalToRequests converts a parsed iCal calendar to EventCreateRequests
// without touching the database. Used by the preview endpoint.
func parseICalToRequests(cal *ics.Calendar, zones *icalZones, src FetchSource, rep *icalParseReport) []EventCreateRequest {
	var reqs []EventCreateRequest
	now := time.Now().UTC()

	for _, vevent := range cal.Events() {
		d, ok := deriveICalEvent(vevent, zones, src, rep)
		if !ok {
			continue
		}
		for _, occ := range d.occs {
			if occ[1].Before(now) {
				continue
			}
			uid := d.baseUID
			if len(d.occs) > 1 && !occ[0].Equal(d.startT) {
				uid = fmt.Sprintf("%s_%d", d.baseUID, occ[0].UTC().Unix())
			}

			reqs = append(reqs, EventCreateRequest{
				UID:                uid,
				Source:             src.URL,
				SourceLastModified: d.sourceLastModified,
				ICalSequence:       d.icalSequence,
				FetchSourceID:      src.ID,
				// A preview-only per-event display flag (events.go); the
				// import path (parseICalBody) deliberately never sets this —
				// it aggregates fallbacks via icalParseReport/ImportCounts
				// instead, see deriveICalEvent's usedFallback.
				TimezoneFallback: d.usedFallback,
				EventWriteRequest: EventWriteRequest{
					Title:          d.title,
					Description:    d.description,
					StartTime:      occ[0].In(instanceLoc()).Format(time.RFC3339),
					EndTime:        occ[1].In(instanceLoc()).Format(time.RFC3339),
					IsCancelled:    d.isCancelled,
					Tags:           d.tags,
					URL:            d.url,
					OrganizationID: src.OrganizationID,
					Dances:         src.DanceIDs,
					Location:       d.loc,
					AttendanceMode: d.attendanceMode,
					OnlineURL:      d.onlineURL,
				},
			})
		}
	}
	return reqs
}

// icalEventDerived is everything deriveICalEvent works out from one VEVENT,
// shared by parseICalToRequests (preview) and parseICalBody (import) so
// neither hand-copies the sequence (#1403).
type icalEventDerived struct {
	title              string
	description        string
	tags               []string
	baseUID            string
	sourceLastModified int64
	icalSequence       int
	url                string
	loc                EventLocationRequest
	attendanceMode     string // #2044, see parseICalOnline
	onlineURL          string
	isCancelled        bool
	// usedFallback (#1392) is true when startT's TZID was resolved from the
	// feed's own VTIMEZONE (icalZones.mapTZID). Only
	// parseICalToRequests puts this on its EventCreateRequest — see the
	// comment at that call site.
	usedFallback bool
	occs         [][2]time.Time
	// startT is the un-expanded base occurrence's start, needed by both
	// callers' "is this a recurrence past the base?" UID check.
	startT time.Time
}

// deriveICalEvent computes an icalEventDerived from one VEVENT: the TZID
// fallback (#1392), end-time/duration fallback,
// title/category-filter/tag resolution, and RRULE expansion. ok is false
// when the event should be skipped entirely (unparseable, untitled, or
// filtered by src.CategoryFilter) — the caller's zero-value icalEventDerived
// is otherwise unused.
func deriveICalEvent(vevent *ics.VEvent, zones *icalZones, src FetchSource, rep *icalParseReport) (icalEventDerived, bool) {
	prop := func(p ics.ComponentProperty) string {
		if v := vevent.GetProperty(p); v != nil {
			return v.Value
		}
		return ""
	}
	evUID := prop(ics.ComponentPropertyUniqueId)

	// A TZID neither Go nor the Windows-name table knows used to drop the
	// event silently (#1392). parseICalendar's mapper recovers it from the
	// feed's own VTIMEZONE; count that instead of hiding it.
	hits := zones.hits
	startT, err := vevent.GetStartAt()
	if err != nil {
		rep.unparsed(evUID, err)
		return icalEventDerived{}, false
	}
	usedFallback := zones.hits > hits
	if usedFallback {
		rep.fallback(evUID, zones.lastTZID)
	}
	endT := icalEventEnd(vevent, startT)
	title := prop(ics.ComponentPropertySummary)
	if title == "" {
		return icalEventDerived{}, false
	}

	eventCategories := parseICalCategories(vevent)
	if !eventCategoriesMatchFilter(eventCategories, src.CategoryFilter) {
		if rep != nil {
			rep.Filtered = append(rep.Filtered, prop(ics.ComponentPropertyUniqueId))
		}
		return icalEventDerived{}, false
	}
	tags := mergeTags(eventCategories, src.Tags)
	baseUID := prop(ics.ComponentPropertyUniqueId)
	sourceLastModified := icalLastModified(vevent)
	icalSequence := icalSequence(vevent)

	// Expand RRULE if present; fall back to the single base occurrence.
	occs, _ := expandRRuleOccurrences(vevent, startT, endT)
	if occs == nil {
		occs = [][2]time.Time{{startT, endT}}
	}

	loc := parseICalLocation(vevent)
	attendanceMode, onlineURL := parseICalOnline(vevent, &loc)
	return icalEventDerived{
		title:              title,
		description:        prop(ics.ComponentPropertyDescription),
		tags:               tags,
		baseUID:            baseUID,
		sourceLastModified: sourceLastModified,
		icalSequence:       icalSequence,
		url:                attachURL(vevent),
		loc:                loc,
		attendanceMode:     attendanceMode,
		onlineURL:          onlineURL,
		isCancelled:        prop(ics.ComponentPropertyStatus) == "CANCELLED",
		usedFallback:       usedFallback,
		occs:               occs,
		startT:             startT,
	}, true
}

// icalImportEntry pairs an iCal event request with its source vevent so the
// importer can attach images after a successful insert.
type icalImportEntry struct {
	req    EventCreateRequest
	vevent *ics.VEvent
}

// vcalendarBegin/vcalendarEnd delimit an embedded VCALENDAR block; see
// extractVCalendarBody.
var vcalendarBegin = []byte("BEGIN:VCALENDAR")
var vcalendarEnd = []byte("END:VCALENDAR")

// extractVCalendarBody returns body unchanged when it already starts with
// BEGIN:VCALENDAR (the common case). Otherwise it looks for a VCALENDAR
// block embedded in a larger wrapper — some CMS plugins render an .ics
// export inside their own HTML page instead of serving it standalone (#1387)
// — and returns just that slice. ics.ParseCalendar requires BEGIN:VCALENDAR
// at the very start, so without this a perfectly valid feed fails to parse
// for a reason that has nothing to do with the calendar data itself. When no
// BEGIN/END pair is found, body is returned unchanged so the original parse
// error (a real malformed-calendar case) is preserved.
func extractVCalendarBody(body []byte) []byte {
	if bytes.HasPrefix(bytes.TrimLeft(body, " \t\r\n\ufeff"), vcalendarBegin) {
		return body
	}
	start := bytes.Index(body, vcalendarBegin)
	if start < 0 {
		return body
	}
	end := bytes.LastIndex(body, vcalendarEnd)
	if end < start {
		return body
	}
	return body[start : end+len(vcalendarEnd)]
}

// icalBodyForParse is the body handed to the iCal parser: the VCALENDAR block.
// Calendar-level properties after VTIMEZONE (REFRESH-INTERVAL, X-PUBLISHED-TTL,
// X-MS-OLK-*, #1926) used to be stripped here first; golang-ical v0.4.0
// accepts them (#2123).
func icalBodyForParse(body []byte) []byte {
	return extractVCalendarBody(body)
}

// parseICalBody parses an iCal body into event requests, expanding RRULE
// occurrences, without touching the database.
func parseICalBody(body []byte, src FetchSource, rep *icalParseReport) ([]icalImportEntry, error) {
	cal, zones, err := parseICalendar(bytes.NewReader(icalBodyForParse(body)))
	if err != nil {
		return nil, fmt.Errorf("parse iCal: %w", err)
	}

	var entries []icalImportEntry
	now := time.Now().UTC()

	for _, vevent := range cal.Events() {
		d, ok := deriveICalEvent(vevent, zones, src, rep)
		if !ok {
			continue
		}
		for _, occ := range d.occs {
			if occ[1].Before(now) {
				continue
			}
			// Recurring occurrences after the base get a timestamp-qualified UID
			// so each instance deduplicates independently across re-imports.
			uid := d.baseUID
			if len(d.occs) > 1 && !occ[0].Equal(d.startT) {
				uid = fmt.Sprintf("%s_%d", d.baseUID, occ[0].UTC().Unix())
			}

			entries = append(entries, icalImportEntry{
				req: EventCreateRequest{
					UID:                uid,
					Source:             src.URL,
					SourceLastModified: d.sourceLastModified,
					ICalSequence:       d.icalSequence,
					FetchSourceID:      src.ID,
					// d.usedFallback deliberately not set here: it's a
					// preview-only display flag (see parseICalToRequests);
					// the import path aggregates fallbacks via
					// icalParseReport/ImportCounts instead.
					EventWriteRequest: EventWriteRequest{
						Title:          d.title,
						Description:    d.description,
						StartTime:      occ[0].In(instanceLoc()).Format(time.RFC3339),
						EndTime:        occ[1].In(instanceLoc()).Format(time.RFC3339),
						IsCancelled:    d.isCancelled,
						Tags:           d.tags,
						URL:            d.url,
						OrganizationID: src.OrganizationID,
						Dances:         src.DanceIDs,
						Location:       d.loc,
						AttendanceMode: d.attendanceMode,
						OnlineURL:      d.onlineURL,
					},
				},
				vevent: vevent,
			})
		}
	}
	return entries, nil
}

// importFromICalSource fetches an iCal URL and imports its events into the DB.
func importFromICalSource(ctx context.Context, src FetchSource) ([]Event, ImportCounts, error) {
	body, err := fetchFeedBody(ctx, src)
	if err != nil {
		return nil, ImportCounts{}, err
	}
	return importICalBody(ctx, src, body)
}

// importFromJcalSource fetches a jCal (application/calendar+json, RFC 7265,
// #1377) URL, converts it to iCal text via jcalToICalText, and imports it
// through the identical iCal path — dansal already emits this exact format
// (icalTextToJCal, jcal.go), so this is reading back a format it already
// writes rather than a new parser. fetchFeedBody sends the Accept header a
// content-negotiated source (a dansal instance's own /api/v1/events, for one)
// needs to answer with jCal instead of its default representation.
func importFromJcalSource(ctx context.Context, src FetchSource) ([]Event, ImportCounts, error) {
	body, err := fetchFeedBody(ctx, src)
	if err != nil {
		return nil, ImportCounts{}, err
	}
	icsText, err := jcalToICalText(body)
	if err != nil {
		return nil, ImportCounts{}, fmt.Errorf("parse jCal: %w", err)
	}
	return importICalBody(ctx, src, []byte(icsText))
}

// importICalBody is the shared tail of importFromICalSource and
// importFromJcalSource once each has produced RFC 5545 calendar text: parse,
// then hand every VEVENT through the same dedup/merge machinery.
func importICalBody(ctx context.Context, src FetchSource, body []byte) ([]Event, ImportCounts, error) {
	rep := &icalParseReport{}
	entries, err := parseICalBody(body, src, rep)
	if err != nil {
		return nil, ImportCounts{}, err
	}
	evs, counts, err := importICalEntries(ctx, src, entries)
	rep.fold(&counts)
	return evs, counts, err
}

// importICalEntries imports parsed VEVENTs: organizer org, then the shared
// import; images after the commit. Also used by sitemap-ical (#2391).
func importICalEntries(ctx context.Context, src FetchSource, entries []icalImportEntry) ([]Event, ImportCounts, error) {
	return importEntriesAfterCommit(ctx, src, entries,
		func(e icalImportEntry) EventCreateRequest { return e.req },
		func(tx querier, e icalImportEntry, td *templateImportData, counts *ImportCounts, allEvents *[]Event) error {
			req := e.req
			if req.OrganizationID == nil {
				orgID, err := ensureOrgFromOrganizer(tx, e.vevent)
				if err != nil {
					return err
				}
				req.OrganizationID = orgID
			}
			_, err := importSingleEvent(tx, req, td, src.TemplateMode, counts, allEvents)
			return err
		},
		// Images are fetched after the commit (#1708): a failed or slow image
		// never rolls back its event or holds the import's write lock.
		func(e icalImportEntry, created []Event) {
			for _, ev := range created {
				attachImagesFromICalEvent(ctx, ev.ID, e.vevent)
			}
		})
}

// POST /api/v1/fetchurl
func fetchURL(w http.ResponseWriter, r *http.Request) {
	callerID, callerRole := callerFromRequest(r)
	if callerRole == RolePublisher {
		writeError(w, "Forbidden: publishers may not create fetch sources", http.StatusForbidden)
		return
	}
	if callerRole != RoleAdmin && callerRole != RoleUser {
		writeError(w, "Forbidden", http.StatusForbidden)
		return
	}

	var req FetchURLRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if err := validateFetchWindow(req.MaxPastDays, req.MaxFutureDays); err != nil {
		writeError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.MissingAction != "" && !validMissingAction(req.MissingAction) {
		writeError(w, errMissingAction, http.StatusBadRequest)
		return
	}
	if !validPublishMode(req.PublishMode) {
		writeError(w, errPublishMode, http.StatusBadRequest)
		return
	}
	if req.MissingAction == "" {
		req.MissingAction = missingActionFlag
	}
	if req.PublishMode == "" {
		req.PublishMode = publishModeAuto
	}

	if !strings.Contains(req.URL, "://") {
		req.URL = "https://" + req.URL
	}
	// webcal:// and webcals:// are iCal subscription aliases (the latter the
	// secure variant, analogous to http/https); treat both as https.
	lowerURL := strings.ToLower(req.URL)
	if strings.HasPrefix(lowerURL, "webcals://") {
		req.URL = "https://" + req.URL[len("webcals://"):]
	} else if strings.HasPrefix(lowerURL, "webcal://") {
		req.URL = "https://" + req.URL[len("webcal://"):]
	}
	parsed, err := url.Parse(req.URL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		writeError(w, "URL must use http or https scheme", http.StatusBadRequest)
		return
	}

	if req.Type == "" {
		req.Type = detectFetchType(req.URL)
	}
	if !validFetchType(req.Type) {
		writeError(w, "Unsupported type; use 'ical', 'rss', or 'folkdance-json'", http.StatusBadRequest)
		return
	}
	if req.FetchIntervalHours != nil && !validFetchInterval(*req.FetchIntervalHours) {
		writeFieldError(w, "fetch_interval_hours", "invalid", errFetchInterval, http.StatusBadRequest)
		return
	}
	// #2391: a sitemap-ical source needs the path of its event pages.
	req.SitemapPath = strings.TrimSpace(req.SitemapPath)
	if req.Type == fetchTypeSitemapICal && !validSitemapPath(req.SitemapPath) {
		writeFieldError(w, "sitemap_path", "required", errSitemapPathRequired, http.StatusBadRequest)
		return
	}

	if req.OrganizationID == nil && req.Organization != "" {
		req.OrganizationID = ensureOrgByName(req.Organization)
	}
	// #2024: a fediverse account is followed from an organization's actor,
	// so it needs one; and only admins may follow accounts.
	if req.Type == fetchTypeActivityPub {
		if callerRole != RoleAdmin {
			writeError(w, "Forbidden: only admins may add fediverse accounts", http.StatusForbidden)
			return
		}
		if req.OrganizationID == nil {
			writeError(w, "a fediverse account needs an organization to follow it from", http.StatusBadRequest)
			return
		}
		if parsed.Scheme != "https" {
			writeError(w, "a fediverse account must be an https actor URL", http.StatusBadRequest)
			return
		}
	}
	if callerRole != RoleAdmin {
		if req.OrganizationID == nil || !isOrgMember(callerID, *req.OrganizationID) {
			writeError(w, "Forbidden: organization_id must be one you belong to", http.StatusForbidden)
			return
		}
	}

	// robots.txt (#1545): saving a feed that robots.txt disallows requires the
	// caller to accept the restriction. Refused before anything is written, so
	// the UI can show the notice and resend with robots_ack set.
	robotsRule := ""
	if req.Type != fetchTypeActivityPub { // #2024: an actor isn't crawled
		robotsRule = robotsDisallowRule(r.Context(), req.URL)
	}
	if robotsRule != "" && !req.RobotsAck {
		writeErrorCode(w, "robots_not_acknowledged", fmt.Sprintf("robots.txt restricts this URL (%s); confirm to save it as manual-only", robotsRule), http.StatusConflict)
		return
	}

	sourceID, err := upsertFetchSource(req.URL, req.Type, req.Tags, req.OrganizationID, callerID)
	if err != nil {
		writeInternalError(w, err)
		return
	}

	if req.TemplateID != nil || req.TemplateMode != "" {
		var tplVal any
		if req.TemplateID != nil {
			tplVal = *req.TemplateID
		}
		var tplDataVal any
		if req.TemplateData != "" {
			tplDataVal = req.TemplateData
		}
		db.Exec("UPDATE fetch_sources SET template_id = ?, template_mode = ?, template_data = ? WHERE id = ?",
			tplVal, req.TemplateMode, tplDataVal, sourceID)
	}
	if req.KuferConfig != "" {
		db.Exec("UPDATE fetch_sources SET kufer_config = ? WHERE id = ?", req.KuferConfig, sourceID)
	}
	if req.CategoryFilter != nil {
		categoryFilterJSON, _ := json.Marshal(req.CategoryFilter)
		db.Exec("UPDATE fetch_sources SET category_filter = ? WHERE id = ?", string(categoryFilterJSON), sourceID)
	}
	if err := setFetchSourceWindow(int(sourceID), req.MaxPastDays, req.MaxFutureDays); err != nil {
		writeInternalError(w, err)
		return
	}
	db.Exec("UPDATE fetch_sources SET publish_mode = ?, missing_action = ?, sitemap_path = ? WHERE id = ?", req.PublishMode, req.MissingAction, req.SitemapPath, sourceID)
	if req.FetchIntervalHours != nil {
		db.Exec("UPDATE fetch_sources SET fetch_interval_hours = ? WHERE id = ?", *req.FetchIntervalHours, sourceID)
	}

	src := FetchSource{ID: int(sourceID), URL: req.URL, Type: req.Type, Tags: req.Tags, OrganizationID: req.OrganizationID, TemplateID: req.TemplateID, TemplateMode: req.TemplateMode, TemplateData: req.TemplateData, KuferConfig: req.KuferConfig, CategoryFilter: req.CategoryFilter, PublishMode: req.PublishMode, MissingAction: req.MissingAction, SitemapPath: req.SitemapPath}
	if robotsRule != "" {
		recordRobotsAck(&src, robotsRule, req.RobotsAckReason, resolveDisplayName(callerID))
	}
	if skipScheduledFetch(src) {
		// #2024: nothing to fetch; events arrive in the inbox once the
		// account accepts the follow.
		writeJSONStatus(w, http.StatusCreated, []Event{})
		return
	}
	allEvents, counts, err := importFromSource(r.Context(), src)
	if err != nil {
		recordFetchResult(src, 0, err)
		logging.Errorf("fetchurl: source_id=%d url=%q type=%s result=error caller=%d err=%v", src.ID, src.URL, src.Type, callerID, err)
		writeError(w, err.Error(), http.StatusBadGateway)
		return
	}
	recordFetchResult(src, len(allEvents), nil)
	logging.Infof("fetchurl: source_id=%d url=%q type=%s result=ok events=%d caller=%d", src.ID, src.URL, src.Type, len(allEvents), callerID)

	w.Header().Set("Content-Type", "application/json")
	if counts.AllNew() && len(allEvents) > 0 {
		w.WriteHeader(http.StatusCreated)
	}
	json.NewEncoder(w).Encode(allEvents)
}

type BulkSourceResult struct {
	URL        string `json:"url"`
	SourceID   int    `json:"source_id"`
	Events     int    `json:"events"`
	AllCreated bool   `json:"all_created"`
	Error      string `json:"error,omitempty"`
}

// DELETE /api/v1/fetchurl/{id}
func deleteFetchSource(w http.ResponseWriter, r *http.Request) {
	callerID, callerRole := callerFromRequest(r)
	if callerRole == RolePublisher {
		writeError(w, "Forbidden: publishers may not delete fetch sources", http.StatusForbidden)
		return
	}
	if callerRole != RoleAdmin && callerRole != RoleUser {
		writeError(w, "Forbidden", http.StatusForbidden)
		return
	}
	id := r.PathValue("id")
	if callerRole != RoleAdmin {
		src, err := scanFetchSource(db.QueryRow("SELECT "+fetchSourceCols+" FROM fetch_sources WHERE id = ?", id))
		if !rowOr404(w, err, "Fetch source not found") {
			return
		}
		if !requireExistingOrgMember(w, callerID, nullIntFromPtr(src.OrganizationID)) {
			return
		}
	}
	result, err := db.Exec("DELETE FROM fetch_sources WHERE id = ?", id)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	if n, _ := result.RowsAffected(); n == 0 {
		writeError(w, "Fetch source not found", http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// POST /api/v1/fetchurl/bulk-delete
func bulkDeleteFetchSources(w http.ResponseWriter, r *http.Request) {
	callerID, callerRole := callerFromRequest(r)
	if callerRole == RolePublisher {
		writeError(w, "Forbidden: publishers may not delete fetch sources", http.StatusForbidden)
		return
	}
	if callerRole != RoleAdmin && callerRole != RoleUser {
		writeError(w, "Forbidden", http.StatusForbidden)
		return
	}
	var req struct {
		IDs []int `json:"ids"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if len(req.IDs) == 0 {
		writeError(w, "ids required", http.StatusBadRequest)
		return
	}
	// #1316: was one SELECT per id to check org membership; batched into a
	// single WHERE id IN (...) lookup instead, same shape bulkFetchURLsByIDs
	// below already uses.
	toDelete := req.IDs
	if callerRole != RoleAdmin {
		memberOrgs := userOrgSet(callerID)
		args := make([]any, len(req.IDs))
		for i, id := range req.IDs {
			args[i] = id
		}
		query := "SELECT " + fetchSourceCols + " FROM fetch_sources WHERE id IN (" + sqlPlaceholders(len(req.IDs)) + ")"
		rows, err := db.Query(query, args...)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		toDelete = nil
		for rows.Next() {
			src, err := scanFetchSource(rows)
			if err != nil {
				continue
			}
			if src.OrganizationID != nil && memberOrgs[*src.OrganizationID] {
				toDelete = append(toDelete, src.ID)
			}
		}
		rows.Close()
	}
	for _, id := range toDelete {
		db.Exec("DELETE FROM fetch_sources WHERE id = ?", id)
	}
	w.WriteHeader(http.StatusNoContent)
}

// POST /api/v1/fetchurl/bulk-fetch
func bulkFetchURLsByIDs(w http.ResponseWriter, r *http.Request) {
	callerID, callerRole := callerFromRequest(r)
	if callerRole == RolePublisher {
		writeError(w, "Forbidden: publishers may not access fetch sources", http.StatusForbidden)
		return
	}
	if callerRole != RoleAdmin && callerRole != RoleUser {
		writeError(w, "Forbidden", http.StatusForbidden)
		return
	}
	var req struct {
		IDs []int `json:"ids"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if len(req.IDs) == 0 {
		writeError(w, "ids required", http.StatusBadRequest)
		return
	}

	args := make([]any, len(req.IDs))
	for i, id := range req.IDs {
		args[i] = id
	}
	query := "SELECT " + fetchSourceCols + " FROM fetch_sources WHERE id IN (" + sqlPlaceholders(len(req.IDs)) + ")"
	rows, err := db.Query(query, args...)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	defer rows.Close()
	memberOrgs := userOrgSet(callerID)
	var sources []FetchSource
	for rows.Next() {
		src, err := scanFetchSource(rows)
		if err != nil {
			continue
		}
		if callerRole != RoleAdmin {
			if src.OrganizationID == nil || !memberOrgs[*src.OrganizationID] {
				continue
			}
		}
		if skipScheduledFetch(src) {
			continue // #2024: push-only
		}
		sources = append(sources, src)
	}

	results := make([]BulkSourceResult, len(sources))
	var wg sync.WaitGroup
	ctx := r.Context()
	for i, src := range sources {
		wg.Add(1)
		go func(i int, src FetchSource) {
			defer wg.Done()
			events, counts, err := importFromSource(ctx, src)
			if err != nil {
				recordFetchResult(src, 0, err)
				results[i] = BulkSourceResult{URL: src.URL, SourceID: src.ID, Error: err.Error()}
				return
			}
			recordFetchResult(src, len(events), nil)
			results[i] = BulkSourceResult{URL: src.URL, SourceID: src.ID, Events: len(events), AllCreated: counts.AllNew()}
		}(i, src)
	}
	wg.Wait()

	writeJSON(w, results)
}

// POST /api/v1/fetchurl/bulk-assign-org
func bulkAssignFetchSourceOrg(w http.ResponseWriter, r *http.Request) {
	userRole := r.Header.Get("X-User-Role")
	if userRole != RoleAdmin {
		writeError(w, "Forbidden", http.StatusForbidden)
		return
	}
	var req struct {
		IDs            []int `json:"ids"`
		OrganizationID *int  `json:"organization_id"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if len(req.IDs) == 0 {
		writeError(w, "ids required", http.StatusBadRequest)
		return
	}
	for _, id := range req.IDs {
		db.Exec("UPDATE fetch_sources SET organization_id = ? WHERE id = ?", req.OrganizationID, id)
	}
	w.WriteHeader(http.StatusNoContent)
}
