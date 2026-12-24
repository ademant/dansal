package main

import (
	"encoding/json"
	"errors"
	"github.com/ademant/dansal/internal/logging"
	"io"
	"net/http"
	"strings"
)

type PasskeyInfo struct {
	ID        int    `json:"id"`
	Name      string `json:"name"`
	CreatedAt string `json:"created_at"`
}

type SettingsData struct {
	User             UserInfo
	ErrorKey         string
	ErrorText        string // a password rule message, shown instead of ErrorKey (#1876)
	Saved            bool
	TOTPNudge        bool   // true after first-time password set — prompts TOTP setup
	VerifySent       string // channel name: "email", "telegram", "matrix"
	VerifiedChannel  string // channel name after token consumption
	TelegramDeepLink string
	APIKeys          []APIKey
	NewAPIKey        *APIKey
	Sessions         []SessionInfo
	Passkeys         []PasskeyInfo
	TOTPSetupURI     string         // non-empty during setup flow
	TOTPSetupSecret  string         // shown as manual-entry fallback during setup
	OIDCProviders    []OIDCProvider // instance-wide providers offered as "Link" buttons (#1096)
	OIDCIdentities   []UserIdentity // already-linked identities
	Linked           bool           // true right after a successful link
	LinkError        bool
	UnlinkError      bool
	// PasswordWithoutOld (#1888): the session was started by a recent
	// non-password login, so the password form omits the old password.
	PasswordWithoutOld bool
	// Section (#2338): the section ("profile", "contacts", "security",
	// "data") the message above belongs to; it is shown there, not at the top.
	Section string
	// InfoKey: a success message other than "saved" (e.g. password removed).
	InfoKey string
	// RevokedOthers (#2339): sessions "sign out all others" just ended.
	RevokedOthers int
}

// Settings sections (#2338), the anchors #sec-<name>.
const (
	secProfile  = "profile"
	secContacts = "contacts"
	secSecurity = "security"
	secData     = "data"
)

// settingsRedirect sends the browser back to a section of /settings with its
// message as a one-time flash (#2338).
func settingsRedirect(w http.ResponseWriter, r *http.Request, section string, msg FlashMsg) {
	msg.SettingsSection = section
	flashRedirect(w, r, "/settings#sec-"+section, flashToken(nil), msg)
}

// renderSettings renders /settings, loading whatever d does not carry yet
// (user, keys, sessions, passkeys, SSO), so every error re-render shows the
// whole page and not a half-empty one (#2338).
func renderSettings(w http.ResponseWriter, r *http.Request, cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n, d SettingsData) {
	token := getSessionToken(r)
	if d.User.ID == 0 {
		if su := getSessionUser(r); su != nil {
			d.User, _ = client.GetUser(r.Context(), su.ID, token)
		}
	}
	if d.APIKeys == nil {
		d.APIKeys, _ = client.ListAPIKeys(r.Context(), token)
	}
	if d.Sessions == nil {
		d.Sessions, _ = client.GetSessions(r.Context(), token)
		d.PasswordWithoutOld = passwordChangeWithoutOld(d.Sessions)
	}
	if d.Passkeys == nil {
		d.Passkeys, _ = client.ListPasskeys(r.Context(), token)
	}
	if d.OIDCProviders == nil {
		providers, _ := client.GetOIDCProviders(r.Context(), nil)
		d.OIDCProviders = cfg.filterOIDCProviders(r, providers)
	}
	if d.OIDCIdentities == nil {
		d.OIDCIdentities, _ = client.ListOIDCIdentities(r.Context(), token)
	}
	renderTemplate(w, tmpls.settings, tmplData(r, cfg, i18n, i18n.T(r, "settings_title"), d))
}

