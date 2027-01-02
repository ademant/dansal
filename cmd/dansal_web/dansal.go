package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/ademant/dansal/internal/logging"
	"io"
	"maps"
	"math/rand"
	"mime/multipart"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// cacheEntry holds a cached value and when it was fetched.
type cacheEntry[T any] struct {
	val       T
	fetchedAt time.Time
	etag      string // ETag from the last successful response, for conditional GETs
}

// EntityRedirect is returned by the API for a public resource that was merged
// into another resource. It contains IDs so the web layer owns canonical URL
// construction rather than persisting presentation URLs in the API database.
type EntityRedirect struct {
	Entity string `json:"entity"`
	OldID  int    `json:"old_id"`
	NewID  int    `json:"new_id"`
}

const (
	// #2145: the list caches revalidate with If-None-Match (API list ETags
	// built from per-table write counters), so their TTLs are only a burst
	// guard, like eventsTTL — a change from any write path (imports, API
	// clients, dansal_admin, webmin) shows within seconds.
	orgsTTL      = 2 * time.Second
	dancesTTL    = 2 * time.Second
	tagsTTL      = 2 * time.Second
	musiciansTTL = 2 * time.Second
	locationsTTL = 2 * time.Second
	eventsTTL    = 2 * time.Second // #1423: burst guard only — GetEvents revalidates via ETag (304 ≈ 5 ms), so changes made outside dansal-web show within seconds

	// maxAPIErrorBody caps how much of an API error response apiErr and
	// apiErrorMessage read before giving up — enough for a JSON error payload.
	maxAPIErrorBody = 4096
	// apiListLimit is the API's list pagination limit used whenever a caller
	// wants the whole table (orgs, musicians, instructors, locations, events).
	apiListLimit = 1000
	// adminListPageSize is the default page size for admin event lists
	// (offset pagination). Admin pages fetch the full apiListLimit instead
	// whenever any filter is active, so in-memory filtering stays complete.
	adminListPageSize = 100
	// retryJitterMin/retryJitterMax bound the randomized delay (ms) between the
	// two attempts of the GET retry loop, to avoid thundering-herd retries.
	retryJitterMin = 50
	retryJitterMax = 150
	// fastCallTimeout bounds every do()/getWithHeader() call -- i.e. every
	// backend call except the multipart image/avatar uploads, which bypass
	// both and call c.HTTP directly, keeping the full 180s client timeout for
	// the backend's own slow AVIF re-encode (#1321). context.WithTimeout only
	// ever shortens an existing deadline, so this is safe to apply
	// unconditionally: a caller with its own longer-lived ctx (e.g. a
	// background goroutine's 5-minute context) still gets that ctx back for
	// everything else in its flow -- only this one HTTP call is bounded.
	fastCallTimeout = 15 * time.Second
)

type DansalClient struct {
	BaseURL string
	HTTP    *http.Client

	// InternalSecret, when set, is sent as X-Dansal-Internal on backend API
	// calls so dansal's rate limiter doesn't bucket all of dansal-web's
	// requests under the shared loopback IP.
	InternalSecret string

	// FetchRunTimeout bounds RunFetchSource's call only (#1395); every other
	// call keeps the shared fastCallTimeout. Zero falls back to
	// fastCallTimeout, so a client built without setting this (e.g. in a
	// test) behaves exactly as before.
	FetchRunTimeout time.Duration

	mu        sync.Mutex
	orgsCache cacheEntry[[]Organization]
	// orgsMissRefresh is when OrgBySlug last bypassed the org list cache
	// for an unknown slug (#2080); limits that to once per orgsMissMinGap.
	orgsMissRefresh time.Time
	dancesCache     cacheEntry[[]Dance]
	tagsCache       cacheEntry[[]Tag]
	musiciansCache  cacheEntry[[]Musician]
	locationsCache  cacheEntry[[]Location]
	eventsCache     cacheEntry[[]Event]
	futureCache     cacheEntry[[]Event] // #2168: every future published event, see GetFutureEventsCached
	homeWeekCache   cacheEntry[[]Event] // #2147: rest of the current week, see GetHomeEvents
	homeWeekPath    string              // request path homeWeekCache belongs to (changes weekly)
	eventsTotal     int                 // total future published events server-side, from X-Total-Count; see EventsTotal
	infoCache       cacheEntry[DansalInfo]
}

// setInternalHeader marks req as an internal backend call so dansal's rate
// limiter exempts it (see RateLimitMiddleware/ConnLimitMiddleware in
// cmd/dansal/main.go). Not set on Login/CertLogin/UseMagicLogin, which must
// remain subject to per-visitor login rate limiting.
func (c *DansalClient) setInternalHeader(req *http.Request) {
	if c.InternalSecret != "" {
		req.Header.Set("X-Dansal-Internal", c.InternalSecret)
	}
}

// visitorIPKey is the context key of withVisitorIP.
type visitorIPKey struct{}

// withVisitorIP makes API calls made with the returned context name r's
// visitor in X-Forwarded-For, so the API's per-IP login limits count the
// visitor and not dansal-web, which all visitors share (#2384).
func withVisitorIP(ctx context.Context, r *http.Request) context.Context {
	return context.WithValue(ctx, visitorIPKey{}, getClientIP(r))
}

// setVisitorIP adds the address withVisitorIP put into req's context, if any.
func setVisitorIP(req *http.Request) {
	if ip, _ := req.Context().Value(visitorIPKey{}).(string); ip != "" {
		req.Header.Set("X-Forwarded-For", ip)
	}
}

// cached fetches from cache when fresh; otherwise calls fetch and stores the result.
// On fetch error, returns the previous stale value if one exists so a transient
// API outage does not blank pages that were working moments before.
// Concurrent cache misses may trigger multiple fetches (thundering-herd at small scale is fine).
func cached[T any](mu *sync.Mutex, entry *cacheEntry[T], ttl time.Duration, fetch func() (T, error)) (T, error) {
	mu.Lock()
	if !entry.fetchedAt.IsZero() && time.Since(entry.fetchedAt) < ttl {
		v := entry.val
		mu.Unlock()
		return v, nil
	}
	// Snapshot stale value before releasing the lock so we can fall back to it.
	hasStale := !entry.fetchedAt.IsZero()
	var stale T
	if hasStale {
		stale = entry.val
	}
	mu.Unlock()
	val, err := fetch()
	if err != nil {
		if hasStale {
			return stale, nil // serve stale rather than an error; next request retries
		}
		var zero T
		return zero, err
	}
	mu.Lock()
	etag := entry.etag // GetEvents' conditional-GET ETag survives a cache store
	*entry = cacheEntry[T]{val: val, fetchedAt: time.Now(), etag: etag}
	mu.Unlock()
	return val, nil
}

// cachedSlice is cached for lists. Every caller gets its own copy, so sorting,
// filtering in place or setting a field of an element never reaches the cache
// or another request (#2422). The copy is shallow: nested slices, maps and
// pointers (Children, Tags, Location, ...) are still shared and read-only;
// clone them before writing. All list caches must go through here.
func cachedSlice[T any](mu *sync.Mutex, entry *cacheEntry[[]T], ttl time.Duration, fetch func() ([]T, error)) ([]T, error) {
	val, err := cached(mu, entry, ttl, fetch)
	return slices.Clone(val), err
}

func (c *DansalClient) invalidateOrgs() {
	c.mu.Lock()
	c.orgsCache.fetchedAt = time.Time{}
	c.mu.Unlock()
}

// orgsMissMinGap is the shortest interval between two cache-bypassing
// org list fetches caused by an unknown slug (#2080), so probes for random
// slugs can't turn every miss into a full list fetch.
const orgsMissMinGap = 5 * time.Second

// OrgBySlug returns the organization whose effective slug is slug, and
// whether one exists. A miss in the cached list (orgsTTL) refetches the
// list once, bypassing the cache, before reporting "not found": an org
// created through the API or admin CLI after the cache was filled must be
// reachable at once, not 404 until the cache expires (#2080).
func (c *DansalClient) OrgBySlug(ctx context.Context, slug string) (Organization, bool, error) {
	find := func() (Organization, bool, error) {
		orgs, err := c.GetOrganizations(ctx)
		if err != nil {
			return Organization{}, false, err
		}
		for _, o := range orgs {
			if effectiveSlug(o) == slug {
				return o, true, nil
			}
		}
		return Organization{}, false, nil
	}
	if o, ok, err := find(); ok || err != nil {
		return o, ok, err
	}
	c.mu.Lock()
	refresh := time.Since(c.orgsMissRefresh) >= orgsMissMinGap
	if refresh {
		c.orgsMissRefresh = time.Now()
		c.orgsCache.fetchedAt = time.Time{}
	}
	c.mu.Unlock()
	if !refresh {
		return Organization{}, false, nil
	}
	return find()
}

func (c *DansalClient) invalidateMusicians() {
	c.mu.Lock()
	c.musiciansCache.fetchedAt = time.Time{}
	c.mu.Unlock()
}

func (c *DansalClient) invalidateDances() {
	c.mu.Lock()
	c.dancesCache.fetchedAt = time.Time{}
	c.mu.Unlock()
}

func (c *DansalClient) invalidateLocations() {
	c.mu.Lock()
	c.locationsCache.fetchedAt = time.Time{}
	c.mu.Unlock()
}

func (c *DansalClient) invalidateEvents() {
	c.mu.Lock()
	c.eventsCache.fetchedAt = time.Time{}
	c.futureCache.fetchedAt = time.Time{}
	c.mu.Unlock()
}

// OrgStatRecord is returned by GetOrgStats: per-org event/location/source/board-entry counts.
type OrgStatRecord struct {
	ID              int `json:"id"`
	EventCount      int `json:"event_count"`
	LocationCount   int `json:"location_count"`
	SourceCount     int `json:"source_count"`
	BoardEntryCount int `json:"board_entry_count"`
}

// GetOrgStats returns a map of org ID → counts, fetched via a single aggregation query.
func (c *DansalClient) GetOrgStats(ctx context.Context) (map[int]OrgStatRecord, error) {
	var records []OrgStatRecord
	if err := c.get(ctx, "/api/v1/organizations/stats", &records); err != nil {
		return nil, err
	}
	m := make(map[int]OrgStatRecord, len(records))
	for _, r := range records {
		m[r.ID] = r
	}
	return m, nil
}

// RefBundle holds slow-changing reference lists needed by admin forms.
type RefBundle struct {
	Orgs        []Organization
	Locations   []Location
	Musicians   []Musician
	Dances      []Dance
	Instructors []Instructor
}

// FetchRefBundle loads all reference lists in parallel (cache hits are in-memory).
func (c *DansalClient) FetchRefBundle(ctx context.Context) RefBundle {
	var b RefBundle
	var wg sync.WaitGroup
	wg.Add(5)
	go func() { defer wg.Done(); b.Orgs, _ = c.GetOrganizations(ctx) }()
	go func() { defer wg.Done(); b.Locations, _ = c.GetLocations(ctx) }()
	go func() { defer wg.Done(); b.Musicians, _ = c.GetMusicians(ctx) }()
	go func() { defer wg.Done(); b.Dances, _ = c.GetDances(ctx) }()
	go func() { defer wg.Done(); b.Instructors, _ = c.GetInstructors(ctx) }()
	wg.Wait()
	return b
}

// apiHTTPError carries the dansal API's error message separately from its
// formatted Error() string, so callers that want to show the raw message to
// an end user (#973) don't have to parse it back out of "dansal API 400: ...".
type apiHTTPError struct {
	StatusCode int
	Message    string
	ErrorID    string
	// ErrorCode is a stable machine-readable value (writeErrorCode, #1376)
	// some API errors carry alongside Message, for callers that need to
	// react to a specific condition — e.g. translating a public-form error
	// for an anonymous submitter instead of passing the API's English
	// Message straight through. Empty when the API used plain writeError.
	ErrorCode string
	// Field is the request property a refusal concerns (#2215, #2217), e.g.
	// "name" or "start_time"; empty when the API named none.
	Field string
}

func (e *apiHTTPError) Error() string {
	if e.ErrorID != "" {
		return fmt.Sprintf("dansal API %d: %s (error_id: %s)", e.StatusCode, e.Message, e.ErrorID)
	}
	return fmt.Sprintf("dansal API %d: %s", e.StatusCode, e.Message)
}

// apiErrUserMessage returns the user-safe message from an apiHTTPError, or ""
// for any other error type (network errors, etc. should fall back to a
// generic message rather than leaking Go error text to the browser). Not to
// be confused with apiErrorMessage(resp), which extracts straight from a
// still-open response body.
func apiErrUserMessage(err error) string {
	var ae *apiHTTPError
	if errors.As(err, &ae) {
		return ae.Message
	}
	return ""
}

// feedSuggestErrorI18nKeys maps a writeErrorCode value (cmd/dansal's
// fetchurl_suggest.go) to the i18n key that explains it to an anonymous
// submitter (#1376) — apiErrUserMessageT prefers this over the API's raw
// English Message when a code is present and mapped.
var feedSuggestErrorI18nKeys = map[string]string{
	"no_machine_readable_events": "fetch_suggest_error_no_machine_events",
	"no_events_in_feed":          "fetch_suggest_error_no_events",
}

// apiErrUserMessageT is apiErrUserMessage plus the error_code -> i18n
// translation above, for callers rendering a message to a public/anonymous
// audience (the feed-suggestion form) rather than an admin who can be shown
// the raw API string. Falls back to apiErrUserMessage's behavior when err
// carries no mapped code.
func apiErrUserMessageT(r *http.Request, i18n *I18n, err error) string {
	var ae *apiHTTPError
	if errors.As(err, &ae) && ae.ErrorCode != "" {
		if key, ok := feedSuggestErrorI18nKeys[ae.ErrorCode]; ok {
			return i18n.T(r, key)
		}
	}
	return apiErrUserMessage(err)
}

// apiErrField / apiErrCode: the refused field and its error_code (#2217),
// "" for other errors.
func apiErrField(err error) string {
	var ae *apiHTTPError
	if errors.As(err, &ae) {
		return ae.Field
	}
	return ""
}

func apiErrCode(err error) string {
	var ae *apiHTTPError
	if errors.As(err, &ae) {
		return ae.ErrorCode
	}
	return ""
}

func apiErr(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var body struct {
		Error     string `json:"error"`
		ErrorID   string `json:"error_id"`
		ErrorCode string `json:"error_code"`
		Field     string `json:"field"`
	}
	if json.Unmarshal(b, &body) == nil && body.Error != "" {
		return &apiHTTPError{StatusCode: resp.StatusCode, Message: body.Error, ErrorID: body.ErrorID, ErrorCode: body.ErrorCode, Field: body.Field}
	}
	if msg := strings.TrimSpace(string(b)); msg != "" {
		return &apiHTTPError{StatusCode: resp.StatusCode, Message: msg}
	}
	return fmt.Errorf("dansal API: %s", resp.Status)
}

// Sentinel errors returned for specific HTTP statuses. Their messages keep the
// exact strings older callers compared with err.Error() (e.g. "expired"), so
// errors.Is comparisons and string checks both keep working.
var (
	errNotFound           = errors.New("not found")
	errForbidden          = errors.New("forbidden")
	errExpired            = errors.New("expired")
	errInvalid            = errors.New("invalid")
	errConflict           = errors.New("conflict")
	errRateLimited        = errors.New("rate limit exceeded")
	errServiceUnavailable = errors.New("service unavailable")
)

// classifyAPIError maps an apiHTTPError whose status falls into a known class
// (409 conflict, 429 rate limited, 503 unavailable) onto the matching sentinel
// so callers can compare with errors.Is instead of sniffing error strings.
// Any other error is returned unchanged.
func classifyAPIError(err error) error {
	var ae *apiHTTPError
	if errors.As(err, &ae) {
		switch ae.StatusCode {
		case http.StatusConflict:
			return errConflict
		case http.StatusTooManyRequests:
			return errRateLimited
		case http.StatusServiceUnavailable:
			return errServiceUnavailable
		}
	}
	return err
}

// do runs a single request against the dansal API. It sets the internal
// header, adds the Bearer token when token != "", sends an application/json
// body when body != nil, checks the response status against okStatus (default
// 200 OK), and decodes the JSON body into out when out != nil. This collapses
// the ~90 identical authed → status-check → decode blocks that previously made
// up most of the client.
// do is the shared request+auth+status-check+decode helper nearly every
// backend call goes through. GET requests get a couple of bounded retries
// (same jitter as getWithHeader) on a transient 429/503 from dansal's own
// rate/connection limiter -- e.g. a saturated or momentarily misconfigured
// internal_shared_secret exemption (#1118) -- instead of failing the page
// render on the very first hit (#1119). Never retried for non-GET: POST/PUT
// /PATCH/DELETE aren't safe to resend blindly.
func (c *DansalClient) do(ctx context.Context, method, path, token string, body []byte, out any, okStatus ...int) error {
	return c.doWithTimeout(ctx, fastCallTimeout, method, path, token, body, out, okStatus...)
}

// doWithTimeout is do() with an explicit timeout instead of the shared
// fastCallTimeout -- used by RunFetchSource (#1395), which can legitimately
// take much longer than do()'s other, fast callers.
func (c *DansalClient) doWithTimeout(ctx context.Context, timeout time.Duration, method, path, token string, body []byte, out any, okStatus ...int) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var bodyReader io.Reader = http.NoBody
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}
	if len(okStatus) == 0 {
		okStatus = []int{http.StatusOK}
	}
	attempts := 1
	if method == http.MethodGet {
		attempts = 2
	}

	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			jitter := time.Duration(retryJitterMin+rand.Intn(retryJitterMax-retryJitterMin)) * time.Millisecond
			select {
			case <-time.After(jitter):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, bodyReader)
		if err != nil {
			return err
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		c.setInternalHeader(req)
		setVisitorIP(req)
		resp, err := c.HTTP.Do(req)
		if err != nil {
			// Transport-level error (connection refused/reset, dial timeout —
			// e.g. dansal restarting mid-deploy) is exactly the transient
			// failure #1119 was meant to survive on GET; retry it the same as
			// a 429/503 response instead of failing the page render outright.
			if attempt+1 < attempts {
				lastErr = err
				continue
			}
			return err
		}
		ok := false
		for _, s := range okStatus {
			if resp.StatusCode == s {
				ok = true
				break
			}
		}
		if !ok && attempt+1 < attempts && (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable) {
			lastErr = apiErr(resp)
			resp.Body.Close()
			continue
		}
		return decodeAPIResponse(resp, out, okStatus...)
	}
	return lastErr
}

// decodeAPIResponse is the shared tail of a dansal API request once its
// response has arrived: closes resp.Body, maps the status onto a sentinel
// (404→errNotFound, 403→errForbidden, 410→errExpired) when it's not one of
// okStatus (default 200 OK), and otherwise decodes resp.Body into out (when
// out != nil). Used by do()/doWithTimeout and by doMergePatch, so a
// non-default Content-Type caller doesn't have to hand-roll the same status
// switch (#1517).
func decodeAPIResponse(resp *http.Response, out any, okStatus ...int) error {
	defer resp.Body.Close()
	if len(okStatus) == 0 {
		okStatus = []int{http.StatusOK}
	}
	for _, s := range okStatus {
		if resp.StatusCode == s {
			if out != nil {
				return json.NewDecoder(resp.Body).Decode(out)
			}
			return nil
		}
	}
	switch resp.StatusCode {
	case http.StatusNotFound:
		return errNotFound
	case http.StatusForbidden:
		return errForbidden
	case http.StatusGone:
		return errExpired
	}
	return apiErr(resp)
}

