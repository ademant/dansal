package main

import (
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// #2382: the API's two 429 refusals of a suggestion show their own message,
// anything else the generic rate-limit one.
func TestSuggestSubmitVenueCapMessages(t *testing.T) {
	setupSiteCfg(t)
	var code string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/events/suggest" {
			w.WriteHeader(http.StatusTooManyRequests)
			json.NewEncoder(w).Encode(map[string]string{"error": "no", "error_code": code})
			return
		}
		w.Write([]byte("[]"))
	}))
	defer api.Close()
	publicThrottle = newSubmissionThrottleForget(100, time.Minute, time.Hour)
	globalEmailSendRate = newEmailSendThrottle(time.Minute, 1000, 2000)
	cfg := &Config{Domain: "example.test", TelegramBotToken: "x", FormTokenMaxAgeMins: 30}
	i18n := loadI18n("")
	h := suggestSubmitHandler(cfg, loadTemplates(), &DansalClient{BaseURL: api.URL, HTTP: api.Client()}, i18n)
	en := i18n.Strings("en")

	for i, tc := range []struct{ code, key string }{
		{"suggest_too_many_venues", "suggest_error_too_many_venues"},
		{"suggest_venue_full", "suggest_error_venue_full"},
		{"", "suggest_error_rate_limit"},
	} {
		code = tc.code
		ip := "198.51.100." + string(rune('1'+i))
		tok := issueFormToken(ip)
		oneTimeTokens.Store(tok, oneTimeToken{createdAt: time.Now().Add(-5 * time.Second), ip: ip})
		form := url.Values{"_form_token": {tok}, "dansal_title": {"Bal"}, "start_time": {"2030-07-01T20:00"}, "location": {"Hall"}}
		req := httptest.NewRequest(http.MethodPost, "/events/suggest/submit", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("User-Agent", "cap-test/1")
		req.AddCookie(&http.Cookie{Name: "dsw_lang", Value: "en"})
		req.RemoteAddr = ip + ":4242"
		rec := httptest.NewRecorder()
		h(rec, req)
		want := en[tc.key]
		if want == "" {
			t.Fatalf("no English text for %s", tc.key)
		}
		if body := rec.Body.String(); !strings.Contains(html.UnescapeString(body), want) {
			t.Errorf("error_code %q: page lacks %q", tc.code, want)
		}
	}
}