// settingsThrottleCheck redirects to /settings when the client's IP is
// auth-throttled. Returns true when the caller should abort. Shared by the
// verify, verify-telegram, and verify-matrix handlers.
func settingsThrottleCheck(w http.ResponseWriter, r *http.Request, ip, path string) bool {
	if authThrottle.isBlocked(ip) {
		logging.Warnf("%s ip=%s path=%s", authBlock, ip, path)
		http.Redirect(w, r, "/settings#sec-contacts", http.StatusSeeOther)
		return true
	}
	return false
}

func settingsPageHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		u, err := client.GetUser(r.Context(), su.ID, getSessionToken(r))
		if err != nil {
			http.Error(w, "could not load user", http.StatusBadGateway)
			return
		}
		flash := flashTake(r.URL.Query().Get("msg"))
		d := SettingsData{
			User:            u,
			Saved:           flash.SettingsSaved,
			ErrorKey:        flash.SettingsErrorKey,
			InfoKey:         flash.SettingsInfoKey,
			RevokedOthers:   flash.SettingsRevoked,
			Section:         flash.SettingsSection,
			TOTPNudge:       r.URL.Query().Get("totp_nudge") == "1",
			VerifySent:      r.URL.Query().Get("verify_sent"),
			VerifiedChannel: r.URL.Query().Get("verified"),
			Linked:          flash.SettingsLinked,
			LinkError:       flash.SettingsLinkError,
			UnlinkError:     flash.SettingsUnlinkError,
		}
		switch {
		case d.VerifySent != "" || d.VerifiedChannel != "":
			d.Section = secContacts
		case d.TOTPNudge || d.Linked || d.LinkError || d.UnlinkError:
			d.Section = secSecurity
		}
		renderSettings(w, r, cfg, tmpls, client, i18n, d)
	}
}

func settingsUpdateHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		// #2338: profile and contacts are two forms on one route; each
		// sends only its own fields (the API keeps the ones left out).
		section := secProfile
		if r.FormValue("section") == secContacts {
			section = secContacts
		}
		fields := map[string]string{}
		for _, k := range []string{"email", "display_name", "description", "telegram", "matrix", "mastodon", "website"} {
			if _, sent := r.PostForm[k]; sent {
				fields[k] = r.PostFormValue(k)
			}
		}
		if err := client.UpdateUser(r.Context(), su.ID, fields, getSessionToken(r)); err != nil {
			renderSettings(w, r, cfg, tmpls, client, i18n, SettingsData{ErrorKey: "settings_save_error", Section: section})
			return
		}
		settingsRedirect(w, r, section, FlashMsg{SettingsSaved: true})
	}
}

func settingsSendVerifyHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		ip := getClientIP(r)
		if settingsThrottleCheck(w, r, ip, "/settings/verify") {
			return
		}
		authThrottle.record(ip)
		token := getSessionToken(r)
		baseURL := cfg.requestBaseURL(r)

		if err := client.SendEmailVerification(r.Context(), su.ID, baseURL, token); err != nil {
			renderSettings(w, r, cfg, tmpls, client, i18n, SettingsData{ErrorKey: "settings_verify_error", Section: secContacts})
			return
		}
		http.Redirect(w, r, "/settings?verify_sent=email#sec-contacts", http.StatusSeeOther)
	}
}

func settingsTelegramVerifyHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		ip := getClientIP(r)
		if settingsThrottleCheck(w, r, ip, "/settings/verify-telegram") {
			return
		}
		authThrottle.record(ip)
		token := getSessionToken(r)
		baseURL := cfg.requestBaseURL(r)

		deepLink, err := client.GetTelegramVerifyLink(r.Context(), su.ID, baseURL, token)
		if err != nil {
			renderSettings(w, r, cfg, tmpls, client, i18n, SettingsData{ErrorKey: "settings_verify_error", Section: secContacts})
			return
		}
		renderSettings(w, r, cfg, tmpls, client, i18n, SettingsData{TelegramDeepLink: deepLink, Section: secContacts})
	}
}

func settingsMatrixVerifyHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		ip := getClientIP(r)
		if settingsThrottleCheck(w, r, ip, "/settings/verify-matrix") {
			return
		}
		authThrottle.record(ip)
		token := getSessionToken(r)
		baseURL := cfg.requestBaseURL(r)

		if err := client.SendMatrixVerification(r.Context(), su.ID, baseURL, token); err != nil {
			renderSettings(w, r, cfg, tmpls, client, i18n, SettingsData{ErrorKey: "settings_verify_error", Section: secContacts})
			return
		}
		http.Redirect(w, r, "/settings?verify_sent=matrix#sec-contacts", http.StatusSeeOther)
	}
}

func settingsCreateAPIKeyHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		token := getSessionToken(r)
		name := r.FormValue("name")
		expiresAt := r.FormValue("expires_at")
		newKey, err := client.CreateAPIKey(r.Context(), token, name, expiresAt)
		data := SettingsData{Section: secSecurity}
		if err != nil {
			data.ErrorKey = "settings_save_error"
		} else {
			data.NewAPIKey = newKey
		}
		renderSettings(w, r, cfg, tmpls, client, i18n, data)
	}
}

func settingsSessionRevokeHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr400(w, r, "id", "bad id")
		if !ok {
			return
		}
		token := getSessionToken(r)
		_ = client.RevokeSession(r.Context(), id, token)
		http.Redirect(w, r, "/settings#sec-security", http.StatusSeeOther)
	}
}

func settingsDeleteAPIKeyHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		token := getSessionToken(r)
		id, ok := intPathValueOr400(w, r, "id", "bad id")
		if !ok {
			return
		}
		_ = client.DeleteAPIKey(r.Context(), token, id)
		http.Redirect(w, r, "/settings#sec-security", http.StatusSeeOther)
	}
}

// POST /settings/magic-link — generate a self-service magic login link for
// the current user (e.g. to scan on a second device and add a passkey there).
// Proxies POST /api/v1/me/magic-link and forwards the JSON response.
func settingsMagicLinkHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		token := getSessionToken(r)
		var result map[string]string
		w.Header().Set("Content-Type", "application/json")
		if err := client.do(r.Context(), "POST", "/api/v1/me/magic-link", token, nil, &result, http.StatusOK); err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed to generate link")
			return
		}
		json.NewEncoder(w).Encode(result)
	}
}

// settingsExportHandler proxies GET /api/v1/me/export (#1479) and serves
// the result as a downloadable JSON file, rather than rendering it — this
// is the user's own data export, not a page.
func settingsExportHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		token := getSessionToken(r)
		var result map[string]any
		if err := client.do(r.Context(), "GET", "/api/v1/me/export", token, nil, &result, http.StatusOK); err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed to export data")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Disposition", `attachment; filename="dansal-data-export.json"`)
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		enc.Encode(result)
	}
}

func settingsDeleteAccountHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		token := getSessionToken(r)
		u, err := client.GetUser(r.Context(), su.ID, token)
		if err != nil {
			http.Redirect(w, r, "/settings#sec-data", http.StatusSeeOther)
			return
		}
		if su.Role == "admin" {
			renderSettings(w, r, cfg, tmpls, client, i18n, SettingsData{User: u, ErrorKey: "settings_delete_admin_error", Section: secData})
			return
		}
		if !strings.EqualFold(strings.TrimSpace(r.FormValue("confirm_email")), u.Email) {
			renderSettings(w, r, cfg, tmpls, client, i18n, SettingsData{User: u, ErrorKey: "settings_delete_confirm_error", Section: secData})
			return
		}
		if err := client.DeleteOwnAccount(r.Context(), token); err != nil {
			logging.Errorf("delete account user %d: %v", su.ID, err)
			renderSettings(w, r, cfg, tmpls, client, i18n, SettingsData{User: u, ErrorKey: "settings_save_error", Section: secData})
			return
		}
		clearSession(w)
		http.Redirect(w, r, "/", http.StatusSeeOther)
	}
}

