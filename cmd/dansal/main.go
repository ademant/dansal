package main

import (
	"compress/gzip"
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ademant/dansal/internal/instance"
	"github.com/ademant/dansal/internal/logging"
	_ "github.com/mattn/go-sqlite3"
)

var db *sql.DB
var rateLimiter *RateLimiter
var loginRateLimiter *RateLimiter

// passkeyBeginLimiter caps passkey logins begun without an identifier per
// client IP (#2384). They reveal nothing about accounts, and several people
// can share an address, so the limit is passkeyBeginFactor times the login one.
var passkeyBeginLimiter *RateLimiter

const passkeyBeginFactor = 6

var connLimiter *ConnLimiter
var configFilePath string

var lastSeenMu sync.Mutex
var lastSeenCache = make(map[string]time.Time)

const lastSeenUpdateInterval = 60 * time.Second

// updateLastSeen records the current time as last_seen_at for the token.
// Writes are debounced to at most once per lastSeenUpdateInterval to keep
// write pressure low on busy deployments.
func updateLastSeen(token string) {
	now := time.Now().UTC()
	lastSeenMu.Lock()
	if last, ok := lastSeenCache[token]; ok && now.Sub(last) < lastSeenUpdateInterval {
		lastSeenMu.Unlock()
		return
	}
	lastSeenCache[token] = now
	lastSeenMu.Unlock()
	// #2083: the handle is taken now, not read from the global inside the
	// goroutine: a test that swaps or resets db after its request returned
	// made the late write dereference a nil *sql.DB. A closed handle only
	// yields a logged error.
	d := db
	if d == nil {
		return
	}
	go func() {
		if _, err := d.Exec("UPDATE tokens SET last_seen_at=? WHERE token=?", now.Unix(), sha256Hex(token)); err != nil {
			logging.Errorf("warn: update last_seen_at: %v", err)
		}
		// #2017: users.last_active_at outlives idle-token cleanup and feeds
		// NodeInfo's activeMonth/activeHalfyear; an hour's precision is
		// plenty, so the row is written at most hourly.
		if _, err := d.Exec(`UPDATE users SET last_active_at=? WHERE id=(SELECT user_id FROM tokens WHERE token=?)
			AND (last_active_at IS NULL OR last_active_at < ?)`, now.Unix(), sha256Hex(token), now.Add(-time.Hour).Unix()); err != nil {
			logging.Errorf("warn: update last_active_at: %v", err)
		}
	}()
}

type ConnLimiter struct {
	mu     sync.Mutex
	active map[string]int
	limit  int
}

func NewConnLimiter(limit int) *ConnLimiter {
	return &ConnLimiter{active: make(map[string]int), limit: limit}
}

func (cl *ConnLimiter) acquire(ip string) bool {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	if cl.active[ip] >= cl.limit {
		return false
	}
	cl.active[ip]++
	return true
}

func (cl *ConnLimiter) release(ip string) {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	cl.active[ip]--
	if cl.active[ip] <= 0 {
		delete(cl.active, ip)
	}
}

func ConnLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isInternalCaller(r) {
			next.ServeHTTP(w, r)
			return
		}
		ip := getClientIP(r)
		if !connLimiter.acquire(ip) {
			// Concurrency cap, not a time window — suggest a brief retry (#1969).
			writeRateLimited(w, 1, "Too many concurrent connections")
			return
		}
		defer connLimiter.release(ip)
		next.ServeHTTP(w, r)
	})
}

type RateLimiter struct {
	mu       sync.Mutex
	requests map[string][]time.Time
	limit    int
	window   time.Duration
}

func NewRateLimiter(limit int, window time.Duration) *RateLimiter {
	rl := &RateLimiter{
		requests: make(map[string][]time.Time),
		limit:    limit,
		window:   window,
	}
	go rl.sweepLoop()
	return rl
}

func (rl *RateLimiter) Allow(ip string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	now := time.Now()
	valid := rl.prune(rl.requests[ip], now)
	if len(valid) >= rl.limit {
		return false
	}
	rl.requests[ip] = append(valid, now)
	return true
}

// RetryAfter returns the seconds until this IP's oldest in-window request
// ages out, i.e. how long until Allow would succeed again. Falls back to the
// whole window when the bucket is empty (#1969).
func (rl *RateLimiter) RetryAfter(ip string) int {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	now := time.Now()
	valid := rl.prune(rl.requests[ip], now)
	if len(valid) == 0 {
		return int(rl.window.Seconds())
	}
	wait := rl.window - now.Sub(valid[0])
	secs := int(wait.Seconds())
	if time.Duration(secs)*time.Second < wait {
		secs++ // round up so the client doesn't retry a hair too early
	}
	return secs
}

// prune removes timestamps outside the window and deletes the map key when empty.
func (rl *RateLimiter) prune(times []time.Time, now time.Time) []time.Time {
	var valid []time.Time
	for _, t := range times {
		if now.Sub(t) < rl.window {
			valid = append(valid, t)
		}
	}
	return valid
}

// sweepLoop periodically removes stale IP entries from the map.
func (rl *RateLimiter) sweepLoop() {
	ticker := time.NewTicker(rl.window / 2)
	defer ticker.Stop()
	for range ticker.C {
		rl.mu.Lock()
		now := time.Now()
		for ip, times := range rl.requests {
			if valid := rl.prune(times, now); len(valid) == 0 {
				delete(rl.requests, ip)
			} else {
				rl.requests[ip] = valid
			}
		}
		rl.mu.Unlock()
	}
}

type gzipResponseWriter struct {
	http.ResponseWriter
	gz *gzip.Writer
}

func (g *gzipResponseWriter) Write(b []byte) (int, error) { return g.gz.Write(b) }

// Unwrap lets http.ResponseController (e.g. SetWriteDeadline) see through
// this wrapper to the underlying ResponseWriter, per its documented contract.
func (g *gzipResponseWriter) Unwrap() http.ResponseWriter { return g.ResponseWriter }
func (g *gzipResponseWriter) WriteHeader(code int) {
	g.Header().Del("Content-Length")
	g.ResponseWriter.WriteHeader(code)
}

// GzipMiddleware compresses responses when the client supports gzip.
// Image paths are excluded — AVIF is already compressed binary data.
func GzipMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/images/") ||
			!strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Add("Vary", "Accept-Encoding") // Add, not Set: keep any Vary: Origin from CORS (#1974)
		gz, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
		defer gz.Close()
		next.ServeHTTP(&gzipResponseWriter{ResponseWriter: w, gz: gz}, r)
	})
}

func MaxBodyMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, config.Server.MaxBodyBytes)
		next.ServeHTTP(w, r)
	})
}

// MalformedQueryMiddleware rejects requests whose raw query string contains a
// literal '?' character. A second '?' can only appear through a bot following
// malformed hreflang links (e.g. /events?lang=uk?lang=de). No legitimate
// browser or API client ever generates such a URL.
func MalformedQueryMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.RawQuery, "?") {
			writeError(w, "Bad Request", http.StatusBadRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func RateLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isInternalCaller(r) {
			next.ServeHTTP(w, r)
			return
		}
		ip := getClientIP(r)
		if !rateLimiter.Allow(ip) {
			rateLimitRejectionsTotal.Inc()
			writeRateLimited(w, rateLimiter.RetryAfter(ip), "Rate limit exceeded")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// isInternalCaller reports whether r is dansal-web's backend client calling
// over loopback with the configured shared secret. Such requests are exempt
// from RateLimitMiddleware/ConnLimitMiddleware, since they otherwise share a
// single loopback bucket with all of dansal-web's visitor-driven traffic.
//
// Both conditions are required: the loopback check stops internet clients
// (whose RemoteAddr is also loopback when proxied through nginx) from
// supplying the header themselves — nginx strips X-Dansal-Internal on the
// public /api/ location, so only same-host processes can set it.
func isInternalCaller(r *http.Request) bool {
	secret := config.Server.InternalSharedSecret
	if secret == "" {
		return false
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if host != "127.0.0.1" && host != "::1" {
		return false
	}
	got := r.Header.Get("X-Dansal-Internal")
	return subtle.ConstantTimeCompare([]byte(got), []byte(secret)) == 1
}

// corsOrigin returns the allowed CORS origin for the request.
// When allowed_origins is unset, falls back to the configured base_url origin.
// Returns "" (deny all cross-origin) when base_url is also not set, so an
// unconfigured deployment is closed rather than open.
func corsOrigin(r *http.Request) string {
	if len(config.Server.AllowedOrigins) == 0 {
		if u, err := url.Parse(config.Server.BaseURL); err == nil && u.Host != "" {
			return u.Scheme + "://" + u.Host
		}
		return ""
	}
	origin := r.Header.Get("Origin")
	for _, o := range config.Server.AllowedOrigins {
		if o == "*" || o == origin {
			return origin
		}
	}
	return ""
}

// CORSMiddleware adds Access-Control-Allow-Origin to every response and
// handles OPTIONS preflight requests inline so each route need not register
// a separate OPTIONS handler. A bare OPTIONS request (no
// Access-Control-Request-Method header, i.e. not a browser preflight) falls
// through to smux instead, so routes registered for OPTIONS — e.g. the
// write-endpoint schema responders — are reachable.
func CORSMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if o := corsOrigin(r); o != "" {
			w.Header().Set("Access-Control-Allow-Origin", o)
			if o != "*" {
				w.Header().Add("Vary", "Origin")
			}
			// Let cross-origin JS read the response headers the API actually
			// uses (#1969): pagination total, conditional-request validators,
			// the 201 Location, deprecation markers, and the 429 backoff hint.
			w.Header().Set("Access-Control-Expose-Headers", "X-Total-Count, ETag, Last-Modified, Location, Deprecation, Link, Retry-After")
		}
		if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
			// Content-Type + Authorization for normal requests; If-Match /
			// If-None-Match so cross-origin clients can use the conditional
			// PUT/PATCH (#1128) and conditional GET. X-User-* are NOT listed:
			// auth strips any client-supplied copy (#1533), so advertising
			// them was misleading (#1969).
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, If-Match, If-None-Match")
			w.Header().Set("Access-Control-Max-Age", "86400")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// corpPublicImagePrefixes lists the GET image-serving endpoints that other
// origins are expected to hotlink directly (event/org/musician/instructor/
// location/series images and avatars, contact-post images) — e.g. via
// <img src>, social-preview scrapers, or third-party embeds (#1148).
var corpPublicImagePrefixes = []string{
	"/api/v1/images/", "/api/v1/event-banner/", "/api/v1/org-images/",
	"/api/v1/org-avatars/", "/api/v1/musician-images/", "/api/v1/musician-avatars/",
	"/api/v1/instructor-avatars/", "/api/v1/location-images/", "/api/v1/series-images/",
	"/api/v1/contact-post-images/", "/api/v1/gallery-images/",
}

// corpForAPIPath returns the Cross-Origin-Resource-Policy value for path, or
// "" to omit the header (#1148). The JSON CRUD surface is deliberately left
// unset rather than forced to 'same-origin': corsOrigin() already makes this
// API's read endpoints consumable from configured (or, by default, any)
// cross-origin caller via CORS-mode fetch, and CORP is enforced independently
// of the CORS check — a blanket same-origin value here would silently break
// that intentionally-open cross-origin consumption. Only the routes actually
// expected to be loaded no-cors (plain <img> tags, not fetch/XHR) get an
// explicit 'cross-origin' value.
func corpForAPIPath(path string) string {
	for _, p := range corpPublicImagePrefixes {
		if strings.HasPrefix(path, p) {
			return "cross-origin"
		}
	}
	return ""
}

// SecurityHeadersMiddleware adds defensive HTTP headers to every response.
// X-Content-Type-Options, Referrer-Policy, Permissions-Policy, HSTS, and
// Cross-Origin-Opener-Policy are intentionally NOT set here: /api/* is
// proxied through the same nginx server block as dansal-web (deploy/nginx/
// dansal.conf), which already sets those unconditionally for every response
// in that block — setting them here too produced duplicate/conflicting
// header lines (#1142). X-Frame-Options and Content-Security-Policy stay
// here since they're app-specific (nginx no longer sets X-Frame-Options at
// all, precisely so each backend's own value — DENY here, since a JSON API
// has no reason to ever be framed — is the only one that reaches the client).
// Cross-Origin-Resource-Policy is route-aware (see corpForAPIPath, #1148).
func SecurityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'none'")
		if corp := corpForAPIPath(r.URL.Path); corp != "" {
			w.Header().Set("Cross-Origin-Resource-Policy", corp)
		}
		next.ServeHTTP(w, r)
	})
}

// middlewareChain applies middlewares in order so the first listed is outermost.
func middlewareChain(h http.Handler, mws ...func(http.Handler) http.Handler) http.Handler {
	for _, mw := range slices.Backward(mws) {
		h = mw(h)
	}
	return h
}

// sweepRetentionData deletes rows past their data_retention_days horizon
// from stores the hourly sweep never touched before (#1440, compliance gap
// G3): confirmed/approved/checked_in/cancelled bookings, pending_fetch_suggestions,
// expired-unclaimed contact_requests, and timetable_history. Factored out of
// startTokenCleanup's ticker loop so it's directly callable from tests.
func sweepRetentionData(now int64) {
	// #1440 (G3): confirmed/approved/checked_in/cancelled bookings keep
	// name/email/message until bookingLongExpiry's horizon (event end +
	// data_retention_days, set once at verify time) — unlike the pending
	// row swept above, nothing ever deleted these once that passed.
	db.Exec("DELETE FROM bookings WHERE status != 'pending' AND expires_at < ?", now)

	retentionDays := 90
	if config != nil && config.Server.DataRetentionDays > 0 {
		retentionDays = config.Server.DataRetentionDays
	}
	if config != nil && config.Server.IcalMaxOccurrences > 0 {
		icalMaxOccurrences = config.Server.IcalMaxOccurrences
	}
	retentionCutoff := now - int64(retentionDays)*24*60*60
	// #1440 (G3): a pending_fetch_suggestion (email) never expired at all
	// before — approve/reject only flip status, the row and its email live
	// on regardless of outcome.
	db.Exec("DELETE FROM pending_fetch_suggestions WHERE created_at < datetime(?, 'unixepoch')", retentionCutoff)
	// #1440 (G3): an unclaimed contact_requests reply (sender_email,
	// sender_telegram) whose verify link expired was never swept — only a
	// *verified* one is deleted, by the verify handler itself once it's
	// forwarded (contact_posts.go).
	db.Exec("DELETE FROM contact_requests WHERE verify_token IS NOT NULL AND expires_at < ?", now)
	// #1440 (G3): timetable_history (changed_by + full snapshot) was only
	// ever cleared via events' ON DELETE CASCADE — a long-lived recurring
	// event's history grew unbounded.
	db.Exec("DELETE FROM timetable_history WHERE changed_at < ?", retentionCutoff)
}

func startTokenCleanup() {
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for range ticker.C {
			now := time.Now().UTC().Unix()
			res, err := db.Exec("DELETE FROM tokens WHERE expires_at < ?", now)
			if err != nil {
				logging.Errorf("token cleanup: %v", err)
			} else if n, _ := res.RowsAffected(); n > 0 {
				logging.Debugf("token cleanup: removed %d expired token(s)", n)
			}
			db.Exec("DELETE FROM verification_tokens WHERE expires_at < ?", now)
			db.Exec("DELETE FROM magic_login_tokens WHERE expires_at < ?", now)
			db.Exec("DELETE FROM contact_posts WHERE expires_at < ?", now)
			cleanExpiredBoardSessions(now)
			if config != nil && config.Server.SessionIdleTimeoutMins > 0 {
				idleCutoff := now - int64(config.Server.SessionIdleTimeoutMins*60)
				db.Exec("DELETE FROM tokens WHERE last_seen_at IS NOT NULL AND last_seen_at < ?", idleCutoff)
			}
			db.Exec("DELETE FROM bookings WHERE status='pending' AND expires_at < ?", now)
			sweepRetentionData(now)
			// Clean up users pre-created by webauthnInviteBegin that were never
			// completed: their invite session expired, they have no credentials,
			// and they have no org membership.
			db.Exec(`DELETE FROM users WHERE id IN (
				SELECT CAST(json_extract(data,'$.user_id') AS INTEGER)
				FROM webauthn_sessions
				WHERE json_extract(data,'$.invite_id') IS NOT NULL
				  AND expires_at < ?
			) AND id NOT IN (SELECT user_id FROM webauthn_credentials)
			  AND id NOT IN (SELECT user_id FROM organization_members)`, now)
			db.Exec("DELETE FROM webauthn_sessions WHERE expires_at < ?", now)
			db.Exec("DELETE FROM oidc_flows WHERE expires_at < ?", now)
			// Sweep lastSeenCache: remove entries older than the maximum token lifetime.
			expirationHours := 24
			if config != nil && config.Server.TokenExpirationHours > 0 {
				expirationHours = config.Server.TokenExpirationHours
			}
			cutoff := time.Now().Add(-time.Duration(expirationHours+1) * time.Hour)
			lastSeenMu.Lock()
			for k, t := range lastSeenCache {
				if t.Before(cutoff) {
					delete(lastSeenCache, k)
				}
			}
			lastSeenMu.Unlock()

			// #1316: SQLite's query planner relies on ANALYZE-collected
			// statistics (sqlite_stat1) to pick good plans for anything
			// beyond a simple indexed lookup; this was never run at all
			// before. PRAGMA optimize is the lightweight, self-tuning
			// alternative SQLite's own docs recommend calling periodically
			// for a long-running application like this one — piggybacking
			// on this existing hourly ticker rather than adding a second
			// one, and running after the DELETEs above so it sees the
			// table shapes those just changed.
			if _, err := db.Exec("PRAGMA optimize"); err != nil {
				logging.Errorf("PRAGMA optimize: %v", err)
			}
		}
	}()
}

