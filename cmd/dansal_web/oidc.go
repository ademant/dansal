package main

import (
	"context"
	"github.com/ademant/dansal/internal/logging"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// oidcFlowCookie carries the flow_id issued by dansal's POST /api/v1/oidc/start
// across the redirect to the provider and back — short-lived, httpOnly, and
// scoped to the /oidc path so it's never sent anywhere else.
const oidcFlowCookie = "dsw_oidc_flow"

// oidcStartHandler begins an OIDC login or invite-redemption flow. All
// protocol state and secrets live on the dansal API (see cmd/dansal/oidc.go)
// — dansal-web only exists on this path because it's the only side a
// redirecting browser can ever reach (dansal_url is loopback-only).
// GET /oidc/{id}/start?invite=<token>
func oidcStartHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		providerID, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		invite := r.URL.Query().Get("invite")
		if !cfg.oidcProviderAllowed(r, providerID) {
			http.NotFound(w, r)
			return
		}
		redirectURI := cfg.requestBaseURL(r) + "/oidc/" + strconv.Itoa(providerID) + "/callback"

		ctx, cancel := context.WithTimeout(withVisitorIP(r.Context(), r), 10*time.Second)
		defer cancel()
		flowID, authorizeURL, err := client.OIDCStart(ctx, providerID, redirectURI, invite)
		if err != nil {
			logging.Errorf("oidc start: %v", err)
			flashRedirect(w, r, oidcErrorRedirect(invite), flashToken(err), FlashMsg{OIDCLoginError: true})
			return
		}
		http.SetCookie(w, &http.Cookie{
			Name:     oidcFlowCookie,
			Value:    flowID,
			Path:     "/oidc",
			HttpOnly: true,
			Secure:   true,
			SameSite: http.SameSiteLaxMode,
			MaxAge:   600,
		})
		http.Redirect(w, r, authorizeURL, http.StatusSeeOther)
	}
}

// oidcCallbackHandler receives the provider's redirect back to dansal (the
// standard OAuth2 "code"+"state" query params), forwards them to the dansal
// API for the actual exchange and ID-token verification, and establishes a
// session on success.
// GET /oidc/{id}/callback
func oidcCallbackHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		providerID, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		code := r.URL.Query().Get("code")
		state := r.URL.Query().Get("state")
		cookie, cookieErr := r.Cookie(oidcFlowCookie)
		// Clear the flow cookie unconditionally — it's one-shot either way.
		http.SetCookie(w, &http.Cookie{Name: oidcFlowCookie, Value: "", Path: "/oidc", MaxAge: -1, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})

		if cookieErr != nil || code == "" || state == "" {
			flashRedirect(w, r, "/login", flashToken(nil), FlashMsg{OIDCLoginError: true})
			return
		}

		ctx, cancel := context.WithTimeout(withVisitorIP(r.Context(), r), 10*time.Second)
		defer cancel()
		sess, err := client.OIDCCallback(ctx, providerID, cookie.Value, code, state)
		if err != nil {
			logging.Errorf("oidc callback: %v", err)
			flashRedirect(w, r, "/login", flashToken(err), FlashMsg{OIDCLoginError: true})
			return
		}
		setSession(w, sess.Token, SessionUser{
			ID:    sess.UserID,
			Email: sess.Email,
			Role:  sess.Role,
		}, parseSessionExpiry(sess.ExpiresAt))
		http.Redirect(w, r, "/dashboard", http.StatusSeeOther)
	}
}

// oidcErrorRedirect returns the base path (no flash token yet) to send the
// user back to wherever they started — the invite page if this was an
// invite redemption, otherwise /login — rather than stranding them on a
// bare error page. The caller attaches the OIDCLoginError flash via
// flashRedirect.
func oidcErrorRedirect(inviteToken string) string {
	if inviteToken != "" {
		return "/invites/" + url.PathEscape(inviteToken)
	}
	return "/login"
}

// oidcLinkFlowCookie carries the flow_id issued by dansal's
// POST /api/v1/oidc/link-start (#1096) — separate from oidcFlowCookie/path
// so a login flow and a link flow started in two tabs can never collide.
const oidcLinkFlowCookie = "dsw_oidc_link_flow"

// oidcLinkStartHandler begins a link flow for an already-authenticated user
// who wants to attach providerID to their existing account — reached from
// the "Link" button on /settings. GET /settings/oidc/{id}/link-start
func oidcLinkStartHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := requireLogin(w, r); !ok {
			return
		}
		providerID, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		if !cfg.oidcProviderAllowed(r, providerID) {
			http.NotFound(w, r)
			return
		}
		redirectURI := cfg.requestBaseURL(r) + "/settings/oidc/" + strconv.Itoa(providerID) + "/link-callback"
		token := getSessionToken(r)

		ctx, cancel := context.WithTimeout(withVisitorIP(r.Context(), r), 10*time.Second)
		defer cancel()
		flowID, authorizeURL, err := client.OIDCLinkStart(ctx, providerID, redirectURI, token)
		if err != nil {
			logging.Errorf("oidc link start: %v", err)
			settingsRedirect(w, r, secSecurity, FlashMsg{SettingsLinkError: true})
			return
		}
		http.SetCookie(w, &http.Cookie{
			Name:     oidcLinkFlowCookie,
			Value:    flowID,
			Path:     "/settings/oidc",
			HttpOnly: true,
			Secure:   true,
			SameSite: http.SameSiteLaxMode,
			MaxAge:   600,
		})
		http.Redirect(w, r, authorizeURL, http.StatusSeeOther)
	}
}

// oidcLinkCallbackHandler receives the provider's redirect back for a link
// flow and reports success/failure back to /settings. No session is
// re-issued — the caller was already logged in throughout.
// GET /settings/oidc/{id}/link-callback
func oidcLinkCallbackHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := requireLogin(w, r); !ok {
			return
		}
		providerID, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		code := r.URL.Query().Get("code")
		state := r.URL.Query().Get("state")
		cookie, cookieErr := r.Cookie(oidcLinkFlowCookie)
		http.SetCookie(w, &http.Cookie{Name: oidcLinkFlowCookie, Value: "", Path: "/settings/oidc", MaxAge: -1, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})

		if cookieErr != nil || code == "" || state == "" {
			settingsRedirect(w, r, secSecurity, FlashMsg{SettingsLinkError: true})
			return
		}

		ctx, cancel := context.WithTimeout(withVisitorIP(r.Context(), r), 10*time.Second)
		defer cancel()
		if err := client.OIDCLinkCallback(ctx, providerID, cookie.Value, code, state); err != nil {
			logging.Errorf("oidc link callback: %v", err)
			settingsRedirect(w, r, secSecurity, FlashMsg{SettingsLinkError: true})
			return
		}
		settingsRedirect(w, r, secSecurity, FlashMsg{SettingsLinked: true})
	}
}
