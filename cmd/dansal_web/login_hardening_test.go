package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// #2384: login calls name the visitor's address, so the API's per-IP limits
// count visitors and not dansal-web, and an SSO callback names the provider
// in its URL, so the API can compare it with the flow's.
func TestLoginCallsForwardVisitorAndProvider(t *testing.T) {
	var gotPath, gotIP string
	var gotBody map[string]any
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotIP, gotBody = r.URL.Path, r.Header.Get("X-Forwarded-For"), nil
		json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"flow_id": "f", "authorize_url": "https://idp.example/"})
	}))
	defer api.Close()
	cfg := &Config{Domain: "web.example"}
	client := &DansalClient{BaseURL: api.URL, HTTP: api.Client()}

	request := func(method, target, id, cookie string) *http.Request {
		r := httptest.NewRequest(method, target, nil)
		r.Host = "web.example"
		r.RemoteAddr = "192.0.2.7:1234"
		r.SetPathValue("id", id)
		if cookie != "" {
			r.AddCookie(&http.Cookie{Name: cookie, Value: "f"})
		}
		return r
	}
	for _, tc := range []struct {
		name     string
		h        http.HandlerFunc
		r        *http.Request
		path     string
		provider any
	}{
		{"passkey begin", webauthnProxy(cfg, client, "/api/v1/auth/webauthn/login/begin"), request("POST", "/auth/webauthn/login/begin", "", ""), "/api/v1/auth/webauthn/login/begin", nil},
		{"SSO start", oidcStartHandler(cfg, client), request("GET", "/oidc/7/start", "7", ""), "/api/v1/oidc/start", 7.0},
		{"SSO callback", oidcCallbackHandler(cfg, client), request("GET", "/oidc/7/callback?code=c&state=s", "7", oidcFlowCookie), "/api/v1/oidc/callback", 7.0},
	} {
		gotPath, gotIP = "", ""
		tc.h(httptest.NewRecorder(), tc.r)
		if gotPath != tc.path || gotIP != "192.0.2.7" || gotBody["provider_id"] != tc.provider {
			t.Errorf("%s: %s from %q with %v; want %s from 192.0.2.7 with provider %v", tc.name, gotPath, gotIP, gotBody, tc.path, tc.provider)
		}
	}

	ctx := withVisitorIP(t.Context(), request("POST", "/magic", "", ""))
	if err := client.OIDCLinkCallback(ctx, 9, "f", "c", "s"); err != nil || gotBody["provider_id"] != 9.0 || gotIP != "192.0.2.7" {
		t.Errorf("link callback: %v, %v from %q", err, gotBody, gotIP)
	}
	gotIP = ""
	if err := client.RequestMagicLogin(ctx, "a@example.org", "email", ""); err != nil || gotIP != "192.0.2.7" {
		t.Errorf("login link: %v from %q", err, gotIP)
	}
}
