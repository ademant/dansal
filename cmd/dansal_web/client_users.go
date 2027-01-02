package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"sync/atomic"
)

type LoginResponse struct {
	Token     string `json:"token"`
	ExpiresAt string `json:"expires_at"`
	User      struct {
		ID          int    `json:"id"`
		DisplayName string `json:"display_name"`
		Email       string `json:"email"`
		Role        string `json:"role"`
	} `json:"user"`
}

type UserInfo struct {
	ID               int    `json:"id"`
	Email            string `json:"email"`
	DisplayName      string `json:"display_name"`
	Role             string `json:"role"`
	Description      string `json:"description"`
	Telegram         string `json:"telegram"`
	TelegramChatID   string `json:"telegram_chat_id,omitempty"`
	Matrix           string `json:"matrix"`
	Mastodon         string `json:"mastodon"`
	Website          string `json:"website"`
	EmailVerified    bool   `json:"email_verified"`
	TelegramVerified bool   `json:"telegram_verified"`
	MatrixVerified   bool   `json:"matrix_verified"`
	Disabled         bool   `json:"disabled"`
	HasPassword      bool   `json:"has_password"`
	TOTPEnabled      bool   `json:"totp_enabled"`
	UserMetadata     string `json:"user_metadata,omitempty"`
	CreatedAt        string `json:"created_at"`
}

// ErrTOTPRequired is returned by Login when the credentials are valid but a
// TOTP code is required to complete authentication.
var ErrTOTPRequired = fmt.Errorf("totp_required")

func (c *DansalClient) Login(ctx context.Context, email, password, totpCode, clientIP, userAgent string) (*LoginResponse, error) {
	payload := map[string]string{"email": email, "password": password}
	if totpCode != "" {
		payload["totp_code"] = totpCode
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/v1/login",
		bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if clientIP != "" {
		req.Header.Set("X-Forwarded-For", clientIP)
	}
	if userAgent != "" {
		req.Header.Set("User-Agent", userAgent)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		var body struct {
			Error string `json:"error"`
		}
		json.NewDecoder(resp.Body).Decode(&body)
		if body.Error == "totp_required" {
			return nil, ErrTOTPRequired
		}
		return nil, fmt.Errorf("invalid credentials")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, apiErr(resp)
	}
	var lr LoginResponse
	if err := json.NewDecoder(resp.Body).Decode(&lr); err != nil {
		return nil, err
	}
	return &lr, nil
}

func (c *DansalClient) CertLogin(ctx context.Context, email string) (*LoginResponse, error) {
	body, _ := json.Marshal(map[string]string{"email": email})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/v1/cert-login", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, apiErr(resp)
	}
	var lr LoginResponse
	return &lr, json.NewDecoder(resp.Body).Decode(&lr)
}