// doMergePatch issues a PATCH with an application/merge-patch+json body
// (RFC 7396 partial update — only the fields the caller marshaled are
// touched, letting a sparse struct/map patch over existing values instead
// of resetting omitted fields to their zero value) through the same
// auth+status-check+decode path do() uses for application/json. Collapses
// the ~7 call sites that each hand-rolled do()'s request/response handling
// just to set this one non-default header (#1517). Not retried — do()
// already only retries GET, and PATCH isn't safe to resend blindly either.
func (c *DansalClient) doMergePatch(ctx context.Context, path, token string, body []byte, out any, okStatus ...int) error {
	ctx, cancel := context.WithTimeout(ctx, fastCallTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, c.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/merge-patch+json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	return decodeAPIResponse(resp, out, okStatus...)
}

type Event struct {
	ID                 int             `json:"id"`
	Title              string          `json:"title"`
	Description        string          `json:"description"`
	StartTime          string          `json:"start_time"`
	EndTime            string          `json:"end_time"`
	HasBall            bool            `json:"has_ball"`
	HasWorkshop        bool            `json:"has_workshop"`
	HasFestival        bool            `json:"has_festival"`
	WorkshopDifficulty string          `json:"workshop_difficulty,omitempty"`
	IsCancelled        bool            `json:"is_cancelled"`
	NoLiveMusic        bool            `json:"no_live_music,omitempty"`
	Tags               []string        `json:"tags"`
	IsPublished        bool            `json:"is_published"`
	ShortCode          string          `json:"short_code"`
	URL                string          `json:"url,omitempty"`
	ImageURL           string          `json:"image_url,omitempty"`
	ImageAIGenerated   bool            `json:"image_ai_generated,omitempty"`
	OrganizationID     *int            `json:"organization_id,omitempty"`
	LocationID         *int            `json:"location_id,omitempty"`
	Location           *Location       `json:"location,omitempty"`
	Attributes         map[string]bool `json:"attributes,omitempty"`
	FloorCondition     string          `json:"floor_condition,omitempty"`
	// AttendanceMode (#2044): "offline" (in person), "online" or "mixed"
	// (hybrid); OnlineURL is the stream/meeting link for online and mixed.
	AttendanceMode string `json:"attendance_mode,omitempty"`
	OnlineURL      string `json:"online_url,omitempty"`
	// ImportRejected (#2026): an admin rejected this imported event.
	ImportRejected bool `json:"import_rejected,omitempty"`
	// SourceMissing (#2028): missing from two runs of its fetch source.
	SourceMissing bool `json:"source_missing,omitempty"`
	// RemoteImageURL/Alt (#2034): an approved fediverse photo, shown where
	// ImageURL is empty. Absolute, remote — never append ?w=/?format=.
	RemoteImageURL       string           `json:"remote_image_url,omitempty"`
	RemoteImageAlt       string           `json:"remote_image_alt,omitempty"`
	RemoteImageSource    string           `json:"remote_image_source,omitempty"`
	ContactName          string           `json:"contact_name,omitempty"`
	ContactEmail         string           `json:"contact_email,omitempty"`
	BookingURL           string           `json:"booking_url,omitempty"`
	Availability         string           `json:"availability,omitempty"`
	TicketsTotal         int              `json:"tickets_total,omitempty"`
	BookingEnabled       bool             `json:"booking_enabled,omitempty"`
	ReservationRequested bool             `json:"reservation_requested,omitempty"`
	Food                 string           `json:"food,omitempty"`
	Drink                string           `json:"drink,omitempty"`
	Pricing              *Pricing         `json:"pricing,omitempty"`
	Locations            []Location       `json:"locations,omitempty"`
	Musicians            []Musician       `json:"musicians,omitempty"`
	Instructors          []Instructor     `json:"instructors,omitempty"`
	DanceNames           []string         `json:"dance_names,omitempty"`
	Timetable            []TimetableEntry `json:"timetable,omitempty"`
	TimetableTracks      []TimetableTrack `json:"timetable_tracks,omitempty"`
	// TimetableRoomOrder (#1278) persists the admin timetable editor's
	// room-column drag order (#1237) — a list of location IDs in display
	// order. Empty means no custom order saved yet.
	TimetableRoomOrder []int `json:"timetable_room_order,omitempty"`
	// BoardUpdatedAt (#1279): newest created_at across this event's visible
	// board posts/images, set only by the single-event GET. See
	// eventHandler's conditional-GET check in frontend.go.
	BoardUpdatedAt string `json:"board_updated_at,omitempty"`
	// MatrixRoomURL (#2136): the event's public board room on Matrix.
	MatrixChat    bool   `json:"matrix_chat,omitempty"` // #2159
	MatrixRoomURL string `json:"matrix_room_url,omitempty"`
	// BoardCounts (#1716) and BoardLatestAt (#1722) — see cmd/dansal's doc
	// comments. BoardCounts is "0,0,0,0" when none (omitempty → absent in JSON).
	BoardCounts            string `json:"board_counts,omitempty"`
	BoardLatestAt          int64  `json:"board_latest_at,omitempty"`
	CreatedAt              string `json:"created_at"`
	Source                 string `json:"source,omitempty"`
	SourceURL              string `json:"source_url,omitempty"`
	ChangedAt              string `json:"changed_at,omitempty"`
	ChangedBy              string `json:"changed_by,omitempty"`
	FetchSourceID          int    `json:"fetch_source_id,omitempty"`
	Editable               bool   `json:"editable,omitempty"`
	Cancelable             bool   `json:"cancelable,omitempty"`
	Deletable              bool   `json:"deletable,omitempty"`
	CreatedByID            *int   `json:"created_by_id,omitempty"`
	SeriesID               *int   `json:"series_id,omitempty"`
	SeriesImageURL         string `json:"series_image_url,omitempty"`
	SeriesImageAIGenerated bool   `json:"series_image_ai_generated,omitempty"`
	// SeriesCadence (#1185) mirrors event_series.cadence for this event's
	// series — see cmd/dansal's Event.SeriesCadence doc comment.
	SeriesCadence string `json:"series_cadence,omitempty"`
	// SourceAttribution/SourceLicence/SourceTermsURL (#1485) mirror
	// cmd/dansal's Event fields of the same name — see its doc comment.
	SourceAttribution string `json:"source_attribution,omitempty"`
	SourceLicence     string `json:"source_licence,omitempty"`
	SourceTermsURL    string `json:"source_terms_url,omitempty"`
	// SourceSyncedAt (#2151): when the import source was last fetched. With
	// SourceURL (declared above: the page to check an imported event on) and
	// SourceAttribution, always set for imported events by the API
	// (applySourceCredit).
	SourceSyncedAt         string `json:"source_synced_at,omitempty"`
	NeedsDuplicateReview   bool   `json:"needs_duplicate_review,omitempty"`
	VenueUnchecked         bool   `json:"venue_unchecked,omitempty"` // #2204, #2221
	DuplicateOfID          *int   `json:"duplicate_of_id,omitempty"`
	SuggestionGroupID      *int   `json:"suggestion_group_id,omitempty"` // #2383
	PreviousStartTime      string `json:"previous_start_time,omitempty"`
	SuggesterEmail         string `json:"suggester_email,omitempty"`
	SuggesterName          string `json:"suggester_name,omitempty"`
	PendingEditJSON        string `json:"pending_edit_json,omitempty"`
	PendingEditSubmittedAt string `json:"pending_edit_submitted_at,omitempty"`
	EmailVerified          bool   `json:"email_verified"`
	// federated (#2042): built from a federated_events row; its ID is not an
	// event of ours (no banner, no organizer).
	federated bool
}

type Dance struct {
	ID          int    `json:"id"`
	Name        string `json:"name"`
	Slug        string `json:"slug,omitempty"` // #2230: /dances/{slug}
	Description string `json:"description,omitempty"`
	// #2230: published, non-cancelled events (all / not yet ended).
	EventCount    int `json:"event_count,omitempty"`
	UpcomingCount int `json:"upcoming_count,omitempty"`
}

type Tag struct {
	Slug       string `json:"slug"`
	Name       string `json:"name"`
	Category   string `json:"category"`
	Emoji      string `json:"emoji,omitempty"`
	HomeGroup  string `json:"home_group,omitempty"`
	Color      string `json:"color,omitempty"`
	SortOrder  int    `json:"sort_order"`
	EventCount int    `json:"event_count,omitempty"`
	// Synonyms/Hashtags (#1942, #1943) come from tags.yaml; read them
	// through tag_vocab.go, not directly.
	Synonyms map[string][]string `json:"synonyms,omitempty"`
	Hashtags []string            `json:"hashtags,omitempty"`
}

// City is a town with geo-tagged venues and upcoming events (#965).
type City struct {
	Town           string   `json:"town"`
	Slug           string   `json:"slug"`
	LocationCount  int      `json:"location_count"`
	EventCount     int      `json:"event_count"` // future published events
	Latitude       *float64 `json:"latitude,omitempty"`
	Longitude      *float64 `json:"longitude,omitempty"`
	NextEventID    int      `json:"next_event_id,omitempty"`
	NextEventTitle string   `json:"next_event_title,omitempty"`
	NextEventStart string   `json:"next_event_start,omitempty"`
	// OrgCount and SingleOrgID mirror the API (#1588): SingleOrgID is set only
	// when exactly one organisation has a location in the town. It is legacy:
	// OrgIDs (#1891) carries the same information (#1915).
	OrgCount    int   `json:"org_count"`
	SingleOrgID *int  `json:"single_org_id,omitempty"`
	OrgIDs      []int `json:"org_ids,omitempty"` // #1891
}

type TimetableEntry struct {
	ID             int    `json:"id"`
	StartTime      string `json:"start_time"`
	EndTime        string `json:"end_time"`
	Title          string `json:"title"`
	Description    string `json:"description,omitempty"`
	Room           string `json:"room,omitempty"`
	EntryType      string `json:"entry_type,omitempty"`
	EntryDate      string `json:"entry_date,omitempty"`
	LocationID     *int   `json:"location_id,omitempty"`
	LocationName   string `json:"location_name,omitempty"`
	MusicianID     *int   `json:"musician_id,omitempty"`
	MusicianName   string `json:"musician_name,omitempty"`
	InstructorID   *int   `json:"instructor_id,omitempty"`
	InstructorName string `json:"instructor_name,omitempty"`
	// Difficulty (#1232): "", "beginner", "advanced", or "profi" — same enum
	// as Event.WorkshopDifficulty, but scoped to this one timetable slot.
	Difficulty string `json:"difficulty,omitempty"`
}

// TimetablePanel is one timetable entry positioned within a TimetableGrid
// column, in pixels relative to the grid's shared time axis (#887). Lane/
// TotalLanes side-by-side overlapping entries within the column, mirroring
// admin_timetable.html's assignLanes() JS (#888).
type TimetablePanel struct {
	Entry      TimetableEntry
	TopPx      float64
	HeightPx   float64
	Lane       int
	TotalLanes int
	// LeftPct/WidthPct (0-100) subdivide the column when TotalLanes > 1;
	// meaningless (and ignored by the template) when TotalLanes == 1.
	LeftPct  float64
	WidthPct float64
}

// TimetableGridColumn is one room's positioned entries, for the multi-room
// calendar grid layout on /event/{id} (#886, #887; see timetableGrid in
// frontend.go). IsOther marks the shared fallback column for entries with
// neither a LocationID nor a free-text Room.
type TimetableGridColumn struct {
	Label   string
	IsOther bool
	Panels  []TimetablePanel
}

// TimetableGridMark is one hour/half-hour gridline on the shared time axis.
type TimetableGridMark struct {
	Label string
	TopPx float64
}

// TimetableGrid is the full computed layout for the multi-room timetable
// calendar grid: columns of positioned panels, sharing one time axis whose
// range only spans the timetable's own earliest start to latest end (#887).
type TimetableGrid struct {
	Columns  []TimetableGridColumn
	Marks    []TimetableGridMark
	HeightPx float64
}

type Instructor struct {
	ID        int    `json:"id"`
	Name      string `json:"name"`
	Bio       string `json:"bio,omitempty"`
	Website   string `json:"website,omitempty"`
	Email     string `json:"email,omitempty"`
	Mastodon  string `json:"mastodon,omitempty"`
	Instagram string `json:"instagram,omitempty"`
	Facebook  string `json:"facebook,omitempty"`
	AvatarURL string `json:"avatar_url,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`
	UpdatedAt int64  `json:"updated_at,omitempty"`
	UpdatedBy string `json:"updated_by,omitempty"`

	FutureEventCount int `json:"future_event_count,omitempty"`
	PastEventCount   int `json:"past_event_count,omitempty"`
}

type Organization struct {
	ID           int    `json:"id"`
	Name         string `json:"name"`
	Description  string `json:"description"`
	ActorName    string `json:"actor_name,omitempty"`
	Website      string `json:"website,omitempty"`
	Instagram    string `json:"instagram,omitempty"`
	Mastodon     string `json:"mastodon,omitempty"`
	Facebook     string `json:"facebook,omitempty"`
	ContactEmail string `json:"contact_email,omitempty"`
	ContactName  string `json:"contact_name,omitempty"`
	WikidataID   string `json:"wikidata_id,omitempty"`
	// RelayOptOut (#2010): not boosted by the instance relay nor sent to tag
	// followers. No omitempty: the edit form always sends the current value.
	RelayOptOut      bool       `json:"relay_opt_out"`
	CreatedAt        string     `json:"created_at"`
	UpdatedAt        int64      `json:"updated_at,omitempty"`
	UpdatedBy        string     `json:"updated_by,omitempty"`
	ImageURL         string     `json:"image_url,omitempty"`
	ImageMediaType   string     `json:"image_media_type,omitempty"`
	ImageAIGenerated bool       `json:"image_ai_generated,omitempty"`
	AvatarURL        string     `json:"avatar_url,omitempty"`
	NotesMd          string     `json:"notes_md,omitempty"`
	FetchSourceIDs   []int      `json:"fetch_source_ids,omitempty"`
	ChatLinks        []ChatLink `json:"chat_links,omitempty"`
	// Media is the external link list (#1361), read from the single-
	// organization GET; see orgWrite for how writes send it.
	Media []MediaLink `json:"media,omitempty"`
	// HomeTown/HomeRegion/HomeCountryCode (#1936): read-only, resolved by
	// the API; the event page's JSON-LD fallback uses them via
	// orgFallbackPlace, never directly.
	HomeTown        string `json:"home_town,omitempty"`
	HomeRegion      string `json:"home_region,omitempty"`
	HomeCountryCode string `json:"home_country_code,omitempty"`
	// FutureEventCount (#1954): published events not yet started; only set
	// by GetOrganizationsWithEventCounts (?with_event_counts=true).
	FutureEventCount int `json:"future_event_count,omitempty"`
}

// ChatLink is one entry in an organization's chat_links: a community
// chat/list invite (Telegram, Signal, WhatsApp, Threema, Matrix room, or
// Mailman/Postorius mailing list) — distinct from the identity-linking
// mastodon/instagram/facebook fields (see #925).
type ChatLink struct {
	Platform string `json:"platform"`
	URL      string `json:"url"`
}

// ChatPlatformInfo is the web-side display registry entry for a chat_links
// platform: slug (stored/matched value) plus its display label.
type ChatPlatformInfo struct {
	Slug  string
	Label string
}

// chatLinkPlatformOrder is the canonical display order for organization
// chat_links platforms. Must stay in sync with validChatLinkPlatforms in
// cmd/dansal/chat_links.go — adding a platform is one entry in each, no DB
// migration needed (#925).
var chatLinkPlatformOrder = []ChatPlatformInfo{
	{Slug: "telegram", Label: "Telegram"},
	{Slug: "signal", Label: "Signal"},
	{Slug: "whatsapp", Label: "WhatsApp"},
	{Slug: "threema", Label: "Threema"},
	{Slug: "matrix", Label: "Matrix"},
	{Slug: "mailing_list", Label: "Mailing list"},
}

type Pricing struct {
	Type     string  `json:"type"`
	Amount   float64 `json:"amount,omitempty"`
	Currency string  `json:"currency,omitempty"`
	Prices   []Price `json:"prices,omitempty"`
}

type Price struct {
	Label  string  `json:"label"`
	Amount float64 `json:"amount"`
}

// TimetableHistoryEntry is one journal row (#1176): a full snapshot of an
// event's timetable right after one save. ChangedAt is always shown;
// ChangedBy follows the same privacy split as Event.ChangedAt/ChangedBy
// (event.html's "Last update" block) — the API always returns it, the
// template only displays it to a logged-in viewer.
type TimetableHistoryEntry struct {
	ID        int              `json:"id"`
	EventID   int              `json:"event_id"`
	ChangedAt string           `json:"changed_at"`
	ChangedBy string           `json:"changed_by,omitempty"`
	Snapshot  []TimetableEntry `json:"snapshot"`
}

// TimetableTrack is one entry-type option in an event's timetable editor
// (#1174): a slug used by TimetableEntry.EntryType, a display name, and a
// CSS color. The API always returns an effective (non-empty) list — the
// default 8-slug palette when the event has no custom tracks of its own.
type TimetableTrack struct {
	Slug  string `json:"slug"`
	Name  string `json:"name"`
	Color string `json:"color"`
}

type Musician struct {
	ID               int    `json:"id"`
	Bandname         string `json:"bandname"`
	ShortName        string `json:"short_name,omitempty"`
	Internetsite     string `json:"internetsite,omitempty"`
	Description      string `json:"description,omitempty"`
	MBID             string `json:"mbid,omitempty"`
	WikidataID       string `json:"wikidata_id,omitempty"`
	DiscogsID        string `json:"discogs_id,omitempty"`
	Country          string `json:"country,omitempty"`
	BeginYear        int    `json:"begin_year,omitempty"`
	Biography        string `json:"biography,omitempty"`
	MembersJSON      string `json:"members_json,omitempty"`
	AlbumsJSON       string `json:"albums_json,omitempty"`
	Mastodon         string `json:"mastodon,omitempty"`
	Instagram        string `json:"instagram,omitempty"`
	Facebook         string `json:"facebook,omitempty"`
	Soundcloud       string `json:"soundcloud,omitempty"`
	Spotify          string `json:"spotify,omitempty"`
	Deezer           string `json:"deezer,omitempty"`
	Genre            string `json:"genre,omitempty"`
	Email            string `json:"email,omitempty"`
	ImageURL         string `json:"image_url,omitempty"`
	ImageAIGenerated bool   `json:"image_ai_generated,omitempty"`
	AvatarURL        string `json:"avatar_url,omitempty"`
	CreatedAt        string `json:"created_at,omitempty"`
	UpdatedAt        int64  `json:"updated_at,omitempty"`
	UpdatedBy        string `json:"updated_by,omitempty"`
	// Aliases are other spellings of the name (#2202); in the list too, so
	// the people search and import matching can use them.
	Aliases []string `json:"aliases,omitempty"`
	// Media is the external link list (#1360). Read from the single-musician
	// GET; on writes see musicianWrite, which decides whether it is sent.
	Media []MediaLink `json:"media,omitempty"`
	// Gallery is the uploaded picture gallery (#1362) and GalleryMax the
	// API's per-musician limit; both only on the single-musician GET. The
	// form-built Musician never carries them, so writes don't send them.
	Gallery    []GalleryImage `json:"gallery,omitempty"`
	GalleryMax int            `json:"gallery_max,omitempty"`

	FutureEventCount int    `json:"future_event_count,omitempty"`
	PastEventCount   int    `json:"past_event_count,omitempty"`
	NextEventAt      string `json:"next_event_at,omitempty"`
}

// musicianWrite is the request body for musician create/update. Media is
// declared again here as a pointer (it shadows the embedded field of the same
// JSON name): nil is omitted so callers that never touched links leave the
// stored list alone, while a non-nil pointer — even to an empty slice — is
// sent, which is how the edit form clears every link.
type orgWrite struct {
	Organization
	Media *[]MediaLink `json:"media,omitempty"`
}

type locationWrite struct {
	Location
	Media *[]MediaLink `json:"media,omitempty"`
	// AllowNearby: save despite another venue in the same geohash cell
	// (#2238). Write-only, from Location.AllowNearby.
	AllowNearby bool `json:"allow_nearby,omitempty"`
}

// mediaPtr returns a pointer to links when the caller populated the list
// (non-nil — even empty, which clears it) and nil otherwise, so a Location or
// Organization built without any media information never touches the stored
// links.
func mediaPtr(links []MediaLink) *[]MediaLink {
	if links == nil {
		return nil
	}
	return &links
}

type musicianWrite struct {
	Musician
	Media   *[]MediaLink `json:"media,omitempty"`
	Aliases *[]string    `json:"aliases,omitempty"` // same rule as Media (#2202)
}

type Location struct {
	// AllowNearby is write-only (sent via locationWrite, never decoded from
	// the API): the admin chose "save anyway" on a geohash conflict (#2238).
	AllowNearby     bool            `json:"-"`
	ID              int             `json:"id"`
	Location        string          `json:"location"`
	ShortName       string          `json:"short_name,omitempty"`
	Address         string          `json:"address"`
	Zipcode         string          `json:"zipcode"`
	Town            string          `json:"town"`
	Country         string          `json:"country,omitempty"`
	CountryCode     string          `json:"country_code,omitempty"`
	Region          string          `json:"region,omitempty"`
	Latitude        *float64        `json:"latitude,omitempty"`
	Longitude       *float64        `json:"longitude,omitempty"`
	Internetsite    string          `json:"internetsite"`
	OsmID           *int64          `json:"osm_id,omitempty"`
	OsmType         string          `json:"osm_type,omitempty"`
	WikidataID      string          `json:"wikidata_id,omitempty"`
	MBPlaceID       string          `json:"mb_place_id,omitempty"`
	Geohash         string          `json:"geohash,omitempty"`
	CreatedAt       string          `json:"created_at"`
	OrganizationIDs []int           `json:"organization_ids,omitempty"`
	NotesMd         string          `json:"notes_md,omitempty"`
	Attributes      map[string]bool `json:"attributes,omitempty"`
	Parking         string          `json:"parking,omitempty"`
	FloorCondition  string          `json:"floor_condition,omitempty"`
	NoStreetShoes   bool            `json:"no_street_shoes,omitempty"`
	// AccessibilityNote (#2027) has no omitempty: UpdateLocation sends a
	// merge-patch, and an emptied note must reach the API to clear it.
	// ParentAccessibilityNote is the building's note on a room (read-only).
	AccessibilityNote       string   `json:"accessibility_note"`
	ParentAccessibilityNote string   `json:"parent_accessibility_note,omitempty"`
	Aliases                 []string `json:"aliases,omitempty"`
	UpdatedAt               int64    `json:"updated_at,omitempty"`
	UpdatedBy               string   `json:"updated_by,omitempty"`

	// A room is a child Location with ParentID set, inheriting
	// address/coordinates from its parent (#687) rather than copying them.
	ParentID        *int       `json:"parent_id,omitempty"`
	ParentName      string     `json:"parent_name,omitempty"`
	ParentShortName string     `json:"parent_short_name,omitempty"`
	Children        []Location `json:"children,omitempty"`

	// Capacity/size are informal, display-only hints (#875) — not inherited
	// from a parent since they describe the room itself, not the building.
	Capacity *int `json:"capacity,omitempty"`
	SizeSqm  *int `json:"size_sqm,omitempty"`

	// A room's position (0-1 percentage) on its building's site-plan image
	// (#877). SitePlanURL is set on the building itself when it has an
	// uploaded site-plan image.
	PlanX       *float64 `json:"plan_x,omitempty"`
	PlanY       *float64 `json:"plan_y,omitempty"`
	SitePlanURL string   `json:"site_plan_url,omitempty"`

	FutureEventCount int `json:"future_event_count,omitempty"`
	PastEventCount   int `json:"past_event_count,omitempty"`
	// Media is the external link list (#1361), read from the single-location
	// GET; see locationWrite for how writes send it.
	Media []MediaLink `json:"media,omitempty"`
}

// DisplayCountry/DisplayRegion resolve Country/Region through
// country_aliases/region_aliases (#1284) so every public page shows one
// normalized name regardless of which raw spelling ("Germany"/"Deutschland"/
// "de") got stored on this particular location. The raw Country/Region
// fields are left untouched — admin_location_edit.html reads them directly
// so admins still see/edit the actual stored text.
// PublicName is the venue's name for public texts (#2256): the short name,
// else the full name, and for a room "Room — Building".
func (l Location) PublicName() string {
	name := cmp.Or(l.ShortName, l.Location)
	if l.ParentID != nil {
		if parent := cmp.Or(l.ParentShortName, l.ParentName); parent != "" && name != "" && !strings.Contains(name, parent) {
			name += " — " + parent
		}
	}
	return name
}

// PublicLabel is PublicName plus the town, unless the name already holds it.
func (l Location) PublicLabel() string {
	name := l.PublicName()
	switch {
	case name == "":
		return l.Town
	case l.Town == "" || strings.Contains(strings.ToLower(name), strings.ToLower(l.Town)):
		return name
	}
	return name + ", " + l.Town
}

func (l Location) DisplayCountry() string {
	return canonicalCountry(l.Country)
}

func (l Location) DisplayRegion() string {
	return canonicalRegion(l.Region, l.CountryCode)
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
	Licence        string   `json:"licence,omitempty"`
	Attribution    string   `json:"attribution,omitempty"`
	TermsURL       string   `json:"terms_url,omitempty"`
	// AttributionDefault (#2151): the credit used while Attribution is empty;
	// prefills the admin form.
	AttributionDefault string `json:"attribution_default,omitempty"`
	OptOut             bool   `json:"opt_out,omitempty"`
	// Robots* (#1545): robots.txt restriction state. RobotsAck* is the recorded
	// acceptance (empty RobotsAckAt = not accepted); RobotsRule is set on the
	// single-feed view when robots.txt currently disallows the URL.
	RobotsAckAt     string `json:"robots_ack_at,omitempty"`
	RobotsAckBy     string `json:"robots_ack_by,omitempty"`
	RobotsAckReason string `json:"robots_ack_reason,omitempty"`
	RobotsAckRule   string `json:"robots_ack_rule,omitempty"`
	RobotsRule      string `json:"robots_rule,omitempty"`
	// PublishMode (#2026): "auto" or "review" (new events stay unpublished
	// until an admin publishes or rejects them).
	PublishMode string `json:"publish_mode,omitempty"`
	// MissingAction (#2028): "flag" or "cancel".
	MissingAction string `json:"missing_action,omitempty"`
	// SitemapPath (#2391), type sitemap-ical: event page path prefix.
	SitemapPath string `json:"sitemap_path,omitempty"`
	// FetchIntervalHours (#2395): hours between scheduled fetches.
	FetchIntervalHours int `json:"fetch_interval_hours,omitempty"`
}

// KuferConfig mirrors cmd/dansal's type of the same name — the JSON shape
// stored in fetch_sources.kufer_config for type="kufer" sources (#932).
type KuferConfig struct {
	Keywords     []string `json:"keywords"`
	SearchURL    string   `json:"search_url,omitempty"`
	SearchMethod string   `json:"search_method,omitempty"`
}

type LoginResponse struct {
	Token     string `json:"token"`
	ExpiresAt string `json:"expires_at"`
	User      struct {
		ID          int    `json:"id"`
		DisplayName string `json:"display_name"`
		Email       string `json:"email"`
		Role        string `json:"role"`
	} `json:"user"`
}

type UserInfo struct {
	ID               int    `json:"id"`
	Email            string `json:"email"`
	DisplayName      string `json:"display_name"`
	Role             string `json:"role"`
	Description      string `json:"description"`
	Telegram         string `json:"telegram"`
	TelegramChatID   string `json:"telegram_chat_id,omitempty"`
	Matrix           string `json:"matrix"`
	Mastodon         string `json:"mastodon"`
	Website          string `json:"website"`
	EmailVerified    bool   `json:"email_verified"`
	TelegramVerified bool   `json:"telegram_verified"`
	MatrixVerified   bool   `json:"matrix_verified"`
	Disabled         bool   `json:"disabled"`
	HasPassword      bool   `json:"has_password"`
	TOTPEnabled      bool   `json:"totp_enabled"`
	UserMetadata     string `json:"user_metadata,omitempty"`
	CreatedAt        string `json:"created_at"`
}

// getWithHeader is the shared GET retry loop: 2 attempts with 50–150 ms
// jitter between them, 404 mapped to errNotFound, and headerHook (when set)
// called with the response headers on success. get and getWithTotal differ
// only in what they capture from the headers; getWithTotalAuthed adds a
// Bearer token for the authed admin list endpoints.
func (c *DansalClient) getWithHeader(ctx context.Context, path, token string, headerHook func(http.Header), out any) error {
	ctx, cancel := context.WithTimeout(ctx, fastCallTimeout)
	defer cancel()
	const maxAttempts = 2
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			// Jitter before retry to avoid thundering-herd.
			jitter := time.Duration(retryJitterMin+rand.Intn(retryJitterMax-retryJitterMin)) * time.Millisecond
			select {
			case <-time.After(jitter):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+path, nil)
		if err != nil {
			return err // request build error — not retryable
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		c.setInternalHeader(req)
		resp, err := c.HTTP.Do(req)
		if err != nil {
			lastErr = err
			continue // network/timeout error — retry
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return errNotFound
		}
		if resp.StatusCode == http.StatusGone {
			return errExpired
		}
		if resp.StatusCode != http.StatusOK {
			return apiErr(resp) // HTTP error — not retryable
		}
		if headerHook != nil {
			headerHook(resp.Header)
		}
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return lastErr
}

func (c *DansalClient) get(ctx context.Context, path string, out any) error {
	return c.getWithHeader(ctx, path, "", nil, out)
}

// getWithTotal is get plus the server's X-Total-Count header. The count
// is captured before the body is decoded; a missing or non-numeric value
// leaves total at 0.
func (c *DansalClient) getWithTotal(ctx context.Context, path string, out any) (int, error) {
	return c.getWithTotalAuthed(ctx, path, "", out)
}

// getWithTotalAuthed is getWithTotal with a Bearer token added for the
// authed admin list endpoints that return X-Total-Count.
func (c *DansalClient) getWithTotalAuthed(ctx context.Context, path, token string, out any) (int, error) {
	var total int
	err := c.getWithHeader(ctx, path, token, func(h http.Header) {
		if v := h.Get("X-Total-Count"); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				total = n
			} else {
				logging.Warnf("dansal client: invalid X-Total-Count %q", v)
			}
		}
	}, out)
	return total, err
}

// getConditional makes a GET with an optional If-None-Match header.
// Returns (newETag, notModified, responseHeaders, error). When notModified is true, out is not written.
func (c *DansalClient) getConditional(ctx context.Context, path, etag string, out any) (string, bool, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+path, nil)
	if err != nil {
		return etag, false, nil, err
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return etag, false, nil, err
	}
	defer resp.Body.Close()
	newETag := resp.Header.Get("Etag")
	if newETag == "" {
		newETag = etag
	}
	if resp.StatusCode == http.StatusNotModified {
		return newETag, true, resp.Header, nil
	}
	if resp.StatusCode != http.StatusOK {
		return newETag, false, resp.Header, apiErr(resp)
	}
	return newETag, false, resp.Header, json.NewDecoder(resp.Body).Decode(out)
}

// ErrTOTPRequired is returned by Login when the credentials are valid but a
// TOTP code is required to complete authentication.
var ErrTOTPRequired = fmt.Errorf("totp_required")

func (c *DansalClient) Login(ctx context.Context, email, password, totpCode, clientIP, userAgent string) (*LoginResponse, error) {
	payload := map[string]string{"email": email, "password": password}
	if totpCode != "" {
		payload["totp_code"] = totpCode
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/v1/login",
		bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if clientIP != "" {
		req.Header.Set("X-Forwarded-For", clientIP)
	}
	if userAgent != "" {
		req.Header.Set("User-Agent", userAgent)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		var body struct {
			Error string `json:"error"`
		}
		json.NewDecoder(resp.Body).Decode(&body)
		if body.Error == "totp_required" {
			return nil, ErrTOTPRequired
		}
		return nil, fmt.Errorf("invalid credentials")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, apiErr(resp)
	}
	var lr LoginResponse
	if err := json.NewDecoder(resp.Body).Decode(&lr); err != nil {
		return nil, err
	}
	return &lr, nil
}

func (c *DansalClient) CertLogin(ctx context.Context, email string) (*LoginResponse, error) {
	body, _ := json.Marshal(map[string]string{"email": email})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/v1/cert-login", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, apiErr(resp)
	}
	var lr LoginResponse
	return &lr, json.NewDecoder(resp.Body).Decode(&lr)
}

