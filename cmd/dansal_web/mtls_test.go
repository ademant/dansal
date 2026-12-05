package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// fakeCertLoginServer stands in for the dansal API: it returns a successful
// cert-login for any email, so any request that actually reaches CertLogin
// would establish an admin session. The tests assert the gate blocks that.
func fakeCertLoginServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var lr LoginResponse
		lr.Token = "sess-token"
		lr.ExpiresAt = ""
		lr.User.ID = 1
		lr.User.Email = "admin@example.com"
		lr.User.Role = "admin"
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(lr)
	}))
}

// runCertAuth drives certAuthMiddleware and reports whether a session was
// established (a downstream SessionUser, i.e. an auto-login happened).
func runCertAuth(t *testing.T, cfg *Config, headers map[string]string, path string) (loggedIn bool, setCookie bool) {
	t.Helper()
	srv := fakeCertLoginServer(t)
	defer srv.Close()
	client := &DansalClient{BaseURL: srv.URL, HTTP: srv.Client()}

	var sawUser *SessionUser
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawUser = getSessionUser(r)
	})
	h := certAuthMiddleware(cfg, client)(next)

	r := httptest.NewRequest(http.MethodGet, path, nil)
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return sawUser != nil, w.Result().Header.Get("Set-Cookie") != ""
}

func TestCertAuth_DisabledByDefault_IgnoresForgedHeaders(t *testing.T) {
	cfg := &Config{} // MTLSAdmin false, the default
	forged := map[string]string{
		"X-Client-Verified": "SUCCESS",
		"X-Client-DN":       "CN=admin@example.com",
		// Even a correct-looking internal secret must not matter while off,
		// but we have none configured here anyway.
	}
	loggedIn, setCookie := runCertAuth(t, cfg, forged, "/admin/users")
	if loggedIn || setCookie {
		t.Fatalf("mtls_admin off must ignore forged X-Client-* (loggedIn=%v setCookie=%v)", loggedIn, setCookie)
	}
}

func TestCertAuth_EnabledButNoInternalSecret_FailsClosed(t *testing.T) {
	cfg := &Config{} // enabled below, but no InternalSharedSecret
	cfg.MTLSAdmin = true
	forged := map[string]string{
		"X-Client-Verified": "SUCCESS",
		"X-Client-DN":       "CN=admin@example.com",
		"X-Dansal-Internal": "anything",
	}
	loggedIn, _ := runCertAuth(t, cfg, forged, "/admin/users")
	if loggedIn {
		t.Fatal("mtls_admin on with no internal_shared_secret must fail closed (no auto-login)")
	}
}

func TestCertAuth_EnabledWrongSecret_NoLogin(t *testing.T) {
	cfg := &Config{}
	cfg.MTLSAdmin = true
	cfg.InternalSharedSecret = "correct-horse"
	forged := map[string]string{
		"X-Client-Verified": "SUCCESS",
		"X-Client-DN":       "CN=admin@example.com",
		"X-Dansal-Internal": "wrong",
	}
	loggedIn, _ := runCertAuth(t, cfg, forged, "/admin/users")
	if loggedIn {
		t.Fatal("a forged X-Client-* without the correct X-Dansal-Internal must not log in")
	}
}

func TestCertAuth_EnabledNonAdminPath_Ignored(t *testing.T) {
	cfg := &Config{}
	cfg.MTLSAdmin = true
	cfg.InternalSharedSecret = "correct-horse"
	hdr := map[string]string{
		"X-Client-Verified": "SUCCESS",
		"X-Client-DN":       "CN=admin@example.com",
		"X-Dansal-Internal": "correct-horse",
	}
	loggedIn, _ := runCertAuth(t, cfg, hdr, "/") // not under /admin/
	if loggedIn {
		t.Fatal("cert auto-login must only apply under /admin/")
	}
}

func TestCertAuth_EnabledCorrectSecret_LogsIn(t *testing.T) {
	cfg := &Config{}
	cfg.MTLSAdmin = true
	cfg.InternalSharedSecret = "correct-horse"
	hdr := map[string]string{
		"X-Client-Verified": "SUCCESS",
		"X-Client-DN":       "CN=admin@example.com",
		"X-Dansal-Internal": "correct-horse",
	}
	loggedIn, setCookie := runCertAuth(t, cfg, hdr, "/admin/users")
	if !loggedIn || !setCookie {
		t.Fatalf("a properly nginx-gated mTLS request should auto-login (loggedIn=%v setCookie=%v)", loggedIn, setCookie)
	}
}