func (c *DansalClient) Logout(ctx context.Context, token string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.BaseURL+"/api/v1/login", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

func (c *DansalClient) GetUser(ctx context.Context, id int, token string) (UserInfo, error) {
	var u UserInfo
	return u, c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/users/%d", id), token, nil, &u)
}

func (c *DansalClient) UpdateUser(ctx context.Context, id int, fields map[string]string, token string) error {
	body, _ := json.Marshal(fields)
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v1/users/%d", id), token, body, nil)
}

// sendVerification posts a verification request for one channel. The three
// channel methods differ only in the channel value, the accepted status, and
// whether they decode the telegram deep-link from the response.
func (c *DansalClient) sendVerification(ctx context.Context, channel string, id int, baseURL, token string, out any, okStatus ...int) error {
	body, _ := json.Marshal(map[string]string{"channel": channel, "base_url": baseURL})
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/users/%d/verify", id), token, body, out, okStatus...)
}

func (c *DansalClient) SendEmailVerification(ctx context.Context, id int, baseURL, token string) error {
	return c.sendVerification(ctx, "email", id, baseURL, token, nil, http.StatusNoContent)
}

func (c *DansalClient) SendMatrixVerification(ctx context.Context, id int, baseURL, token string) error {
	return c.sendVerification(ctx, "matrix", id, baseURL, token, nil, http.StatusNoContent)
}

func (c *DansalClient) GetTelegramVerifyLink(ctx context.Context, id int, baseURL, token string) (string, error) {
	var result struct {
		DeepLink string `json:"deep_link"`
	}
	if err := c.sendVerification(ctx, "telegram", id, baseURL, token, &result); err != nil {
		return "", err
	}
	return result.DeepLink, nil
}

func (c *DansalClient) RequestMagicLogin(ctx context.Context, email, channel, baseURL string) error {
	payload := map[string]string{"email": email}
	if channel != "" && channel != "email" {
		payload["channel"] = channel
	}
	if baseURL != "" {
		payload["base_url"] = baseURL
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/v1/login/magic",
		bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	// The API honours base_url only from an internal caller (#2300).
	c.setInternalHeader(req)
	setVisitorIP(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

func (c *DansalClient) UseMagicLogin(ctx context.Context, token, clientIP, userAgent string) (*LoginResponse, error) {
	// POST with the token in the body (#1968): the consuming GET form is
	// deprecated, and a body keeps the token out of API access logs.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.BaseURL+"/api/v1/login/magic/consume", bytes.NewReader(tokenBody(token)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if clientIP != "" {
		req.Header.Set("X-Forwarded-For", clientIP)
	}
	if userAgent != "" {
		req.Header.Set("User-Agent", userAgent)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		return nil, fmt.Errorf("invalid_or_expired")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, apiErr(resp)
	}
	var lr LoginResponse
	return &lr, json.NewDecoder(resp.Body).Decode(&lr)
}

func (c *DansalClient) ConsumeVerification(ctx context.Context, token string) (string, error) {
	var result struct {
		Channel string `json:"channel"`
	}
	if err := c.do(ctx, http.MethodPost, "/api/v1/verify", "", tokenBody(token), &result); err != nil {
		return "", err
	}
	return result.Channel, nil
}

// MeStats holds the event counts for the authenticated user.
type MeStats struct {
	EventsCreated    int `json:"events_created"`
	EventsLastEdited int `json:"events_last_edited"`
}

// MeInfo is the response from GET /api/v1/me: full user profile plus the
// token's expiry so callers can re-issue session cookies with the right TTL.
type MeInfo struct {
	UserInfo
	TokenExpiresAt string `json:"token_expires_at,omitempty"`
}

// GetMe returns the full profile for the token owner, including TokenExpiresAt.
func (c *DansalClient) GetMe(ctx context.Context, token string) (MeInfo, error) {
	var m MeInfo
	return m, c.do(ctx, http.MethodGet, "/api/v1/me", token, nil, &m)
}

// GetMeStats returns event creation and last-edit counts for the authenticated user.
func (c *DansalClient) GetMeStats(ctx context.Context, token string) (MeStats, error) {
	var s MeStats
	return s, c.do(ctx, http.MethodGet, "/api/v1/me/stats", token, nil, &s)
}

// InviteInfo holds the public fields returned by GET /api/v1/invites/{token}.
type InviteInfo struct {
	Role        string `json:"role"`
	Expired     bool   `json:"expired"`
	PresetEmail string `json:"preset_email"`
}

func (c *DansalClient) GetInviteInfo(ctx context.Context, token string) (InviteInfo, error) {
	var info InviteInfo
	return info, c.get(ctx, "/api/v1/invites/"+token, &info)
}

type InviteLink struct {
	ID         int    `json:"id"`
	Token      string `json:"token"`
	Role       string `json:"role"`
	InviteType string `json:"type,omitempty"`
	OrgID      *int   `json:"org_id,omitempty"`
	ExpiresAt  string `json:"expires_at"`
	UsedAt     string `json:"used_at,omitempty"`
	CreatedAt  string `json:"created_at"`
}

func (c *DansalClient) GetAllUsers(ctx context.Context, token string) ([]UserInfo, error) {
	var users []UserInfo
	return users, c.do(ctx, http.MethodGet, "/api/v1/users", token, nil, &users)
}

func (c *DansalClient) GenerateMagicLink(ctx context.Context, userID int, sessionToken, baseURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("%s/api/v1/users/%d/magic-link", c.BaseURL, userID), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+sessionToken)
	if baseURL != "" {
		req.Header.Set("X-Base-URL", baseURL)
	}
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", apiErr(resp)
	}
	var result struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}
	return result.URL, nil
}

type SessionInfo struct {
	ID          int    `json:"id"`
	UserAgent   string `json:"user_agent"`
	IP          string `json:"ip"`
	Fingerprint bool   `json:"fingerprint"`
	CreatedAt   string `json:"created_at"`
	LastSeenAt  string `json:"last_seen_at"`
	ExpiresAt   string `json:"expires_at"`
	Current     bool   `json:"current"`
	LoginMethod string `json:"login_method,omitempty"`
	// PasswordChangeWithoutOld (#1888): set on the current session when it
	// was started by a recent non-password login.
	PasswordChangeWithoutOld bool `json:"password_change_without_old,omitempty"`
}