func (c *DansalClient) Logout(ctx context.Context, token string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.BaseURL+"/api/v1/login", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// bulkSetEvents posts a bulk event-mutation payload and invalidates the shared
// events cache on success. The API answers 204 or 200 for all three variants.
func (c *DansalClient) bulkSetEvents(ctx context.Context, path string, payload map[string]any, token string) error {
	body, _ := json.Marshal(payload)
	if err := c.do(ctx, http.MethodPost, path, token, body, nil, http.StatusNoContent, http.StatusOK); err != nil {
		return err
	}
	c.invalidateEvents()
	return nil
}

func (c *DansalClient) BulkSetEventLocation(ctx context.Context, ids []int, locationID int, token string) error {
	return c.bulkSetEvents(ctx, "/api/v1/events/bulk-set-location", map[string]any{"ids": ids, "location_id": locationID}, token)
}

func (c *DansalClient) BulkSetEventTime(ctx context.Context, ids []int, startTime, endTime, token string) error {
	return c.bulkSetEvents(ctx, "/api/v1/events/bulk-set-time", map[string]any{"ids": ids, "start_time": startTime, "end_time": endTime}, token)
}

func (c *DansalClient) BulkSetEventAttributes(ctx context.Context, payload map[string]any, token string) error {
	return c.bulkSetEvents(ctx, "/api/v1/events/bulk-set-attributes", payload, token)
}

// BulkEventConflicts asks which events a bulk attribute change would clash on
// ("no live music" together with musicians). The API writes nothing (#1612).
func (c *DansalClient) BulkEventConflicts(ctx context.Context, payload map[string]any, token string) ([]int, error) {
	p := make(map[string]any, len(payload)+1)
	for k, v := range payload {
		p[k] = v
	}
	p["dry_run"] = true
	var out struct {
		Conflicts []int `json:"conflicts"`
	}
	body, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	if err := c.do(ctx, http.MethodPost, "/api/v1/events/bulk-set-attributes", token, body, &out); err != nil {
		return nil, err
	}
	return out.Conflicts, nil
}

// getAllEventsPaged fetches all events matching baseURL by paging through
// limit=1000 chunks until a short page, preventing the default 100-row API
// cap from silently truncating large result sets (#1719).
func (c *DansalClient) getAllEventsPaged(ctx context.Context, baseURL string) ([]Event, error) {
	return pageAll(baseURL, func(u string, out *[]Event) error {
		return c.get(ctx, u, out)
	})
}

// GetAllEvents fetches all published events including past ones; used by the
// sitemap. Pages through the API to avoid the 100-row default cap (#1719).
func (c *DansalClient) GetAllEvents(ctx context.Context) ([]Event, error) {
	return c.getAllEventsPaged(ctx, "/api/v1/events?is_published=true&include_past=true")
}

// EventFilter is a typed builder for the /api/v1/events query string. Public
// handlers set fields instead of hand-rolling url.Values with strconv.FormatInt
// (#1038); zero-valued fields are omitted from the encoded query.
type EventFilter struct {
	IsPublished     bool
	IncludePast     bool
	EndTimeAfter    int64 // unix seconds — events that haven't already ended before this
	StartTimeAfter  int64 // unix seconds
	StartTimeBefore int64 // unix seconds
	Limit           int
	Offset          int
	Town            string
	Tag             string
	Title           string // substring match on the event title (API LIKE)
	DanceID         int    // events of this dance style (#2230)
	Order           string // "desc" = newest first (past lists)
}

// Values encodes the filter as API query parameters.
func (f EventFilter) Values() url.Values {
	q := url.Values{}
	if f.IsPublished {
		q.Set("is_published", "true")
	}
	if f.IncludePast {
		q.Set("include_past", "true")
	}
	if f.EndTimeAfter != 0 {
		q.Set("end_time_after", strconv.FormatInt(f.EndTimeAfter, 10))
	}
	if f.StartTimeAfter != 0 {
		q.Set("start_time_after", strconv.FormatInt(f.StartTimeAfter, 10))
	}
	if f.StartTimeBefore != 0 {
		q.Set("start_time_before", strconv.FormatInt(f.StartTimeBefore, 10))
	}
	if f.Limit > 0 {
		q.Set("limit", strconv.Itoa(f.Limit))
	}
	if f.Offset > 0 {
		q.Set("offset", strconv.Itoa(f.Offset))
	}
	if f.Town != "" {
		q.Set("town", f.Town)
	}
	if f.Tag != "" {
		q.Set("tag", f.Tag)
	}
	if f.Title != "" {
		q.Set("title", f.Title)
	}
	if f.DanceID > 0 {
		q.Set("dance_id", strconv.Itoa(f.DanceID))
	}
	if f.Order != "" {
		q.Set("order", f.Order)
	}
	return q
}

// GetEventsFiltered fetches published events from /api/v1/events with arbitrary
// additional query parameters (e.g. start_time_after/before, tag, include_past).
func (c *DansalClient) GetEventsFiltered(ctx context.Context, params url.Values) ([]Event, error) {
	var events []Event
	return events, c.get(ctx, "/api/v1/events?"+params.Encode(), &events)
}

// GetEventsFilteredWithTotal is GetEventsFiltered plus the server's X-Total-Count
// header, so callers (e.g. /search) can tell whether the result was truncated by
// the limit param without guessing from len(events) alone.
func (c *DansalClient) GetEventsFilteredWithTotal(ctx context.Context, params url.Values) ([]Event, int, error) {
	var events []Event
	total, err := c.getWithTotal(ctx, "/api/v1/events?"+params.Encode(), &events)
	return events, total, err
}

// EventPlaceFacet is one row of GET /api/v1/events/facets (#2363).
type EventPlaceFacet struct {
	CountryCode string `json:"country_code"`
	Country     string `json:"country"`
	Region      string `json:"region"`
	Town        string `json:"town"`
	Count       int    `json:"count"`
}

// GetEventFacets returns the event counts per country/region/town for the
// list filters in params (#2363).
func (c *DansalClient) GetEventFacets(ctx context.Context, params url.Values) ([]EventPlaceFacet, error) {
	var out []EventPlaceFacet
	return out, c.get(ctx, "/api/v1/events/facets?"+params.Encode(), &out)
}

func (c *DansalClient) GetEventsByLocation(ctx context.Context, locationID int) ([]Event, error) {
	var events []Event
	return events, c.get(ctx, fmt.Sprintf("/api/v1/events?location_id=%d&with_musicians=true", locationID), &events)
}

// GetPastEventsByLocationWithTotal fetches the most recent limit past
// (already-ended) events at a location, newest first, plus the total number
// of past events ever held there via X-Total-Count (#1437's venue page past-
// events section, and its optional "N events here" trust-signal count).
// Requires the API's ?order=desc support (#1437).
func (c *DansalClient) GetPastEventsByLocationWithTotal(ctx context.Context, locationID, limit int) ([]Event, int, error) {
	var events []Event
	total, err := c.getWithTotal(ctx, fmt.Sprintf(
		"/api/v1/events?location_id=%d&include_past=true&end_time_before=%d&order=desc&limit=%d",
		locationID, time.Now().Unix(), limit,
	), &events)
	return events, total, err
}

// GetPastEventsByTownWithTotal is GetPastEventsByLocationWithTotal's town
// equivalent, for /city/{slug} hub pages with no upcoming events (#1506).
func (c *DansalClient) GetPastEventsByTownWithTotal(ctx context.Context, town string, limit int) ([]Event, int, error) {
	var events []Event
	total, err := c.getWithTotal(ctx, fmt.Sprintf(
		"/api/v1/events?town=%s&include_past=true&end_time_before=%d&order=desc&limit=%d",
		url.QueryEscape(town), time.Now().Unix(), limit,
	), &events)
	return events, total, err
}

// NearbyCounts is the /api/v1/events/nearby-counts response (#1436): how
// many published events fall within each of RadiiKm, cumulatively, around a
// point in a given date range.
type NearbyCounts struct {
	RadiiKm []int          `json:"radii_km"`
	Counts  map[string]int `json:"counts"`
}

// GetNearbyCounts calls the nearby-counts endpoint for a venue page's "no
// upcoming events here, but N within X km" fallback (#1436). from/to are
// ISO dates (YYYY-MM-DD).
func (c *DansalClient) GetNearbyCounts(ctx context.Context, lat, lon float64, from, to string) (NearbyCounts, error) {
	var out NearbyCounts
	err := c.get(ctx, fmt.Sprintf(
		"/api/v1/events/nearby-counts?lat=%s&lon=%s&from=%s&to=%s",
		strconv.FormatFloat(lat, 'f', -1, 64), strconv.FormatFloat(lon, 'f', -1, 64), from, to,
	), &out)
	return out, err
}

// GetUpcomingEventCount reports how many published, not-yet-ended events
// match filterQuery (already a raw, URL-encoded query string, e.g.
// "organization_id=5" or "location_id=3,7") — the past-event page's "N
// upcoming events by this organiser/venue" hint (#1469). limit=1 keeps the
// response to a single event body; the count itself comes from
// X-Total-Count, which the API computes via a separate COUNT(*) unaffected
// by limit.
func (c *DansalClient) GetUpcomingEventCount(ctx context.Context, filterQuery string) (int, error) {
	_, total, err := c.GetNextEvent(ctx, filterQuery)
	return total, err
}

// GetNextEvent is GetUpcomingEventCount plus the soonest of those events
// (the API lists upcoming events by start time) — nil when there is none
// (#2228: the "next date" box on a past event's page).
func (c *DansalClient) GetNextEvent(ctx context.Context, filterQuery string) (*Event, int, error) {
	var events []Event
	total, err := c.getWithTotal(ctx, "/api/v1/events?"+filterQuery+"&is_published=true&limit=1", &events)
	if err != nil || len(events) == 0 {
		return nil, total, err
	}
	return &events[0], total, nil
}

func (c *DansalClient) GetEventsBySeries(ctx context.Context, seriesID int) ([]Event, error) {
	var events []Event
	return events, c.get(ctx, fmt.Sprintf("/api/v1/events?series_id=%d&include_past=true&include_cancelled=true", seriesID), &events)
}

func (c *DansalClient) GetEvents(ctx context.Context, after string) ([]Event, error) {
	if after != "" {
		var events []Event
		if err := c.get(ctx, "/api/v1/events?is_published=true&start_time_after="+after, &events); err != nil {
			return nil, err
		}
		return events, nil
	}
	// The after=="" path goes through cached: fresh TTL is served from memory,
	// stale values are kept on transient fetch errors, and the fetch itself
	// uses a conditional GET so an unchanged server state costs no payload.
	return cachedSlice(&c.mu, &c.eventsCache, eventsTTL, func() ([]Event, error) {
		c.mu.Lock()
		cachedETag := c.eventsCache.etag
		c.mu.Unlock()

		var events []Event
		newETag, notModified, hdr, err := c.getConditional(ctx, "/api/v1/events?is_published=true", cachedETag, &events)
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		if notModified {
			// cached() stores the value back with a fresh fetchedAt below,
			// which is exactly the TTL extension we want.
			c.eventsCache.etag = newETag
			events = c.eventsCache.val
		} else {
			c.eventsCache.etag = newETag
			// An unchanged ETag means the total is unchanged too; only update on
			// a real refetch.
			if total, err := strconv.Atoi(hdr.Get("X-Total-Count")); err == nil {
				c.eventsTotal = total
			}
		}
		c.mu.Unlock()
		return events, nil
	})
}

// EventsTotal returns the total number of future published events server-side,
// as of the last GetEvents(ctx, "") call. Call GetEvents first to populate it.
func (c *DansalClient) EventsTotal() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.eventsTotal
}

// EventsETag returns the conditional-GET ETag backing the last GetEvents(ctx,
// "") call, for reuse as the index page's own ETag (#1129). Call GetEvents
// first to populate it.
func (c *DansalClient) EventsETag() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.eventsCache.etag
}

// RefreshEventsTotal re-syncs the shared events total with the server. It goes
// through GetEvents(ctx, "")'s cached conditional-GET path, so it is free
// (in-memory) while the events cache is fresh and costs at most one 304
// round-trip per TTL window — never a full payload on an unchanged server.
// Paging endpoints call it so their totals don't drift from page-load values
// (perf #1032).
func (c *DansalClient) RefreshEventsTotal(ctx context.Context) {
	_, _ = c.GetEvents(ctx, "")
}

// maxEventsPages caps how many 1000-event pages GetAllFutureEvents will fetch,
// so a data anomaly (e.g. a buggy importer flooding the table) can't turn one
// feed request into an unbounded fetch loop.
const maxEventsPages = 50

// GetAllFutureEvents fetches every future published event by looping through
// the API's offset pagination, deliberately bypassing GetEvents's shared,
// 100-event-capped cache (eventsCache) used by the index page, embeds, and
// the actor outbox. Used by feed handlers, where subscribers expect every
// upcoming event, not just the index page's first page. extra adds API
// parameters (e.g. feedPastParams for ?past_days=, #1862); nil keeps the
// request future-only.
func (c *DansalClient) GetAllFutureEvents(ctx context.Context, extra url.Values) ([]Event, error) {
	var all []Event
	for page := 0; page < maxEventsPages; page++ {
		params := url.Values{"is_published": {"true"}, "limit": {"1000"}, "offset": {strconv.Itoa(page * 1000)}}
		maps.Copy(params, extra)
		batch, err := c.GetEventsFiltered(ctx, params)
		if err != nil {
			return nil, err
		}
		all = append(all, batch...)
		if len(batch) < 1000 {
			break
		}
	}
	return all, nil
}

// GetFutureEventsCached is GetAllFutureEvents behind a short cache, for
// pages that filter the whole future (the embeds and /agenda, #2168) and are
// loaded on every view of third-party sites. Like GetEvents(ctx, "") it is a
// burst-guard TTL plus a conditional GET: the public list ETag covers every
// table behind the list (#2421), so a 304 on the first page means nothing
// changed on the other pages either, and the cached ones are reused.
func (c *DansalClient) GetFutureEventsCached(ctx context.Context) ([]Event, error) {
	return cachedSlice(&c.mu, &c.futureCache, eventsTTL, func() ([]Event, error) {
		c.mu.Lock()
		cachedETag := c.futureCache.etag
		hasVal := !c.futureCache.fetchedAt.IsZero()
		c.mu.Unlock()
		if !hasVal {
			cachedETag = "" // never answer a first fetch from an empty cache
		}

		var first []Event
		params := url.Values{"is_published": {"true"}, "limit": {"1000"}}
		newETag, notModified, _, err := c.getConditional(ctx, "/api/v1/events?"+params.Encode(), cachedETag, &first)
		if err != nil {
			return nil, err
		}
		if notModified {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.futureCache.etag = newETag
			return c.futureCache.val, nil
		}
		all := first
		for page := 1; len(all) == page*1000 && page < maxEventsPages; page++ {
			params.Set("offset", strconv.Itoa(page*1000))
			batch, err := c.GetEventsFiltered(ctx, params)
			if err != nil {
				return nil, err
			}
			all = append(all, batch...)
		}
		c.mu.Lock()
		c.futureCache.etag = newETag
		c.mu.Unlock()
		return all, nil
	})
}

// GetUpcomingPublishedEvents returns every published event that started
// at most two days ago, all pages — the complete set the fediverse
// reconciliation (#2032) compares against, so an event missing from it is
// really gone, unpublished or over. Not cached.
func (c *DansalClient) GetUpcomingPublishedEvents(ctx context.Context) ([]Event, error) {
	after := time.Now().Add(-48 * time.Hour).Unix()
	return pageAll(fmt.Sprintf("/api/v1/events?is_published=true&start_time_after=%d", after), func(u string, out *[]Event) error {
		return c.get(ctx, u, out)
	})
}

func (c *DansalClient) GetEvent(ctx context.Context, id int) (Event, error) {
	var event Event
	if err := c.get(ctx, fmt.Sprintf("/api/v1/events/%d", id), &event); err != nil {
		return Event{}, err
	}
	return event, nil
}

// GetTimetableHistory fetches an event's timetable change journal (#1176),
// newest first. Public/unauthenticated like GetEvent — the API applies the
// same published-event visibility rule.
func (c *DansalClient) GetTimetableHistory(ctx context.Context, eventID int) ([]TimetableHistoryEntry, error) {
	var history []TimetableHistoryEntry
	if err := c.get(ctx, fmt.Sprintf("/api/v1/events/%d/timetable/history", eventID), &history); err != nil {
		return nil, err
	}
	return history, nil
}

func (c *DansalClient) GetEventAuthed(ctx context.Context, id int, token string) (Event, error) {
	var event Event
	return event, c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/events/%d", id), token, nil, &event)
}

func (c *DansalClient) PublishEvent(ctx context.Context, id int, token string) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/events/%d/publish", id), token, nil, nil, http.StatusNoContent)
}

// RejectEvent / UnrejectEvent (#2026): admin rejection of an imported event.
func (c *DansalClient) RejectEvent(ctx context.Context, id int, token string) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/events/%d/reject", id), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) UnrejectEvent(ctx context.Context, id int, token string) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/events/%d/reject", id), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) CancelEvent(ctx context.Context, id int, token string) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/events/%d/cancel", id), token, nil, nil, http.StatusNoContent)
}

// RecheckEventSource re-fetches the URL an event was originally imported
// from and merges any changes (#1112). Returns the merge outcome
// ("new"/"updated"/"unchanged") reported by the API.
func (c *DansalClient) RecheckEventSource(ctx context.Context, id int, token string) (string, error) {
	var res struct {
		Outcome string `json:"outcome"`
	}
	err := c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/events/%d/recheck-source", id), token, nil, &res, http.StatusOK)
	return res.Outcome, err
}

func (c *DansalClient) AssignEventOrg(ctx context.Context, id, orgID int, token string) error {
	body, _ := json.Marshal(map[string]int{"organization_id": orgID})
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v1/events/%d/organization", id), token, body, nil, http.StatusNoContent)
}

// pageAll reads every row of a list endpoint, one apiListLimit page at a
// time. The API caps each page (1000 rows), so a single request silently
// drops the rest once an instance has more rows (#1827: 1044 organisations
// on dev). fetch performs one page request; baseURL may already carry a query.
func pageAll[T any](baseURL string, fetch func(u string, out *[]T) error) ([]T, error) {
	var all []T
	for offset := 0; ; offset += apiListLimit {
		var page []T
		if err := fetch(pagedURL(baseURL, offset), &page); err != nil {
			return nil, err
		}
		all = append(all, page...)
		if len(page) < apiListLimit {
			break
		}
	}
	return all, nil
}

// getListAuthed fetches a whole API list as the signed-in user, for pages that
// show the last editor: the API sends updated_by only with a login (#2437).
// Never cached, as the list caches are shared with anonymous visitors.
func getListAuthed[T any](ctx context.Context, c *DansalClient, token, path string) ([]T, error) {
	return pageAll(path, func(u string, out *[]T) error {
		return c.do(ctx, http.MethodGet, u, token, nil, out)
	})
}

// cachedList serves a whole API list from entry, revalidating it after ttl
// with a conditional GET of the first page (#2145): a 304 keeps the cached
// list; otherwise the list is fetched page by page as pageAll does. paged
// is false for endpoints without limit/offset (tags, dances).
func cachedList[T any](ctx context.Context, c *DansalClient, entry *cacheEntry[[]T], ttl time.Duration, path string, paged bool) ([]T, error) {
	return cachedSlice(&c.mu, entry, ttl, func() ([]T, error) {
		c.mu.Lock()
		etag := entry.etag
		c.mu.Unlock()
		first := path
		if paged {
			first = pagedURL(path, 0)
		}
		var page []T
		newETag, notModified, _, err := c.getConditional(ctx, first, etag, &page)
		if err != nil {
			return nil, err
		}
		if notModified {
			c.mu.Lock()
			entry.etag = newETag
			val := entry.val
			c.mu.Unlock()
			return val, nil
		}
		all := page
		for offset := apiListLimit; paged && len(page) == apiListLimit; offset += apiListLimit {
			page = nil
			if err := c.get(ctx, pagedURL(path, offset), &page); err != nil {
				return nil, err
			}
			all = append(all, page...)
		}
		c.mu.Lock()
		entry.etag = newETag
		c.mu.Unlock()
		return all, nil
	})
}

// pagedURL is the URL pageAll requests for one page of path.
func pagedURL(path string, offset int) string {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	return fmt.Sprintf("%s%slimit=%d&offset=%d", path, sep, apiListLimit, offset)
}

func (c *DansalClient) GetOrganizations(ctx context.Context) ([]Organization, error) {
	return cachedList(ctx, c, &c.orgsCache, orgsTTL, "/api/v1/organizations", true)
}

// GetOrganizationsWithEventCounts fetches all organizations with their
// published upcoming/past event counts (#1954) — for the public /organizations
// directory. Not cached: the counts change with every publish.
func (c *DansalClient) GetOrganizationsWithEventCounts(ctx context.Context) ([]Organization, error) {
	return pageAll("/api/v1/organizations?with_event_counts=true", func(u string, out *[]Organization) error {
		return c.get(ctx, u, out)
	})
}

// GetOrganizationDetail always fetches the single-organization endpoint, which
// (unlike the cached list GetOrganization prefers) carries the external media
// links (#1361). Use it where those links are shown or edited.
func (c *DansalClient) GetOrganizationDetail(ctx context.Context, id int) (Organization, error) {
	var org Organization
	if err := c.get(ctx, fmt.Sprintf("/api/v1/organizations/%d", id), &org); err != nil {
		return Organization{}, err
	}
	return org, nil
}

func (c *DansalClient) GetOrganization(ctx context.Context, id int) (Organization, error) {
	orgs, err := c.GetOrganizations(ctx)
	if err == nil {
		for _, o := range orgs {
			if o.ID == id {
				return o, nil
			}
		}
	}
	var org Organization
	if err := c.get(ctx, fmt.Sprintf("/api/v1/organizations/%d", id), &org); err != nil {
		return Organization{}, err
	}
	return org, nil
}

// getEvents fetches /api/v1/events with the given query string. The authed
// variant (token != "") also includes events the caller may not yet publish;
// the public variant goes through the retrying get path.
func (c *DansalClient) getEvents(ctx context.Context, query, token string, out any) error {
	path := "/api/v1/events?" + query
	if token != "" {
		return c.do(ctx, http.MethodGet, path, token, nil, out)
	}
	return c.get(ctx, path, out)
}

// feedEventsQuery fetches every published event the API matches for query,
// following the API's pages of 1000 (#1590). A single request is capped at the
// API's default limit of 100, which silently truncated the scoped feeds.
func (c *DansalClient) feedEventsQuery(ctx context.Context, query string) ([]Event, error) {
	const pageSize = 1000
	var all []Event
	for offset := 0; ; offset += pageSize {
		var page []Event
		total, err := c.getWithTotal(ctx, fmt.Sprintf("/api/v1/events?%s&limit=%d&offset=%d", query, pageSize, offset), &page)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if len(page) < pageSize || offset+len(page) >= total {
			break
		}
	}
	return all, nil
}

func (c *DansalClient) GetEventsByMusician(ctx context.Context, musicianID int, token string) ([]Event, error) {
	var events []Event
	return events, c.getEvents(ctx, fmt.Sprintf("musician_id=%d", musicianID), token, &events)
}

func (c *DansalClient) GetPublicEventsByMusician(ctx context.Context, musicianID int) ([]Event, error) {
	var events []Event
	return events, c.getEvents(ctx, fmt.Sprintf("musician_id=%d", musicianID), "", &events)
}

func (c *DansalClient) GetAllPublicEventsByMusician(ctx context.Context, musicianID int) ([]Event, error) {
	var events []Event
	return events, c.getEvents(ctx, fmt.Sprintf("musician_id=%d&include_past=true", musicianID), "", &events)
}

func (c *DansalClient) GetEventsByInstructor(ctx context.Context, instructorID int, token string) ([]Event, error) {
	var events []Event
	return events, c.getEvents(ctx, fmt.Sprintf("instructor_id=%d", instructorID), token, &events)
}

func (c *DansalClient) GetPublicEventsByInstructor(ctx context.Context, instructorID int) ([]Event, error) {
	var events []Event
	return events, c.getEvents(ctx, fmt.Sprintf("instructor_id=%d", instructorID), "", &events)
}

func (c *DansalClient) GetAllPublicEventsByInstructor(ctx context.Context, instructorID int) ([]Event, error) {
	var events []Event
	return events, c.getEvents(ctx, fmt.Sprintf("instructor_id=%d&include_past=true", instructorID), "", &events)
}

func (c *DansalClient) GetMusicians(ctx context.Context) ([]Musician, error) {
	return cachedList(ctx, c, &c.musiciansCache, musiciansTTL, "/api/v1/musicians?with_event_counts=true", true)
}

func (c *DansalClient) GetMusician(ctx context.Context, id int) (Musician, error) {
	var m Musician
	return m, c.get(ctx, fmt.Sprintf("/api/v1/musicians/%d", id), &m)
}

func (c *DansalClient) CreateMusician(ctx context.Context, m Musician, token string) (Musician, error) {
	w := musicianWrite{Musician: m}
	if m.Media != nil {
		w.Media = &m.Media
	}
	if m.Aliases != nil {
		w.Aliases = &m.Aliases
	}
	body, _ := json.Marshal(w)
	var out []Musician
	if err := c.do(ctx, http.MethodPost, "/api/v1/musicians", token, body, &out, http.StatusCreated); err != nil {
		return Musician{}, err
	}
	c.invalidateMusicians()
	if len(out) == 0 {
		return Musician{}, nil
	}
	return out[0], nil
}

