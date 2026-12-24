package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// settingsAPI is a fake API for /settings: one user, two sessions, a passkey;
// it records the bodies sent to the write endpoints.
type settingsAPI struct {
	mu     sync.Mutex
	bodies map[string]string
}

func newSettingsAPI(t *testing.T) (*settingsAPI, *DansalClient) {
	t.Helper()
	f := &settingsAPI{bodies: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.bodies[r.Method+" "+r.URL.Path] = string(b)
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/users/7":
			io.WriteString(w, `{"id":7,"email":"fan@example.org","display_name":"Fan","role":"user","telegram":"fan","telegram_verified":false,"has_password":true}`)
		case "GET /api/v1/sessions":
			io.WriteString(w, `[{"id":1,"current":true,"last_seen_at":"2026-12-24T18:30:00Z","user_agent":"Mozilla/5.0 (X11; Linux) Firefox/140.0"},{"id":2,"last_seen_at":"2026-12-20T10:00:00Z"}]`)
		case "GET /api/v1/me/webauthn/credentials":
			io.WriteString(w, `[{"id":3,"name":"Phone"}]`)
		case "POST /api/v1/sessions/revoke-others":
			io.WriteString(w, `{"revoked":1}`)
		case "POST /api/v1/me/password":
			w.WriteHeader(http.StatusNoContent)
		case "PUT /api/v1/users/7":
			io.WriteString(w, `{}`)
		default:
			io.WriteString(w, "[]")
		}
	}))
	t.Cleanup(srv.Close)
	return f, &DansalClient{BaseURL: srv.URL, HTTP: srv.Client()}
}

func (f *settingsAPI) body(key string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bodies[key]
}

func settingsReq(method, path string, form url.Values) *http.Request {
	var r *http.Request
	if form != nil {
		r = httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	} else {
		r = httptest.NewRequest(method, path, nil)
	}
	r.AddCookie(&http.Cookie{Name: "dsw_lang", Value: "en"})
	return withSessionUser(r, &SessionUser{ID: 7, Role: "user"})
}

// #2338/#2340: four sections with a jump menu, verify buttons beside the
// field, translated role, no user id, labels, roles, no inline styles.
func TestSettingsPageSections(t *testing.T) {
	setupSiteCfg(t)
	_, client := newSettingsAPI(t)
	cfg := &Config{Domain: "example.test", SessionIdleTimeoutMins: 30}
	rec := httptest.NewRecorder()
	settingsPageHandler(cfg, loadTemplates(), client, loadI18n(""))(rec, settingsReq(http.MethodGet, "/settings", nil))
	body := rec.Body.String()
	for _, want := range []string{
		`id="sec-profile"`, `id="sec-contacts"`, `id="sec-security"`, `id="sec-data"`,
		`href="#sec-profile"`, `href="#sec-contacts"`, `href="#sec-security"`, `href="#sec-data"`,
		`data-form-name="settings" data-save-gate`, `data-form-name="settings-contacts" data-save-gate`,
		`form="verify-telegram-form"`, `id="verify-telegram-form" method="post" action="/settings/verify-telegram"`,
		"Signed in as fan@example.org · Role: Member",
		`formaction="/settings/password/remove"`, `action="/settings/sessions/revoke-others"`,
		`<label for="apikey-expires">`, `<label for="confirm_email">`, `<span class="sr-only">Actions</span>`,
		"Browser / IP", "Sign in on another device", `id="idle-warning" role="status" hidden`, "Stay signed in",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("settings page lacks %q", want)
		}
	}
	// Inline styles: only the settings content counts (the frame has its own).
	content := body[strings.Index(body, `<div class="settings-wrap">`):strings.Index(body, `<style nonce=`)]
	if strings.Contains(content, `style="`) {
		t.Error("settings content still has an inline style attribute")
	}
	for _, bad := range []string{"User ID", ">user<", "You will be logged out in"} {
		if strings.Contains(body, bad) {
			t.Errorf("settings page still has %q", bad)
		}
	}
	// The password field is required: an empty one no longer means "remove".
	if !strings.Contains(body, `id="new_password" type="password" name="new_password" required`) {
		t.Error("new password field not required")
	}
}

// The flash query goes before the section fragment.
func TestSettingsRedirectKeepsFragment(t *testing.T) {
	rec := httptest.NewRecorder()
	settingsRedirect(rec, httptest.NewRequest(http.MethodPost, "/settings", nil), secSecurity, FlashMsg{SettingsSaved: true})
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, "/settings?msg=") || !strings.HasSuffix(loc, "#sec-security") {
		t.Errorf("Location = %q", loc)
	}
	tok := strings.TrimSuffix(strings.TrimPrefix(loc, "/settings?msg="), "#sec-security")
	if m := flashTake(tok); m.SettingsSection != secSecurity || !m.SettingsSaved {
		t.Errorf("flash = %+v", m)
	}
}

// Profile and contacts post only their own fields and land in their section.
func TestSettingsUpdateSections(t *testing.T) {
	setupSiteCfg(t)
	api, client := newSettingsAPI(t)
	cfg := &Config{Domain: "example.test"}
	rec := httptest.NewRecorder()
	settingsUpdateHandler(cfg, loadTemplates(), client, loadI18n(""))(rec,
		settingsReq(http.MethodPost, "/settings", url.Values{"section": {"contacts"}, "telegram": {"newfan"}, "website": {""}}))
	if !strings.HasSuffix(rec.Header().Get("Location"), "#sec-contacts") {
		t.Errorf("Location = %q", rec.Header().Get("Location"))
	}
	var sent map[string]any
	json.Unmarshal([]byte(api.body("PUT /api/v1/users/7")), &sent)
	if sent["telegram"] != "newfan" || len(sent) != 2 {
		t.Errorf("sent fields = %v, want only telegram and website", sent)
	}
}

// #2339: "Remove password" sends remove:true; "sign out others" calls the
// API and reports the count in the security section.
func TestSettingsRemovePasswordAndRevokeOthers(t *testing.T) {
	setupSiteCfg(t)
	api, client := newSettingsAPI(t)
	cfg := &Config{Domain: "example.test"}
	tm, i18n := loadTemplates(), loadI18n("")

	rec := httptest.NewRecorder()
	settingsRemovePasswordHandler(cfg, tm, client, i18n)(rec, settingsReq(http.MethodPost, "/settings/password/remove", url.Values{"old_password": {"pw"}}))
	var pw map[string]any
	json.Unmarshal([]byte(api.body("POST /api/v1/me/password")), &pw)
	if pw["remove"] != true || pw["new_password"] != nil || pw["old_password"] != "pw" {
		t.Errorf("password body = %v", pw)
	}
	if !strings.HasSuffix(rec.Header().Get("Location"), "#sec-security") {
		t.Errorf("remove: Location = %q", rec.Header().Get("Location"))
	}

	rec = httptest.NewRecorder()
	settingsRevokeOtherSessionsHandler(cfg, tm, client, i18n)(rec, settingsReq(http.MethodPost, "/settings/sessions/revoke-others", nil))
	loc := rec.Header().Get("Location")
	tok := strings.TrimSuffix(strings.TrimPrefix(loc, "/settings?msg="), "#sec-security")
	if m := flashTake(tok); m.SettingsRevoked != 1 || m.SettingsInfoKey != "settings_sessions_revoked_others" {
		t.Errorf("revoke-others flash = %+v (Location %q)", m, loc)
	}
}