// passwordChangeWithoutOld reports whether the current session among
// sessions may set a new password without the old one (#1888).
func passwordChangeWithoutOld(sessions []SessionInfo) bool {
	for _, s := range sessions {
		if s.Current {
			return s.PasswordChangeWithoutOld
		}
	}
	return false
}

func (c *DansalClient) GetSessions(ctx context.Context, token string) ([]SessionInfo, error) {
	var sessions []SessionInfo
	return sessions, c.do(ctx, http.MethodGet, "/api/v1/sessions", token, nil, &sessions)
}

func (c *DansalClient) RevokeSession(ctx context.Context, sessionID int, token string) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/sessions/%d", sessionID), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) SetUserDisabled(ctx context.Context, id int, disabled bool, token string) error {
	body, _ := json.Marshal(map[string]any{"disabled": disabled})
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v1/users/%d", id), token, body, nil)
}

func (c *DansalClient) DeleteOwnAccount(ctx context.Context, token string) error {
	return c.do(ctx, http.MethodDelete, "/api/v1/me", token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) ListInvites(ctx context.Context, token string) ([]InviteLink, error) {
	var links []InviteLink
	return links, c.do(ctx, http.MethodGet, "/api/v1/invites", token, nil, &links)
}

// OIDCProvider mirrors the JSON returned by GET /api/v1/oidc/providers — a
// registered external identity provider (#1095). Never carries the
// client_secret, which stays server-side on the dansal API.
type OIDCProvider struct {
	ID          int    `json:"id"`
	OrgID       *int   `json:"org_id,omitempty"`
	Kind        string `json:"kind"` // "oidc" (default) or "mastodon" (#1097)
	IssuerURL   string `json:"issuer_url"`
	ClientID    string `json:"client_id"`
	DisplayName string `json:"display_name"`
	Enabled     bool   `json:"enabled"`
	// LinkEnabled is false only for a self-registered Mastodon provider
	// (#1098) whose instance rejected the account-linking redirect URI.
	LinkEnabled bool `json:"link_enabled"`
}

// GetOIDCProviders lists enabled providers. orgID nil returns instance-wide
// providers only; a non-nil orgID also includes that org's own providers.
func (c *DansalClient) GetOIDCProviders(ctx context.Context, orgID *int) ([]OIDCProvider, error) {
	path := "/api/v1/oidc/providers"
	if orgID != nil {
		path += "?org_id=" + strconv.Itoa(*orgID)
	}
	var providers []OIDCProvider
	return providers, c.get(ctx, path, &providers)
}

// GetOIDCProvidersAuthed is GetOIDCProviders with a Bearer token — an admin
// caller gets every provider (including disabled and org-scoped ones), for
// the /admin/oidc-providers management page. A non-admin token is treated
// the same as GetOIDCProviders(nil) server-side.
func (c *DansalClient) GetOIDCProvidersAuthed(ctx context.Context, token string) ([]OIDCProvider, error) {
	var providers []OIDCProvider
	return providers, c.getWithHeader(ctx, "/api/v1/oidc/providers", token, nil, &providers)
}

// GetOIDCProvidersMine is GetOIDCProvidersAuthed for a user-role caller
// managing their own org's providers on /admin/oidc-providers — every row
// (enabled or not) for orgs the caller belongs to, never instance-wide ones.
func (c *DansalClient) GetOIDCProvidersMine(ctx context.Context, token string) ([]OIDCProvider, error) {
	var providers []OIDCProvider
	return providers, c.getWithHeader(ctx, "/api/v1/oidc/providers?scope=mine", token, nil, &providers)
}

// CreateOIDCProvider registers a new external identity provider. Admin: any
// org (or instance-wide). User: only an org they belong to.
//
// loginBaseURLs (#2334) are the domains users sign in on (cfg.loginBaseURLs),
// so a self-registered Mastodon app gets callbacks for each of them.
func (c *DansalClient) CreateOIDCProvider(ctx context.Context, orgID *int, kind, issuerURL, clientID, clientSecret, displayName string, loginBaseURLs []string, token string) (OIDCProvider, error) {
	payload := map[string]any{
		"kind":            kind,
		"issuer_url":      issuerURL,
		"client_id":       clientID,
		"client_secret":   clientSecret,
		"display_name":    displayName,
		"login_base_urls": loginBaseURLs,
	}
	if orgID != nil {
		payload["org_id"] = *orgID
	}
	body, _ := json.Marshal(payload)
	var p OIDCProvider
	return p, c.do(ctx, http.MethodPost, "/api/v1/oidc/providers", token, body, &p, http.StatusCreated)
}

// DeleteOIDCProvider removes a provider. Admin: any provider. User: only one
// belonging to an org they're a member of.
func (c *DansalClient) DeleteOIDCProvider(ctx context.Context, id int, token string) error {
	return c.do(ctx, http.MethodDelete, "/api/v1/oidc/providers/"+strconv.Itoa(id), token, nil, nil, http.StatusNoContent)
}

// OIDCSessionResponse is the flat session shape shared by every non-password
// login path (WebAuthn, OIDC) — see issueSessionResponse in cmd/dansal.
type OIDCSessionResponse struct {
	Token     string `json:"token"`
	ExpiresAt string `json:"expires_at"`
	UserID    int    `json:"user_id"`
	Email     string `json:"email"`
	Role      string `json:"role"`
}

// OIDCStart begins an authorization-code+PKCE flow for providerID and
// returns a flow_id (to round-trip via OIDCCallback) plus the URL to
// redirect the browser to. inviteToken is empty for a plain returning-user
// login.
func (c *DansalClient) OIDCStart(ctx context.Context, providerID int, redirectURI, inviteToken string) (flowID, authorizeURL string, err error) {
	body, _ := json.Marshal(struct {
		ProviderID  int    `json:"provider_id"`
		RedirectURI string `json:"redirect_uri"`
		InviteToken string `json:"invite_token,omitempty"`
	}{providerID, redirectURI, inviteToken})
	var out struct {
		FlowID       string `json:"flow_id"`
		AuthorizeURL string `json:"authorize_url"`
	}
	if err := c.do(ctx, http.MethodPost, "/api/v1/oidc/start", "", body, &out); err != nil {
		return "", "", err
	}
	return out.FlowID, out.AuthorizeURL, nil
}

// OIDCCallback completes the flow: exchanges the code, verifies the ID
// token, and either redeems the flow's invite or logs in an existing linked
// account. providerID is the one in the callback URL; the API refuses a flow
// started with another provider.
func (c *DansalClient) OIDCCallback(ctx context.Context, providerID int, flowID, code, state string) (*OIDCSessionResponse, error) {
	body, _ := json.Marshal(struct {
		FlowID     string `json:"flow_id"`
		ProviderID int    `json:"provider_id"`
		Code       string `json:"code"`
		State      string `json:"state"`
	}{flowID, providerID, code, state})
	var out OIDCSessionResponse
	if err := c.do(ctx, http.MethodPost, "/api/v1/oidc/callback", "", body, &out, http.StatusOK, http.StatusCreated); err != nil {
		return nil, err
	}
	return &out, nil
}

// UserIdentity mirrors the JSON returned by GET /api/v1/me/oidc-identities
// — a linked external identity shown on /settings (#1096).
type UserIdentity struct {
	ID          int64  `json:"id"`
	IssuerURL   string `json:"issuer_url"`
	DisplayName string `json:"display_name,omitempty"`
	LinkedAt    string `json:"linked_at"`
}

// ListOIDCIdentities lists the caller's own linked OIDC identities.
func (c *DansalClient) ListOIDCIdentities(ctx context.Context, token string) ([]UserIdentity, error) {
	var items []UserIdentity
	return items, c.do(ctx, http.MethodGet, "/api/v1/me/oidc-identities", token, nil, &items)
}

// DeleteOIDCIdentity unlinks an identity. Fails with a conflict if it's the
// caller's last login method.
func (c *DansalClient) DeleteOIDCIdentity(ctx context.Context, id int64, token string) error {
	return c.do(ctx, http.MethodDelete, "/api/v1/me/oidc-identities/"+strconv.FormatInt(id, 10), token, nil, nil, http.StatusNoContent)
}

// OIDCLinkStart begins an authorization-code+PKCE flow for an
// already-authenticated user who wants to link providerID to their existing
// account, mirroring OIDCStart's shape but authenticated and without an
// invite token.
func (c *DansalClient) OIDCLinkStart(ctx context.Context, providerID int, redirectURI, token string) (flowID, authorizeURL string, err error) {
	body, _ := json.Marshal(struct {
		ProviderID  int    `json:"provider_id"`
		RedirectURI string `json:"redirect_uri"`
	}{providerID, redirectURI})
	var out struct {
		FlowID       string `json:"flow_id"`
		AuthorizeURL string `json:"authorize_url"`
	}
	if err := c.do(ctx, http.MethodPost, "/api/v1/oidc/link-start", token, body, &out); err != nil {
		return "", "", err
	}
	return out.FlowID, out.AuthorizeURL, nil
}

// OIDCLinkCallback completes a link flow started via OIDCLinkStart. Unlike
// OIDCCallback, no session is issued — the caller is already logged in —
// so this just reports success or failure of attaching the identity.
func (c *DansalClient) OIDCLinkCallback(ctx context.Context, providerID int, flowID, code, state string) error {
	body, _ := json.Marshal(struct {
		FlowID     string `json:"flow_id"`
		ProviderID int    `json:"provider_id"`
		Code       string `json:"code"`
		State      string `json:"state"`
	}{flowID, providerID, code, state})
	return c.do(ctx, http.MethodPost, "/api/v1/oidc/callback", "", body, nil, http.StatusOK, http.StatusCreated)
}

func (c *DansalClient) CreateInvite(ctx context.Context, inviteType string, orgID *int, token string) (InviteLink, error) {
	payload := map[string]any{"type": inviteType}
	if orgID != nil {
		payload["org_id"] = *orgID
	}
	body, _ := json.Marshal(payload)
	var link InviteLink
	return link, c.do(ctx, http.MethodPost, "/api/v1/invites", token, body, &link, http.StatusCreated)
}

// CreatePublisherInvite creates an invite link with role=publisher for the given org.
func (c *DansalClient) CreatePublisherInvite(ctx context.Context, orgID int, token string) (InviteLink, error) {
	body, _ := json.Marshal(map[string]any{"type": "link", "role": "publisher", "org_id": orgID})
	var link InviteLink
	return link, c.do(ctx, http.MethodPost, "/api/v1/invites", token, body, &link, http.StatusCreated)
}

func (c *DansalClient) RevokeInvite(ctx context.Context, inviteToken, authToken string) error {
	return c.do(ctx, http.MethodDelete, "/api/v1/invites/"+inviteToken, authToken, nil, nil, http.StatusNoContent)
}

// UseInvitePassword calls POST /api/v1/invites/{token} to create an account via password track.
func (c *DansalClient) UseInvitePassword(ctx context.Context, token, email, displayName, password string) error {
	payload := map[string]string{
		"email":        email,
		"display_name": displayName,
		"password":     password,
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/v1/invites/"+token, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return apiErr(resp)
	}
	return nil
}

func (c *DansalClient) VerifyContactRequest(ctx context.Context, token string) error {
	return c.do(ctx, http.MethodPost, "/api/v1/contact-requests/verify", "", tokenBody(token), nil)
}

func (c *DansalClient) SendTelegramMessageToUser(ctx context.Context, userID int, message, token string) error {
	body, _ := json.Marshal(map[string]string{"message": message})
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/users/%d/telegram/message", userID), token, body, nil, http.StatusNoContent)
}

// MatrixLogin exchanges username+password for a token and stores it server-side.
// Returns a human-readable error string on failure, empty string on success.
func (c *DansalClient) MatrixLogin(ctx context.Context, token, homeserver, username, password string) error {
	body, _ := json.Marshal(map[string]string{
		"homeserver": homeserver,
		"username":   username,
		"password":   password,
	})
	return c.do(ctx, http.MethodPost, "/api/v1/admin/matrix-login", token, body, nil)
}

// PasswordPolicy is the instance's password rules (#1739), as /api/v1/info
// reports them. The forms show these rules before submission.
type PasswordPolicy struct {
	MinLength      int  `json:"min_length"`
	MaxLength      int  `json:"max_length"`
	RequireClasses int  `json:"require_classes"`
	CheckBreached  bool `json:"check_breached"`
}

// passwordPolicyState holds the last policy the API reported. Until the first
// info fetch it holds the API defaults, so the forms never show an empty rule.
var passwordPolicyState atomic.Pointer[PasswordPolicy]

func init() {
	p := PasswordPolicy{MinLength: 8, MaxLength: 128, CheckBreached: true}
	passwordPolicyState.Store(&p)
}

func setPasswordPolicy(p PasswordPolicy) { passwordPolicyState.Store(&p) }

func currentPasswordPolicy() PasswordPolicy { return *passwordPolicyState.Load() }

type PendingRegistration struct {
	ID                  int    `json:"id"`
	Email               string `json:"email"`
	Description         string `json:"description,omitempty"`
	RegType             string `json:"reg_type"`
	OrgID               *int   `json:"org_id,omitempty"`
	OrgName             string `json:"org_name,omitempty"`
	OrgDescription      string `json:"org_description,omitempty"`
	OrgWebsite          string `json:"org_website,omitempty"`
	OrgContactEmail     string `json:"org_contact_email,omitempty"`
	VerificationChannel string `json:"verification_channel"`
	Telegram            string `json:"telegram,omitempty"`
	TelegramChatID      string `json:"telegram_chat_id,omitempty"`
	Verified            bool   `json:"verified"`
	HasAuthMethod       bool   `json:"has_auth_method"`
	CreatedAt           string `json:"created_at"`
	ExpiresAt           string `json:"expires_at"`
}

type RegisterReq struct {
	Email           string `json:"email"`
	Description     string `json:"description,omitempty"`
	RegType         string `json:"reg_type"`
	OrgID           *int   `json:"org_id,omitempty"`
	OrgName         string `json:"org_name,omitempty"`
	OrgActorName    string `json:"org_actor_name,omitempty"`
	OrgDescription  string `json:"org_description,omitempty"`
	OrgWebsite      string `json:"org_website,omitempty"`
	OrgContactEmail string `json:"org_contact_email,omitempty"`
	Channel         string `json:"channel"`
	Telegram        string `json:"telegram,omitempty"`
	Phone2          string `json:"phone2,omitempty"`
	// Lang is the language the form was shown in; the API sends the
	// registration emails in it (#1809).
	Lang string `json:"lang,omitempty"`
}

type APIKey struct {
	ID        int    `json:"id"`
	UserID    int    `json:"user_id"`
	Name      string `json:"name"`
	Key       string `json:"key,omitempty"`
	ExpiresAt string `json:"expires_at,omitempty"`
	CreatedAt string `json:"created_at"`
}

func (c *DansalClient) ListPasskeys(ctx context.Context, token string) ([]PasskeyInfo, error) {
	var items []PasskeyInfo
	return items, c.do(ctx, http.MethodGet, "/api/v1/me/webauthn/credentials", token, nil, &items)
}

func (c *DansalClient) ListAPIKeys(ctx context.Context, token string) ([]APIKey, error) {
	var keys []APIKey
	return keys, c.do(ctx, http.MethodGet, "/api/v1/apikeys", token, nil, &keys)
}

func (c *DansalClient) CreateAPIKey(ctx context.Context, token, name, expiresAt string) (*APIKey, error) {
	payload := map[string]any{"name": name}
	if expiresAt != "" {
		payload["expires_at"] = expiresAt
	}
	body, _ := json.Marshal(payload)
	var key APIKey
	return &key, c.do(ctx, http.MethodPost, "/api/v1/apikeys", token, body, &key, http.StatusCreated)
}

func (c *DansalClient) DeleteAPIKey(ctx context.Context, token string, id int) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/apikeys/%d", id), token, nil, nil, http.StatusNoContent)
}

