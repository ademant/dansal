package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// #1968: the emailed single-use tokens are consumed by a POST with the token
// in the body; the old consuming GET …/{token} forms are deprecated aliases.

func postTokenJSON(path, token string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"token":"`+token+`"}`))
	r.Header.Set("Content-Type", "application/json")
	return r
}

func TestMagicLoginPOSTConsumesOnce(t *testing.T) {
	phase18DB(t)
	db.Exec("INSERT INTO users (id, email, display_name, role) VALUES (7, 'm@example.test', 'M', 'user')")
	raw := "magic-raw-token-1968"
	if _, err := db.Exec("INSERT INTO magic_login_tokens (token, user_id, expires_at) VALUES (?, 7, ?)",
		sha256Hex(raw), time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	useMagicLogin(rec, postTokenJSON("/api/v1/login/magic/consume", raw))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"token"`) {
		t.Fatalf("first POST: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}

	rec = httptest.NewRecorder()
	useMagicLogin(rec, postTokenJSON("/api/v1/login/magic/consume", raw))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("second POST: status=%d, want 404 (token single-use)", rec.Code)
	}

	rec = httptest.NewRecorder()
	useMagicLogin(rec, postTokenJSON("/api/v1/login/magic/consume", ""))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty token: status=%d, want 400", rec.Code)
	}
}

func TestChannelVerifyPOSTConsumes(t *testing.T) {
	phase18DB(t)
	db.Exec("INSERT INTO users (id, email, display_name, role) VALUES (8, 'v@example.test', 'V', 'user')")
	if _, err := db.Exec("INSERT INTO verification_tokens (token, user_id, channel, expires_at) VALUES (?, 8, 'email', ?)",
		sha256Hex("vtok"), time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	consumeVerification(rec, postTokenJSON("/api/v1/verify", "vtok"))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var verified bool
	db.QueryRow("SELECT email_verified FROM users WHERE id=8").Scan(&verified)
	if !verified {
		t.Error("email not marked verified")
	}
	rec = httptest.NewRecorder()
	consumeVerification(rec, postTokenJSON("/api/v1/verify", "vtok"))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("second POST: status=%d, want 404", rec.Code)
	}
}

// The consuming GET routes still work for old callers but announce their POST
// successor.
func TestConsumingGETAliasesAreDeprecated(t *testing.T) {
	phase18DB(t)
	h := deprecatedAlias("/api/v1/verify", consumeVerification)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/verify/nope", nil)
	req.SetPathValue("token", "nope")
	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Header().Get("Deprecation") == "" || !strings.Contains(rec.Header().Get("Link"), "</api/v1/verify>") {
		t.Errorf("GET alias headers: Deprecation=%q Link=%q", rec.Header().Get("Deprecation"), rec.Header().Get("Link"))
	}

	// Every consuming GET in main.go is wrapped.
	src := readAllSources(t)
	for _, route := range []string{
		"GET /api/v1/login/magic/{token}",
		"GET /api/v1/verify/{token}",
		"GET /api/v1/register/verify/email/{token}",
		"GET /api/v1/events/suggest/verify/{token}",
		"GET /api/v1/contact-requests/verify/{token}",
		"GET /api/v1/bookings/verify/{token}",
		"GET /api/v1/board-sessions/renew/{token}",
	} {
		if !strings.Contains(src, `"`+route+`", deprecatedAlias(`) {
			t.Errorf("%s is not registered through deprecatedAlias", route)
		}
	}
}
