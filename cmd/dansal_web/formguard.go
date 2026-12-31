package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/ademant/dansal/internal/logging"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// formHMACKey is generated once at startup; used to sign form timestamps.
var formHMACKey []byte

func init() {
	formHMACKey = make([]byte, 32)
	if _, err := rand.Read(formHMACKey); err != nil {
		log.Fatal("formguard: generate HMAC key: ", err)
	}
}

// newFormToken returns a "ts.mac" token to embed as a hidden field in HTML forms.
// On submission, validFormToken checks that the token is genuine and that the
// form was not submitted faster than the configured minimum time.
func newFormToken() string {
	ts := time.Now().Unix()
	return fmt.Sprintf("%d.%s", ts, formMAC(ts))
}

// validFormToken returns true if token has a valid HMAC and is at least minSecs old.
// When minSecs == 0 the age check is skipped (feature disabled).
func validFormToken(token string, minSecs int) bool {
	parts := strings.SplitN(token, ".", 2)
	if len(parts) != 2 {
		return minSecs == 0
	}
	ts, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return false
	}
	if !hmac.Equal([]byte(parts[1]), []byte(formMAC(ts))) {
		return false
	}
	if minSecs == 0 {
		return true
	}
	return time.Now().Unix()-ts >= int64(minSecs)
}

// validGeoToken checks a newFormToken()-shaped "ts.mac" token for a maximum
// age instead of validFormToken's minimum-age check — this gates the public
// geocode search proxy (#1314). validFormToken's minimum-age check exists to
// catch a bot submitting a POST form suspiciously fast; a GET lookup has no
// equivalent tell, and the actual concern here runs the other way — a
// leaked or stale token being replayed indefinitely — so this checks the
// token isn't OLDER than maxAge. Deliberately not one-time-use like
// consumeFormToken: a page can fire several geocode searches before (or
// instead of) ever submitting its real form, so nothing here should be
// invalidated by being used.
func validGeoToken(token string, maxAge time.Duration) bool {
	parts := strings.SplitN(token, ".", 2)
	if len(parts) != 2 {
		return false
	}
	ts, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return false
	}
	if !hmac.Equal([]byte(parts[1]), []byte(formMAC(ts))) {
		return false
	}
	age := time.Now().Unix() - ts
	return age >= 0 && time.Duration(age)*time.Second <= maxAge
}

func formMAC(ts int64) string {
	mac := hmac.New(sha256.New, formHMACKey)
	fmt.Fprintf(mac, "%d", ts)
	return hex.EncodeToString(mac.Sum(nil))
}

// ── Shared public-submit guard (#1036) ────────────────────────────────────────
//
// honeypotField is the single hidden honeypot input shared by every public
// POST form (register, suggest, board, contact, booking). A bot that autofills
// all text inputs trips it; a human never sees it.
const honeypotField = "dansal_phone2"

// formGuardResult tells the caller which part of the anti-bot prologue
// rejected the submission, so each pipeline can answer in its own way (silent
// success vs error redirect vs re-render).
type formGuardResult int

const (
	formGuardOK formGuardResult = iota
	formGuardParseError
	formGuardHoneypot
	formGuardBadToken
)

// guardFormSubmit is the shared anti-bot prologue of the public POST pipelines
// (register, suggest, board, contact, booking): parse the form, trip the
// honeypot, and consume the one-time form token. The per-pipeline throttle
// checks stay in the callers — they use different throttle stores and respond
// differently.
func guardFormSubmit(w http.ResponseWriter, r *http.Request, cfg *Config, ip string) formGuardResult {
	if err := r.ParseForm(); err != nil {
		logFormReject(r, "PARSE_ERROR", ip, err)
		return formGuardParseError
	}
	if r.FormValue(honeypotField) != "" {
		logFormReject(r, "HONEYPOT", ip, nil)
		return formGuardHoneypot
	}
	if !consumeFormToken(r.FormValue("_form_token"), ip, time.Second, stdFormMaxAge(cfg), cfg.FormTokenBindIP) {
		logFormReject(r, "BAD_TOKEN", ip, nil)
		return formGuardBadToken
	}
	return formGuardOK
}