type PublisherCreated struct {
	UserID int    `json:"user_id"`
	Name   string `json:"name"`
	KeyID  int    `json:"key_id"`
	APIKey string `json:"api_key"`
	OrgID  *int   `json:"org_id,omitempty"`
}

func (c *DansalClient) CreatePublisher(ctx context.Context, name string, orgID *int, token string) (*PublisherCreated, error) {
	payload := map[string]any{}
	if name != "" {
		payload["name"] = name
	}
	if orgID != nil {
		payload["org_id"] = *orgID
	}
	body, _ := json.Marshal(payload)
	var pub PublisherCreated
	return &pub, c.do(ctx, http.MethodPost, "/api/v1/publishers", token, body, &pub, http.StatusCreated)
}

func (c *DansalClient) RegeneratePublisherKey(ctx context.Context, publisherID int, token string) (string, int, error) {
	var r struct {
		KeyID  int    `json:"key_id"`
		APIKey string `json:"api_key"`
	}
	if err := c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/publishers/%d/regenerate-key", publisherID), token, nil, &r); err != nil {
		return "", 0, err
	}
	return r.APIKey, r.KeyID, nil
}

// CreatePublisherReconnectInvite (#1190) mints a one-time invite link for an
// existing publisher that, when redeemed, rotates that publisher's API key
// instead of creating a new account — same redemption endpoint/response
// shape as CreatePublisherInvite, so wp-dansal needs no client-side changes
// to consume it.
func (c *DansalClient) CreatePublisherReconnectInvite(ctx context.Context, publisherID int, token string) (InviteLink, error) {
	var link InviteLink
	err := c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/publishers/%d/reconnect-invite", publisherID), token, nil, &link, http.StatusCreated)
	return link, err
}

