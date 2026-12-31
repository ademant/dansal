package main

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func insertProvider(t *testing.T, kind, issuer, clientID string, orgID any) int {
	t.Helper()
	var id int
	if err := db.QueryRow("INSERT INTO oidc_providers (kind, issuer_url, client_id, client_secret, display_name, org_id) VALUES (?, ?, ?, 's', 'P', ?) RETURNING id",
		kind, issuer, clientID, orgID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// oidcRoundTrip starts a flow with provider and returns the callback request
// the browser would come back with.
func oidcRoundTrip(t *testing.T, provider int, invite string) oidcCallbackRequest {
	t.Helper()
	code, out := postJSON(t, oidcStart, "/api/v1/oidc/start", oidcStartRequest{ProviderID: provider, RedirectURI: "https://dansal.example/cb", InviteToken: invite})
	if code != http.StatusOK {
		t.Fatalf("start: %d %v", code, out)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Get(out["authorize_url"].(string))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc, _ := url.Parse(resp.Header.Get("Location"))
	return oidcCallbackRequest{FlowID: out["flow_id"].(string), ProviderID: provider, Code: loc.Query().Get("code"), State: loc.Query().Get("state")}
}

func oidcFinish(t *testing.T, req oidcCallbackRequest) (int, map[string]any) {
	t.Helper()
	return postJSON(t, oidcCallback, "/api/v1/oidc/callback", req)
}

// TestOIDCCallbackChecks: the flow, the state, the provider of the callback
// and every property of the ID token must fit (#2384).
func TestOIDCCallbackChecks(t *testing.T) {
	setupLoginTest(t)
	withPlainSafeClient(t)
	idp := newFakeOIDCProvider(t, "client")
	defer idp.Close()
	provider := insertProvider(t, "oidc", idp.issuer, "client", nil)
	second := insertProvider(t, "oidc", idp.issuer, "client", nil)
	uid := insertLoginUser(t, "ann@example.org", "Ann", RoleUser, "")
	db.Exec("INSERT INTO user_identities (user_id, issuer_url, subject, provider_id) VALUES (?, ?, 'test-subject-42', ?)", uid, idp.issuer, provider)
	wrongKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	claim := func(k string, v any) func() {
		return func() { idp.changeClaims = func(c jwt.MapClaims) { c[k] = v } }
	}
	for _, tc := range []struct {
		name   string
		idp    func()
		change func(*oidcCallbackRequest)
		ok     bool
	}{
		{"correct", nil, nil, true},
		{"state of another flow", nil, func(r *oidcCallbackRequest) { r.State = oidcRoundTrip(t, provider, "").State }, false},
		{"made-up flow", nil, func(r *oidcCallbackRequest) { r.FlowID = "made-up" }, false},
		{"callback of another provider", nil, func(r *oidcCallbackRequest) { r.ProviderID = second }, false},
		{"callback without provider", nil, func(r *oidcCallbackRequest) { r.ProviderID = 0 }, false},
		{"flow expired", nil, func(r *oidcCallbackRequest) {
			db.Exec("UPDATE oidc_flows SET expires_at=? WHERE id=?", time.Now().Unix()-1, r.FlowID)
		}, false},
		{"token for another client", claim("aud", "other"), nil, false},
		{"token of another issuer", claim("iss", "https://other.example"), nil, false},
		{"token with another nonce", claim("nonce", "other"), nil, false},
		{"token expired", claim("exp", time.Now().Add(-time.Hour).Unix()), nil, false},
		{"token without subject", claim("sub", ""), nil, false},
		{"token signed by another key", func() { idp.signWith = wrongKey }, nil, false},
		{"no ID token", func() { idp.noIDToken = true }, nil, false},
	} {
		idp.changeClaims, idp.signWith, idp.noIDToken = nil, nil, false
		if tc.idp != nil {
			tc.idp()
		}
		req := oidcRoundTrip(t, provider, "")
		if tc.change != nil {
			tc.change(&req)
		}
		code, out := oidcFinish(t, req)
		if (code == http.StatusOK) != tc.ok || (out["token"] != nil) != tc.ok {
			t.Errorf("%s: %d %v", tc.name, code, out)
		}
		if code, _ := oidcFinish(t, req); code == http.StatusOK {
			t.Errorf("%s: the flow worked a second time", tc.name)
		}
	}
	idp.changeClaims, idp.signWith, idp.noIDToken = nil, nil, false

	req := oidcRoundTrip(t, provider, "")
	if n := inParallel(8, func(int) bool { code, _ := oidcFinish(t, req); return code == http.StatusOK }); n != 1 {
		t.Errorf("one flow signed in %d times", n)
	}

	// An invite that runs out during the round trip makes no account.
	inv, err := createInviteRecord(uid, RoleUser, "link", nil)
	if err != nil {
		t.Fatal(err)
	}
	db.Exec("DELETE FROM user_identities")
	req = oidcRoundTrip(t, provider, inv.Token)
	db.Exec("UPDATE invite_links SET expires_at=?", time.Now().Unix()-1)
	if code, out := oidcFinish(t, req); code != http.StatusGone {
		t.Errorf("expired invite: %d %v, want 410", code, out)
	}
}

// An identity signs in through the provider it was linked with, or through an
// instance-wide one that stands for it — for both kinds of provider.
func TestIdentityBoundToProvider(t *testing.T) {
	setupLoginTest(t)
	withPlainSafeClient(t)
	idp := newFakeOIDCProvider(t, "client")
	defer idp.Close()
	masto := newFakeMastodonInstance(t, "client")
	defer masto.srv.Close()
	res, err := db.Exec("INSERT INTO organizations (name) VALUES ('Org')")
	if err != nil {
		t.Fatal(err)
	}
	org, _ := res.LastInsertId()
	uid := insertLoginUser(t, "ann@example.org", "Ann", RoleUser, "")

	for _, kind := range []struct{ kind, issuer, subject string }{
		{"oidc", idp.issuer, "test-subject-42"},
		{"mastodon", masto.baseURL, masto.acctID},
	} {
		instance := insertProvider(t, kind.kind, kind.issuer, "client", nil)
		instance2 := insertProvider(t, kind.kind, kind.issuer, "client", nil)
		ofOrg := insertProvider(t, kind.kind, kind.issuer, "client", org)
		ofOrg2 := insertProvider(t, kind.kind, kind.issuer, "client", org)
		const gone = 9999
		for _, tc := range []struct {
			name  string
			bound any
			via   int
			ok    bool
		}{
			{"same instance-wide provider", instance, instance, true},
			{"another instance-wide provider", instance, instance2, true},
			{"same org provider", ofOrg, ofOrg, true},
			{"linked instance-wide, via org provider", instance, ofOrg, false},
			{"linked with an org provider, via another", ofOrg, ofOrg2, false},
			{"linked with an org provider, via instance-wide", ofOrg, instance, false},
			{"unknown provider, via instance-wide", nil, instance, true},
			{"unknown provider, via org provider", nil, ofOrg, false},
			{"deleted provider, via instance-wide", gone, instance, true},
			{"deleted provider, via org provider", gone, ofOrg, false},
		} {
			db.Exec("DELETE FROM user_identities")
			if _, err := db.Exec("INSERT INTO user_identities (user_id, issuer_url, subject, provider_id) VALUES (?, ?, ?, ?)", uid, kind.issuer, kind.subject, tc.bound); err != nil {
				t.Fatal(err)
			}
			code, out := oidcFinish(t, oidcRoundTrip(t, tc.via, ""))
			want := http.StatusNotFound
			if tc.ok {
				want = http.StatusOK
			}
			if code != want {
				t.Errorf("%s, %s: %d %v, want %d", kind.kind, tc.name, code, out, want)
			}
		}
	}
}

// The server-side requests of a provider go through safeClient, and a refused
// provider URL does not get the reason.
func TestOIDCProviderURLChecked(t *testing.T) {
	setupLoginTest(t)
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		http.Error(w, "internal detail", http.StatusTeapot)
	}))
	defer srv.Close()
	admin := insertLoginUser(t, "admin@example.org", "Admin", RoleAdmin, "")
	create := func(kind, clientID string) (int, string) {
		body, _ := json.Marshal(map[string]string{"kind": kind, "issuer_url": srv.URL, "client_id": clientID, "client_secret": clientID, "display_name": "P"})
		w := httptest.NewRecorder()
		createOIDCProvider(w, authedRequest(t, http.MethodPost, "/api/v1/oidc/providers", body, admin, RoleAdmin))
		return w.Code, w.Body.String()
	}
	check := func(label string) {
		for _, tc := range [][2]string{{"oidc", "c"}, {"mastodon", "c"}, {"mastodon", ""}} {
			code, body := create(tc[0], tc[1])
			if code != http.StatusBadRequest || strings.Contains(body, "detail") || strings.Contains(body, "418") || strings.Contains(body, "127.0.0.1") {
				t.Errorf("%s, %v: %d %s", label, tc, code, body)
			}
		}
	}
	check("private address")
	if called {
		t.Error("a private address was contacted")
	}
	withPlainSafeClient(t)
	check("bad answer")
	if !called {
		t.Error("the test server was never asked")
	}
}