// migrateUsersRoles trims the users.role CHECK constraint back to the four
// active roles (admin, user, publisher, viewer), removing accountant and visitor
// which were prepared for a booking system that has since been removed.
// SQLite requires full table recreation to change a constraint.
func migrateUsersRoles() {
	var schema string
	if err := db.QueryRow(
		"SELECT sql FROM sqlite_master WHERE type='table' AND name='users'",
	).Scan(&schema); err != nil || !strings.Contains(schema, "accountant") {
		return // already up to date
	}

	conn, err := db.Conn(context.Background())
	if err != nil {
		logging.Errorf("migrateUsersRoles: get conn: %v", err)
		return
	}
	defer conn.Close()

	if _, err = conn.ExecContext(context.Background(), "PRAGMA foreign_keys=OFF"); err != nil {
		logging.Errorf("migrateUsersRoles: pragma off: %v", err)
		return
	}

	tx, err := conn.BeginTx(context.Background(), nil)
	if err != nil {
		logging.Errorf("migrateUsersRoles: begin: %v", err)
		conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
		return
	}

	stmts := []string{
		`CREATE TABLE users_v2 (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			username TEXT UNIQUE NOT NULL,
			email TEXT UNIQUE NOT NULL,
			password_hash TEXT NOT NULL,
			role TEXT DEFAULT 'user' CHECK(role IN ('admin','user','publisher','viewer')),
			telegram TEXT,
			matrix TEXT,
			email_verified INTEGER DEFAULT 0,
			telegram_verified INTEGER DEFAULT 0,
			matrix_verified INTEGER DEFAULT 0,
			disabled INTEGER DEFAULT 0,
			failed_login_count INTEGER DEFAULT 0,
			failed_login_since DATETIME,
			last_magic_sent_at DATETIME,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`INSERT INTO users_v2
			SELECT id, username, email, password_hash,
			       CASE WHEN role IN ('admin','user','publisher','viewer') THEN role ELSE 'user' END,
			       telegram, matrix,
			       email_verified, telegram_verified, matrix_verified, disabled,
			       failed_login_count, failed_login_since, last_magic_sent_at, created_at
			FROM users`,
		`DROP TABLE users`,
		`ALTER TABLE users_v2 RENAME TO users`,
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(context.Background(), stmt); err != nil {
			tx.Rollback()
			conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
			logging.Errorf("migrateUsersRoles: %v", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		logging.Errorf("migrateUsersRoles: commit: %v", err)
	}
	conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
}

func migrateLocationsLatLng() {
	var schema string
	if err := db.QueryRow(
		"SELECT sql FROM sqlite_master WHERE type='table' AND name='locations'",
	).Scan(&schema); err != nil || strings.Contains(schema, "latitude REAL") {
		return
	}

	conn, err := db.Conn(context.Background())
	if err != nil {
		logging.Errorf("migrateLocationsLatLng: %v", err)
		return
	}
	defer conn.Close()

	if _, err = conn.ExecContext(context.Background(), "PRAGMA foreign_keys=OFF"); err != nil {
		logging.Errorf("migrateLocationsLatLng: pragma off: %v", err)
		return
	}

	tx, err := conn.BeginTx(context.Background(), nil)
	if err != nil {
		conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
		logging.Errorf("migrateLocationsLatLng: begin: %v", err)
		return
	}

	stmts := []string{
		`CREATE TABLE locations_v2 (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			location TEXT NOT NULL,
			short_name TEXT,
			address TEXT,
			zipcode TEXT,
			town TEXT,
			country TEXT,
			latitude REAL,
			longitude REAL,
			internetsite TEXT,
			organization_id INTEGER,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`INSERT INTO locations_v2 SELECT id, location, short_name, address, zipcode, town, country,
			CASE WHEN latitude IS NULL OR latitude = '' THEN NULL ELSE CAST(latitude AS REAL) END,
			CASE WHEN longitude IS NULL OR longitude = '' THEN NULL ELSE CAST(longitude AS REAL) END,
			internetsite, organization_id, created_at FROM locations`,
		`DROP TABLE locations`,
		`ALTER TABLE locations_v2 RENAME TO locations`,
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(context.Background(), stmt); err != nil {
			tx.Rollback()
			conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
			logging.Errorf("migrateLocationsLatLng: %v", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		logging.Errorf("migrateLocationsLatLng: commit: %v", err)
	}
	conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
}

// migrateContactPostsCheckConstraint rebuilds contact_posts when the CHECK
// constraint is missing 'ticket_offer' and 'ticket_request'.
func migrateContactPostsCheckConstraint() {
	var schema string
	if err := db.QueryRow(
		"SELECT sql FROM sqlite_master WHERE type='table' AND name='contact_posts'",
	).Scan(&schema); err != nil || strings.Contains(schema, "ticket_offer") {
		return
	}

	conn, err := db.Conn(context.Background())
	if err != nil {
		logging.Errorf("migrateContactPostsCheckConstraint: get conn: %v", err)
		return
	}
	defer conn.Close()

	if _, err = conn.ExecContext(context.Background(), "PRAGMA foreign_keys=OFF"); err != nil {
		logging.Errorf("migrateContactPostsCheckConstraint: pragma off: %v", err)
		return
	}

	tx, err := conn.BeginTx(context.Background(), nil)
	if err != nil {
		conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
		logging.Errorf("migrateContactPostsCheckConstraint: begin: %v", err)
		return
	}

	stmts := []string{
		`CREATE TABLE contact_posts_v2 (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			event_id INTEGER NOT NULL,
			type TEXT NOT NULL CHECK(type IN ('ride_offer','ride_request','sleep_offer','sleep_request','ticket_offer','ticket_request')),
			city TEXT NOT NULL,
			persons INTEGER NOT NULL DEFAULT 1,
			message TEXT DEFAULT '',
			nickname TEXT NOT NULL,
			email TEXT NOT NULL DEFAULT '',
			telegram_username TEXT,
			poster_telegram_chat_id TEXT,
			email_verified INTEGER DEFAULT 0,
			verify_token TEXT UNIQUE,
			delete_token TEXT UNIQUE,
			expires_at DATETIME NOT NULL,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE
		)`,
		`INSERT INTO contact_posts_v2 SELECT id, event_id, type, city, persons, message, nickname,
			email, COALESCE(telegram_username,NULL), COALESCE(poster_telegram_chat_id,NULL),
			email_verified, verify_token, delete_token, expires_at, created_at FROM contact_posts`,
		`DROP TABLE contact_posts`,
		`ALTER TABLE contact_posts_v2 RENAME TO contact_posts`,
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(context.Background(), stmt); err != nil {
			tx.Rollback()
			conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
			logging.Errorf("migrateContactPostsCheckConstraint: %v", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		logging.Errorf("migrateContactPostsCheckConstraint: commit: %v", err)
	}
	conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
	logging.Infof("migrateContactPostsCheckConstraint: rebuilt contact_posts with ticket types")
}

// migrateContactPostsLostFound extends the CHECK constraint to include lost_item / found_item.
func migrateContactPostsLostFound() {
	var schema string
	if err := db.QueryRow(
		"SELECT sql FROM sqlite_master WHERE type='table' AND name='contact_posts'",
	).Scan(&schema); err != nil || strings.Contains(schema, "lost_item") {
		return
	}

	conn, err := db.Conn(context.Background())
	if err != nil {
		logging.Errorf("migrateContactPostsLostFound: get conn: %v", err)
		return
	}
	defer conn.Close()
	if _, err = conn.ExecContext(context.Background(), "PRAGMA foreign_keys=OFF"); err != nil {
		logging.Errorf("migrateContactPostsLostFound: pragma off: %v", err)
		return
	}
	tx, err := conn.BeginTx(context.Background(), nil)
	if err != nil {
		conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
		logging.Errorf("migrateContactPostsLostFound: begin: %v", err)
		return
	}
	stmts := []string{
		`CREATE TABLE contact_posts_v3 (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			event_id INTEGER NOT NULL,
			type TEXT NOT NULL CHECK(type IN ('ride_offer','ride_request','sleep_offer','sleep_request','ticket_offer','ticket_request','lost_item','found_item')),
			city TEXT NOT NULL,
			persons INTEGER NOT NULL DEFAULT 1,
			message TEXT DEFAULT '',
			nickname TEXT NOT NULL,
			email TEXT NOT NULL DEFAULT '',
			telegram_username TEXT,
			poster_telegram_chat_id TEXT,
			email_verified INTEGER DEFAULT 0,
			manage_token TEXT UNIQUE,
			user_id INTEGER REFERENCES users(id),
			expires_at INTEGER NOT NULL,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE
		)`,
		`INSERT INTO contact_posts_v3 SELECT id,event_id,type,city,persons,message,nickname,email,
			COALESCE(telegram_username,NULL),COALESCE(poster_telegram_chat_id,NULL),
			email_verified,manage_token,user_id,expires_at,created_at FROM contact_posts`,
		`DROP TABLE contact_posts`,
		`ALTER TABLE contact_posts_v3 RENAME TO contact_posts`,
		`CREATE INDEX IF NOT EXISTS idx_contact_posts_event_id ON contact_posts(event_id)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_contact_posts_manage_token ON contact_posts(manage_token)`,
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(context.Background(), stmt); err != nil {
			tx.Rollback()
			conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
			logging.Errorf("migrateContactPostsLostFound: %v", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		logging.Errorf("migrateContactPostsLostFound: commit: %v", err)
	}
	conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
	logging.Infof("migrateContactPostsLostFound: added lost_item/found_item types")
}

// migrateUsersDropUsername rebuilds the users table to replace username with display_name.
// Existing usernames are copied into display_name. Returns immediately if username column
// is already gone.
func migrateUsersDropUsername() {
	var schema string
	if err := db.QueryRow(
		"SELECT sql FROM sqlite_master WHERE type='table' AND name='users'",
	).Scan(&schema); err != nil || !strings.Contains(schema, "username") {
		return
	}

	conn, err := db.Conn(context.Background())
	if err != nil {
		logging.Errorf("migrateUsersDropUsername: get conn: %v", err)
		return
	}
	defer conn.Close()
	if _, err = conn.ExecContext(context.Background(), "PRAGMA foreign_keys=OFF"); err != nil {
		logging.Errorf("migrateUsersDropUsername: pragma off: %v", err)
		return
	}
	tx, err := conn.BeginTx(context.Background(), nil)
	if err != nil {
		conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
		logging.Errorf("migrateUsersDropUsername: begin: %v", err)
		return
	}
	stmts := []string{
		`CREATE TABLE users_v2 (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			email TEXT UNIQUE NOT NULL,
			display_name TEXT,
			password_hash TEXT NOT NULL DEFAULT '',
			role TEXT DEFAULT 'user' CHECK(role IN ('admin', 'user', 'publisher', 'viewer')),
			telegram TEXT,
			matrix TEXT,
			email_verified INTEGER DEFAULT 0,
			telegram_verified INTEGER DEFAULT 0,
			matrix_verified INTEGER DEFAULT 0,
			disabled INTEGER DEFAULT 0,
			failed_login_count INTEGER DEFAULT 0,
			failed_login_since INTEGER,
			last_magic_sent_at INTEGER,
			description TEXT,
			mastodon TEXT,
			website TEXT,
			telegram_chat_id TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`INSERT INTO users_v2 (id, email, display_name, password_hash, role, telegram, matrix,
		  email_verified, telegram_verified, matrix_verified, disabled, failed_login_count,
		  failed_login_since, last_magic_sent_at, description, mastodon, website, telegram_chat_id, created_at)
		 SELECT id, email, username, password_hash, role, telegram, matrix,
		  COALESCE(email_verified,0), COALESCE(telegram_verified,0), COALESCE(matrix_verified,0),
		  COALESCE(disabled,0), COALESCE(failed_login_count,0),
		  failed_login_since, last_magic_sent_at, description, mastodon, website, telegram_chat_id, created_at
		 FROM users`,
		`DROP TABLE users`,
		`ALTER TABLE users_v2 RENAME TO users`,
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(context.Background(), stmt); err != nil {
			tx.Rollback()
			conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
			logging.Errorf("migrateUsersDropUsername: %v", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		logging.Errorf("migrateUsersDropUsername: commit: %v", err)
	}
	conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
	logging.Infof("migrateUsersDropUsername: replaced username with display_name (backfilled from existing usernames)")
}

// migrateInviteLinksRole rebuilds invite_links to add a CHECK constraint on
// the role column, matching the constraint already present on users.role.
func migrateInviteLinksRole() {
	var schema string
	if err := db.QueryRow(
		"SELECT sql FROM sqlite_master WHERE type='table' AND name='invite_links'",
	).Scan(&schema); err != nil || strings.Contains(schema, "role IN ('admin'") {
		return
	}

	conn, err := db.Conn(context.Background())
	if err != nil {
		logging.Errorf("migrateInviteLinksRole: get conn: %v", err)
		return
	}
	defer conn.Close()

	if _, err = conn.ExecContext(context.Background(), "PRAGMA foreign_keys=OFF"); err != nil {
		logging.Errorf("migrateInviteLinksRole: pragma off: %v", err)
		return
	}

	tx, err := conn.BeginTx(context.Background(), nil)
	if err != nil {
		conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
		logging.Errorf("migrateInviteLinksRole: begin: %v", err)
		return
	}

	stmts := []string{
		`CREATE TABLE invite_links_v2 (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			token TEXT UNIQUE NOT NULL,
			created_by INTEGER NOT NULL,
			role TEXT NOT NULL DEFAULT 'user' CHECK(role IN ('admin', 'user', 'publisher', 'viewer')),
			org_id INTEGER,
			expires_at INTEGER NOT NULL,
			used_at INTEGER,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY (created_by) REFERENCES users(id) ON DELETE CASCADE,
			FOREIGN KEY (org_id) REFERENCES organizations(id) ON DELETE SET NULL
		)`,
		`INSERT INTO invite_links_v2
			SELECT id, token, created_by, role, org_id, expires_at, used_at, created_at
			FROM invite_links`,
		`DROP TABLE invite_links`,
		`ALTER TABLE invite_links_v2 RENAME TO invite_links`,
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(context.Background(), stmt); err != nil {
			tx.Rollback()
			conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
			logging.Errorf("migrateInviteLinksRole: %v", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		logging.Errorf("migrateInviteLinksRole: commit: %v", err)
	}
	conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
	logging.Infof("migrateInviteLinksRole: added CHECK constraint on role")
}

// migrateEventsFK adds FOREIGN KEY constraints on organization_id and
// fetch_source_id to the events table (SQLite requires a full table rebuild).
func migrateEventsFK() {
	var schema string
	if err := db.QueryRow(
		"SELECT sql FROM sqlite_master WHERE type='table' AND name='events'",
	).Scan(&schema); err != nil || strings.Contains(schema, "FOREIGN KEY (organization_id)") {
		return
	}

	conn, err := db.Conn(context.Background())
	if err != nil {
		logging.Errorf("migrateEventsFK: get conn: %v", err)
		return
	}
	defer conn.Close()

	if _, err = conn.ExecContext(context.Background(), "PRAGMA foreign_keys=OFF"); err != nil {
		logging.Errorf("migrateEventsFK: pragma off: %v", err)
		return
	}

	tx, err := conn.BeginTx(context.Background(), nil)
	if err != nil {
		conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
		logging.Errorf("migrateEventsFK: begin: %v", err)
		return
	}

	stmts := []string{
		`CREATE TABLE events_v2 (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			uid TEXT UNIQUE,
			title TEXT NOT NULL,
			description TEXT,
			start_time INTEGER NOT NULL,
			end_time INTEGER NOT NULL,
			location_id INTEGER,
			organization_id INTEGER,
			has_ball INTEGER DEFAULT 0,
			has_workshop INTEGER DEFAULT 0,
			has_festival INTEGER DEFAULT 0,
			is_cancelled INTEGER DEFAULT 0,
			is_published INTEGER DEFAULT 0,
			short_code TEXT UNIQUE,
			url TEXT,
			source TEXT,
			source_last_modified INTEGER,
			pricing TEXT,
			workshop_difficulty TEXT DEFAULT '',
			booking_url TEXT DEFAULT '',
			availability TEXT DEFAULT '',
			tickets_total INTEGER DEFAULT 0,
			booking_enabled INTEGER DEFAULT 0,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			changed_at INTEGER,
			changed_by TEXT DEFAULT '',
			fetch_source_id INTEGER,
			suggester_email TEXT DEFAULT '',
			suggestion_token TEXT,
			FOREIGN KEY (location_id)     REFERENCES locations(id),
			FOREIGN KEY (organization_id) REFERENCES organizations(id) ON DELETE SET NULL,
			FOREIGN KEY (fetch_source_id) REFERENCES fetch_sources(id) ON DELETE SET NULL
		)`,
		`INSERT INTO events_v2
			SELECT id, uid, title, description, start_time, end_time, location_id, organization_id,
				has_ball, has_workshop, has_festival, is_cancelled, is_published, short_code,
				url, source, source_last_modified, pricing, workshop_difficulty, booking_url,
				availability, tickets_total, booking_enabled, created_at, changed_at, changed_by,
				fetch_source_id, suggester_email, suggestion_token FROM events`,
		`DROP TABLE events`,
		`ALTER TABLE events_v2 RENAME TO events`,
		`CREATE INDEX IF NOT EXISTS idx_events_url             ON events(url) WHERE url IS NOT NULL`,
		`CREATE INDEX IF NOT EXISTS idx_events_published_start ON events(is_published, start_time)`,
		`CREATE INDEX IF NOT EXISTS idx_events_title_location  ON events(title, location_id)`,
		`CREATE INDEX IF NOT EXISTS idx_events_location_id     ON events(location_id)`,
		`CREATE INDEX IF NOT EXISTS idx_events_organization_id ON events(organization_id) WHERE organization_id IS NOT NULL`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_events_uid ON events(uid) WHERE uid IS NOT NULL`,
		`CREATE INDEX IF NOT EXISTS idx_events_end_time        ON events(end_time)`,
		`CREATE INDEX IF NOT EXISTS idx_events_created_at      ON events(created_at)`,
		`CREATE INDEX IF NOT EXISTS idx_events_suggestion_token ON events(suggestion_token)`,
		`CREATE INDEX IF NOT EXISTS idx_events_time_range      ON events(start_time, end_time)`,
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(context.Background(), stmt); err != nil {
			tx.Rollback()
			conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
			logging.Errorf("migrateEventsFK: %v", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		logging.Errorf("migrateEventsFK: commit: %v", err)
	}
	conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
	logging.Infof("migrateEventsFK: added FK constraints on organization_id and fetch_source_id")
}

func migrateDB() {
	// #2189: an instance with the legacy schema_migrations table (no version
	// column) can't record versions, so every block below ran at every start.
	// Note the versions this run goes through; the table is converted at the
	// end, once they all ran.
	legacyMigrations := schemaMigrationsLegacy()
	var seenVersions []int
	applied := func(v int) bool {
		seenVersions = append(seenVersions, v)
		var c int
		db.QueryRow("SELECT COUNT(*) FROM schema_migrations WHERE version=?", v).Scan(&c)
		return c > 0
	}
	mark := func(v int) {
		db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(?)", v)
	}

	// v1: all legacy migrations. Each ALTER TABLE silently fails when the column
	// already exists, so re-running the block on an existing instance is harmless.
	// createTables() marks v1 applied on fresh installs, so this block is skipped.
	if !applied(1) {
		db.Exec("ALTER TABLE events ADD COLUMN organization_id INTEGER")
		db.Exec("ALTER TABLE events ADD COLUMN source TEXT")
		db.Exec("ALTER TABLE users ADD COLUMN telegram TEXT")
		db.Exec("ALTER TABLE users ADD COLUMN matrix TEXT")
		db.Exec("ALTER TABLE users ADD COLUMN email_verified INTEGER DEFAULT 0")
		db.Exec("ALTER TABLE users ADD COLUMN telegram_verified INTEGER DEFAULT 0")
		db.Exec("ALTER TABLE users ADD COLUMN matrix_verified INTEGER DEFAULT 0")
		db.Exec("ALTER TABLE locations ADD COLUMN organization_id INTEGER")
		db.Exec("ALTER TABLE locations ADD COLUMN short_name TEXT")
		db.Exec("ALTER TABLE musicians ADD COLUMN short_name TEXT")
		db.Exec("ALTER TABLE events ADD COLUMN uid TEXT")
		db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_events_uid ON events(uid) WHERE uid IS NOT NULL")
		db.Exec("ALTER TABLE api_keys ADD COLUMN expires_at DATETIME")
		db.Exec("ALTER TABLE users ADD COLUMN disabled INTEGER DEFAULT 0")
		db.Exec("ALTER TABLE users ADD COLUMN failed_login_count INTEGER DEFAULT 0")
		db.Exec("ALTER TABLE users ADD COLUMN failed_login_since DATETIME")
		db.Exec("ALTER TABLE tokens ADD COLUMN user_agent TEXT")
		db.Exec("ALTER TABLE tokens ADD COLUMN ip TEXT")
		db.Exec("ALTER TABLE tokens ADD COLUMN fingerprint TEXT")
		db.Exec("ALTER TABLE tokens ADD COLUMN last_seen_at DATETIME")
		db.Exec("ALTER TABLE events ADD COLUMN url TEXT")
		db.Exec("CREATE INDEX IF NOT EXISTS idx_events_url ON events(url) WHERE url IS NOT NULL")
		db.Exec("ALTER TABLE events ADD COLUMN source_last_modified INTEGER")
		db.Exec("ALTER TABLE events ADD COLUMN is_cancelled INTEGER DEFAULT 0")
		db.Exec("ALTER TABLE users ADD COLUMN last_magic_sent_at DATETIME")
		db.Exec("ALTER TABLE users ADD COLUMN description TEXT")
		db.Exec("ALTER TABLE users ADD COLUMN mastodon TEXT")
		db.Exec("ALTER TABLE users ADD COLUMN website TEXT")
		db.Exec(`CREATE TABLE IF NOT EXISTS magic_login_tokens (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		token TEXT UNIQUE NOT NULL,
		user_id INTEGER NOT NULL,
		expires_at DATETIME NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
	)`)
		db.Exec("ALTER TABLE events ADD COLUMN pricing TEXT")
		db.Exec("ALTER TABLE events ADD COLUMN has_festival INTEGER DEFAULT 0")
		db.Exec("ALTER TABLE musicians ADD COLUMN description TEXT")
		db.Exec("ALTER TABLE musicians ADD COLUMN mbid TEXT")
		db.Exec("ALTER TABLE musicians ADD COLUMN mastodon TEXT")
		db.Exec("ALTER TABLE musicians ADD COLUMN instagram TEXT")
		db.Exec("ALTER TABLE musicians ADD COLUMN facebook TEXT")
		db.Exec("ALTER TABLE musicians ADD COLUMN soundcloud TEXT")
		db.Exec("ALTER TABLE timetable_entries ADD COLUMN description TEXT")
		db.Exec(`CREATE TABLE IF NOT EXISTS event_locations (
		event_id INTEGER NOT NULL,
		location_id INTEGER NOT NULL,
		PRIMARY KEY (event_id, location_id),
		FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE,
		FOREIGN KEY (location_id) REFERENCES locations(id) ON DELETE CASCADE
	)`)
		db.Exec("ALTER TABLE locations ADD COLUMN country TEXT")
		db.Exec(`CREATE TABLE IF NOT EXISTS event_musicians (
		event_id INTEGER NOT NULL,
		musician_id INTEGER NOT NULL,
		PRIMARY KEY (event_id, musician_id),
		FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE,
		FOREIGN KEY (musician_id) REFERENCES musicians(id) ON DELETE CASCADE
	)`)
		// Remove tables and columns that are no longer part of the schema.
		db.Exec("DROP TABLE IF EXISTS posts")
		db.Exec("DROP TABLE IF EXISTS threads")
		db.Exec("DROP TABLE IF EXISTS bookings")
		db.Exec("ALTER TABLE events DROP COLUMN capacity")                                                                      // no-op if already absent
		db.Exec("ALTER TABLE fetch_sources ADD COLUMN organization_id INTEGER REFERENCES organizations(id) ON DELETE SET NULL") // no-op if already present
		db.Exec("ALTER TABLE fetch_sources ADD COLUMN dance_ids TEXT DEFAULT '[]'")                                             // no-op if already present
		db.Exec("ALTER TABLE organizations ADD COLUMN actor_name TEXT")
		db.Exec("ALTER TABLE organizations ADD COLUMN website TEXT")
		db.Exec("ALTER TABLE organizations ADD COLUMN instagram TEXT")
		db.Exec("ALTER TABLE organizations ADD COLUMN mastodon TEXT")
		db.Exec("ALTER TABLE organizations ADD COLUMN facebook TEXT")
		db.Exec("ALTER TABLE organizations ADD COLUMN contact_email TEXT")
		db.Exec("ALTER TABLE events ADD COLUMN workshop_difficulty TEXT DEFAULT ''")
		db.Exec("ALTER TABLE events ADD COLUMN booking_url TEXT DEFAULT ''")
		migrateUsersRoles()
		db.Exec(`CREATE TABLE IF NOT EXISTS verification_tokens (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		token TEXT UNIQUE NOT NULL,
		user_id INTEGER NOT NULL,
		channel TEXT NOT NULL,
		expires_at DATETIME NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
	)`)
		db.Exec("ALTER TABLE users ADD COLUMN telegram_chat_id TEXT")
		db.Exec(`CREATE TABLE IF NOT EXISTS contact_posts (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		event_id INTEGER NOT NULL,
		type TEXT NOT NULL CHECK(type IN ('ride_offer','ride_request','sleep_offer','sleep_request','ticket_offer','ticket_request')),
		city TEXT NOT NULL,
		persons INTEGER NOT NULL DEFAULT 1,
		message TEXT DEFAULT '',
		nickname TEXT NOT NULL,
		email TEXT NOT NULL DEFAULT '',
		telegram_username TEXT,
		email_verified INTEGER DEFAULT 0,
		verify_token TEXT UNIQUE,
		delete_token TEXT UNIQUE,
		expires_at DATETIME NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE
	)`)
		db.Exec("CREATE INDEX IF NOT EXISTS idx_contact_posts_event_id ON contact_posts(event_id)")
		db.Exec("ALTER TABLE events ADD COLUMN availability TEXT DEFAULT ''")
		db.Exec("ALTER TABLE events ADD COLUMN tickets_total INTEGER DEFAULT 0")
		db.Exec("ALTER TABLE events ADD COLUMN booking_enabled INTEGER DEFAULT 0")
		db.Exec(`CREATE TABLE IF NOT EXISTS bookings (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		event_id INTEGER NOT NULL,
		name TEXT NOT NULL,
		email TEXT NOT NULL,
		persons INTEGER NOT NULL DEFAULT 1,
		message TEXT DEFAULT '',
		status TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','confirmed','approved','checked_in','cancelled')),
		verify_token TEXT UNIQUE,
		qr_token TEXT UNIQUE,
		expires_at DATETIME NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE
	)`)
		db.Exec("CREATE INDEX IF NOT EXISTS idx_bookings_event_id ON bookings(event_id)")
		db.Exec("ALTER TABLE bookings ADD COLUMN lang TEXT NOT NULL DEFAULT ''")
		db.Exec("ALTER TABLE musicians ADD COLUMN wikidata_id TEXT")
		db.Exec("ALTER TABLE musicians ADD COLUMN country TEXT")
		db.Exec("ALTER TABLE musicians ADD COLUMN begin_year INTEGER")
		db.Exec("ALTER TABLE musicians ADD COLUMN biography TEXT")
		db.Exec("ALTER TABLE musicians ADD COLUMN members_json TEXT")
		db.Exec("ALTER TABLE musicians ADD COLUMN albums_json TEXT")
		db.Exec("ALTER TABLE musicians ADD COLUMN discogs_id TEXT")
		db.Exec("ALTER TABLE musicians ADD COLUMN spotify TEXT")
		db.Exec("ALTER TABLE musicians ADD COLUMN deezer TEXT")
		db.Exec("ALTER TABLE musicians ADD COLUMN genre TEXT")
		db.Exec("CREATE INDEX IF NOT EXISTS idx_event_musicians_musician_id ON event_musicians(musician_id)")
		db.Exec("CREATE INDEX IF NOT EXISTS idx_events_organization_id ON events(organization_id) WHERE organization_id IS NOT NULL")
		db.Exec("CREATE INDEX IF NOT EXISTS idx_events_end_time ON events(end_time)")
		db.Exec(`CREATE TABLE IF NOT EXISTS dances (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT UNIQUE NOT NULL
	)`)
		db.Exec(`CREATE TABLE IF NOT EXISTS event_dances (
		event_id INTEGER NOT NULL,
		dance_id INTEGER NOT NULL,
		PRIMARY KEY (event_id, dance_id),
		FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE,
		FOREIGN KEY (dance_id) REFERENCES dances(id) ON DELETE CASCADE
	)`)
		db.Exec(`CREATE TABLE IF NOT EXISTS event_tags (
		event_id INTEGER NOT NULL,
		tag TEXT NOT NULL,
		PRIMARY KEY (event_id, tag),
		FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE
	)`)
		db.Exec("CREATE INDEX IF NOT EXISTS idx_event_tags_tag ON event_tags(tag, event_id)")
		db.Exec(`INSERT OR IGNORE INTO event_tags (event_id, tag)
		SELECT e.id, j.value FROM events e, json_each(e.tags) j WHERE j.value != ''`)
		for _, name := range []string{"balfolk", "bretonic", "swedish", "occitan", "balkan", "israelic", "tango", "forro", "salsa", "social dance"} {
			db.Exec("INSERT OR IGNORE INTO dances (name) VALUES (?)", name)
		}
		db.Exec(`CREATE TABLE IF NOT EXISTS fetch_source_dances (
		fetch_source_id INTEGER NOT NULL,
		dance_id INTEGER NOT NULL,
		PRIMARY KEY (fetch_source_id, dance_id),
		FOREIGN KEY (fetch_source_id) REFERENCES fetch_sources(id) ON DELETE CASCADE,
		FOREIGN KEY (dance_id) REFERENCES dances(id) ON DELETE CASCADE
	)`)
		db.Exec(`INSERT OR IGNORE INTO fetch_source_dances (fetch_source_id, dance_id)
		SELECT fs.id, CAST(j.value AS INTEGER)
		FROM fetch_sources fs, json_each(COALESCE(fs.dance_ids,'[]')) j
		JOIN dances d ON d.id = CAST(j.value AS INTEGER)
		WHERE fs.dance_ids IS NOT NULL AND fs.dance_ids != '[]'`)
		migrateLocationsLatLng()
		db.Exec("ALTER TABLE events ADD COLUMN changed_at INTEGER")
		db.Exec("ALTER TABLE events ADD COLUMN changed_by TEXT DEFAULT ''")
		db.Exec("ALTER TABLE events ADD COLUMN fetch_source_id INTEGER REFERENCES fetch_sources(id) ON DELETE SET NULL")
		db.Exec(`CREATE TABLE IF NOT EXISTS location_organizations (
		location_id INTEGER NOT NULL,
		organization_id INTEGER NOT NULL,
		PRIMARY KEY (location_id, organization_id),
		FOREIGN KEY (location_id) REFERENCES locations(id) ON DELETE CASCADE,
		FOREIGN KEY (organization_id) REFERENCES organizations(id) ON DELETE CASCADE
	)`)
		db.Exec(`INSERT OR IGNORE INTO location_organizations (location_id, organization_id)
		SELECT id, organization_id FROM locations WHERE organization_id IS NOT NULL`)
		// Drop stale columns now superseded by join tables. Errors are silently
		// ignored (column already gone, or SQLite < 3.35 — neither is harmful).
		db.Exec("ALTER TABLE locations DROP COLUMN organization_id")
		db.Exec("ALTER TABLE fetch_sources DROP COLUMN dance_ids")
		// Indexes missing from earlier migrations
		db.Exec("CREATE INDEX IF NOT EXISTS idx_org_members_user_id ON organization_members(user_id)")
		db.Exec("CREATE INDEX IF NOT EXISTS idx_location_organizations_org_id ON location_organizations(organization_id)")
		db.Exec("CREATE INDEX IF NOT EXISTS idx_locations_town ON locations(town)")
		db.Exec("ALTER TABLE fetch_sources ADD COLUMN last_result TEXT") // no-op if already present
		db.Exec("ALTER TABLE contact_posts ADD COLUMN telegram_username TEXT")
		db.Exec("ALTER TABLE contact_posts ADD COLUMN poster_telegram_chat_id TEXT")
		db.Exec(`CREATE TABLE IF NOT EXISTS contact_requests (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		post_id INTEGER NOT NULL,
		sender_email TEXT NOT NULL DEFAULT '',
		sender_telegram TEXT NOT NULL DEFAULT '',
		message TEXT NOT NULL,
		verify_token TEXT UNIQUE,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		expires_at INTEGER NOT NULL,
		FOREIGN KEY (post_id) REFERENCES contact_posts(id) ON DELETE CASCADE
	)`)
		migrateContactPostsCheckConstraint()
		db.Exec("ALTER TABLE timetable_entries ADD COLUMN musician_id INTEGER REFERENCES musicians(id) ON DELETE SET NULL")
		db.Exec("CREATE INDEX IF NOT EXISTS idx_events_created_at ON events(created_at)")
		db.Exec("ALTER TABLE events ADD COLUMN suggester_email TEXT DEFAULT ''")
		db.Exec("ALTER TABLE events ADD COLUMN suggestion_token TEXT")
		db.Exec("CREATE INDEX IF NOT EXISTS idx_events_suggestion_token ON events(suggestion_token)")
		db.Exec(`CREATE TABLE IF NOT EXISTS pending_registrations (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		verification_token TEXT UNIQUE NOT NULL,
		approval_token     TEXT UNIQUE NOT NULL,
		username           TEXT NOT NULL,
		email              TEXT NOT NULL,
		password_hash      TEXT NOT NULL,
		reg_type           TEXT NOT NULL CHECK(reg_type IN ('join_org','new_org')),
		org_id             INTEGER,
		org_name           TEXT DEFAULT '',
		org_description    TEXT DEFAULT '',
		org_website        TEXT DEFAULT '',
		org_contact_email  TEXT DEFAULT '',
		org_actor_name     TEXT DEFAULT '',
		verification_channel TEXT NOT NULL CHECK(verification_channel IN ('email','telegram','none')),
		telegram           TEXT DEFAULT '',
		telegram_chat_id   TEXT DEFAULT '',
		verified           INTEGER DEFAULT 0,
		created_at         DATETIME DEFAULT CURRENT_TIMESTAMP,
		expires_at         INTEGER NOT NULL,
		FOREIGN KEY (org_id) REFERENCES organizations(id) ON DELETE CASCADE
	)`)
		// Drop indexes made redundant by UNIQUE constraints or composite-PK leading-column coverage.
		db.Exec("DROP INDEX IF EXISTS idx_verification_tokens_token")
		db.Exec("DROP INDEX IF EXISTS idx_magic_login_tokens_token")
		db.Exec("DROP INDEX IF EXISTS idx_invite_links_token")
		db.Exec("DROP INDEX IF EXISTS idx_contact_posts_verify_token")
		db.Exec("DROP INDEX IF EXISTS idx_contact_requests_verify_token")
		db.Exec("DROP INDEX IF EXISTS idx_bookings_verify_token")
		db.Exec("DROP INDEX IF EXISTS idx_bookings_qr_token")
		db.Exec("DROP INDEX IF EXISTS idx_event_locations_event_id")
		db.Exec("DROP INDEX IF EXISTS idx_event_musicians_event_id")
		db.Exec("DROP INDEX IF EXISTS idx_event_dances_event_id")
		db.Exec("DROP INDEX IF EXISTS idx_fetch_source_dances_source_id")
		db.Exec("DROP INDEX IF EXISTS idx_pending_reg_verification_token")
		db.Exec("DROP INDEX IF EXISTS idx_pending_reg_approval_token")
		// #192: composite index for time-range queries.
		db.Exec("CREATE INDEX IF NOT EXISTS idx_events_time_range ON events(start_time, end_time)")
		// #193: convert expires_at and other timestamp fields from RFC3339 text to unix epoch integer.
		// strftime('%s', ...) understands ISO 8601 / RFC3339 format; typeof()='text' guards are
		// idempotent — rows already stored as integers are left unchanged.
		db.Exec("UPDATE tokens SET expires_at = CAST(strftime('%s', expires_at) AS INTEGER) WHERE typeof(expires_at) = 'text'")
		db.Exec("UPDATE tokens SET last_seen_at = CAST(strftime('%s', last_seen_at) AS INTEGER) WHERE last_seen_at IS NOT NULL AND typeof(last_seen_at) = 'text'")
		db.Exec("UPDATE verification_tokens SET expires_at = CAST(strftime('%s', expires_at) AS INTEGER) WHERE typeof(expires_at) = 'text'")
		db.Exec("UPDATE magic_login_tokens SET expires_at = CAST(strftime('%s', expires_at) AS INTEGER) WHERE typeof(expires_at) = 'text'")
		db.Exec("UPDATE invite_links SET expires_at = CAST(strftime('%s', expires_at) AS INTEGER) WHERE typeof(expires_at) = 'text'")
		db.Exec("UPDATE invite_links SET used_at = CAST(strftime('%s', used_at) AS INTEGER) WHERE used_at IS NOT NULL AND typeof(used_at) = 'text'")
		db.Exec("UPDATE api_keys SET expires_at = CAST(strftime('%s', expires_at) AS INTEGER) WHERE expires_at IS NOT NULL AND typeof(expires_at) = 'text'")
		db.Exec("UPDATE contact_posts SET expires_at = CAST(strftime('%s', expires_at) AS INTEGER) WHERE typeof(expires_at) = 'text'")
		db.Exec("UPDATE contact_requests SET expires_at = CAST(strftime('%s', expires_at) AS INTEGER) WHERE typeof(expires_at) = 'text'")
		db.Exec("UPDATE bookings SET expires_at = CAST(strftime('%s', expires_at) AS INTEGER) WHERE typeof(expires_at) = 'text'")
		db.Exec("UPDATE pending_registrations SET expires_at = CAST(strftime('%s', expires_at) AS INTEGER) WHERE typeof(expires_at) = 'text'")
		db.Exec("UPDATE fetch_sources SET last_fetched_at = CAST(strftime('%s', last_fetched_at) AS INTEGER) WHERE last_fetched_at IS NOT NULL AND typeof(last_fetched_at) = 'text'")
		db.Exec("UPDATE users SET failed_login_since = CAST(strftime('%s', failed_login_since) AS INTEGER) WHERE failed_login_since IS NOT NULL AND typeof(failed_login_since) = 'text'")
		db.Exec("UPDATE users SET last_magic_sent_at = CAST(strftime('%s', last_magic_sent_at) AS INTEGER) WHERE last_magic_sent_at IS NOT NULL AND typeof(last_magic_sent_at) = 'text'")
		// #195: drop legacy events.tags column; event_tags join table is the source of truth.
		db.Exec("ALTER TABLE events DROP COLUMN tags")
		// #208: canonical tags vocabulary table.
		db.Exec(`CREATE TABLE IF NOT EXISTS tags (
		slug     TEXT PRIMARY KEY,
		name     TEXT NOT NULL,
		category TEXT NOT NULL CHECK(category IN ('format','level','type'))
	)`)
		// Seeding moved to seedDefaultTags() (#1173, called unconditionally
		// near the end of this function) — it upserts from tags.yaml, so an
		// old DB applying v1 for the first time here still ends up with the
		// current vocabulary (plus emoji/home_group/color/sort_order, which
		// this table didn't have columns for yet at the time v1 was written).
		// #209: remap free-text event_tags rows to canonical slugs; delete the rest.
		// OR IGNORE skips rows where the rename would duplicate an existing (event_id, slug) pair.
		db.Exec("UPDATE OR IGNORE event_tags SET tag = 'bal-folk'     WHERE lower(tag) IN ('balfolk','bal folk','bal-folk','bal folk festival')")
		db.Exec("UPDATE OR IGNORE event_tags SET tag = 'fest-noz'     WHERE lower(tag) IN ('fest noz','fest-noz','festnoz','dañserlà')")
		db.Exec("UPDATE OR IGNORE event_tags SET tag = 'session'      WHERE lower(tag) = 'session'")
		db.Exec("UPDATE OR IGNORE event_tags SET tag = 'concert'      WHERE lower(tag) IN ('konzert','concert')")
		db.Exec("UPDATE OR IGNORE event_tags SET tag = 'festival'     WHERE lower(tag) = 'festival'")
		db.Exec("UPDATE OR IGNORE event_tags SET tag = 'open-air'     WHERE lower(tag) IN ('open air','open-air','open air bal folk')")
		db.Exec("UPDATE OR IGNORE event_tags SET tag = 'ball'         WHERE lower(tag) = 'ball'")
		db.Exec("UPDATE OR IGNORE event_tags SET tag = 'workshop'     WHERE lower(tag) IN ('workshop','tanzworkshops','workshops','lernabend/-nachmittag')")
		db.Exec("UPDATE OR IGNORE event_tags SET tag = 'music-course' WHERE lower(tag) IN ('musikkurs','musikerkurs','instrumenten-workshops','music course')")
		db.Exec("DELETE FROM event_tags WHERE tag NOT IN (SELECT slug FROM tags)")
		// #196: add FK constraints on events.organization_id and fetch_source_id.
		migrateEventsFK()
		// #197: add CHECK constraint on invite_links.role.
		migrateInviteLinksRole()
		// #213: add country_code and region to locations.
		db.Exec("ALTER TABLE locations ADD COLUMN country_code TEXT")
		db.Exec("ALTER TABLE locations ADD COLUMN region TEXT")
		// #215: add osm_id and osm_type to locations.
		db.Exec("ALTER TABLE locations ADD COLUMN osm_id INTEGER")
		db.Exec("ALTER TABLE locations ADD COLUMN osm_type TEXT")
		db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_locations_osm ON locations(osm_type, osm_id) WHERE osm_id IS NOT NULL")
		// #221: move music-course and workshop from type→format; remove ball tag.
		db.Exec("UPDATE tags SET category = 'format' WHERE slug IN ('music-course', 'workshop')")
		db.Exec("DELETE FROM event_tags WHERE tag = 'ball'")
		db.Exec("DELETE FROM tags WHERE slug = 'ball'")
		// #214: normalize free-text country to ISO 3166-1 alpha-2.
		for _, row := range []struct{ code, country string }{
			{"AD", "Andorra"},
			{"AT", "Austria"}, {"AT", "Österreich"}, {"AT", "Oesterreich"},
			{"BE", "Belgium"}, {"BE", "Belgique"}, {"BE", "België"},
			{"CH", "Switzerland"}, {"CH", "Schweiz"}, {"CH", "Suisse"}, {"CH", "Svizzera"},
			{"CZ", "Czech Republic"}, {"CZ", "Czechia"}, {"CZ", "Tschechien"},
			{"DE", "Germany"}, {"DE", "Deutschland"}, {"DE", "germany"}, {"DE", "de"},
			{"DK", "Denmark"}, {"DK", "Dänemark"}, {"DK", "Danmark"},
			{"ES", "Spain"}, {"ES", "España"}, {"ES", "Spanien"},
			{"FI", "Finland"}, {"FI", "Finnland"},
			{"FR", "France"}, {"FR", "france"}, {"FR", "fr"},
			{"GB", "United Kingdom"}, {"GB", "UK"}, {"GB", "Great Britain"},
			{"HR", "Croatia"}, {"HR", "Kroatien"},
			{"HU", "Hungary"}, {"HU", "Ungarn"}, {"HU", "Magyarország"},
			{"IE", "Ireland"}, {"IE", "Irland"},
			{"IT", "Italy"}, {"IT", "Italien"}, {"IT", "Italia"},
			{"LU", "Luxembourg"}, {"LU", "Luxemburg"},
			{"NL", "Netherlands"}, {"NL", "Niederlande"}, {"NL", "Nederland"},
			{"NO", "Norway"}, {"NO", "Norwegen"}, {"NO", "Norge"},
			{"PL", "Poland"}, {"PL", "Polen"},
			{"PT", "Portugal"},
			{"RO", "Romania"}, {"RO", "Rumänien"},
			{"SE", "Sweden"}, {"SE", "Schweden"}, {"SE", "Sverige"},
			{"SI", "Slovenia"}, {"SI", "Slowenien"},
			{"SK", "Slovakia"}, {"SK", "Slowakei"},
			{"US", "United States"}, {"US", "USA"},
		} {
			db.Exec("UPDATE locations SET country_code = ? WHERE country_code IS NULL AND country = ?", row.code, row.country)
		}
		// #229: food and drink availability fields.
		db.Exec("ALTER TABLE events ADD COLUMN food TEXT DEFAULT ''")
		db.Exec("ALTER TABLE events ADD COLUMN drink TEXT DEFAULT ''")
		// #248: backfill bal-folk tag for events with has_ball=1 that lost it when ball tag was deleted.
		db.Exec("INSERT OR IGNORE INTO event_tags (event_id, tag) SELECT id, 'bal-folk' FROM events WHERE has_ball = 1")
		// #342: template integration for fetch sources.
		db.Exec("ALTER TABLE fetch_sources ADD COLUMN template_id INTEGER REFERENCES event_templates(id) ON DELETE SET NULL")
		db.Exec("ALTER TABLE fetch_sources ADD COLUMN template_mode TEXT NOT NULL DEFAULT ''")
		// #366: per-org and per-location markdown notes.
		db.Exec("ALTER TABLE organizations ADD COLUMN notes_md TEXT")
		db.Exec("ALTER TABLE locations ADD COLUMN notes_md TEXT")
		// #367-370: location accessibility flags (replaced by attributes JSON in next migration).
		db.Exec("ALTER TABLE locations ADD COLUMN wheelchair_accessible INTEGER NOT NULL DEFAULT 0")
		db.Exec("ALTER TABLE locations ADD COLUMN hearing_loop INTEGER NOT NULL DEFAULT 0")
		db.Exec("ALTER TABLE locations ADD COLUMN visual_support INTEGER NOT NULL DEFAULT 0")
		// attributes JSON replaces individual boolean columns on locations; events get overrides.
		db.Exec("ALTER TABLE locations ADD COLUMN attributes TEXT")
		db.Exec("ALTER TABLE events ADD COLUMN attributes TEXT")
		db.Exec("ALTER TABLE locations DROP COLUMN wheelchair_accessible")
		db.Exec("ALTER TABLE locations DROP COLUMN hearing_loop")
		db.Exec("ALTER TABLE locations DROP COLUMN visual_support")
		db.Exec("ALTER TABLE organizations ADD COLUMN contact_name TEXT")
		db.Exec("ALTER TABLE events ADD COLUMN contact_name TEXT")
		db.Exec("ALTER TABLE events ADD COLUMN contact_email TEXT")
		// #377: parking space tag for locations.
		db.Exec("ALTER TABLE locations ADD COLUMN parking TEXT")
		// #378: floor/ground condition for locations and events.
		db.Exec("ALTER TABLE locations ADD COLUMN floor_condition TEXT")
		db.Exec("ALTER TABLE events ADD COLUMN floor_condition TEXT")
		// Add no_street_shoes boolean field to locations
		db.Exec("ALTER TABLE locations ADD COLUMN no_street_shoes INTEGER DEFAULT 0")
		// #380: WebAuthn passkey credentials and challenge sessions.
		db.Exec(`CREATE TABLE IF NOT EXISTS webauthn_credentials (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		credential_id BLOB NOT NULL UNIQUE,
		public_key BLOB NOT NULL,
		sign_count INTEGER NOT NULL DEFAULT 0,
		aaguid BLOB,
		name TEXT NOT NULL DEFAULT 'Passkey',
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	)`)
		db.Exec(`CREATE TABLE IF NOT EXISTS webauthn_sessions (
		id TEXT PRIMARY KEY,
		data TEXT NOT NULL,
		expires_at INTEGER NOT NULL
	)`)
		// #385: user_id on contact_posts for logged-in poster association.
		db.Exec("ALTER TABLE contact_posts ADD COLUMN user_id INTEGER REFERENCES users(id)")
		// #386: replace verify_token + delete_token with a single manage_token.
		db.Exec("ALTER TABLE contact_posts ADD COLUMN manage_token TEXT")
		db.Exec("UPDATE contact_posts SET manage_token = COALESCE(delete_token, lower(hex(randomblob(16)))) WHERE manage_token IS NULL")
		db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_contact_posts_manage_token ON contact_posts(manage_token)")
		db.Exec("ALTER TABLE contact_posts DROP COLUMN verify_token")
		db.Exec("ALTER TABLE contact_posts DROP COLUMN delete_token")
		// #391: add lost_item / found_item post types; rebuild CHECK constraint if needed.
		migrateContactPostsLostFound()
		// #392: preset username/email on invite_links for registration-via-invite flow.
		db.Exec("ALTER TABLE invite_links ADD COLUMN preset_username TEXT")
		db.Exec("ALTER TABLE invite_links ADD COLUMN preset_email TEXT")
		// pending_registrations.description — motivation text shown to admin during approval.
		db.Exec("ALTER TABLE pending_registrations ADD COLUMN description TEXT DEFAULT ''")
		// Drop password_hash — no longer stored at registration time; credential setup
		// happens via the invite link after admin approval.
		db.Exec("ALTER TABLE pending_registrations DROP COLUMN password_hash")
		// #393: replace username with email identity + display_name.
		migrateUsersDropUsername()
		db.Exec("ALTER TABLE invite_links DROP COLUMN preset_username")
		db.Exec("ALTER TABLE pending_registrations DROP COLUMN username")
		// #394: changed_by_id FK on events.
		db.Exec("ALTER TABLE events ADD COLUMN changed_by_id INTEGER REFERENCES users(id)")
		db.Exec("UPDATE events SET changed_by_id = (SELECT id FROM users WHERE username = events.changed_by) WHERE changed_by IS NOT NULL AND changed_by != '' AND changed_by != 'fetch'")
		// Store authenticator flags (BackupEligible/BackupState) so FinishLogin can verify flag consistency.
		db.Exec("ALTER TABLE webauthn_credentials ADD COLUMN flags INTEGER NOT NULL DEFAULT 0")
		// #395: email Message-ID for bounce correlation; delivery_failed flag on verification tokens.
		db.Exec("ALTER TABLE verification_tokens ADD COLUMN message_id TEXT NOT NULL DEFAULT ''")
		db.Exec("ALTER TABLE verification_tokens ADD COLUMN delivery_failed INTEGER NOT NULL DEFAULT 0")
		db.Exec("ALTER TABLE pending_registrations ADD COLUMN message_id TEXT NOT NULL DEFAULT ''")
		// #398: created_by_id tracks which user created an event or musician.
		db.Exec("ALTER TABLE events ADD COLUMN created_by_id INTEGER REFERENCES users(id)")
		db.Exec("ALTER TABLE musicians ADD COLUMN created_by_id INTEGER REFERENCES users(id)")
		// #342 fix: remove the FK on fetch_sources.template_id that pointed to
		// event_templates — that table lives in web.db, not calendar.db, so the FK
		// breaks every INSERT into fetch_sources when foreign_keys=ON.
		migrateFetchSourcesDropTemplatesFK()
		// #419: store template JSON directly in fetch_sources so the importer can
		// apply it without querying event_templates (which is in web.db, not calendar.db).
		db.Exec("ALTER TABLE fetch_sources ADD COLUMN template_data TEXT")
		mark(1)
	} // end v1

	// Safety net: ensure musicians.created_by_id exists even if v1 was pre-marked
	// before this ALTER TABLE was added to the v1 block.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('musicians') WHERE name='created_by_id'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE musicians ADD COLUMN created_by_id INTEGER REFERENCES users(id)")
		}
	}
	// Safety net: ensure instructors.created_by_id exists even if v8 was
	// pre-marked before this ALTER TABLE was added to the v8 block.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('instructors') WHERE name='created_by_id'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE instructors ADD COLUMN created_by_id INTEGER REFERENCES users(id)")
		}
	}

	db.Exec("ALTER TABLE invite_links ADD COLUMN invite_type TEXT NOT NULL DEFAULT 'link'")
	db.Exec("ALTER TABLE pending_registrations ADD COLUMN org_actor_name TEXT DEFAULT ''")
	db.Exec("ALTER TABLE pending_registrations ADD COLUMN approved INTEGER DEFAULT 0")
	db.Exec("ALTER TABLE pending_registrations ADD COLUMN approved_invite_url TEXT DEFAULT ''")

	// v2: #425 email optional, discoverable passkey login.
	if !applied(2) {
		migrateUsersEmailOptional()
		// Clean up placeholder users from interrupted passkey registrations (begin without finish).
		db.Exec(`DELETE FROM users WHERE password_hash='' AND role != 'admin'
		         AND id NOT IN (SELECT user_id FROM webauthn_credentials)
		         AND id NOT IN (SELECT user_id FROM tokens)
		         AND created_at < datetime('now','-1 day')`)
		mark(2)
	}
	if !applied(3) {
		db.Exec("ALTER TABLE pending_registrations ADD COLUMN user_id INTEGER REFERENCES users(id)")
		mark(3)
	}
	// v4: #463 geohash on locations, #464 location_geohash on events,
	//     #469 wikidata/MB place ID on locations, #471 wikidata on orgs,
	//     #477 updated_at on musicians/locations/organizations.
	if !applied(4) {
		db.Exec("ALTER TABLE locations ADD COLUMN geohash TEXT")
		db.Exec("ALTER TABLE locations ADD COLUMN wikidata_id TEXT")
		db.Exec("ALTER TABLE locations ADD COLUMN mb_place_id TEXT")
		db.Exec("ALTER TABLE events ADD COLUMN location_geohash TEXT")
		db.Exec("CREATE INDEX IF NOT EXISTS idx_events_location_geohash ON events(location_geohash)")
		db.Exec("ALTER TABLE organizations ADD COLUMN wikidata_id TEXT")
		db.Exec("ALTER TABLE musicians ADD COLUMN updated_at INTEGER")
		db.Exec("ALTER TABLE locations ADD COLUMN updated_at INTEGER")
		db.Exec("ALTER TABLE organizations ADD COLUMN updated_at INTEGER")
		db.Exec("UPDATE musicians SET updated_at = strftime('%s', created_at) WHERE updated_at IS NULL")
		db.Exec("UPDATE locations SET updated_at = strftime('%s', created_at) WHERE updated_at IS NULL")
		db.Exec("UPDATE organizations SET updated_at = strftime('%s', created_at) WHERE updated_at IS NULL")
		mark(4)
	}
	// v5: event_series table and series_id FK on events.
	if !applied(5) {
		db.Exec(`CREATE TABLE IF NOT EXISTS event_series (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			slug TEXT UNIQUE NOT NULL,
			title TEXT NOT NULL,
			description TEXT DEFAULT '',
			organization_id INTEGER REFERENCES organizations(id) ON DELETE SET NULL,
			default_location_id INTEGER REFERENCES locations(id) ON DELETE SET NULL,
			default_start_time TEXT DEFAULT '',
			default_end_time TEXT DEFAULT '',
			invite_token TEXT UNIQUE,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at INTEGER DEFAULT 0
		)`)
		db.Exec("ALTER TABLE events ADD COLUMN series_id INTEGER REFERENCES event_series(id) ON DELETE SET NULL")
		mark(5)
	}
	// v6: location aliases for feed deduplication.
	if !applied(6) {
		db.Exec("ALTER TABLE locations ADD COLUMN aliases TEXT NOT NULL DEFAULT '[]'")
		mark(6)
	}
	// v7: TOTP support — totp_secret stores the active secret, totp_pending the unconfirmed one.
	if !applied(7) {
		db.Exec("ALTER TABLE users ADD COLUMN totp_secret TEXT")
		db.Exec("ALTER TABLE users ADD COLUMN totp_pending TEXT")
		mark(7)
	}
	// v8: instructors table and event_instructors join table.
	if !applied(8) {
		db.Exec(`CREATE TABLE IF NOT EXISTS instructors (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL,
			bio TEXT,
			website TEXT,
			email TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`)
		db.Exec(`CREATE TABLE IF NOT EXISTS event_instructors (
			event_id INTEGER NOT NULL,
			instructor_id INTEGER NOT NULL,
			PRIMARY KEY (event_id, instructor_id),
			FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE,
			FOREIGN KEY (instructor_id) REFERENCES instructors(id) ON DELETE CASCADE
		)`)
		db.Exec("ALTER TABLE instructors ADD COLUMN created_by_id INTEGER REFERENCES users(id)")
		mark(8)
	}
	// v9: entry_type column on timetable_entries (bal/workshop).
	if !applied(9) {
		db.Exec("ALTER TABLE timetable_entries ADD COLUMN entry_type TEXT NOT NULL DEFAULT 'bal' CHECK(entry_type IN ('bal', 'workshop'))")
		mark(9)
	}
	// v10: totp_used_codes table for TOTP replay prevention.
	if !applied(10) {
		db.Exec(`CREATE TABLE IF NOT EXISTS totp_used_codes (
			user_id    INTEGER NOT NULL,
			code       TEXT NOT NULL,
			expires_at INTEGER NOT NULL,
			PRIMARY KEY (user_id, code)
		)`)
		mark(10)
	}
	// Safety net: ensure totp_used_codes table exists even if v10 was pre-marked.
	{
		db.Exec(`CREATE TABLE IF NOT EXISTS totp_used_codes (
			user_id    INTEGER NOT NULL,
			code       TEXT NOT NULL,
			expires_at INTEGER NOT NULL,
			PRIMARY KEY (user_id, code)
		)`)
	}

	// v11: rooms table (named sub-locations) and events.room_id FK.
	if !applied(11) {
		db.Exec(`CREATE TABLE IF NOT EXISTS rooms (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			location_id INTEGER NOT NULL REFERENCES locations(id) ON DELETE CASCADE,
			name TEXT NOT NULL
		)`)
		db.Exec(`CREATE INDEX IF NOT EXISTS idx_rooms_location_id ON rooms(location_id)`)
		db.Exec(`ALTER TABLE events ADD COLUMN room_id INTEGER REFERENCES rooms(id) ON DELETE SET NULL`)
		mark(11)
	}
	// Safety net: ensure rooms table and events.room_id exist even if v11 was pre-marked.
	{
		db.Exec(`CREATE TABLE IF NOT EXISTS rooms (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			location_id INTEGER NOT NULL REFERENCES locations(id) ON DELETE CASCADE,
			name TEXT NOT NULL
		)`)
		db.Exec(`CREATE INDEX IF NOT EXISTS idx_rooms_location_id ON rooms(location_id)`)
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='room_id'").Scan(&n)
		if n == 0 {
			db.Exec(`ALTER TABLE events ADD COLUMN room_id INTEGER REFERENCES rooms(id) ON DELETE SET NULL`)
		}
	}
	// v12: event_series.template_data — rich per-series defaults (pricing, tags,
	// dances, food/drink, floor_condition, attributes, contact, booking,
	// timetable) applied to every occurrence created via addSeriesDate/createSeries.
	if !applied(12) {
		db.Exec(`ALTER TABLE event_series ADD COLUMN template_data TEXT NOT NULL DEFAULT '{}'`)
		mark(12)
	}
	// Safety net: ensure event_series.template_data exists even if v12 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('event_series') WHERE name='template_data'").Scan(&n)
		if n == 0 {
			db.Exec(`ALTER TABLE event_series ADD COLUMN template_data TEXT NOT NULL DEFAULT '{}'`)
		}
	}
	// v13: musicians.email — admin-only contact address, mirroring instructors.email.
	if !applied(13) {
		db.Exec(`ALTER TABLE musicians ADD COLUMN email TEXT`)
		mark(13)
	}
	// Safety net: ensure musicians.email exists even if v13 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('musicians') WHERE name='email'").Scan(&n)
		if n == 0 {
			db.Exec(`ALTER TABLE musicians ADD COLUMN email TEXT`)
		}
	}
	// v14: event_series.musician_id/instructor_id — let a series be owned
	// directly by a musician or instructor instead of only an organization
	// (e.g. an instructor's VHS dance course with no org involved).
	if !applied(14) {
		db.Exec(`ALTER TABLE event_series ADD COLUMN musician_id INTEGER REFERENCES musicians(id) ON DELETE SET NULL`)
		db.Exec(`ALTER TABLE event_series ADD COLUMN instructor_id INTEGER REFERENCES instructors(id) ON DELETE SET NULL`)
		mark(14)
	}
	// Safety net: ensure event_series.musician_id/instructor_id exist even if v14 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('event_series') WHERE name='musician_id'").Scan(&n)
		if n == 0 {
			db.Exec(`ALTER TABLE event_series ADD COLUMN musician_id INTEGER REFERENCES musicians(id) ON DELETE SET NULL`)
		}
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('event_series') WHERE name='instructor_id'").Scan(&n)
		if n == 0 {
			db.Exec(`ALTER TABLE event_series ADD COLUMN instructor_id INTEGER REFERENCES instructors(id) ON DELETE SET NULL`)
		}
	}
	// v15: #687 parent-child locations. A room is now a normal locations row
	// with parent_id set, inheriting address/coordinates from its parent at
	// read time (resolvedLocation()) rather than copying them in. Migrates
	// the old rooms table (name-only sub-locations) into locations, repoints
	// events.room_id onto events.location_id, then drops rooms/room_id.
	if !applied(15) {
		db.Exec(`ALTER TABLE locations ADD COLUMN parent_id INTEGER REFERENCES locations(id) ON DELETE CASCADE`)
		db.Exec(`CREATE INDEX IF NOT EXISTS idx_locations_parent_id ON locations(parent_id)`)
		// #2238: the geohash index is no longer UNIQUE (v72 below).
		var hasRooms int
		db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='rooms'").Scan(&hasRooms)
		if hasRooms > 0 {
			db.Exec(`INSERT INTO locations (location, parent_id) SELECT name, location_id FROM rooms`)
			db.Exec(`UPDATE events SET location_id = (
				SELECT loc.id FROM rooms rm
				JOIN locations loc ON loc.parent_id = rm.location_id AND loc.location = rm.name
				WHERE rm.id = events.room_id
			) WHERE room_id IS NOT NULL`)
			db.Exec(`DROP TABLE rooms`)
		}
		var hasRoomID int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='room_id'").Scan(&hasRoomID)
		if hasRoomID > 0 {
			db.Exec(`ALTER TABLE events DROP COLUMN room_id`)
		}
		mark(15)
	}
	// Safety net: ensure locations.parent_id exists even if v15 was
	// pre-marked (legacy schema_migrations gap). The geohash index is v72's.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('locations') WHERE name='parent_id'").Scan(&n)
		if n == 0 {
			db.Exec(`ALTER TABLE locations ADD COLUMN parent_id INTEGER REFERENCES locations(id) ON DELETE CASCADE`)
		}
		db.Exec(`CREATE INDEX IF NOT EXISTS idx_locations_parent_id ON locations(parent_id)`)
	}
	// Safety net: ensure the old rooms table/events.room_id are gone even if
	// v15 was pre-marked without the DROP running (e.g. interrupted upgrade).
	{
		var hasRooms int
		db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='rooms'").Scan(&hasRooms)
		if hasRooms > 0 {
			db.Exec(`INSERT INTO locations (location, parent_id) SELECT name, location_id FROM rooms`)
			db.Exec(`UPDATE events SET location_id = (
				SELECT loc.id FROM rooms rm
				JOIN locations loc ON loc.parent_id = rm.location_id AND loc.location = rm.name
				WHERE rm.id = events.room_id
			) WHERE room_id IS NOT NULL`)
			db.Exec(`DROP TABLE rooms`)
		}
		var hasRoomID int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='room_id'").Scan(&hasRoomID)
		if hasRoomID > 0 {
			db.Exec(`ALTER TABLE events DROP COLUMN room_id`)
		}
	}
	// v16: add informal capacity (max people) and size_sqm (floor area) fields
	// to locations, shown as optional hints on any location or room (#875).
	if !applied(16) {
		db.Exec(`ALTER TABLE locations ADD COLUMN capacity INTEGER`)
		db.Exec(`ALTER TABLE locations ADD COLUMN size_sqm INTEGER`)
		mark(16)
	}
	// Safety net: ensure locations.capacity/size_sqm exist even if v16 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('locations') WHERE name='capacity'").Scan(&n)
		if n == 0 {
			db.Exec(`ALTER TABLE locations ADD COLUMN capacity INTEGER`)
		}
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('locations') WHERE name='size_sqm'").Scan(&n)
		if n == 0 {
			db.Exec(`ALTER TABLE locations ADD COLUMN size_sqm INTEGER`)
		}
	}
	// v17: add plan_x/plan_y — a room's position (0-1 percentage) on its
	// parent building's site-plan image (#877).
	if !applied(17) {
		db.Exec(`ALTER TABLE locations ADD COLUMN plan_x REAL`)
		db.Exec(`ALTER TABLE locations ADD COLUMN plan_y REAL`)
		mark(17)
	}
	// Safety net: ensure locations.plan_x/plan_y exist even if v17 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('locations') WHERE name='plan_x'").Scan(&n)
		if n == 0 {
			db.Exec(`ALTER TABLE locations ADD COLUMN plan_x REAL`)
		}
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('locations') WHERE name='plan_y'").Scan(&n)
		if n == 0 {
			db.Exec(`ALTER TABLE locations ADD COLUMN plan_y REAL`)
		}
	}
	// v18: instructor_id on timetable_entries, so a slot can record who's
	// teaching it (distinct from musician_id, who's playing) (#891).
	if !applied(18) {
		db.Exec("ALTER TABLE timetable_entries ADD COLUMN instructor_id INTEGER REFERENCES instructors(id) ON DELETE SET NULL")
		db.Exec("CREATE INDEX IF NOT EXISTS idx_timetable_entries_instructor_id ON timetable_entries(instructor_id)")
		mark(18)
	}
	// Safety net: ensure timetable_entries.instructor_id (and its index) exist
	// even if v18 was pre-marked by createTables()'s catch-all schema_migrations
	// insert (createTables() itself can't create this index unconditionally: on
	// an existing DB the column doesn't exist yet at that point, which would
	// abort the whole schema script with "no such column").
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('timetable_entries') WHERE name='instructor_id'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE timetable_entries ADD COLUMN instructor_id INTEGER REFERENCES instructors(id) ON DELETE SET NULL")
		}
		db.Exec("CREATE INDEX IF NOT EXISTS idx_timetable_entries_instructor_id ON timetable_entries(instructor_id)")
	}
	// v19: entry_date on timetable_entries, so a row can be pinned to a
	// specific day of a multi-day event (festival/workshop weekend) (#894).
	// NULL/empty means "same as the event's own start date" — the default
	// for all existing single-day events.
	if !applied(19) {
		db.Exec("ALTER TABLE timetable_entries ADD COLUMN entry_date TEXT")
		mark(19)
	}
	// Safety net: ensure timetable_entries.entry_date exists even if v19 was
	// pre-marked by createTables()'s catch-all schema_migrations insert.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('timetable_entries') WHERE name='entry_date'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE timetable_entries ADD COLUMN entry_date TEXT")
		}
	}
	// v20: image_ai_generated flag on events for KI-VO compliance labeling (#933).
	if !applied(20) {
		db.Exec("ALTER TABLE events ADD COLUMN image_ai_generated INTEGER DEFAULT 0")
		mark(20)
	}
	// v21: seed event_locations from events.location_id so all existing events
	// have their primary venue in the junction table. New events populate it in
	// insertEvent; re-assignments via setEventLocationRef also maintain it.
	if !applied(21) {
		db.Exec(`INSERT OR IGNORE INTO event_locations (event_id, location_id)
			SELECT id, location_id FROM events WHERE location_id IS NOT NULL`)
		mark(21)
	}
	// v22: external_syndication on organizations — JSON blob for per-platform
	// credentials (Eventbrite, social-dance.today, etc.) (#971).
	if !applied(22) {
		db.Exec("ALTER TABLE organizations ADD COLUMN external_syndication TEXT DEFAULT NULL")
		mark(22)
	}
	// Safety net: ensure column exists even if v22 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('organizations') WHERE name='external_syndication'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE organizations ADD COLUMN external_syndication TEXT DEFAULT NULL")
		}
	}
	// v23: external_sync on events — JSON blob tracking per-platform sync
	// status, external IDs and URLs (#971).
	if !applied(23) {
		db.Exec("ALTER TABLE events ADD COLUMN external_sync TEXT DEFAULT NULL")
		mark(23)
	}
	// Safety net: ensure column exists even if v23 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='external_sync'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE events ADD COLUMN external_sync TEXT DEFAULT NULL")
		}
	}
	// v24: store events.pricing/attributes as JSONB instead of text JSON (#978).
	// json_extract/json_each/json()/jsonb() all accept both formats interchangeably,
	// so this is a one-off backfill, not a breaking change — rows written before
	// this migration and rows written after (via the now-jsonb(?)-wrapped INSERT/
	// UPDATE call sites) coexist safely under the same read queries. jsonb() is
	// idempotent and NULL-safe, so this is also safe to re-run.
	if !applied(24) {
		db.Exec("UPDATE events SET pricing = jsonb(pricing) WHERE pricing IS NOT NULL")
		db.Exec("UPDATE events SET attributes = jsonb(attributes) WHERE attributes IS NOT NULL")
		mark(24)
	}
	if !applied(25) {
		db.Exec(`CREATE TABLE IF NOT EXISTS contact_post_images (
			id              INTEGER PRIMARY KEY AUTOINCREMENT,
			contact_post_id INTEGER NOT NULL REFERENCES contact_posts(id) ON DELETE CASCADE,
			created_at      INTEGER NOT NULL DEFAULT (unixepoch())
		)`)
		db.Exec(`CREATE INDEX IF NOT EXISTS idx_contact_post_images_post_id ON contact_post_images(contact_post_id)`)
		mark(25)
	}
	// Safety net: ensure contact_post_images table exists even if v25 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='contact_post_images'").Scan(&n)
		if n == 0 {
			db.Exec(`CREATE TABLE IF NOT EXISTS contact_post_images (
				id              INTEGER PRIMARY KEY AUTOINCREMENT,
				contact_post_id INTEGER NOT NULL REFERENCES contact_posts(id) ON DELETE CASCADE,
				created_at      INTEGER NOT NULL DEFAULT (unixepoch())
			)`)
			db.Exec(`CREATE INDEX IF NOT EXISTS idx_contact_post_images_post_id ON contact_post_images(contact_post_id)`)
		}
	}
	if !applied(26) {
		db.Exec(`CREATE TABLE IF NOT EXISTS verified_email_sessions (
			id              INTEGER PRIMARY KEY AUTOINCREMENT,
			token_hash      TEXT    NOT NULL UNIQUE,
			email           TEXT    NOT NULL,
			nickname        TEXT    NOT NULL DEFAULT '',
			created_at      INTEGER NOT NULL DEFAULT (unixepoch()),
			absolute_expiry INTEGER NOT NULL,
			expires_at      INTEGER NOT NULL,
			last_seen_at    INTEGER NOT NULL DEFAULT (unixepoch())
		)`)
		db.Exec(`CREATE TABLE IF NOT EXISTS verified_email_session_renew_tokens (
			token_hash TEXT    PRIMARY KEY,
			email      TEXT    NOT NULL,
			expires_at INTEGER NOT NULL
		)`)
		db.Exec("ALTER TABLE contact_posts ADD COLUMN board_session_id INTEGER")
		mark(26)
	}
	// Safety net: ensure v26 tables exist even if migration was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='verified_email_sessions'").Scan(&n)
		if n == 0 {
			db.Exec(`CREATE TABLE IF NOT EXISTS verified_email_sessions (
				id              INTEGER PRIMARY KEY AUTOINCREMENT,
				token_hash      TEXT    NOT NULL UNIQUE,
				email           TEXT    NOT NULL,
				nickname        TEXT    NOT NULL DEFAULT '',
				created_at      INTEGER NOT NULL DEFAULT (unixepoch()),
				absolute_expiry INTEGER NOT NULL,
				expires_at      INTEGER NOT NULL,
				last_seen_at    INTEGER NOT NULL DEFAULT (unixepoch())
			)`)
			db.Exec(`CREATE TABLE IF NOT EXISTS verified_email_session_renew_tokens (
				token_hash TEXT    PRIMARY KEY,
				email      TEXT    NOT NULL,
				expires_at INTEGER NOT NULL
			)`)
		}
	}
	// Safety net: ensure board_session_id column exists even if v26 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('contact_posts') WHERE name='board_session_id'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE contact_posts ADD COLUMN board_session_id INTEGER")
		}
	}
	// Safety net: backfill any events that slipped through (e.g. imported after
	// v21 ran but before insertEvent was updated). Idempotent via OR IGNORE.
	db.Exec(`INSERT OR IGNORE INTO event_locations (event_id, location_id)
		SELECT id, location_id FROM events WHERE location_id IS NOT NULL`)
	// Safety net: ensure image_ai_generated exists even if v20 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='image_ai_generated'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE events ADD COLUMN image_ai_generated INTEGER DEFAULT 0")
		}
	}
	if !applied(27) {
		db.Exec("ALTER TABLE organizations ADD COLUMN image_ai_generated INTEGER DEFAULT 0")
		db.Exec("ALTER TABLE musicians ADD COLUMN image_ai_generated INTEGER DEFAULT 0")
		mark(27)
	}
	// Safety net: ensure image_ai_generated exists on organizations and musicians
	// even if v27 was pre-marked (createTables pre-marks all versions on fresh
	// installs, so existing DBs without the column would otherwise be skipped).
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('organizations') WHERE name='image_ai_generated'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE organizations ADD COLUMN image_ai_generated INTEGER DEFAULT 0")
		}
	}
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('musicians') WHERE name='image_ai_generated'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE musicians ADD COLUMN image_ai_generated INTEGER DEFAULT 0")
		}
	}
	// v28: image_ai_generated flag for event series banners.
	if !applied(28) {
		db.Exec("ALTER TABLE event_series ADD COLUMN image_ai_generated INTEGER DEFAULT 0")
		mark(28)
	}
	// Safety net: ensure event_series.image_ai_generated exists even if v28 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('event_series') WHERE name='image_ai_generated'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE event_series ADD COLUMN image_ai_generated INTEGER DEFAULT 0")
		}
	}
	// v29: per-event timetable track palette (#1174) — JSON array of
	// {slug,name,color}; NULL/empty means "use the default 8-slug palette".
	if !applied(29) {
		db.Exec("ALTER TABLE events ADD COLUMN timetable_tracks TEXT")
		mark(29)
	}
	// Safety net: ensure events.timetable_tracks exists even if v29 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='timetable_tracks'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE events ADD COLUMN timetable_tracks TEXT")
		}
	}
	// v30: timetable change journal (#1176) — one row per timetable save
	// (addTimetableEntries/replaceTimetable/deleteTimetable), holding a full
	// JSON snapshot of the timetable at that point. Append-only, no draft
	// state, no notifications — see recordTimetableHistory in timetable.go.
	if !applied(30) {
		db.Exec(`CREATE TABLE IF NOT EXISTS timetable_history (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			event_id   INTEGER NOT NULL REFERENCES events(id) ON DELETE CASCADE,
			changed_at INTEGER NOT NULL,
			changed_by TEXT DEFAULT '',
			snapshot   TEXT NOT NULL
		)`)
		db.Exec(`CREATE INDEX IF NOT EXISTS idx_timetable_history_event ON timetable_history(event_id, changed_at DESC)`)
		mark(30)
	}
	// Safety net: ensure timetable_history table exists even if v30 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='timetable_history'").Scan(&n)
		if n == 0 {
			db.Exec(`CREATE TABLE IF NOT EXISTS timetable_history (
				id         INTEGER PRIMARY KEY AUTOINCREMENT,
				event_id   INTEGER NOT NULL REFERENCES events(id) ON DELETE CASCADE,
				changed_at INTEGER NOT NULL,
				changed_by TEXT DEFAULT '',
				snapshot   TEXT NOT NULL
			)`)
			db.Exec(`CREATE INDEX IF NOT EXISTS idx_timetable_history_event ON timetable_history(event_id, changed_at DESC)`)
		}
	}
	// Safety net: backfill events.organization_id from fetch_sources.organization_id
	// for events imported before insertEvent() learned to write organization_id on
	// update. Restricted to changed_by IN ('', 'fetch') so an admin who manually
	// edited the event (and may have intentionally cleared organization_id) is
	// never overwritten on subsequent runs.
	{
		db.Exec(`UPDATE events SET organization_id = (
			SELECT fs.organization_id FROM fetch_sources fs WHERE fs.id = events.fetch_source_id
		) WHERE organization_id IS NULL
		  AND fetch_source_id IS NOT NULL
		  AND COALESCE(changed_by,'') IN ('', 'fetch')
		  AND EXISTS (
			SELECT 1 FROM fetch_sources fs WHERE fs.id = events.fetch_source_id AND fs.organization_id IS NOT NULL
		  )`)
	}
	// Safety net: ensure entry_type column exists even if v9 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('timetable_entries') WHERE name='entry_type'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE timetable_entries ADD COLUMN entry_type TEXT NOT NULL DEFAULT 'bal' CHECK(entry_type IN ('bal', 'workshop'))")
		}
	}
	// Safety net: ensure totp columns exist even if v7 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('users') WHERE name='totp_secret'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE users ADD COLUMN totp_secret TEXT")
			db.Exec("ALTER TABLE users ADD COLUMN totp_pending TEXT")
		}
	}
	// Safety net: ensure aliases column exists even if v6 was pre-marked before
	// schema_migrations existed (legacy upgrade path where createTables created the
	// table and marked all versions applied without running the ALTER TABLE).
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('locations') WHERE name='aliases'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE locations ADD COLUMN aliases TEXT NOT NULL DEFAULT '[]'")
		}
	}
	// Safety net: ensure no_street_shoes column exists even if v1 was pre-marked
	// before this ALTER TABLE was added to the v1 block.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('locations') WHERE name='no_street_shoes'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE locations ADD COLUMN no_street_shoes INTEGER DEFAULT 0")
		}
	}
	// v31: configurable event-format tag vocabulary (#1173) — tags gain
	// optional emoji/home_group/color (home-page format-selector button) and
	// a sort_order (declaration order from the seed file, giving the button
	// row and map-marker type priority a deterministic order).
	if !applied(31) {
		db.Exec("ALTER TABLE tags ADD COLUMN emoji TEXT NOT NULL DEFAULT ''")
		db.Exec("ALTER TABLE tags ADD COLUMN home_group TEXT NOT NULL DEFAULT ''")
		db.Exec("ALTER TABLE tags ADD COLUMN color TEXT NOT NULL DEFAULT ''")
		db.Exec("ALTER TABLE tags ADD COLUMN sort_order INTEGER NOT NULL DEFAULT 0")
		mark(31)
	}
	// Safety net: ensure tags.emoji/home_group/color/sort_order exist even if
	// v31 was pre-marked.
	for _, col := range []struct{ name, ddl string }{
		{"emoji", "ALTER TABLE tags ADD COLUMN emoji TEXT NOT NULL DEFAULT ''"},
		{"home_group", "ALTER TABLE tags ADD COLUMN home_group TEXT NOT NULL DEFAULT ''"},
		{"color", "ALTER TABLE tags ADD COLUMN color TEXT NOT NULL DEFAULT ''"},
		{"sort_order", "ALTER TABLE tags ADD COLUMN sort_order INTEGER NOT NULL DEFAULT 0"},
	} {
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('tags') WHERE name=?", col.name).Scan(&n)
		if n == 0 {
			db.Exec(col.ddl)
		}
	}
	// Reseed the tags vocabulary from tags.yaml (embedded default, or
	// config.Server.TagsFile when set) on every startup rather than as a
	// one-time migration: tags are entirely seed-derived — there's still no
	// admin UI to create/edit one — so this is a plain upsert. It both
	// repopulates an empty table (fresh install, or an existing DB where
	// createTables had pre-marked v1 and skipped its old hardcoded INSERTs)
	// and backfills emoji/home_group/color/sort_order on any row seeded
	// before #1173 added those columns.
	//
	// config can be nil here (e.g. tests that call migrateDB() directly
	// against an in-memory DB without going through main()'s config load).
	tagsFile := ""
	if config != nil {
		tagsFile = config.Server.TagsFile
	}
	ensureTagVocabColumns(db) // seedDefaultTags writes them (#1942, #1943)
	seedDefaultTags(db, tagsFile)
	// Index for location_organizations(location_id), used by syncLocationOrgs
	// deletes and location merge/lookup queries.
	db.Exec("CREATE INDEX IF NOT EXISTS idx_location_organizations_location_id ON location_organizations(location_id)")
	// Index for the display_name fallback lookup in login(), hit on every
	// login attempt whose email doesn't match any user.
	db.Exec("CREATE INDEX IF NOT EXISTS idx_users_display_name_nocase ON users(display_name COLLATE NOCASE)")

	// Extend verification_channel CHECK constraint to allow 'none' for contact-free
	// registrations. SQLite can't ALTER a constraint, so recreate the table when needed.
	{
		var schema string
		db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='pending_registrations'").Scan(&schema)
		if !strings.Contains(schema, "'none'") {
			db.Exec(`CREATE TABLE IF NOT EXISTS pending_registrations_new (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				verification_token TEXT UNIQUE NOT NULL,
				approval_token     TEXT UNIQUE NOT NULL,
				email              TEXT NOT NULL,
				reg_type           TEXT NOT NULL CHECK(reg_type IN ('join_org','new_org')),
				org_id             INTEGER,
				org_name           TEXT DEFAULT '',
				org_description    TEXT DEFAULT '',
				org_website        TEXT DEFAULT '',
				org_contact_email  TEXT DEFAULT '',
				verification_channel TEXT NOT NULL CHECK(verification_channel IN ('email','telegram','none')),
				telegram           TEXT DEFAULT '',
				telegram_chat_id   TEXT DEFAULT '',
				verified           INTEGER DEFAULT 0,
				created_at         DATETIME DEFAULT CURRENT_TIMESTAMP,
				expires_at         DATETIME NOT NULL,
				description        TEXT DEFAULT '',
				message_id         TEXT NOT NULL DEFAULT '',
				org_actor_name     TEXT DEFAULT '',
				approved           INTEGER DEFAULT 0,
				approved_invite_url TEXT DEFAULT '',
				user_id            INTEGER REFERENCES users(id),
				FOREIGN KEY (org_id) REFERENCES organizations(id) ON DELETE CASCADE
			)`)
			db.Exec(`INSERT INTO pending_registrations_new
				SELECT id, verification_token, approval_token, email, reg_type, org_id, org_name,
				       org_description, org_website, org_contact_email, verification_channel,
				       telegram, telegram_chat_id, verified, created_at, expires_at, description,
				       message_id, org_actor_name, approved, approved_invite_url, user_id
				FROM pending_registrations`)
			db.Exec("DROP TABLE pending_registrations")
			db.Exec("ALTER TABLE pending_registrations_new RENAME TO pending_registrations")
			// Fix existing contact-free registrations that got 'email' as a placeholder.
			db.Exec(`UPDATE pending_registrations SET verification_channel='none'
				WHERE (email='' OR email IS NULL) AND (telegram='' OR telegram IS NULL)
				AND verification_channel='email'`)
		}
	}

	// Enforce case-insensitive uniqueness on display_name. Suffix any existing
	// duplicates with #ID (keeping the lowest-id entry unchanged), then create
	// the partial unique index. The CREATE INDEX is idempotent via IF NOT EXISTS.
	{
		rows, err := db.Query(`
			SELECT id, display_name FROM users
			WHERE display_name IS NOT NULL AND display_name != ''
			AND LOWER(display_name) IN (
				SELECT LOWER(display_name) FROM users
				WHERE display_name IS NOT NULL AND display_name != ''
				GROUP BY display_name COLLATE NOCASE
				HAVING COUNT(*) > 1
			)
			ORDER BY LOWER(display_name), id`)
		if err == nil {
			type dupRow struct {
				id   int64
				name string
			}
			var dups []dupRow
			for rows.Next() {
				var d dupRow
				rows.Scan(&d.id, &d.name)
				dups = append(dups, d)
			}
			rows.Close()
			seen := map[string]bool{}
			for _, d := range dups {
				key := strings.ToLower(d.name)
				if seen[key] {
					db.Exec("UPDATE users SET display_name=? WHERE id=?",
						fmt.Sprintf("%s#%d", d.name, d.id), d.id)
				} else {
					seen[key] = true
				}
			}
		}
		db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_users_display_name_unique
			ON users(display_name COLLATE NOCASE)
			WHERE display_name IS NOT NULL AND display_name != ''`)
	}

	// #600: indexes on FK columns missing from original schema.
	db.Exec("CREATE INDEX IF NOT EXISTS idx_tokens_user_id                    ON tokens(user_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_events_series_id                  ON events(series_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_events_created_by_id              ON events(created_by_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_events_changed_by_id              ON events(changed_by_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_contact_posts_user_id             ON contact_posts(user_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_verification_tokens_user_id       ON verification_tokens(user_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_magic_login_tokens_user_id        ON magic_login_tokens(user_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_api_keys_user_id                  ON api_keys(user_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_webauthn_credentials_user_id      ON webauthn_credentials(user_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_invite_links_created_by           ON invite_links(created_by)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_invite_links_org_id               ON invite_links(org_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_timetable_entries_location_id     ON timetable_entries(location_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_timetable_entries_musician_id     ON timetable_entries(musician_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_timetable_entries_instructor_id   ON timetable_entries(instructor_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_event_locations_location_id       ON event_locations(location_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_event_dances_dance_id             ON event_dances(dance_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_event_instructors_event_id        ON event_instructors(event_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_event_instructors_instructor_id   ON event_instructors(instructor_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_musicians_created_by_id           ON musicians(created_by_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_instructors_created_by_id         ON instructors(created_by_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_contact_requests_post_id          ON contact_requests(post_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_pending_registrations_org_id      ON pending_registrations(org_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_pending_registrations_user_id     ON pending_registrations(user_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_fetch_sources_organization_id     ON fetch_sources(organization_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_fetch_source_dances_source_id     ON fetch_source_dances(fetch_source_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_fetch_source_dances_dance_id      ON fetch_source_dances(dance_id)")

	// #603: replace non-selective (is_published, start_time) index with a partial
	// index covering only published events, ordered by the columns the hot public
	// feed query needs: end_time for range filtering, start_time for ORDER BY.
	db.Exec("DROP INDEX IF EXISTS idx_events_published_start")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_events_published_end_start ON events(end_time, start_time) WHERE is_published=1")

	// #742: the public feed/tag/town endpoints (events.go getEventsPublic,
	// getEventsByTag, getEventsByTown) filter is_published=1 AND start_time >= ?
	// ordered by start_time ASC — a different query shape than the general
	// getEvents handler's default end_time-led "exclude past" filter above, which
	// idx_events_published_end_start already serves. EXPLAIN QUERY PLAN confirmed
	// this new index is used as a covering index for the start_time-led queries
	// without displacing the end_time-led one, so both are kept.
	db.Exec("CREATE INDEX IF NOT EXISTS idx_events_published_start_time ON events(start_time, end_time) WHERE is_published=1")

	// #603: index on active (email-verified, non-expired) contact posts for the
	// board listing query and the startup cleanup DELETE.
	db.Exec("CREATE INDEX IF NOT EXISTS idx_contact_posts_active ON contact_posts(expires_at, created_at) WHERE email_verified=1")

	// #639: flag low-confidence dedup matches for admin review instead of
	// silently auto-merging or silently creating duplicates.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='needs_duplicate_review'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE events ADD COLUMN needs_duplicate_review INTEGER NOT NULL DEFAULT 0")
			db.Exec("ALTER TABLE events ADD COLUMN duplicate_of_id INTEGER REFERENCES events(id) ON DELETE SET NULL")
		}
		db.Exec("CREATE INDEX IF NOT EXISTS idx_events_needs_duplicate_review ON events(needs_duplicate_review) WHERE needs_duplicate_review=1")
	}

	// #643: unified "last updated by" tracking across locations, organizations,
	// musicians (which already had updated_at) and instructors (which had neither).
	// Events already track changed_at/changed_by via updateEvent, no change needed.
	for _, t := range []string{"locations", "organizations", "musicians"} {
		var n int
		db.QueryRow(fmt.Sprintf("SELECT COUNT(*) FROM pragma_table_info('%s') WHERE name='updated_by'", t)).Scan(&n)
		if n == 0 {
			db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN updated_by TEXT DEFAULT ''", t))
		}
	}
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('instructors') WHERE name='updated_at'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE instructors ADD COLUMN updated_at INTEGER")
			db.Exec("ALTER TABLE instructors ADD COLUMN updated_by TEXT DEFAULT ''")
			db.Exec("UPDATE instructors SET updated_at = strftime('%s', created_at) WHERE updated_at IS NULL")
		}
	}

	// #691: API keys must not be stored in plaintext. Hash any row that isn't
	// already a 64-char hex SHA-256 digest (idempotent — safe to run every start).
	{
		rows, err := db.Query("SELECT id, api_key FROM api_keys WHERE length(api_key) != 64")
		if err == nil {
			type idKey struct {
				id  int
				key string
			}
			var toHash []idKey
			for rows.Next() {
				var k idKey
				if rows.Scan(&k.id, &k.key) == nil {
					toHash = append(toHash, k)
				}
			}
			rows.Close()
			for _, k := range toHash {
				db.Exec("UPDATE api_keys SET api_key=? WHERE id=?", hashAPIKey(k.key), k.id)
			}
		}
	}

	// #693: IP-pinned short-lived tokens for publisher integrations.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('tokens') WHERE name='ip_pinned'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE tokens ADD COLUMN ip_pinned INTEGER NOT NULL DEFAULT 0")
		}
	}

	// #694: arbitrary JSON metadata per user (client_name, client_url for publishers; extensible for all roles).
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('users') WHERE name='user_metadata'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE users ADD COLUMN user_metadata TEXT")
		}
	}

	// #700: track consecutive fetch failures per source so admins can be
	// alerted once a feed has been broken for a while, instead of never.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('fetch_sources') WHERE name='consecutive_failures'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE fetch_sources ADD COLUMN consecutive_failures INTEGER NOT NULL DEFAULT 0")
		}
	}

	// #741: audit columns (created_by_id, updated_at, updated_by) for dances, tags,
	// fetch_sources, and event_series, matching the pattern established for events/locations/musicians.
	for _, col := range []struct{ table, column, definition string }{
		{"dances", "created_at", "DATETIME DEFAULT CURRENT_TIMESTAMP"},
		{"dances", "created_by_id", "INTEGER REFERENCES users(id)"},
		{"dances", "updated_at", "INTEGER"},
		{"dances", "updated_by", "TEXT DEFAULT ''"},
		{"tags", "created_at", "DATETIME DEFAULT CURRENT_TIMESTAMP"},
		{"tags", "created_by_id", "INTEGER REFERENCES users(id)"},
		{"tags", "updated_at", "INTEGER"},
		{"tags", "updated_by", "TEXT DEFAULT ''"},
		{"fetch_sources", "created_by_id", "INTEGER REFERENCES users(id)"},
		{"fetch_sources", "updated_at", "INTEGER"},
		{"fetch_sources", "updated_by", "TEXT DEFAULT ''"},
		{"event_series", "created_by_id", "INTEGER REFERENCES users(id)"},
		{"event_series", "updated_by", "TEXT DEFAULT ''"},
	} {
		var n int
		db.QueryRow(fmt.Sprintf("SELECT COUNT(*) FROM pragma_table_info('%s') WHERE name='%s'", col.table, col.column)).Scan(&n)
		if n == 0 {
			db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", col.table, col.column, col.definition))
		}
	}

	// #738: event_tags.tag needs a FK to tags.slug so orphaned rows are prevented
	// at the DB level, not just by periodic cleanup migrations.
	migrateEventTagsFK()

	// #739: CHECK constraints on enum-like TEXT columns that were only enforced by
	// Go-side validation. Each is guarded by a schema check and only rebuilds once.
	migrateFetchSourcesTypeCheck()
	migrateEventsEnumChecks()
	migrateLocationsEnumChecks()

	// #932: widen fetch_sources.type CHECK to allow 'kufer'.
	migrateFetchSourcesKuferType()
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('fetch_sources') WHERE name='kufer_config'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE fetch_sources ADD COLUMN kufer_config TEXT")
		}
	}

	// #1377: widen fetch_sources.type CHECK to allow 'jcal'. Must run after
	// the kufer_config column above exists, since the rebuild carries it over.
	migrateFetchSourcesJcalType()

	// #1376: widen fetch_sources.type CHECK to allow 'jsonld', and add
	// imported_once (a jsonld source is a one-shot import of a single event
	// page, not a subscription — the refresh loop skips it after its first
	// successful import instead of failing forever once the page 404s).
	migrateFetchSourcesJsonldType()
	// #1419 safety net: imported_once only arrives via the rebuild above, so a
	// rebuild that keeps failing (e.g. the orphaned fetch_sources_chk on dev)
	// left every fetchSourceCols query 500ing on the missing column. Add it
	// directly so fetch sources keep working even while the CHECK widening
	// is still pending.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('fetch_sources') WHERE name='imported_once'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE fetch_sources ADD COLUMN imported_once INTEGER NOT NULL DEFAULT 0")
		}
	}

	// #895: widen timetable_entries.entry_type CHECK to allow 'break'
	// (coffee break / lunch slots), alongside the existing bal/workshop.
	migrateTimetableEntriesBreakType()

	// #893: extend timetable_entries.entry_type to allow session, dance-workshop,
	// musician-workshop — needed by the dedicated timetable editor.
	migrateTimetableEntriesExtendedTypes()

	// #1174/#1176: entry_type had a CHECK constraint fixed to the legacy 8
	// slugs (progressively widened by the two migrations just above), which
	// silently blocked the free-text custom tracks introduced by #1174 —
	// insertEntry would coerce any unrecognized slug back to 'bal' rather
	// than let the INSERT violate the constraint. entry_type is meant to be
	// free text now (the palette is per-event, not a closed vocabulary), so
	// drop the constraint entirely. Must run after the two migrations above
	// (which each rebuild the table with their own CHECK) so it has the
	// final word; SQLite can't ALTER a CHECK constraint away, so recreate
	// the table when one is still present (same pattern as those two and
	// the pending_registrations rebuild earlier in this function).
	{
		var schema string
		db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='timetable_entries'").Scan(&schema)
		if strings.Contains(schema, "CHECK(entry_type IN") {
			db.Exec(`CREATE TABLE IF NOT EXISTS timetable_entries_new (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				event_id INTEGER NOT NULL,
				start_time TEXT NOT NULL,
				end_time TEXT NOT NULL,
				title TEXT NOT NULL,
				description TEXT,
				room TEXT,
				location_id INTEGER,
				musician_id INTEGER,
				instructor_id INTEGER,
				entry_type TEXT NOT NULL DEFAULT 'bal',
				entry_date TEXT,
				created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
				FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE,
				FOREIGN KEY (location_id) REFERENCES locations(id),
				FOREIGN KEY (musician_id) REFERENCES musicians(id) ON DELETE SET NULL,
				FOREIGN KEY (instructor_id) REFERENCES instructors(id) ON DELETE SET NULL
			)`)
			db.Exec(`INSERT INTO timetable_entries_new
				SELECT id, event_id, start_time, end_time, title, description, room,
				       location_id, musician_id, instructor_id, entry_type, entry_date, created_at
				FROM timetable_entries`)
			db.Exec("DROP TABLE timetable_entries")
			db.Exec("ALTER TABLE timetable_entries_new RENAME TO timetable_entries")
			db.Exec("CREATE INDEX IF NOT EXISTS idx_timetable_event_id ON timetable_entries(event_id)")
		}
	}

	// #740: migrate locations.aliases JSON column to location_aliases junction table.
	migrateLocationAliasesToJunction()

	// #763: drop FK from event_tags.tag → tags.slug so feed-provided tags are preserved.
	migrateEventTagsDropTagFK()

	// #924: instructors gain the same mastodon/instagram/facebook social
	// fields musicians and organizations already have.
	for _, col := range []string{"mastodon", "instagram", "facebook"} {
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('instructors') WHERE name=?", col).Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE instructors ADD COLUMN " + col + " TEXT")
		}
	}

	// #925: organizations gain a generic chat_links JSON column (Telegram/
	// Signal/WhatsApp/Threema/Matrix/mailing-list invite links), distinct
	// from the identity-linking mastodon/instagram/facebook fields.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('organizations') WHERE name='chat_links'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE organizations ADD COLUMN chat_links TEXT")
		}
	}

	// #927: events gain previous_start_time, set whenever an already-published,
	// non-cancelled event's start_time shifts by >= rescheduleThreshold, so
	// eventStatus can report EventRescheduled in JSON-LD.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='previous_start_time'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE events ADD COLUMN previous_start_time INTEGER")
		}
	}

	// #928/#930: magic-link edit access for event suggestions + suggester name.
	for _, col := range []struct{ name, def string }{
		{"email_verified", "INTEGER DEFAULT 0"},
		{"suggestion_token_expires_at", "INTEGER"},
		{"pending_edit_json", "TEXT"},
		{"pending_edit_submitted_at", "INTEGER"},
		{"suggester_name", "TEXT DEFAULT ''"},
	} {
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name=?", col.name).Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE events ADD COLUMN " + col.name + " " + col.def)
		}
	}
	// Admin-created events (no suggester) and pre-existing rows whose suggestion
	// was already accepted under the old one-shot-token scheme are unaffected
	// by public-listing checks going forward.
	db.Exec("UPDATE events SET email_verified = 1 WHERE suggester_email = '' OR suggester_email IS NULL")
	db.Exec("UPDATE events SET email_verified = 1 WHERE suggestion_token IS NULL OR suggestion_token = ''")

	// #1041: contact_posts gain osm_id, populated by the board post form's
	// Nominatim city search (display-only for now — used to disambiguate
	// e.g. "Köln" vs "Köln-Ehrenfeld" in the city text itself).
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('contact_posts') WHERE name='osm_id'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE contact_posts ADD COLUMN osm_id INTEGER")
		}
	}

	// #1077: contact_posts gain lat/lon, captured from the same Nominatim
	// search result that already supplies osm_id, so ride/accommodation posts
	// can be plotted on a map instead of just showing a city name.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('contact_posts') WHERE name='lat'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE contact_posts ADD COLUMN lat REAL")
		}
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('contact_posts') WHERE name='lon'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE contact_posts ADD COLUMN lon REAL")
		}
	}

	// #1087: locations without coordinates used to get geohash='' instead of
	// NULL. Clear the empty-string rows left behind (safe to rerun: no-op once
	// none remain); geo-less venues keep NULL.
	db.Exec("UPDATE locations SET geohash = NULL WHERE geohash = ''")

	// #1092: when a duplicate-pair partner was deleted, the FK ON DELETE SET NULL
	// cleared duplicate_of_id on the surviving event but left needs_duplicate_review=1.
	// One-time clean-up: clear the flag on any event whose partner is gone AND
	// which no other flagged event still references (so three-way duplicate groups
	// are only partially cleared — the surviving pair keeps its flags).
	db.Exec(`UPDATE events SET needs_duplicate_review=0
	          WHERE needs_duplicate_review=1
	            AND (duplicate_of_id IS NULL
	              OR NOT EXISTS (SELECT 1 FROM events p WHERE p.id=events.duplicate_of_id))
	            AND NOT EXISTS (
	              SELECT 1 FROM events z
	              WHERE z.duplicate_of_id = events.id
	                AND z.needs_duplicate_review = 1
	            )`)

	// #1093: category_aliases maps a raw feed category string (e.g. iCal
	// CATEGORIES, RSS/Atom <category>) to a known tag slug, so feeds whose
	// taxonomy doesn't already match dansal's slugs verbatim can still be
	// auto-tagged once an admin maps them once via the import preview UI.
	db.Exec(`CREATE TABLE IF NOT EXISTS category_aliases (
		category   TEXT PRIMARY KEY,
		tag_slug   TEXT NOT NULL REFERENCES tags(slug) ON DELETE CASCADE,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	)`)

	// #1094: the bal-folk tag means "this is a partnered social-dance event"
	// (as opposed to workshop/concert/festival) as much as it means "the
	// Balfolk dance style" — the slug stays bal-folk (URLs, has_ball
	// derivation, event_tags rows, feed subscriptions all depend on it), but
	// the display name moves to the style-agnostic "Ball" ahead of dansal
	// opening to other dance styles.
	db.Exec("UPDATE tags SET name = 'Ball' WHERE slug = 'bal-folk' AND name != 'Ball'")

	// #1095: OIDC/SSO login (client). oidc_providers holds the registry of
	// trusted external identity providers (instance-wide when org_id is
	// NULL, or scoped to a single organization's own IdP, e.g. their
	// WordPress site). user_identities links a local account to an external
	// (issuer, subject) pair — deliberately no email/name columns, since
	// invite-based OIDC redemption is designed to collect neither (see
	// useInvite's existing "email, display_name, and password are all
	// optional" passkey-only precedent). oidc_flows is transient PKCE/state
	// storage for the redirect round-trip, same shape as webauthn_sessions.
	db.Exec(`CREATE TABLE IF NOT EXISTS oidc_providers (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		org_id INTEGER REFERENCES organizations(id) ON DELETE CASCADE,
		kind TEXT NOT NULL DEFAULT 'oidc',
		issuer_url TEXT NOT NULL,
		client_id TEXT NOT NULL,
		client_secret TEXT NOT NULL,
		display_name TEXT NOT NULL,
		enabled INTEGER NOT NULL DEFAULT 1,
		link_enabled INTEGER NOT NULL DEFAULT 1,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	)`)
	db.Exec("CREATE INDEX IF NOT EXISTS idx_oidc_providers_org_id ON oidc_providers(org_id)")
	// Safety net: link_enabled (#1097 follow-up, Mastodon self-service app
	// auto-registration) tracks whether the account-linking redirect URI was
	// successfully registered with the provider — a self-registered provider
	// that only managed to register the login/invite callback (some
	// Mastodon-API-compatible servers reject multiple redirect_uris) must hide
	// its "Link" button rather than send users into a redirect Mastodon will
	// reject.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('oidc_providers') WHERE name='link_enabled'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE oidc_providers ADD COLUMN link_enabled INTEGER NOT NULL DEFAULT 1")
		}
	}
	// Safety net: kind (#1097, Mastodon-style plain-OAuth2 providers alongside
	// real OIDC) was added after oidc_providers first shipped.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('oidc_providers') WHERE name='kind'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE oidc_providers ADD COLUMN kind TEXT NOT NULL DEFAULT 'oidc'")
		}
	}
	db.Exec(`CREATE TABLE IF NOT EXISTS user_identities (
		user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		issuer_url TEXT NOT NULL,
		subject    TEXT NOT NULL,
		linked_at  DATETIME DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (issuer_url, subject)
	)`)
	db.Exec("CREATE INDEX IF NOT EXISTS idx_user_identities_user_id ON user_identities(user_id)")
	db.Exec(`CREATE TABLE IF NOT EXISTS oidc_flows (
		id            TEXT PRIMARY KEY,
		provider_id   INTEGER NOT NULL,
		state         TEXT NOT NULL,
		nonce         TEXT NOT NULL,
		pkce_verifier TEXT NOT NULL,
		redirect_uri  TEXT NOT NULL,
		invite_token  TEXT,
		link_user_id  INTEGER,
		expires_at    INTEGER NOT NULL
	)`)
	// Safety net: link_user_id (#1096, "link OIDC to an existing account")
	// was added after oidc_flows first shipped — ensure it exists even on a
	// DB that already had the table from an earlier oidc_flows CREATE.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('oidc_flows') WHERE name='link_user_id'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE oidc_flows ADD COLUMN link_user_id INTEGER")
		}
	}
	// v32: optional category filter on iCal fetch sources (#1187). When set,
	// only VEVENTs whose CATEGORIES intersect the filter (case-insensitively)
	// are imported; empty/unset keeps today's behavior (import everything).
	// Stored as a JSON array, same shape as fetch_sources.tags.
	if !applied(32) {
		db.Exec("ALTER TABLE fetch_sources ADD COLUMN category_filter TEXT")
		mark(32)
	}
	// Safety net: ensure fetch_sources.category_filter exists even if v32
	// was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('fetch_sources') WHERE name='category_filter'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE fetch_sources ADD COLUMN category_filter TEXT")
		}
	}
	// v33: event_series.cadence (#1185) — a single free-text, human-readable
	// description of how often a series recurs (e.g. "every 2nd + 4th
	// Thursday, except holidays"), shown to visitors. Disclosure-only: it
	// does not generate occurrences — instance create/edit/cancel remains
	// the actual mechanism, which is what makes exceptions like "except
	// holidays" correct by construction (the org just doesn't create /
	// cancels that instance).
	if !applied(33) {
		db.Exec("ALTER TABLE event_series ADD COLUMN cadence TEXT NOT NULL DEFAULT ''")
		mark(33)
	}
	// Safety net: ensure event_series.cadence exists even if v33 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('event_series') WHERE name='cadence'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE event_series ADD COLUMN cadence TEXT NOT NULL DEFAULT ''")
		}
	}
	// v34: invite_links.target_user_id (#1190) — when set, this invite is a
	// publisher *reconnect* link rather than a fresh-account invite:
	// redeemPublisherInvite rotates that existing user's API key instead of
	// creating a new user/org-membership. Lets an admin/org-member hand a
	// client (e.g. wp-dansal) a self-redeemable reconnect link via the same
	// POST /api/v1/invites/{token}/publisher endpoint, instead of hand-copying
	// a raw regenerated key.
	if !applied(34) {
		db.Exec("ALTER TABLE invite_links ADD COLUMN target_user_id INTEGER")
		mark(34)
	}
	// Safety net: ensure invite_links.target_user_id exists even if v34 was
	// pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('invite_links') WHERE name='target_user_id'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE invite_links ADD COLUMN target_user_id INTEGER")
		}
	}
	// v35 (#1232): per-entry difficulty on timetable_entries, reusing the
	// same beginner/advanced/profi enum as events.workshop_difficulty — a
	// single event-wide difficulty was too coarse for multi-workshop
	// timetables. '' means "not set" (the admin editor's 3-slot widget
	// starts all-grey).
	if !applied(35) {
		db.Exec("ALTER TABLE timetable_entries ADD COLUMN difficulty TEXT NOT NULL DEFAULT '' CHECK(difficulty IN ('','beginner','advanced','profi'))")
		mark(35)
	}
	// Safety net: ensure timetable_entries.difficulty exists even if v35 was
	// pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('timetable_entries') WHERE name='difficulty'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE timetable_entries ADD COLUMN difficulty TEXT NOT NULL DEFAULT '' CHECK(difficulty IN ('','beginner','advanced','profi'))")
		}
	}
	// v36 (#1246): index events.fetch_source_id — findExistingEvent's tier-5
	// fuzzy-review fallback (dedup.go) filters on it, and with no index that
	// was a full table scan on every dedup-tier-1-4 miss during import.
	// Retrofitted onto an existing column (not paired with a new one), so no
	// ALTER TABLE / pragma_table_info check is needed here — just the index.
	if !applied(36) {
		db.Exec("CREATE INDEX IF NOT EXISTS idx_events_fetch_source_id ON events(fetch_source_id)")
		mark(36)
	}
	// Safety net: ensure the index exists even if v36 was pre-marked.
	db.Exec("CREATE INDEX IF NOT EXISTS idx_events_fetch_source_id ON events(fetch_source_id)")

	// v37 (#1270): per-entry timetable CRUD + optimistic-concurrency
	// versioning — the server-side foundation for a planned collaborative
	// festival timetable editor (several org members editing the same
	// event's schedule at once). The existing bulk endpoints (add/replace-
	// all/delete-all) can't support that safely: two editors' overlapping
	// PUTs silently clobber each other with no way to detect it. version
	// starts at 1 and increments on every successful per-entry PUT; a
	// request carrying a stale version gets 409 Conflict instead of
	// overwriting. updated_at/updated_by stay at their zero values for rows
	// only ever touched by the bulk endpoints, which don't carry per-row
	// attribution the way a granular edit does.
	if !applied(37) {
		db.Exec("ALTER TABLE timetable_entries ADD COLUMN updated_at INTEGER NOT NULL DEFAULT 0")
		db.Exec("ALTER TABLE timetable_entries ADD COLUMN updated_by TEXT NOT NULL DEFAULT ''")
		db.Exec("ALTER TABLE timetable_entries ADD COLUMN version INTEGER NOT NULL DEFAULT 1")
		mark(37)
	}
	// Safety net: ensure all three columns exist even if v37 was pre-marked.
	for _, col := range []struct{ name, def string }{
		{"updated_at", "INTEGER NOT NULL DEFAULT 0"},
		{"updated_by", "TEXT NOT NULL DEFAULT ''"},
		{"version", "INTEGER NOT NULL DEFAULT 1"},
	} {
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('timetable_entries') WHERE name=?", col.name).Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE timetable_entries ADD COLUMN " + col.name + " " + col.def)
		}
	}

	// v38 (#1278): persist the admin timetable editor's room-column drag
	// order (#1237). JSON array of location IDs in display order; NULL/empty
	// means "derive the default building→room order server-side" (same as
	// timetable_tracks' NULL/empty meaning "use the default palette").
	if !applied(38) {
		db.Exec("ALTER TABLE events ADD COLUMN timetable_room_order TEXT")
		mark(38)
	}
	// Safety net: ensure events.timetable_room_order exists even if v38 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='timetable_room_order'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE events ADD COLUMN timetable_room_order TEXT")
		}
	}

	// v39 (#1290): free-text description of a dance style, admin-editable via
	// /admin/dances, used to build a default event description when the
	// event itself has none.
	if !applied(39) {
		db.Exec("ALTER TABLE dances ADD COLUMN description TEXT NOT NULL DEFAULT ''")
		mark(39)
	}
	// Safety net: ensure dances.description exists even if v39 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('dances') WHERE name='description'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE dances ADD COLUMN description TEXT NOT NULL DEFAULT ''")
		}
	}

	// v40 (#1306): matrix_rooms maps a Matrix user ID to the DM room
	// sendMatrixMessage already created for them, so repeat sends reuse it
	// instead of createRoom-ing a fresh room (and a fresh invite) every time.
	if !applied(40) {
		db.Exec(`CREATE TABLE IF NOT EXISTS matrix_rooms (
			matrix_id  TEXT    PRIMARY KEY,
			room_id    TEXT    NOT NULL,
			created_at INTEGER NOT NULL DEFAULT (unixepoch())
		)`)
		mark(40)
	}
	// Safety net: ensure matrix_rooms table exists even if v40 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='matrix_rooms'").Scan(&n)
		if n == 0 {
			db.Exec(`CREATE TABLE IF NOT EXISTS matrix_rooms (
				matrix_id  TEXT    PRIMARY KEY,
				room_id    TEXT    NOT NULL,
				created_at INTEGER NOT NULL DEFAULT (unixepoch())
			)`)
		}
	}
	// v41 (#1333 phase 1): pending_fetch_suggestions — anonymous suggestions of
	// a new .ics/.json feed to import, awaiting admin/org-member approval.
	if !applied(41) {
		db.Exec(`CREATE TABLE IF NOT EXISTS pending_fetch_suggestions (
			id                INTEGER PRIMARY KEY AUTOINCREMENT,
			token             TEXT NOT NULL UNIQUE,
			email             TEXT NOT NULL,
			feed_url          TEXT NOT NULL,
			feed_type         TEXT NOT NULL,
			event_count       INTEGER NOT NULL DEFAULT 0,
			org_id            INTEGER REFERENCES organizations(id) ON DELETE CASCADE,
			org_name          TEXT NOT NULL DEFAULT '',
			org_actor_name    TEXT NOT NULL DEFAULT '',
			org_description   TEXT NOT NULL DEFAULT '',
			org_website       TEXT NOT NULL DEFAULT '',
			org_contact_email TEXT NOT NULL DEFAULT '',
			location_mappings TEXT NOT NULL DEFAULT '[]',
			status            TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','approved','rejected')),
			created_at        DATETIME DEFAULT CURRENT_TIMESTAMP
		)`)
		mark(41)
	}
	// Safety net: ensure pending_fetch_suggestions exists even if v41 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='pending_fetch_suggestions'").Scan(&n)
		if n == 0 {
			db.Exec(`CREATE TABLE IF NOT EXISTS pending_fetch_suggestions (
				id                INTEGER PRIMARY KEY AUTOINCREMENT,
				token             TEXT NOT NULL UNIQUE,
				email             TEXT NOT NULL,
				feed_url          TEXT NOT NULL,
				feed_type         TEXT NOT NULL,
				event_count       INTEGER NOT NULL DEFAULT 0,
				org_id            INTEGER REFERENCES organizations(id) ON DELETE CASCADE,
				org_name          TEXT NOT NULL DEFAULT '',
				org_actor_name    TEXT NOT NULL DEFAULT '',
				org_description   TEXT NOT NULL DEFAULT '',
				org_website       TEXT NOT NULL DEFAULT '',
				org_contact_email TEXT NOT NULL DEFAULT '',
				location_mappings TEXT NOT NULL DEFAULT '[]',
				status            TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','approved','rejected')),
				created_at        DATETIME DEFAULT CURRENT_TIMESTAMP
			)`)
		}
	}

	if !applied(42) {
		db.Exec("ALTER TABLE events ADD COLUMN reservation_requested INTEGER DEFAULT 0")
		mark(42)
	}
	// Safety net: ensure events.reservation_requested exists even if v42 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='reservation_requested'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE events ADD COLUMN reservation_requested INTEGER DEFAULT 0")
		}
	}

	// v43: owner_media — external media links for musicians/orgs/locations (#1360/#1361).
	const ownerMediaSchema = `CREATE TABLE IF NOT EXISTS owner_media (
		id         INTEGER PRIMARY KEY AUTOINCREMENT,
		owner_type TEXT NOT NULL CHECK(owner_type IN ('musician','organization','location')),
		owner_id   INTEGER NOT NULL,
		kind       TEXT NOT NULL DEFAULT 'other',
		title      TEXT NOT NULL DEFAULT '',
		url        TEXT NOT NULL,
		sort_order INTEGER NOT NULL DEFAULT 0
	)`
	if !applied(43) {
		db.Exec(ownerMediaSchema)
		mark(43)
	}
	// Safety net: ensure owner_media exists even if v43 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='owner_media'").Scan(&n)
		if n == 0 {
			db.Exec(ownerMediaSchema)
		}
		db.Exec("CREATE INDEX IF NOT EXISTS idx_owner_media_owner ON owner_media(owner_type, owner_id, sort_order)")
	}

	// v44 (#1366): per-API-key HMAC request signing. signing_secret_enc holds
	// the secret encrypted at rest (see signing.go); require_signature gates
	// enforcement per key, off by default so existing publishers are
	// unaffected until they opt in.
	if !applied(44) {
		db.Exec("ALTER TABLE api_keys ADD COLUMN signing_secret_enc TEXT")
		db.Exec("ALTER TABLE api_keys ADD COLUMN require_signature INTEGER NOT NULL DEFAULT 0")
		mark(44)
	}
	// Safety net: ensure api_keys.signing_secret_enc/require_signature exist even if v44 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('api_keys') WHERE name='signing_secret_enc'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE api_keys ADD COLUMN signing_secret_enc TEXT")
		}
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('api_keys') WHERE name='require_signature'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE api_keys ADD COLUMN require_signature INTEGER NOT NULL DEFAULT 0")
		}
	}
	// v45 (#1370): publisher webhook subscriptions — push-based reverse sync.
	const publisherWebhooksSchema = `CREATE TABLE IF NOT EXISTS publisher_webhooks (
		id                   INTEGER PRIMARY KEY AUTOINCREMENT,
		publisher_id         INTEGER NOT NULL,
		url                  TEXT NOT NULL,
		event_types          TEXT NOT NULL DEFAULT '*',
		active               INTEGER NOT NULL DEFAULT 1,
		consecutive_failures INTEGER NOT NULL DEFAULT 0,
		last_delivery_at     INTEGER,
		last_error           TEXT NOT NULL DEFAULT '',
		created_at           INTEGER NOT NULL,
		updated_at           INTEGER NOT NULL,
		FOREIGN KEY (publisher_id) REFERENCES users(id) ON DELETE CASCADE
	)`
	if !applied(45) {
		db.Exec(publisherWebhooksSchema)
		mark(45)
	}
	// Safety net: ensure publisher_webhooks exists even if v45 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='publisher_webhooks'").Scan(&n)
		if n == 0 {
			db.Exec(publisherWebhooksSchema)
		}
		db.Exec("CREATE INDEX IF NOT EXISTS idx_publisher_webhooks_publisher ON publisher_webhooks(publisher_id)")
	}

	// v46: owner_gallery — uploaded pictures for musicians (#1362). Polymorphic
	// like owner_media so orgs/venues can follow without a schema change; the
	// files live in <images_dir>/gallery/{id}.<ext>.
	if !applied(46) {
		db.Exec(ownerGallerySchema)
		mark(46)
	}
	// Safety net: ensure owner_gallery exists even if v46 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='owner_gallery'").Scan(&n)
		if n == 0 {
			db.Exec(ownerGallerySchema)
		}
		db.Exec("CREATE INDEX IF NOT EXISTS idx_owner_gallery_owner ON owner_gallery(owner_type, owner_id, sort_order)")
	}

	// v47 (#1433): preserve canonical public URLs when an event or location is
	// merged. Explicit records are required because hard deletes otherwise lose
	// the old ID before the web layer can redirect a visitor or crawler.
	const entityRedirectsSchema = `CREATE TABLE IF NOT EXISTS entity_redirects (
		entity     TEXT NOT NULL CHECK(entity IN ('event','location')),
		old_id     INTEGER NOT NULL,
		new_id     INTEGER NOT NULL,
		created_at INTEGER NOT NULL,
		PRIMARY KEY(entity, old_id)
	)`
	if !applied(47) {
		db.Exec(entityRedirectsSchema)
		mark(47)
	}
	// Safety net: a database may have its migration marker without the table.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='entity_redirects'").Scan(&n)
		if n == 0 {
			db.Exec(entityRedirectsSchema)
		}
	}
	// #1483: per-source licence/attribution/opt-out (compliance G9, phase-65).
	if !applied(48) {
		db.Exec("ALTER TABLE fetch_sources ADD COLUMN licence TEXT NOT NULL DEFAULT ''")
		db.Exec("ALTER TABLE fetch_sources ADD COLUMN attribution TEXT NOT NULL DEFAULT ''")
		db.Exec("ALTER TABLE fetch_sources ADD COLUMN terms_url TEXT NOT NULL DEFAULT ''")
		db.Exec("ALTER TABLE fetch_sources ADD COLUMN opt_out INTEGER NOT NULL DEFAULT 0")
		mark(48)
	}
	// Safety net: ensure each column exists even if migration 48 was pre-marked.
	for _, col := range []string{"licence", "attribution", "terms_url"} {
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('fetch_sources') WHERE name=?", col).Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE fetch_sources ADD COLUMN " + col + " TEXT NOT NULL DEFAULT ''")
		}
	}
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('fetch_sources') WHERE name='opt_out'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE fetch_sources ADD COLUMN opt_out INTEGER NOT NULL DEFAULT 0")
		}
	}
	// #1545: a feed that robots.txt disallows needs an explicit, recorded
	// acknowledgement, and is then fetched on manual action only (never by fetch-all).
	robotsAckCols := []string{"robots_ack_at", "robots_ack_by", "robots_ack_reason", "robots_ack_rule"}
	if !applied(49) {
		for _, col := range robotsAckCols {
			db.Exec("ALTER TABLE fetch_sources ADD COLUMN " + col + " TEXT NOT NULL DEFAULT ''")
		}
		mark(49)
	}
	// Safety net: ensure each robots column exists even if migration 49 was pre-marked.
	for _, col := range robotsAckCols {
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('fetch_sources') WHERE name=?", col).Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE fetch_sources ADD COLUMN " + col + " TEXT NOT NULL DEFAULT ''")
		}
	}

	// Migration v50 (#1578): per-source import window. Existing sources get the
	// defaults (1 day back, 365 days ahead); see fetch_window.go.
	if !applied(50) {
		db.Exec("ALTER TABLE fetch_sources ADD COLUMN max_past_days INTEGER NOT NULL DEFAULT 1")
		db.Exec("ALTER TABLE fetch_sources ADD COLUMN max_future_days INTEGER NOT NULL DEFAULT 365")
		mark(50)
	}
	// Migration v51 (#1578): the feed's VEVENT SEQUENCE on each event, used to
	// skip re-imports whose revision count hasn't changed.
	if !applied(51) {
		db.Exec("ALTER TABLE events ADD COLUMN ical_sequence INTEGER NOT NULL DEFAULT 0")
		mark(51)
	}
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='ical_sequence'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE events ADD COLUMN ical_sequence INTEGER NOT NULL DEFAULT 0")
		}
	}
	// #1612: no_live_music, a per-event flag (tri-state with musicians).
	if !applied(52) {
		db.Exec("ALTER TABLE events ADD COLUMN no_live_music INTEGER NOT NULL DEFAULT 0")
		mark(52)
	}
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='no_live_music'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE events ADD COLUMN no_live_music INTEGER NOT NULL DEFAULT 0")
		}
	}
	// #1809: the applicant's language, so the registration emails are sent
	// in it. Empty for rows from before this column (sent in the site default).
	if !applied(53) {
		db.Exec("ALTER TABLE pending_registrations ADD COLUMN lang TEXT NOT NULL DEFAULT ''")
		mark(53)
	}
	// Safety net: ensure the lang column exists even if migration 53 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('pending_registrations') WHERE name='lang'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE pending_registrations ADD COLUMN lang TEXT NOT NULL DEFAULT ''")
		}
	}
	// #1888: how a session was started (password, magic, passkey, oidc,
	// cert), so a recent non-password login may set a new password without
	// the old one. Empty for sessions from before this column.
	if !applied(54) {
		db.Exec("ALTER TABLE tokens ADD COLUMN login_method TEXT NOT NULL DEFAULT ''")
		mark(54)
	}
	// Safety net: ensure login_method exists even if migration 54 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('tokens') WHERE name='login_method'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE tokens ADD COLUMN login_method TEXT NOT NULL DEFAULT ''")
		}
	}
	// #1942, #1943: per-language tag synonyms and extra fediverse hashtags,
	// both JSON, seeded from tags.yaml. seedDefaultTags already ran above,
	// so ensureTagVocabColumns was called before it; this block records the
	// version, and the call doubles as the safety net.
	if !applied(55) {
		ensureTagVocabColumns(db)
		mark(55)
	}
	ensureTagVocabColumns(db)
	// #1944, #1945: Telegram group announcements — telegram_channel_targets,
	// telegram_channel_posts and organizations.telegram_{chat_id,enabled,lang}.
	// The call is idempotent and doubles as the safety net.
	if !applied(56) {
		ensureTelegramChannelSchema(db)
		mark(56)
	}
	ensureTelegramChannelSchema(db)
	// #1951: website fields are validated on save from now on; normalize what
	// was stored before (scheme-less → https://) and log values that don't
	// parse. Data only, no safety net: render-time weburl.Display in
	// dansal_web already covers any row this misses.
	if !applied(57) {
		fixed, invalid := normalizeStoredWebsites(db)
		if fixed+invalid > 0 {
			logging.Infof("migrate 57: normalized %d website value(s), %d invalid left for a manual fix", fixed, invalid)
		}
		mark(57)
	}
	// #2010: an organization can opt out of being shared through the
	// instance relay and to tag followers (its own followers always get its
	// posts). Stored negated so the default (0) keeps today's behaviour.
	if !applied(58) {
		db.Exec("ALTER TABLE organizations ADD COLUMN relay_opt_out INTEGER NOT NULL DEFAULT 0")
		mark(58)
	}
	// #2017: users.last_active_at (unix seconds) for NodeInfo's active-user
	// counts; seeded from the tokens still on record.
	if !applied(59) {
		db.Exec("ALTER TABLE users ADD COLUMN last_active_at INTEGER")
		db.Exec("UPDATE users SET last_active_at=(SELECT MAX(last_seen_at) FROM tokens WHERE tokens.user_id=users.id) WHERE last_active_at IS NULL")
		mark(59)
	}
	// Safety net: ensure last_active_at exists even if migration 59 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('users') WHERE name='last_active_at'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE users ADD COLUMN last_active_at INTEGER")
		}
	}
	// #2027: free-text accessibility note per venue/room.
	if !applied(60) {
		db.Exec("ALTER TABLE locations ADD COLUMN accessibility_note TEXT NOT NULL DEFAULT ''")
		mark(60)
	}
	// Safety net: ensure accessibility_note exists even if migration 60 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('locations') WHERE name='accessibility_note'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE locations ADD COLUMN accessibility_note TEXT NOT NULL DEFAULT ''")
		}
	}
	// #2044: online and hybrid events. attendance_mode is offline/online/mixed,
	// validated in Go (validAttendanceMode) like food/drink — a CHECK would need
	// a rebuild of the events table.
	if !applied(61) {
		db.Exec("ALTER TABLE events ADD COLUMN attendance_mode TEXT NOT NULL DEFAULT 'offline'")
		db.Exec("ALTER TABLE events ADD COLUMN online_url TEXT NOT NULL DEFAULT ''")
		mark(61)
	}
	// Safety net: ensure both columns exist even if migration 61 was pre-marked.
	for col, ddl := range map[string]string{
		"attendance_mode": "ALTER TABLE events ADD COLUMN attendance_mode TEXT NOT NULL DEFAULT 'offline'",
		"online_url":      "ALTER TABLE events ADD COLUMN online_url TEXT NOT NULL DEFAULT ''",
	} {
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name=?", col).Scan(&n)
		if n == 0 {
			db.Exec(ddl)
		}
	}
	// v62 (#2026): fetch_sources.publish_mode ('auto' publishes imported
	// events at once, 'review' stores new ones unpublished for an admin to
	// publish or reject) and events.import_rejected (a sticky rejection that
	// later imports of the same event keep).
	if !applied(62) {
		db.Exec("ALTER TABLE fetch_sources ADD COLUMN publish_mode TEXT NOT NULL DEFAULT 'auto'")
		db.Exec("ALTER TABLE events ADD COLUMN import_rejected INTEGER NOT NULL DEFAULT 0")
		mark(62)
	}
	// Safety net: ensure both columns exist even if migration 62 was pre-marked.
	for _, c := range []struct{ table, col, ddl string }{
		{"fetch_sources", "publish_mode", "ALTER TABLE fetch_sources ADD COLUMN publish_mode TEXT NOT NULL DEFAULT 'auto'"},
		{"events", "import_rejected", "ALTER TABLE events ADD COLUMN import_rejected INTEGER NOT NULL DEFAULT 0"},
	} {
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('"+c.table+"') WHERE name=?", c.col).Scan(&n)
		if n == 0 {
			db.Exec(c.ddl)
		}
	}
	// v63 (#2028): upcoming events that vanished from their feed.
	// source_missing_since: first successful run that no longer delivered
	// the event; source_missing_handled: the second miss acted on (flag or
	// cancel). missing_action per source; last_event_count for the
	// sharp-drop guard.
	if !applied(63) {
		for _, ddl := range missingColumnsDDL {
			db.Exec(ddl[2])
		}
		mark(63)
	}
	for _, c := range missingColumnsDDL { // safety net
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('"+c[0]+"') WHERE name=?", c[1]).Scan(&n)
		if n == 0 {
			db.Exec(c[2])
		}
	}
	// v64 (#2034): remote images (Pixelfed photos tagged with an event's
	// hashtag), staged for admin approval. Only the reference is kept.
	if !applied(64) {
		db.Exec(eventRemoteImagesDDL)
		mark(64)
	}
	db.Exec(eventRemoteImagesDDL) // safety net (IF NOT EXISTS)
	// #2043: collections (named event views).
	if !applied(65) {
		db.Exec(collectionsDDL)
		mark(65)
	}
	db.Exec(collectionsDDL) // safety net (IF NOT EXISTS)
	// Safety net: ensure relay_opt_out exists even if migration 58 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('organizations') WHERE name='relay_opt_out'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE organizations ADD COLUMN relay_opt_out INTEGER NOT NULL DEFAULT 0")
		}
	}
	// Safety net: ensure the window columns exist even if migration 50 was pre-marked.
	for col, def := range map[string]string{"max_past_days": "1", "max_future_days": "365"} {
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('fetch_sources') WHERE name=?", col).Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE fetch_sources ADD COLUMN " + col + " INTEGER NOT NULL DEFAULT " + def)
		}
	}
	// #2024: fetch_sources.type gains 'activitypub'. Last, so every column
	// the rebuild copies (incl. v62's publish_mode) exists by now.
	migrateFetchSourcesActivityPubType()

	// v66 (#2145): table_versions + triggers for the list ETags.
	if !applied(66) {
		ensureTableVersions()
		mark(66)
	}
	// Safety net, after every table rebuild above (a rebuild drops the
	// rebuilt table's triggers): IF NOT EXISTS makes this free once in place.
	ensureTableVersions()

	// v67 (#2136): per-event Matrix board rooms.
	if !applied(67) {
		db.Exec(matrixEventRoomsDDL)
		mark(67)
	}
	// Safety net: IF NOT EXISTS, free once in place.
	db.Exec(matrixEventRoomsDDL)

	// v68 (#2187): events.location_geohash from the inherited coordinates —
	// events in rooms never got one. Data only; a fresh install has no
	// events, so createTables pre-marking it is harmless.
	if !applied(68) {
		backfillEventLocationGeohash()
		mark(68)
	}

	// v69: the venue a suggestion created (#2204), so the approval form can
	// say "new venue" and offer existing ones instead. No FK: the row may be
	// merged away; the check compares it with events.location_id.
	if !applied(69) {
		db.Exec("ALTER TABLE events ADD COLUMN suggested_location_id INTEGER")
		mark(69)
	}
	{ // safety net: createTables may have pre-marked 69 on an old DB
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='suggested_location_id'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE events ADD COLUMN suggested_location_id INTEGER")
		}
	}

	// v70: musician name variants (#2202), like location_aliases (#740).
	if !applied(70) {
		db.Exec(musicianAliasesSchema)
		mark(70)
	}
	{ // safety net: createTables may have pre-marked 70 on an old DB
		var n int
		db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='musician_aliases'").Scan(&n)
		if n == 0 {
			db.Exec(musicianAliasesSchema)
		}
		db.Exec("CREATE INDEX IF NOT EXISTS idx_musician_aliases_alias ON musician_aliases(alias)")
	}

	// v71: dances.slug for the public /dances/{slug} pages (#2230).
	if !applied(71) {
		db.Exec("ALTER TABLE dances ADD COLUMN slug TEXT NOT NULL DEFAULT ''")
		mark(71)
	}
	{ // safety net: createTables may have pre-marked 71 on an old DB
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('dances') WHERE name='slug'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE dances ADD COLUMN slug TEXT NOT NULL DEFAULT ''")
		}
		backfillDanceSlugs()
		db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_dances_slug ON dances(slug) WHERE slug != ''")
	}

	// v72 (#2238): the geohash index on locations is a plain lookup index.
	// The old UNIQUE one (top-level venues, v15) only ever existed on fresh
	// installs -- on older DBs its CREATE failed silently on duplicates --
	// and it made a suggested venue next to an existing one fail with a raw
	// SQL error, where #2204 wants it stored and flagged. Nearby venues are
	// now caught by checkGeohashAvailable (API, 409 unless allow_nearby) and
	// the venue check (suggestions, imports).
	if !applied(72) {
		db.Exec("DROP INDEX IF EXISTS idx_locations_geohash_toplevel")
		db.Exec("CREATE INDEX IF NOT EXISTS idx_locations_geohash ON locations(geohash)")
		mark(72)
	}
	{ // safety net: createTables may have pre-marked 72 on an old DB
		db.Exec("DROP INDEX IF EXISTS idx_locations_geohash_toplevel")
		db.Exec("CREATE INDEX IF NOT EXISTS idx_locations_geohash ON locations(geohash)")
	}

	// v73: how a suggestion's manage token was handed out (#2379): 'email',
	// 'api' or '' (unknown/not handed out).
	if !applied(73) {
		db.Exec("ALTER TABLE events ADD COLUMN suggestion_token_via TEXT NOT NULL DEFAULT ''")
		mark(73)
	}
	{ // safety net: createTables may have pre-marked 73 on an old DB
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='suggestion_token_via'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE events ADD COLUMN suggestion_token_via TEXT NOT NULL DEFAULT ''")
		}
	}

	// v74: login hardening (#2384) — a time-based lock after failed logins and
	// the provider an external identity was verified by.
	addLoginHardeningColumns()
	if !applied(74) {
		mark(74)
	}

	// #2189: keep this last — every block above has run by now.
	if legacyMigrations {
		convertLegacySchemaMigrations(seenVersions)
	}
}

// addLoginHardeningColumns adds the v74 columns where they are missing; it
// runs on every start, so it is its own safety net (#2384).
//
// users.locked_until (epoch) is the lock set by too many failed passwords,
// apart from disabled, which only an admin sets. user_identities.provider_id
// names the provider that verified the identity; existing rows get the
// provider of their issuer, an instance-wide one first, and stay NULL when
// several org-scoped ones could be meant.
func addLoginHardeningColumns() {
	missing := func(table, col string) bool {
		var n int
		if err := db.QueryRow("SELECT COUNT(*) FROM pragma_table_info(?) WHERE name=?", table, col).Scan(&n); err != nil {
			logging.Errorf("v74: check %s.%s: %v", table, col, err)
			return false
		}
		return n == 0
	}
	if missing("users", "locked_until") {
		if _, err := db.Exec("ALTER TABLE users ADD COLUMN locked_until INTEGER"); err != nil {
			logging.Errorf("v74: users.locked_until: %v", err)
		}
	}
	if missing("user_identities", "provider_id") {
		if _, err := db.Exec("ALTER TABLE user_identities ADD COLUMN provider_id INTEGER"); err != nil {
			logging.Errorf("v74: user_identities.provider_id: %v", err)
			return
		}
		if _, err := db.Exec(`UPDATE user_identities SET provider_id = COALESCE(
			(SELECT MIN(p.id) FROM oidc_providers p
			 WHERE p.org_id IS NULL AND rtrim(p.issuer_url,'/') = rtrim(user_identities.issuer_url,'/')),
			(SELECT MIN(p.id) FROM oidc_providers p
			 WHERE rtrim(p.issuer_url,'/') = rtrim(user_identities.issuer_url,'/')
			 HAVING COUNT(*) = 1))`); err != nil {
			logging.Errorf("v74: bind identities to providers: %v", err)
		}
	}
}

// schemaMigrationsLegacy reports whether schema_migrations is the legacy
// table (id, migration_name, applied_at) found on dev/test/prod: it predates
// the versioned table, and CREATE TABLE IF NOT EXISTS in createTables left it
// in place (#2189).
func schemaMigrationsLegacy() bool {
	var tbl, col int
	db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='schema_migrations'").Scan(&tbl)
	db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('schema_migrations') WHERE name='version'").Scan(&col)
	return tbl > 0 && col == 0
}

// convertLegacySchemaMigrations renames the legacy table to
// schema_migrations_legacy (rows kept), creates the versioned table and
// records versions, which migrateDB has just run. From the next start on,
// every block runs once, as designed (#2189). One transaction on a dedicated
// connection: a failure leaves the legacy table as it was.
func convertLegacySchemaMigrations(versions []int) {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		logging.Errorf("convertLegacySchemaMigrations: get conn: %v", err)
		return
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		logging.Errorf("convertLegacySchemaMigrations: begin: %v", err)
		return
	}
	stmts := []string{
		`DROP TABLE IF EXISTS schema_migrations_legacy`,
		`ALTER TABLE schema_migrations RENAME TO schema_migrations_legacy`,
		`CREATE TABLE schema_migrations (
			version    INTEGER PRIMARY KEY,
			applied_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			tx.Rollback()
			logging.Errorf("convertLegacySchemaMigrations: %v", err)
			return
		}
	}
	for _, v := range versions {
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO schema_migrations(version) VALUES(?)", v); err != nil {
			tx.Rollback()
			logging.Errorf("convertLegacySchemaMigrations: version %d: %v", v, err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		logging.Errorf("convertLegacySchemaMigrations: commit: %v", err)
		return
	}
	logging.Infof("schema_migrations: converted the legacy table, %d versions recorded; the old one is kept as schema_migrations_legacy", len(versions))
}

