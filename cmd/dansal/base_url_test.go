package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// #1972: token links must not take their host from a client-controlled
// X-Base-URL header unless the caller is an authenticated internal caller
// (dansal-web on loopback with the shared secret).
func TestBuildBaseURL_XBaseURLTrustedOnlyFromInternalCaller(t *testing.T) {
	old := config
	defer func() { config = old }()

	t.Run("configured base_url always wins", func(t *testing.T) {
		config = &Config{Server: ServerConfig{BaseURL: "https://real.example"}}
		r := httptest.NewRequest(http.MethodPost, "/api/v1/login/magic", nil)
		r.Header.Set("X-Base-URL", "https://evil.example")
		r.Host = "evil.example"
		if got := buildBaseURL(r); got != "https://real.example" {
			t.Fatalf("base_url must win, got %q", got)
		}
	})

	// #2283: dansal-web sends the visitor's allowlisted domain (main or a
	// ui_variants domain); it wins over base_url for links in mails.
	t.Run("internal caller's X-Base-URL wins over base_url", func(t *testing.T) {
		config = &Config{Server: ServerConfig{BaseURL: "https://real.example", InternalSharedSecret: "s3cr3t"}}
		r := httptest.NewRequest(http.MethodPost, "/api/v1/register", nil)
		r.Header.Set("X-Base-URL", "https://alt.example")
		r.RemoteAddr = "127.0.0.1:5555"
		r.Header.Set("X-Dansal-Internal", "s3cr3t")
		if got := buildBaseURL(r); got != "https://alt.example" {
			t.Fatalf("internal X-Base-URL should win, got %q", got)
		}
		if got := emailBaseURL(r); got != "https://alt.example" {
			t.Fatalf("emailBaseURL should follow buildBaseURL, got %q", got)
		}
	})

	t.Run("external caller's X-Base-URL is ignored", func(t *testing.T) {
		config = &Config{Server: ServerConfig{InternalSharedSecret: "s3cr3t"}}
		r := httptest.NewRequest(http.MethodPost, "/api/v1/login/magic", nil)
		r.Header.Set("X-Base-URL", "https://evil.example")
		r.RemoteAddr = "203.0.113.9:4444" // not loopback
		r.Header.Set("X-Dansal-Internal", "s3cr3t")
		if got := buildBaseURL(r); got == "https://evil.example" {
			t.Fatalf("X-Base-URL from a non-internal caller must not be trusted, got %q", got)
		}
	})

	t.Run("internal caller's X-Base-URL is honored", func(t *testing.T) {
		config = &Config{Server: ServerConfig{InternalSharedSecret: "s3cr3t"}}
		r := httptest.NewRequest(http.MethodPost, "/api/v1/login/magic", nil)
		r.Header.Set("X-Base-URL", "https://web.example")
		r.RemoteAddr = "127.0.0.1:5555"
		r.Header.Set("X-Dansal-Internal", "s3cr3t")
		if got := buildBaseURL(r); got != "https://web.example" {
			t.Fatalf("internal caller's X-Base-URL should be used, got %q", got)
		}
	})
}
