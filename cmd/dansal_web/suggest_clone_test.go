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

// #2381: the manage link's pages when it no longer opens the wizard, the
// clone wizard, and the date-change question.
func TestSuggestManageLinkPages(t *testing.T) {
	setupSiteCfg(t)
	tokenThrottle = newSubmissionThrottle(1000, time.Minute)
	var gotCloneOf string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch p := r.URL.Path; {
		case strings.HasSuffix(p, "/manage/old"):
			w.WriteHeader(http.StatusGone)
			json.NewEncoder(w).Encode(map[string]any{"error": "token expired", "error_code": "token_expired", "email_optional": true,
				"clone": map[string]any{"title": "Einfach tanzen", "url": "https://example.org/t", "tags": []string{"bal-folk"},
					"location": map[string]any{"location": "Tanzhaus", "town": "Köln"}, "musicians": []string{"Duo X"}}})
		case strings.HasSuffix(p, "/manage/strict"):
			w.WriteHeader(http.StatusGone)
			w.Write([]byte(`{"error":"token expired","clone":{"title":"Strict Ball"},"email_optional":false}`))
		case strings.HasSuffix(p, "/manage/gone"):
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"error":"token not found or expired"}`))
		case strings.HasSuffix(p, "/manage/good"):
			w.Write([]byte(`{"id":7,"title":"Managed Ball","start_time":"2030-05-01T20:00:00Z"}`))
		case p == "/api/v1/events/suggest":
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			gotCloneOf, _ = body["clone_of"].(string)
			w.WriteHeader(http.StatusAccepted)
			w.Write([]byte(`{}`))
		default:
			w.Write([]byte("[]"))
		}
	}))
	defer api.Close()
	cfg := &Config{Domain: "example.test", TelegramBotToken: "x", FormTokenMaxAgeMins: 30, SMTPHost: "smtp.example.test"}
	client := &DansalClient{BaseURL: api.URL, HTTP: api.Client()}
	tm, tr := loadTemplates(), loadI18n("")
	en := tr.Strings("en")
	page := func(token, query string) (int, string) {
		r := httptest.NewRequest(http.MethodGet, "/events/suggest/manage/"+token+query, nil)
		r.SetPathValue("token", token)
		r.AddCookie(&http.Cookie{Name: "dsw_lang", Value: "en"})
		rec := httptest.NewRecorder()
		suggestManagePageHandler(cfg, tm, client, tr)(rec, r)
		return rec.Code, html.UnescapeString(rec.Body.String())
	}

	t.Run("expired: no form, clone and new buttons", func(t *testing.T) {
		code, body := page("old", "")
		if code != http.StatusGone || strings.Contains(body, `id="wiz-form"`) {
			t.Fatalf("status %d, form shown: %v", code, strings.Contains(body, `id="wiz-form"`))
		}
		if !strings.Contains(body, `href="/events/suggest/manage/old?clone=1"`) || !strings.Contains(body, en["suggest_link_new_btn"]) ||
			!strings.Contains(body, "Einfach tanzen") {
			t.Errorf("expired page lacks the clone/new buttons or the title")
		}
	})
	t.Run("unknown: invalid page, no form", func(t *testing.T) {
		code, body := page("gone", "")
		if code != http.StatusNotFound || strings.Contains(body, `id="wiz-form"`) || !strings.Contains(body, en["suggest_link_invalid_title"]) {
			t.Errorf("status %d, invalid page missing or form shown", code)
		}
	})
	t.Run("clone wizard: prefilled, no date, email optional", func(t *testing.T) {
		code, body := page("old", "?clone=1")
		if code != http.StatusOK || !strings.Contains(body, `name="clone_of" value="old"`) {
			t.Fatalf("status %d, no clone_of field", code)
		}
		if !strings.Contains(body, `"title":"Einfach tanzen"`) || !strings.Contains(body, `"location":"Tanzhaus"`) {
			t.Error("prefill lacks title or venue")
		}
		if strings.Contains(body, `"start_time":"20`) || strings.Contains(body, `"email":"`) {
			t.Error("prefill carries a date or an email")
		}
		if strings.Contains(body, `name="email" required`) || !strings.Contains(body, en["suggest_clone_email_hint"]) {
			t.Error("email still required in an email-optional clone")
		}
		if strings.Contains(body, `id="suggest-draft-banner"`) {
			t.Error("draft banner on the clone wizard")
		}
		if _, strict := page("strict", "?clone=1"); !strings.Contains(strict, `name="email" required`) {
			t.Error("email not required when the API says so")
		}
	})
	t.Run("submit passes clone_of", func(t *testing.T) {
		publicThrottle = newSubmissionThrottleForget(100, time.Minute, time.Hour)
		globalEmailSendRate = newEmailSendThrottle(time.Minute, 1000, 2000)
		const ip = "198.51.100.77"
		tok := issueFormToken(ip)
		oneTimeTokens.Store(tok, oneTimeToken{createdAt: time.Now().Add(-5 * time.Second), ip: ip})
		form := url.Values{"_form_token": {tok}, "dansal_title": {"Einfach tanzen"}, "start_time": {"2030-01-17T19:00"},
			"location": {"Tanzhaus"}, "clone_of": {"old"}}
		r := httptest.NewRequest(http.MethodPost, "/events/suggest/submit", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("User-Agent", "clone-test/1")
		r.RemoteAddr = ip + ":1"
		rec := httptest.NewRecorder()
		suggestSubmitHandler(cfg, tm, client, tr)(rec, r)
		if rec.Code != http.StatusSeeOther || gotCloneOf != "old" {
			t.Errorf("status %d, API got clone_of %q", rec.Code, gotCloneOf)
		}
	})
	t.Run("scripts parse in every variant", func(t *testing.T) {
		_, clone := page("old", "?clone=1")
		_, manage := page("good", "")
		checkInlineJS(t, clone)
		checkInlineJS(t, manage)
		for _, next := range []string{"1", "blank"} {
			r := httptest.NewRequest(http.MethodGet, "/events/suggest?next="+next, nil)
			rec := httptest.NewRecorder()
			suggestPageHandler(cfg, tm, client, tr)(rec, r)
			if rec.Code != http.StatusOK {
				t.Fatalf("next=%s: %d", next, rec.Code)
			}
			checkInlineJS(t, rec.Body.String())
		}
	})
	t.Run("valid link: date-change question present", func(t *testing.T) {
		code, body := page("good", "")
		if code != http.StatusOK || !strings.Contains(body, `id="sg-date-dialog"`) || !strings.Contains(body, en["suggest_date_change_new"]) {
			t.Errorf("status %d, date dialog missing", code)
		}
		if _, plain := page("old", "?clone=1"); strings.Contains(plain, `id="sg-date-dialog"`) {
			t.Error("date dialog outside the manage link")
		}
	})
}

// #2381: the "same event" button follows the venue's room, the blank one
// the venue places.
func TestSuggestDoneSameAndBlank(t *testing.T) {
	setupSiteCfg(t)
	h := suggestDoneHandler(&Config{Domain: "example.test"}, loadTemplates(), loadI18n(""))
	for _, c := range []struct {
		query               string
		sameOff, blankOff   bool
		sameHref, blankHref string
	}{
		{"", false, false, `href="/events/suggest?next=1"`, `href="/events/suggest?next=blank"`},
		{"?left=0&cap=5&vleft=3", false, true, `href="/events/suggest?next=1&left=0&cap=5"`, ""},
		{"?left=2&cap=5&vleft=0", true, false, "", `href="/events/suggest?next=blank&left=2&cap=5"`},
		{"?left=0&cap=5", true, true, "", ""},
	} {
		r := httptest.NewRequest(http.MethodGet, "/events/suggest/done"+c.query, nil)
		rec := httptest.NewRecorder()
		h(rec, r)
		body := rec.Body.String()
		if got := strings.Contains(body, `id="suggest-done-same"`); got == c.sameOff {
			t.Errorf("%s: same button active = %v", c.query, got)
		}
		if got := strings.Contains(body, `id="suggest-done-blank"`); got == c.blankOff {
			t.Errorf("%s: blank button active = %v", c.query, got)
		}
		for _, href := range []string{c.sameHref, c.blankHref} {
			if href != "" && !strings.Contains(body, href) {
				t.Errorf("%s: missing %s", c.query, href)
			}
		}
	}
}