// SetMusicianAliases replaces a musician's name variants via PATCH, leaving
// every other field as it is (#2236).
func (c *DansalClient) SetMusicianAliases(ctx context.Context, id int, aliases []string, token string) error {
	if aliases == nil {
		aliases = []string{}
	}
	body, _ := json.Marshal(map[string]any{"aliases": aliases})
	if err := c.doMergePatch(ctx, fmt.Sprintf("/api/v1/musicians/%d", id), token, body, nil); err != nil {
		return err
	}
	c.invalidateMusicians()
	return nil
}

func (c *DansalClient) UpdateMusician(ctx context.Context, id int, m Musician, token string) error {
	// The edit form always submits its full link list, so always send it.
	links := m.Media
	if links == nil {
		links = []MediaLink{}
	}
	// Likewise the name variants (#2202).
	aliases := m.Aliases
	if aliases == nil {
		aliases = []string{}
	}
	body, _ := json.Marshal(musicianWrite{Musician: m, Media: &links, Aliases: &aliases})
	if err := c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v1/musicians/%d", id), token, body, nil); err != nil {
		return err
	}
	c.invalidateMusicians()
	return nil
}

func (c *DansalClient) DeleteMusician(ctx context.Context, id int, token string) error {
	if err := c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/musicians/%d", id), token, nil, nil, http.StatusNoContent); err != nil {
		return err
	}
	c.invalidateMusicians()
	return nil
}

func (c *DansalClient) GetInstructors(ctx context.Context) ([]Instructor, error) {
	return pageAll("/api/v1/instructors?with_event_counts=true", func(u string, out *[]Instructor) error {
		return c.get(ctx, u, out)
	})
}

func (c *DansalClient) GetInstructor(ctx context.Context, id int) (Instructor, error) {
	var out Instructor
	return out, c.get(ctx, fmt.Sprintf("/api/v1/instructors/%d", id), &out)
}

func (c *DansalClient) CreateInstructor(ctx context.Context, inst Instructor, token string) (Instructor, error) {
	body, _ := json.Marshal(inst)
	var out Instructor
	return out, c.do(ctx, http.MethodPost, "/api/v1/instructors", token, body, &out, http.StatusCreated)
}

func (c *DansalClient) UpdateInstructor(ctx context.Context, id int, inst Instructor, token string) error {
	body, _ := json.Marshal(inst)
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v1/instructors/%d", id), token, body, nil)
}

func (c *DansalClient) DeleteInstructor(ctx context.Context, id int, token string) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/instructors/%d", id), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) GetEventInstructors(ctx context.Context, eventID int) ([]Instructor, error) {
	var out []Instructor
	return out, c.get(ctx, fmt.Sprintf("/api/v1/events/%d/instructors", eventID), &out)
}

func (c *DansalClient) SetEventInstructors(ctx context.Context, eventID int, ids []int, token string) error {
	body, _ := json.Marshal(ids)
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v1/events/%d/instructors", eventID), token, body, nil)
}

func (c *DansalClient) DeleteLocation(ctx context.Context, id int, token string) error {
	return c.deleteLocation(ctx, id, 0, token)
}

func (c *DansalClient) MergeLocation(ctx context.Context, dropID, targetID int, token string) error {
	return c.deleteLocation(ctx, dropID, targetID, token)
}

// VenueCandidate / VenueCheck mirror GET /api/v1/events/{id}/venue-check
// (#2204): is the event's venue new from its suggestion, and which existing
// venues it may be.
type VenueCandidate struct {
	ID        int    `json:"id"`
	Name      string `json:"name"`
	Town      string `json:"town,omitempty"`
	Address   string `json:"address,omitempty"`
	DistanceM *int   `json:"distance_m,omitempty"`
	Match     string `json:"match"`
}

// Dist is DistanceM for templates (0 when unknown).
func (c VenueCandidate) Dist() int {
	if c.DistanceM == nil {
		return 0
	}
	return *c.DistanceM
}

type VenueCheck struct {
	NewVenue   bool             `json:"new_venue"`
	Location   *VenueCandidate  `json:"location,omitempty"`
	Candidates []VenueCandidate `json:"candidates"`
}

// GetVenueCheck asks for the venue check; q, lat, lon (may be empty) search
// instead of the new venue's own name and position.
func (c *DansalClient) GetVenueCheck(ctx context.Context, eventID int, q, lat, lon, token string) (VenueCheck, error) {
	v := url.Values{}
	if q != "" {
		v.Set("q", q)
	}
	if lat != "" && lon != "" {
		v.Set("lat", lat)
		v.Set("lon", lon)
	}
	path := fmt.Sprintf("/api/v1/events/%d/venue-check", eventID)
	if len(v) > 0 {
		path += "?" + v.Encode()
	}
	var out VenueCheck
	err := c.do(ctx, http.MethodGet, path, token, nil, &out)
	return out, err
}

// ResolveVenueCheck uses an existing venue instead of the suggested new one
// (useID > 0; the new row is merged into it) or keeps the new one (useID 0).
func (c *DansalClient) ResolveVenueCheck(ctx context.Context, eventID, useID int, token string) error {
	body := []byte(`{"keep":true}`)
	if useID > 0 {
		body = []byte(fmt.Sprintf(`{"use_location_id":%d}`, useID))
	}
	if err := c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/events/%d/venue-check", eventID), token, body, nil); err != nil {
		return err
	}
	c.invalidateLocations()
	return nil
}

func (c *DansalClient) deleteLocation(ctx context.Context, id, reassignTo int, token string) error {
	path := fmt.Sprintf("/api/v1/locations/%d", id)
	if reassignTo != 0 {
		path += fmt.Sprintf("?reassign_to=%d", reassignTo)
	}
	if err := c.do(ctx, http.MethodDelete, path, token, nil, nil, http.StatusNoContent); err != nil {
		return err
	}
	c.invalidateLocations()
	return nil
}

func (c *DansalClient) UploadMusicianImage(ctx context.Context, id int, data []byte, filename, token string) error {
	return c.uploadAvatar(ctx, fmt.Sprintf("/api/v1/musicians/%d/image", id), data, filename, token)
}

func (c *DansalClient) UploadOrgImage(ctx context.Context, id int, data []byte, filename, token string) error {
	return c.uploadAvatar(ctx, fmt.Sprintf("/api/v1/organizations/%d/image", id), data, filename, token)
}

func (c *DansalClient) UploadLocationSitePlan(ctx context.Context, id int, data []byte, filename, token string) error {
	if err := c.uploadAvatar(ctx, fmt.Sprintf("/api/v1/locations/%d/site-plan", id), data, filename, token); err != nil {
		return err
	}
	c.invalidateLocations()
	return nil
}

func (c *DansalClient) DeleteLocationSitePlan(ctx context.Context, id int, token string) error {
	if err := c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/locations/%d/site-plan", id), token, nil, nil, http.StatusNoContent); err != nil {
		return err
	}
	c.invalidateLocations()
	return nil
}

// UpdateLocationPlanPosition saves a room's position (0-1 percentage) on its
// building's site-plan image (#877). Marshals its own minimal body rather
// than going through UpdateLocation, which marshals the full Location struct
// — most of its string fields lack omitempty, so a sparse Location{PlanX,
// PlanY} literal would still serialize other fields as "" and merge-patch
// them over the room's real values (#880).
func (c *DansalClient) UpdateLocationPlanPosition(ctx context.Context, id int, x, y float64, token string) error {
	body, _ := json.Marshal(struct {
		PlanX *float64 `json:"plan_x"`
		PlanY *float64 `json:"plan_y"`
	}{PlanX: &x, PlanY: &y})
	if err := c.doMergePatch(ctx, fmt.Sprintf("/api/v1/locations/%d", id), token, body, nil); err != nil {
		return err
	}
	c.invalidateLocations()
	return nil
}

func (c *DansalClient) authed(ctx context.Context, method, path, token string, body []byte) (*http.Response, error) {
	var bodyReader io.Reader = http.NoBody
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, bodyReader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	c.setInternalHeader(req)
	return c.HTTP.Do(req)
}

func (c *DansalClient) CreateOrganization(ctx context.Context, org Organization, token string) (Organization, error) {
	body, _ := json.Marshal(orgWrite{Organization: org, Media: mediaPtr(org.Media)})
	var out Organization
	if err := c.do(ctx, http.MethodPost, "/api/v1/organizations", token, body, &out, http.StatusCreated); err != nil {
		return Organization{}, err
	}
	c.invalidateOrgs()
	return out, nil
}

func (c *DansalClient) UpdateOrganization(ctx context.Context, id int, org Organization, token string) error {
	body, _ := json.Marshal(orgWrite{Organization: org, Media: mediaPtr(org.Media)})
	if err := c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v1/organizations/%d", id), token, body, nil); err != nil {
		return err
	}
	c.invalidateOrgs()
	return nil
}

func (c *DansalClient) DeleteOrganization(ctx context.Context, id int, token string) error {
	if err := c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/organizations/%d", id), token, nil, nil, http.StatusOK, http.StatusNoContent); err != nil {
		return err
	}
	c.invalidateOrgs()
	return nil
}

// FetchSourceOptions are CreateFetchSource's optional settings.
type FetchSourceOptions struct {
	PublishMode   string // #2026
	MissingAction string // #2028
	SitemapPath   string // #2391
	// FetchIntervalHours (#2395); 0 = default.
	FetchIntervalHours int
}

func (c *DansalClient) CreateFetchSource(ctx context.Context, rawURL, typ string, tags []string, orgID *int, templateID *int, templateMode, templateData string, kuferConfig string, opts FetchSourceOptions, robotsAck bool, robotsReason, token string) (int, error) {
	payload := map[string]any{
		"url":  rawURL,
		"type": typ,
		"tags": tags,
	}
	if opts.PublishMode != "" {
		payload["publish_mode"] = opts.PublishMode
	}
	if opts.MissingAction != "" {
		payload["missing_action"] = opts.MissingAction
	}
	if opts.SitemapPath != "" {
		payload["sitemap_path"] = opts.SitemapPath
	}
	if opts.FetchIntervalHours > 0 {
		payload["fetch_interval_hours"] = opts.FetchIntervalHours
	}
	if robotsAck {
		payload["robots_ack"] = true
		payload["robots_ack_reason"] = robotsReason
	}
	if orgID != nil {
		payload["organization_id"] = *orgID
	}
	if templateID != nil {
		payload["template_id"] = *templateID
		payload["template_mode"] = templateMode
		payload["template_data"] = templateData
	}
	if kuferConfig != "" {
		payload["kufer_config"] = kuferConfig
	}
	body, _ := json.Marshal(payload)
	var events []any
	if err := c.do(ctx, http.MethodPost, "/api/v1/feeds", token, body, &events, http.StatusOK, http.StatusCreated); err != nil {
		return 0, err
	}
	return len(events), nil
}

// GetFetchSources returns every feed source the token may see. The API's
// default page is 100 rows, which missed newer feeds (#1818, #1827).
func (c *DansalClient) GetFetchSources(ctx context.Context, token string) ([]FetchSource, error) {
	return pageAll("/api/v1/feeds", func(u string, out *[]FetchSource) error {
		return c.do(ctx, http.MethodGet, u, token, nil, out)
	})
}

func (c *DansalClient) GetFetchSource(ctx context.Context, id int, token string) (FetchSource, error) {
	var src FetchSource
	return src, c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/feeds/%d", id), token, nil, &src)
}

// FetchSourceUpdate is the body for DansalClient.UpdateFetchSource. A named
// struct rather than another positional parameter, since Licence/
// Attribution/TermsURL/OptOut (#1483) would have made an already-9-parameter
// function harder to call correctly, not easier — same reasoning as
// EventInput in cmd/dansal/events.go.
type FetchSourceUpdate struct {
	Type         string
	Tags         []string
	DanceIDs     []int
	OrgID        *int
	TemplateID   *int
	TemplateMode string
	TemplateData string
	KuferConfig  string
	Licence      string
	Attribution  string
	TermsURL     string
	OptOut       bool
	PublishMode  string // #2026; "" keeps the setting
	// MissingAction (#2028); "" keeps the setting.
	MissingAction string
	// SitemapPath (#2391): sent for type sitemap-ical only.
	SitemapPath string
	// FetchIntervalHours (#2395); 0 keeps the setting.
	FetchIntervalHours int
}

func (c *DansalClient) UpdateFetchSource(ctx context.Context, id int, u FetchSourceUpdate, token string) error {
	payload := map[string]any{
		"type":            u.Type,
		"tags":            u.Tags,
		"dance_ids":       u.DanceIDs,
		"organization_id": u.OrgID,
		"template_id":     u.TemplateID,
		"template_mode":   u.TemplateMode,
		"template_data":   u.TemplateData,
		"kufer_config":    u.KuferConfig,
		"licence":         u.Licence,
		"attribution":     u.Attribution,
		"terms_url":       u.TermsURL,
		"opt_out":         u.OptOut,
	}
	if u.PublishMode != "" {
		payload["publish_mode"] = u.PublishMode
	}
	if u.MissingAction != "" {
		payload["missing_action"] = u.MissingAction
	}
	if u.Type == "sitemap-ical" {
		payload["sitemap_path"] = u.SitemapPath
	}
	if u.FetchIntervalHours > 0 {
		payload["fetch_interval_hours"] = u.FetchIntervalHours
	}
	body, _ := json.Marshal(payload)
	return c.do(ctx, http.MethodPatch, fmt.Sprintf("/api/v1/feeds/%d", id), token, body, nil)
}

func (c *DansalClient) GetLocations(ctx context.Context) ([]Location, error) {
	return cachedList(ctx, c, &c.locationsCache, locationsTTL, "/api/v1/locations", true)
}

// GetLocationsWithEventCounts fetches all locations with future/past event
// counts; used by the /embed/locations map.
func (c *DansalClient) GetLocationsWithEventCounts(ctx context.Context) ([]Location, error) {
	return pageAll("/api/v1/locations?with_event_counts=true", func(u string, out *[]Location) error {
		return c.get(ctx, u, out)
	})
}

func (c *DansalClient) GetLocationEventCounts(ctx context.Context, token string) (map[int]int, error) {
	var counts map[int]int
	return counts, c.do(ctx, http.MethodGet, "/api/v1/locations/event-counts", token, nil, &counts)
}

func (c *DansalClient) GetLocation(ctx context.Context, id int) (Location, error) {
	var loc Location
	if err := c.get(ctx, fmt.Sprintf("/api/v1/locations/%d", id), &loc); err != nil {
		return Location{}, err
	}
	return loc, nil
}

// LocationConflictError is returned by CreateLocation when the API responds
// 409 because a location with the same OSM place already exists.
type LocationConflictError struct {
	ExistingID int
	// Reason is the API's: "geohash" (another venue within ~150 m, may be
	// saved anyway with AllowNearby, #2238) or "osm" (same OSM place).
	Reason string
}

func (e *LocationConflictError) Error() string {
	return fmt.Sprintf("location already exists (id %d)", e.ExistingID)
}

