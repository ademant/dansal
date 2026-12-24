package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// #2335: a login form posted after its token expired re-renders the page with
// "page expired", a fresh token and the input kept, and calls no API; the
// honeypot keeps its fake success. Telegram/Matrix buttons follow /info.
func TestLoginExpiredFormToken(t *testing.T) {
	var magicCalls, loginCalls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/login/magic":
			magicCalls.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case "/api/v1/login":
			loginCalls.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
		case "/api/v1/info":
			w.Write([]byte(`{"telegram_channel_available":false,"matrix_available":true}`))
		default:
			w.Write([]byte("[]"))
		}
	}))
	defer api.Close()
	setupSiteCfg(t)
	prevA, prevE := authThrottle, globalEmailSendRate
	authThrottle = newSubmissionThrottle(100, time.Minute)
	globalEmailSendRate = newEmailSendThrottle(time.Minute, 1000, 2000)
	t.Cleanup(func() { authThrottle, globalEmailSendRate = prevA, prevE })
	cfg := &Config{Domain: "example.test", FormTokenLoginMaxAgeMins: 10}
	client := &DansalClient{BaseURL: api.URL, HTTP: api.Client()}
	tmpls, i18n := loadTemplates(), loadI18n("")
	post := func(h http.HandlerFunc, path string, form url.Values) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.AddCookie(&http.Cookie{Name: "dsw_lang", Value: "en"})
		r.RemoteAddr = "203.0.113.9:1234"
		w := httptest.NewRecorder()
		h(w, r)
		return w
	}
	expired := i18n.Strings("en").T("login_error_expired")
	for name, c := range map[string]struct {
		h    http.HandlerFunc
		path string
		form url.Values
		keep string
	}{
		"login link": {magicRequestHandler(cfg, tmpls, client, i18n), "/magic", url.Values{"identifier": {"Folk Fan"}, "channel": {"telegram"}, "_form_token": {"stale"}}, "Folk Fan"},
		"password":   {loginHandler(cfg, tmpls, client, i18n), "/login", url.Values{"email": {"fan@example.org"}, "password": {"x"}, "_form_token": {"stale"}}, "fan@example.org"},
	} {
		w := post(c.h, c.path, c.form)
		body := w.Body.String()
		if w.Code != http.StatusOK || !strings.Contains(body, expired) || !strings.Contains(body, `value="`+c.keep+`"`) {
			t.Errorf("%s: code %d, expired note or kept input missing", name, w.Code)
		}
		if !strings.Contains(body, `name="_form_token" value="`) || strings.Contains(body, `name="_form_token" value=""`) {
			t.Errorf("%s: no fresh form token", name)
		}
		if !strings.Contains(body, `data-args='["matrix"]'`) || strings.Contains(body, `data-args='["telegram"]'`) {
			t.Errorf("%s: login-link buttons do not follow /info", name)
		}
	}
	if magicCalls.Load() != 0 || loginCalls.Load() != 0 {
		t.Errorf("API called for an expired form: magic %d login %d", magicCalls.Load(), loginCalls.Load())
	}
	w := post(magicRequestHandler(cfg, tmpls, client, i18n), "/magic", url.Values{"identifier": {"x"}, "channel": {"email"}, "phone2": {"bot"}})
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login?magic_sent=email" {
		t.Errorf("honeypot: %d %q, want the fake success redirect", w.Code, w.Header().Get("Location"))
	}
}