// migrateEventTagsFK adds FOREIGN KEY (tag) REFERENCES tags(slug) ON DELETE CASCADE
// to event_tags. Orphaned rows are deleted first so the new FK is not violated.
func migrateEventTagsFK() {
	var schema string
	db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='event_tags'").Scan(&schema)
	if strings.Contains(schema, "REFERENCES tags") {
		return
	}
	db.Exec("DELETE FROM event_tags WHERE tag NOT IN (SELECT slug FROM tags)")
	conn, err := db.Conn(context.Background())
	if err != nil {
		logging.Errorf("migrateEventTagsFK: get conn: %v", err)
		return
	}
	defer conn.Close()
	ctx := context.Background()
	conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF")
	stmts := []string{
		`CREATE TABLE event_tags_new (
			event_id INTEGER NOT NULL,
			tag TEXT NOT NULL,
			PRIMARY KEY (event_id, tag),
			FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE,
			FOREIGN KEY (tag) REFERENCES tags(slug) ON DELETE CASCADE
		)`,
		`INSERT INTO event_tags_new SELECT event_id, tag FROM event_tags`,
		`DROP TABLE event_tags`,
		`ALTER TABLE event_tags_new RENAME TO event_tags`,
	}
	for _, s := range stmts {
		if _, err := conn.ExecContext(ctx, s); err != nil {
			conn.ExecContext(ctx, "PRAGMA foreign_keys=ON")
			logging.Errorf("migrateEventTagsFK: %v", err)
			return
		}
	}
	conn.ExecContext(ctx, "PRAGMA foreign_keys=ON")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_event_tags_tag ON event_tags(tag, event_id)")
	logging.Infof("migrateEventTagsFK: added FK from event_tags.tag to tags.slug")
}