func (c *DansalClient) DeletePublisher(ctx context.Context, publisherID int, token string) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/publishers/%d", publisherID), token, nil, nil, http.StatusNoContent)
}

// ChangePassword sets the caller's password. The change is authorised by
// oldPassword, or totpCode, or (neither given) a recent non-password login of
// the session (#1888). lang is the language of the notification e-mail.
func (c *DansalClient) ChangePassword(ctx context.Context, oldPassword, newPassword, totpCode, lang, token string) error {
	body, _ := json.Marshal(map[string]string{"old_password": oldPassword, "new_password": newPassword, "totp_code": totpCode, "lang": lang})
	return c.do(ctx, http.MethodPost, "/api/v1/me/password", token, body, nil, http.StatusNoContent)
}

// RemovePassword deletes the caller's password (#2339, explicit remove flag);
// the API refuses it unless a passkey or SSO identity remains.
func (c *DansalClient) RemovePassword(ctx context.Context, oldPassword, totpCode, lang, token string) error {
	body, _ := json.Marshal(map[string]any{"old_password": oldPassword, "totp_code": totpCode, "lang": lang, "remove": true})
	return c.do(ctx, http.MethodPost, "/api/v1/me/password", token, body, nil, http.StatusNoContent)
}

// RevokeOtherSessions signs out every session of the caller but the current
// one (#2339) and returns how many ended.
func (c *DansalClient) RevokeOtherSessions(ctx context.Context, token string) (int, error) {
	var out struct {
		Revoked int `json:"revoked"`
	}
	err := c.do(ctx, http.MethodPost, "/api/v1/sessions/revoke-others", token, nil, &out)
	return out.Revoked, err
}

