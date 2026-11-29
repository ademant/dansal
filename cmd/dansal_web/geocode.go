package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/ademant/dansal/internal/logging"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ademant/dansal/internal/places"
)

// Online city fallback for /search's town filter (#977): when a visitor
// types a place that has no events (and so no match against the DB's known
// towns), this endpoint finds it so the radius filter can still be used,
// exactly like the existing "Locate me" flow.
//
// While typing it answers from the local GeoNames place table only (#1429):
// prefix plus typo-tolerant match in SQLite, for the countries configured in
// webmin. Nominatim is asked only when the visitor presses Enter (full=1)
// and the place table has nothing — its usage policy forbids autocomplete,
// and it doesn't match partial words anyway.

// cfg.dataRetentionDuration() (#1440, default 90 days) is how long a cached
// Nominatim result is served without re-fetching. City coordinates are
// effectively static, so this is generous; it's measured from first insert,
// not refreshed on reads (see setGeocodeCache). The same duration is the
// row's actual retention horizon: startDataRetentionSweep (db.go) deletes
// rows once they're this stale, instead of just skipping them at read time
// and leaving them in the table forever.

// geocodeMinQueryLen mirrors the frontend's own debounce/min-length gate —
// enforced again here since the endpoint is reachable directly.
const geocodeMinQueryLen = 3

// geocodeMinInterval paces outbound Nominatim requests globally (across all
// visitors), independent of the per-IP throttle, per Nominatim's usage
// policy (max ~1 request/second, and no parallel requests).
const geocodeMinInterval = 1100 * time.Millisecond

var (
	geocodeRateMu   sync.Mutex
	geocodeLastCall time.Time
)

// nominatimBaseURL is a package-level var (not a const) so tests can point
// it at an httptest server instead of the real Nominatim — mirrors
// tileUpstreams' swappable-for-tests pattern in tiles.go.
var nominatimBaseURL = "https://nominatim.openstreetmap.org"

// geocodeResult is the trimmed shape sent to the browser — just enough to
// label a suggestion and drive the radius filter.
type geocodeResult struct {
	Name   string  `json:"name"`
	Region string  `json:"region,omitempty"` // state, to tell same-named places apart
	Lat    float64 `json:"lat"`
	Lng    float64 `json:"lng"`
	Source string  `json:"src,omitempty"` // "geonames" for place-table hits (attribution)
}

// geocodePlaceLimit is how many place-table suggestions are returned.
const geocodePlaceLimit = 8

// nominatimItem mirrors the subset of Nominatim's /search response used here.
type nominatimItem struct {
	DisplayName string `json:"display_name"`
	Lat         string `json:"lat"`
	Lon         string `json:"lon"`
}

func geocodeHandler(cfg *Config, db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ip := getClientIP(r)
		if geocodeThrottle.isBlocked(ip) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(`{"error":"rate limit exceeded"}`))
			return
		}
		geocodeThrottle.record(ip)

		q := strings.TrimSpace(r.URL.Query().Get("q"))
		if len(q) < geocodeMinQueryLen {
			http.Error(w, "q must be at least 3 characters", http.StatusBadRequest)
			return
		}
		full := r.URL.Query().Get("full") == "1"

		w.Header().Set("Content-Type", "application/json")
		if siteCfg != nil {
			if countries := siteCfg.PlaceCountries(); len(countries) > 0 {
				// #1459: a postcode-shaped query ("72108") searches the
				// postcodes table instead of place names — digits never
				// prefix-match a town name, so Search would always return
				// nothing for these.
				var found []places.Result
				var err error
				if places.IsPostcodeQuery(q) {
					found, err = places.SearchPostcodes(db, countries, q, geocodePlaceLimit)
				} else {
					found, err = places.Search(db, countries, q, geocodePlaceLimit)
				}
				if err != nil {
					logging.Errorf("geocode: place search: %v", err)
				}
				if len(found) > 0 {
					out := make([]geocodeResult, 0, len(found))
					for _, p := range found {
						out = append(out, geocodeResult{Name: p.Name, Region: p.Region, Lat: p.Lat, Lng: p.Lng, Source: "geonames"})
					}
					json.NewEncoder(w).Encode(out)
					return
				}
			}
		}
		if !full {
			w.Write([]byte("[]"))
			return
		}

		cacheKey := strings.ToLower(q)
		if cached, ok := getGeocodeCache(db, cacheKey, cfg.dataRetentionDuration()); ok {
			w.Write([]byte(cached))
			return
		}

		results, err := fetchNominatim(r.Context(), cfg, q)
		if err != nil {
			logHTTPError(w, r, err, "geocode lookup failed", http.StatusBadGateway)
			return
		}

		b, err := json.Marshal(results)
		if err != nil {
			logHTTPError(w, r, err, "could not encode results", http.StatusInternalServerError)
			return
		}
		_ = setGeocodeCache(db, cacheKey, string(b))
		w.Write(b)
	}
}

