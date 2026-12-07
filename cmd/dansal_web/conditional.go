package main

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"time"

	"github.com/ademant/dansal/internal/httpcond"
)

// NEVER use a conditional GET (304) for an HTML page rendered through
// base.html: every response carries a fresh per-request CSP nonce (#1141)
// both in its inline <script nonce=...> tags and in its
// Content-Security-Policy header. A 304 keeps the browser's cached body (old
// nonce) but the browser adopts the 304's headers (new nonce), so every inline
// script and base.js is then blocked by CSP: no map, no events, an empty
// week grid. A returning visitor's browser hit exactly that after the weak-ETag
// fix made #1129's conditional GETs actually fire (#1367). Conditional GET is
// only safe for responses with no nonce-carrying body, like the sitemap.

// htmlCacheControlMiddleware marks every HTML response that sets no
// Cache-Control of its own as "private, no-cache" (#2000). Pages depend on
// Accept-Language, the dsw_lang cookie and the login, so a shared cache (a
// CDN or proxy put in front later) must never store them; browsers may keep
// a copy but must re-fetch it. Handlers that already decide (no-store on
// token pages, …) are left alone, and non-HTML responses are untouched.
func htmlCacheControlMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(&htmlCacheWriter{ResponseWriter: w}, r)
	})
}

type htmlCacheWriter struct {
	http.ResponseWriter
	done bool
}

// mark decides once, just before the headers go out. b is the first body
// chunk when Write comes first, for a handler that left Content-Type to
// net/http's sniffing.
func (h *htmlCacheWriter) mark(b []byte) {
	if h.done {
		return
	}
	h.done = true
	hd := h.Header()
	if hd.Get("Cache-Control") != "" {
		return
	}
	ct := hd.Get("Content-Type")
	if ct == "" && b != nil {
		ct = http.DetectContentType(b)
	}
	if strings.HasPrefix(ct, "text/html") {
		hd.Set("Cache-Control", "private, no-cache")
	}
}

func (h *htmlCacheWriter) WriteHeader(code int) {
	if code >= 200 { // 1xx (e.g. 103 Early Hints) are not the final headers
		h.mark(nil)
	}
	h.ResponseWriter.WriteHeader(code)
}

func (h *htmlCacheWriter) Write(b []byte) (int, error) {
	h.mark(b)
	return h.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the real writer (write
// deadlines in admin_helpers.go, flushing).
func (h *htmlCacheWriter) Unwrap() http.ResponseWriter { return h.ResponseWriter }

// writeWithETag writes body with a strong ETag derived from its content and
// answers a matching If-None-Match with 304 (#2000). Only for bodies without
// a CSP nonce (see above): static assets, sw.js, the manifest. The caller
// sets Content-Type and Cache-Control first; both are kept on the 304.
func writeWithETag(w http.ResponseWriter, r *http.Request, body []byte) {
	sum := sha256.Sum256(body)
	etag := `"` + hex.EncodeToString(sum[:12]) + `"`
	w.Header().Set("ETag", etag)
	if httpcond.ETagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Write(body)
}

// checkLastModified sets the Last-Modified response header from t and, when
// the request's If-Modified-Since indicates the resource hasn't changed
// since, writes a 304 and returns true. Callers must return immediately when
// this returns true.
func checkLastModified(w http.ResponseWriter, r *http.Request, t time.Time) bool {
	if t.IsZero() {
		return false
	}
	lastMod := t.UTC().Truncate(time.Second)
	w.Header().Set("Last-Modified", lastMod.Format(http.TimeFormat))
	if ims := r.Header.Get("If-Modified-Since"); ims != "" {
		if since, err := http.ParseTime(ims); err == nil && !lastMod.After(since) {
			w.WriteHeader(http.StatusNotModified)
			return true
		}
	}
	return false
}