func (c *DansalClient) CreateLocation(ctx context.Context, loc Location, token string) (Location, error) {
	body, _ := json.Marshal(locationWrite{Location: loc, Media: mediaPtr(loc.Media), AllowNearby: loc.AllowNearby})
	resp, err := c.authed(ctx, http.MethodPost, "/api/v1/locations", token, body)
	if err != nil {
		return Location{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden {
		return Location{}, fmt.Errorf("forbidden")
	}
	if resp.StatusCode == http.StatusConflict {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxAPIErrorBody))
		var body struct {
			ExistingID int    `json:"existing_id"`
			Reason     string `json:"reason"`
		}
		json.Unmarshal(b, &body)
		return Location{}, &LocationConflictError{ExistingID: body.ExistingID, Reason: body.Reason}
	}
	if resp.StatusCode != http.StatusCreated {
		return Location{}, apiErr(resp)
	}
	var results []struct {
		Location Location `json:"location"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&results); err != nil || len(results) == 0 {
		return Location{}, fmt.Errorf("unexpected response from create location")
	}
	c.invalidateLocations()
	return results[0].Location, nil
}

// locationPatchBody is UpdateLocation's merge-patch body. The API merges
// `attributes` key by key since #2103, so a full write of a known attribute
// map must send null for every known attribute it leaves out -- otherwise
// clearing one back to "not specified" would be ignored. A nil map (caller
// has no attribute information) is omitted and leaves the stored ones alone.
func locationPatchBody(loc Location) []byte {
	body, _ := json.Marshal(locationWrite{Location: loc, Media: mediaPtr(loc.Media), AllowNearby: loc.AllowNearby})
	if loc.Attributes == nil {
		return body
	}
	attrs := make(map[string]*bool, len(locAttrKeys)+len(loc.Attributes))
	for _, k := range locAttrKeys {
		attrs[k] = nil
	}
	for k, v := range loc.Attributes {
		attrs[k] = &v
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil {
		return body
	}
	m["attributes"], _ = json.Marshal(attrs)
	out, _ := json.Marshal(m)
	return out
}

func (c *DansalClient) UpdateLocation(ctx context.Context, id int, loc Location, token string) error {
	body := locationPatchBody(loc)
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, fmt.Sprintf("%s/api/v1/locations/%d", c.BaseURL, id), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/merge-patch+json")
	req.Header.Set("Authorization", "Bearer "+token)
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("forbidden")
	}
	if resp.StatusCode == http.StatusConflict {
		// #1302: same shape as CreateLocation's 409 — an OSM-ID or (since
		// #1302) geohash collision with a different location. Previously
		// unhandled here, so adminLocationSaveHandler's ConflictID/merge UI
		// was silently unreachable from the edit form; only create hit it.
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxAPIErrorBody))
		var body struct {
			ExistingID int    `json:"existing_id"`
			Reason     string `json:"reason"`
		}
		json.Unmarshal(b, &body)
		return &LocationConflictError{ExistingID: body.ExistingID, Reason: body.Reason}
	}
	if resp.StatusCode != http.StatusOK {
		return apiErr(resp)
	}
	c.invalidateLocations()
	return nil
}

// PatchLocationAttrs sends a raw JSON merge-patch to PATCH /api/v1/locations/{id}.
// body must be valid JSON; only the fields it contains are updated.
func (c *DansalClient) PatchLocationAttrs(ctx context.Context, id int, body []byte, token string) error {
	if err := c.doMergePatch(ctx, fmt.Sprintf("/api/v1/locations/%d", id), token, body, nil); err != nil {
		return err
	}
	c.invalidateLocations()
	return nil
}

func (c *DansalClient) GetLocationChildren(ctx context.Context, locationID int) ([]Location, error) {
	var children []Location
	if err := c.get(ctx, fmt.Sprintf("/api/v1/locations/%d/children", locationID), &children); err != nil {
		return nil, err
	}
	return children, nil
}

func (c *DansalClient) CreateLocationChild(ctx context.Context, locationID int, name, floorCondition string, capacity, sizeSqm *int, token string) (Location, error) {
	body, _ := json.Marshal(map[string]any{"name": name, "floor_condition": floorCondition, "capacity": capacity, "size_sqm": sizeSqm})
	var child Location
	return child, c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/locations/%d/children", locationID), token, body, &child, http.StatusCreated)
}

// DeleteLocationChild removes a child location — a room is just a location,
// so this is the same DELETE /api/v1/locations/{id} endpoint used everywhere else.
func (c *DansalClient) DeleteLocationChild(ctx context.Context, childID int, token string) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/locations/%d", childID), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) DeleteFetchSource(ctx context.Context, id int, token string) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/feeds/%d", id), token, nil, nil, http.StatusNoContent)
}

type FetchRunResult struct {
	Count     int
	New       int
	Updated   int
	Unchanged int
	// TimezoneFallback and Unparsed (#1392) count events whose time was
	// anchored from the feed's VTIMEZONE or the instance zone, and events
	// dropped as unparseable. Both are surfaced in the run toast so a feed
	// silently degrading no longer looks like a clean import.
	TimezoneFallback int
	Unparsed         int
}

// fetchPollInterval is how often RunFetchSource and the run-now page check a
// running job (#1709).
var fetchPollInterval = 2 * time.Second

// errFetchStillRunning means a run was still going when the wait ended. The
// import keeps running on the API, so this is not a failure.
var errFetchStillRunning = errors.New("fetch still running")

// FetchJob is a feed run the API executes in the background (#1709).
// State is "running", "ok" or "error".
type FetchJob struct {
	JobID     int             `json:"job_id"`
	SourceID  int             `json:"source_id"`
	State     string          `json:"state"`
	Error     string          `json:"error,omitempty"`
	ErrorCode string          `json:"error_code,omitempty"`
	Result    *FetchJobResult `json:"result,omitempty"`
}

// FetchJobResult is the outcome of a run that finished with State "ok".
type FetchJobResult struct {
	Events           []json.RawMessage `json:"events"`
	New              int               `json:"new"`
	Updated          int               `json:"updated"`
	Unchanged        int               `json:"unchanged"`
	TimezoneFallback int               `json:"timezone_fallback"`
	Unparsed         int               `json:"unparsed"`
}

// StartFetchSource starts a run of feed source id on the API and returns its
// job without waiting for the import (#1709). Poll it with GetFetchJob.
func (c *DansalClient) StartFetchSource(ctx context.Context, id int, token string) (FetchJob, error) {
	var job FetchJob
	err := c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/feeds/%d/fetch", id), token, nil, &job, http.StatusAccepted)
	return job, err
}

// GetFetchJob returns the current state of a run started by StartFetchSource.
func (c *DansalClient) GetFetchJob(ctx context.Context, id, jobID int, token string) (FetchJob, error) {
	var job FetchJob
	err := c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/feeds/%d/fetch/%d", id, jobID), token, nil, &job, http.StatusOK)
	return job, err
}

// RunFetchSource starts a run and waits for it by polling, up to
// FetchRunTimeout (#1395). The timeout only ends the wait: the import is a job
// on the API and keeps running, so the caller gets errFetchStillRunning rather
// than a cancelled import (#1709).
func (c *DansalClient) RunFetchSource(ctx context.Context, id int, token string) (FetchRunResult, error) {
	job, err := c.StartFetchSource(ctx, id, token)
	if err != nil {
		return FetchRunResult{}, err
	}
	timeout := c.FetchRunTimeout
	if timeout <= 0 {
		timeout = fastCallTimeout
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(fetchPollInterval)
	defer ticker.Stop()
	for job.State == "running" {
		select {
		case <-ctx.Done():
			return FetchRunResult{}, ctx.Err()
		case <-deadline.C:
			return FetchRunResult{}, errFetchStillRunning
		case <-ticker.C:
		}
		if job, err = c.GetFetchJob(ctx, id, job.JobID, token); err != nil {
			return FetchRunResult{}, err
		}
	}
	return fetchRunResultFromJob(job)
}

// fetchRunResultFromJob turns a finished job into the run result. A feed
// refused for robots.txt keeps its robots_not_acknowledged code so callers can
// send the admin to the acceptance form (#1545).
func fetchRunResultFromJob(job FetchJob) (FetchRunResult, error) {
	switch job.State {
	case "ok":
		var res FetchRunResult
		if r := job.Result; r != nil {
			res = FetchRunResult{Count: len(r.Events), New: r.New, Updated: r.Updated, Unchanged: r.Unchanged,
				TimezoneFallback: r.TimezoneFallback, Unparsed: r.Unparsed}
		}
		return res, nil
	case "error":
		if job.ErrorCode == "robots_not_acknowledged" {
			return FetchRunResult{}, &apiHTTPError{StatusCode: http.StatusConflict, Message: job.Error, ErrorCode: job.ErrorCode}
		}
		return FetchRunResult{}, errors.New(job.Error)
	}
	return FetchRunResult{}, errFetchStillRunning
}

func (c *DansalClient) BulkDeleteFetchSources(ctx context.Context, ids []int, token string) error {
	body, _ := json.Marshal(map[string]any{"ids": ids})
	return c.do(ctx, http.MethodPost, "/api/v1/feeds/bulk-delete", token, body, nil, http.StatusNoContent)
}

func (c *DansalClient) BulkRunFetchSources(ctx context.Context, ids []int, token string) error {
	body, _ := json.Marshal(map[string]any{"ids": ids})
	// Same FetchRunTimeout-or-fastCallTimeout fallback as RunFetchSource
	// (#1395): a bulk run drives the identical per-source import work, so a
	// slow-but-legitimate feed can be cut off here too if this still used
	// the shared fastCallTimeout (#1400).
	timeout := c.FetchRunTimeout
	if timeout <= 0 {
		timeout = fastCallTimeout
	}
	return c.doWithTimeout(ctx, timeout, http.MethodPost, "/api/v1/feeds/bulk-fetch", token, body, nil, http.StatusOK, http.StatusCreated)
}

func (c *DansalClient) BulkAssignFetchSourceOrg(ctx context.Context, ids []int, orgID *int, token string) error {
	body, _ := json.Marshal(map[string]any{"ids": ids, "organization_id": orgID})
	return c.do(ctx, http.MethodPost, "/api/v1/feeds/bulk-assign-org", token, body, nil, http.StatusNoContent)
}

func (c *DansalClient) UnassignLocationOrg(ctx context.Context, locationID, orgID int, token string) error {
	if err := c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/locations/%d/organizations/%d", locationID, orgID), token, nil, nil, http.StatusNoContent); err != nil {
		return err
	}
	c.invalidateLocations()
	return nil
}

func (c *DansalClient) BulkAssignLocationOrg(ctx context.Context, ids []int, orgID *int, token string) error {
	body, _ := json.Marshal(map[string]any{"ids": ids, "organization_id": orgID})
	if err := c.do(ctx, http.MethodPost, "/api/v1/locations/bulk-assign-org", token, body, nil, http.StatusNoContent); err != nil {
		return err
	}
	c.invalidateLocations()
	return nil
}

func (c *DansalClient) GetEventsByOrg(ctx context.Context, orgID int) ([]Event, error) {
	all, err := c.GetEvents(ctx, "")
	if err != nil {
		return nil, err
	}
	var events []Event
	for _, e := range all {
		if e.OrganizationID != nil && *e.OrganizationID == orgID {
			events = append(events, e)
		}
	}
	return events, nil
}

func (c *DansalClient) GetAllEventsByOrg(ctx context.Context, orgID int) ([]Event, error) {
	return c.getAllEventsPaged(ctx, fmt.Sprintf("/api/v1/events?is_published=true&include_past=true&organization_id=%d&with_musicians=true", orgID))
}

func (c *DansalClient) GetMusiciansByOrg(ctx context.Context, orgID int) ([]Musician, error) {
	var ms []Musician
	return ms, c.get(ctx, fmt.Sprintf("/api/v1/musicians?organization_id=%d", orgID), &ms)
}

func (c *DansalClient) GetUser(ctx context.Context, id int, token string) (UserInfo, error) {
	var u UserInfo
	return u, c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/users/%d", id), token, nil, &u)
}

func (c *DansalClient) UpdateUser(ctx context.Context, id int, fields map[string]string, token string) error {
	body, _ := json.Marshal(fields)
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v1/users/%d", id), token, body, nil)
}

// sendVerification posts a verification request for one channel. The three
// channel methods differ only in the channel value, the accepted status, and
// whether they decode the telegram deep-link from the response.
func (c *DansalClient) sendVerification(ctx context.Context, channel string, id int, baseURL, token string, out any, okStatus ...int) error {
	body, _ := json.Marshal(map[string]string{"channel": channel, "base_url": baseURL})
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/users/%d/verify", id), token, body, out, okStatus...)
}

func (c *DansalClient) SendEmailVerification(ctx context.Context, id int, baseURL, token string) error {
	return c.sendVerification(ctx, "email", id, baseURL, token, nil, http.StatusNoContent)
}

func (c *DansalClient) SendMatrixVerification(ctx context.Context, id int, baseURL, token string) error {
	return c.sendVerification(ctx, "matrix", id, baseURL, token, nil, http.StatusNoContent)
}

func (c *DansalClient) GetTelegramVerifyLink(ctx context.Context, id int, baseURL, token string) (string, error) {
	var result struct {
		DeepLink string `json:"deep_link"`
	}
	if err := c.sendVerification(ctx, "telegram", id, baseURL, token, &result); err != nil {
		return "", err
	}
	return result.DeepLink, nil
}

func (c *DansalClient) RequestMagicLogin(ctx context.Context, email, channel, baseURL string) error {
	payload := map[string]string{"email": email}
	if channel != "" && channel != "email" {
		payload["channel"] = channel
	}
	if baseURL != "" {
		payload["base_url"] = baseURL
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/v1/login/magic",
		bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	// The API honours base_url only from an internal caller (#2300).
	c.setInternalHeader(req)
	setVisitorIP(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

func (c *DansalClient) UseMagicLogin(ctx context.Context, token, clientIP, userAgent string) (*LoginResponse, error) {
	// POST with the token in the body (#1968): the consuming GET form is
	// deprecated, and a body keeps the token out of API access logs.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.BaseURL+"/api/v1/login/magic/consume", bytes.NewReader(tokenBody(token)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if clientIP != "" {
		req.Header.Set("X-Forwarded-For", clientIP)
	}
	if userAgent != "" {
		req.Header.Set("User-Agent", userAgent)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		return nil, fmt.Errorf("invalid_or_expired")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, apiErr(resp)
	}
	var lr LoginResponse
	return &lr, json.NewDecoder(resp.Body).Decode(&lr)
}

// tokenBody is the {"token": …} body of the POST forms that consume an
// emailed single-use token (#1968).
func tokenBody(token string) []byte {
	b, _ := json.Marshal(map[string]string{"token": token})
	return b
}

// ── event creation types ───────────────────────────────────────────────────

type EventCreateReq struct {
	// CreateAnyway confirms a manual create past a URL and start-time match
	// with an existing event (#1637).
	CreateAnyway       bool            `json:"create_anyway,omitempty"`
	Title              string          `json:"title"`
	Description        string          `json:"description,omitempty"`
	StartTime          string          `json:"start_time"`
	EndTime            string          `json:"end_time,omitempty"`
	HasBall            bool            `json:"has_ball"`
	HasWorkshop        bool            `json:"has_workshop"`
	HasFestival        bool            `json:"has_festival"`
	WorkshopDifficulty string          `json:"workshop_difficulty,omitempty"`
	BookingURL         string          `json:"booking_url,omitempty"`
	Food               string          `json:"food,omitempty"`
	Drink              string          `json:"drink,omitempty"`
	FloorCondition     string          `json:"floor_condition,omitempty"`
	AttendanceMode     string          `json:"attendance_mode,omitempty"` // #2044
	OnlineURL          string          `json:"online_url,omitempty"`
	Attributes         map[string]bool `json:"attributes,omitempty"`
	ContactName        string          `json:"contact_name,omitempty"`
	ContactEmail       string          `json:"contact_email,omitempty"`
	Tags               []string        `json:"tags,omitempty"`
	URL                string          `json:"url,omitempty"`
	OrganizationID     *int            `json:"organization_id,omitempty"`
	Pricing            *Pricing        `json:"pricing,omitempty"`
	LocationID         *int            `json:"location_id,omitempty"`
	Location           EventLocReq     `json:"location"`
	Musicians          []int           `json:"musicians,omitempty"`
	NoLiveMusic        bool            `json:"no_live_music"`
	Instructors        []int           `json:"instructors,omitempty"`
	Dances             []int           `json:"dances,omitempty"`
	ImageAIGenerated   bool            `json:"image_ai_generated,omitempty"`
	// IsPublished lets the admin create form save a new event as an
	// unpublished draft (#1254) — nil means "not specified", matching the
	// API's EventCreateRequest.IsPublished semantics (defaults to published).
	IsPublished *bool `json:"is_published,omitempty"`
}

type EventUpdateReq struct {
	Title              string `json:"title"`
	Description        string `json:"description,omitempty"`
	StartTime          string `json:"start_time"`
	EndTime            string `json:"end_time,omitempty"`
	HasBall            bool   `json:"has_ball"`
	HasWorkshop        bool   `json:"has_workshop"`
	HasFestival        bool   `json:"has_festival"`
	WorkshopDifficulty string `json:"workshop_difficulty,omitempty"`
	BookingURL         string `json:"booking_url,omitempty"`
	Food               string `json:"food,omitempty"`
	Drink              string `json:"drink,omitempty"`
	FloorCondition     string `json:"floor_condition,omitempty"`
	// #2044: offline/online/mixed and the online link; sent always, so a
	// form save can switch back to "offline" and clear the link.
	AttendanceMode       string          `json:"attendance_mode,omitempty"`
	OnlineURL            string          `json:"online_url"`
	Attributes           map[string]bool `json:"attributes,omitempty"`
	ContactName          string          `json:"contact_name,omitempty"`
	ContactEmail         string          `json:"contact_email,omitempty"`
	IsCancelled          bool            `json:"is_cancelled"`
	Availability         string          `json:"availability,omitempty"`
	TicketsTotal         int             `json:"tickets_total,omitempty"`
	BookingEnabled       bool            `json:"booking_enabled,omitempty"`
	ReservationRequested bool            `json:"reservation_requested,omitempty"`
	IsPublished          bool            `json:"is_published"`
	Tags                 []string        `json:"tags,omitempty"`
	URL                  string          `json:"url,omitempty"`
	OrganizationID       *int            `json:"organization_id,omitempty"`
	Pricing              *Pricing        `json:"pricing,omitempty"`
	LocationID           *int            `json:"location_id,omitempty"`
	Location             EventLocReq     `json:"location"`
	Musicians            []int           `json:"musicians,omitempty"`
	NoLiveMusic          bool            `json:"no_live_music"`
	Instructors          []int           `json:"instructors,omitempty"`
	Dances               []int           `json:"dances,omitempty"`
	ImageAIGenerated     bool            `json:"image_ai_generated,omitempty"`
}

type EventLocReq struct {
	Location    string   `json:"location"`
	ShortName   string   `json:"short_name,omitempty"`
	Address     string   `json:"address,omitempty"`
	Zipcode     string   `json:"zipcode,omitempty"`
	Town        string   `json:"town,omitempty"`
	Country     string   `json:"country,omitempty"`
	CountryCode string   `json:"country_code,omitempty"`
	Region      string   `json:"region,omitempty"`
	Latitude    *float64 `json:"latitude,omitempty"`
	Longitude   *float64 `json:"longitude,omitempty"`
}

type TimetableEntryReq struct {
	StartTime    string `json:"start_time"`
	EndTime      string `json:"end_time,omitempty"`
	Title        string `json:"title"`
	Description  string `json:"description,omitempty"`
	Room         string `json:"room,omitempty"`
	EntryType    string `json:"entry_type,omitempty"`
	EntryDate    string `json:"entry_date,omitempty"`
	LocationID   *int   `json:"location_id,omitempty"`
	MusicianID   *int   `json:"musician_id,omitempty"`
	InstructorID *int   `json:"instructor_id,omitempty"`
	// Difficulty (#1232) was missing here even though the response struct
	// (TimetableEntry above) and the API's own request type both have it —
	// adminTimetableSaveHandler unmarshals the admin UI's PUT body into
	// this struct before re-marshaling it for the API, so every save
	// silently dropped whatever difficulty the editor's widget had set,
	// regardless of what the browser actually sent.
	Difficulty string `json:"difficulty,omitempty"`
}

func (c *DansalClient) GetAdminEvents(ctx context.Context, token string, params url.Values) ([]Event, error) {
	path := "/api/v1/events"
	if len(params) > 0 {
		path += "?" + params.Encode()
	}
	var events []Event
	return events, c.do(ctx, http.MethodGet, path, token, nil, &events)
}

func (c *DansalClient) GetAdminEventsWithTotal(ctx context.Context, token string, params url.Values) ([]Event, int, error) {
	path := "/api/v1/events"
	if len(params) > 0 {
		path += "?" + params.Encode()
	}
	var events []Event
	total, err := c.getWithTotalAuthed(ctx, path, token, &events)
	return events, total, err
}

// DuplicateEventError is returned by CreateEvent when the API refuses a manual
// create because an event with the same URL and start time exists (#1637).
// The matched event's details are empty when the caller may not see it.
type DuplicateEventError struct {
	ExistingID        int    `json:"existing_id"`
	ExistingTitle     string `json:"existing_title"`
	ExistingStartTime int64  `json:"existing_start_time"`
	ExistingShortCode string `json:"existing_short_code"`
}

func (e *DuplicateEventError) Error() string {
	return fmt.Sprintf("event with this URL and start time already exists (id %d)", e.ExistingID)
}

func (c *DansalClient) CreateEvent(ctx context.Context, req EventCreateReq, token string) (Event, error) {
	body, _ := json.Marshal(req)
	resp, err := c.authed(ctx, http.MethodPost, "/api/v1/events", token, body)
	if err != nil {
		return Event{}, err
	}
	if resp.StatusCode == http.StatusConflict {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxAPIErrorBody))
		var dup DuplicateEventError
		json.Unmarshal(b, &dup)
		return Event{}, &dup
	}
	var result []Event
	if err := decodeAPIResponse(resp, &result, http.StatusCreated, http.StatusOK); err != nil {
		return Event{}, err
	}
	if len(result) == 0 {
		return Event{}, fmt.Errorf("no event in response")
	}
	c.invalidateEvents()
	return result[0], nil
}

func (c *DansalClient) DeleteEvent(ctx context.Context, id int, token string) error {
	if err := c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/events/%d", id), token, nil, nil, http.StatusNoContent); err != nil {
		return err
	}
	c.invalidateEvents()
	return nil
}

func (c *DansalClient) CreateEntityRedirect(ctx context.Context, entity string, oldID, newID int, token string) error {
	body, _ := json.Marshal(EntityRedirect{Entity: entity, OldID: oldID, NewID: newID})
	return c.do(ctx, http.MethodPost, "/api/v1/entity-redirects", token, body, nil, http.StatusNoContent)
}

func (c *DansalClient) GetEntityRedirect(ctx context.Context, entity string, oldID int) (EntityRedirect, error) {
	var result EntityRedirect
	err := c.get(ctx, fmt.Sprintf("/api/v1/redirects/%s/%d", entity, oldID), &result)
	return result, err
}

type EnrichEventReq struct {
	AddMusicianIDs []int    `json:"add_musician_ids,omitempty"`
	Pricing        *Pricing `json:"pricing,omitempty"`
}

func (c *DansalClient) EnrichEvent(ctx context.Context, eventID int, req EnrichEventReq, token string) error {
	body, _ := json.Marshal(req)
	if err := c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/events/%d/enrich", eventID), token, body, nil); err != nil {
		return err
	}
	c.invalidateEvents()
	return nil
}

func (c *DansalClient) DeleteEventImage(ctx context.Context, eventID int, token string) error {
	return c.deleteAvatar(ctx, fmt.Sprintf("/api/v1/events/%d/image", eventID), token)
}

// GalleryImage is one uploaded gallery picture (#1362).
type GalleryImage struct {
	ID          int    `json:"id"`
	Caption     string `json:"caption"`
	AIGenerated bool   `json:"ai_generated"`
	URL         string `json:"url"`
	ThumbURL    string `json:"thumb_url"`
}

// GalleryItemUpdate is one entry of UpdateMusicianGallery's ordered list.
type GalleryItemUpdate struct {
	ID          int    `json:"id"`
	Caption     string `json:"caption"`
	AIGenerated bool   `json:"ai_generated"`
}

// UploadMusicianGalleryImage adds one picture to a musician's gallery.
func (c *DansalClient) UploadMusicianGalleryImage(ctx context.Context, id int, data []byte, filename, caption string, ai bool, token string) error {
	fields := []string{"caption", caption}
	if ai {
		fields = append(fields, "ai_generated", "1")
	}
	body, contentType, err := multipartForm(filename, data, fields...)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+fmt.Sprintf("/api/v1/musicians/%d/gallery-images", id), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", contentType)
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return apiErr(resp)
	}
	return nil
}

// UpdateMusicianGallery sets the gallery's order, captions and AI flags;
// pictures left out of items are deleted.
func (c *DansalClient) UpdateMusicianGallery(ctx context.Context, id int, items []GalleryItemUpdate, token string) error {
	if items == nil {
		items = []GalleryItemUpdate{}
	}
	body, _ := json.Marshal(map[string]any{"items": items})
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v1/musicians/%d/gallery", id), token, body, nil)
}

func (c *DansalClient) DeleteMusicianImage(ctx context.Context, id int, token string) error {
	return c.deleteAvatar(ctx, fmt.Sprintf("/api/v1/musicians/%d/image", id), token)
}

func (c *DansalClient) DeleteOrgImage(ctx context.Context, id int, token string) error {
	return c.deleteAvatar(ctx, fmt.Sprintf("/api/v1/organizations/%d/image", id), token)
}

func (c *DansalClient) UploadSeriesImage(ctx context.Context, id int, data []byte, filename, token string) error {
	return c.uploadAvatar(ctx, fmt.Sprintf("/api/v1/series/%d/image", id), data, filename, token)
}

func (c *DansalClient) DeleteSeriesImage(ctx context.Context, id int, token string) error {
	return c.deleteAvatar(ctx, fmt.Sprintf("/api/v1/series/%d/image", id), token)
}

// multipartForm builds a single-file multipart body with the form field
// "image" plus any extraFields (a flat key, value, key, value, ... list —
// e.g. a gallery upload's caption/ai_generated), returning the body bytes
// and the Content-Type to send (#1517).
func multipartForm(filename string, data []byte, extraFields ...string) ([]byte, string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("image", filename)
	if err != nil {
		return nil, "", err
	}
	if _, err := fw.Write(data); err != nil {
		return nil, "", err
	}
	for i := 0; i+1 < len(extraFields); i += 2 {
		mw.WriteField(extraFields[i], extraFields[i+1])
	}
	mw.Close()
	return buf.Bytes(), mw.FormDataContentType(), nil
}

// uploadAvatar posts a single "image" file. token may be empty for manage-token
// endpoints that identify the request via the path instead.
func (c *DansalClient) uploadAvatar(ctx context.Context, path string, data []byte, filename, token string) error {
	body, contentType, err := multipartForm(filename, data)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", contentType)
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return apiErr(resp)
	}
	return nil
}

func (c *DansalClient) UploadOrgAvatar(ctx context.Context, id int, data []byte, filename, token string) error {
	return c.uploadAvatar(ctx, fmt.Sprintf("/api/v1/organizations/%d/avatar", id), data, filename, token)
}

func (c *DansalClient) UploadMusicianAvatar(ctx context.Context, id int, data []byte, filename, token string) error {
	return c.uploadAvatar(ctx, fmt.Sprintf("/api/v1/musicians/%d/avatar", id), data, filename, token)
}

func (c *DansalClient) UploadInstructorAvatar(ctx context.Context, id int, data []byte, filename, token string) error {
	return c.uploadAvatar(ctx, fmt.Sprintf("/api/v1/instructors/%d/avatar", id), data, filename, token)
}

func (c *DansalClient) deleteAvatar(ctx context.Context, path, token string) error {
	return c.do(ctx, http.MethodDelete, path, token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) DeleteOrgAvatar(ctx context.Context, id int, token string) error {
	return c.deleteAvatar(ctx, fmt.Sprintf("/api/v1/organizations/%d/avatar", id), token)
}

func (c *DansalClient) DeleteMusicianAvatar(ctx context.Context, id int, token string) error {
	return c.deleteAvatar(ctx, fmt.Sprintf("/api/v1/musicians/%d/avatar", id), token)
}

func (c *DansalClient) DeleteInstructorAvatar(ctx context.Context, id int, token string) error {
	return c.deleteAvatar(ctx, fmt.Sprintf("/api/v1/instructors/%d/avatar", id), token)
}

func (c *DansalClient) UploadSuggestManageImage(ctx context.Context, manageToken string, data []byte, filename string) error {
	return c.uploadAvatar(ctx, fmt.Sprintf("/api/v1/events/suggest/manage/%s/image", manageToken), data, filename, "")
}

// UploadSuggestGroupImage uploads the image of a send of several dates
// once; the API gives it to the send's other unpublished dates (#2383).
func (c *DansalClient) UploadSuggestGroupImage(ctx context.Context, manageToken string, data []byte, filename string) error {
	return c.uploadAvatar(ctx, fmt.Sprintf("/api/v1/events/suggest/manage/%s/image?group=1", manageToken), data, filename, "")
}

func (c *DansalClient) UploadEventImage(ctx context.Context, eventID int, data []byte, filename, token string) error {
	return c.uploadAvatar(ctx, fmt.Sprintf("/api/v1/events/%d/image", eventID), data, filename, token)
}

func (c *DansalClient) UpdateEvent(ctx context.Context, id int, req EventUpdateReq, token string) (Event, error) {
	body, _ := json.Marshal(req)
	var event Event
	if err := c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v1/events/%d", id), token, body, &event); err != nil {
		return Event{}, err
	}
	c.invalidateEvents()
	return event, nil
}

// apiErrorMessage extracts the "error" field from a dansal API error
// response body (see writeError in cmd/dansal/errors.go), falling back to
// the raw body text if it isn't the expected JSON shape.
func apiErrorMessage(resp *http.Response) string {
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIErrorBody))
	if err != nil || len(b) == 0 {
		return ""
	}
	var v struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(b, &v) == nil && v.Error != "" {
		return v.Error
	}
	return string(b)
}

func (c *DansalClient) ReplaceTimetable(ctx context.Context, eventID int, entries []TimetableEntryReq, token string) error {
	body, _ := json.Marshal(entries)
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v1/events/%d/timetable", eventID), token, body, nil)
}

func (c *DansalClient) AddTimetableEntries(ctx context.Context, eventID int, entries []TimetableEntryReq, token string) error {
	body, _ := json.Marshal(entries)
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/events/%d/timetable", eventID), token, body, nil)
}

func (c *DansalClient) DeleteTimetable(ctx context.Context, eventID int, token string) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/events/%d/timetable", eventID), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) AddEventExtraLocation(ctx context.Context, eventID, locationID int, token string) error {
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v1/events/%d/locations/%d", eventID, locationID), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) RemoveEventExtraLocation(ctx context.Context, eventID, locationID int, token string) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/events/%d/locations/%d", eventID, locationID), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) SetEventExtraLocationPrimary(ctx context.Context, eventID, locationID int, token string) error {
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v1/events/%d/locations/%d/primary", eventID, locationID), token, nil, nil, http.StatusNoContent)
}

// PatchEventDescription saves just the description field — used by the
// dedicated /admin/events/{id}/description editor (#1159) so it doesn't
// need to resubmit the whole event form.
func (c *DansalClient) PatchEventDescription(ctx context.Context, eventID int, description, token string) error {
	body, _ := json.Marshal(map[string]string{"description": description})
	return c.doMergePatch(ctx, fmt.Sprintf("/api/v1/events/%d", eventID), token, body, nil)
}

// PatchEventTimetableTracks replaces an event's timetable track palette
// (#1174) via merge-patch. tracks may be empty (but non-nil) to explicitly
// reset a custom palette back to the default.
func (c *DansalClient) PatchEventTimetableTracks(ctx context.Context, eventID int, tracks []TimetableTrack, token string) error {
	body, _ := json.Marshal(map[string][]TimetableTrack{"timetable_tracks": tracks})
	return c.doMergePatch(ctx, fmt.Sprintf("/api/v1/events/%d", eventID), token, body, nil)
}

// PatchEventTimetableRoomOrder persists the admin timetable editor's
// room-column drag order (#1237/#1278) via merge-patch. order is a list of
// room location IDs in display order; may be empty (but non-nil) to
// explicitly reset back to the default derivation.
func (c *DansalClient) PatchEventTimetableRoomOrder(ctx context.Context, eventID int, order []int, token string) error {
	body, _ := json.Marshal(map[string][]int{"timetable_room_order": order})
	return c.doMergePatch(ctx, fmt.Sprintf("/api/v1/events/%d", eventID), token, body, nil)
}

func (c *DansalClient) PatchEventTimes(ctx context.Context, eventID int, startTime, endTime, token string) error {
	body, _ := json.Marshal(map[string]string{"start_time": startTime, "end_time": endTime})
	return c.doMergePatch(ctx, fmt.Sprintf("/api/v1/events/%d", eventID), token, body, nil)
}

func (c *DansalClient) ConsumeVerification(ctx context.Context, token string) (string, error) {
	var result struct {
		Channel string `json:"channel"`
	}
	if err := c.do(ctx, http.MethodPost, "/api/v1/verify", "", tokenBody(token), &result); err != nil {
		return "", err
	}
	return result.Channel, nil
}

type OrgMember struct {
	OrganizationID int    `json:"organization_id"`
	UserID         int    `json:"user_id"`
	Email          string `json:"email,omitempty"`
	DisplayName    string `json:"display_name,omitempty"`
	Role           string `json:"role,omitempty"`
}

func (c *DansalClient) GetOrganizationMembers(ctx context.Context, orgID int, token string) ([]OrgMember, error) {
	var members []OrgMember
	return members, c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/organizations/%d/members", orgID), token, nil, &members)
}

// MeStats holds the event counts for the authenticated user.
type MeStats struct {
	EventsCreated    int `json:"events_created"`
	EventsLastEdited int `json:"events_last_edited"`
}

// MeInfo is the response from GET /api/v1/me: full user profile plus the
// token's expiry so callers can re-issue session cookies with the right TTL.
type MeInfo struct {
	UserInfo
	TokenExpiresAt string `json:"token_expires_at,omitempty"`
}

// GetMe returns the full profile for the token owner, including TokenExpiresAt.
func (c *DansalClient) GetMe(ctx context.Context, token string) (MeInfo, error) {
	var m MeInfo
	return m, c.do(ctx, http.MethodGet, "/api/v1/me", token, nil, &m)
}

// GetMeStats returns event creation and last-edit counts for the authenticated user.
func (c *DansalClient) GetMeStats(ctx context.Context, token string) (MeStats, error) {
	var s MeStats
	return s, c.do(ctx, http.MethodGet, "/api/v1/me/stats", token, nil, &s)
}

// GetOrganizationMembersBulk fetches members for multiple orgs in one request,
// returning a map of org ID → member list.
func (c *DansalClient) GetOrganizationMembersBulk(ctx context.Context, orgIDs []int, token string) (map[int][]OrgMember, error) {
	if len(orgIDs) == 0 {
		return map[int][]OrgMember{}, nil
	}
	parts := make([]string, len(orgIDs))
	for i, id := range orgIDs {
		parts[i] = strconv.Itoa(id)
	}
	var result map[int][]OrgMember
	return result, c.do(ctx, http.MethodGet,
		"/api/v1/organizations/members?org_ids="+strings.Join(parts, ","), token, nil, &result)
}

// GetUserOrganizationIDs returns the IDs of all organizations the given user belongs to.
func (c *DansalClient) GetUserOrganizationIDs(ctx context.Context, userID int, token string) ([]int, error) {
	var result struct {
		OrganizationIDs []int `json:"organization_ids"`
	}
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/users/%d/organizations", userID), token, nil, &result); err != nil {
		return nil, err
	}
	return result.OrganizationIDs, nil
}

// ── contact board ────────────────────────────────────────────────────────────

type ContactPost struct {
	ID               int               `json:"id"`
	EventID          int               `json:"event_id"`
	Type             string            `json:"type"`
	City             string            `json:"city"`
	OsmID            *int64            `json:"osm_id,omitempty"`
	Lat              *float64          `json:"lat,omitempty"`
	Lon              *float64          `json:"lon,omitempty"`
	Persons          int               `json:"persons"`
	Message          string            `json:"message,omitempty"`
	Nickname         string            `json:"nickname"`
	TelegramUsername string            `json:"telegram_username,omitempty"`
	CreatedAt        string            `json:"created_at"`
	Event            *ContactPostEvent `json:"event,omitempty"`
	ImageURLs        []string          `json:"image_urls,omitempty"`
}

type ContactPostEvent struct {
	ID        int    `json:"id"`
	Title     string `json:"title"`
	StartTime string `json:"start_time"`
	Town      string `json:"town,omitempty"`
	Country   string `json:"country,omitempty"`
}

func (c *DansalClient) GetContactPosts(ctx context.Context, eventID int) ([]ContactPost, error) {
	var posts []ContactPost
	return posts, c.get(ctx, fmt.Sprintf("/api/v1/events/%d/contact-posts", eventID), &posts)
}

func (c *DansalClient) GetAllContactPosts(ctx context.Context, params url.Values) ([]ContactPost, error) {
	path := "/api/v1/contact-posts"
	if len(params) > 0 {
		path += "?" + params.Encode()
	}
	var posts []ContactPost
	return posts, c.get(ctx, path, &posts)
}

// CreateContactPost submits a board post and returns (telegramVerifyURL, error).
// telegramVerifyURL is non-empty only when the post was submitted with a Telegram username.
// baseURL is forwarded so the API can generate correct public links in emails.
// CreateContactPost submits a board post and returns (telegramVerifyURL, firstPost, error).
// firstPost is true when this was the first live post for the event (AP notification needed).
func (c *DansalClient) CreateContactPost(ctx context.Context, eventID int, post map[string]any, baseURL, sessionToken, bsToken string) (string, bool, error) {
	body, _ := json.Marshal(post)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.BaseURL+fmt.Sprintf("/api/v1/events/%d/contact-posts", eventID),
		bytes.NewReader(body))
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Content-Type", "application/json")
	if baseURL != "" {
		req.Header.Set("X-Base-URL", baseURL)
	}
	if sessionToken != "" {
		req.Header.Set("Authorization", "Bearer "+sessionToken)
	}
	if bsToken != "" {
		req.Header.Set("X-Board-Session", bsToken)
	}
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return "", false, apiErr(resp)
	}
	var result struct {
		TelegramVerifyURL string `json:"telegram_verify_url"`
		FirstPost         bool   `json:"first_post"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", false, err
	}
	return result.TelegramVerifyURL, result.FirstPost, nil
}