// Register calls POST /api/v1/register.
// baseURL is the public frontend URL (e.g. https://example.com), passed as X-Base-URL so the
// API can build a correct email verification link pointing to the frontend.
// Returns the raw JSON response (may contain telegram_token).
func (c *DansalClient) Register(ctx context.Context, req RegisterReq, baseURL, bsToken string) (map[string]string, error) {
	body, _ := json.Marshal(req)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/v1/register", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if baseURL != "" {
		httpReq.Header.Set("X-Base-URL", baseURL)
	}
	if bsToken != "" {
		httpReq.Header.Set("X-Board-Session", bsToken)
	}
	c.setInternalHeader(httpReq)
	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		return nil, apiErr(resp)
	}
	var result map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	return result, nil
}

// VerifyRegistrationEmail calls GET /api/v1/register/verify/email/{token}.
// Returns the pending registration id so the caller can set the pending_reg
// cookie and route the user straight into onboarding (#1223), even when the
// link is opened on a different device/browser than the one that submitted
// the form.
func (c *DansalClient) VerifyRegistrationEmail(ctx context.Context, token string) (int, error) {
	var out struct {
		PendingID string `json:"pending_id"`
	}
	if err := c.do(ctx, http.MethodPost, "/api/v1/register/verify/email", "", tokenBody(token), &out); err != nil {
		return 0, err
	}
	id, _ := strconv.Atoi(out.PendingID)
	return id, nil
}

