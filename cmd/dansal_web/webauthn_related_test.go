package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

// #2333: /.well-known/webauthn on the main domain lists the origins that may
// use its passkeys (main + login-capable ui_variants); second domains 404.
func TestWebAuthnRelatedOriginsWellKnown(t *testing.T) {
	cfg := &Config{Domain: "balfolk.jetzt", UIVariants: map[string]string{
		"balfolk.today": "v2", "dev2.balfolk.jetzt": "v1", "balfolk.page": "page",
	}}
	if err := cfg.validateUIVariants(); err != nil {
		t.Fatal(err)
	}
	h := uiVariantMiddleware(cfg)(webauthnRelatedOriginsHandler(cfg))
	get := func(host string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/.well-known/webauthn", nil)
		r.Host = host
		h.ServeHTTP(rec, r)
		return rec
	}
	rec := get("balfolk.jetzt")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("main: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	var doc struct{ Origins []string }
	if err := json.NewDecoder(rec.Body).Decode(&doc); err != nil {
		t.Fatal(err)
	}
	want := []string{"https://balfolk.jetzt", "https://balfolk.today", "https://dev2.balfolk.jetzt"}
	if !slices.Equal(doc.Origins, want) {
		t.Errorf("origins = %v, want %v (page variant left out)", doc.Origins, want)
	}
	for _, host := range []string{"balfolk.today", "dev2.balfolk.jetzt"} {
		if c := get(host).Code; c != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", host, c)
		}
	}
	if n := len(relatedOriginLabels(doc.Origins)); n != 1 {
		t.Errorf("labels = %d, want 1 (balfolk)", n)
	}
	if n := len(relatedOriginLabels([]string{"https://a.example", "https://b.co.uk", "https://x.b.co.uk", "https://c.org"})); n != 3 {
		t.Errorf("labels = %d, want 3", n)
	}
}

// The passkey proxy forwards the visitor's allowlisted domain as X-Base-URL
// with the internal header, so the API can accept it as an origin.
func TestWebAuthnProxyForwardsDomain(t *testing.T) {
	var gotBase, gotInternal string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBase, gotInternal = r.Header.Get("X-Base-URL"), r.Header.Get("X-Dansal-Internal")
		io.WriteString(w, `{}`)
	}))
	defer api.Close()
	cfg := &Config{Domain: "balfolk.jetzt", UIVariants: map[string]string{"balfolk.today": "v2"}}
	if err := cfg.validateUIVariants(); err != nil {
		t.Fatal(err)
	}
	client := &DansalClient{BaseURL: api.URL, HTTP: api.Client(), InternalSecret: "s"}
	for host, want := range map[string]string{"balfolk.today": "https://balfolk.today", "evil.example": cfg.publicBaseURL()} {
		rec := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/auth/webauthn/login/begin", nil)
		r.Host = host
		webauthnProxy(cfg, client, "/api/v1/auth/webauthn/login/begin")(rec, r)
		if gotBase != want || gotInternal != "s" {
			t.Errorf("%s: X-Base-URL %q internal %q, want %q", host, gotBase, gotInternal, want)
		}
	}
}
