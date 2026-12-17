package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// #2201: the "Ask for help" address is webmaster_email, else
// nodeinfo_maintainer_email, else none (no link).
func TestHelpEmailFallback(t *testing.T) {
	cases := []struct {
		name             string
		webmaster, maint string
		want             string
	}{
		{"webmaster wins", "help@example.test", "ops@example.test", "help@example.test"},
		{"maintainer fallback", "", "ops@example.test", "ops@example.test"},
		{"blank webmaster falls back", "   ", "ops@example.test", "ops@example.test"},
		{"none", "", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := &Config{WebmasterEmail: c.webmaster, NodeInfoMaintainerEmail: c.maint}
			if got := cfg.helpEmail(); got != c.want {
				t.Errorf("helpEmail() = %q, want %q", got, c.want)
			}
		})
	}
}

// renderSuggestPage renders the wizard through its real GET handler.
func renderSuggestPage(t *testing.T, cfg *Config) string {
	t.Helper()
	setupSiteCfg(t)
	tokenThrottle = newSubmissionThrottle(100, time.Minute)
	globalEmailSendRate = newEmailSendThrottle(time.Minute, 1000, 2000)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte("[]"))
	}))
	t.Cleanup(api.Close)
	client := &DansalClient{BaseURL: api.URL, HTTP: api.Client()}
	h := suggestPageHandler(cfg, loadTemplates(), client, loadI18n(""))
	req := httptest.NewRequest(http.MethodGet, "/events/suggest", nil)
	req.AddCookie(&http.Cookie{Name: "dsw_lang", Value: "en"})
	req.RemoteAddr = "203.0.113.51:12345"
	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	return rec.Body.String()
}

func TestSuggestHelpLinkRendered(t *testing.T) {
	base := func() *Config {
		return &Config{Domain: "example.test", TelegramBotToken: "x", FormTokenMaxAgeMins: 30}
	}
	t.Run("webmaster address", func(t *testing.T) {
		cfg := base()
		cfg.WebmasterEmail = "help@example.test"
		cfg.NodeInfoMaintainerEmail = "ops@example.test"
		body := renderSuggestPage(t, cfg)
		if !strings.Contains(body, `id="sg-help-mail" href="mailto:help@example.test?subject=`) {
			t.Errorf("help link missing or not a mailto: to the webmaster")
		}
		if !strings.Contains(body, `data-to="help@example.test"`) {
			t.Errorf("help link lacks data-to")
		}
		if !strings.Contains(body, "Problems with the form? Ask for help") {
			t.Errorf("help link text missing")
		}
		if !strings.Contains(body, "window.sgJSErrors = []") {
			t.Errorf("JS error capture missing")
		}
		checkInlineJS(t, body)
	})
	t.Run("maintainer fallback", func(t *testing.T) {
		cfg := base()
		cfg.NodeInfoMaintainerEmail = "ops@example.test"
		if body := renderSuggestPage(t, cfg); !strings.Contains(body, `href="mailto:ops@example.test?subject=`) {
			t.Errorf("help link does not fall back to the NodeInfo maintainer")
		}
	})
	t.Run("no address: no link", func(t *testing.T) {
		body := renderSuggestPage(t, base())
		if strings.Contains(body, `id="sg-help-mail"`) || strings.Contains(body, "window.sgJSErrors = []") {
			t.Errorf("help link or error capture rendered without an address")
		}
		checkInlineJS(t, body)
	})
}

// #2203: the website is warn-only. Whatever the url-dates check said
// (unreachable, no event data, an error), the submit handler passes the URL
// to the API exactly as typed and the suggestion goes through.
func TestSuggestSubmitKeepsUncheckableURL(t *testing.T) {
	setupSiteCfg(t)
	var gotURL string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/events/suggest":
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			gotURL, _ = body["url"].(string)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			json.NewEncoder(w).Encode(map[string]string{"token": "tok"})
		default:
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte("[]"))
		}
	}))
	defer api.Close()
	publicThrottle = newSubmissionThrottleForget(100, time.Minute, time.Hour)
	globalEmailSendRate = newEmailSendThrottle(time.Minute, 1000, 2000)
	cfg := &Config{Domain: "example.test", TelegramBotToken: "x", FormTokenMaxAgeMins: 30}
	client := &DansalClient{BaseURL: api.URL, HTTP: api.Client()}
	h := suggestSubmitHandler(cfg, loadTemplates(), client, loadI18n(""))

	const ip = "198.51.100.45"
	for i, u := range []string{
		"https://unreachable.invalid/events",         // no such host
		"https://example.org/band-without-dates",     // reachable, no event data
		"https://example.org:8443/x?a=1&b=%20c#frag", // odd but valid
		"http://192.0.2.1/plain-http",                // plain http, private-ish
	} {
		gotURL = ""
		tok := issueFormToken(ip)
		oneTimeTokens.Store(tok, oneTimeToken{createdAt: time.Now().Add(-5 * time.Second), ip: ip})
		form := url.Values{
			"_form_token":  {tok},
			"dansal_title": {"URL Ball " + string(rune('A'+i))},
			"start_time":   {"2030-07-0" + string(rune('1'+i)) + "T20:00"},
			"location":     {"Test Hall"},
			"url":          {u},
		}
		req := httptest.NewRequest(http.MethodPost, "/events/suggest/submit", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("User-Agent", "url-test/1")
		req.AddCookie(&http.Cookie{Name: "dsw_lang", Value: "en"})
		req.RemoteAddr = ip + ":4242"
		rec := httptest.NewRecorder()
		h(rec, req)
		if rec.Code != http.StatusSeeOther {
			t.Errorf("%s: status = %d, want 303 (accepted); body=%s", u, rec.Code, rec.Body.String())
			continue
		}
		if gotURL != u {
			t.Errorf("API got url %q, want %q unchanged", gotURL, u)
		}
	}
}