type VerifyData struct {
	Success              bool
	BoardVerify          bool
	ContactRequestVerify bool
	BoardDelete          bool
	ErrorKey             string
	BoardManageUpdated   bool
	BoardManageDeleted   bool
}

func verifyEmailHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := r.PathValue("token")
		channel, err := client.ConsumeVerification(r.Context(), token)
		if err == nil && getSessionUser(r) != nil {
			if channel == "" {
				channel = "email"
			}
			http.Redirect(w, r, "/settings?verified="+channel+"#sec-contacts", http.StatusSeeOther)
			return
		}
		title := i18n.T(r, "verify_title")
		var data VerifyData
		if err == nil {
			data = VerifyData{Success: true}
		} else if errors.Is(err, errExpired) {
			data = VerifyData{ErrorKey: "verify_error_expired"}
		} else {
			data = VerifyData{ErrorKey: "verify_error_invalid"}
		}
		renderTemplate(w, tmpls.verify, tmplData(r, cfg, i18n, title, data))
	}
}

func settingsChangePasswordHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		token := getSessionToken(r)
		oldPw := r.FormValue("old_password")
		newPw := r.FormValue("new_password")
		totpCode := r.FormValue("totp_code")
		// #1888: an empty old password no longer means a first-time set, so
		// ask the API whether a password exists (for the TOTP nudge).
		u, _ := client.GetUser(r.Context(), su.ID, token)
		firstPassword := !u.HasPassword
		if err := client.ChangePassword(r.Context(), oldPw, newPw, totpCode, i18n.detectLang(r), token); err != nil {
			renderSettings(w, r, cfg, tmpls, client, i18n, SettingsData{
				User: u, ErrorText: passwordRuleMessage(r, i18n, err), ErrorKey: "settings_password_error", Section: secSecurity,
			})
			return
		}
		dest := "/settings"
		if firstPassword {
			dest += "?totp_nudge=1"
		}
		flashRedirect(w, r, dest+"#sec-security", flashToken(nil), FlashMsg{SettingsSaved: true, SettingsSection: secSecurity})
	}
}

// passwordRuleMessage names the rule that failed when the API gave its code
// (#1876); "" lets the generic key show.
func passwordRuleMessage(r *http.Request, i18n *I18n, err error) string {
	var apiErr *apiHTTPError
	if errors.As(err, &apiErr) && apiErr.ErrorCode != "" {
		msg, _ := accountErrorMessage(r, i18n, err)
		return msg
	}
	return ""
}

// POST /settings/password/remove (#2339): delete the password on purpose —
// a button of its own with a confirmation, no longer an empty field. The API
// keeps refusing it unless a passkey or SSO identity remains.
func settingsRemovePasswordHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := requireLogin(w, r); !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		token := getSessionToken(r)
		if err := client.RemovePassword(r.Context(), r.FormValue("old_password"), r.FormValue("totp_code"), i18n.detectLang(r), token); err != nil {
			renderSettings(w, r, cfg, tmpls, client, i18n, SettingsData{
				ErrorText: passwordRuleMessage(r, i18n, err), ErrorKey: "settings_password_remove_error", Section: secSecurity,
			})
			return
		}
		settingsRedirect(w, r, secSecurity, FlashMsg{SettingsInfoKey: "settings_password_removed"})
	}
}

// POST /settings/sessions/revoke-others (#2339): sign out every other
// session (lost device); this one stays.
func settingsRevokeOtherSessionsHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := requireLogin(w, r); !ok {
			return
		}
		n, err := client.RevokeOtherSessions(r.Context(), getSessionToken(r))
		if err != nil {
			renderSettings(w, r, cfg, tmpls, client, i18n, SettingsData{ErrorKey: "settings_save_error", Section: secSecurity})
			return
		}
		settingsRedirect(w, r, secSecurity, FlashMsg{SettingsRevoked: n, SettingsInfoKey: "settings_sessions_revoked_others"})
	}
}

