package main

import (
	"github.com/ademant/dansal/internal/logging"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// ── Admin OIDC Providers ─────────────────────────────────────────────────────
//
// Registered external identity providers (#1095) — instance-wide (org left
// blank) or scoped to a single organization's own IdP (e.g. their
// WordPress site). admin: full instance-wide access. user: limited to
// providers scoped to an org they belong to (never instance-wide ones).
// publisher: no access at all (#1099).

type AdminOIDCProvidersData struct {
	Providers []OIDCProvider
	Orgs      []Organization
	IsAdmin   bool
	ErrorMsg  string
}

func adminOIDCProvidersHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if user.Role == "publisher" {
			forbidden(w, r)
			return
		}
		isAdmin := user.Role == "admin"
		token := getSessionToken(r)

		allOrgs, _ := client.GetOrganizations(r.Context())
		var orgs []Organization
		var providers []OIDCProvider
		var err error
		if isAdmin {
			orgs = allOrgs
			providers, err = client.GetOIDCProvidersAuthed(r.Context(), token)
		} else {
			myOrgIDs := getUserOrgIDs(r.Context(), client, user.ID, token)
			memberOf := make(map[int]bool, len(myOrgIDs))
			for _, id := range myOrgIDs {
				memberOf[id] = true
			}
			for _, o := range allOrgs {
				if memberOf[o.ID] {
					orgs = append(orgs, o)
				}
			}
			providers, err = client.GetOIDCProvidersMine(r.Context(), token)
		}
		if err != nil {
			logging.Errorf("admin oidc providers: %v", err)
		}

		title := i18n.T(r, "admin_oidc_providers_title")
		renderTemplate(w, tmpls.adminOIDCProviders, tmplData(r, cfg, i18n, title, AdminOIDCProvidersData{
			Providers: providers,
			Orgs:      orgs,
			IsAdmin:   isAdmin,
			ErrorMsg:  r.URL.Query().Get("err"),
		}))
	}
}

func adminOIDCProviderCreateHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if user.Role == "publisher" {
			forbidden(w, r)
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		kind := strings.TrimSpace(r.FormValue("kind"))
		if kind == "" {
			kind = "oidc"
		}
		issuerURL := strings.TrimSpace(r.FormValue("issuer_url"))
		clientID := strings.TrimSpace(r.FormValue("client_id"))
		clientSecret := strings.TrimSpace(r.FormValue("client_secret"))
		displayName := strings.TrimSpace(r.FormValue("display_name"))
		var orgID *int
		if s := r.FormValue("org_id"); s != "" {
			if v, err := strconv.Atoi(s); err == nil && v > 0 {
				orgID = &v
			}
		}
		// Leaving client_id/client_secret both blank on a Mastodon-kind
		// provider requests self-service app auto-registration (#1098)
		// instead of manual entry — only real OIDC still requires both.
		autoRegister := kind == "mastodon" && clientID == "" && clientSecret == ""
		credentialsOK := autoRegister || (clientID != "" && clientSecret != "")
		if issuerURL != "" && displayName != "" && credentialsOK {
			if _, err := client.CreateOIDCProvider(r.Context(), orgID, kind, issuerURL, clientID, clientSecret, displayName, cfg.loginBaseURLs(), getSessionToken(r)); err != nil {
				logging.Errorf("create oidc provider %q: %v", issuerURL, err)
				msg := apiErrUserMessage(err)
				if msg == "" {
					msg = err.Error()
				}
				http.Redirect(w, r, "/admin/oidc-providers?err="+url.QueryEscape(msg), http.StatusSeeOther)
				return
			}
		}
		http.Redirect(w, r, "/admin/oidc-providers", http.StatusSeeOther)
	}
}

func adminOIDCProviderDeleteHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if user.Role == "publisher" {
			forbidden(w, r)
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		id, err := strconv.Atoi(r.FormValue("id"))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if err := client.DeleteOIDCProvider(r.Context(), id, getSessionToken(r)); err != nil {
			logging.Errorf("delete oidc provider %d: %v", id, err)
		}
		http.Redirect(w, r, "/admin/oidc-providers", http.StatusSeeOther)
	}
}