// RegisterSetPassword calls POST /api/v1/register/password. Password-track
// counterpart to the passkey ceremony (#1223): binds a password to a
// verified pending registration, creating its disabled placeholder user.
func (c *DansalClient) RegisterSetPassword(ctx context.Context, pendingID int, verificationToken, displayName, password string) error {
	body, _ := json.Marshal(map[string]any{
		"pending_id":         pendingID,
		"verification_token": verificationToken,
		"display_name":       displayName,
		"password":           password,
	})
	return c.do(ctx, http.MethodPost, "/api/v1/register/password", "", body, nil, http.StatusCreated)
}

// ListPendingRegistrations calls GET /api/v1/pending-registrations.
func (c *DansalClient) ListPendingRegistrations(ctx context.Context, token string) ([]PendingRegistration, error) {
	var regs []PendingRegistration
	return regs, c.do(ctx, http.MethodGet, "/api/v1/pending-registrations", token, nil, &regs)
}

// PendingInvite represents an unused invite link with preset_email (awaiting account setup).
type PendingInvite struct {
	ID          int    `json:"id"`
	Token       string `json:"token"`
	Role        string `json:"role"`
	OrgID       *int   `json:"org_id,omitempty"`
	ExpiresAt   string `json:"expires_at"`
	CreatedAt   string `json:"created_at"`
	PresetEmail string `json:"preset_email"`
}

