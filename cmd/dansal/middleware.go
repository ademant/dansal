package main

import (
	"compress/gzip"
	"crypto/subtle"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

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
		r.Body = http.MaxBytesReader(w, r.Body, conf().Server.MaxBodyBytes)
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
	secret := conf().Server.InternalSharedSecret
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
	if len(conf().Server.AllowedOrigins) == 0 {
		if u, err := url.Parse(conf().Server.BaseURL); err == nil && u.Host != "" {
			return u.Scheme + "://" + u.Host
		}
		return ""
	}
	origin := r.Header.Get("Origin")
	for _, o := range conf().Server.AllowedOrigins {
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
