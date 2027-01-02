package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"mime/multipart"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

// cacheEntry holds a cached value and when it was fetched.
type cacheEntry[T any] struct {
	val       T
	fetchedAt time.Time
	etag      string // ETag from the last successful response, for conditional GETs

	// #2426: at most one refresh per entry. inflight is the running one;
	// version counts invalidations, so a refresh that ran across one isn't
	// stored as fresh; retryAfter holds off refreshes after an error while
	// a stale value is served.
	inflight   *cacheFlight[T]
	version    uint64
	retryAfter time.Time
}

// cacheFlight is one running refresh; done closes when val/err are set.
type cacheFlight[T any] struct {
	done chan struct{}
	val  T
	err  error
}

// cacheErrorBackoff: after a failed refresh with a stale value to serve,
// the next one waits this long instead of hitting the API on every request.
const cacheErrorBackoff = 5 * time.Second

// invalidate marks entry stale and fences off a refresh still running
// (it won't be stored as fresh). Call with mu held.
func (e *cacheEntry[T]) invalidate() {
	e.fetchedAt = time.Time{}
	e.version++
	e.retryAfter = time.Time{}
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
// uiLangKey carries the visitor's page language into API calls (#2439).
type uiLangKey struct{}

// uiLangMiddleware puts the detected language on the request context.
func uiLangMiddleware(i18n *I18n) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), uiLangKey{}, i18n.detectLang(r))))
		})
	}
}

// setUILang: signed-in calls tell the API the account's language, for the
// notices it sends that person later (users.lang).
func setUILang(req *http.Request) {
	if lang, _ := req.Context().Value(uiLangKey{}).(string); lang != "" {
		req.Header.Set("X-Dansal-Lang", lang)
	}
}

func setVisitorIP(req *http.Request) {
	if ip, _ := req.Context().Value(visitorIPKey{}).(string); ip != "" {
		req.Header.Set("X-Forwarded-For", ip)
	}
}

// cached fetches from cache when fresh; otherwise one refresh runs (#2426):
// callers that have a stale value get it at once, the others wait for the
// refresh. On a fetch error the stale value is served (and refreshes back
// off for cacheErrorBackoff) so a transient API outage does not blank pages
// that were working moments before.
//
// fetch gets a context detached from ctx's cancellation: the refresh is
// shared, and the first caller leaving must not fail the others (do()
// still bounds each call with fastCallTimeout).
func cached[T any](ctx context.Context, mu *sync.Mutex, entry *cacheEntry[T], ttl time.Duration, fetch func(ctx context.Context) (T, error)) (T, error) {
	mu.Lock()
	now := time.Now()
	hasStale := !entry.fetchedAt.IsZero()
	if hasStale && now.Sub(entry.fetchedAt) < ttl {
		v := entry.val
		mu.Unlock()
		return v, nil
	}
	if f := entry.inflight; f != nil || (hasStale && now.Before(entry.retryAfter)) {
		if hasStale {
			v := entry.val
			mu.Unlock()
			return v, nil
		}
		mu.Unlock()
		select {
		case <-f.done:
			return f.val, f.err
		case <-ctx.Done():
			var zero T
			return zero, ctx.Err()
		}
	}
	f := &cacheFlight[T]{done: make(chan struct{})}
	entry.inflight = f
	version := entry.version
	var stale T
	if hasStale {
		stale = entry.val
	}
	mu.Unlock()

	val, err := fetch(context.WithoutCancel(ctx))

	mu.Lock()
	entry.inflight = nil
	switch {
	case err != nil && hasStale:
		entry.retryAfter = time.Now().Add(cacheErrorBackoff)
		val, err = stale, nil // serve stale rather than an error
	case err != nil:
	case entry.version != version:
		// Invalidated while fetching: the answer may predate the change,
		// so it isn't stored, and its ETag (set by the fetch) is dropped so
		// the next conditional GET can't answer 304 with the old list.
		entry.etag = ""
	default:
		etag := entry.etag // GetEvents' conditional-GET ETag survives a cache store
		*entry = cacheEntry[T]{val: val, fetchedAt: time.Now(), etag: etag, version: entry.version}
	}
	f.val, f.err = val, err
	mu.Unlock()
	close(f.done)
	return val, err
}

// cachedSlice is cached for lists. Every caller gets its own copy, so sorting,
// filtering in place or setting a field of an element never reaches the cache
// or another request (#2422). The copy is shallow: nested slices, maps and
// pointers (Children, Tags, Location, ...) are still shared and read-only;
// clone them before writing. All list caches must go through here.
func cachedSlice[T any](ctx context.Context, mu *sync.Mutex, entry *cacheEntry[[]T], ttl time.Duration, fetch func(ctx context.Context) ([]T, error)) ([]T, error) {
	val, err := cached(ctx, mu, entry, ttl, fetch)
	return slices.Clone(val), err
}

func (c *DansalClient) invalidateOrgs() {
	c.mu.Lock()
	c.orgsCache.invalidate()
	c.mu.Unlock()
}

func (c *DansalClient) invalidateMusicians() {
	c.mu.Lock()
	c.musiciansCache.invalidate()
	c.mu.Unlock()
}

func (c *DansalClient) invalidateDances() {
	c.mu.Lock()
	c.dancesCache.invalidate()
	c.mu.Unlock()
}

func (c *DansalClient) invalidateLocations() {
	c.mu.Lock()
	c.locationsCache.invalidate()
	c.mu.Unlock()
}

func (c *DansalClient) invalidateEvents() {
	c.mu.Lock()
	c.eventsCache.invalidate()
	c.futureCache.invalidate()
	c.mu.Unlock()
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
			setUILang(req)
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
		setUILang(req)
	}
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	return decodeAPIResponse(resp, out, okStatus...)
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
			setUILang(req)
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
	return cachedSlice(ctx, &c.mu, entry, ttl, func(ctx context.Context) ([]T, error) {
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

// tokenBody is the {"token": …} body of the POST forms that consume an
// emailed single-use token (#1968).
func tokenBody(token string) []byte {
	b, _ := json.Marshal(map[string]string{"token": token})
	return b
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
	return cached(ctx, &c.mu, &c.infoCache, 10*time.Minute, func(ctx context.Context) (DansalInfo, error) {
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

func (c *DansalClient) GetDansalInfo(ctx context.Context) (DansalInfo, error) {
	var info DansalInfo
	err := c.get(ctx, "/api/v1/info", &info)
	return info, err
}