// logFormReject (#1422) is the one log line for every public-form rejection
// — PARSE_ERROR, HONEYPOT, BAD_TOKEN (from guardFormSubmit) and
// PENDING_SUBMISSION (from the callers) — so a rejected booking/suggestion
// can be diagnosed from the log; the path names the form. It uses ip_hash
// and its own tag, deliberately not matched by the fail2ban filter, which
// keeps acting on the separate PUBLIC_BLOCK / HONEYPOT ip= lines.
func logFormReject(r *http.Request, reason, ip string, err error) {
	if err != nil {
		logging.Warnf("dansal-web: FORM_REJECT reason=%s ip_hash=%s path=%s err=%v", reason, hashIP(ip), r.URL.Path, err)
		return
	}
	logging.Warnf("dansal-web: FORM_REJECT reason=%s ip_hash=%s path=%s", reason, hashIP(ip), r.URL.Path)
}

// ── One-time form tokens ──────────────────────────────────────────────────────
//
// issueFormToken generates a random one-time token stored server-side. The
// token is valid until consumeFormToken is called or it exceeds its max age.
// Optionally bound to the client IP when FormTokenBindIP is configured.
// Returns "" when the outstanding-token cap is reached (cap == 0 disables).

type oneTimeToken struct {
	createdAt time.Time
	ip        string
}

var oneTimeTokens sync.Map // key: hex string, value: oneTimeToken
var outstandingTokens atomic.Int64
var formTokenCap int64 // set from config in main(); 0 = no cap

func issueFormToken(ip string) string {
	if formTokenCap > 0 && outstandingTokens.Load() >= formTokenCap {
		return "" // cap reached — caller shows load-shedding page
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	id := hex.EncodeToString(b)
	oneTimeTokens.Store(id, oneTimeToken{createdAt: time.Now(), ip: ip})
	outstandingTokens.Add(1)
	return id
}

// guardedFormData is implemented by the data of every page that renders a
// guarded public form (#2380). tmplData calls it, so no render — error and
// expired-link variants included — can leave a visible form without tokens,
// which would refuse the visitor's submission as BAD_TOKEN and their address
// searches with 403. Handlers only set FormToken themselves to answer a
// reached token cap with 503 before rendering; a token already set is kept.
//
// The event and board pages are deliberately not included: they fetch their
// form tokens when a form is opened, so that crawlers' page views don't use up
// form_token_cap (#1486). Their inputs carry data-token-lazy.
type guardedFormData interface {
	withFormTokens(issue func() string) any
}

func (d SuggestPageData) withFormTokens(issue func() string) any {
	if d.FormToken == "" && d.ManageToken == "" { // a manage link is its own guard
		d.FormToken = issue()
	}
	if d.GeoToken == "" {
		d.GeoToken = newFormToken()
	}
	return d
}

func (d FetchSuggestPageData) withFormTokens(issue func() string) any {
	if d.FormToken == "" {
		d.FormToken = issue()
	}
	return d
}

func (d RegisterPageData) withFormTokens(issue func() string) any {
	if d.FormToken == "" && d.PendingID == 0 { // the pending view has no guarded form
		d.FormToken = issue()
	}
	return d
}

func (d LoginPageData) withFormTokens(issue func() string) any {
	if d.FormToken == "" {
		d.FormToken = issue()
	}
	return d
}

func (d ContactManageData) withFormTokens(issue func() string) any {
	if d.FormToken == "" && !d.NotFound {
		d.FormToken = issue()
	}
	return d
}

func (d ConfirmLinkData) withFormTokens(issue func() string) any {
	if d.FormToken == "" {
		d.FormToken = issue()
	}
	return d
}

// consumeFormToken validates and atomically deletes a token.
// minAge: token must be at least this old (0 = skip check).
// maxAge: token must not be older than this (0 = skip check).
// Returns false when the token is missing, too young, expired, or IP-mismatched.
func consumeFormToken(tokenID, ip string, minAge, maxAge time.Duration, bindIP bool) bool {
	if tokenID == "" {
		return false
	}
	val, loaded := oneTimeTokens.LoadAndDelete(tokenID)
	if !loaded {
		return false
	}
	outstandingTokens.Add(-1)
	tok := val.(oneTimeToken)
	age := time.Since(tok.createdAt)
	if minAge > 0 && age < minAge {
		return false
	}
	if maxAge > 0 && age > maxAge {
		return false
	}
	if bindIP && tok.ip != ip {
		return false
	}
	return true
}

// startFormTokenCleanup removes expired tokens every cleanupMins minutes.
func startFormTokenCleanup(maxAge time.Duration, cleanupMins int) {
	interval := time.Duration(cleanupMins) * time.Minute
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for range ticker.C {
			var swept int64
			oneTimeTokens.Range(func(k, v any) bool {
				if time.Since(v.(oneTimeToken).createdAt) > maxAge {
					oneTimeTokens.Delete(k)
					swept++
				}
				return true
			})
			if swept > 0 {
				outstandingTokens.Add(-swept)
			}
		}
	}()
}