// ListPendingInvites calls GET /api/v1/pending-invites.
func (c *DansalClient) ListPendingInvites(ctx context.Context, token string) ([]PendingInvite, error) {
	var invites []PendingInvite
	return invites, c.do(ctx, http.MethodGet, "/api/v1/pending-invites", token, nil, &invites)
}

// ResendInvite generates a fresh invite for an existing pending-invite (unused invite with preset_email).
func (c *DansalClient) ResendInvite(ctx context.Context, token string, inviteID int, baseURL string) error {
	path := fmt.Sprintf("/api/v1/pending-invites/%d/resend", inviteID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if baseURL != "" {
		req.Header.Set("X-Base-URL", baseURL)
	}
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return apiErr(resp)
	}
	return nil
}

// ApproveRegistration calls POST /api/v1/pending-registrations/{id}/approve.
func (c *DansalClient) ApproveRegistration(ctx context.Context, token string, id int, role string) error {
	body, _ := json.Marshal(map[string]string{"role": role})
	path := fmt.Sprintf("/api/v1/pending-registrations/%d/approve", id)
	return c.do(ctx, http.MethodPost, path, token, body, nil, http.StatusCreated)
}

// RejectRegistration calls DELETE /api/v1/pending-registrations/{id}.
// reason is required by the API when the registration is verified.
func (c *DansalClient) RejectRegistration(ctx context.Context, token string, id int, reason string) error {
	body, _ := json.Marshal(map[string]string{"reason": reason})
	path := fmt.Sprintf("/api/v1/pending-registrations/%d", id)
	return c.do(ctx, http.MethodDelete, path, token, body, nil, http.StatusNoContent)
}

// GetPendingRegCount returns the scoped count of verified, unactioned pending registrations.
func (c *DansalClient) GetPendingRegCount(ctx context.Context, token string) (int, error) {
	var r struct {
		Count int `json:"count"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/v1/pending-registrations/count", token, nil, &r); err != nil {
		return 0, err
	}
	return r.Count, nil
}

type PendingRegStatus struct {
	ID            int    `json:"id"`
	Verified      bool   `json:"verified"`
	Approved      bool   `json:"approved"`
	Expired       bool   `json:"expired"`
	HasPasskey    bool   `json:"has_passkey"`
	HasAuthMethod bool   `json:"has_auth_method"`
	InviteURL     string `json:"invite_url,omitempty"`
}

func (c *DansalClient) GetRegistrationStatus(ctx context.Context, id int, token string) (*PendingRegStatus, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("%s/api/v1/register/status/%d", c.BaseURL, id), nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		q := req.URL.Query()
		q.Set("token", token)
		req.URL.RawQuery = q.Encode()
	}
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, apiErr(resp)
	}
	var s PendingRegStatus
	return &s, json.NewDecoder(resp.Body).Decode(&s)
}

func (c *DansalClient) ResendRegistration(ctx context.Context, token string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("%s/api/v1/register/resend/%s", c.BaseURL, token), nil)
	if err != nil {
		return err
	}
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return apiErr(resp)
	}
	return nil
}

func (c *DansalClient) CancelRegistration(ctx context.Context, token string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, fmt.Sprintf("%s/api/v1/register/%s", c.BaseURL, token), nil)
	if err != nil {
		return err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return apiErr(resp)
	}
	return nil
}

type TOTPSetupInfo struct {
	Secret string `json:"secret"`
	URI    string `json:"uri"`
}

func (c *DansalClient) TOTPSetup(ctx context.Context, token string) (TOTPSetupInfo, error) {
	var info TOTPSetupInfo
	if err := c.do(ctx, http.MethodGet, "/api/v1/me/totp/setup", token, nil, &info); err != nil {
		return TOTPSetupInfo{}, err
	}
	return info, nil
}

func (c *DansalClient) TOTPConfirm(ctx context.Context, token, code string) error {
	body, _ := json.Marshal(map[string]string{"code": code})
	return c.do(ctx, http.MethodPost, "/api/v1/me/totp/confirm", token, body, nil)
}

func (c *DansalClient) TOTPDisable(ctx context.Context, token, code string) error {
	body, _ := json.Marshal(map[string]string{"code": code})
	return c.do(ctx, http.MethodDelete, "/api/v1/me/totp", token, body, nil)
}