// POST /settings/keepalive (#2340): "Stay signed in" on the idle warning —
// an authenticated API call that counts as activity for the session.
func settingsKeepaliveHandler(client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if _, err := client.GetUser(r.Context(), su.ID, getSessionToken(r)); err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func settingsPasskeyRegisterBeginHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		token := getSessionToken(r)
		webauthnAuthedProxyDo(cfg, client, "/api/v1/me/webauthn/register/begin", token, w, r)
	}
}

func settingsPasskeyRegisterFinishHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		token := getSessionToken(r)
		webauthnAuthedProxyDo(cfg, client, "/api/v1/me/webauthn/register/finish", token, w, r)
	}
}

func settingsPasskeyDeleteHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id := r.PathValue("id")
		token := getSessionToken(r)
		resp, err := client.authed(r.Context(), "DELETE", "/api/v1/me/webauthn/credentials/"+id, token, nil)
		if err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		http.Redirect(w, r, "/settings#sec-security", http.StatusSeeOther)
	}
}

// settingsOIDCIdentityDeleteHandler unlinks an OIDC identity (#1096). The
// API's self-lockout guard (hasOtherLoginMethod) rejects it with 409 when
// it's the caller's last login method — surfaced back to /settings as
// unlinkerr=1 rather than silently dropped.
func settingsOIDCIdentityDeleteHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id := r.PathValue("id")
		token := getSessionToken(r)
		resp, err := client.authed(r.Context(), "DELETE", "/api/v1/me/oidc-identities/"+id, token, nil)
		if err != nil {
			settingsRedirect(w, r, secSecurity, FlashMsg{SettingsUnlinkError: true})
			return
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode >= 300 {
			settingsRedirect(w, r, secSecurity, FlashMsg{SettingsUnlinkError: true})
			return
		}
		http.Redirect(w, r, "/settings#sec-security", http.StatusSeeOther)
	}
}

// GET /settings/totp/setup — generate a new TOTP secret and show the QR code.
func settingsTOTPSetupHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		token := getSessionToken(r)
		u, _ := client.GetUser(r.Context(), su.ID, token)
		if !u.HasPassword {
			// TOTP only protects password logins; redirect silently when no password is set.
			http.Redirect(w, r, "/settings#sec-security", http.StatusSeeOther)
			return
		}
		info, err := client.TOTPSetup(r.Context(), token)
		if err != nil {
			logging.Errorf("totp setup: %v", err)
			settingsRedirect(w, r, secSecurity, FlashMsg{SettingsErrorKey: "settings_totp_setup_failed"})
			return
		}
		flash := flashTake(r.URL.Query().Get("msg"))
		renderSettings(w, r, cfg, tmpls, client, i18n, SettingsData{
			User:            u,
			ErrorKey:        flash.SettingsErrorKey,
			Section:         secSecurity,
			TOTPSetupURI:    info.URI,
			TOTPSetupSecret: info.Secret,
		})
	}
}

// POST /settings/totp/confirm — verify the code and activate TOTP.
func settingsTOTPConfirmHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		token := getSessionToken(r)
		code := r.FormValue("code")
		if err := client.TOTPConfirm(r.Context(), token, code); err != nil {
			flashRedirect(w, r, "/settings/totp/setup#sec-security", flashToken(err), FlashMsg{SettingsErrorKey: "settings_totp_confirm_invalid_code", SettingsSection: secSecurity})
			return
		}
		settingsRedirect(w, r, secSecurity, FlashMsg{SettingsSaved: true})
	}
}

// POST /settings/totp/disable — disable TOTP; requires current TOTP code.
func settingsTOTPDisableHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		token := getSessionToken(r)
		code := r.FormValue("code")
		if err := client.TOTPDisable(r.Context(), token, code); err != nil {
			settingsRedirect(w, r, secSecurity, FlashMsg{SettingsErrorKey: "settings_totp_disable_invalid_code"})
			return
		}
		settingsRedirect(w, r, secSecurity, FlashMsg{SettingsSaved: true})
	}
}