// migrateEventTagsDropTagFK rebuilds event_tags without the FK on tag → tags.slug
// so feed-provided category slugs are preserved rather than rejected or filtered.
// Idempotent: no-op when the schema no longer references tags.
func migrateEventTagsDropTagFK() {
	var schema string
	db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='event_tags'").Scan(&schema)
	if !strings.Contains(schema, "REFERENCES tags") {
		return
	}
	conn, err := db.Conn(context.Background())
	if err != nil {
		logging.Errorf("migrateEventTagsDropTagFK: get conn: %v", err)
		return
	}
	defer conn.Close()
	ctx := context.Background()
	conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF")
	stmts := []string{
		`CREATE TABLE event_tags_new (
			event_id INTEGER NOT NULL,
			tag TEXT NOT NULL,
			PRIMARY KEY (event_id, tag),
			FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE
		)`,
		`INSERT INTO event_tags_new SELECT event_id, tag FROM event_tags`,
		`DROP TABLE event_tags`,
		`ALTER TABLE event_tags_new RENAME TO event_tags`,
	}
	for _, s := range stmts {
		if _, err := conn.ExecContext(ctx, s); err != nil {
			conn.ExecContext(ctx, "PRAGMA foreign_keys=ON")
			logging.Errorf("migrateEventTagsDropTagFK: %v", err)
			return
		}
	}
	conn.ExecContext(ctx, "PRAGMA foreign_keys=ON")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_event_tags_tag ON event_tags(tag, event_id)")
	logging.Infof("migrateEventTagsDropTagFK: removed FK from event_tags.tag to tags.slug")
}