// fetchNominatim queries Nominatim's /search endpoint. For a postcode-shaped
// query (#1459) it searches by postalcode (scoped to the configured
// countries, since Nominatim's postcode index isn't geographically
// restricted otherwise); for anything else it restricts to settlement-level
// results (city/town/village) so street addresses and POIs don't clutter
// city-radius suggestions — postcode results have no featureType to filter
// on, so the two modes use different parameter sets entirely.
func fetchNominatim(ctx context.Context, cfg *Config, q string) ([]geocodeResult, error) {
	params := url.Values{
		"format":         {"json"},
		"limit":          {"5"},
		"addressdetails": {"0"},
	}
	if places.IsPostcodeQuery(q) {
		params.Set("postalcode", q)
		if siteCfg != nil {
			if countries := siteCfg.PlaceCountries(); len(countries) > 0 {
				params.Set("countrycodes", strings.ToLower(strings.Join(countries, ",")))
			}
		}
	} else {
		params.Set("q", q)
		params.Set("featureType", "settlement")
	}
	body, err := nominatimGet(ctx, cfg, "/search", params)
	if err != nil {
		return nil, err
	}

	var items []nominatimItem
	if err := json.Unmarshal(body, &items); err != nil {
		return nil, err
	}

	results := make([]geocodeResult, 0, len(items))
	for _, it := range items {
		lat, err1 := strconv.ParseFloat(it.Lat, 64)
		lng, err2 := strconv.ParseFloat(it.Lon, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		results = append(results, geocodeResult{Name: it.DisplayName, Lat: lat, Lng: lng})
	}
	return results, nil
}

// nominatimMaxBody caps how much of an upstream Nominatim response is read,
// guarding against a misbehaving/compromised upstream — real responses here
// are at most a few KB per result.
const nominatimMaxBody = 1 << 20 // 1MB

// nominatimUserAgent builds the User-Agent Nominatim's usage policy
// requires (https://operations.osmfoundation.org/policies/nominatim/) —
// shared by every dansal_web call to Nominatim, direct (fetchNominatim) or
// proxied (nominatimGeocodeSearchHandler/nominatimGeocodeReverseHandler).
func nominatimUserAgent(cfg *Config) string {
	contact := cfg.SecurityContact
	if contact == "" {
		contact = "https://" + cfg.Domain
	}
	return fmt.Sprintf("dansal-web/1.0 (+https://%s; %s)", cfg.Domain, contact)
}

// nominatimGet waits for the shared pacing slot (waitGeocodeSlot), issues a
// GET to Nominatim at path with the given query params, and returns the raw
// response body. Every dansal_web call to Nominatim goes through this one
// function, so the combined outbound rate — regardless of which feature or
// how many concurrent local users triggered it — never exceeds Nominatim's
// ~1 request/second policy.
func nominatimGet(ctx context.Context, cfg *Config, path string, params url.Values) ([]byte, error) {
	if err := waitGeocodeSlot(ctx); err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, nominatimBaseURL+path+"?"+params.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", nominatimUserAgent(cfg))

	httpClient := &http.Client{Timeout: 10 * time.Second}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("nominatim returned %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, nominatimMaxBody))
}

// nominatimLangPattern matches the shape of every lang value dansal's own
// JS actually sends (document.documentElement.lang, e.g. "de", or
// nominatimLang()'s comma-joined region fallbacks, e.g. "ca,fr,it") — a
// defensive allowlist for a value that ends up in an outbound query param
// to a third party, rather than passing arbitrary client input through.
var nominatimLangPattern = regexp.MustCompile(`^[a-zA-Z]{2}(-[a-zA-Z]{2})?(,[a-zA-Z]{2}(-[a-zA-Z]{2})?){0,4}$`)

func sanitizeNominatimLang(lang string) string {
	if nominatimLangPattern.MatchString(lang) {
		return lang
	}
	return ""
}

// clampGeocodeLimit parses raw as a result-count limit, defaulting to 5 and
// capping at 10 — every current caller asks for 1, 5, or 8.
func clampGeocodeLimit(raw string) string {
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		n = 5
	} else if n > 10 {
		n = 10
	}
	return strconv.Itoa(n)
}

// nominatimGeocodeSearchHandler is GET /search/geocode/search — a general
// (not settlement-restricted) Nominatim address search, proxied server-side
// so the browser never talks to Nominatim directly (#1313): a browser
// fetch() can't set the User-Agent Nominatim's policy requires (it's a
// forbidden header), and independent page loads have no way to coordinate
// the required shared pacing among themselves. Shares geocodeThrottle
// (per-IP) with the settlement-only /search/geocode endpoint above, and
// nominatimGet's pacing with every other Nominatim call in this file — used
// by both admin location-entry forms and the public board-post/
// suggest-event location pickers.
//
// Since it has to stay reachable without a login (the public pages above
// have none), it's gated instead by two cheaper layers (#1314):
//   - checkAdminOrigin: same-host Origin/Referer check when either header
//     is present, allowing requests through when both are absent (the same
//     shape #748 already uses for admin POST CSRF protection — but here the
//     caller is typically a direct scripted requester who controls its own
//     headers, so on its own this only deters casual/naive reuse, not a
//     deliberate scraper).
//   - a valid session (the admin callers) OR a valid geo_token (the public
//     callers) — geo_token is a stateless HMAC'd timestamp (newFormToken/
//     validGeoToken, formguard.go) that a caller can only have gotten by
//     actually loading one of dansal's own pages first; unlike the
//     one-time _form_token the public POST pipelines use, it isn't
//     consumed on use, since a page can fire several searches before (or
//     instead of) ever submitting its real form.
func nominatimGeocodeSearchHandler(cfg *Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !checkAdminOrigin(r) {
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`[]`))
			return
		}
		if getSessionUser(r) == nil && !validGeoToken(r.URL.Query().Get("geo_token"), stdFormMaxAge(cfg)) {
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`[]`))
			return
		}

		ip := getClientIP(r)
		if geocodeThrottle.isBlocked(ip) {
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(`[]`))
			return
		}
		geocodeThrottle.record(ip)

		q := strings.TrimSpace(r.URL.Query().Get("q"))
		if q == "" {
			http.Error(w, "q is required", http.StatusBadRequest)
			return
		}
		params := url.Values{
			"format":         {"json"},
			"q":              {q},
			"limit":          {clampGeocodeLimit(r.URL.Query().Get("limit"))},
			"addressdetails": {"1"},
		}
		if lang := sanitizeNominatimLang(r.URL.Query().Get("lang")); lang != "" {
			params.Set("accept-language", lang)
		}
		body, err := nominatimGet(r.Context(), cfg, "/search", params)
		if err != nil {
			logHTTPError(w, r, err, "geocode search failed", http.StatusBadGateway)
			return
		}
		w.Write(body)
	}
}