func (c *DansalClient) DeleteContactPost(ctx context.Context, id int, token string) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/contact-posts/%d", id), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) DeleteContactPostByManageToken(ctx context.Context, token string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.BaseURL+"/api/v1/contact-posts/token/"+token, nil)
	if err != nil {
		return err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("not found")
	}
	if resp.StatusCode == http.StatusGone {
		return fmt.Errorf("expired")
	}
	if resp.StatusCode != http.StatusNoContent {
		return apiErr(resp)
	}
	return nil
}

// ContactPostImageInfo holds the ID and URL of a single contact-post image.
// ID is included so the manage page can build per-image delete URLs.
type ContactPostImageInfo struct {
	ID  int    `json:"id"`
	URL string `json:"url"`
}

// ContactManageResult holds the state of a contact post fetched by manage token.
type ContactManageResult struct {
	ID            int                    `json:"id"`
	EventID       int                    `json:"event_id"`
	Type          string                 `json:"type"`
	City          string                 `json:"city"`
	Persons       int                    `json:"persons"`
	Message       string                 `json:"message"`
	Nickname      string                 `json:"nickname"`
	EmailVerified bool                   `json:"email_verified"`
	ExpiresAt     string                 `json:"expires_at"`
	Expired       bool                   `json:"expired"`
	JustVerified  bool                   `json:"just_verified"`
	FirstPost     bool                   `json:"first_post"`
	Images        []ContactPostImageInfo `json:"images,omitempty"`
}

func (c *DansalClient) GetContactPostByToken(ctx context.Context, token string) (ContactManageResult, error) {
	var result ContactManageResult
	return result, c.get(ctx, "/api/v1/contact-posts/manage/"+token, &result)
}

func (c *DansalClient) UpdateContactPost(ctx context.Context, id int, token string, fields map[string]any) error {
	body, _ := json.Marshal(fields)
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch,
		fmt.Sprintf("%s/api/v1/contact-posts/%d?token=%s", c.BaseURL, id, token),
		bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/merge-patch+json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return apiErr(resp)
	}
	return nil
}

// ── board sessions (#1047) ───────────────────────────────────────────────────

// BoardSessionInfo holds the email and expiry returned by GET /api/v1/board-sessions/me.
type BoardSessionInfo struct {
	Email     string `json:"email"`
	Nickname  string `json:"nickname"`
	ExpiresAt string `json:"expires_at"`
}

// CreateBoardSession calls POST /api/v1/board-sessions with manageToken as proof
// of email ownership and returns the session token and its expiry string.
func (c *DansalClient) CreateBoardSession(ctx context.Context, manageToken string) (token, expiresAt string, err error) {
	body, _ := json.Marshal(map[string]string{"manage_token": manageToken})
	req, e := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/v1/board-sessions", bytes.NewReader(body))
	if e != nil {
		return "", "", e
	}
	req.Header.Set("Content-Type", "application/json")
	c.setInternalHeader(req)
	resp, e := c.HTTP.Do(req)
	if e != nil {
		return "", "", e
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", apiErr(resp)
	}
	var out struct {
		Token     string `json:"token"`
		ExpiresAt string `json:"expires_at"`
	}
	if e := json.NewDecoder(resp.Body).Decode(&out); e != nil {
		return "", "", e
	}
	return out.Token, out.ExpiresAt, nil
}

// GetBoardSessionMe validates a board session cookie token and returns its info.
// bsToken is the raw token from the dsw_board cookie.
func (c *DansalClient) GetBoardSessionMe(ctx context.Context, bsToken string) (BoardSessionInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/api/v1/board-sessions/me", nil)
	if err != nil {
		return BoardSessionInfo{}, err
	}
	req.Header.Set("X-Board-Session", bsToken)
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return BoardSessionInfo{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return BoardSessionInfo{}, errNotFound
	}
	var info BoardSessionInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return BoardSessionInfo{}, err
	}
	return info, nil
}

// DeleteBoardSession removes the session identified by bsToken from the server.
func (c *DansalClient) DeleteBoardSession(ctx context.Context, bsToken string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.BaseURL+"/api/v1/board-sessions/me", nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Board-Session", bsToken)
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// RequestBoardSessionRenew asks the API to send a one-time renew link to email.
// Always succeeds (enumeration resistance); errors are suppressed.
func (c *DansalClient) RequestBoardSessionRenew(ctx context.Context, email, baseURL string) error {
	body, _ := json.Marshal(map[string]string{"email": email, "base_url": baseURL})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/v1/board-sessions/renew-request", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// UseBoardSessionRenew consumes a single-use renew token (POSTed in the body,
// #1968) and returns a new board session token and expiry.
func (c *DansalClient) UseBoardSessionRenew(ctx context.Context, renewToken string) (token, expiresAt string, err error) {
	var out struct {
		Token     string `json:"token"`
		ExpiresAt string `json:"expires_at"`
	}
	if err := c.do(ctx, http.MethodPost, "/api/v1/board-sessions/renew", "", tokenBody(renewToken), &out); err != nil {
		return "", "", err
	}
	return out.Token, out.ExpiresAt, nil
}

// ── bookings ─────────────────────────────────────────────────────────────────

type Booking struct {
	ID        int    `json:"id"`
	EventID   int    `json:"event_id"`
	Name      string `json:"name"`
	Email     string `json:"email,omitempty"`
	Persons   int    `json:"persons"`
	Message   string `json:"message,omitempty"`
	Status    string `json:"status"`
	QRToken   string `json:"qr_token,omitempty"`
	CreatedAt string `json:"created_at"`
}

func (c *DansalClient) GetBookings(ctx context.Context, eventID int, token string) ([]Booking, error) {
	var out []Booking
	return out, c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/events/%d/bookings", eventID), token, nil, &out)
}

func (c *DansalClient) UpdateBookingStatus(ctx context.Context, bookingID int, status, token string) error {
	body, _ := json.Marshal(map[string]string{"status": status})
	return c.do(ctx, http.MethodPatch, fmt.Sprintf("/api/v1/bookings/%d/status", bookingID), token, body, nil, http.StatusNoContent)
}

func (c *DansalClient) DeleteBooking(ctx context.Context, bookingID int, token string) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/bookings/%d", bookingID), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) CheckinBooking(ctx context.Context, qrToken, authToken string) (Booking, error) {
	var b Booking
	return b, c.do(ctx, http.MethodGet, "/api/v1/bookings/checkin/"+qrToken, authToken, nil, &b)
}

func (c *DansalClient) CreateBooking(ctx context.Context, eventID int, fields map[string]any, baseURL string) error {
	body, _ := json.Marshal(fields)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.BaseURL+fmt.Sprintf("/api/v1/events/%d/bookings", eventID),
		bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if baseURL != "" {
		req.Header.Set("X-Base-URL", baseURL)
	}
	c.setInternalHeader(req) // so the API trusts X-Base-URL (#1972)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("booking_disabled")
	}
	if resp.StatusCode != http.StatusCreated {
		return apiErr(resp)
	}
	return nil
}

type BookingVerifyResult struct {
	QRToken    string `json:"qr_token"`
	CheckinURL string `json:"checkin_url"`
}

func (c *DansalClient) VerifyBooking(ctx context.Context, token string) (BookingVerifyResult, error) {
	var result BookingVerifyResult
	return result, c.do(ctx, http.MethodPost, "/api/v1/bookings/verify", "", tokenBody(token), &result)
}

// ContactPoster creates a pending contact request and returns (telegramVerifyURL, error).
func (c *DansalClient) ContactPoster(ctx context.Context, id int, email, telegram, message, baseURL, sessionToken string) (string, error) {
	body, _ := json.Marshal(map[string]string{"email": email, "telegram": telegram, "message": message})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.BaseURL+fmt.Sprintf("/api/v1/contact-posts/%d/contact", id),
		bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if baseURL != "" {
		req.Header.Set("X-Base-URL", baseURL)
	}
	if sessionToken != "" {
		req.Header.Set("Authorization", "Bearer "+sessionToken)
	}
	c.setInternalHeader(req) // so the API trusts X-Base-URL (#1972)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusNoContent {
		return "", apiErr(resp)
	}
	if resp.StatusCode == http.StatusNoContent {
		return "", nil
	}
	var result map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}
	if tgURL, ok := result["telegram_verify_url"].(string); ok {
		return tgURL, nil
	}
	return "", nil
}

// ResendManage asks the API to email manage links for all live posts at email.
// The API always returns 200 (enumeration resistance); errors here are network
// or server failures. baseURL is forwarded as X-Base-URL so the API can
// construct correct public links in the email.
func (c *DansalClient) ResendManage(ctx context.Context, email, baseURL string) error {
	body, _ := json.Marshal(map[string]string{"email": email})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.BaseURL+"/api/v1/contact-posts/resend-manage",
		bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if baseURL != "" {
		req.Header.Set("X-Base-URL", baseURL)
	}
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// UploadContactPostImage uploads imgData as a new image for postID, authorized
// by the post's manage token. Returns the new image ID and URL on success.
func (c *DansalClient) UploadContactPostImage(ctx context.Context, postID int, token string, imgData []byte, filename string) (ContactPostImageInfo, error) {
	body, contentType, err := multipartForm(filename, imgData)
	if err != nil {
		return ContactPostImageInfo{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("%s/api/v1/contact-posts/%d/images?token=%s", c.BaseURL, postID, url.QueryEscape(token)),
		bytes.NewReader(body))
	if err != nil {
		return ContactPostImageInfo{}, err
	}
	req.Header.Set("Content-Type", contentType)
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return ContactPostImageInfo{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return ContactPostImageInfo{}, apiErr(resp)
	}
	var info ContactPostImageInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return ContactPostImageInfo{}, err
	}
	return info, nil
}

// DeleteContactPostImage deletes a single image from postID, authorized by token.
func (c *DansalClient) DeleteContactPostImage(ctx context.Context, postID, imgID int, token string) error {
	return c.do(ctx, http.MethodDelete,
		fmt.Sprintf("/api/v1/contact-posts/%d/images/%d?token=%s", postID, imgID, url.QueryEscape(token)),
		"", nil, nil, http.StatusNoContent)
}

// InviteInfo holds the public fields returned by GET /api/v1/invites/{token}.
type InviteInfo struct {
	Role        string `json:"role"`
	Expired     bool   `json:"expired"`
	PresetEmail string `json:"preset_email"`
}

func (c *DansalClient) GetInviteInfo(ctx context.Context, token string) (InviteInfo, error) {
	var info InviteInfo
	return info, c.get(ctx, "/api/v1/invites/"+token, &info)
}

// ── users & invites ───────────────────────────────────────────────────────────

type InviteLink struct {
	ID         int    `json:"id"`
	Token      string `json:"token"`
	Role       string `json:"role"`
	InviteType string `json:"type,omitempty"`
	OrgID      *int   `json:"org_id,omitempty"`
	ExpiresAt  string `json:"expires_at"`
	UsedAt     string `json:"used_at,omitempty"`
	CreatedAt  string `json:"created_at"`
}

func (c *DansalClient) GetAllUsers(ctx context.Context, token string) ([]UserInfo, error) {
	var users []UserInfo
	return users, c.do(ctx, http.MethodGet, "/api/v1/users", token, nil, &users)
}

func (c *DansalClient) GenerateMagicLink(ctx context.Context, userID int, sessionToken, baseURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("%s/api/v1/users/%d/magic-link", c.BaseURL, userID), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+sessionToken)
	if baseURL != "" {
		req.Header.Set("X-Base-URL", baseURL)
	}
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", apiErr(resp)
	}
	var result struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}
	return result.URL, nil
}

type SessionInfo struct {
	ID          int    `json:"id"`
	UserAgent   string `json:"user_agent"`
	IP          string `json:"ip"`
	Fingerprint bool   `json:"fingerprint"`
	CreatedAt   string `json:"created_at"`
	LastSeenAt  string `json:"last_seen_at"`
	ExpiresAt   string `json:"expires_at"`
	Current     bool   `json:"current"`
	LoginMethod string `json:"login_method,omitempty"`
	// PasswordChangeWithoutOld (#1888): set on the current session when it
	// was started by a recent non-password login.
	PasswordChangeWithoutOld bool `json:"password_change_without_old,omitempty"`
}

// passwordChangeWithoutOld reports whether the current session among
// sessions may set a new password without the old one (#1888).
func passwordChangeWithoutOld(sessions []SessionInfo) bool {
	for _, s := range sessions {
		if s.Current {
			return s.PasswordChangeWithoutOld
		}
	}
	return false
}

func (c *DansalClient) GetSessions(ctx context.Context, token string) ([]SessionInfo, error) {
	var sessions []SessionInfo
	return sessions, c.do(ctx, http.MethodGet, "/api/v1/sessions", token, nil, &sessions)
}

func (c *DansalClient) RevokeSession(ctx context.Context, sessionID int, token string) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/sessions/%d", sessionID), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) SetUserDisabled(ctx context.Context, id int, disabled bool, token string) error {
	body, _ := json.Marshal(map[string]any{"disabled": disabled})
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v1/users/%d", id), token, body, nil)
}

func (c *DansalClient) DeleteOwnAccount(ctx context.Context, token string) error {
	return c.do(ctx, http.MethodDelete, "/api/v1/me", token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) AddOrgMember(ctx context.Context, orgID, userID int, token string) error {
	body, _ := json.Marshal(map[string]int{"user_id": userID})
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/organizations/%d/members", orgID), token, body, nil, http.StatusCreated)
}

func (c *DansalClient) RemoveOrgMember(ctx context.Context, orgID, userID int, token string) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/organizations/%d/members/%d", orgID, userID), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) GetDances(ctx context.Context) ([]Dance, error) {
	return cachedList(ctx, c, &c.dancesCache, dancesTTL, "/api/v1/dances", false)
}

func (c *DansalClient) GetTags(ctx context.Context) ([]Tag, error) {
	tags, err := cachedList(ctx, c, &c.tagsCache, tagsTTL, "/api/v1/tags", false)
	if err == nil {
		setTagVocab(tags) // for code without a client: AP builders (#1942)
	}
	return tags, err
}

func (c *DansalClient) GetTagMap(ctx context.Context) (map[string]Tag, error) {
	tags, err := c.GetTags(ctx)
	if err != nil {
		return nil, err
	}
	m := make(map[string]Tag, len(tags))
	for _, t := range tags {
		m[t.Slug] = t
	}
	return m, nil
}

// CategoryAlias mirrors the JSON returned by /api/v1/category-aliases: a
// mapping from a raw feed category string (e.g. "Bal Folk Termine") to a
// known tag slug (e.g. "bal-folk"), set up via the import preview UI or the
// /admin/category-mappings page (#1093).
type CategoryAlias struct {
	Category string `json:"category"`
	TagSlug  string `json:"tag_slug"`
}

func (c *DansalClient) GetCategoryAliases(ctx context.Context) ([]CategoryAlias, error) {
	var aliases []CategoryAlias
	return aliases, c.get(ctx, "/api/v1/category-aliases", &aliases)
}

func (c *DansalClient) CreateCategoryAlias(ctx context.Context, category, tagSlug, token string) error {
	body, _ := json.Marshal(CategoryAlias{Category: category, TagSlug: tagSlug})
	return c.do(ctx, http.MethodPost, "/api/v1/category-aliases", token, body, nil, http.StatusNoContent)
}

func (c *DansalClient) DeleteCategoryAlias(ctx context.Context, category, token string) error {
	return c.do(ctx, http.MethodDelete, "/api/v1/category-aliases?category="+url.QueryEscape(category), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) CreateDance(ctx context.Context, name, token string) (Dance, error) {
	body, _ := json.Marshal(map[string]string{"name": name})
	var d Dance
	if err := c.do(ctx, http.MethodPost, "/api/v1/dances", token, body, &d, http.StatusCreated); err != nil {
		return Dance{}, err
	}
	c.invalidateDances()
	return d, nil
}

// UpdateDance replaces a dance's name and description (#1290) — full
// replace, matching the API's PUT semantics; there's no partial-update
// PATCH for this small an entity.
func (c *DansalClient) UpdateDance(ctx context.Context, id int, name, description, token string) (Dance, error) {
	body, _ := json.Marshal(Dance{Name: name, Description: description})
	var d Dance
	if err := c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v1/dances/%d", id), token, body, &d, http.StatusOK); err != nil {
		return Dance{}, err
	}
	c.invalidateDances()
	return d, nil
}

func (c *DansalClient) DeleteDance(ctx context.Context, id int, token string) error {
	if err := c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/dances/%d", id), token, nil, nil, http.StatusNoContent); err != nil {
		return err
	}
	c.invalidateDances()
	return nil
}

func (c *DansalClient) ListInvites(ctx context.Context, token string) ([]InviteLink, error) {
	var links []InviteLink
	return links, c.do(ctx, http.MethodGet, "/api/v1/invites", token, nil, &links)
}

// OIDCProvider mirrors the JSON returned by GET /api/v1/oidc/providers — a
// registered external identity provider (#1095). Never carries the
// client_secret, which stays server-side on the dansal API.
type OIDCProvider struct {
	ID          int    `json:"id"`
	OrgID       *int   `json:"org_id,omitempty"`
	Kind        string `json:"kind"` // "oidc" (default) or "mastodon" (#1097)
	IssuerURL   string `json:"issuer_url"`
	ClientID    string `json:"client_id"`
	DisplayName string `json:"display_name"`
	Enabled     bool   `json:"enabled"`
	// LinkEnabled is false only for a self-registered Mastodon provider
	// (#1098) whose instance rejected the account-linking redirect URI.
	LinkEnabled bool `json:"link_enabled"`
}

// GetOIDCProviders lists enabled providers. orgID nil returns instance-wide
// providers only; a non-nil orgID also includes that org's own providers.
func (c *DansalClient) GetOIDCProviders(ctx context.Context, orgID *int) ([]OIDCProvider, error) {
	path := "/api/v1/oidc/providers"
	if orgID != nil {
		path += "?org_id=" + strconv.Itoa(*orgID)
	}
	var providers []OIDCProvider
	return providers, c.get(ctx, path, &providers)
}

// GetOIDCProvidersAuthed is GetOIDCProviders with a Bearer token — an admin
// caller gets every provider (including disabled and org-scoped ones), for
// the /admin/oidc-providers management page. A non-admin token is treated
// the same as GetOIDCProviders(nil) server-side.
func (c *DansalClient) GetOIDCProvidersAuthed(ctx context.Context, token string) ([]OIDCProvider, error) {
	var providers []OIDCProvider
	return providers, c.getWithHeader(ctx, "/api/v1/oidc/providers", token, nil, &providers)
}

// GetOIDCProvidersMine is GetOIDCProvidersAuthed for a user-role caller
// managing their own org's providers on /admin/oidc-providers — every row
// (enabled or not) for orgs the caller belongs to, never instance-wide ones.
func (c *DansalClient) GetOIDCProvidersMine(ctx context.Context, token string) ([]OIDCProvider, error) {
	var providers []OIDCProvider
	return providers, c.getWithHeader(ctx, "/api/v1/oidc/providers?scope=mine", token, nil, &providers)
}

// CreateOIDCProvider registers a new external identity provider. Admin: any
// org (or instance-wide). User: only an org they belong to.
//
// loginBaseURLs (#2334) are the domains users sign in on (cfg.loginBaseURLs),
// so a self-registered Mastodon app gets callbacks for each of them.
func (c *DansalClient) CreateOIDCProvider(ctx context.Context, orgID *int, kind, issuerURL, clientID, clientSecret, displayName string, loginBaseURLs []string, token string) (OIDCProvider, error) {
	payload := map[string]any{
		"kind":            kind,
		"issuer_url":      issuerURL,
		"client_id":       clientID,
		"client_secret":   clientSecret,
		"display_name":    displayName,
		"login_base_urls": loginBaseURLs,
	}
	if orgID != nil {
		payload["org_id"] = *orgID
	}
	body, _ := json.Marshal(payload)
	var p OIDCProvider
	return p, c.do(ctx, http.MethodPost, "/api/v1/oidc/providers", token, body, &p, http.StatusCreated)
}

// DeleteOIDCProvider removes a provider. Admin: any provider. User: only one
// belonging to an org they're a member of.
func (c *DansalClient) DeleteOIDCProvider(ctx context.Context, id int, token string) error {
	return c.do(ctx, http.MethodDelete, "/api/v1/oidc/providers/"+strconv.Itoa(id), token, nil, nil, http.StatusNoContent)
}

// OIDCSessionResponse is the flat session shape shared by every non-password
// login path (WebAuthn, OIDC) — see issueSessionResponse in cmd/dansal.
type OIDCSessionResponse struct {
	Token     string `json:"token"`
	ExpiresAt string `json:"expires_at"`
	UserID    int    `json:"user_id"`
	Email     string `json:"email"`
	Role      string `json:"role"`
}

// OIDCStart begins an authorization-code+PKCE flow for providerID and
// returns a flow_id (to round-trip via OIDCCallback) plus the URL to
// redirect the browser to. inviteToken is empty for a plain returning-user
// login.
func (c *DansalClient) OIDCStart(ctx context.Context, providerID int, redirectURI, inviteToken string) (flowID, authorizeURL string, err error) {
	body, _ := json.Marshal(struct {
		ProviderID  int    `json:"provider_id"`
		RedirectURI string `json:"redirect_uri"`
		InviteToken string `json:"invite_token,omitempty"`
	}{providerID, redirectURI, inviteToken})
	var out struct {
		FlowID       string `json:"flow_id"`
		AuthorizeURL string `json:"authorize_url"`
	}
	if err := c.do(ctx, http.MethodPost, "/api/v1/oidc/start", "", body, &out); err != nil {
		return "", "", err
	}
	return out.FlowID, out.AuthorizeURL, nil
}

// OIDCCallback completes the flow: exchanges the code, verifies the ID
// token, and either redeems the flow's invite or logs in an existing linked
// account. providerID is the one in the callback URL; the API refuses a flow
// started with another provider.
func (c *DansalClient) OIDCCallback(ctx context.Context, providerID int, flowID, code, state string) (*OIDCSessionResponse, error) {
	body, _ := json.Marshal(struct {
		FlowID     string `json:"flow_id"`
		ProviderID int    `json:"provider_id"`
		Code       string `json:"code"`
		State      string `json:"state"`
	}{flowID, providerID, code, state})
	var out OIDCSessionResponse
	if err := c.do(ctx, http.MethodPost, "/api/v1/oidc/callback", "", body, &out, http.StatusOK, http.StatusCreated); err != nil {
		return nil, err
	}
	return &out, nil
}

// UserIdentity mirrors the JSON returned by GET /api/v1/me/oidc-identities
// — a linked external identity shown on /settings (#1096).
type UserIdentity struct {
	ID          int64  `json:"id"`
	IssuerURL   string `json:"issuer_url"`
	DisplayName string `json:"display_name,omitempty"`
	LinkedAt    string `json:"linked_at"`
}

// ListOIDCIdentities lists the caller's own linked OIDC identities.
func (c *DansalClient) ListOIDCIdentities(ctx context.Context, token string) ([]UserIdentity, error) {
	var items []UserIdentity
	return items, c.do(ctx, http.MethodGet, "/api/v1/me/oidc-identities", token, nil, &items)
}

// DeleteOIDCIdentity unlinks an identity. Fails with a conflict if it's the
// caller's last login method.
func (c *DansalClient) DeleteOIDCIdentity(ctx context.Context, id int64, token string) error {
	return c.do(ctx, http.MethodDelete, "/api/v1/me/oidc-identities/"+strconv.FormatInt(id, 10), token, nil, nil, http.StatusNoContent)
}