// ── Per-IP+UA pending-submission guard (item 7) ───────────────────────────────
//
// pendingSubmissions tracks one active unverified submission per IP+UA hash
// and scope. A second submission of the same thing from the same visitor is
// rejected until the first one's form-token window expires. #1422: the scope
// ("booking|<eventID>", "board|<eventID>", "suggest", "register") used to be
// missing — one key per browser shared by every public form, so a booking
// blocked booking a second event, posting on the board, suggesting or
// registering for the whole window.

var pendingSubmissions sync.Map // key: sha256(ip+"|"+ua) hex + "|" + scope, value: time.Time (expiry)

func ipUAKey(ip, ua string) string {
	sum := sha256.Sum256([]byte(ip + "|" + ua))
	return hex.EncodeToString(sum[:])
}

func pendingKey(ip, ua, scope string) string { return ipUAKey(ip, ua) + "|" + scope }

// suggestPendingScope returns an event-scoped pending-submission key (#1467):
// resubmitting the SAME event (double-click, resend after a rejection) is
// still caught, but a DIFFERENT event from the same visitor goes through
// instead of being blocked for the whole form-token window. Deliberately
// coarse — normalized title + start_time + location name, not the full
// form — since this only needs to tell "same event" apart from "different
// event", not detect near-duplicates (findExistingEvent's job, server-side,
// against the real DB rather than this in-memory guard).
func suggestPendingScope(title, startTime, location string) string {
	norm := strings.ToLower(strings.TrimSpace(title)) + "|" +
		strings.TrimSpace(startTime) + "|" +
		strings.ToLower(strings.TrimSpace(location))
	sum := sha256.Sum256([]byte(norm))
	return "suggest|" + hex.EncodeToString(sum[:])
}

// setPendingSubmission marks this visitor as having an outstanding submission
// for scope.
func setPendingSubmission(ip, ua, scope string, ttl time.Duration) {
	pendingSubmissions.Store(pendingKey(ip, ua, scope), time.Now().Add(ttl))
}

// hasPendingSubmission returns true when an unexpired submission for scope
// exists.
func hasPendingSubmission(ip, ua, scope string) bool {
	k := pendingKey(ip, ua, scope)
	v, ok := pendingSubmissions.Load(k)
	if !ok {
		return false
	}
	if time.Now().After(v.(time.Time)) {
		pendingSubmissions.Delete(k)
		return false
	}
	return true
}

