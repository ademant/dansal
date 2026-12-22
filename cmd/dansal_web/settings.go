package main

import (
	"encoding/json"
	"errors"
	"github.com/ademant/dansal/internal/logging"
	"io"
	"net/http"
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
}

// settingsThrottleCheck redirects to /settings when the client's IP is
// auth-throttled. Returns true when the caller should abort. Shared by the
// verify, verify-telegram, and verify-matrix handlers.
func settingsThrottleCheck(w http.ResponseWriter, r *http.Request, ip, path string) bool {
	if authThrottle.isBlocked(ip) {
		logging.Warnf("%s ip=%s path=%s", authBlock, ip, path)
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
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
		token := getSessionToken(r)
		u, err := client.GetUser(r.Context(), su.ID, token)
		if err != nil {
			http.Error(w, "could not load user", http.StatusBadGateway)
			return
		}
		keys, _ := client.ListAPIKeys(r.Context(), token)
		sessions, _ := client.GetSessions(r.Context(), token)
		passkeys, _ := client.ListPasskeys(r.Context(), token)
		oidcProviders, _ := client.GetOIDCProviders(r.Context(), nil)
		oidcProviders = cfg.filterOIDCProviders(r, oidcProviders)
		oidcIdentities, _ := client.ListOIDCIdentities(r.Context(), token)
		title := i18n.T(r, "settings_title")
		flash := flashTake(r.URL.Query().Get("msg"))
		renderTemplate(w, tmpls.settings, tmplData(r, cfg, i18n, title, SettingsData{
			User:            u,
			Saved:           flash.SettingsSaved,
			ErrorKey:        flash.SettingsErrorKey,
			TOTPNudge:       r.URL.Query().Get("totp_nudge") == "1",
			VerifySent:      r.URL.Query().Get("verify_sent"),
			VerifiedChannel: r.URL.Query().Get("verified"),
			APIKeys:         keys,
			Sessions:        sessions,
			Passkeys:        passkeys,
			OIDCProviders:   oidcProviders,
			OIDCIdentities:  oidcIdentities,
			Linked:          flash.SettingsLinked,
			LinkError:       flash.SettingsLinkError,
			UnlinkError:     flash.SettingsUnlinkError,

			PasswordWithoutOld: passwordChangeWithoutOld(sessions),
		}))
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
		token := getSessionToken(r)
		fields := map[string]string{
			"email":        r.FormValue("email"),
			"display_name": r.FormValue("display_name"),
			"description":  r.FormValue("description"),
			"telegram":     r.FormValue("telegram"),
			"matrix":       r.FormValue("matrix"),
			"mastodon":     r.FormValue("mastodon"),
			"website":      r.FormValue("website"),
		}

		if err := client.UpdateUser(r.Context(), su.ID, fields, token); err != nil {
			u, _ := client.GetUser(r.Context(), su.ID, token)
			title := i18n.T(r, "settings_title")
			renderTemplate(w, tmpls.settings, tmplData(r, cfg, i18n, title, SettingsData{
				User:     u,
				ErrorKey: "settings_save_error",
			}))
			return
		}
		flashRedirect(w, r, "/settings", flashToken(nil), FlashMsg{SettingsSaved: true})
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
			u, _ := client.GetUser(r.Context(), su.ID, token)
			title := i18n.T(r, "settings_title")
			renderTemplate(w, tmpls.settings, tmplData(r, cfg, i18n, title, SettingsData{
				User:     u,
				ErrorKey: "settings_verify_error",
			}))
			return
		}
		http.Redirect(w, r, "/settings?verify_sent=email", http.StatusSeeOther)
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
		u, _ := client.GetUser(r.Context(), su.ID, token)
		title := i18n.T(r, "settings_title")
		if err != nil {
			renderTemplate(w, tmpls.settings, tmplData(r, cfg, i18n, title, SettingsData{
				User:     u,
				ErrorKey: "settings_verify_error",
			}))
			return
		}
		renderTemplate(w, tmpls.settings, tmplData(r, cfg, i18n, title, SettingsData{
			User:             u,
			TelegramDeepLink: deepLink,
		}))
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
			u, _ := client.GetUser(r.Context(), su.ID, token)
			title := i18n.T(r, "settings_title")
			renderTemplate(w, tmpls.settings, tmplData(r, cfg, i18n, title, SettingsData{
				User:     u,
				ErrorKey: "settings_verify_error",
			}))
			return
		}
		http.Redirect(w, r, "/settings?verify_sent=matrix", http.StatusSeeOther)
	}
}

func settingsCreateAPIKeyHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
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
		name := r.FormValue("name")
		expiresAt := r.FormValue("expires_at")
		newKey, err := client.CreateAPIKey(r.Context(), token, name, expiresAt)
		u, _ := client.GetUser(r.Context(), su.ID, token)
		keys, _ := client.ListAPIKeys(r.Context(), token)
		title := i18n.T(r, "settings_title")
		data := SettingsData{User: u, APIKeys: keys}
		if err != nil {
			data.ErrorKey = "settings_save_error"
		} else {
			data.NewAPIKey = newKey
		}
		renderTemplate(w, tmpls.settings, tmplData(r, cfg, i18n, title, data))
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
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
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
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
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
			http.Redirect(w, r, "/settings", http.StatusSeeOther)
			return
		}
		if su.Role == "admin" {
			title := i18n.T(r, "settings_title")
			keys, _ := client.ListAPIKeys(r.Context(), token)
			sessions, _ := client.GetSessions(r.Context(), token)
			renderTemplate(w, tmpls.settings, tmplData(r, cfg, i18n, title, SettingsData{
				User:     u,
				ErrorKey: "settings_delete_admin_error",
				APIKeys:  keys,
				Sessions: sessions,
			}))
			return
		}
		confirmEmail := r.FormValue("confirm_email")
		if confirmEmail != u.Email {
			title := i18n.T(r, "settings_title")
			keys, _ := client.ListAPIKeys(r.Context(), token)
			sessions, _ := client.GetSessions(r.Context(), token)
			renderTemplate(w, tmpls.settings, tmplData(r, cfg, i18n, title, SettingsData{
				User:     u,
				ErrorKey: "settings_delete_confirm_error",
				APIKeys:  keys,
				Sessions: sessions,
			}))
			return
		}
		if err := client.DeleteOwnAccount(r.Context(), token); err != nil {
			logging.Errorf("delete account user %d: %v", su.ID, err)
			title := i18n.T(r, "settings_title")
			keys, _ := client.ListAPIKeys(r.Context(), token)
			sessions, _ := client.GetSessions(r.Context(), token)
			renderTemplate(w, tmpls.settings, tmplData(r, cfg, i18n, title, SettingsData{
				User:     u,
				ErrorKey: "settings_save_error",
				APIKeys:  keys,
				Sessions: sessions,
			}))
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
			http.Redirect(w, r, "/settings?verified="+channel, http.StatusSeeOther)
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
			keys, _ := client.ListAPIKeys(r.Context(), token)
			sessions, _ := client.GetSessions(r.Context(), token)
			passkeys, _ := client.ListPasskeys(r.Context(), token)
			title := i18n.T(r, "settings_title")
			// Name the rule that failed when the API gave its code (#1876);
			// otherwise the generic key below is shown.
			ruleMsg := ""
			var apiErr *apiHTTPError
			if errors.As(err, &apiErr) && apiErr.ErrorCode != "" {
				ruleMsg, _ = accountErrorMessage(r, i18n, err)
			}
			renderTemplate(w, tmpls.settings, tmplData(r, cfg, i18n, title, SettingsData{
				User:      u,
				ErrorText: ruleMsg,
				ErrorKey:  "settings_password_error",
				APIKeys:   keys,
				Sessions:  sessions,
				Passkeys:  passkeys,

				PasswordWithoutOld: passwordChangeWithoutOld(sessions),
			}))
			return
		}
		dest := "/settings"
		if firstPassword {
			dest += "?totp_nudge=1"
		}
		flashRedirect(w, r, dest, flashToken(nil), FlashMsg{SettingsSaved: true})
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
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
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
			flashRedirect(w, r, "/settings", flashToken(err), FlashMsg{SettingsUnlinkError: true})
			return
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode >= 300 {
			flashRedirect(w, r, "/settings", flashToken(nil), FlashMsg{SettingsUnlinkError: true})
			return
		}
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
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
			http.Redirect(w, r, "/settings", http.StatusSeeOther)
			return
		}
		info, err := client.TOTPSetup(r.Context(), token)
		if err != nil {
			logging.Errorf("totp setup: %v", err)
			flashRedirect(w, r, "/settings", flashToken(err), FlashMsg{SettingsErrorKey: "settings_totp_setup_failed"})
			return
		}
		keys, _ := client.ListAPIKeys(r.Context(), token)
		sessions, _ := client.GetSessions(r.Context(), token)
		passkeys, _ := client.ListPasskeys(r.Context(), token)
		title := i18n.T(r, "settings_title")
		flash := flashTake(r.URL.Query().Get("msg"))
		renderTemplate(w, tmpls.settings, tmplData(r, cfg, i18n, title, SettingsData{
			User:            u,
			ErrorKey:        flash.SettingsErrorKey,
			APIKeys:         keys,
			Sessions:        sessions,
			Passkeys:        passkeys,
			TOTPSetupURI:    info.URI,
			TOTPSetupSecret: info.Secret,
		}))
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
			flashRedirect(w, r, "/settings/totp/setup", flashToken(err), FlashMsg{SettingsErrorKey: "settings_totp_confirm_invalid_code"})
			return
		}
		flashRedirect(w, r, "/settings", flashToken(nil), FlashMsg{SettingsSaved: true})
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
			flashRedirect(w, r, "/settings", flashToken(err), FlashMsg{SettingsErrorKey: "settings_totp_disable_invalid_code"})
			return
		}
		flashRedirect(w, r, "/settings", flashToken(nil), FlashMsg{SettingsSaved: true})
	}
}