// OIDCLinkStart begins an authorization-code+PKCE flow for an
// already-authenticated user who wants to link providerID to their existing
// account, mirroring OIDCStart's shape but authenticated and without an
// invite token.
func (c *DansalClient) OIDCLinkStart(ctx context.Context, providerID int, redirectURI, token string) (flowID, authorizeURL string, err error) {
	body, _ := json.Marshal(struct {
		ProviderID  int    `json:"provider_id"`
		RedirectURI string `json:"redirect_uri"`
	}{providerID, redirectURI})
	var out struct {
		FlowID       string `json:"flow_id"`
		AuthorizeURL string `json:"authorize_url"`
	}
	if err := c.do(ctx, http.MethodPost, "/api/v1/oidc/link-start", token, body, &out); err != nil {
		return "", "", err
	}
	return out.FlowID, out.AuthorizeURL, nil
}

// OIDCLinkCallback completes a link flow started via OIDCLinkStart. Unlike
// OIDCCallback, no session is issued — the caller is already logged in —
// so this just reports success or failure of attaching the identity.
func (c *DansalClient) OIDCLinkCallback(ctx context.Context, providerID int, flowID, code, state string) error {
	body, _ := json.Marshal(struct {
		FlowID     string `json:"flow_id"`
		ProviderID int    `json:"provider_id"`
		Code       string `json:"code"`
		State      string `json:"state"`
	}{flowID, providerID, code, state})
	return c.do(ctx, http.MethodPost, "/api/v1/oidc/callback", "", body, nil, http.StatusOK, http.StatusCreated)
}

func (c *DansalClient) CreateInvite(ctx context.Context, inviteType string, orgID *int, token string) (InviteLink, error) {
	payload := map[string]any{"type": inviteType}
	if orgID != nil {
		payload["org_id"] = *orgID
	}
	body, _ := json.Marshal(payload)
	var link InviteLink
	return link, c.do(ctx, http.MethodPost, "/api/v1/invites", token, body, &link, http.StatusCreated)
}

// CreatePublisherInvite creates an invite link with role=publisher for the given org.
func (c *DansalClient) CreatePublisherInvite(ctx context.Context, orgID int, token string) (InviteLink, error) {
	body, _ := json.Marshal(map[string]any{"type": "link", "role": "publisher", "org_id": orgID})
	var link InviteLink
	return link, c.do(ctx, http.MethodPost, "/api/v1/invites", token, body, &link, http.StatusCreated)
}

func (c *DansalClient) RevokeInvite(ctx context.Context, inviteToken, authToken string) error {
	return c.do(ctx, http.MethodDelete, "/api/v1/invites/"+inviteToken, authToken, nil, nil, http.StatusNoContent)
}

// UseInvitePassword calls POST /api/v1/invites/{token} to create an account via password track.
func (c *DansalClient) UseInvitePassword(ctx context.Context, token, email, displayName, password string) error {
	payload := map[string]string{
		"email":        email,
		"display_name": displayName,
		"password":     password,
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/v1/invites/"+token, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return apiErr(resp)
	}
	return nil
}

func (c *DansalClient) VerifyContactRequest(ctx context.Context, token string) error {
	return c.do(ctx, http.MethodPost, "/api/v1/contact-requests/verify", "", tokenBody(token), nil)
}

func (c *DansalClient) SendTelegramMessageToUser(ctx context.Context, userID int, message, token string) error {
	body, _ := json.Marshal(map[string]string{"message": message})
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/users/%d/telegram/message", userID), token, body, nil, http.StatusNoContent)
}

// MatrixLogin exchanges username+password for a token and stores it server-side.
// Returns a human-readable error string on failure, empty string on success.
func (c *DansalClient) MatrixLogin(ctx context.Context, token, homeserver, username, password string) error {
	body, _ := json.Marshal(map[string]string{
		"homeserver": homeserver,
		"username":   username,
		"password":   password,
	})
	return c.do(ctx, http.MethodPost, "/api/v1/admin/matrix-login", token, body, nil)
}

// DansalInfo mirrors the ServiceInfo struct from the dansal API.
type DansalInfo struct {
	Service                  string         `json:"service"`
	Version                  string         `json:"version"`
	BuildTime                string         `json:"build_time"`
	TotalEvents              int            `json:"total_events"`
	PublishedEvents          int            `json:"published_events"`
	UpcomingEvents           int            `json:"upcoming_events"`
	TotalUsers               int            `json:"total_users"`
	ActiveUsersMonth         int            `json:"active_users_month"`    // #2017
	ActiveUsersHalfyear      int            `json:"active_users_halfyear"` // #2017
	BoardEntries             int            `json:"board_entries"`
	TotalOrganizations       int            `json:"total_organizations"`
	TotalLocations           int            `json:"total_locations"`
	DBSizeBytes              int64          `json:"db_size_bytes"`
	ImagesSizeBytes          int64          `json:"images_size_bytes"`
	SelfRegistrationEnabled  bool           `json:"self_registration_enabled"`
	TelegramChannelAvailable bool           `json:"telegram_channel_available"`
	MatrixAvailable          bool           `json:"matrix_available"` // #2335
	PasswordPolicy           PasswordPolicy `json:"password_policy"`
	Timezone                 string         `json:"timezone"` // instance IANA zone (#1911)
}

func (c *DansalClient) GetServiceInfo(ctx context.Context) (DansalInfo, error) {
	return cached(&c.mu, &c.infoCache, 10*time.Minute, func() (DansalInfo, error) {
		var info DansalInfo
		err := c.get(ctx, "/api/v1/info", &info)
		if err == nil {
			setPasswordPolicy(info.PasswordPolicy)
		}
		return info, err
	})
}

// instanceLocs caches time.LoadLocation by zone name; the zone rarely changes.
var instanceLocs sync.Map // string → *time.Location

// InstanceLocation is the instance's configured time zone (server.timezone
// on the API, via the 10-minute-cached /api/v1/info), so calendar-day
// buckets ("today", "this weekend", "in 3 days") match the zone the API
// formats event times in (#1911). When the API doesn't report a zone (older
// API, unreachable) or it can't be loaded, it falls back to the process
// zone — the behaviour before #1911 — rather than UTC.
func (c *DansalClient) InstanceLocation(ctx context.Context) *time.Location {
	info, err := c.GetServiceInfo(ctx)
	if err != nil || info.Timezone == "" {
		return time.Local
	}
	if loc, ok := instanceLocs.Load(info.Timezone); ok {
		return loc.(*time.Location)
	}
	loc, err := time.LoadLocation(info.Timezone)
	if err != nil {
		logging.Warnf("instance timezone %q from /api/v1/info: %v; using the process zone", info.Timezone, err)
		return time.Local
	}
	instanceLocs.Store(info.Timezone, loc)
	return loc
}

// InstanceNow is time.Now in the instance's time zone (#1911).
func (c *DansalClient) InstanceNow(ctx context.Context) time.Time {
	return time.Now().In(c.InstanceLocation(ctx))
}

// PasswordPolicy is the instance's password rules (#1739), as /api/v1/info
// reports them. The forms show these rules before submission.
type PasswordPolicy struct {
	MinLength      int  `json:"min_length"`
	MaxLength      int  `json:"max_length"`
	RequireClasses int  `json:"require_classes"`
	CheckBreached  bool `json:"check_breached"`
}

// passwordPolicyState holds the last policy the API reported. Until the first
// info fetch it holds the API defaults, so the forms never show an empty rule.
var passwordPolicyState atomic.Pointer[PasswordPolicy]

func init() {
	p := PasswordPolicy{MinLength: 8, MaxLength: 128, CheckBreached: true}
	passwordPolicyState.Store(&p)
}

func setPasswordPolicy(p PasswordPolicy) { passwordPolicyState.Store(&p) }

func currentPasswordPolicy() PasswordPolicy { return *passwordPolicyState.Load() }

type PendingRegistration struct {
	ID                  int    `json:"id"`
	Email               string `json:"email"`
	Description         string `json:"description,omitempty"`
	RegType             string `json:"reg_type"`
	OrgID               *int   `json:"org_id,omitempty"`
	OrgName             string `json:"org_name,omitempty"`
	OrgDescription      string `json:"org_description,omitempty"`
	OrgWebsite          string `json:"org_website,omitempty"`
	OrgContactEmail     string `json:"org_contact_email,omitempty"`
	VerificationChannel string `json:"verification_channel"`
	Telegram            string `json:"telegram,omitempty"`
	TelegramChatID      string `json:"telegram_chat_id,omitempty"`
	Verified            bool   `json:"verified"`
	HasAuthMethod       bool   `json:"has_auth_method"`
	CreatedAt           string `json:"created_at"`
	ExpiresAt           string `json:"expires_at"`
}

type RegisterReq struct {
	Email           string `json:"email"`
	Description     string `json:"description,omitempty"`
	RegType         string `json:"reg_type"`
	OrgID           *int   `json:"org_id,omitempty"`
	OrgName         string `json:"org_name,omitempty"`
	OrgActorName    string `json:"org_actor_name,omitempty"`
	OrgDescription  string `json:"org_description,omitempty"`
	OrgWebsite      string `json:"org_website,omitempty"`
	OrgContactEmail string `json:"org_contact_email,omitempty"`
	Channel         string `json:"channel"`
	Telegram        string `json:"telegram,omitempty"`
	Phone2          string `json:"phone2,omitempty"`
	// Lang is the language the form was shown in; the API sends the
	// registration emails in it (#1809).
	Lang string `json:"lang,omitempty"`
}

func (c *DansalClient) GetDansalInfo(ctx context.Context) (DansalInfo, error) {
	var info DansalInfo
	err := c.get(ctx, "/api/v1/info", &info)
	return info, err
}

type APIKey struct {
	ID        int    `json:"id"`
	UserID    int    `json:"user_id"`
	Name      string `json:"name"`
	Key       string `json:"key,omitempty"`
	ExpiresAt string `json:"expires_at,omitempty"`
	CreatedAt string `json:"created_at"`
}

func (c *DansalClient) ListPasskeys(ctx context.Context, token string) ([]PasskeyInfo, error) {
	var items []PasskeyInfo
	return items, c.do(ctx, http.MethodGet, "/api/v1/me/webauthn/credentials", token, nil, &items)
}

func (c *DansalClient) ListAPIKeys(ctx context.Context, token string) ([]APIKey, error) {
	var keys []APIKey
	return keys, c.do(ctx, http.MethodGet, "/api/v1/apikeys", token, nil, &keys)
}

func (c *DansalClient) CreateAPIKey(ctx context.Context, token, name, expiresAt string) (*APIKey, error) {
	payload := map[string]any{"name": name}
	if expiresAt != "" {
		payload["expires_at"] = expiresAt
	}
	body, _ := json.Marshal(payload)
	var key APIKey
	return &key, c.do(ctx, http.MethodPost, "/api/v1/apikeys", token, body, &key, http.StatusCreated)
}

func (c *DansalClient) DeleteAPIKey(ctx context.Context, token string, id int) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/apikeys/%d", id), token, nil, nil, http.StatusNoContent)
}

type PublisherCreated struct {
	UserID int    `json:"user_id"`
	Name   string `json:"name"`
	KeyID  int    `json:"key_id"`
	APIKey string `json:"api_key"`
	OrgID  *int   `json:"org_id,omitempty"`
}

func (c *DansalClient) CreatePublisher(ctx context.Context, name string, orgID *int, token string) (*PublisherCreated, error) {
	payload := map[string]any{}
	if name != "" {
		payload["name"] = name
	}
	if orgID != nil {
		payload["org_id"] = *orgID
	}
	body, _ := json.Marshal(payload)
	var pub PublisherCreated
	return &pub, c.do(ctx, http.MethodPost, "/api/v1/publishers", token, body, &pub, http.StatusCreated)
}

func (c *DansalClient) RegeneratePublisherKey(ctx context.Context, publisherID int, token string) (string, int, error) {
	var r struct {
		KeyID  int    `json:"key_id"`
		APIKey string `json:"api_key"`
	}
	if err := c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/publishers/%d/regenerate-key", publisherID), token, nil, &r); err != nil {
		return "", 0, err
	}
	return r.APIKey, r.KeyID, nil
}

// CreatePublisherReconnectInvite (#1190) mints a one-time invite link for an
// existing publisher that, when redeemed, rotates that publisher's API key
// instead of creating a new account — same redemption endpoint/response
// shape as CreatePublisherInvite, so wp-dansal needs no client-side changes
// to consume it.
func (c *DansalClient) CreatePublisherReconnectInvite(ctx context.Context, publisherID int, token string) (InviteLink, error) {
	var link InviteLink
	err := c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/publishers/%d/reconnect-invite", publisherID), token, nil, &link, http.StatusCreated)
	return link, err
}

func (c *DansalClient) DeletePublisher(ctx context.Context, publisherID int, token string) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/publishers/%d", publisherID), token, nil, nil, http.StatusNoContent)
}

// ChangePassword sets the caller's password. The change is authorised by
// oldPassword, or totpCode, or (neither given) a recent non-password login of
// the session (#1888). lang is the language of the notification e-mail.
func (c *DansalClient) ChangePassword(ctx context.Context, oldPassword, newPassword, totpCode, lang, token string) error {
	body, _ := json.Marshal(map[string]string{"old_password": oldPassword, "new_password": newPassword, "totp_code": totpCode, "lang": lang})
	return c.do(ctx, http.MethodPost, "/api/v1/me/password", token, body, nil, http.StatusNoContent)
}

// RemovePassword deletes the caller's password (#2339, explicit remove flag);
// the API refuses it unless a passkey or SSO identity remains.
func (c *DansalClient) RemovePassword(ctx context.Context, oldPassword, totpCode, lang, token string) error {
	body, _ := json.Marshal(map[string]any{"old_password": oldPassword, "totp_code": totpCode, "lang": lang, "remove": true})
	return c.do(ctx, http.MethodPost, "/api/v1/me/password", token, body, nil, http.StatusNoContent)
}

// RevokeOtherSessions signs out every session of the caller but the current
// one (#2339) and returns how many ended.
func (c *DansalClient) RevokeOtherSessions(ctx context.Context, token string) (int, error) {
	var out struct {
		Revoked int `json:"revoked"`
	}
	err := c.do(ctx, http.MethodPost, "/api/v1/sessions/revoke-others", token, nil, &out)
	return out.Revoked, err
}

// PreviewEvent mirrors the EventCreateRequest JSON returned by POST /api/v1/events/preview.
type PreviewEvent struct {
	Title          string     `json:"title"`
	Description    string     `json:"description,omitempty"`
	StartTime      string     `json:"start_time"`
	EndTime        string     `json:"end_time,omitempty"`
	HasBall        bool       `json:"has_ball"`
	HasWorkshop    bool       `json:"has_workshop"`
	HasFestival    bool       `json:"has_festival"`
	IsCancelled    bool       `json:"is_cancelled"`
	Tags           []string   `json:"tags,omitempty"`
	URL            string     `json:"url,omitempty"`
	Location       PreviewLoc `json:"location"`
	OrganizationID *int       `json:"organization_id,omitempty"`
	Pricing        *Pricing   `json:"pricing,omitempty"`
	Status         string     `json:"duplicate_status,omitempty"`
	// DuplicateHintID (#1424): for a "new" row, the existing event it would be
	// flagged against as a possible duplicate (same venue & time, or tier 5).
	DuplicateHintID int `json:"duplicate_hint_id,omitempty"`
	// TimezoneFallback (#1392) marks a previewed event whose start time was
	// anchored from the feed's VTIMEZONE or the instance zone because its TZID
	// was not resolvable, so the admin can see which rows were guessed.
	TimezoneFallback bool `json:"timezone_fallback,omitempty"`
}

type PreviewLoc struct {
	Location  string   `json:"location"`
	Town      string   `json:"town,omitempty"`
	Country   string   `json:"country,omitempty"`
	Address   string   `json:"address,omitempty"`
	Zipcode   string   `json:"zipcode,omitempty"`
	Latitude  *float64 `json:"latitude,omitempty"`
	Longitude *float64 `json:"longitude,omitempty"`
	OsmID     *int64   `json:"osm_id,omitempty"`
	OsmType   string   `json:"osm_type,omitempty"`
}

func (c *DansalClient) PreviewEvents(ctx context.Context, body io.Reader, contentType, token string) ([]PreviewEvent, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/v1/events/preview", body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Authorization", "Bearer "+token)
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, apiErr(resp)
	}
	var events []PreviewEvent
	if err := json.NewDecoder(resp.Body).Decode(&events); err != nil {
		return nil, err
	}
	return events, nil
}

func (c *DansalClient) CreateEventBatch(ctx context.Context, events []json.RawMessage, token string) ([]Event, error) {
	body, _ := json.Marshal(events)
	var result []Event
	if err := c.do(ctx, http.MethodPost, "/api/v1/events", token, body, &result, http.StatusCreated, http.StatusOK); err != nil {
		return nil, err
	}
	c.invalidateEvents()
	return result, nil
}

// SuggestEventReq is the JSON body for POST /api/v1/events/suggest.
// SuggestDateReq is one date of a suggestion with several (#2383).
type SuggestDateReq struct {
	StartTime string `json:"start_time"`
	EndTime   string `json:"end_time,omitempty"`
}

type SuggestEventReq struct {
	Title              string              `json:"title"`
	Description        string              `json:"description"`
	StartTime          string              `json:"start_time"`
	EndTime            string              `json:"end_time,omitempty"`
	HasBall            bool                `json:"has_ball"`
	HasWorkshop        bool                `json:"has_workshop"`
	HasFestival        bool                `json:"has_festival"`
	WorkshopDifficulty string              `json:"workshop_difficulty,omitempty"`
	Tags               []string            `json:"tags,omitempty"`
	DanceIDs           []int               `json:"dance_ids,omitempty"`
	URL                string              `json:"url,omitempty"`
	Food               string              `json:"food,omitempty"`
	Drink              string              `json:"drink,omitempty"`
	Location           PreviewLoc          `json:"location"`
	Email              string              `json:"email"`
	SuggesterName      string              `json:"suggester_name,omitempty"`
	Phone2             string              `json:"phone2"` // honeypot
	Pricing            *Pricing            `json:"pricing,omitempty"`
	ContactName        string              `json:"contact_name,omitempty"`
	ContactEmail       string              `json:"contact_email,omitempty"`
	Musicians          []string            `json:"musicians,omitempty"`
	NoLiveMusic        bool                `json:"no_live_music,omitempty"`
	Instructors        []string            `json:"instructors,omitempty"`
	Timetable          []TimetableEntryReq `json:"timetable,omitempty"`
	// CloneOf (#2381): the expired manage token of the event this
	// suggestion repeats on a new date.
	CloneOf string `json:"clone_of,omitempty"`
	// Dates (#2383): every date of a send with several, the first included;
	// the API then ignores StartTime/EndTime.
	Dates []SuggestDateReq `json:"dates,omitempty"`
}

// SuggestEventPreview calls POST /api/v1/events/suggest-preview with a multipart body.
func (c *DansalClient) SuggestEventPreview(ctx context.Context, body io.Reader, contentType string) ([]PreviewEvent, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/v1/events/suggest-preview", body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, apiErr(resp)
	}
	var events []PreviewEvent
	if err := json.NewDecoder(resp.Body).Decode(&events); err != nil {
		return nil, err
	}
	return events, nil
}

// SuggestVenueDatesError (#2383): a send of several dates was over the
// venue's limit; VenueRemaining is how many dates it may still have. It
// wraps the *apiHTTPError, so errors.As finds that too.
type SuggestVenueDatesError struct {
	Err            error
	VenueRemaining int
}

func (e *SuggestVenueDatesError) Error() string { return e.Err.Error() }
func (e *SuggestVenueDatesError) Unwrap() error { return e.Err }

// suggestRefusal is apiErr, plus the venue's remaining dates of a refused
// send of several dates (#2383).
func suggestRefusal(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	resp.Body = io.NopCloser(bytes.NewReader(body))
	err := apiErr(resp)
	var extra struct {
		VenueRemaining *int `json:"venue_remaining"`
	}
	if resp.StatusCode == http.StatusTooManyRequests && json.Unmarshal(body, &extra) == nil && extra.VenueRemaining != nil {
		return &SuggestVenueDatesError{Err: err, VenueRemaining: *extra.VenueRemaining}
	}
	return err
}

// SuggestEventResult is SuggestEvent's decoded response. Remaining/Limit
// are nil when the API omitted them (#1468: the per-address cap doesn't
// apply — no email, or SMTP not configured). Since #2382 they count
// venues; VenueRemaining/VenueLimit are the further open suggestions at
// this suggestion's venue (for the done page's clone button, #2381).
type SuggestEventResult struct {
	Token string
	// Tokens (#2383): every date's manage token (authenticated callers, a
	// send of several dates); Count the events stored.
	Tokens         []string
	Count          int
	Remaining      *int
	Limit          *int
	VenueRemaining *int
	VenueLimit     *int
}

// SuggestEvent submits a suggestion. sessionToken is the logged-in submitter's
// API token ("" for anonymous): the API returns the manage token only to an
// authenticated caller (#2379).
func (c *DansalClient) SuggestEvent(ctx context.Context, req SuggestEventReq, baseURL, bsToken, sessionToken string) (SuggestEventResult, error) {
	body, _ := json.Marshal(req)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/v1/events/suggest", bytes.NewReader(body))
	if err != nil {
		return SuggestEventResult{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if baseURL != "" {
		httpReq.Header.Set("X-Base-URL", baseURL)
	}
	if bsToken != "" {
		httpReq.Header.Set("X-Board-Session", bsToken)
	}
	if sessionToken != "" {
		httpReq.Header.Set("Authorization", "Bearer "+sessionToken)
	}
	c.setInternalHeader(httpReq)
	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return SuggestEventResult{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		return SuggestEventResult{}, suggestRefusal(resp)
	}
	// The API returns the standing manage token for this suggestion (#1050) so
	// an authenticated submitter can attach an event image right away, and
	// (#1468) how many more suggestions this address has left. Older API
	// versions send an empty body; a decode error is fine then.
	var out struct {
		Token          string   `json:"token"`
		Tokens         []string `json:"tokens,omitempty"`
		Count          int      `json:"count"`
		Remaining      *int     `json:"remaining,omitempty"`
		Limit          *int     `json:"limit,omitempty"`
		VenueRemaining *int     `json:"venue_remaining,omitempty"`
		VenueLimit     *int     `json:"venue_limit,omitempty"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err == nil {
		return SuggestEventResult{Token: out.Token, Tokens: out.Tokens, Count: out.Count, Remaining: out.Remaining, Limit: out.Limit,
			VenueRemaining: out.VenueRemaining, VenueLimit: out.VenueLimit}, nil
	}
	return SuggestEventResult{}, nil
}

// FetchSuggestionLocationMapping mirrors cmd/dansal's identically-named type —
// the anonymous submitter's own mapping of one unique feed location name to
// either an existing DB location or manually filled-in details for a new one
// (#1333 phase 1).
type FetchSuggestionLocationMapping struct {
	FeedName          string                      `json:"feed_name"`
	MatchedLocationID *int                        `json:"matched_location_id,omitempty"`
	NewLocation       *FetchSuggestionNewLocation `json:"new_location,omitempty"`
}

// FetchSuggestionNewLocation is the subset of EventLocationRequest's fields
// the public suggest-a-feed form collects for a feed location with no
// existing DB match.
type FetchSuggestionNewLocation struct {
	Location string `json:"location"`
	Address  string `json:"address,omitempty"`
	Zipcode  string `json:"zipcode,omitempty"`
	Town     string `json:"town,omitempty"`
	Country  string `json:"country,omitempty"`
}

// FetchSuggestionReq is the body of DansalClient.SubmitFetchSuggestion,
// mirroring cmd/dansal's FetchSuggestRequest.
type FetchSuggestionReq struct {
	Email            string                           `json:"email"`
	Phone2           string                           `json:"phone2"`
	FeedURL          string                           `json:"feed_url"`
	FeedType         string                           `json:"feed_type,omitempty"`
	OrgID            *int                             `json:"org_id,omitempty"`
	OrgName          string                           `json:"org_name,omitempty"`
	OrgActorName     string                           `json:"org_actor_name,omitempty"`
	OrgDescription   string                           `json:"org_description,omitempty"`
	OrgWebsite       string                           `json:"org_website,omitempty"`
	OrgContactEmail  string                           `json:"org_contact_email,omitempty"`
	LocationMappings []FetchSuggestionLocationMapping `json:"location_mappings,omitempty"`
}

// SuggestFetchPreview calls POST /api/v1/feeds/suggest-preview with a
// multipart body — the anonymous, no-org-required dry-run parse backing the
// public "suggest a feed" form's preview step (#1333 phase 1). Mirrors
// SuggestEventPreview's shape exactly since both endpoints return the same
// []EventCreateRequest JSON shape.
func (c *DansalClient) SuggestFetchPreview(ctx context.Context, body io.Reader, contentType string) ([]PreviewEvent, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/v1/feeds/suggest-preview", body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, apiErr(resp)
	}
	var events []PreviewEvent
	if err := json.NewDecoder(resp.Body).Decode(&events); err != nil {
		return nil, err
	}
	return events, nil
}

// SubmitFetchSuggestion calls POST /api/v1/feeds/suggest. baseURL is
// forwarded as X-Base-URL (#1336) so the confirmation email's "create an
// account" link points at dansal_web's own public URL, not the API's.
func (c *DansalClient) SubmitFetchSuggestion(ctx context.Context, req FetchSuggestionReq, baseURL string) error {
	body, _ := json.Marshal(req)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/v1/feeds/suggest", bytes.NewReader(body))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if baseURL != "" {
		httpReq.Header.Set("X-Base-URL", baseURL)
	}
	c.setInternalHeader(httpReq) // so the API trusts X-Base-URL (#1972)
	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		return apiErr(resp)
	}
	return nil
}

// VerifySuggestion calls POST /api/v1/events/suggest/verify (#1968).
func (c *DansalClient) VerifySuggestion(ctx context.Context, token string) error {
	return c.do(ctx, http.MethodPost, "/api/v1/events/suggest/verify", "", tokenBody(token), nil)
}

// GetSuggestManageEvent fetches a suggestion's current data via its standing
// manage token (#928), for pre-filling the wizard on the manage page.
// SuggestClone is the public part of an event whose manage link expired
// (#2381): what the clone wizard starts from. Mirrors cmd/dansal.
type SuggestClone struct {
	Title       string   `json:"title"`
	Description string   `json:"description"`
	URL         string   `json:"url"`
	Tags        []string `json:"tags"`
	DanceIDs    []int    `json:"dance_ids"`
	Location    *struct {
		Location  string   `json:"location"`
		Address   string   `json:"address"`
		Zipcode   string   `json:"zipcode"`
		Town      string   `json:"town"`
		Country   string   `json:"country"`
		Latitude  *float64 `json:"latitude"`
		Longitude *float64 `json:"longitude"`
	} `json:"location"`
	Musicians   []string `json:"musicians"`
	Instructors []string `json:"instructors"`
}

// SuggestExpiredError is GetSuggestManageEvent's error for an expired link
// of a published event (API 410, #2381); errors.Is(err, errExpired) holds.
type SuggestExpiredError struct {
	Clone         SuggestClone `json:"clone"`
	EmailOptional bool         `json:"email_optional"`
}

func (e *SuggestExpiredError) Error() string        { return "suggestion link expired" }
func (e *SuggestExpiredError) Is(target error) bool { return target == errExpired }

func (c *DansalClient) GetSuggestManageEvent(ctx context.Context, token string) (Event, error) {
	var ev Event
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/api/v1/events/suggest/manage/"+token, nil)
	if err != nil {
		return ev, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return ev, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusGone {
		var exp SuggestExpiredError
		if json.NewDecoder(resp.Body).Decode(&exp) != nil {
			return ev, errExpired
		}
		return ev, &exp
	}
	if resp.StatusCode != http.StatusOK {
		return ev, apiErr(resp)
	}
	return ev, json.NewDecoder(resp.Body).Decode(&ev)
}

// PatchSuggestManageEvent submits an edit to a suggestion via its manage
// token (#928). Before publish it's applied directly; after publish only a
// safe subset auto-applies and the rest goes to pending_edit_json for review.
// Returns needsReview=true when changes were queued for admin review.
func (c *DansalClient) PatchSuggestManageEvent(ctx context.Context, token string, req SuggestEventReq) (needsReview bool, err error) {
	body, _ := json.Marshal(req)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPatch, c.BaseURL+"/api/v1/events/suggest/manage/"+token, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, apiErr(resp)
	}
	var result struct {
		NeedsReview bool `json:"needs_review"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return false, err
	}
	return result.NeedsReview, nil
}

// ApprovePendingEdit / RejectPendingEdit act on an event's pending_edit_json
// (#928), using the same authorization patchEvent already enforces.
func (c *DansalClient) ApprovePendingEdit(ctx context.Context, id int, token string) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/events/%d/pending-edit/approve", id), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) RejectPendingEdit(ctx context.Context, id int, token, reason string) error {
	body, _ := json.Marshal(map[string]string{"reason": reason})
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/events/%d/pending-edit/reject", id), token, body, nil, http.StatusNoContent)
}

// DeclineEvent declines an unpublished suggested event (#1463): the API deletes
// it and emails the suggester the admin's reason (DSA Art. 17 statement of
// reasons, #1442).
func (c *DansalClient) DeclineEvent(ctx context.Context, id int, token, reason string) error {
	body, _ := json.Marshal(map[string]string{"reason": reason})
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/events/%d/decline", id), token, body, nil, http.StatusNoContent)
}

// Register calls POST /api/v1/register.
// baseURL is the public frontend URL (e.g. https://example.com), passed as X-Base-URL so the
// API can build a correct email verification link pointing to the frontend.
// Returns the raw JSON response (may contain telegram_token).
func (c *DansalClient) Register(ctx context.Context, req RegisterReq, baseURL, bsToken string) (map[string]string, error) {
	body, _ := json.Marshal(req)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/v1/register", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if baseURL != "" {
		httpReq.Header.Set("X-Base-URL", baseURL)
	}
	if bsToken != "" {
		httpReq.Header.Set("X-Board-Session", bsToken)
	}
	c.setInternalHeader(httpReq)
	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		return nil, apiErr(resp)
	}
	var result map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	return result, nil
}

