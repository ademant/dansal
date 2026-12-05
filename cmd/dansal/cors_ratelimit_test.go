package main

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

// #1969: the preflight must allow If-Match (for conditional PUT/PATCH) and
// must not advertise the internal X-User-* headers; the actual response must
// expose the headers cross-origin JS needs.
func TestCORS_PreflightAndExposeHeaders(t *testing.T) {
	old := config
	config = &Config{Server: ServerConfig{AllowedOrigins: []string{"https://app.example"}}}
	defer func() { config = old }()

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	h := CORSMiddleware(next)

	// Preflight.
	pre := httptest.NewRequest(http.MethodOptions, "/api/v1/events/1", nil)
	pre.Header.Set("Origin", "https://app.example")
	pre.Header.Set("Access-Control-Request-Method", "PATCH")
	pw := httptest.NewRecorder()
	h.ServeHTTP(pw, pre)
	allow := pw.Header().Get("Access-Control-Allow-Headers")
	if !containsFold(allow, "If-Match") {
		t.Fatalf("preflight Allow-Headers must include If-Match, got %q", allow)
	}
	if containsFold(allow, "X-User-ID") || containsFold(allow, "X-User-Role") {
		t.Fatalf("preflight must not advertise internal X-User-* headers, got %q", allow)
	}

	// Actual request.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
	req.Header.Set("Origin", "https://app.example")
	rw := httptest.NewRecorder()
	h.ServeHTTP(rw, req)
	expose := rw.Header().Get("Access-Control-Expose-Headers")
	for _, want := range []string{"X-Total-Count", "ETag", "Retry-After"} {
		if !containsFold(expose, want) {
			t.Fatalf("Expose-Headers must include %s, got %q", want, expose)
		}
	}
}

func containsFold(hay, needle string) bool {
	return len(hay) > 0 && http.CanonicalHeaderKey(needle) != "" &&
		indexFold(hay, needle) >= 0
}

func indexFold(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if equalFold(s[i:i+len(sub)], sub) {
			return i
		}
	}
	return -1
}

func equalFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

// #1969: a 429 from the per-IP limiter carries a positive Retry-After.
func TestRateLimiter_RetryAfterHeader(t *testing.T) {
	rl := NewRateLimiter(1, time.Minute)
	ip := "198.51.100.7"
	if !rl.Allow(ip) {
		t.Fatal("first request should pass")
	}
	if rl.Allow(ip) {
		t.Fatal("second request should be limited")
	}
	ra := rl.RetryAfter(ip)
	if ra < 1 || ra > 60 {
		t.Fatalf("RetryAfter should be within (0,60], got %d", ra)
	}

	// And the shared writer sets the header.
	w := httptest.NewRecorder()
	writeRateLimited(w, ra, "Rate limit exceeded")
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d", w.Code)
	}
	got, err := strconv.Atoi(w.Header().Get("Retry-After"))
	if err != nil || got < 1 {
		t.Fatalf("Retry-After header = %q (err %v)", w.Header().Get("Retry-After"), err)
	}
}