// clearPendingSubmission removes the pending mark for scope (e.g. when the
// API rejected the submission, so the visitor can correct and resend).
func clearPendingSubmission(ip, ua, scope string) {
	pendingSubmissions.Delete(pendingKey(ip, ua, scope))
}

// startPendingSubmissionCleanup sweeps expired entries periodically.
func startPendingSubmissionCleanup(interval time.Duration) {
	if interval <= 0 {
		interval = 10 * time.Minute
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for range ticker.C {
			now := time.Now()
			pendingSubmissions.Range(func(k, v any) bool {
				if now.After(v.(time.Time)) {
					pendingSubmissions.Delete(k)
				}
				return true
			})
		}
	}()
}

// ── Email send-rate throttle (item 8) ────────────────────────────────────────
//
// emailSendThrottle tracks how many verification-triggering requests have been
// made in a sliding window and returns the backpressure tier:
//   0 = normal
//   1 = soft (add 500 ms latency to GET renders)
//   2 = hard (return load-shedding error)

type emailSendThrottle struct {
	mu        sync.Mutex
	times     []time.Time
	window    time.Duration
	softLimit int
	hardLimit int
}

func newEmailSendThrottle(window time.Duration, softLimit, hardLimit int) *emailSendThrottle {
	return &emailSendThrottle{
		window:    window,
		softLimit: softLimit,
		hardLimit: hardLimit,
	}
}

func (t *emailSendThrottle) record() {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	cutoff := now.Add(-t.window)
	i := 0
	for i < len(t.times) && t.times[i].Before(cutoff) {
		i++
	}
	t.times = append(t.times[i:], now)
}

// tier returns 0 (normal), 1 (soft-delay), or 2 (hard-reject).
func (t *emailSendThrottle) tier() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	cutoff := time.Now().Add(-t.window)
	count := 0
	for _, ts := range t.times {
		if ts.After(cutoff) {
			count++
		}
	}
	if t.hardLimit > 0 && count >= t.hardLimit {
		return 2
	}
	if t.softLimit > 0 && count >= t.softLimit {
		return 1
	}
	return 0
}

var globalEmailSendRate *emailSendThrottle // initialised in main()

// GET /api-internal/refresh-form-token — silent background token refresh for
// long-lived public forms (register, suggest, board, booking, contact).
// The page JS calls this on visibilitychange→visible and on a periodic
// foreground timer so the hidden _form_token field stays current without
// the visitor taking any action (#1211).
func refreshFormTokenHandler(cfg *Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ip := getClientIP(r)
		if tokenThrottle.isBlocked(ip) {
			writeJSONError(w, r, http.StatusTooManyRequests, "rate limit exceeded")
			return
		}
		tokenThrottle.record(ip)
		tok := issueFormToken(ip)
		if tok == "" {
			writeJSONError(w, r, http.StatusServiceUnavailable, "unavailable")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		// geo_token (#1314) rides along on the same refresh cycle: it's
		// needed by the same long-lived public pages (board post, suggest
		// wizard) that already poll this endpoint for their real form
		// token, so there's no reason to give it a separate refresh loop.
		json.NewEncoder(w).Encode(map[string]string{"token": tok, "geo_token": newFormToken()})
	}
}

// applyEmailBackpressure checks the global email send rate and either:
//   - tier 1: sleeps 500ms before the caller serves the page
//   - tier 2: writes a 503 and sets w to signal the caller to abort
//
// Callers must check ctx.Err() after calling this.
func applyEmailBackpressure(ctx context.Context, rate *emailSendThrottle, w http.ResponseWriter) {
	if rate == nil {
		return
	}
	switch rate.tier() {
	case 1:
		select {
		case <-time.After(500 * time.Millisecond):
		case <-ctx.Done():
		}
	case 2:
		http.Error(w, "server overloaded — please try again in a few minutes", http.StatusServiceUnavailable)
	}
}