// nominatimGeocodeReverseHandler is GET /search/geocode/reverse — see
// nominatimGeocodeSearchHandler above for why this is proxied server-side
// rather than called from the browser directly. Unlike search, every
// current caller (admin_location_edit.html, admin_event_form.html,
// admin_locations_maintenance.html) is an admin-only page — no public form
// does reverse geocoding — so this stays behind requireLogin rather than
// being reachable by anyone the way the public search proxy has to be.
func nominatimGeocodeReverseHandler(cfg *Config, db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := requireLogin(w, r); !ok {
			return
		}
		ip := getClientIP(r)
		w.Header().Set("Content-Type", "application/json")
		if geocodeThrottle.isBlocked(ip) {
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(`{"error":"rate limit exceeded"}`))
			return
		}
		geocodeThrottle.record(ip)

		lat := r.URL.Query().Get("lat")
		lon := r.URL.Query().Get("lon")
		if _, err := strconv.ParseFloat(lat, 64); err != nil {
			http.Error(w, "lat is required", http.StatusBadRequest)
			return
		}
		if _, err := strconv.ParseFloat(lon, 64); err != nil {
			http.Error(w, "lon is required", http.StatusBadRequest)
			return
		}
		lang := sanitizeNominatimLang(r.URL.Query().Get("lang"))
		latKey, lonKey := reverseGeocodeKey(lat), reverseGeocodeKey(lon)
		if body, ok := getReverseGeocodeCache(db, latKey, lonKey, lang, geocodeReverseCacheTTL); ok {
			w.Write(body)
			return
		}

		params := url.Values{"format": {"json"}, "lat": {lat}, "lon": {lon}, "addressdetails": {"1"}}
		if lang != "" {
			params.Set("accept-language", lang)
		}
		body, err := nominatimGet(r.Context(), cfg, "/reverse", params)
		if err != nil {
			logHTTPError(w, r, err, "geocode reverse failed", http.StatusBadGateway)
			return
		}
		if len(body) > 0 {
			if err := setReverseGeocodeCache(db, latKey, lonKey, lang, body); err != nil {
				logging.Warnf("geocode reverse: cache store: %v", err)
			}
		}
		w.Write(body)
	}
}

// geocodeReverseCacheTTL bounds how long a cached reverse lookup is served
// before it is fetched from Nominatim again (#1549).
const geocodeReverseCacheTTL = 90 * 24 * time.Hour

// reverseGeocodeKey rounds a coordinate string to 4 decimal places (~11 m),
// the granularity reverse-geocode results are cached at (#1549). raw has
// already passed strconv.ParseFloat in the handler. "-0.0000" is folded to
// "0.0000" so a coordinate just below zero doesn't form a separate key.
func reverseGeocodeKey(raw string) string {
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return raw
	}
	key := strconv.FormatFloat(f, 'f', 4, 64)
	if key == "-0.0000" {
		key = "0.0000"
	}
	return key
}

// waitGeocodeSlot blocks until at least geocodeMinInterval has passed since
// the last outbound Nominatim call, or the request context is cancelled.
func waitGeocodeSlot(ctx context.Context) error {
	geocodeRateMu.Lock()
	wait := geocodeMinInterval - time.Since(geocodeLastCall)
	if wait < 0 {
		wait = 0
	}
	geocodeLastCall = time.Now().Add(wait)
	geocodeRateMu.Unlock()

	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
