package main

import (
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// apiCall is one request the fake API received.
type apiCall struct {
	Method, Path, Token string
}

// TestConfirmLinkGETIsSafePOSTConsumes (#1968): for every emailed one-time
// link, a GET (what a mail scanner does) renders the confirmation page and
// never reaches the API, so the token stays usable; only the page's POST, with
// a valid form token, calls the API's consuming POST endpoint with the token
// in the body.
func TestConfirmLinkGETIsSafePOSTConsumes(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	siteCfg = newSiteSettingsCache(db)

	var mu sync.Mutex
	var calls []apiCall
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var b struct {
			Token string `json:"token"`
		}
		json.Unmarshal(body, &b)
		mu.Lock()
		calls = append(calls, apiCall{r.Method, r.URL.Path, b.Token})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/login/magic/consume":
			json.NewEncoder(w).Encode(map[string]any{"token": "sess", "expires_at": time.Now().Add(time.Hour).Format(time.RFC3339), "user": map[string]any{"id": 7}})
		case "/api/v1/register/verify/email":
			json.NewEncoder(w).Encode(map[string]string{"pending_id": "3"})
		case "/api/v1/board-sessions/renew":
			json.NewEncoder(w).Encode(map[string]string{"token": "bs", "expires_at": time.Now().Add(time.Hour).Format(time.RFC3339)})
		default:
			json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
		}
	}))
	defer api.Close()

	cfg := &Config{Domain: "example.test", FormTokenMaxAgeMins: 60}
	tmpls := loadTemplates()
	i18n := loadI18n("")
	client := &DansalClient{BaseURL: api.URL, HTTP: api.Client()}

	mux := http.NewServeMux()
	handleConfirmLink(mux, "/login/magic/{token}", cfg, tmpls, i18n, confirmMagicLoginPage, magicLoginHandler(cfg, tmpls, client, i18n))
	handleConfirmLink(mux, "/verify/{token}", cfg, tmpls, i18n, confirmVerifyPage, verifyEmailHandler(cfg, tmpls, client, i18n))
	handleConfirmLink(mux, "/register/verify/email/{token}", cfg, tmpls, i18n, confirmRegisterPage, registerVerifyHandler(cfg, tmpls, client, i18n))
	handleConfirmLink(mux, "/events/suggest/verify/{token}", cfg, tmpls, i18n, confirmSuggestPage, suggestVerifyHandler(cfg, tmpls, client, i18n))
	handleConfirmLink(mux, "/contact-requests/verify/{token}", cfg, tmpls, i18n, confirmContactRequestPage, contactRequestVerifyHandler(cfg, tmpls, client, i18n))
	handleConfirmLink(mux, "/bookings/verify/{token}", cfg, tmpls, i18n, confirmBookingPage, bookingVerifyHandler(cfg, tmpls, client, i18n))
	handleConfirmLink(mux, "/board/renew-session/{token}", cfg, tmpls, i18n, confirmBoardRenewPage, boardRenewUseHandler(client))

	cases := []struct {
		link, apiPath, button string
	}{
		{"/login/magic/", "/api/v1/login/magic/consume", "Log in now"},
		{"/verify/", "/api/v1/verify", "Confirm"},
		{"/register/verify/email/", "/api/v1/register/verify/email", "Confirm"},
		{"/events/suggest/verify/", "/api/v1/events/suggest/verify", "Confirm suggestion"},
		{"/contact-requests/verify/", "/api/v1/contact-requests/verify", "Send message"},
		{"/bookings/verify/", "/api/v1/bookings/verify", "Confirm booking"},
		{"/board/renew-session/", "/api/v1/board-sessions/renew", "Renew"},
	}
	for _, tc := range cases {
		t.Run(tc.link, func(t *testing.T) {
			mu.Lock()
			calls = nil
			mu.Unlock()
			link := tc.link + "tok-abc?lang=en"

			// 1. GET: confirmation page only, no API call.
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, link, nil))
			page := rec.Body.String()
			if rec.Code != http.StatusOK || !strings.Contains(page, `<form method="post">`) || !strings.Contains(page, tc.button) {
				t.Fatalf("GET: status=%d, want the confirm page with %q; body=%s", rec.Code, tc.button, page)
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("GET Cache-Control = %q, want no-store", got)
			}
			mu.Lock()
			n := len(calls)
			mu.Unlock()
			if n != 0 {
				t.Fatalf("GET reached the API (%v) — a mail scanner would consume the token", calls)
			}

			// 2. POST without a valid form token: page again, still no API call.
			rec = httptest.NewRecorder()
			mux.ServeHTTP(rec, postForm(link, "_form_token=bogus"))
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "click the button once more") {
				t.Fatalf("bad-token POST: status=%d body=%s", rec.Code, rec.Body.String())
			}
			mu.Lock()
			n = len(calls)
			mu.Unlock()
			if n != 0 {
				t.Fatalf("bad-token POST reached the API: %v", calls)
			}

			// 3. POST with a valid form token: exactly one consuming API POST,
			// token in the body.
			rec = httptest.NewRecorder()
			mux.ServeHTTP(rec, postForm(link, "_form_token="+agedFormToken()))
			mu.Lock()
			got := append([]apiCall(nil), calls...)
			mu.Unlock()
			want := apiCall{http.MethodPost, tc.apiPath, "tok-abc"}
			if len(got) != 1 || got[0] != want {
				t.Fatalf("POST: API calls = %v, want [%v] (status=%d body=%s)", got, want, rec.Code, rec.Body.String())
			}
		})
	}
}

// postForm builds a form POST to target from httptest's default client IP.
func postForm(target, body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return r
}

// agedFormToken issues a one-time form token old enough to pass
// guardFormSubmit's minimum-age check without sleeping.
func agedFormToken() string {
	id := issueFormToken("192.0.2.1")
	oneTimeTokens.Store(id, oneTimeToken{createdAt: time.Now().Add(-time.Minute), ip: "192.0.2.1"})
	return url.QueryEscape(id)
}