// VerifyRegistrationEmail calls GET /api/v1/register/verify/email/{token}.
// Returns the pending registration id so the caller can set the pending_reg
// cookie and route the user straight into onboarding (#1223), even when the
// link is opened on a different device/browser than the one that submitted
// the form.
func (c *DansalClient) VerifyRegistrationEmail(ctx context.Context, token string) (int, error) {
	var out struct {
		PendingID string `json:"pending_id"`
	}
	if err := c.do(ctx, http.MethodPost, "/api/v1/register/verify/email", "", tokenBody(token), &out); err != nil {
		return 0, err
	}
	id, _ := strconv.Atoi(out.PendingID)
	return id, nil
}

// RegisterSetPassword calls POST /api/v1/register/password. Password-track
// counterpart to the passkey ceremony (#1223): binds a password to a
// verified pending registration, creating its disabled placeholder user.
func (c *DansalClient) RegisterSetPassword(ctx context.Context, pendingID int, verificationToken, displayName, password string) error {
	body, _ := json.Marshal(map[string]any{
		"pending_id":         pendingID,
		"verification_token": verificationToken,
		"display_name":       displayName,
		"password":           password,
	})
	return c.do(ctx, http.MethodPost, "/api/v1/register/password", "", body, nil, http.StatusCreated)
}

// PendingFetchSuggestion mirrors cmd/dansal's identically-named type — one
// pending_fetch_suggestions row awaiting admin/org-member review (#1333
// phase 2).
type PendingFetchSuggestion struct {
	ID         int    `json:"id"`
	Email      string `json:"email"`
	FeedURL    string `json:"feed_url"`
	FeedType   string `json:"feed_type"`
	EventCount int    `json:"event_count"`
	OrgID      *int   `json:"org_id,omitempty"`
	OrgName    string `json:"org_name"`
	IsNewOrg   bool   `json:"is_new_org"`
	Status     string `json:"status"`
	CreatedAt  string `json:"created_at"`
}

// ListFetchSuggestions calls GET /api/v1/feeds/suggestions.
func (c *DansalClient) ListFetchSuggestions(ctx context.Context, token string) ([]PendingFetchSuggestion, error) {
	var suggestions []PendingFetchSuggestion
	return suggestions, c.do(ctx, http.MethodGet, "/api/v1/feeds/suggestions", token, nil, &suggestions)
}

// ApproveFetchSuggestion calls POST /api/v1/feeds/suggestions/{id}/approve.
// robotsAck is sent only when the reviewer has accepted a robots.txt
// restriction on the feed (#1545); the API refuses approval without it.
func (c *DansalClient) ApproveFetchSuggestion(ctx context.Context, token string, id int, robotsAck bool, robotsReason string) error {
	path := fmt.Sprintf("/api/v1/feeds/suggestions/%d/approve", id)
	var body []byte
	if robotsAck {
		body, _ = json.Marshal(map[string]any{"robots_ack": true, "robots_ack_reason": robotsReason})
	}
	return c.do(ctx, http.MethodPost, path, token, body, nil)
}

// AckRobotsFetchSource calls POST /api/v1/feeds/{id}/robots-ack: the caller
// accepts that robots.txt restricts this feed, so it is fetched manually only (#1545).
func (c *DansalClient) AckRobotsFetchSource(ctx context.Context, id int, reason, token string) error {
	body, _ := json.Marshal(map[string]any{"robots_ack_reason": reason})
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/feeds/%d/robots-ack", id), token, body, nil)
}

// robotsNotAcknowledgedMessage reports whether err is the API's "robots.txt
// restricts this feed; confirm to continue" refusal, and returns its message
// (which names the matched rule) for the UI.
func robotsNotAcknowledgedMessage(err error) (string, bool) {
	var ae *apiHTTPError
	if errors.As(err, &ae) && ae.ErrorCode == "robots_not_acknowledged" {
		return ae.Message, true
	}
	return "", false
}

// RejectFetchSuggestion calls POST /api/v1/feeds/suggestions/{id}/reject.
func (c *DansalClient) RejectFetchSuggestion(ctx context.Context, token string, id int) error {
	path := fmt.Sprintf("/api/v1/feeds/suggestions/%d/reject", id)
	return c.do(ctx, http.MethodPost, path, token, nil, nil)
}

// ListPendingRegistrations calls GET /api/v1/pending-registrations.
func (c *DansalClient) ListPendingRegistrations(ctx context.Context, token string) ([]PendingRegistration, error) {
	var regs []PendingRegistration
	return regs, c.do(ctx, http.MethodGet, "/api/v1/pending-registrations", token, nil, &regs)
}

// PendingInvite represents an unused invite link with preset_email (awaiting account setup).
type PendingInvite struct {
	ID          int    `json:"id"`
	Token       string `json:"token"`
	Role        string `json:"role"`
	OrgID       *int   `json:"org_id,omitempty"`
	ExpiresAt   string `json:"expires_at"`
	CreatedAt   string `json:"created_at"`
	PresetEmail string `json:"preset_email"`
}

// ListPendingInvites calls GET /api/v1/pending-invites.
func (c *DansalClient) ListPendingInvites(ctx context.Context, token string) ([]PendingInvite, error) {
	var invites []PendingInvite
	return invites, c.do(ctx, http.MethodGet, "/api/v1/pending-invites", token, nil, &invites)
}

// ResendInvite generates a fresh invite for an existing pending-invite (unused invite with preset_email).
func (c *DansalClient) ResendInvite(ctx context.Context, token string, inviteID int, baseURL string) error {
	path := fmt.Sprintf("/api/v1/pending-invites/%d/resend", inviteID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if baseURL != "" {
		req.Header.Set("X-Base-URL", baseURL)
	}
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return apiErr(resp)
	}
	return nil
}

// ApproveRegistration calls POST /api/v1/pending-registrations/{id}/approve.
func (c *DansalClient) ApproveRegistration(ctx context.Context, token string, id int, role string) error {
	body, _ := json.Marshal(map[string]string{"role": role})
	path := fmt.Sprintf("/api/v1/pending-registrations/%d/approve", id)
	return c.do(ctx, http.MethodPost, path, token, body, nil, http.StatusCreated)
}

// RejectRegistration calls DELETE /api/v1/pending-registrations/{id}.
// reason is required by the API when the registration is verified.
func (c *DansalClient) RejectRegistration(ctx context.Context, token string, id int, reason string) error {
	body, _ := json.Marshal(map[string]string{"reason": reason})
	path := fmt.Sprintf("/api/v1/pending-registrations/%d", id)
	return c.do(ctx, http.MethodDelete, path, token, body, nil, http.StatusNoContent)
}

// GetPendingRegCount returns the scoped count of verified, unactioned pending registrations.
func (c *DansalClient) GetPendingRegCount(ctx context.Context, token string) (int, error) {
	var r struct {
		Count int `json:"count"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/v1/pending-registrations/count", token, nil, &r); err != nil {
		return 0, err
	}
	return r.Count, nil
}

// DashboardAttention holds scoped counts of items needing review.
type DashboardAttention struct {
	PendingRegistrations    int `json:"pending_registrations"`
	PendingEventSuggestions int `json:"pending_event_suggestions"`
	PossibleDuplicates      int `json:"possible_duplicates"`
	PendingEdits            int `json:"pending_edits"`
	NotVerifiedEventCount   int `json:"not_verified_event_count"`
	// Review inbox queues (#2369); the admin-only ones are 0 for others.
	Suggestions           int `json:"suggestions"`
	SuggestionsUnverified int `json:"suggestions_unverified"`
	NoLocation            int `json:"no_location"`
	ImportReview          int `json:"import_review"`
	RemoteImages          int `json:"remote_images"`
	FetchSuggestions      int `json:"fetch_suggestions"`
	BookingsWaiting       int `json:"bookings_waiting"`
}

// GetDashboardAttention returns the scoped counts of items needing review for the caller.
func (c *DansalClient) GetDashboardAttention(ctx context.Context, token string) (DashboardAttention, error) {
	var a DashboardAttention
	return a, c.do(ctx, http.MethodGet, "/api/v1/dashboard/attention", token, nil, &a)
}

type PendingRegStatus struct {
	ID            int    `json:"id"`
	Verified      bool   `json:"verified"`
	Approved      bool   `json:"approved"`
	Expired       bool   `json:"expired"`
	HasPasskey    bool   `json:"has_passkey"`
	HasAuthMethod bool   `json:"has_auth_method"`
	InviteURL     string `json:"invite_url,omitempty"`
}

func (c *DansalClient) GetRegistrationStatus(ctx context.Context, id int, token string) (*PendingRegStatus, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("%s/api/v1/register/status/%d", c.BaseURL, id), nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		q := req.URL.Query()
		q.Set("token", token)
		req.URL.RawQuery = q.Encode()
	}
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, apiErr(resp)
	}
	var s PendingRegStatus
	return &s, json.NewDecoder(resp.Body).Decode(&s)
}

func (c *DansalClient) ResendRegistration(ctx context.Context, token string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("%s/api/v1/register/resend/%s", c.BaseURL, token), nil)
	if err != nil {
		return err
	}
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return apiErr(resp)
	}
	return nil
}

func (c *DansalClient) CancelRegistration(ctx context.Context, token string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, fmt.Sprintf("%s/api/v1/register/%s", c.BaseURL, token), nil)
	if err != nil {
		return err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return apiErr(resp)
	}
	return nil
}

// ── Event Series ──────────────────────────────────────────────────────────────

type SeriesEvent struct {
	ID           int    `json:"id"`
	Title        string `json:"title"`
	Description  string `json:"description"`
	StartTime    string `json:"start_time"`
	EndTime      string `json:"end_time"`
	LocationID   *int   `json:"location_id,omitempty"`
	LocationName string `json:"location_name,omitempty"`
	IsCancelled  bool   `json:"is_cancelled"`
	IsPublished  bool   `json:"is_published"`
}

type EventSeries struct {
	ID                int             `json:"id"`
	Slug              string          `json:"slug"`
	Title             string          `json:"title"`
	Description       string          `json:"description"`
	ImageURL          string          `json:"image_url,omitempty"`
	ImageAIGenerated  bool            `json:"image_ai_generated,omitempty"`
	OrganizationID    *int            `json:"organization_id,omitempty"`
	MusicianID        *int            `json:"musician_id,omitempty"`
	InstructorID      *int            `json:"instructor_id,omitempty"`
	DefaultLocationID *int            `json:"default_location_id,omitempty"`
	DefaultStartTime  string          `json:"default_start_time"`
	DefaultEndTime    string          `json:"default_end_time"`
	InviteToken       string          `json:"invite_token,omitempty"`
	CreatedAt         string          `json:"created_at"`
	UpdatedAt         int64           `json:"updated_at"`
	EventCount        int             `json:"event_count,omitempty"`
	Events            []SeriesEvent   `json:"events,omitempty"`
	TemplateData      json.RawMessage `json:"template_data,omitempty"`
	// Cadence (#1185): human-readable recurrence description, e.g. "every
	// 2nd + 4th Thursday, except holidays". Disclosure-only.
	Cadence string `json:"cadence,omitempty"`
}

func (c *DansalClient) GetSeriesList(ctx context.Context, token string) ([]EventSeries, error) {
	var out []EventSeries
	return out, c.do(ctx, http.MethodGet, "/api/v1/series", token, nil, &out)
}

func (c *DansalClient) GetSeriesListForInstructor(ctx context.Context, instructorID int, token string) ([]EventSeries, error) {
	path := fmt.Sprintf("/api/v1/series?instructor_id=%d", instructorID)
	var out []EventSeries
	return out, c.do(ctx, http.MethodGet, path, token, nil, &out)
}

func (c *DansalClient) GetSeriesListForMusician(ctx context.Context, musicianID int, token string) ([]EventSeries, error) {
	path := fmt.Sprintf("/api/v1/series?musician_id=%d", musicianID)
	var out []EventSeries
	return out, c.do(ctx, http.MethodGet, path, token, nil, &out)
}

func (c *DansalClient) GetSeriesByID(ctx context.Context, id int, token string) (EventSeries, error) {
	var out EventSeries
	return out, c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/series/%d", id), token, nil, &out)
}

func (c *DansalClient) CreateSeries(ctx context.Context, body map[string]any, token string) (EventSeries, error) {
	b, _ := json.Marshal(body)
	var out EventSeries
	return out, c.do(ctx, http.MethodPost, "/api/v1/series", token, b, &out, http.StatusCreated)
}

func (c *DansalClient) UpdateSeries(ctx context.Context, id int, body map[string]any, token string) error {
	b, _ := json.Marshal(body)
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v1/series/%d", id), token, b, nil, http.StatusNoContent)
}

func (c *DansalClient) DeleteSeries(ctx context.Context, id int, token string) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/series/%d", id), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) AddSeriesDate(ctx context.Context, id int, body map[string]any, token string) error {
	b, _ := json.Marshal(body)
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/series/%d/add-date", id), token, b, nil, http.StatusCreated)
}

func (c *DansalClient) RegenerateSeriesToken(ctx context.Context, id int, token string) (string, error) {
	var result map[string]string
	if err := c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/series/%d/token/regenerate", id), token, nil, &result); err != nil {
		return "", err
	}
	return result["invite_token"], nil
}

func (c *DansalClient) RevokeSeriesToken(ctx context.Context, id int, token string) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/series/%d/token/revoke", id), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) UpdateSeriesDescriptions(ctx context.Context, seriesID int, updates []map[string]any, token string) error {
	b, _ := json.Marshal(map[string]any{"updates": updates})
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/series/%d/descriptions", seriesID), token, b, nil, http.StatusNoContent)
}

func (c *DansalClient) RemoveEventFromSeries(ctx context.Context, eventID int, token string) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/events/%d/remove-from-series", eventID), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) ApplySeriesToEvents(ctx context.Context, seriesID int, token string) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/series/%d/apply-to-events", seriesID), token, nil, nil, http.StatusNoContent)
}

// ApplySeriesToEventsMode applies the series to its events. conflict is "skip"
// (default) or "overwrite" (#1612).
func (c *DansalClient) ApplySeriesToEventsMode(ctx context.Context, seriesID int, conflict, token string) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/series/%d/apply-to-events?conflict=%s", seriesID, url.QueryEscape(conflict)), token, nil, nil, http.StatusNoContent)
}

// SeriesApplyConflicts lists the series events that a series musician would
// clash with (flagged "no live music"), without writing anything (#1612).
func (c *DansalClient) SeriesApplyConflicts(ctx context.Context, seriesID int, token string) ([]int, error) {
	var out struct {
		Conflicts []int `json:"conflicts"`
	}
	if err := c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/series/%d/apply-to-events?dry_run=true", seriesID), token, nil, &out); err != nil {
		return nil, err
	}
	return out.Conflicts, nil
}

func (c *DansalClient) AssignEventsToSeries(ctx context.Context, seriesID int, eventIDs []int, token string) error {
	b, _ := json.Marshal(map[string]any{"ids": eventIDs})
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/series/%d/assign-events", seriesID), token, b, nil, http.StatusNoContent)
}

func (c *DansalClient) GetSeriesByInviteToken(ctx context.Context, seriesToken string) (EventSeries, error) {
	var out EventSeries
	return out, c.get(ctx, "/api/v1/series-by-token/"+seriesToken, &out)
}

func (c *DansalClient) PatchSeriesEventDescription(ctx context.Context, seriesToken string, eventID int, description string) error {
	b, _ := json.Marshal(map[string]string{"description": description})
	path := fmt.Sprintf("/api/v1/series-by-token/%s/events/%d", seriesToken, eventID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, c.BaseURL+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return apiErr(resp)
	}
	return nil
}

type TOTPSetupInfo struct {
	Secret string `json:"secret"`
	URI    string `json:"uri"`
}

func (c *DansalClient) TOTPSetup(ctx context.Context, token string) (TOTPSetupInfo, error) {
	var info TOTPSetupInfo
	if err := c.do(ctx, http.MethodGet, "/api/v1/me/totp/setup", token, nil, &info); err != nil {
		return TOTPSetupInfo{}, err
	}
	return info, nil
}

func (c *DansalClient) TOTPConfirm(ctx context.Context, token, code string) error {
	body, _ := json.Marshal(map[string]string{"code": code})
	return c.do(ctx, http.MethodPost, "/api/v1/me/totp/confirm", token, body, nil)
}

func (c *DansalClient) TOTPDisable(ctx context.Context, token, code string) error {
	body, _ := json.Marshal(map[string]string{"code": code})
	return c.do(ctx, http.MethodDelete, "/api/v1/me/totp", token, body, nil)
}

// GetCities returns towns with geo-tagged venues (#965). includeInactive
// also returns towns with no upcoming published event (#1506) — used to
// resolve /city/{slug} for towns whose only events are in the past; the
// /cities directory and sitemap pass false to keep listing active towns only.
func (c *DansalClient) GetCities(ctx context.Context, includeInactive bool) ([]City, error) {
	path := "/api/v1/locations/cities"
	if includeInactive {
		path += "?include_inactive=true"
	}
	var cities []City
	return cities, c.get(ctx, path, &cities)
}

// Syndication proxy helpers (#971, #953) — used by admin event handlers.

// SyndicationConfig mirrors the API's SyndicationConfig for admin UI.
type SyndicationConfig struct {
	Eventbrite       *EventbriteCfg       `json:"eventbrite,omitempty"`
	SocialDanceToday *SocialDanceTodayCfg `json:"social_dance_today,omitempty"`
}

type EventbriteCfg struct {
	Enabled     bool   `json:"enabled"`
	Token       string `json:"token"`
	OrgID       string `json:"org_id"`
	AutoPublish bool   `json:"auto_publish"`
}

type SocialDanceTodayCfg struct {
	Enabled bool   `json:"enabled"`
	APIKey  string `json:"api_key"`
	OrgSlug string `json:"org_slug"`
}

// PlatformSyncStatus is one platform's sync state from events.external_sync.
type PlatformSyncStatus struct {
	Status     string `json:"status"`
	ExternalID string `json:"external_id,omitempty"`
	URL        string `json:"url,omitempty"`
	SyncedAt   string `json:"synced_at,omitempty"`
	Error      string `json:"error,omitempty"`
}

// ExternalSync mirrors the API's ExternalSync for the admin event UI.
type ExternalSync struct {
	Eventbrite       *PlatformSyncStatus `json:"eventbrite,omitempty"`
	SocialDanceToday *PlatformSyncStatus `json:"social_dance_today,omitempty"`
}

func (c *DansalClient) GetSyndicationConfig(ctx context.Context, orgID int, token string) (*SyndicationConfig, error) {
	var cfg SyndicationConfig
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/organizations/%d/syndication", orgID), token, nil, &cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *DansalClient) PutSyndicationConfig(ctx context.Context, orgID int, token string, cfg SyndicationConfig) error {
	body, _ := json.Marshal(cfg)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut,
		fmt.Sprintf("%s/api/v1/organizations/%d/syndication", c.BaseURL, orgID),
		bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return apiErr(resp)
	}
	return nil
}

// GetEventShareText returns the event's plain-text announcement in lang
// (#2002, GET /api/v1/events/{id}/share-text).
func (c *DansalClient) GetEventShareText(ctx context.Context, eventID int, lang, token string) (string, error) {
	var out struct {
		Text string `json:"text"`
	}
	path := fmt.Sprintf("/api/v1/events/%d/share-text?lang=%s", eventID, url.QueryEscape(lang))
	if err := c.do(ctx, http.MethodGet, path, token, nil, &out); err != nil {
		return "", err
	}
	return out.Text, nil
}

func (c *DansalClient) GetEventSyncStatus(ctx context.Context, eventID int, token string) (*ExternalSync, error) {
	var s ExternalSync
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/events/%d/syndication", eventID), token, nil, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

func (c *DansalClient) SyndicateTo(ctx context.Context, eventID int, platform, token string) error {
	body, _ := json.Marshal(map[string]string{"target": platform})
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/events/%d/syndication", eventID), token, body, nil)
}

// OrgTelegram is an organization's own Telegram group (#1945).
type OrgTelegram struct {
	ChatID    string `json:"chat_id"`
	Enabled   bool   `json:"enabled"`
	Lang      string `json:"lang"`
	Available bool   `json:"available"`
	BotName   string `json:"bot_name,omitempty"`
	Status    *struct {
		LastPostAt  *time.Time `json:"last_post_at,omitempty"`
		LastError   string     `json:"last_error,omitempty"`
		LastErrorAt *time.Time `json:"last_error_at,omitempty"`
	} `json:"status,omitempty"`
}

func (c *DansalClient) GetOrgTelegram(ctx context.Context, orgID int, token string) (*OrgTelegram, error) {
	var t OrgTelegram
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/organizations/%d/telegram", orgID), token, nil, &t); err != nil {
		return nil, err
	}
	return &t, nil
}

// PutOrgTelegram saves the settings; the API checks with Telegram that the
// bot can post in the chat first, hence the longer timeout.
func (c *DansalClient) PutOrgTelegram(ctx context.Context, orgID int, token string, t OrgTelegram) (*OrgTelegram, error) {
	body, _ := json.Marshal(map[string]any{"chat_id": t.ChatID, "enabled": t.Enabled, "lang": t.Lang})
	var out OrgTelegram
	if err := c.doWithTimeout(ctx, 45*time.Second, http.MethodPut, fmt.Sprintf("/api/v1/organizations/%d/telegram", orgID), token, body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