// rebuildTable runs a CHECK-widening table rebuild (create shadow, copy rows,
// drop original, rename shadow into place) for the migrate*Type/EnumChecks
// functions below. #1419: these used to run as loose statements with no
// transaction, so one failure mid-sequence left the shadow table behind and
// every later rebuild of that table failed at startup with "table x_chk
// already exists" (only visible in the journal). Now a leftover shadow from
// an older failed run is dropped first, and the sequence runs in a single
// transaction on a dedicated connection, so a failure rolls back cleanly and
// the next startup simply retries.
func rebuildTable(shadow string, stmts []string) error {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("get conn: %w", err)
	}
	defer conn.Close()
	// PRAGMA foreign_keys is a no-op inside a transaction: toggle it outside.
	conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF")
	defer conn.ExecContext(ctx, "PRAGMA foreign_keys=ON")
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DROP TABLE IF EXISTS "+shadow); err != nil {
		return err
	}
	for _, st := range stmts {
		if _, err := tx.ExecContext(ctx, st); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// migrateFetchSourcesTypeCheck adds CHECK(type IN (...)) to fetch_sources.type.
// Any row with a now-invalid type is coerced to 'ical' before the rebuild.
func migrateFetchSourcesTypeCheck() {
	var schema string
	db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='fetch_sources'").Scan(&schema)
	if strings.Contains(schema, "CHECK(type IN") || strings.Contains(schema, "CHECK (type IN") {
		return
	}
	if err := rebuildTable("fetch_sources_chk", []string{
		`CREATE TABLE fetch_sources_chk (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			url TEXT UNIQUE NOT NULL,
			type TEXT NOT NULL DEFAULT 'ical' CHECK(type IN ('ical','json','folkdance-json','gancio-json','rss')),
			tags TEXT,
			organization_id INTEGER REFERENCES organizations(id) ON DELETE SET NULL,
			last_fetched_at INTEGER,
			last_result TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			template_id INTEGER,
			template_mode TEXT NOT NULL DEFAULT '',
			template_data TEXT,
			consecutive_failures INTEGER NOT NULL DEFAULT 0,
			dance_ids TEXT DEFAULT '[]',
			created_by_id INTEGER REFERENCES users(id),
			updated_at INTEGER,
			updated_by TEXT DEFAULT ''
		)`,
		`INSERT INTO fetch_sources_chk
			(id, url, type, tags, organization_id, last_fetched_at, last_result,
			 created_at, template_id, template_mode, template_data, consecutive_failures,
			 dance_ids, created_by_id, updated_at, updated_by)
		SELECT id, url,
			CASE WHEN type IN ('ical','json','folkdance-json','gancio-json','rss') THEN type ELSE 'ical' END,
			tags, organization_id, last_fetched_at, last_result,
			created_at, template_id, template_mode, template_data,
			COALESCE(consecutive_failures, 0),
			COALESCE(dance_ids, '[]'),
			created_by_id, updated_at, COALESCE(updated_by, '')
		FROM fetch_sources`,
		`DROP TABLE fetch_sources`,
		`ALTER TABLE fetch_sources_chk RENAME TO fetch_sources`,
	}); err != nil {
		logging.Errorf("migrateFetchSourcesTypeCheck: %v", err)
		return
	}
	db.Exec("CREATE INDEX IF NOT EXISTS idx_fetch_sources_organization_id ON fetch_sources(organization_id)")
	logging.Infof("migrateFetchSourcesTypeCheck: added CHECK constraint to fetch_sources.type")
}

// migrateFetchSourcesKuferType widens fetch_sources.type's CHECK constraint to
// allow 'kufer' (#932), following the exact rebuild pattern used when 'rss'
// was added in migrateFetchSourcesTypeCheck.
func migrateFetchSourcesKuferType() {
	var schema string
	db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='fetch_sources'").Scan(&schema)
	if strings.Contains(schema, "'kufer'") {
		return
	}
	if err := rebuildTable("fetch_sources_chk", []string{
		`CREATE TABLE fetch_sources_chk (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			url TEXT UNIQUE NOT NULL,
			type TEXT NOT NULL DEFAULT 'ical' CHECK(type IN ('ical','json','folkdance-json','gancio-json','rss','kufer')),
			tags TEXT,
			organization_id INTEGER REFERENCES organizations(id) ON DELETE SET NULL,
			last_fetched_at INTEGER,
			last_result TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			template_id INTEGER,
			template_mode TEXT NOT NULL DEFAULT '',
			template_data TEXT,
			consecutive_failures INTEGER NOT NULL DEFAULT 0,
			dance_ids TEXT DEFAULT '[]',
			created_by_id INTEGER REFERENCES users(id),
			updated_at INTEGER,
			updated_by TEXT DEFAULT '',
			kufer_config TEXT
		)`,
		`INSERT INTO fetch_sources_chk
			(id, url, type, tags, organization_id, last_fetched_at, last_result,
			 created_at, template_id, template_mode, template_data, consecutive_failures,
			 dance_ids, created_by_id, updated_at, updated_by, kufer_config)
		SELECT id, url, type, tags, organization_id, last_fetched_at, last_result,
			created_at, template_id, template_mode, template_data,
			COALESCE(consecutive_failures, 0),
			COALESCE(dance_ids, '[]'),
			created_by_id, updated_at, COALESCE(updated_by, ''), NULL
		FROM fetch_sources`,
		`DROP TABLE fetch_sources`,
		`ALTER TABLE fetch_sources_chk RENAME TO fetch_sources`,
	}); err != nil {
		logging.Errorf("migrateFetchSourcesKuferType: %v", err)
		return
	}
	db.Exec("CREATE INDEX IF NOT EXISTS idx_fetch_sources_organization_id ON fetch_sources(organization_id)")
	logging.Infof("migrateFetchSourcesKuferType: added 'kufer' to fetch_sources.type CHECK constraint")
}

// migrateFetchSourcesJcalType widens fetch_sources.type's CHECK constraint to
// allow 'jcal' (#1377), following the exact rebuild pattern used when
// 'kufer' was added in migrateFetchSourcesKuferType.
func migrateFetchSourcesJcalType() {
	var schema string
	db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='fetch_sources'").Scan(&schema)
	if strings.Contains(schema, "'jcal'") {
		return
	}
	if err := rebuildTable("fetch_sources_chk", []string{
		// #1376: dance_ids (an early denormalized column) was dropped in
		// favor of the fetch_source_dances join table, and category_filter
		// was added, both *before* this rebuild is ever actually reached on
		// a real DB (migrateDB() runs every block in sequence every startup)
		// — this rebuild's column list must track the table's real current
		// shape, not the shape it had when this function was first written,
		// or it silently drops category_filter data (and errors out on the
		// no-longer-existent dance_ids, since CREATE TABLE + rebuild happens
		// unconditionally once the version guard above lets it through).
		`CREATE TABLE fetch_sources_chk (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			url TEXT UNIQUE NOT NULL,
			type TEXT NOT NULL DEFAULT 'ical' CHECK(type IN ('ical','json','folkdance-json','gancio-json','rss','kufer','jcal')),
			tags TEXT,
			organization_id INTEGER REFERENCES organizations(id) ON DELETE SET NULL,
			last_fetched_at INTEGER,
			last_result TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			template_id INTEGER,
			template_mode TEXT NOT NULL DEFAULT '',
			template_data TEXT,
			consecutive_failures INTEGER NOT NULL DEFAULT 0,
			created_by_id INTEGER REFERENCES users(id),
			updated_at INTEGER,
			updated_by TEXT DEFAULT '',
			kufer_config TEXT,
			category_filter TEXT
		)`,
		`INSERT INTO fetch_sources_chk
			(id, url, type, tags, organization_id, last_fetched_at, last_result,
			 created_at, template_id, template_mode, template_data, consecutive_failures,
			 created_by_id, updated_at, updated_by, kufer_config, category_filter)
		SELECT id, url, type, tags, organization_id, last_fetched_at, last_result,
			created_at, template_id, template_mode, template_data,
			COALESCE(consecutive_failures, 0),
			created_by_id, updated_at, COALESCE(updated_by, ''), kufer_config, category_filter
		FROM fetch_sources`,
		`DROP TABLE fetch_sources`,
		`ALTER TABLE fetch_sources_chk RENAME TO fetch_sources`,
	}); err != nil {
		logging.Errorf("migrateFetchSourcesJcalType: %v", err)
		return
	}
	db.Exec("CREATE INDEX IF NOT EXISTS idx_fetch_sources_organization_id ON fetch_sources(organization_id)")
	logging.Infof("migrateFetchSourcesJcalType: added 'jcal' to fetch_sources.type CHECK constraint")
}

// eventRemoteImagesDDL is migration 64's table (#2034).
const eventRemoteImagesDDL = `CREATE TABLE IF NOT EXISTS event_remote_images (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	event_id   INTEGER NOT NULL REFERENCES events(id) ON DELETE CASCADE,
	url        TEXT    NOT NULL,
	alt        TEXT    NOT NULL DEFAULT '',
	actor      TEXT    NOT NULL,
	note_id    TEXT    NOT NULL UNIQUE,
	status     TEXT    NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','approved')),
	created_at INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_event_remote_images_event ON event_remote_images(event_id, status)`

// missingColumnsDDL: {table, column, ALTER} of migration 63 (#2028).
var missingColumnsDDL = [][3]string{
	{"events", "source_missing_since", "ALTER TABLE events ADD COLUMN source_missing_since INTEGER"},
	{"events", "source_missing_handled", "ALTER TABLE events ADD COLUMN source_missing_handled INTEGER NOT NULL DEFAULT 0"},
	{"fetch_sources", "missing_action", "ALTER TABLE fetch_sources ADD COLUMN missing_action TEXT NOT NULL DEFAULT 'flag'"},
	{"fetch_sources", "last_event_count", "ALTER TABLE fetch_sources ADD COLUMN last_event_count INTEGER NOT NULL DEFAULT 0"},
}

// fetchSourcesColumns is every fetch_sources column at the time of the
// 'activitypub' rebuild (#2024), in table order.
const fetchSourcesColumns = `id, url, type, tags, organization_id, last_fetched_at, last_result,
	created_at, template_id, template_mode, template_data, consecutive_failures,
	created_by_id, updated_at, updated_by, kufer_config, category_filter, imported_once,
	licence, attribution, terms_url, opt_out, robots_ack_at, robots_ack_by,
	robots_ack_reason, robots_ack_rule, max_past_days, max_future_days, publish_mode,
	missing_action, last_event_count`

// migrateFetchSourcesActivityPubType widens fetch_sources.type's CHECK
// constraint to allow 'activitypub' (#2024): a followed fediverse account
// as an event source. Same rebuild pattern as migrateFetchSourcesJsonldType,
// with every column the table has by now.
func migrateFetchSourcesActivityPubType() {
	var schema string
	db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='fetch_sources'").Scan(&schema)
	if schema == "" || strings.Contains(schema, "'activitypub'") {
		return
	}
	if err := rebuildTable("fetch_sources_chk", []string{
		`CREATE TABLE fetch_sources_chk (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			url TEXT UNIQUE NOT NULL,
			type TEXT NOT NULL DEFAULT 'ical' CHECK(type IN ('ical','json','folkdance-json','gancio-json','rss','kufer','jcal','jsonld','activitypub')),
			tags TEXT,
			organization_id INTEGER REFERENCES organizations(id) ON DELETE SET NULL,
			last_fetched_at INTEGER,
			last_result TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			template_id INTEGER,
			template_mode TEXT NOT NULL DEFAULT '',
			template_data TEXT,
			consecutive_failures INTEGER NOT NULL DEFAULT 0,
			created_by_id INTEGER REFERENCES users(id),
			updated_at INTEGER,
			updated_by TEXT DEFAULT '',
			kufer_config TEXT,
			category_filter TEXT,
			imported_once INTEGER NOT NULL DEFAULT 0,
			licence TEXT NOT NULL DEFAULT '',
			attribution TEXT NOT NULL DEFAULT '',
			terms_url TEXT NOT NULL DEFAULT '',
			opt_out INTEGER NOT NULL DEFAULT 0,
			robots_ack_at TEXT NOT NULL DEFAULT '',
			robots_ack_by TEXT NOT NULL DEFAULT '',
			robots_ack_reason TEXT NOT NULL DEFAULT '',
			robots_ack_rule TEXT NOT NULL DEFAULT '',
			max_past_days INTEGER NOT NULL DEFAULT 1,
			max_future_days INTEGER NOT NULL DEFAULT 365,
			publish_mode TEXT NOT NULL DEFAULT 'auto',
			missing_action TEXT NOT NULL DEFAULT 'flag',
			last_event_count INTEGER NOT NULL DEFAULT 0
		)`,
		`INSERT INTO fetch_sources_chk (` + fetchSourcesColumns + `) SELECT ` + fetchSourcesColumns + ` FROM fetch_sources`,
		`DROP TABLE fetch_sources`,
		`ALTER TABLE fetch_sources_chk RENAME TO fetch_sources`,
	}); err != nil {
		logging.Errorf("migrateFetchSourcesActivityPubType: %v", err)
		return
	}
	db.Exec("CREATE INDEX IF NOT EXISTS idx_fetch_sources_organization_id ON fetch_sources(organization_id)")
	logging.Infof("migrateFetchSourcesActivityPubType: added 'activitypub' to fetch_sources.type CHECK constraint")
}

// migrateFetchSourcesJsonldType widens fetch_sources.type's CHECK constraint
// to allow 'jsonld' (#1376), following the exact rebuild pattern used when
// 'jcal' was added in migrateFetchSourcesJcalType.
func migrateFetchSourcesJsonldType() {
	var schema string
	db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='fetch_sources'").Scan(&schema)
	if strings.Contains(schema, "'jsonld'") {
		return
	}
	// #1419: the safety net in migrateDB() may already have added
	// imported_once while this rebuild was still failing — carry its values
	// over instead of resetting them, so a one-shot jsonld import isn't redone.
	importedOnce := "0"
	var hasImportedOnce int
	db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('fetch_sources') WHERE name='imported_once'").Scan(&hasImportedOnce)
	if hasImportedOnce > 0 {
		importedOnce = "COALESCE(imported_once, 0)"
	}
	if err := rebuildTable("fetch_sources_chk", []string{
		`CREATE TABLE fetch_sources_chk (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			url TEXT UNIQUE NOT NULL,
			type TEXT NOT NULL DEFAULT 'ical' CHECK(type IN ('ical','json','folkdance-json','gancio-json','rss','kufer','jcal','jsonld')),
			tags TEXT,
			organization_id INTEGER REFERENCES organizations(id) ON DELETE SET NULL,
			last_fetched_at INTEGER,
			last_result TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			template_id INTEGER,
			template_mode TEXT NOT NULL DEFAULT '',
			template_data TEXT,
			consecutive_failures INTEGER NOT NULL DEFAULT 0,
			created_by_id INTEGER REFERENCES users(id),
			updated_at INTEGER,
			updated_by TEXT DEFAULT '',
			kufer_config TEXT,
			category_filter TEXT,
			imported_once INTEGER NOT NULL DEFAULT 0
		)`,
		`INSERT INTO fetch_sources_chk
			(id, url, type, tags, organization_id, last_fetched_at, last_result,
			 created_at, template_id, template_mode, template_data, consecutive_failures,
			 created_by_id, updated_at, updated_by, kufer_config, category_filter, imported_once)
		SELECT id, url, type, tags, organization_id, last_fetched_at, last_result,
			created_at, template_id, template_mode, template_data,
			COALESCE(consecutive_failures, 0),
			created_by_id, updated_at, COALESCE(updated_by, ''), kufer_config, category_filter, ` + importedOnce + `
		FROM fetch_sources`,
		`DROP TABLE fetch_sources`,
		`ALTER TABLE fetch_sources_chk RENAME TO fetch_sources`,
	}); err != nil {
		logging.Errorf("migrateFetchSourcesJsonldType: %v", err)
		return
	}
	db.Exec("CREATE INDEX IF NOT EXISTS idx_fetch_sources_organization_id ON fetch_sources(organization_id)")
	logging.Infof("migrateFetchSourcesJsonldType: added 'jsonld' to fetch_sources.type CHECK constraint and imported_once column")
}

// migrateTimetableEntriesBreakType widens timetable_entries.entry_type's CHECK
// constraint to allow 'break' alongside 'bal'/'workshop' (#895). SQLite can't
// alter a CHECK constraint in place, so this rebuilds the table exactly like
// migrateFetchSourcesTypeCheck above.
func migrateTimetableEntriesBreakType() {
	var schema string
	db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='timetable_entries'").Scan(&schema)
	if strings.Contains(schema, "'break'") {
		return
	}
	if err := rebuildTable("timetable_entries_chk", []string{
		`CREATE TABLE timetable_entries_chk (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			event_id INTEGER NOT NULL,
			start_time TEXT NOT NULL,
			end_time TEXT NOT NULL,
			title TEXT NOT NULL,
			description TEXT,
			room TEXT,
			location_id INTEGER,
			musician_id INTEGER,
			instructor_id INTEGER,
			entry_type TEXT NOT NULL DEFAULT 'bal' CHECK(entry_type IN ('bal', 'workshop', 'break')),
			entry_date TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE,
			FOREIGN KEY (location_id) REFERENCES locations(id),
			FOREIGN KEY (musician_id) REFERENCES musicians(id) ON DELETE SET NULL,
			FOREIGN KEY (instructor_id) REFERENCES instructors(id) ON DELETE SET NULL
		)`,
		`INSERT INTO timetable_entries_chk
			(id, event_id, start_time, end_time, title, description, room,
			 location_id, musician_id, instructor_id, entry_type, entry_date, created_at)
		SELECT id, event_id, start_time, end_time, title, description, room,
			location_id, musician_id, instructor_id,
			CASE WHEN entry_type IN ('bal','workshop','break') THEN entry_type ELSE 'bal' END,
			entry_date, created_at
		FROM timetable_entries`,
		`DROP TABLE timetable_entries`,
		`ALTER TABLE timetable_entries_chk RENAME TO timetable_entries`,
	}); err != nil {
		logging.Errorf("migrateTimetableEntriesBreakType: %v", err)
		return
	}
	db.Exec("CREATE INDEX IF NOT EXISTS idx_timetable_event_id ON timetable_entries(event_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_timetable_entries_location_id ON timetable_entries(location_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_timetable_entries_musician_id ON timetable_entries(musician_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_timetable_entries_instructor_id ON timetable_entries(instructor_id)")
	logging.Infof("migrateTimetableEntriesBreakType: added 'break' to timetable_entries.entry_type CHECK constraint")
}

// migrateTimetableEntriesExtendedTypes extends the entry_type CHECK in
// timetable_entries to include 'session', 'dance-workshop', 'musician-workshop'
// for the dedicated timetable editor (#893).
func migrateTimetableEntriesExtendedTypes() {
	var schema string
	db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='timetable_entries'").Scan(&schema)
	if strings.Contains(schema, "'session'") {
		return
	}
	if err := rebuildTable("timetable_entries_chk", []string{
		`CREATE TABLE timetable_entries_chk (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			event_id INTEGER NOT NULL,
			start_time TEXT NOT NULL,
			end_time TEXT NOT NULL,
			title TEXT NOT NULL,
			description TEXT,
			room TEXT,
			location_id INTEGER,
			musician_id INTEGER,
			instructor_id INTEGER,
			entry_type TEXT NOT NULL DEFAULT 'bal' CHECK(entry_type IN ('bal', 'workshop', 'break', 'session', 'dance-workshop', 'musician-workshop')),
			entry_date TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE,
			FOREIGN KEY (location_id) REFERENCES locations(id),
			FOREIGN KEY (musician_id) REFERENCES musicians(id) ON DELETE SET NULL,
			FOREIGN KEY (instructor_id) REFERENCES instructors(id) ON DELETE SET NULL
		)`,
		`INSERT INTO timetable_entries_chk
			(id, event_id, start_time, end_time, title, description, room,
			 location_id, musician_id, instructor_id, entry_type, entry_date, created_at)
		SELECT id, event_id, start_time, end_time, title, description, room,
			location_id, musician_id, instructor_id,
			CASE WHEN entry_type IN ('bal','workshop','break','session','dance-workshop','musician-workshop') THEN entry_type ELSE 'bal' END,
			entry_date, created_at
		FROM timetable_entries`,
		`DROP TABLE timetable_entries`,
		`ALTER TABLE timetable_entries_chk RENAME TO timetable_entries`,
	}); err != nil {
		logging.Errorf("migrateTimetableEntriesExtendedTypes: %v", err)
		return
	}
	db.Exec("CREATE INDEX IF NOT EXISTS idx_timetable_event_id ON timetable_entries(event_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_timetable_entries_location_id ON timetable_entries(location_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_timetable_entries_musician_id ON timetable_entries(musician_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_timetable_entries_instructor_id ON timetable_entries(instructor_id)")
	logging.Infof("migrateTimetableEntriesExtendedTypes: extended timetable_entries.entry_type CHECK constraint")
}

// migrateEventsEnumChecks adds CHECK constraints to events.workshop_difficulty
// and events.availability.
func migrateEventsEnumChecks() {
	var schema string
	db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='events'").Scan(&schema)
	if strings.Contains(schema, "CHECK(workshop_difficulty") || strings.Contains(schema, "CHECK (workshop_difficulty") {
		return
	}
	if err := rebuildTable("events_chk", []string{
		`CREATE TABLE events_chk (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			uid TEXT UNIQUE,
			title TEXT NOT NULL,
			description TEXT,
			start_time INTEGER NOT NULL,
			end_time INTEGER NOT NULL,
			location_id INTEGER,
			organization_id INTEGER,
			has_ball INTEGER DEFAULT 0,
			has_workshop INTEGER DEFAULT 0,
			has_festival INTEGER DEFAULT 0,
			is_cancelled INTEGER DEFAULT 0,
			is_published INTEGER DEFAULT 0,
			short_code TEXT UNIQUE,
			url TEXT,
			source TEXT,
			source_last_modified INTEGER,
			pricing TEXT,
			workshop_difficulty TEXT DEFAULT '' CHECK(workshop_difficulty IN ('','beginner','advanced','profi')),
			booking_url TEXT DEFAULT '',
			availability TEXT DEFAULT '' CHECK(availability IN ('','limited','sold_out')),
			tickets_total INTEGER DEFAULT 0,
			booking_enabled INTEGER DEFAULT 0,
			food TEXT DEFAULT '',
			drink TEXT DEFAULT '',
			floor_condition TEXT DEFAULT '',
			attributes TEXT,
			contact_name TEXT,
			contact_email TEXT,
			suggester_email TEXT DEFAULT '',
			suggestion_token TEXT,
			changed_at INTEGER,
			changed_by TEXT DEFAULT '',
			changed_by_id INTEGER REFERENCES users(id),
			created_by_id INTEGER REFERENCES users(id),
			fetch_source_id INTEGER,
			has_lost_found INTEGER NOT NULL DEFAULT 0,
			expires_at INTEGER,
			location_geohash TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			series_id INTEGER REFERENCES event_series(id) ON DELETE SET NULL,
			needs_duplicate_review INTEGER NOT NULL DEFAULT 0,
			duplicate_of_id INTEGER REFERENCES events(id) ON DELETE SET NULL,
			FOREIGN KEY (location_id)     REFERENCES locations(id),
			FOREIGN KEY (organization_id) REFERENCES organizations(id) ON DELETE SET NULL
		)`,
		`INSERT INTO events_chk
			(id, uid, title, description, start_time, end_time, location_id, organization_id,
			 has_ball, has_workshop, has_festival, is_cancelled, is_published, short_code, url,
			 source, source_last_modified, pricing, workshop_difficulty, booking_url, availability,
			 tickets_total, booking_enabled, food, drink, floor_condition, attributes,
			 contact_name, contact_email, suggester_email, suggestion_token,
			 changed_at, changed_by, changed_by_id, created_by_id, fetch_source_id,
			 location_geohash, created_at, series_id, needs_duplicate_review, duplicate_of_id)
		SELECT id, uid, title, description, start_time, end_time, location_id, organization_id,
			 has_ball, has_workshop, has_festival, is_cancelled, is_published, short_code, url,
			 source, source_last_modified, pricing,
			 CASE WHEN COALESCE(workshop_difficulty,'') IN ('','beginner','advanced','profi')
			      THEN COALESCE(workshop_difficulty,'') ELSE '' END,
			 booking_url,
			 CASE WHEN COALESCE(availability,'') IN ('','limited','sold_out')
			      THEN COALESCE(availability,'') ELSE '' END,
			 tickets_total, booking_enabled, food, drink, floor_condition, attributes,
			 contact_name, contact_email, suggester_email, suggestion_token,
			 changed_at, changed_by, changed_by_id, created_by_id, fetch_source_id,
			 location_geohash, created_at, series_id,
			 COALESCE(needs_duplicate_review, 0), duplicate_of_id
		FROM events`,
		`DROP TABLE events`,
		`ALTER TABLE events_chk RENAME TO events`,
	}); err != nil {
		logging.Errorf("migrateEventsEnumChecks: %v", err)
		return
	}
	// Recreate indexes dropped by the table rebuild.
	db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_events_uid ON events(uid) WHERE uid IS NOT NULL")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_events_organization_id ON events(organization_id) WHERE organization_id IS NOT NULL")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_events_end_time ON events(end_time)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_events_series_id ON events(series_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_events_created_by_id ON events(created_by_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_events_changed_by_id ON events(changed_by_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_events_needs_duplicate_review ON events(needs_duplicate_review) WHERE needs_duplicate_review=1")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_events_published_end_start ON events(end_time, start_time) WHERE is_published=1")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_events_published_start_time ON events(start_time, end_time) WHERE is_published=1")
	logging.Infof("migrateEventsEnumChecks: added CHECK constraints to events.workshop_difficulty and events.availability")
}

// migrateLocationsEnumChecks adds CHECK constraints to locations.parking and
// locations.floor_condition, and ensures no_street_shoes column exists.
func migrateLocationsEnumChecks() {
	var schema string
	db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='locations'").Scan(&schema)
	if strings.Contains(schema, "CHECK(parking") || strings.Contains(schema, "CHECK (parking") {
		return
	}
	if err := rebuildTable("locations_chk", []string{
		`CREATE TABLE locations_chk (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			location TEXT NOT NULL,
			short_name TEXT,
			address TEXT,
			zipcode TEXT,
			town TEXT,
			country TEXT,
			country_code TEXT,
			region TEXT,
			latitude REAL,
			longitude REAL,
			internetsite TEXT,
			osm_id INTEGER,
			osm_type TEXT,
			geohash TEXT,
			wikidata_id TEXT,
			mb_place_id TEXT,
			notes_md TEXT,
			attributes TEXT,
			parking TEXT CHECK(parking IS NULL OR parking IN ('','none','free','paid')),
			floor_condition TEXT CHECK(floor_condition IS NULL OR floor_condition IN ('','parquet','stone','tiles','grass','sand','pavement')),
			no_street_shoes INTEGER DEFAULT 0,
			aliases TEXT NOT NULL DEFAULT '[]',
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at INTEGER,
			updated_by TEXT DEFAULT '',
			organization_id INTEGER,
			wheelchair_accessible INTEGER NOT NULL DEFAULT 0,
			hearing_loop INTEGER NOT NULL DEFAULT 0,
			visual_support INTEGER NOT NULL DEFAULT 0
		)`,
		`INSERT INTO locations_chk
			(id, location, short_name, address, zipcode, town, country, country_code, region,
			 latitude, longitude, internetsite, osm_id, osm_type, geohash, wikidata_id, mb_place_id,
			 notes_md, attributes, parking, floor_condition, no_street_shoes, aliases,
			 created_at, updated_at, updated_by,
			 organization_id, wheelchair_accessible, hearing_loop, visual_support)
		SELECT id, location, short_name, address, zipcode, town, country, country_code, region,
			 latitude, longitude, internetsite, osm_id, osm_type, geohash, wikidata_id, mb_place_id,
			 notes_md, attributes,
			 CASE WHEN parking IS NULL OR parking IN ('','none','free','paid')
			      THEN parking ELSE '' END,
			 CASE WHEN floor_condition IS NULL OR floor_condition IN ('','parquet','stone','tiles','grass','sand','pavement')
			      THEN floor_condition ELSE '' END,
			 COALESCE(no_street_shoes, 0),
			 COALESCE(aliases, '[]'),
			 created_at, updated_at, COALESCE(updated_by, ''),
			 organization_id, COALESCE(wheelchair_accessible, 0), COALESCE(hearing_loop, 0), COALESCE(visual_support, 0)
		FROM locations`,
		`DROP TABLE locations`,
		`ALTER TABLE locations_chk RENAME TO locations`,
	}); err != nil {
		logging.Errorf("migrateLocationsEnumChecks: %v", err)
		return
	}
	db.Exec("CREATE INDEX IF NOT EXISTS idx_fetch_sources_organization_id ON fetch_sources(organization_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_location_organizations_location_id ON location_organizations(location_id)")
	logging.Infof("migrateLocationsEnumChecks: added CHECK constraints to locations.parking and locations.floor_condition")
}

// migrateLocationAliasesToJunction migrates locations.aliases (JSON TEXT column) to
// the location_aliases junction table and drops the column from locations.
func migrateLocationAliasesToJunction() {
	var n int
	db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('locations') WHERE name='aliases'").Scan(&n)
	if n == 0 {
		return // already migrated
	}

	// Create junction table and index (idempotent).
	db.Exec(`CREATE TABLE IF NOT EXISTS location_aliases (
		location_id INTEGER NOT NULL REFERENCES locations(id) ON DELETE CASCADE,
		alias TEXT NOT NULL,
		PRIMARY KEY (location_id, alias)
	)`)
	db.Exec("CREATE INDEX IF NOT EXISTS idx_location_aliases_alias ON location_aliases(alias)")

	// Populate from existing JSON data.
	db.Exec(`INSERT OR IGNORE INTO location_aliases (location_id, alias)
		SELECT locations.id, j.value FROM locations, json_each(COALESCE(aliases,'[]')) j
		WHERE j.value != ''`)

	// Rebuild locations table without the aliases column. A legacy table may
	// predate organization_id (#1826): copy NULL for it then, instead of
	// selecting a column that is not there.
	var hasOrgCol int
	db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('locations') WHERE name='organization_id'").Scan(&hasOrgCol)
	orgSel := "organization_id"
	if hasOrgCol == 0 {
		orgSel = "NULL"
	}
	conn, err := db.Conn(context.Background())
	if err != nil {
		logging.Errorf("migrateLocationAliasesToJunction: get conn: %v", err)
		return
	}
	defer conn.Close()
	ctx := context.Background()
	if _, err = conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
		logging.Errorf("migrateLocationAliasesToJunction: pragma off: %v", err)
		return
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		logging.Errorf("migrateLocationAliasesToJunction: begin: %v", err)
		conn.ExecContext(ctx, "PRAGMA foreign_keys=ON")
		return
	}
	stmts := []string{
		`CREATE TABLE locations_new (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			location TEXT NOT NULL,
			short_name TEXT,
			address TEXT,
			zipcode TEXT,
			town TEXT,
			country TEXT,
			country_code TEXT,
			region TEXT,
			latitude REAL,
			longitude REAL,
			internetsite TEXT,
			osm_id INTEGER,
			osm_type TEXT,
			geohash TEXT,
			wikidata_id TEXT,
			mb_place_id TEXT,
			notes_md TEXT,
			attributes TEXT,
			parking TEXT CHECK(parking IS NULL OR parking IN ('','none','free','paid')),
			floor_condition TEXT CHECK(floor_condition IS NULL OR floor_condition IN ('','parquet','stone','tiles','grass','sand','pavement')),
			no_street_shoes INTEGER DEFAULT 0,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at INTEGER,
			updated_by TEXT DEFAULT '',
			organization_id INTEGER,
			wheelchair_accessible INTEGER NOT NULL DEFAULT 0,
			hearing_loop INTEGER NOT NULL DEFAULT 0,
			visual_support INTEGER NOT NULL DEFAULT 0
		)`,
		`INSERT INTO locations_new
			(id, location, short_name, address, zipcode, town, country, country_code, region,
			 latitude, longitude, internetsite, osm_id, osm_type, geohash, wikidata_id, mb_place_id,
			 notes_md, attributes, parking, floor_condition, no_street_shoes,
			 created_at, updated_at, updated_by,
			 organization_id, wheelchair_accessible, hearing_loop, visual_support)
		SELECT id, location, short_name, address, zipcode, town, country, country_code, region,
			 latitude, longitude, internetsite, osm_id, osm_type, geohash, wikidata_id, mb_place_id,
			 notes_md, attributes,
			 CASE WHEN parking IS NULL OR parking IN ('','none','free','paid')
			      THEN parking ELSE '' END,
			 CASE WHEN floor_condition IS NULL OR floor_condition IN ('','parquet','stone','tiles','grass','sand','pavement')
			      THEN floor_condition ELSE '' END,
			 COALESCE(no_street_shoes, 0),
			 created_at, updated_at, COALESCE(updated_by, ''),
			 ` + orgSel + `, COALESCE(wheelchair_accessible, 0), COALESCE(hearing_loop, 0), COALESCE(visual_support, 0)
		FROM locations`,
		`DROP TABLE locations`,
		`ALTER TABLE locations_new RENAME TO locations`,
	}
	for _, s := range stmts {
		if _, err := tx.ExecContext(ctx, s); err != nil {
			tx.Rollback()
			conn.ExecContext(ctx, "PRAGMA foreign_keys=ON")
			logging.Errorf("migrateLocationAliasesToJunction: %v", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		conn.ExecContext(ctx, "PRAGMA foreign_keys=ON")
		logging.Errorf("migrateLocationAliasesToJunction: commit: %v", err)
		return
	}
	conn.ExecContext(ctx, "PRAGMA foreign_keys=ON")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_fetch_sources_organization_id ON fetch_sources(organization_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_location_organizations_location_id ON location_organizations(location_id)")
	logging.Infof("migrateLocationAliasesToJunction: migrated locations.aliases to location_aliases junction table")
}

// migrateUsersEmailOptional makes users.email nullable so passkey-only accounts
// (no email address) are supported.
func migrateUsersEmailOptional() {
	var notNull int
	if err := db.QueryRow(`SELECT "notnull" FROM pragma_table_info('users') WHERE name='email'`).Scan(&notNull); err != nil || notNull == 0 {
		return // already nullable or can't determine
	}
	conn, err := db.Conn(context.Background())
	if err != nil {
		logging.Errorf("migrateUsersEmailOptional: get conn: %v", err)
		return
	}
	defer conn.Close()
	if _, err = conn.ExecContext(context.Background(), "PRAGMA foreign_keys=OFF"); err != nil {
		logging.Errorf("migrateUsersEmailOptional: pragma off: %v", err)
		return
	}
	tx, err := conn.BeginTx(context.Background(), nil)
	if err != nil {
		conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
		logging.Errorf("migrateUsersEmailOptional: begin: %v", err)
		return
	}
	stmts := []string{
		`CREATE TABLE users_v3 (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			email TEXT UNIQUE,
			display_name TEXT,
			password_hash TEXT NOT NULL DEFAULT '',
			role TEXT DEFAULT 'user' CHECK(role IN ('admin', 'user', 'publisher')),
			telegram TEXT,
			matrix TEXT,
			email_verified INTEGER DEFAULT 0,
			telegram_verified INTEGER DEFAULT 0,
			matrix_verified INTEGER DEFAULT 0,
			disabled INTEGER DEFAULT 0,
			failed_login_count INTEGER DEFAULT 0,
			failed_login_since INTEGER,
			last_magic_sent_at INTEGER,
			description TEXT,
			mastodon TEXT,
			website TEXT,
			telegram_chat_id TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`INSERT INTO users_v3 SELECT id, NULLIF(email,''), display_name, password_hash, role, telegram, matrix,
		  email_verified, telegram_verified, matrix_verified, disabled, failed_login_count,
		  failed_login_since, last_magic_sent_at, description, mastodon, website, telegram_chat_id, created_at
		 FROM users`,
		`DROP TABLE users`,
		`ALTER TABLE users_v3 RENAME TO users`,
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(context.Background(), stmt); err != nil {
			tx.Rollback()
			conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
			logging.Errorf("migrateUsersEmailOptional: %v", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		logging.Errorf("migrateUsersEmailOptional: commit: %v", err)
	}
	conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
	logging.Infof("migrateUsersEmailOptional: users.email is now nullable")
}

func migrateFetchSourcesDropTemplatesFK() {
	rows, err := db.Query("PRAGMA foreign_key_list(fetch_sources)")
	if err != nil {
		return
	}
	hasBadFK := false
	for rows.Next() {
		var id, seq int
		var table, from, to, onUpdate, onDelete, match string
		rows.Scan(&id, &seq, &table, &from, &to, &onUpdate, &onDelete, &match)
		if table == "event_templates" {
			hasBadFK = true
		}
	}
	rows.Close()
	if !hasBadFK {
		return
	}

	conn, err := db.Conn(context.Background())
	if err != nil {
		logging.Errorf("migrateFetchSourcesDropTemplatesFK: get conn: %v", err)
		return
	}
	defer conn.Close()
	ctx := context.Background()

	conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF")
	conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS fetch_sources_v2 (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		url TEXT UNIQUE NOT NULL,
		type TEXT NOT NULL DEFAULT 'ical',
		tags TEXT,
		organization_id INTEGER REFERENCES organizations(id) ON DELETE SET NULL,
		last_fetched_at INTEGER,
		last_result TEXT,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		template_id INTEGER,
		template_mode TEXT NOT NULL DEFAULT ''
	)`)
	conn.ExecContext(ctx, `INSERT OR IGNORE INTO fetch_sources_v2
		SELECT id, url, type, tags, organization_id, last_fetched_at, last_result,
		       created_at, template_id, template_mode FROM fetch_sources`)
	conn.ExecContext(ctx, `DROP TABLE fetch_sources`)
	conn.ExecContext(ctx, `ALTER TABLE fetch_sources_v2 RENAME TO fetch_sources`)
	conn.ExecContext(ctx, "PRAGMA foreign_keys=ON")
	logging.Infof("migrateFetchSourcesDropTemplatesFK: removed bad FK on fetch_sources.template_id")
}

func logUnmappedCountries() {
	rows, err := db.Query(`SELECT DISTINCT country FROM locations WHERE country != '' AND country_code IS NULL ORDER BY country`)
	if err != nil {
		return
	}
	defer rows.Close()
	var unknown []string
	for rows.Next() {
		var c string
		if rows.Scan(&c) == nil {
			unknown = append(unknown, c)
		}
	}
	if len(unknown) > 0 {
		logging.Warnf("%d location(s) have unmapped country values (fix via admin UI): %v", len(unknown), unknown)
	}
}

func createTables() error {
	schema := `
	CREATE TABLE IF NOT EXISTS users (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		email TEXT UNIQUE,
		display_name TEXT,
		password_hash TEXT NOT NULL DEFAULT '',
		role TEXT DEFAULT 'user' CHECK(role IN ('admin', 'user', 'publisher')),
		telegram TEXT,
		matrix TEXT,
		email_verified INTEGER DEFAULT 0,
		telegram_verified INTEGER DEFAULT 0,
		matrix_verified INTEGER DEFAULT 0,
		disabled INTEGER DEFAULT 0,
		failed_login_count INTEGER DEFAULT 0,
		failed_login_since INTEGER,
		last_magic_sent_at INTEGER,
		description TEXT,
		mastodon TEXT,
		website TEXT,
		telegram_chat_id TEXT,
		totp_secret TEXT,
		totp_pending TEXT,
		user_metadata TEXT,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		last_active_at INTEGER,
		locked_until INTEGER
	);
	CREATE TABLE IF NOT EXISTS oidc_providers (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		org_id INTEGER REFERENCES organizations(id) ON DELETE CASCADE,
		kind TEXT NOT NULL DEFAULT 'oidc',
		issuer_url TEXT NOT NULL,
		client_id TEXT NOT NULL,
		client_secret TEXT NOT NULL,
		display_name TEXT NOT NULL,
		enabled INTEGER NOT NULL DEFAULT 1,
		link_enabled INTEGER NOT NULL DEFAULT 1,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_oidc_providers_org_id ON oidc_providers(org_id);
	CREATE TABLE IF NOT EXISTS user_identities (
		user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		issuer_url TEXT NOT NULL,
		subject    TEXT NOT NULL,
		linked_at  DATETIME DEFAULT CURRENT_TIMESTAMP,
		provider_id INTEGER,
		PRIMARY KEY (issuer_url, subject)
	);
	CREATE INDEX IF NOT EXISTS idx_user_identities_user_id ON user_identities(user_id);
	CREATE TABLE IF NOT EXISTS oidc_flows (
		id            TEXT PRIMARY KEY,
		provider_id   INTEGER NOT NULL,
		state         TEXT NOT NULL,
		nonce         TEXT NOT NULL,
		pkce_verifier TEXT NOT NULL,
		redirect_uri  TEXT NOT NULL,
		invite_token  TEXT,
		link_user_id  INTEGER,
		expires_at    INTEGER NOT NULL
	);
	CREATE TABLE IF NOT EXISTS events (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		ical_sequence INTEGER NOT NULL DEFAULT 0,
		no_live_music INTEGER NOT NULL DEFAULT 0,
		uid TEXT UNIQUE,
		title TEXT NOT NULL,
		description TEXT,
		start_time INTEGER NOT NULL,
		end_time INTEGER NOT NULL,
		location_id INTEGER,
		organization_id INTEGER,
		has_ball INTEGER DEFAULT 0,
		has_workshop INTEGER DEFAULT 0,
		has_festival INTEGER DEFAULT 0,
		is_cancelled INTEGER DEFAULT 0,
		is_published INTEGER DEFAULT 0,
		short_code TEXT UNIQUE,
		url TEXT,
		source TEXT,
		source_last_modified INTEGER,
		pricing TEXT,
		workshop_difficulty TEXT DEFAULT '' CHECK(workshop_difficulty IN ('','beginner','advanced','profi')),
		booking_url TEXT DEFAULT '',
		availability TEXT DEFAULT '' CHECK(availability IN ('','limited','sold_out')),
		tickets_total INTEGER DEFAULT 0,
		booking_enabled INTEGER DEFAULT 0,
		food TEXT DEFAULT '',
		drink TEXT DEFAULT '',
		floor_condition TEXT DEFAULT '',
		attributes TEXT,
		contact_name TEXT,
		contact_email TEXT,
		suggester_email TEXT DEFAULT '', -- anonymous suggestions only (logged-in creates use created_by_id below); DSARs key on this, see dansal_admin export-user-by-email (#1480)
		suggester_name TEXT DEFAULT '',
		suggested_location_id INTEGER, -- venue created by this suggestion (#2204)
		suggestion_token TEXT,
		email_verified INTEGER DEFAULT 0,
		suggestion_token_expires_at INTEGER,
		suggestion_token_via TEXT NOT NULL DEFAULT '', -- 'email', 'api' or '' (#2379)
		pending_edit_json TEXT,
		pending_edit_submitted_at INTEGER,
		changed_at INTEGER,
		changed_by TEXT DEFAULT '',
		changed_by_id INTEGER REFERENCES users(id),
		created_by_id INTEGER REFERENCES users(id),
		fetch_source_id INTEGER,
		has_lost_found INTEGER NOT NULL DEFAULT 0,
		expires_at INTEGER,
		location_geohash TEXT,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		series_id INTEGER REFERENCES event_series(id) ON DELETE SET NULL,
		needs_duplicate_review INTEGER NOT NULL DEFAULT 0,
		duplicate_of_id INTEGER REFERENCES events(id) ON DELETE SET NULL,
		previous_start_time INTEGER,
		image_ai_generated INTEGER DEFAULT 0,
		timetable_tracks TEXT,
		timetable_room_order TEXT,
		reservation_requested INTEGER DEFAULT 0,
		attendance_mode TEXT NOT NULL DEFAULT 'offline',
		online_url TEXT NOT NULL DEFAULT '',
		import_rejected INTEGER NOT NULL DEFAULT 0,
		source_missing_since INTEGER,
		source_missing_handled INTEGER NOT NULL DEFAULT 0,
		-- location_id and organization_id are intentionally nullable (#736):
		-- events may be created without a venue (online/TBD) or outside any org (admin-only).
		-- Nullability is enforced at the endpoint level where required (e.g. non-admin batch import
		-- requires organization_id; sub-resource PUT .../location requires location_id).
		-- A room is just a location with parent_id set (#687) — location_id
		-- points at the child directly when a room is selected.
		FOREIGN KEY (location_id)     REFERENCES locations(id),
		FOREIGN KEY (organization_id) REFERENCES organizations(id) ON DELETE SET NULL
	);
	CREATE TABLE IF NOT EXISTS entity_redirects (
		entity     TEXT NOT NULL CHECK(entity IN ('event','location')),
		old_id     INTEGER NOT NULL,
		new_id     INTEGER NOT NULL,
		created_at INTEGER NOT NULL,
		PRIMARY KEY(entity, old_id)
	);
	CREATE TABLE IF NOT EXISTS event_series (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		slug TEXT UNIQUE NOT NULL,
		title TEXT NOT NULL,
		description TEXT DEFAULT '',
		organization_id INTEGER REFERENCES organizations(id) ON DELETE SET NULL,
		musician_id INTEGER REFERENCES musicians(id) ON DELETE SET NULL,
		instructor_id INTEGER REFERENCES instructors(id) ON DELETE SET NULL,
		default_location_id INTEGER REFERENCES locations(id) ON DELETE SET NULL,
		default_start_time TEXT DEFAULT '',
		default_end_time TEXT DEFAULT '',
		invite_token TEXT UNIQUE,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		updated_at INTEGER DEFAULT 0,
		created_by_id INTEGER REFERENCES users(id),
		updated_by TEXT DEFAULT '',
		template_data TEXT NOT NULL DEFAULT '{}',
		image_ai_generated INTEGER DEFAULT 0,
		cadence TEXT NOT NULL DEFAULT ''
	);
	CREATE TABLE IF NOT EXISTS tokens (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id INTEGER NOT NULL,
		token TEXT UNIQUE NOT NULL,
		expires_at INTEGER NOT NULL,
		user_agent TEXT,
		ip TEXT,
		fingerprint TEXT,
		last_seen_at INTEGER,
		ip_pinned INTEGER NOT NULL DEFAULT 0,
		login_method TEXT NOT NULL DEFAULT '',
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
	);
	-- The parent_id and geohash indexes are created by
	-- migrateDB()'s unconditional safety net, not here: on an existing DB where
	-- this CREATE TABLE is a no-op (table predates parent_id), an index on that
	-- column here would fail before migrateDB() gets a chance to add it.
	CREATE TABLE IF NOT EXISTS locations (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		location TEXT NOT NULL,
		short_name TEXT,
		address TEXT,
		zipcode TEXT,
		town TEXT,
		country TEXT,
		country_code TEXT,
		region TEXT,
		latitude REAL,
		longitude REAL,
		internetsite TEXT,
		osm_id INTEGER,
		osm_type TEXT,
		geohash TEXT,
		wikidata_id TEXT,
		mb_place_id TEXT,
		notes_md TEXT,
		attributes TEXT,
		parking TEXT CHECK(parking IS NULL OR parking IN ('','none','free','paid')),
		floor_condition TEXT CHECK(floor_condition IS NULL OR floor_condition IN ('','parquet','stone','tiles','grass','sand','pavement')),
		no_street_shoes INTEGER DEFAULT 0,
		parent_id INTEGER REFERENCES locations(id) ON DELETE CASCADE,
		capacity INTEGER,
		size_sqm INTEGER,
		plan_x REAL,
		plan_y REAL,
		accessibility_note TEXT NOT NULL DEFAULT '',
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		updated_at INTEGER,
		updated_by TEXT DEFAULT ''
	);
	CREATE TABLE IF NOT EXISTS location_aliases (
		location_id INTEGER NOT NULL REFERENCES locations(id) ON DELETE CASCADE,
		alias TEXT NOT NULL,
		PRIMARY KEY (location_id, alias)
	);
	CREATE INDEX IF NOT EXISTS idx_location_aliases_alias ON location_aliases(alias);
	CREATE TABLE IF NOT EXISTS musician_aliases (
		musician_id INTEGER NOT NULL REFERENCES musicians(id) ON DELETE CASCADE,
		alias TEXT NOT NULL,
		PRIMARY KEY (musician_id, alias)
	);
	CREATE INDEX IF NOT EXISTS idx_musician_aliases_alias ON musician_aliases(alias);
	CREATE TABLE IF NOT EXISTS musicians (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		bandname TEXT NOT NULL,
		short_name TEXT,
		internetsite TEXT,
		description TEXT,
		mbid TEXT,
		wikidata_id TEXT,
		discogs_id TEXT,
		country TEXT,
		begin_year INTEGER,
		biography TEXT,
		members_json TEXT,
		albums_json TEXT,
		mastodon TEXT,
		instagram TEXT,
		facebook TEXT,
		soundcloud TEXT,
		spotify TEXT,
		deezer TEXT,
		genre TEXT,
		email TEXT,
		image_ai_generated INTEGER DEFAULT 0,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		updated_at INTEGER,
		updated_by TEXT DEFAULT '',
		created_by_id INTEGER REFERENCES users(id)
	);
	CREATE TABLE IF NOT EXISTS dances (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT UNIQUE NOT NULL,
		slug TEXT NOT NULL DEFAULT '',
		description TEXT NOT NULL DEFAULT '',
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		created_by_id INTEGER REFERENCES users(id),
		updated_at INTEGER,
		updated_by TEXT DEFAULT ''
	);
	CREATE TABLE IF NOT EXISTS fetch_sources (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		url TEXT UNIQUE NOT NULL,
		type TEXT NOT NULL DEFAULT 'ical' CHECK(type IN ('ical','json','folkdance-json','gancio-json','rss','kufer','jcal','jsonld','activitypub')),
		tags TEXT,
		organization_id INTEGER REFERENCES organizations(id) ON DELETE SET NULL,
		last_fetched_at INTEGER,
		last_result TEXT,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		template_id INTEGER,
		template_mode TEXT NOT NULL DEFAULT '',
		template_data TEXT,
		consecutive_failures INTEGER NOT NULL DEFAULT 0,
		created_by_id INTEGER REFERENCES users(id),
		updated_at INTEGER,
		updated_by TEXT DEFAULT '',
		kufer_config TEXT,
		category_filter TEXT,
		imported_once INTEGER NOT NULL DEFAULT 0,
		licence TEXT NOT NULL DEFAULT '',
		attribution TEXT NOT NULL DEFAULT '',
		terms_url TEXT NOT NULL DEFAULT '',
		opt_out INTEGER NOT NULL DEFAULT 0,
		robots_ack_at TEXT NOT NULL DEFAULT '',
		robots_ack_by TEXT NOT NULL DEFAULT '',
		robots_ack_reason TEXT NOT NULL DEFAULT '',
		robots_ack_rule TEXT NOT NULL DEFAULT '',
		max_past_days INTEGER NOT NULL DEFAULT 1,
		max_future_days INTEGER NOT NULL DEFAULT 365,
		publish_mode TEXT NOT NULL DEFAULT 'auto',
		missing_action TEXT NOT NULL DEFAULT 'flag',
		last_event_count INTEGER NOT NULL DEFAULT 0
	);
	CREATE TABLE IF NOT EXISTS location_organizations (
		location_id INTEGER NOT NULL,
		organization_id INTEGER NOT NULL,
		PRIMARY KEY (location_id, organization_id),
		FOREIGN KEY (location_id) REFERENCES locations(id) ON DELETE CASCADE,
		FOREIGN KEY (organization_id) REFERENCES organizations(id) ON DELETE CASCADE
	);
	CREATE TABLE IF NOT EXISTS fetch_source_dances (
		fetch_source_id INTEGER NOT NULL,
		dance_id INTEGER NOT NULL,
		PRIMARY KEY (fetch_source_id, dance_id),
		FOREIGN KEY (fetch_source_id) REFERENCES fetch_sources(id) ON DELETE CASCADE,
		FOREIGN KEY (dance_id) REFERENCES dances(id) ON DELETE CASCADE
	);
	CREATE TABLE IF NOT EXISTS api_keys (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id INTEGER NOT NULL,
		name TEXT NOT NULL,
		api_key TEXT UNIQUE NOT NULL,
		expires_at INTEGER,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		signing_secret_enc TEXT,
		require_signature INTEGER NOT NULL DEFAULT 0,
		FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
	);
	CREATE TABLE IF NOT EXISTS organizations (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT UNIQUE NOT NULL,
		description TEXT DEFAULT '',
		actor_name TEXT,
		website TEXT,
		instagram TEXT,
		mastodon TEXT,
		facebook TEXT,
		contact_email TEXT,
		contact_name TEXT,
		notes_md TEXT,
		wikidata_id TEXT,
		chat_links TEXT,
		image_ai_generated INTEGER DEFAULT 0,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		updated_at INTEGER,
		updated_by TEXT DEFAULT '',
		telegram_chat_id TEXT NOT NULL DEFAULT '',
		telegram_enabled INTEGER NOT NULL DEFAULT 0,
		telegram_lang TEXT NOT NULL DEFAULT '',
		relay_opt_out INTEGER NOT NULL DEFAULT 0
	);
	CREATE TABLE IF NOT EXISTS organization_members (
		organization_id INTEGER NOT NULL,
		user_id INTEGER NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (organization_id, user_id),
		FOREIGN KEY (organization_id) REFERENCES organizations(id) ON DELETE CASCADE,
		FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
	);
	CREATE TABLE IF NOT EXISTS invite_links (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		token TEXT UNIQUE NOT NULL,
		created_by INTEGER NOT NULL,
		role TEXT NOT NULL DEFAULT 'user' CHECK(role IN ('admin', 'user', 'publisher')),
		org_id INTEGER,
		expires_at INTEGER NOT NULL,
		used_at INTEGER,
		preset_email TEXT,
		invite_type TEXT NOT NULL DEFAULT 'link',
		target_user_id INTEGER,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (created_by) REFERENCES users(id) ON DELETE CASCADE,
		FOREIGN KEY (org_id) REFERENCES organizations(id) ON DELETE SET NULL,
		FOREIGN KEY (target_user_id) REFERENCES users(id) ON DELETE CASCADE
	);
	CREATE TABLE IF NOT EXISTS verification_tokens (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		token TEXT UNIQUE NOT NULL,
		user_id INTEGER NOT NULL,
		channel TEXT NOT NULL CHECK(channel IN ('email','telegram','matrix')),
		expires_at INTEGER NOT NULL,
		message_id TEXT NOT NULL DEFAULT '',
		delivery_failed INTEGER NOT NULL DEFAULT 0,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
	);
	CREATE TABLE IF NOT EXISTS magic_login_tokens (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		token TEXT UNIQUE NOT NULL,
		user_id INTEGER NOT NULL,
		expires_at INTEGER NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
	);
	CREATE TABLE IF NOT EXISTS timetable_entries (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		event_id INTEGER NOT NULL,
		start_time TEXT NOT NULL,
		end_time TEXT NOT NULL,
		title TEXT NOT NULL,
		description TEXT,
		room TEXT,
		location_id INTEGER,
		musician_id INTEGER,
		instructor_id INTEGER,
		entry_type TEXT NOT NULL DEFAULT 'bal',
		entry_date TEXT,
		difficulty TEXT NOT NULL DEFAULT '' CHECK(difficulty IN ('','beginner','advanced','profi')),
		updated_at INTEGER NOT NULL DEFAULT 0,
		updated_by TEXT NOT NULL DEFAULT '',
		version INTEGER NOT NULL DEFAULT 1,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE,
		FOREIGN KEY (location_id) REFERENCES locations(id),
		FOREIGN KEY (musician_id) REFERENCES musicians(id) ON DELETE SET NULL,
		FOREIGN KEY (instructor_id) REFERENCES instructors(id) ON DELETE SET NULL
	);
	CREATE INDEX IF NOT EXISTS idx_timetable_event_id ON timetable_entries(event_id);
	CREATE TABLE IF NOT EXISTS timetable_history (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		event_id INTEGER NOT NULL REFERENCES events(id) ON DELETE CASCADE,
		changed_at INTEGER NOT NULL,
		changed_by TEXT DEFAULT '',
		snapshot TEXT NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_timetable_history_event ON timetable_history(event_id, changed_at DESC);
	CREATE TABLE IF NOT EXISTS event_locations (
		event_id INTEGER NOT NULL,
		location_id INTEGER NOT NULL,
		PRIMARY KEY (event_id, location_id),
		FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE,
		FOREIGN KEY (location_id) REFERENCES locations(id) ON DELETE CASCADE
	);
	CREATE TABLE IF NOT EXISTS event_musicians (
		event_id INTEGER NOT NULL,
		musician_id INTEGER NOT NULL,
		PRIMARY KEY (event_id, musician_id),
		FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE,
		FOREIGN KEY (musician_id) REFERENCES musicians(id) ON DELETE CASCADE
	);
	CREATE INDEX IF NOT EXISTS idx_event_musicians_musician_id ON event_musicians(musician_id);
	CREATE TABLE IF NOT EXISTS instructors (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT NOT NULL,
		bio TEXT,
		website TEXT,
		email TEXT,
		mastodon TEXT,
		instagram TEXT,
		facebook TEXT,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		created_by_id INTEGER REFERENCES users(id),
		updated_at INTEGER,
		updated_by TEXT DEFAULT ''
	);
	CREATE TABLE IF NOT EXISTS event_instructors (
		event_id INTEGER NOT NULL,
		instructor_id INTEGER NOT NULL,
		PRIMARY KEY (event_id, instructor_id),
		FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE,
		FOREIGN KEY (instructor_id) REFERENCES instructors(id) ON DELETE CASCADE
	);
	CREATE TABLE IF NOT EXISTS event_dances (
		event_id INTEGER NOT NULL,
		dance_id INTEGER NOT NULL,
		PRIMARY KEY (event_id, dance_id),
		FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE,
		FOREIGN KEY (dance_id) REFERENCES dances(id) ON DELETE CASCADE
	);
	CREATE TABLE IF NOT EXISTS event_tags (
		event_id INTEGER NOT NULL,
		tag TEXT NOT NULL,
		PRIMARY KEY (event_id, tag),
		FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE,
		FOREIGN KEY (tag) REFERENCES tags(slug) ON DELETE CASCADE
	);
	CREATE INDEX IF NOT EXISTS idx_event_tags_tag ON event_tags(tag, event_id);
	CREATE TABLE IF NOT EXISTS contact_posts (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		event_id INTEGER NOT NULL,
		type TEXT NOT NULL CHECK(type IN ('ride_offer','ride_request','sleep_offer','sleep_request','ticket_offer','ticket_request','lost_item','found_item')),
		city TEXT NOT NULL,
		osm_id INTEGER,
		lat REAL,
		lon REAL,
		persons INTEGER NOT NULL DEFAULT 1,
		message TEXT DEFAULT '',
		nickname TEXT NOT NULL,
		email TEXT NOT NULL DEFAULT '', -- anonymous (user_id NULL) posts are keyed by this for DSARs; see dansal_admin export-user-by-email (#1480)
		telegram_username TEXT,
		poster_telegram_chat_id TEXT,
		email_verified INTEGER DEFAULT 0,
		manage_token TEXT UNIQUE,
		user_id INTEGER REFERENCES users(id),
		expires_at INTEGER NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE
	);
	CREATE INDEX IF NOT EXISTS idx_contact_posts_event_id ON contact_posts(event_id);
	CREATE TABLE IF NOT EXISTS contact_requests (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		post_id INTEGER NOT NULL,
		sender_email TEXT NOT NULL DEFAULT '', -- no user_id at all (replies to someone else's post); DSARs key on this, see dansal_admin export-user-by-email (#1480)
		sender_telegram TEXT NOT NULL DEFAULT '',
		message TEXT NOT NULL,
		verify_token TEXT UNIQUE,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		expires_at DATETIME NOT NULL,
		FOREIGN KEY (post_id) REFERENCES contact_posts(id) ON DELETE CASCADE
	);
	CREATE TABLE IF NOT EXISTS bookings (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		event_id INTEGER NOT NULL,
		name TEXT NOT NULL,
		email TEXT NOT NULL, -- no user_id at all; DSARs key on this, see dansal_admin export-user-by-email (#1480)
		persons INTEGER NOT NULL DEFAULT 1,
		message TEXT DEFAULT '',
		status TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','confirmed','approved','checked_in','cancelled')),
		verify_token TEXT UNIQUE,
		qr_token TEXT UNIQUE,
		lang TEXT NOT NULL DEFAULT '',
		expires_at INTEGER NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE
	);
	CREATE INDEX IF NOT EXISTS idx_bookings_event_id ON bookings(event_id);
	CREATE INDEX IF NOT EXISTS idx_events_url             ON events(url) WHERE url IS NOT NULL;
	CREATE INDEX IF NOT EXISTS idx_events_published_end_start ON events(end_time, start_time) WHERE is_published=1;
	CREATE INDEX IF NOT EXISTS idx_events_published_start_time ON events(start_time, end_time) WHERE is_published=1;
	CREATE INDEX IF NOT EXISTS idx_events_title_location  ON events(title, location_id);
	CREATE INDEX IF NOT EXISTS idx_events_location_id     ON events(location_id);
	CREATE INDEX IF NOT EXISTS idx_events_organization_id ON events(organization_id) WHERE organization_id IS NOT NULL;
	CREATE INDEX IF NOT EXISTS idx_events_end_time ON events(end_time);
	CREATE INDEX IF NOT EXISTS idx_locations_location     ON locations(location);
	CREATE INDEX IF NOT EXISTS idx_locations_town         ON locations(town);
	CREATE INDEX IF NOT EXISTS idx_tokens_expires_at      ON tokens(expires_at);
	CREATE INDEX IF NOT EXISTS idx_org_members_user_id    ON organization_members(user_id);
	CREATE INDEX IF NOT EXISTS idx_location_organizations_org_id ON location_organizations(organization_id);
	CREATE INDEX IF NOT EXISTS idx_location_organizations_location_id ON location_organizations(location_id);
	CREATE INDEX IF NOT EXISTS idx_events_created_at ON events(created_at);
	CREATE TABLE IF NOT EXISTS pending_registrations (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		verification_token TEXT UNIQUE NOT NULL,
		approval_token     TEXT UNIQUE NOT NULL,
		email              TEXT NOT NULL,
		description        TEXT DEFAULT '',
		reg_type           TEXT NOT NULL CHECK(reg_type IN ('join_org','new_org')),
		org_id             INTEGER,
		org_name           TEXT DEFAULT '',
		org_description    TEXT DEFAULT '',
		org_website        TEXT DEFAULT '',
		org_contact_email  TEXT DEFAULT '',
		org_actor_name     TEXT DEFAULT '',
		verification_channel TEXT NOT NULL CHECK(verification_channel IN ('email','telegram','none')),
		telegram           TEXT DEFAULT '',
		telegram_chat_id   TEXT DEFAULT '',
		verified           INTEGER DEFAULT 0,
		approved           INTEGER DEFAULT 0,
		lang               TEXT NOT NULL DEFAULT '',
		approved_invite_url TEXT DEFAULT '',
		message_id         TEXT NOT NULL DEFAULT '',
		user_id             INTEGER REFERENCES users(id),
		created_at         DATETIME DEFAULT CURRENT_TIMESTAMP,
		expires_at         INTEGER NOT NULL,
		-- ON DELETE CASCADE is intentional (#743): a join request for a deleted org has nothing
		-- to point at and is meaningless, so silently removing it is the correct behaviour.
		FOREIGN KEY (org_id) REFERENCES organizations(id) ON DELETE CASCADE
	);
	-- #1360/#1361: external media links (video/audio/image URLs) for a musician,
	-- organization or location. Polymorphic on (owner_type, owner_id) with no
	-- foreign key, so owner delete handlers clear their rows explicitly.
	CREATE TABLE IF NOT EXISTS owner_media (
		id         INTEGER PRIMARY KEY AUTOINCREMENT,
		owner_type TEXT NOT NULL CHECK(owner_type IN ('musician','organization','location')),
		owner_id   INTEGER NOT NULL,
		kind       TEXT NOT NULL DEFAULT 'other',
		title      TEXT NOT NULL DEFAULT '',
		url        TEXT NOT NULL,
		sort_order INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX IF NOT EXISTS idx_owner_media_owner ON owner_media(owner_type, owner_id, sort_order);
	CREATE TABLE IF NOT EXISTS publisher_webhooks (
		id                   INTEGER PRIMARY KEY AUTOINCREMENT,
		publisher_id         INTEGER NOT NULL,
		url                  TEXT NOT NULL,
		event_types          TEXT NOT NULL DEFAULT '*',
		active               INTEGER NOT NULL DEFAULT 1,
		consecutive_failures INTEGER NOT NULL DEFAULT 0,
		last_delivery_at     INTEGER,
		last_error           TEXT NOT NULL DEFAULT '',
		created_at           INTEGER NOT NULL,
		updated_at           INTEGER NOT NULL,
		FOREIGN KEY (publisher_id) REFERENCES users(id) ON DELETE CASCADE
	);
	CREATE INDEX IF NOT EXISTS idx_publisher_webhooks_publisher ON publisher_webhooks(publisher_id);
	CREATE TABLE IF NOT EXISTS owner_gallery (
		id           INTEGER PRIMARY KEY AUTOINCREMENT,
		owner_type   TEXT NOT NULL CHECK(owner_type IN ('musician','organization','location')),
		owner_id     INTEGER NOT NULL,
		sort_order   INTEGER NOT NULL DEFAULT 0,
		caption      TEXT NOT NULL DEFAULT '',
		ai_generated INTEGER NOT NULL DEFAULT 0,
		created_at   INTEGER NOT NULL DEFAULT (strftime('%s','now'))
	);
	CREATE INDEX IF NOT EXISTS idx_owner_gallery_owner ON owner_gallery(owner_type, owner_id, sort_order);
	-- #1333 (phase 1): an anonymous visitor's suggestion of a new .ics/.json
	-- feed to import, pending admin/org-member review. org_id is set when the
	-- submitter picked an existing org; org_name (+ the other org_* fields)
	-- carries a proposed new org instead, materialised only on approval.
	-- location_mappings is a JSON array of {feed_name, matched_location_id,
	-- new_location} — see FetchSuggestLocationMapping in fetchurl_suggest.go.
	CREATE TABLE IF NOT EXISTS pending_fetch_suggestions (
		id                INTEGER PRIMARY KEY AUTOINCREMENT,
		token             TEXT NOT NULL UNIQUE,
		email             TEXT NOT NULL, -- no user_id at all; DSARs key on this, see dansal_admin export-user-by-email (#1480)
		feed_url          TEXT NOT NULL,
		feed_type         TEXT NOT NULL,
		event_count       INTEGER NOT NULL DEFAULT 0,
		org_id            INTEGER REFERENCES organizations(id) ON DELETE CASCADE,
		org_name          TEXT NOT NULL DEFAULT '',
		org_actor_name    TEXT NOT NULL DEFAULT '',
		org_description   TEXT NOT NULL DEFAULT '',
		org_website       TEXT NOT NULL DEFAULT '',
		org_contact_email TEXT NOT NULL DEFAULT '',
		location_mappings TEXT NOT NULL DEFAULT '[]',
		status            TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','approved','rejected')),
		created_at        DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_events_time_range ON events(start_time, end_time);
	CREATE INDEX IF NOT EXISTS idx_tokens_user_id                    ON tokens(user_id);
	CREATE INDEX IF NOT EXISTS idx_events_series_id                  ON events(series_id);
	CREATE INDEX IF NOT EXISTS idx_events_created_by_id              ON events(created_by_id);
	CREATE INDEX IF NOT EXISTS idx_events_changed_by_id              ON events(changed_by_id);
	CREATE INDEX IF NOT EXISTS idx_events_fetch_source_id            ON events(fetch_source_id);
	CREATE INDEX IF NOT EXISTS idx_contact_posts_user_id             ON contact_posts(user_id);
	CREATE INDEX IF NOT EXISTS idx_verification_tokens_user_id       ON verification_tokens(user_id);
	CREATE INDEX IF NOT EXISTS idx_magic_login_tokens_user_id        ON magic_login_tokens(user_id);
	CREATE INDEX IF NOT EXISTS idx_api_keys_user_id                  ON api_keys(user_id);
	CREATE INDEX IF NOT EXISTS idx_invite_links_created_by           ON invite_links(created_by);
	CREATE INDEX IF NOT EXISTS idx_invite_links_org_id               ON invite_links(org_id);
	CREATE INDEX IF NOT EXISTS idx_timetable_entries_location_id     ON timetable_entries(location_id);
	CREATE INDEX IF NOT EXISTS idx_timetable_entries_musician_id     ON timetable_entries(musician_id);
	CREATE INDEX IF NOT EXISTS idx_event_locations_location_id       ON event_locations(location_id);
	CREATE INDEX IF NOT EXISTS idx_event_dances_dance_id             ON event_dances(dance_id);
	CREATE INDEX IF NOT EXISTS idx_event_instructors_event_id        ON event_instructors(event_id);
	CREATE INDEX IF NOT EXISTS idx_event_instructors_instructor_id   ON event_instructors(instructor_id);
	CREATE INDEX IF NOT EXISTS idx_musicians_created_by_id           ON musicians(created_by_id);
	CREATE INDEX IF NOT EXISTS idx_instructors_created_by_id         ON instructors(created_by_id);
	CREATE INDEX IF NOT EXISTS idx_contact_requests_post_id          ON contact_requests(post_id);
	CREATE INDEX IF NOT EXISTS idx_pending_registrations_org_id      ON pending_registrations(org_id);
	CREATE INDEX IF NOT EXISTS idx_pending_registrations_user_id     ON pending_registrations(user_id);
	CREATE INDEX IF NOT EXISTS idx_fetch_sources_organization_id     ON fetch_sources(organization_id);
	CREATE INDEX IF NOT EXISTS idx_fetch_source_dances_source_id     ON fetch_source_dances(fetch_source_id);
	CREATE INDEX IF NOT EXISTS idx_fetch_source_dances_dance_id      ON fetch_source_dances(dance_id);
	CREATE INDEX IF NOT EXISTS idx_contact_posts_active              ON contact_posts(expires_at, created_at) WHERE email_verified=1;
	CREATE TABLE IF NOT EXISTS tags (
		slug       TEXT PRIMARY KEY,
		name       TEXT NOT NULL,
		category   TEXT NOT NULL CHECK(category IN ('format','level','type')),
		emoji      TEXT NOT NULL DEFAULT '',
		home_group TEXT NOT NULL DEFAULT '',
		color      TEXT NOT NULL DEFAULT '',
		sort_order INTEGER NOT NULL DEFAULT 0,
		synonyms   TEXT NOT NULL DEFAULT '{}',
		hashtags   TEXT NOT NULL DEFAULT '[]',
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		created_by_id INTEGER REFERENCES users(id),
		updated_at INTEGER,
		updated_by TEXT DEFAULT ''
	);
	CREATE TABLE IF NOT EXISTS category_aliases (
		category   TEXT PRIMARY KEY,
		tag_slug   TEXT NOT NULL REFERENCES tags(slug) ON DELETE CASCADE,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	CREATE TABLE IF NOT EXISTS webauthn_credentials (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		credential_id BLOB NOT NULL UNIQUE,
		public_key BLOB NOT NULL,
		sign_count INTEGER NOT NULL DEFAULT 0,
		aaguid BLOB,
		flags INTEGER NOT NULL DEFAULT 0,
		name TEXT NOT NULL DEFAULT 'Passkey',
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_webauthn_credentials_user_id      ON webauthn_credentials(user_id);
	CREATE TABLE IF NOT EXISTS webauthn_sessions (
		id TEXT PRIMARY KEY,
		data TEXT NOT NULL,
		expires_at INTEGER NOT NULL
	);
	CREATE TABLE IF NOT EXISTS totp_used_codes (
		user_id    INTEGER NOT NULL,
		code       TEXT NOT NULL,
		expires_at INTEGER NOT NULL,
		PRIMARY KEY (user_id, code)
	);
	CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		applied_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	CREATE TABLE IF NOT EXISTS contact_post_images (
		id              INTEGER PRIMARY KEY AUTOINCREMENT,
		contact_post_id INTEGER NOT NULL REFERENCES contact_posts(id) ON DELETE CASCADE,
		created_at      INTEGER NOT NULL DEFAULT (unixepoch())
	);
	CREATE INDEX IF NOT EXISTS idx_contact_post_images_post_id ON contact_post_images(contact_post_id);
	CREATE TABLE IF NOT EXISTS verified_email_sessions (
		id              INTEGER PRIMARY KEY AUTOINCREMENT,
		token_hash      TEXT    NOT NULL UNIQUE,
		email           TEXT    NOT NULL,
		nickname        TEXT    NOT NULL DEFAULT '',
		created_at      INTEGER NOT NULL DEFAULT (unixepoch()),
		absolute_expiry INTEGER NOT NULL,
		expires_at      INTEGER NOT NULL,
		last_seen_at    INTEGER NOT NULL DEFAULT (unixepoch())
	);
	CREATE TABLE IF NOT EXISTS verified_email_session_renew_tokens (
		token_hash TEXT    PRIMARY KEY,
		email      TEXT    NOT NULL,
		expires_at INTEGER NOT NULL
	);
	CREATE TABLE IF NOT EXISTS matrix_rooms (
		matrix_id  TEXT    PRIMARY KEY,
		room_id    TEXT    NOT NULL,
		created_at INTEGER NOT NULL DEFAULT (unixepoch())
	);
	`
	_, err := db.Exec(schema)
	if err != nil {
		return err
	}
	// Mark all migrations as applied for fresh installs.
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(1)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(2)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(3)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(4)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(5)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(6)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(7)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(8)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(9)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(10)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(11)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(12)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(13)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(14)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(15)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(16)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(17)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(18)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(19)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(20)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(21)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(22)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(23)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(24)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(25)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(26)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(29)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(30)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(31)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(32)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(33)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(34)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(35)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(36)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(37)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(38)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(39)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(40)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(41)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(43)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(44)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(45)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(46)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(48)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(55)")
	db.Exec(telegramChannelSchema)
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(56)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(57)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(58)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(59)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(60)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(61)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(62)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(63)")
	db.Exec(eventRemoteImagesDDL)
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(64)")
	db.Exec(collectionsDDL)
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(65)")
	ensureTableVersions()
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(66)")
	db.Exec(matrixEventRoomsDDL)
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(67)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(68)") // #2187: data backfill only
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(69)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(70)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(71)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(72)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(73)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(74)")
	db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_users_display_name_unique
		ON users(display_name COLLATE NOCASE)
		WHERE display_name IS NOT NULL AND display_name != ''`)
	return nil
}

func reloadConfig(path string) {
	newCfg, err := loadConfig(path)
	if err != nil {
		logging.Errorf("Config reload failed: %v", err)
		return
	}
	applyDefaults(newCfg)

	if newCfg.Server.Port != config.Server.Port ||
		newCfg.Server.DBPath != config.Server.DBPath ||
		newCfg.Server.AdminSocket != config.Server.AdminSocket {
		logging.Warnf("port, db_path and admin_socket changes require a restart to take effect")
	}

	// #1394: unlike the startup path, an invalid zone here must not take the
	// whole process down — log and keep the previous (already-valid) zone,
	// same as loadConfig's own "keep running on a bad reload" philosophy.
	if newCfg.Server.Timezone != config.Server.Timezone {
		if loc, err := validateInstanceTimezone(newCfg.Server.Timezone); err != nil {
			logging.Errorf("Config reload: %v — keeping %q", err, config.Server.Timezone)
			newCfg.Server.Timezone = config.Server.Timezone
		} else {
			instanceTimezone = loc
			logging.Infof("server.timezone changed to %q — every event now displays in this zone", newCfg.Server.Timezone)
		}
	}

	config = newCfg
	rateLimiter = NewRateLimiter(config.Server.RateLimit, time.Minute)
	loginRateLimiter = NewRateLimiter(config.Server.LoginRateLimit, time.Minute)
	passkeyBeginLimiter = NewRateLimiter(config.Server.LoginRateLimit*passkeyBeginFactor, time.Minute)
	createUpdateLimiter = newAccountLimiter(config.Server.AccountMutationRateLimit, time.Minute)
	connLimiter = NewConnLimiter(config.Server.MaxConnsPerIP)
	initSuggestRateLimiters(config.Server.SuggestRateLimit, config.Server.SuggestPreviewRateLimit)
	initFetchSuggestRateLimiters(config.Server.SuggestRateLimit, config.Server.SuggestPreviewRateLimit)
	initRegisterRateLimiter(config.Server.RegisterRateLimit)
	logging.Infof("Config reloaded from %s", path)
}

func main() {
	configPath := flag.String("config", "/etc/dansal/config.yaml", "path to config.yaml")
	printVersion := flag.Bool("version", false, "print version and build date then exit")
	flag.Parse()

	if *printVersion {
		fmt.Printf("dansal %s (built %s)\n", Version, BuildTime)
		os.Exit(0)
	}

	tag := "dansal"
	if inst := instance.FromConfigArg(); inst != "" {
		tag = "dansal@" + inst
	}
	logging.Setup(tag)

	var err error

	configFilePath = *configPath
	config, err = loadConfig(*configPath)
	if err != nil {
		logging.Warnf("could not load %s, using defaults: %v", *configPath, err)
		config = &Config{}
	}
	applyDefaults(config)

	// #1645: a bad server.log_level stops startup here, on stderr, because the
	// level filter would hide a Fatal message written through the logger.
	if err := logging.SetLevel(config.Server.LogLevel); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	logging.Infof("log level set: %s", config.Server.LogLevel)

	// #1394: server.timezone is the authoritative instance-wide zone every
	// timezone-less event input is parsed in and every stored epoch is
	// rendered in (see instanceTimezone/instanceLoc, ical_time.go). Validated
	// here, before anything starts serving: an invalid IANA name fails
	// startup outright rather than silently misdisplaying every event with
	// no indication anything is wrong.
	instanceTimezone, err = validateInstanceTimezone(config.Server.Timezone)
	if err != nil {
		log.Fatal(err)
	}

	if config.Server.InternalSharedSecret == "" {
		logging.Warnf("server.internal_shared_secret is unset — dansal-web's loopback API calls are NOT exempt from RateLimitMiddleware/ConnLimitMiddleware and share the same per-IP budget as all public traffic (rate_limit=%d/min, max_conns_per_ip=%d); set it to match dansal-web's internal_shared_secret (see #1118)", config.Server.RateLimit, config.Server.MaxConnsPerIP)
	}

	if len(config.Server.AllowedOrigins) == 0 {
		if u, err := url.Parse(config.Server.BaseURL); err == nil && u.Host != "" {
			logging.Infof("server.allowed_origins is unset — CORS restricted to base_url origin (%s://%s)", u.Scheme, u.Host)
		} else {
			logging.Infof("warning: server.allowed_origins and base_url are both unset — CORS blocked for all origins; set base_url or allowed_origins in config")
		}
	}

	if err := loadOrGenerateInviteSigningKey(); err != nil {
		log.Fatal(err)
	}
	initSigningKey()

	dsn := fmt.Sprintf("%s?_journal_mode=WAL&_synchronous=NORMAL&_busy_timeout=5000&_txlock=immediate&_foreign_keys=ON&_cache_size=-8000&_temp_store=memory&_mmap_size=134217728",
		config.Server.DBPath)
	// #1732: at debug level open through the tracking driver, which records
	// where each open result set and transaction was started (dbtrack.go).
	driverName := "sqlite3"
	if logging.Debugging() {
		driverName = trackedDriverName
		trackingDB = true
	}
	db, err = sql.Open(driverName, dsn)
	if err != nil {
		log.Fatal(err)
	}
	db.SetMaxOpenConns(config.Server.DBMaxConns)
	db.SetMaxIdleConns(max(1, config.Server.DBMaxConns/2))
	db.SetConnMaxLifetime(time.Hour)
	if err = db.Ping(); err != nil {
		log.Fatal(err)
	}
	if err = createTables(); err != nil {
		log.Fatal(err)
	}
	migrateDB()
	logOrgSlugCollisions() // #2218: report orgs sharing a page URL
	logUnmappedCountries()
	initImageCache(config.Server.ImagesDir)
	initMusicianImageCache(config.Server.ImagesDir + "/musicians")
	initGalleryImages(config.Server.ImagesDir + "/gallery")
	initOrgImageCache(config.Server.ImagesDir + "/orgs")
	initLocationImageCache(config.Server.ImagesDir + "/locations")
	initSeriesImageCache(config.Server.ImagesDir + "/series")
	initAvatarCaches(config.Server.ImagesDir)
	initMetrics()
	startTokenCleanup()
	startDBPoolLogger()
	startScheduledBackup()
	logging.Infof("Database initialized successfully")

	rateLimiter = NewRateLimiter(config.Server.RateLimit, time.Minute)
	loginRateLimiter = NewRateLimiter(config.Server.LoginRateLimit, time.Minute)
	passkeyBeginLimiter = NewRateLimiter(config.Server.LoginRateLimit*passkeyBeginFactor, time.Minute)
	createUpdateLimiter = newAccountLimiter(config.Server.AccountMutationRateLimit, time.Minute)
	connLimiter = NewConnLimiter(config.Server.MaxConnsPerIP)
	initSuggestRateLimiters(config.Server.SuggestRateLimit, config.Server.SuggestPreviewRateLimit)
	initFetchSuggestRateLimiters(config.Server.SuggestRateLimit, config.Server.SuggestPreviewRateLimit)
	initRegisterRateLimiter(config.Server.RegisterRateLimit)
	initResendRateLimiter()
	startAutoDeclineJob()
	initWebAuthn()

	smux := http.NewServeMux()
	registerAPIRoutes(smux)

	// Middleware chain: MetricsMiddleware is outermost to capture all status codes.
	handler := MetricsMiddleware(smux)(middlewareChain(icsRouter(smux),
		CORSMiddleware,
		SecurityHeadersMiddleware,
		GzipMiddleware,
		ErrorIDMiddleware,       // inside Gzip so it sees uncompressed JSON
		PanicRecoveryMiddleware, // inside ErrorID so a recovered panic still gets an error_id (#991)
		MaxBodyMiddleware,
		MalformedQueryMiddleware, // reject ?foo=bar?baz=qux before rate-limit accounting
		ConnLimitMiddleware,
		RateLimitMiddleware,
	))

	adminLn := startAdminSocket(config.Server.AdminSocket)
	startMetricsServer()
	go runHeartbeat()
	go runTelegramChannels() // #1944, #1945: no-op until a group is configured
	go runMatrixRooms()      // #2136: no-op until matrix_event_rooms is on

	listenAddr := getListenAddr()
	logging.Infof("dansal %s (built %s) starting on %s", Version, BuildTime, listenAddr)
	srv := &http.Server{
		Addr:              listenAddr,
		Handler:           handler,
		ReadHeaderTimeout: time.Duration(config.Server.ReadHeaderTimeoutSecs) * time.Second,
		ReadTimeout:       time.Duration(config.Server.ReadTimeoutSecs) * time.Second,
		WriteTimeout:      time.Duration(config.Server.WriteTimeoutSecs) * time.Second,
		IdleTimeout:       time.Duration(config.Server.IdleTimeoutSecs) * time.Second,
	}

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		log.Fatal(err)
	}
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()
	sdNotify("READY=1")

	watchCtx, stopWatch := context.WithCancel(context.Background())
	defer stopWatch()
	if interval := watchdogInterval(); interval > 0 {
		go runWatchdog(watchCtx, interval/4, dbAlive, sdNotify)
	}

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	for sig := range sigs {
		if sig == syscall.SIGHUP {
			reloadConfig(*configPath)
			continue
		}
		break
	}
	logging.Infof("Shutting down...")
	sdNotify("STOPPING=1")
	stopWatch()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if adminLn != nil {
		adminLn.Close()
	}
	if err := srv.Shutdown(ctx); err != nil {
		logging.Errorf("Shutdown error: %v", err)
	}
	logging.Infof("Server stopped")
}

// routeMux is the subset of *http.ServeMux that route registration uses, so
// the OpenAPI drift test can record every registered pattern with a fake mux
// (a ServeMux can't enumerate its patterns, #1970).
type routeMux interface {
	Handle(pattern string, handler http.Handler)
	HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request))
}

// registerAPIRoutes registers every API route on smux. Every route here must
// have an entry in openapi.yaml (deprecated aliases with deprecated: true);
// TestOpenAPICoversEveryRoute fails otherwise (#1970).
func registerAPIRoutes(smux routeMux) {
	// OPTIONS schema responders for every schema-discoverable write route
	// come from the registry in schema.go (#1383).
	registerSchemaRoutes(smux)

	// auth wraps a handler with TokenMiddleware (requires valid session token).
	auth := func(h http.HandlerFunc) http.Handler { return TokenMiddleware(http.HandlerFunc(h)) }
	// optAuth enriches the response when a token is present but does not require one.
	optAuth := OptionalTokenMiddleware

	// Info endpoint (public)
	smux.HandleFunc("GET /api/v1/info", getInfo)

	// Health endpoint (public)
	smux.HandleFunc("GET /api/v1/health", healthHandler)

	// OpenAPI 3.1 endpoint reference (public, #1970)
	smux.HandleFunc("GET /api/v1/openapi.yaml", getOpenAPISpec)

	// Public key for validating invite-link JWTs (see invite_jwt.go, #769).
	smux.HandleFunc("GET /.well-known/jwks.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		json.NewEncoder(w).Encode(inviteJWKS())
	})

	// Authentication endpoints (no token required)
	// Only POST: login mutates server state (it creates a session and returns a
	// token), and GET is defined as safe and idempotent (RFC 9110 §9.1.1). A GET
	// alias here looked harmless to any intermediary and was a latent CSRF shape
	// once a caching proxy or a later refactor started passing a body through.
	// The route was also dead: login() reads a form or a JSON body, so a
	// bodyless GET could never have succeeded. Dropped in #1378; net/http now
	// answers 405 with Allow: POST, DELETE from the surviving patterns.
	smux.HandleFunc("POST /api/v1/login", login)
	smux.HandleFunc("DELETE /api/v1/login", logout)
	smux.HandleFunc("POST /api/v1/cert-login", certLogin)
	smux.HandleFunc("POST /api/v1/login/magic", requestMagicLogin)
	// The consuming GET forms are deprecated (#1968): GET must be safe, and
	// mail scanners prefetching an emailed link burned the token. dansal_web
	// POSTs the token in the body instead.
	smux.HandleFunc("GET /api/v1/login/magic/{token}", deprecatedAlias("/api/v1/login/magic/consume", useMagicLogin))
	smux.HandleFunc("POST /api/v1/login/magic/consume", useMagicLogin)

	// Verification endpoints (public)
	smux.HandleFunc("GET /api/v1/verify/{token}", deprecatedAlias("/api/v1/verify", consumeVerification)) // deprecated (#1968)
	smux.HandleFunc("POST /api/v1/verify", consumeVerification)
	smux.HandleFunc("GET /api/v1/invites/{token}", getInviteInfo)
	smux.HandleFunc("POST /api/v1/invites/{token}", useInvite)
	smux.HandleFunc("POST /api/v1/invites/{token}/publisher", redeemPublisherInvite)
	smux.HandleFunc("POST /api/v1/invites/{token}/webauthn/begin", webauthnInviteBegin)
	smux.HandleFunc("POST /api/v1/invites/{token}/webauthn/finish", webauthnInviteFinish)

	// OIDC/SSO (#1095): providers list is public read; start/callback are
	// unauthenticated (pre-login) but rate-limited inside the handlers;
	// provider management is admin-only (checked inside the handlers).
	smux.Handle("GET /api/v1/oidc/providers", optAuth(http.HandlerFunc(getOIDCProviders)))
	smux.Handle("POST /api/v1/oidc/providers", auth(createOIDCProvider))
	smux.Handle("DELETE /api/v1/oidc/providers/{id}", auth(deleteOIDCProvider))
	smux.HandleFunc("POST /api/v1/oidc/start", oidcStart)
	smux.HandleFunc("POST /api/v1/oidc/callback", oidcCallback)
	// #1096: link/unlink an OIDC identity on an already-existing account.
	smux.Handle("POST /api/v1/oidc/link-start", auth(oidcLinkStart))
	smux.HandleFunc("POST /api/v1/auth/webauthn/login/begin", webauthnLoginBegin)
	smux.HandleFunc("POST /api/v1/auth/webauthn/login/finish", webauthnLoginFinish)
	smux.HandleFunc("POST /api/v1/auth/webauthn/totp-challenge", webauthnTOTPChallenge)

	// Telegram bot webhook (public, called by Telegram servers)
	smux.HandleFunc("POST /telegram/webhook", telegramWebhookHandler)

	// Contact board — public reads and post actions
	smux.HandleFunc("GET /api/v1/contact-posts", listAllContactPosts)
	smux.HandleFunc("GET /api/v1/events/{id}/contact-posts", listContactPosts)
	smux.Handle("POST /api/v1/events/{id}/contact-posts", optAuth(http.HandlerFunc(createContactPost)))
	smux.HandleFunc("GET /api/v1/contact-posts/manage/{token}", getContactPostByToken)
	smux.HandleFunc("POST /api/v1/contact-posts/resend-manage", resendContactManage)
	smux.HandleFunc("POST /api/v1/board-sessions", createBoardSessionHandler)
	smux.HandleFunc("GET /api/v1/board-sessions/me", getBoardSessionMeHandler)
	smux.HandleFunc("DELETE /api/v1/board-sessions/me", deleteBoardSessionMeHandler)
	smux.HandleFunc("POST /api/v1/board-sessions/renew-request", requestBoardSessionRenewHandler)
	smux.HandleFunc("GET /api/v1/board-sessions/renew/{token}", deprecatedAlias("/api/v1/board-sessions/renew", useBoardSessionRenewHandler)) // deprecated (#1968)
	// Header/body forms of the two token-in-path routes below. The GET forms
	// remain registered for emailed click-through links; these exist so an
	// app-driven caller never puts a single-use credential in a path segment,
	// where it lands in access logs (#1382).
	smux.HandleFunc("POST /api/v1/board-sessions/renew", useBoardSessionRenewHandler)
	smux.HandleFunc("GET /api/v1/contact-post-images/{img_id}", getContactPostImage)
	smux.HandleFunc("POST /api/v1/contact-posts/{id}/images", uploadContactPostImage)
	smux.HandleFunc("DELETE /api/v1/contact-posts/{id}/images/{img_id}", deleteContactPostImage)
	smux.HandleFunc("PUT /api/v1/contact-posts/{id}", putContactPost)
	smux.HandleFunc("PATCH /api/v1/contact-posts/{id}", updateContactPost)
	smux.HandleFunc("DELETE /api/v1/contact-posts/token/{token}", deleteContactPostByManageToken)
	smux.Handle("POST /api/v1/contact-posts/{id}/contact", optAuth(http.HandlerFunc(contactPoster)))
	smux.HandleFunc("GET /api/v1/contact-requests/verify/{token}", deprecatedAlias("/api/v1/contact-requests/verify", verifyContactRequest)) // deprecated (#1968)
	smux.HandleFunc("POST /api/v1/contact-requests/verify", verifyContactRequest)

	// Bookings — public create + verify
	smux.HandleFunc("POST /api/v1/events/{id}/bookings", createBooking)
	smux.HandleFunc("GET /api/v1/bookings/verify/{token}", deprecatedAlias("/api/v1/bookings/verify", verifyBooking)) // deprecated (#1968)
	smux.HandleFunc("POST /api/v1/bookings/verify", verifyBooking)

	// Public reads — OptionalTokenMiddleware enriches the response when a valid
	// token is present (e.g. editable flag, unpublished events).
	smux.HandleFunc("GET /api/v1/vocabulary", getVocabulary)
	smux.Handle("GET /api/v1/events", optAuth(http.HandlerFunc(getEvents)))
	// #1436: always public/published-only, so no optAuth wrapper needed.
	smux.HandleFunc("GET /api/v1/events/nearby-counts", getEventsNearbyCounts)
	smux.HandleFunc("GET /api/v1/events/facets", getEventFacets) // #2363
	smux.Handle("GET /api/v1/events/{id}", optAuth(http.HandlerFunc(getEvent)))
	smux.HandleFunc("GET /api/v1/redirects/{entity}/{id}", getEntityRedirect)
	smux.Handle("GET /api/v1/locations", optAuth(http.HandlerFunc(getLocations)))
	smux.Handle("GET /api/v1/locations/cities", optAuth(http.HandlerFunc(getCities)))
	smux.Handle("GET /api/v1/locations/event-counts", auth(http.HandlerFunc(locationEventCounts)))
	smux.Handle("GET /api/v1/locations/{id}", optAuth(http.HandlerFunc(getLocation)))
	smux.Handle("GET /api/v1/organizations", optAuth(http.HandlerFunc(getOrganizations)))
	smux.Handle("GET /api/v1/organizations/stats", optAuth(http.HandlerFunc(getOrganizationStats)))
	smux.Handle("GET /api/v1/organizations/members", auth(getOrganizationMembersBulk))
	smux.Handle("GET /api/v1/organizations/{id}", optAuth(http.HandlerFunc(getOrganization)))
	smux.Handle("GET /api/v1/musicians", optAuth(http.HandlerFunc(getMusicians)))
	smux.Handle("GET /api/v1/musicians/{id}", optAuth(http.HandlerFunc(getMusician)))
	smux.Handle("GET /api/v1/instructors", optAuth(http.HandlerFunc(getInstructors)))
	smux.Handle("GET /api/v1/instructors/{id}", optAuth(http.HandlerFunc(getInstructor)))
	smux.Handle("GET /api/v1/events/{id}/instructors", optAuth(http.HandlerFunc(getEventInstructors)))
	smux.Handle("GET /api/v1/tags", optAuth(http.HandlerFunc(getTags)))
	smux.Handle("GET /api/v1/category-aliases", optAuth(http.HandlerFunc(getCategoryAliases)))
	smux.Handle("POST /api/v1/category-aliases", auth(createCategoryAlias))
	smux.Handle("DELETE /api/v1/category-aliases", auth(deleteCategoryAlias))
	smux.Handle("GET /api/v1/dances", optAuth(http.HandlerFunc(getDances)))
	smux.Handle("GET /api/v1/collections", http.HandlerFunc(listCollections))
	smux.Handle("GET /api/v1/collections/{id}", http.HandlerFunc(getCollection))
	smux.Handle("POST /api/v1/collections", auth(createCollection))
	smux.Handle("POST /api/v1/collections/preview", auth(previewCollection))
	smux.Handle("PUT /api/v1/collections/{id}", auth(updateCollection))
	smux.Handle("DELETE /api/v1/collections/{id}", auth(deleteCollection))
	smux.Handle("GET /api/v1/images/{event_id}", optAuth(http.HandlerFunc(getEventImage)))
	smux.HandleFunc("GET /api/v1/musician-images/{id}", getMusicianImage)
	smux.HandleFunc("GET /api/v1/gallery-images/{id}", getGalleryImage)
	smux.HandleFunc("GET /api/v1/org-images/{id}", getOrgImage)
	smux.HandleFunc("GET /api/v1/event-banner/{event_id}", getEventBannerImage)
	smux.HandleFunc("GET /api/v1/events/{id}/social/{file}", getEventSocialImage) // #2036
	// optAuth: an org member's token unlocks ?qr_url=/?more_text= (#2101).
	smux.Handle("GET /api/v1/organizations/{id}/social/{file}", optAuth(http.HandlerFunc(getOrgSocialImage))) // #2036

	// Anonymous suggestion endpoints
	smux.HandleFunc("POST /api/v1/events/suggest-preview", suggestPreviewHandler)
	smux.HandleFunc("POST /api/v1/events/suggest", suggestHandler)
	smux.HandleFunc("POST /api/v1/events/suggest/similar", suggestSimilarHandler)                                                        // #2365
	smux.HandleFunc("GET /api/v1/events/suggest/verify/{token}", deprecatedAlias("/api/v1/events/suggest/verify", suggestVerifyHandler)) // deprecated (#1968)
	smux.HandleFunc("POST /api/v1/events/suggest/verify", suggestVerifyHandler)
	smux.HandleFunc("GET /api/v1/events/suggest/manage/{token}", getSuggestManageEvent)
	smux.HandleFunc("PATCH /api/v1/events/suggest/manage/{token}", patchSuggestManageEvent)
	smux.HandleFunc("POST /api/v1/events/suggest/manage/{token}/image", postSuggestManageImage)

	// Self-registration endpoints
	smux.HandleFunc("POST /api/v1/register", registerHandler)
	smux.HandleFunc("GET /api/v1/register/status/{id}", registerStatusHandler)
	smux.HandleFunc("POST /api/v1/register/resend/{token}", registerResendHandler)
	smux.HandleFunc("DELETE /api/v1/register/{token}", registerCancelHandler)
	smux.HandleFunc("GET /api/v1/register/verify/email/{token}", deprecatedAlias("/api/v1/register/verify/email", verifyEmailRegHandler)) // deprecated (#1968)
	smux.HandleFunc("POST /api/v1/register/verify/email", verifyEmailRegHandler)
	smux.HandleFunc("POST /api/v1/register/passkey/begin", webauthnRegBegin)
	smux.HandleFunc("POST /api/v1/register/passkey/finish", webauthnRegFinish)
	smux.HandleFunc("POST /api/v1/register/password", registerPasswordHandler)
	smux.Handle("GET /api/v1/pending-registrations", auth(listPendingRegsHandler))
	smux.Handle("GET /api/v1/pending-registrations/count", auth(pendingRegCountHandler))
	smux.Handle("GET /api/v1/dashboard/attention", auth(dashboardAttentionHandler))
	smux.Handle("POST /api/v1/pending-registrations/{id}/approve", auth(approveRegHandler))
	smux.Handle("DELETE /api/v1/pending-registrations/{id}", auth(rejectRegHandler))

	// Protected event writes
	smux.Handle("POST /api/v1/events/preview", auth(previewEventsHandler))
	smux.Handle("POST /api/v1/events/bulk-set-location", auth(http.HandlerFunc(bulkSetEventLocation)))
	smux.Handle("POST /api/v1/events/bulk-set-time", auth(http.HandlerFunc(bulkSetEventTime)))
	smux.Handle("POST /api/v1/events/bulk-set-attributes", auth(http.HandlerFunc(bulkSetEventAttributes)))
	smux.Handle("POST /api/v1/events", auth(accountMutationLimit(createEvent)))
	smux.Handle("PUT /api/v1/events/{id}", auth(accountMutationLimit(updateEvent)))
	smux.Handle("PATCH /api/v1/events/{id}", auth(accountMutationLimit(patchEvent)))
	smux.Handle("POST /api/v1/events/{id}/publish", auth(publishEvent))
	smux.Handle("GET /api/v1/events/{id}/venue-check", auth(getEventVenueCheck))           // #2204
	smux.Handle("POST /api/v1/events/{id}/venue-check", auth(postEventVenueCheck))         // #2204
	smux.Handle("POST /api/v1/events/{id}/reject", auth(rejectEventHandler))               // #2026
	smux.Handle("DELETE /api/v1/events/{id}/reject", auth(rejectEventHandler))             // #2026
	smux.Handle("GET /api/v1/remote-images", auth(listRemoteImagesHandler))                // #2034
	smux.Handle("POST /api/v1/remote-images/{id}/approve", auth(remoteImageActionHandler)) // #2034
	smux.Handle("DELETE /api/v1/remote-images/{id}", auth(remoteImageActionHandler))       // #2034
	smux.Handle("POST /api/v1/events/{id}/cancel", auth(cancelEvent))
	smux.Handle("POST /api/v1/events/{id}/clone", auth(cloneEvent))
	smux.Handle("POST /api/v1/events/{id}/recheck-source", auth(recheckEventSource))
	smux.Handle("POST /api/v1/events/{id}/assign-org", auth(assignEventOrg)) // deprecated (#1380): PUT .../organization
	smux.Handle("POST /api/v1/events/bulk-assign-org", auth(bulkAssignEventOrg))
	smux.Handle("POST /api/v1/events/{id}/pending-edit/approve", auth(approvePendingEdit))
	smux.Handle("POST /api/v1/events/{id}/pending-edit/reject", auth(rejectPendingEdit))
	smux.Handle("POST /api/v1/events/{id}/remove-from-series", auth(http.HandlerFunc(removeEventFromSeries)))
	smux.Handle("POST /api/v1/events/{id}/decline", auth(declineEventHandler))
	smux.Handle("DELETE /api/v1/events/{id}", auth(deleteEvent))
	smux.Handle("POST /api/v1/entity-redirects", auth(putEntityRedirect))
	smux.Handle("GET /api/v1/events/{id}/duplicate-check", auth(http.HandlerFunc(duplicateCheckHandler)))
	smux.Handle("POST /api/v1/events/{id}/duplicate-resolve", auth(http.HandlerFunc(duplicateResolveHandler)))
	smux.Handle("POST /api/v1/events/{id}/timetable", auth(addTimetableEntries))
	smux.Handle("POST /api/v1/events/{id}/enrich", auth(http.HandlerFunc(enrichEvent)))
	smux.Handle("PUT /api/v1/events/{id}/timetable", auth(replaceTimetable))
	smux.Handle("DELETE /api/v1/events/{id}/timetable", auth(deleteTimetable))
	smux.Handle("PUT /api/v1/events/{id}/timetable/{entry_id}", auth(updateTimetableEntry))
	smux.Handle("DELETE /api/v1/events/{id}/timetable/{entry_id}", auth(deleteTimetableEntry))
	smux.Handle("GET /api/v1/events/{id}/timetable/history", optAuth(http.HandlerFunc(getTimetableHistory)))
	smux.Handle("GET /api/v1/events/{id}/bookings", auth(listBookings))
	smux.Handle("GET /api/v1/bookings/waiting", auth(listWaitingBookings)) // #2369
	// Syndication (#971, #953)
	smux.Handle("GET /api/v1/events/{id}/share-text", auth(http.HandlerFunc(getEventShareText)))
	smux.Handle("GET /api/v1/events/{id}/syndication", auth(http.HandlerFunc(getEventSyncStatus)))
	smux.Handle("POST /api/v1/events/{id}/syndication", auth(syndicateEvent))
	// Deprecated (#1379): vendor names in the path; use POST .../syndication {"target": ...}.
	smux.Handle("POST /api/v1/events/{id}/syndicate/eventbrite", auth(syndicateEventLegacy(syndicationTargetEventbrite)))
	smux.Handle("POST /api/v1/events/{id}/syndicate/social-dance-today", auth(syndicateEventLegacy(syndicationTargetSocialDanceToday)))

	// Event relationship sub-resources (#727)
	smux.Handle("PUT /api/v1/events/{id}/location", auth(http.HandlerFunc(setEventLocationRef)))
	smux.Handle("DELETE /api/v1/events/{id}/location", auth(http.HandlerFunc(unsetEventLocationRef)))
	smux.Handle("PUT /api/v1/events/{id}/locations/{location_id}", auth(addEventExtraLocation))
	smux.Handle("DELETE /api/v1/events/{id}/locations/{location_id}", auth(removeEventExtraLocation))
	smux.Handle("PUT /api/v1/events/{id}/locations/{location_id}/primary", auth(setEventExtraLocationPrimary))
	smux.Handle("PUT /api/v1/events/{id}/organization", auth(http.HandlerFunc(setEventOrganizationRef)))
	smux.Handle("DELETE /api/v1/events/{id}/organization", auth(http.HandlerFunc(unsetEventOrganizationRef)))
	smux.Handle("PUT /api/v1/events/{id}/musicians/{musician_id}", auth(http.HandlerFunc(addEventJoinRow("musician_id", "musicians", "Musician", "event_musicians"))))
	smux.Handle("DELETE /api/v1/events/{id}/musicians/{musician_id}", auth(http.HandlerFunc(removeEventJoinRow("musician_id", "event_musicians"))))
	smux.Handle("PUT /api/v1/events/{id}/instructors/{instructor_id}", auth(http.HandlerFunc(addEventJoinRow("instructor_id", "instructors", "Instructor", "event_instructors"))))
	smux.Handle("DELETE /api/v1/events/{id}/instructors/{instructor_id}", auth(http.HandlerFunc(removeEventJoinRow("instructor_id", "event_instructors"))))
	smux.Handle("PUT /api/v1/events/{id}/dances/{dance_id}", auth(http.HandlerFunc(addEventJoinRow("dance_id", "dances", "Dance", "event_dances"))))
	smux.Handle("DELETE /api/v1/events/{id}/dances/{dance_id}", auth(http.HandlerFunc(removeEventJoinRow("dance_id", "event_dances"))))

	// Protected location writes
	smux.Handle("POST /api/v1/locations", auth(accountMutationLimit(createLocation)))
	smux.Handle("POST /api/v1/locations/merge", auth(mergeLocations))
	smux.Handle("POST /api/v1/organizations/merge", auth(mergeOrganizations))
	smux.Handle("GET /api/v1/organizations/{id}/merge-preview", auth(getOrgMergePreview))
	smux.Handle("POST /api/v1/locations/bulk-assign-org", auth(bulkAssignLocationOrg))
	smux.Handle("POST /api/v1/locations/unassign-org", auth(unassignLocationOrg)) // deprecated (#1380): DELETE .../organizations/{org_id}
	smux.Handle("PUT /api/v1/locations/{id}/organizations/{org_id}", auth(addLocationOrganization))
	smux.Handle("DELETE /api/v1/locations/{id}/organizations/{org_id}", auth(removeLocationOrganization))
	smux.Handle("PUT /api/v1/locations/{id}", auth(accountMutationLimit(putLocation)))
	smux.Handle("PATCH /api/v1/locations/{id}", auth(accountMutationLimit(patchLocation)))
	smux.Handle("POST /api/v1/locations/{id}/assign-org", auth(assignLocationOrg)) // deprecated (#1380): PUT .../organizations/{org_id}
	smux.Handle("GET /api/v1/locations/{id}/children", optAuth(http.HandlerFunc(getLocationChildren)))
	smux.Handle("POST /api/v1/locations/{id}/children", auth(createLocationChild))
	smux.Handle("POST /api/v1/locations/{id}/site-plan", auth(uploadLocationSitePlan))
	smux.Handle("DELETE /api/v1/locations/{id}/site-plan", auth(deleteLocationSitePlan))
	smux.HandleFunc("GET /api/v1/location-images/{id}", getLocationImage)
	smux.Handle("DELETE /api/v1/locations/{id}", auth(deleteLocation))

	// Dance endpoints (protected writes)
	smux.Handle("POST /api/v1/dances", auth(createDance))
	smux.Handle("PUT /api/v1/dances/{id}", auth(updateDance))
	smux.Handle("DELETE /api/v1/dances/{id}", auth(deleteDance))

	// Protected musician writes
	smux.Handle("POST /api/v1/musicians", auth(accountMutationLimit(createMusician)))
	smux.Handle("PUT /api/v1/musicians/{id}", auth(accountMutationLimit(updateMusician)))
	smux.Handle("PATCH /api/v1/musicians/{id}", auth(accountMutationLimit(patchMusician)))
	smux.Handle("DELETE /api/v1/musicians/{id}", auth(deleteMusician))
	smux.Handle("GET /api/v1/musicians/{id}/merge-preview", auth(getMusicianMergePreview)) // #2202
	smux.Handle("POST /api/v1/musicians/{id}/merge", auth(mergeMusicians))                 // #2202

	// Instructor endpoints
	smux.Handle("POST /api/v1/instructors", auth(accountMutationLimit(createInstructor)))
	smux.Handle("PUT /api/v1/instructors/{id}", auth(accountMutationLimit(updateInstructor)))
	smux.Handle("PATCH /api/v1/instructors/{id}", auth(accountMutationLimit(patchInstructor)))
	smux.Handle("DELETE /api/v1/instructors/{id}", auth(deleteInstructor))
	smux.Handle("PUT /api/v1/events/{id}/instructors", auth(setEventInstructors))

	// Protected image writes
	smux.Handle("POST /api/v1/events/{event_id}/image", auth(uploadEventImage))
	smux.Handle("POST /api/v1/images/{event_id}", auth(deprecatedAlias("/api/v1/events/{event_id}/image", uploadEventImage))) // deprecated (#1384)
	smux.Handle("DELETE /api/v1/events/{event_id}/image", auth(deleteEventImage))
	smux.Handle("DELETE /api/v1/images/{event_id}", auth(deprecatedAlias("/api/v1/events/{event_id}/image", deleteEventImage))) // deprecated (#1384)
	smux.Handle("POST /api/v1/musicians/{id}/image", auth(uploadMusicianImage))
	smux.Handle("POST /api/v1/musician-images/{id}", auth(deprecatedAlias("/api/v1/musicians/{id}/image", uploadMusicianImage))) // deprecated (#1384)
	smux.Handle("DELETE /api/v1/musicians/{id}/image", auth(deleteMusicianImage))
	smux.Handle("DELETE /api/v1/musician-images/{id}", auth(deprecatedAlias("/api/v1/musicians/{id}/image", deleteMusicianImage))) // deprecated (#1384)
	smux.Handle("POST /api/v1/musicians/{id}/gallery-images", auth(accountMutationLimit(musicianGallery.upload)))
	smux.Handle("PUT /api/v1/musicians/{id}/gallery", auth(accountMutationLimit(musicianGallery.update)))
	smux.Handle("DELETE /api/v1/musicians/{id}/gallery/{gid}", auth(musicianGallery.remove))
	smux.Handle("POST /api/v1/organizations/{id}/image", auth(uploadOrgImage))
	smux.Handle("POST /api/v1/org-images/{id}", auth(deprecatedAlias("/api/v1/organizations/{id}/image", uploadOrgImage))) // deprecated (#1384)
	smux.Handle("DELETE /api/v1/organizations/{id}/image", auth(deleteOrgImage))
	smux.Handle("DELETE /api/v1/org-images/{id}", auth(deprecatedAlias("/api/v1/organizations/{id}/image", deleteOrgImage))) // deprecated (#1384)

	// Avatar endpoints (JPEG, 400×400 max)
	smux.HandleFunc("GET /api/v1/org-avatars/{id}", avatarGetHandler(orgAvatars))
	smux.Handle("POST /api/v1/organizations/{id}/avatar", auth(avatarUploadHandler(orgAvatars, "organizations", "organization", isOrgMember)))
	smux.Handle("POST /api/v1/org-avatars/{id}", auth(deprecatedAlias("/api/v1/organizations/{id}/avatar", avatarUploadHandler(orgAvatars, "organizations", "organization", isOrgMember)))) // deprecated (#1384)
	smux.Handle("DELETE /api/v1/organizations/{id}/avatar", auth(avatarDeleteHandler(orgAvatars, "organization", isOrgMember)))
	smux.Handle("DELETE /api/v1/org-avatars/{id}", auth(deprecatedAlias("/api/v1/organizations/{id}/avatar", avatarDeleteHandler(orgAvatars, "organization", isOrgMember)))) // deprecated (#1384)
	smux.HandleFunc("GET /api/v1/musician-avatars/{id}", avatarGetHandler(musicianAvatars))
	smux.Handle("POST /api/v1/musicians/{id}/avatar", auth(avatarUploadHandler(musicianAvatars, "musicians", "musician", func(_, _ int) bool { return false })))
	smux.Handle("POST /api/v1/musician-avatars/{id}", auth(deprecatedAlias("/api/v1/musicians/{id}/avatar", avatarUploadHandler(musicianAvatars, "musicians", "musician", func(_, _ int) bool { return false })))) // deprecated (#1384)
	smux.Handle("DELETE /api/v1/musicians/{id}/avatar", auth(avatarDeleteHandler(musicianAvatars, "musician", func(_, _ int) bool { return false })))
	smux.Handle("DELETE /api/v1/musician-avatars/{id}", auth(deprecatedAlias("/api/v1/musicians/{id}/avatar", avatarDeleteHandler(musicianAvatars, "musician", func(_, _ int) bool { return false })))) // deprecated (#1384)
	smux.HandleFunc("GET /api/v1/instructor-avatars/{id}", avatarGetHandler(instructorAvatars))
	smux.Handle("POST /api/v1/instructors/{id}/avatar", auth(avatarUploadHandler(instructorAvatars, "instructors", "instructor", func(_, _ int) bool { return false })))
	smux.Handle("POST /api/v1/instructor-avatars/{id}", auth(deprecatedAlias("/api/v1/instructors/{id}/avatar", avatarUploadHandler(instructorAvatars, "instructors", "instructor", func(_, _ int) bool { return false })))) // deprecated (#1384)
	smux.Handle("DELETE /api/v1/instructors/{id}/avatar", auth(avatarDeleteHandler(instructorAvatars, "instructor", func(_, _ int) bool { return false })))
	smux.Handle("DELETE /api/v1/instructor-avatars/{id}", auth(deprecatedAlias("/api/v1/instructors/{id}/avatar", avatarDeleteHandler(instructorAvatars, "instructor", func(_, _ int) bool { return false })))) // deprecated (#1384)

	// User endpoints (protected). create-user, delete-user, and set-password
	// are intentionally CLI-only (dansal_admin) — not exposed via this API.
	smux.Handle("GET /api/v1/users", auth(getUsers))
	// The caller's own account (#1381): one prefix, /api/v1/me. The pre-#1381
	// spellings (/users/me, /user/…, /auth/totp) stay as deprecated aliases.
	smux.Handle("GET /api/v1/me", auth(getMe))
	smux.Handle("GET /api/v1/me/stats", auth(getMeStats))
	smux.Handle("GET /api/v1/me/export", auth(getMeExport))
	smux.Handle("DELETE /api/v1/me", auth(deleteOwnAccount))
	smux.Handle("POST /api/v1/me/password", auth(changeOwnPassword))
	smux.Handle("POST /api/v1/me/magic-link", auth(generateSelfMagicLink))
	smux.Handle("GET /api/v1/me/oidc-identities", auth(listUserOIDCIdentities))
	smux.Handle("DELETE /api/v1/me/oidc-identities/{id}", auth(deleteUserOIDCIdentity))
	smux.Handle("GET /api/v1/me/webauthn/credentials", auth(webauthnUserCredentialsList))
	smux.Handle("DELETE /api/v1/me/webauthn/credentials/{id}", auth(webauthnUserCredentialDelete))
	smux.Handle("POST /api/v1/me/webauthn/register/begin", auth(webauthnUserRegisterBegin))
	smux.Handle("POST /api/v1/me/webauthn/register/finish", auth(webauthnUserRegisterFinish))
	smux.Handle("GET /api/v1/me/totp/setup", auth(totpSetupHandler))
	smux.Handle("POST /api/v1/me/totp/confirm", auth(totpConfirmHandler))
	smux.Handle("DELETE /api/v1/me/totp", auth(totpDisableHandler))
	smux.Handle("DELETE /api/v1/users/me", auth(deprecatedAlias("/api/v1/me", deleteOwnAccount)))
	smux.Handle("POST /api/v1/user/password", auth(deprecatedAlias("/api/v1/me/password", changeOwnPassword)))
	smux.Handle("POST /api/v1/users/me/magic-link", auth(deprecatedAlias("/api/v1/me/magic-link", generateSelfMagicLink)))
	smux.Handle("GET /api/v1/user/oidc-identities", auth(deprecatedAlias("/api/v1/me/oidc-identities", listUserOIDCIdentities)))
	smux.Handle("DELETE /api/v1/user/oidc-identities/{id}", auth(deprecatedAlias("/api/v1/me/oidc-identities/{id}", deleteUserOIDCIdentity)))
	smux.Handle("GET /api/v1/user/webauthn/credentials", auth(deprecatedAlias("/api/v1/me/webauthn/credentials", webauthnUserCredentialsList)))
	smux.Handle("DELETE /api/v1/user/webauthn/credentials/{id}", auth(deprecatedAlias("/api/v1/me/webauthn/credentials/{id}", webauthnUserCredentialDelete)))
	smux.Handle("POST /api/v1/user/webauthn/register/begin", auth(deprecatedAlias("/api/v1/me/webauthn/register/begin", webauthnUserRegisterBegin)))
	smux.Handle("POST /api/v1/user/webauthn/register/finish", auth(deprecatedAlias("/api/v1/me/webauthn/register/finish", webauthnUserRegisterFinish)))
	smux.Handle("GET /api/v1/auth/totp/setup", auth(deprecatedAlias("/api/v1/me/totp/setup", totpSetupHandler)))
	smux.Handle("POST /api/v1/auth/totp/confirm", auth(deprecatedAlias("/api/v1/me/totp/confirm", totpConfirmHandler)))
	smux.Handle("DELETE /api/v1/auth/totp", auth(deprecatedAlias("/api/v1/me/totp", totpDisableHandler)))
	smux.Handle("GET /api/v1/users/{id}", auth(getUser))
	smux.Handle("GET /api/v1/users/{id}/organizations", auth(getUserOrganizations))
	smux.Handle("PUT /api/v1/users/{id}", auth(updateUser))
	smux.Handle("GET /api/v1/pending-invites", auth(listPendingInvites))
	smux.Handle("POST /api/v1/pending-invites/{id}/resend", auth(resendInvite))
	smux.Handle("POST /api/v1/users/{id}/verify", auth(sendVerification))
	smux.Handle("POST /api/v1/users/{id}/magic-link", auth(generateAdminMagicLink))
	smux.Handle("POST /api/v1/users/{id}/telegram/message", auth(sendTelegramMessageToUser))

	// Contact board — protected delete
	smux.Handle("DELETE /api/v1/contact-posts/{id}", auth(deleteContactPost))

	// Bookings — protected management
	smux.Handle("GET /api/v1/bookings/checkin/{qr_token}", auth(checkinBooking))
	smux.Handle("PATCH /api/v1/bookings/{id}/status", auth(updateBookingStatus))
	smux.Handle("DELETE /api/v1/bookings/{id}", auth(deleteBooking))

	// Event series endpoints
	smux.Handle("GET /api/v1/series", auth(getSeries))
	smux.Handle("POST /api/v1/series", auth(createSeries))
	smux.HandleFunc("GET /api/v1/series-by-token/{token}", getSeriesByToken)
	smux.HandleFunc("PATCH /api/v1/series-by-token/{token}/events/{eventID}", patchSeriesEventDescription)
	smux.Handle("GET /api/v1/series/{id}", auth(getSeriesByID))
	smux.Handle("PUT /api/v1/series/{id}", auth(updateSeries))
	smux.Handle("DELETE /api/v1/series/{id}", auth(deleteSeries))
	smux.Handle("POST /api/v1/series/{id}/add-date", auth(addSeriesDate))
	smux.Handle("POST /api/v1/series/{id}/apply-to-events", auth(http.HandlerFunc(applySeriesEventsHandler)))
	smux.Handle("POST /api/v1/series/{id}/descriptions", auth(http.HandlerFunc(updateSeriesDescriptions)))
	smux.Handle("POST /api/v1/series/{id}/assign-events", auth(http.HandlerFunc(assignSeriesEvents)))
	smux.Handle("POST /api/v1/series/{id}/token/regenerate", auth(regenerateSeriesToken))
	smux.Handle("POST /api/v1/series/{id}/token/revoke", auth(revokeSeriesToken))
	smux.Handle("GET /api/v1/series/{id}/events", auth(http.HandlerFunc(getSeriesEvents)))
	smux.Handle("PUT /api/v1/series/{id}/events/{event_id}", auth(http.HandlerFunc(addSeriesEvent)))
	smux.Handle("DELETE /api/v1/series/{id}/events/{event_id}", auth(http.HandlerFunc(removeSeriesEvent)))

	// Series image endpoints
	smux.HandleFunc("GET /api/v1/series-images/{id}", getSeriesImage)
	smux.Handle("POST /api/v1/series/{id}/image", auth(uploadSeriesImage))
	smux.Handle("POST /api/v1/series-images/{id}", auth(deprecatedAlias("/api/v1/series/{id}/image", uploadSeriesImage))) // deprecated (#1384)
	smux.Handle("DELETE /api/v1/series/{id}/image", auth(http.HandlerFunc(deleteSeriesImage)))
	smux.Handle("DELETE /api/v1/series-images/{id}", auth(deprecatedAlias("/api/v1/series/{id}/image", http.HandlerFunc(deleteSeriesImage)))) // deprecated (#1384)

	// Organization writes (protected)
	smux.Handle("POST /api/v1/organizations", auth(accountMutationLimit(createOrganization)))
	smux.Handle("GET /api/v1/organizations/check-actor-name", auth(checkActorName))
	smux.Handle("PUT /api/v1/organizations/{id}", auth(accountMutationLimit(updateOrganization)))
	smux.Handle("PATCH /api/v1/organizations/{id}", auth(accountMutationLimit(patchOrganization)))
	smux.Handle("DELETE /api/v1/organizations/{id}", auth(deleteOrganization))
	smux.Handle("GET /api/v1/organizations/{id}/members", auth(getOrganizationMembers))
	smux.Handle("POST /api/v1/organizations/{id}/members", auth(addOrganizationMember))
	smux.Handle("DELETE /api/v1/organizations/{id}/members/{user_id}", auth(removeOrganizationMember))
	smux.Handle("GET /api/v1/organizations/{id}/syndication", auth(http.HandlerFunc(getSyndicationConfig)))
	smux.Handle("PUT /api/v1/organizations/{id}/syndication", auth(http.HandlerFunc(putSyndicationConfig)))
	smux.Handle("GET /api/v1/organizations/{id}/telegram", auth(http.HandlerFunc(getOrgTelegram)))                       // #1945
	smux.Handle("PUT /api/v1/organizations/{id}/telegram", auth(accountMutationLimit(http.HandlerFunc(putOrgTelegram)))) // #1945

	// Fetch URL endpoints (protected)
	smux.Handle("GET /api/v1/feeds", auth(getFetchSources))
	smux.Handle("GET /api/v1/fetchurl", auth(deprecatedAlias("/api/v1/feeds", getFetchSources))) // deprecated (#1384)
	smux.Handle("POST /api/v1/feeds", auth(fetchURL))
	smux.Handle("POST /api/v1/fetchurl", auth(deprecatedAlias("/api/v1/feeds", fetchURL))) // deprecated (#1384)
	// Anonymous feed suggestion (#1333 phase 1) — no auth, rate-limited like
	// the anonymous event-suggestion endpoints above.
	smux.HandleFunc("POST /api/v1/feeds/suggest-preview", fetchSuggestPreviewHandler)
	smux.HandleFunc("POST /api/v1/fetchurl/suggest-preview", deprecatedAlias("/api/v1/feeds/suggest-preview", fetchSuggestPreviewHandler)) // deprecated (#1384)
	smux.HandleFunc("POST /api/v1/feeds/suggest", fetchSuggestHandler)
	smux.HandleFunc("POST /api/v1/fetchurl/suggest", deprecatedAlias("/api/v1/feeds/suggest", fetchSuggestHandler)) // deprecated (#1384)
	smux.Handle("POST /api/v1/feeds/bulk-delete", auth(bulkDeleteFetchSources))
	smux.Handle("POST /api/v1/fetchurl/bulk-delete", auth(deprecatedAlias("/api/v1/feeds/bulk-delete", bulkDeleteFetchSources))) // deprecated (#1384)
	smux.Handle("POST /api/v1/feeds/bulk-fetch", auth(bulkFetchURLsByIDs))
	smux.Handle("POST /api/v1/fetchurl/bulk-fetch", auth(deprecatedAlias("/api/v1/feeds/bulk-fetch", bulkFetchURLsByIDs))) // deprecated (#1384)
	smux.Handle("POST /api/v1/feeds/bulk-assign-org", auth(bulkAssignFetchSourceOrg))
	smux.Handle("POST /api/v1/fetchurl/bulk-assign-org", auth(deprecatedAlias("/api/v1/feeds/bulk-assign-org", bulkAssignFetchSourceOrg))) // deprecated (#1384)
	smux.Handle("GET /api/v1/feeds/{id}", auth(getFetchSource))
	smux.Handle("POST /api/v1/feeds/{id}/robots-ack", auth(robotsAckFetchSource))
	smux.Handle("GET /api/v1/fetchurl/{id}", auth(deprecatedAlias("/api/v1/feeds/{id}", getFetchSource))) // deprecated (#1384)
	smux.Handle("PATCH /api/v1/feeds/{id}", auth(patchFetchSource))
	smux.Handle("PATCH /api/v1/fetchurl/{id}", auth(deprecatedAlias("/api/v1/feeds/{id}", patchFetchSource))) // deprecated (#1384)
	smux.Handle("DELETE /api/v1/feeds/{id}", auth(deleteFetchSource))
	smux.Handle("DELETE /api/v1/fetchurl/{id}", auth(deprecatedAlias("/api/v1/feeds/{id}", deleteFetchSource))) // deprecated (#1384)
	smux.Handle("POST /api/v1/feeds/{id}/fetch", auth(fetchURLByID))
	smux.Handle("GET /api/v1/feeds/{id}/fetch/{job}", auth(getFetchJob))
	smux.Handle("POST /api/v1/fetchurl/{id}/fetch", auth(deprecatedAlias("/api/v1/feeds/{id}/fetch", fetchURLByID))) // deprecated (#1384)

	// Pending feed suggestions review (#1333 phase 2) — same admin-or-org-member
	// posture as pending_registrations; enforced inside each handler.
	smux.Handle("GET /api/v1/feeds/suggestions", auth(listPendingFetchSuggestionsHandler))
	smux.Handle("GET /api/v1/fetchurl-suggestions", auth(deprecatedAlias("/api/v1/feeds/suggestions", listPendingFetchSuggestionsHandler))) // deprecated (#1384)
	smux.Handle("POST /api/v1/feeds/suggestions/{id}/approve", auth(approveFetchSuggestionHandler))
	smux.Handle("POST /api/v1/fetchurl-suggestions/{id}/approve", auth(deprecatedAlias("/api/v1/feeds/suggestions/{id}/approve", approveFetchSuggestionHandler))) // deprecated (#1384)
	smux.Handle("POST /api/v1/feeds/suggestions/{id}/reject", auth(rejectFetchSuggestionHandler))
	smux.Handle("POST /api/v1/fetchurl-suggestions/{id}/reject", auth(deprecatedAlias("/api/v1/feeds/suggestions/{id}/reject", rejectFetchSuggestionHandler))) // deprecated (#1384)

	// API key endpoints (protected)
	smux.Handle("GET /api/v1/apikeys", auth(listAPIKeys))
	smux.Handle("POST /api/v1/apikeys", auth(createAPIKey))
	smux.Handle("DELETE /api/v1/apikeys/{id}", auth(deleteAPIKey))
	// Not wrapped in auth(): renewAPIKey looks up the api_keys row directly
	// (needs its id/expires_at/created_at, which resolveCaller doesn't expose)
	// rather than going through the generic session/API-key resolver.
	smux.Handle("POST /api/v1/apikeys/renew", http.HandlerFunc(renewAPIKey))
	// Not wrapped in auth(): revokeCurrentAPIKey authenticates by the presented
	// key itself (self-revoke), same reasoning as renewAPIKey above.
	smux.Handle("DELETE /api/v1/apikeys/current", http.HandlerFunc(revokeCurrentAPIKey))
	// #1366: same self-authenticated-by-presenting-the-key shape as renewAPIKey.
	smux.Handle("POST /api/v1/apikeys/rotate-signing-secret", http.HandlerFunc(rotateSigningSecret))
	smux.Handle("POST /api/v1/publishers", auth(createPublisher))
	smux.Handle("POST /api/v1/publishers/token", auth(publisherToken))
	smux.Handle("POST /api/v1/publishers/{id}/regenerate-key", auth(regeneratePublisherKey))
	// #1370: publisher webhook subscriptions.
	smux.Handle("GET /api/v1/publishers/{id}/webhooks", auth(listPublisherWebhooks))
	smux.Handle("POST /api/v1/publishers/{id}/webhooks", auth(accountMutationLimit(createPublisherWebhook)))
	smux.Handle("PATCH /api/v1/publishers/{id}/webhooks/{webhook_id}", auth(accountMutationLimit(patchPublisherWebhook)))
	smux.Handle("DELETE /api/v1/publishers/{id}/webhooks/{webhook_id}", auth(accountMutationLimit(deletePublisherWebhook)))
	smux.Handle("POST /api/v1/publishers/{id}/webhooks/{webhook_id}/test", auth(accountMutationLimit(testPublisherWebhook)))
	smux.Handle("POST /api/v1/publishers/{id}/reconnect-invite", auth(createPublisherReconnectInvite))
	smux.Handle("DELETE /api/v1/publishers/{id}", auth(deletePublisher))

	// Invite management (protected)
	smux.Handle("GET /api/v1/invites", auth(listInvites))
	smux.Handle("POST /api/v1/invites", auth(createInvite))
	smux.Handle("DELETE /api/v1/invites/{token}", auth(revokeInvite))

	// Session endpoints (protected)
	smux.Handle("GET /api/v1/sessions", auth(getSessions))
	smux.Handle("DELETE /api/v1/sessions/{id}", auth(deleteSession))
	smux.Handle("POST /api/v1/sessions/revoke-others", auth(revokeOtherSessions))
}
