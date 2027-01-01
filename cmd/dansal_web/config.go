package main

import (
	"flag"
	"fmt"
	"github.com/ademant/dansal/internal/logging"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"golang.org/x/net/publicsuffix"
	"gopkg.in/yaml.v2"
)

// ExternalOverlaySource is one configured "cached, not imported" event
// source for the map (#1220) — e.g. folkbalbende.be.
type ExternalOverlaySource struct {
	Name string `yaml:"name"` // shown in the popup credit, e.g. "folkbalbende.be"
	URL  string `yaml:"url"`
	Type string `yaml:"type"` // a fetch type dansal's preview endpoint understands, e.g. "json"
}

type Config struct {
	Listen    string `yaml:"listen"`
	Domain    string `yaml:"domain"`
	LogLevel  string `yaml:"log_level"` // debug | info (default) | warning | error (#1645)
	BaseURL   string `yaml:"base_url"`  // optional; defaults to https://{domain}
	DansalURL string `yaml:"dansal_url"`

	// UIVariants maps a second domain to the template variant it serves
	// (#2283), e.g. {balfolk.today: v2}. Same data and accounts; canonicals,
	// feeds and ActivityPub stay on Domain.
	UIVariants map[string]string `yaml:"ui_variants"`
	// UIVariantOIDCProviders lists, per ui_variants domain, the OIDC provider
	// IDs whose redirect URI is registered for that domain; others are hidden.
	UIVariantOIDCProviders map[string][]int `yaml:"ui_variant_oidc_providers"`
	// CommunityURL/CommunityName (#2284): the v2 footer's "more community on
	// <name>" link, e.g. a Mastodon/Fediverse instance. Empty URL hides it;
	// empty name shows the URL's host.
	CommunityURL  string `yaml:"community_url"`
	CommunityName string `yaml:"community_name"`
	// DocURL is the base URL of the dansal-doc site that the "how to" links
	// point at (#1881, #1882). Empty hides those links.
	DocURL string `yaml:"doc_url"`

	// InternalSharedSecret is sent as X-Dansal-Internal on every backend call
	// to the dansal API, exempting it from dansal's per-IP rate limiting.
	// Must match server.internal_shared_secret in dansal's config.yaml.
	InternalSharedSecret string `yaml:"internal_shared_secret"`

	// MTLSAdmin enables transparent admin auto-login from nginx-forwarded
	// mTLS client-certificate headers (X-Client-Verified / X-Client-DN), see
	// certAuthMiddleware. OFF by default (#1971): when false, those headers
	// are ignored entirely, so a forged header can never mint a session. Turn
	// it on ONLY together with an nginx setup that (a) sets X-Client-* from
	// $ssl_client_* on a verified-mTLS location, (b) strips them on every
	// public location, and (c) forwards X-Dansal-Internal=<internal_shared_secret>
	// on that mTLS location — the middleware additionally requires that secret.
	MTLSAdmin bool   `yaml:"mtls_admin"`
	DBPath    string `yaml:"db_path"`
	// AdminSocket (#2024) is the dansal API's admin socket, used to hand
	// events from followed fediverse accounts to the import pipeline.
	// Default: derived from DBPath (see defaultAdminSocket).
	AdminSocket string `yaml:"admin_socket"`
	// APOutboxCatchupHours (#2025): how often the outboxes of followed
	// fediverse sources are re-read to fill delivery gaps; 0 = never.
	APOutboxCatchupHours int `yaml:"ap_outbox_catchup_hours"`
	// APAnnounceDays (#2387): the relay boost and tag followers get an
	// event this many days before it starts (org followers at once);
	// 0 = no limit. Default 60.
	APAnnounceDays int `yaml:"ap_announce_days"`
	// EventHashtagPrefix (#2034): every event's fediverse posts carry the
	// hashtag #<prefix>_<short code>; a followed account's photo post with
	// it is offered as the event's image. Letters/digits only; "" = off.
	EventHashtagPrefix string `yaml:"event_hashtag_prefix"`
	PollSecs           int    `yaml:"poll_secs"`
	I18nFile           string `yaml:"i18n_file"`  // optional path to override embedded i18n.yaml
	PagesFile          string `yaml:"pages_file"` // optional path to impressum/contact YAML
	LegalDir           string `yaml:"legal_dir"`  // optional directory for legal markdown files (impressum.md, privacy.md, terms.md, contact.md)
	HelpDir            string `yaml:"help_dir"`   // optional path to per-language help markdown overrides, e.g. /etc/dansal/help

	// NodeInfo metadata (served at /nodeinfo/2.1)
	NodeInfoDescription     string `yaml:"nodeinfo_description"`
	NodeInfoMaintainerName  string `yaml:"nodeinfo_maintainer_name"`
	NodeInfoMaintainerEmail string `yaml:"nodeinfo_maintainer_email"`
	NodeInfoRepository      string `yaml:"nodeinfo_repository"` // defaults to the dansal GitHub repo
	NodeInfoHomepage        string `yaml:"nodeinfo_homepage"`   // software homepage; defaults to nodeinfo_repository (#2245)

	// WebmasterEmail (#2201): where the suggest wizard's "Ask for help" link
	// sends its mail. Empty: nodeinfo_maintainer_email; both empty: no link.
	WebmasterEmail string `yaml:"webmaster_email"`

	// Security contact (served at /.well-known/security.txt per RFC 9116)
	SecurityContact string `yaml:"security_contact"` // mailto: or https: URL
	SecurityPolicy  string `yaml:"security_policy"`  // optional URL to security policy page

	// Federation
	// AuthorizedFetch requires a valid HTTP Signature on all AP GET requests
	// (actor objects, outbox, followers). Discovery endpoints (WebFinger,
	// nodeinfo, host-meta) are never gated — remote servers need them to
	// bootstrap a follow before they can sign anything. Default: true
	// (compliance G12, #1489) — set explicitly to false in web.yaml to
	// restore open (unauthenticated) fetches.
	AuthorizedFetch bool `yaml:"authorized_fetch"`
	// FollowerMaxFailures (#1490, compliance G12): number of consecutive
	// delivery give-up cycles (retryFailedDeliveries exhausting
	// maxDeliveryAttempts for a follower's inbox) before that follower is
	// removed. Default 3. A successful delivery resets the counter.
	FollowerMaxFailures int      `yaml:"follower_max_failures"`
	RelayActorName      string   `yaml:"relay_actor_name"`
	RelayAlsoKnownAs    []string `yaml:"relay_also_known_as"`
	ShowFederatedEvents bool     `yaml:"show_federated_events"`
	// RelayMode (#2010): "broadcast" only sends; incoming Create/Announce/
	// Update of events are acknowledged and dropped. "bidirectional" also
	// stores incoming events, but only from accounts a local actor follows.
	// Empty: bidirectional when show_federated_events is on (the events are
	// shown), else broadcast. See effectiveRelayMode.
	RelayMode string `yaml:"relay_mode"`
	// APEventSoftware / APEventHosts (#2022): recipients whose server runs
	// one of these (NodeInfo software.name, case-insensitive) or whose
	// inbox host is listed get pushes as an Event object instead of a
	// Note. Both empty: Notes only.
	APEventSoftware  []string `yaml:"ap_event_software"`
	APEventHosts     []string `yaml:"ap_event_hosts"`
	RelayDisplayName string   `yaml:"relay_display_name"` // fediverse display name for the relay actor
	RelaySummary     string   `yaml:"relay_summary"`      // fediverse bio/summary for the relay actor
	RelayIconURL     string   `yaml:"relay_icon_url"`     // absolute URL for relay actor avatar (JPEG, ≤400×400)
	RelayImageURL    string   `yaml:"relay_image_url"`    // absolute URL for relay actor banner
	// WebfingerAliases maps common local-part probes (e.g. "admin", "info")
	// that some Fediverse clients try by convention to the actor slug that
	// should actually answer them, e.g. {"admin": "relay"} (issue #947).
	WebfingerAliases map[string]string `yaml:"webfinger_aliases"`

	// TileCacheDir is a disk cache for /tiles/... proxy responses (#1079),
	// avoiding repeat upstream fetches from OSM/CARTO. Defaults to a "tiles"
	// subdirectory next to DBPath if unset — not ImagesDir, since ImagesDir
	// commonly defaults to the shared, non-instance-namespaced
	// /var/lib/dansal-web, which systemd's ProtectSystem=strict +
	// StateDirectory=dansal-web/%i hardening makes read-only; only
	// /var/lib/dansal-web/<instance> (where DBPath lives) is writable.
	TileCacheDir string `yaml:"tile_cache_dir"`

	// TileCacheMaxIdleDays (#2047): the daily tile cache sweep deletes tiles
	// not served for this many days. 0 = default 180; negative disables it.
	// TileCacheMaxMB optionally caps the cache size; when over, the least
	// recently served tiles go first. 0 = no cap.
	TileCacheMaxIdleDays int `yaml:"tile_cache_max_idle_days"`
	TileCacheMaxMB       int `yaml:"tile_cache_max_mb"`

	// Layout
	ImagesDir        string `yaml:"images_dir"`         // directory for logo.svg, banner.svg, favicon.svg
	BannerHeightMain int    `yaml:"banner_height_main"` // px; 0 = hidden
	BannerHeightSub  int    `yaml:"banner_height_sub"`  // px; 0 = hidden (default)
	LogoHeightMain   int    `yaml:"logo_height_main"`   // px in nav on main page
	LogoHeightSub    int    `yaml:"logo_height_sub"`    // px in nav on sub pages
	DarkMode         string `yaml:"dark_mode"`          // "auto" (default), "light", "dark"

	// NoIndex (#1940) keeps a whole instance (dev, test) out of search
	// indexes: X-Robots-Tag + robots meta on every page, empty sitemaps,
	// no IndexNow pings. robots.txt stays crawlable on purpose, so crawlers
	// refetch already-indexed pages and see the noindex.
	NoIndex    bool   `yaml:"noindex"`
	TimeFormat string `yaml:"time_format"` // "24h" (default), "12h"

	// External event overlay (opt-in, #1220): live map pins sourced from
	// external sites (e.g. folkbalbende.be), fetched periodically via
	// dansal's own POST /api/v1/events/preview endpoint — reusing its
	// parser + dedup logic (findExistingEvent) rather than a bespoke
	// fetch/dedup path — and cached in memory. Never written to dansal's
	// DB. Off by default (ExternalOverlaySources empty): folkbalbende only
	// covers Belgium, so this isn't a sensible default for every instance.
	ExternalOverlaySources  []ExternalOverlaySource `yaml:"external_overlay_sources"`
	ExternalOverlayAPIKey   string                  `yaml:"external_overlay_api_key"`   // dansal API key (admin-scoped, see POST /api/v1/apikeys) sent as the Bearer token
	ExternalOverlayPollMins int                     `yaml:"external_overlay_poll_mins"` // default 30
	// ExternalCalendars (#2392): calendars abroad, listed (not imported)
	// on the home page per country; fetched daily with the overlay's API
	// key. Empty = no section.
	ExternalCalendars []ExternalCalendar `yaml:"external_calendars"`

	// EnableSyndication (#1409) gates the multi-platform syndication admin UI
	// (org-level platform config, per-event "syndicate to X" buttons) and its
	// 4 proxy routes in admin_syndication.go. Off by default (Go zero value)
	// since the feature hasn't been tested end-to-end yet — set to true to
	// opt in once it has been for a given instance.
	EnableSyndication bool `yaml:"enable_syndication"`

	pagesContent *PagesContent
	configPath   string // path from which config was loaded; used for reload

	// Telegram
	TelegramWebhookSecret string `yaml:"telegram_webhook_secret"`
	TelegramBotToken      string `yaml:"telegram_bot_token"` // used only to gate suggest feature

	// SMTP — mirrors API config; used only to determine suggest hint text
	SMTPHost     string `yaml:"smtp_host"`
	SMTPSendmail string `yaml:"smtp_sendmail"`

	// Rate limiting for auth endpoints
	LoginMaxFailures   int `yaml:"login_max_failures"`    // max bad login attempts before block; default 5
	LoginWindowMins    int `yaml:"login_window_mins"`     // sliding window for login failures; default 10
	AuthRateLimit      int `yaml:"auth_rate_limit"`       // max requests per window for register/magic/verify; default 10
	AuthRateWindowMins int `yaml:"auth_rate_window_mins"` // window in minutes; default 10
	MinSubmitSecs      int `yaml:"min_submit_secs"`       // minimum seconds between form load and submit; 0 disables; default 3

	// Rate limiting for public form endpoints (booking, board, suggest)
	PublicRateLimit           int `yaml:"public_rate_limit"`            // max requests per window; default 10
	PublicRateWindowMins      int `yaml:"public_rate_window_mins"`      // window in minutes; default 10
	PublicThrottleForgetHours int `yaml:"public_throttle_forget_hours"` // forget inactive entries after N hours; default 1

	// Rate limiting for GET /search/results
	SearchRateLimit      int `yaml:"search_rate_limit"`       // max requests per window per IP; default 60
	SearchRateWindowMins int `yaml:"search_rate_window_mins"` // window in minutes; default 1

	// Rate limiting for GET /search/geocode (per-IP; the Nominatim call itself
	// is additionally paced globally regardless of IP, see geocodeMinInterval)
	GeocodeRateLimit      int `yaml:"geocode_rate_limit"`       // max requests per window per IP; default 20
	GeocodeRateWindowMins int `yaml:"geocode_rate_window_mins"` // window in minutes; default 5

	// Form token anti-bot protection
	FormTokenMaxAgeMins      int  `yaml:"form_token_max_age_mins"`       // non-login token validity window in minutes; default 5
	FormTokenLoginMaxAgeMins int  `yaml:"form_token_login_max_age_mins"` // login-form token validity in minutes; default 10
	FormTokenCleanupMins     int  `yaml:"form_token_cleanup_mins"`       // cleanup interval; default 5
	FormTokenBindIP          bool `yaml:"form_token_bind_ip"`            // bind token to client IP; default false
	FormTokenCap             int  `yaml:"form_token_cap"`                // max outstanding tokens; 0 = no cap; default 500

	// GET-side token-issuance rate limit (applied to page-render handlers that issue tokens)
	TokenRateLimit      int `yaml:"token_rate_limit"`       // max GET-token-issuances per window per IP; default 30
	TokenRateWindowMins int `yaml:"token_rate_window_mins"` // window in minutes; default 1

	// Email send-rate adaptive backpressure
	EmailRateWindowSecs int `yaml:"email_rate_window_secs"` // sliding window in seconds; default 10
	EmailRateSoftLimit  int `yaml:"email_rate_soft_limit"`  // sends/window before adding 500ms GET delay; default 5
	EmailRateHardLimit  int `yaml:"email_rate_hard_limit"`  // sends/window before hard-reject; default 10

	// HTTP server timeouts
	ReadHeaderTimeoutSecs int `yaml:"read_header_timeout_secs"`
	ReadTimeoutSecs       int `yaml:"read_timeout_secs"`
	WriteTimeoutSecs      int `yaml:"write_timeout_secs"`
	IdleTimeoutSecs       int `yaml:"idle_timeout_secs"`

	// FetchRunTimeoutSecs bounds the web->API call for "run this fetch
	// source now" (#1395) -- longer than the shared fastCallTimeout (15s,
	// dansal.go) since fetching a slow-but-legitimate external feed can
	// take close to the API's own 30s allowance. Deliberately below 30:
	// WriteTimeoutSecs above is also 30s and is enforced independently by
	// net/http regardless of this value, so a call that actually took the
	// full 30s would risk the server's own write deadline killing the
	// connection first (a broken pipe instead of a clean timeout response).
	FetchRunTimeoutSecs int `yaml:"fetch_run_timeout_secs"`

	// Session management
	SessionIdleTimeoutMins int `yaml:"session_idle_timeout_mins"` // 0 = disabled; shown as client-side warning

	// Per-user rate limiting for authorized POST endpoints
	UserRateLimitGlobal int            `yaml:"user_rate_limit_global"` // max POST requests/minute per user; default 100
	UserRateLimits      map[string]int `yaml:"user_rate_limits"`       // endpoint-specific limits; default 15/minute each (create/edit actions default to 10–20)

	// Loaded from web.yaml; overridden via admin site-config page (stored in web.db).
	SiteName string `yaml:"site_name"`

	// GoogleSiteVerification, if set, is rendered as a meta verification tag in <head>.
	GoogleSiteVerification string `yaml:"google_site_verification"`
	// BingSiteVerification, if set, is rendered as a meta verification tag in <head>.
	BingSiteVerification string `yaml:"bing_site_verification"`

	// DataRetentionDays (#1440, compliance gap G3) is how long geocode_cache
	// rows (visitor search query text) are kept before the hourly sweep
	// deletes them — previously only enforced as a read-time staleness check
	// (getGeocodeCache), so stale rows never actually left the table. Default 90.
	DataRetentionDays int `yaml:"data_retention_days"`

	// iCal feed windowing (#1590). ICalFeedWindowDays is the default window for
	// every .ics feed (0 = no window). ICalMaxDays and ICalMaxCount bound the
	// ?days= and ?count= request parameters; unset means 3650 and 1000.
	ICalFeedWindowDays int `yaml:"ical_feed_window_days"`
	ICalMaxDays        int `yaml:"ical_max_days"`
	ICalMaxCount       int `yaml:"ical_max_count"`
}

// tileCacheMaxIdle is TileCacheMaxIdleDays as a duration: 0 means the
// default of 180 days, a negative value disables the idle sweep (returns 0).
func (c *Config) tileCacheMaxIdle() time.Duration {
	days := c.TileCacheMaxIdleDays
	switch {
	case days < 0:
		return 0
	case days == 0:
		days = 180
	}
	return time.Duration(days) * 24 * time.Hour
}

// dataRetentionDuration is DataRetentionDays as a time.Duration, defaulting
// to 90 days for a zero-value Config (e.g. hand-built in tests) rather than
// requiring every caller to repeat the fallback.
func (c *Config) dataRetentionDuration() time.Duration {
	days := c.DataRetentionDays
	if days <= 0 {
		days = 90
	}
	return time.Duration(days) * 24 * time.Hour
}

var impressumLangs = []string{"de", "br", "ca", "cs", "en", "es", "fr", "it", "nl", "pl", "pt", "uk"}
var legalPageLangs = []string{"de", "br", "ca", "cs", "en", "es", "fr", "it", "nl", "pl", "pt", "uk"}

// defaultTileCacheDir derives the default tile cache location from DBPath's
// directory rather than ImagesDir — see the TileCacheDir field comment.
// Falls back to a relative "tiles" dir if DBPath is also unset (e.g. a
// hand-built Config in tests).
func defaultTileCacheDir(cfg *Config) string {
	if cfg.DBPath == "" {
		return "tiles"
	}
	return filepath.Join(filepath.Dir(cfg.DBPath), "tiles")
}

// defaultAdminSocket derives the API's admin socket from the web DB path:
// /var/lib/dansal-web/<instance>/web.db → /var/lib/dansal/<instance>/dansal.sock,
// otherwise the single-instance default /var/lib/dansal/dansal.sock.
func defaultAdminSocket(dbPath string) string {
	dir := filepath.Dir(dbPath)
	if filepath.Dir(dir) == "/var/lib/dansal-web" {
		return filepath.Join("/var/lib/dansal", filepath.Base(dir), "dansal.sock")
	}
	return "/var/lib/dansal/dansal.sock"
}

// publicBaseURL returns the canonical public URL of the web app.
func (cfg *Config) publicBaseURL() string {
	if cfg.BaseURL != "" {
		return strings.TrimRight(cfg.BaseURL, "/")
	}
	return "https://" + cfg.Domain
}

// normalizeHost lower-cases a host and drops a port and a trailing dot.
func normalizeHost(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
}

// allowedDomains lists the main domain first, then the ui_variants domains
// sorted, normalized and deduplicated.
func (cfg *Config) allowedDomains() []string {
	hosts := make([]string, 0, len(cfg.UIVariants))
	for h := range cfg.UIVariants {
		hosts = append(hosts, h)
	}
	sort.Strings(hosts)
	hosts = append([]string{cfg.Domain}, hosts...)
	seen := map[string]bool{}
	var out []string
	for _, h := range hosts {
		n := normalizeHost(h)
		if n != "" && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

// uiVariantForHost returns the template variant for a request host: the
// ui_variants value for a listed second domain, v1 for the main domain and
// for any unlisted host.
func (cfg *Config) uiVariantForHost(host string) templateVariant {
	h := normalizeHost(host)
	if h == normalizeHost(cfg.Domain) {
		return variantV1
	}
	if v, ok := cfg.UIVariants[h]; ok {
		return templateVariant(v)
	}
	return variantV1
}

// requestBaseURL is the base for links the visitor follows back to this
// site (magic links, verification mails, OIDC redirect URIs): the request's
// domain when it is a ui_variants domain, else publicBaseURL. Never a raw Host
// header. Absolute URLs for feeds, ActivityPub and canonicals stay on
// publicBaseURL.
func (cfg *Config) requestBaseURL(r *http.Request) string {
	h := normalizeHost(r.Host)
	if h != normalizeHost(cfg.Domain) {
		if _, ok := cfg.UIVariants[h]; ok {
			return "https://" + h
		}
	}
	return cfg.publicBaseURL()
}

// validateUIVariants checks and normalizes ui_variants and
// ui_variant_oidc_providers.
func (cfg *Config) validateUIVariants() error {
	variants := map[string]string{}
	for host, v := range cfg.UIVariants {
		h := normalizeHost(host)
		if h == "" || strings.ContainsAny(h, " /:@\\") || !strings.Contains(h, ".") {
			return fmt.Errorf("ui_variants: invalid host %q", host)
		}
		if v != string(variantV1) && v != string(variantV2) && v != string(variantPage) {
			return fmt.Errorf("ui_variants: %s: unknown variant %q (use v1, v2 or page)", host, v)
		}
		variants[h] = v
	}
	providers := map[string][]int{}
	for host, ids := range cfg.UIVariantOIDCProviders {
		h := normalizeHost(host)
		v, ok := variants[h]
		if !ok {
			return fmt.Errorf("ui_variant_oidc_providers: host %q is not in ui_variants", host)
		}
		if templateVariant(v) == variantPage {
			return fmt.Errorf("ui_variant_oidc_providers: host %q is a page variant, which has no login", host)
		}
		providers[h] = ids
	}
	cfg.UIVariants = variants
	cfg.UIVariantOIDCProviders = providers
	// #2333: browsers honour at most 5 distinct eTLD+1 labels in
	// /.well-known/webauthn; origins past that cannot use passkeys.
	if n := len(relatedOriginLabels(cfg.webauthnOrigins())); n > maxRelatedOriginLabels {
		logging.Warnf("ui_variants: %d distinct site labels for passkey related origins; browsers accept only %d, passkeys may fail on the others", n, maxRelatedOriginLabels)
	}
	return nil
}

// maxRelatedOriginLabels is the browsers' limit of distinct eTLD+1 labels
// in a WebAuthn related-origins list (WebAuthn Level 3).
const maxRelatedOriginLabels = 5

// loginHosts are the domains where users can sign in (#2334): the main
// domain first, then every ui_variants domain except "page" ones (those
// redirect everything but "/" to the main domain, so they have no login),
// sorted. The single source for OIDC/Mastodon callbacks and passkey
// related origins.
func (cfg *Config) loginHosts() []string {
	out := []string{normalizeHost(cfg.Domain)}
	hosts := make([]string, 0, len(cfg.UIVariants))
	for h, v := range cfg.UIVariants {
		if templateVariant(v) == variantPage || normalizeHost(h) == out[0] {
			continue
		}
		hosts = append(hosts, normalizeHost(h))
	}
	sort.Strings(hosts)
	return append(out, hosts...)
}

// loginBaseURLs are loginHosts as base URLs: publicBaseURL for the main
// domain, https:// for the others.
func (cfg *Config) loginBaseURLs() []string {
	hosts := cfg.loginHosts()
	out := []string{strings.TrimRight(cfg.publicBaseURL(), "/")}
	for _, h := range hosts[1:] {
		out = append(out, "https://"+h)
	}
	return out
}

// webauthnOrigins lists the origins that may use the main domain's passkeys
// (#2333): the login domains (#2334).
func (cfg *Config) webauthnOrigins() []string { return cfg.loginBaseURLs() }

// relatedOriginLabels returns the distinct eTLD+1 labels of origins
// ("balfolk.jetzt" and "balfolk.today" are both "balfolk").
func relatedOriginLabels(origins []string) map[string]bool {
	labels := map[string]bool{}
	for _, o := range origins {
		u, err := url.Parse(o)
		if err != nil || u.Hostname() == "" {
			continue
		}
		site, err := publicsuffix.EffectiveTLDPlusOne(u.Hostname())
		if err != nil {
			site = u.Hostname()
		}
		labels[strings.SplitN(site, ".", 2)[0]] = true
	}
	return labels
}

// oidcProviderAllowed reports whether providerID may be used on the
// request's domain: always on the main domain, on a ui_variants domain only
// when listed in ui_variant_oidc_providers (its redirect URI must be
// registered with the provider).
func (cfg *Config) oidcProviderAllowed(r *http.Request, providerID int) bool {
	if cfg.uiVariantForHost(r.Host) == variantV1 {
		return true
	}
	for _, id := range cfg.UIVariantOIDCProviders[normalizeHost(r.Host)] {
		if id == providerID {
			return true
		}
	}
	return false
}

// filterOIDCProviders drops the providers not allowed on the request's
// domain (see oidcProviderAllowed).
func (cfg *Config) filterOIDCProviders(r *http.Request, providers []OIDCProvider) []OIDCProvider {
	if cfg.uiVariantForHost(r.Host) == variantV1 {
		return providers
	}
	out := make([]OIDCProvider, 0, len(providers))
	for _, p := range providers {
		if cfg.oidcProviderAllowed(r, p.ID) {
			out = append(out, p)
		}
	}
	return out
}

func loadConfig() *Config {
	cfg := &Config{
		Listen:                    "127.0.0.1:8080",
		DBPath:                    "web.db",
		PollSecs:                  300,
		APOutboxCatchupHours:      24,
		APAnnounceDays:            60,
		EventHashtagPrefix:        "dansal",
		ExternalOverlayPollMins:   30,
		ImagesDir:                 "/var/lib/dansal-web",
		BannerHeightMain:          200,
		BannerHeightSub:           0,
		LogoHeightMain:            48,
		LogoHeightSub:             32,
		DarkMode:                  "auto",
		LoginMaxFailures:          5,
		LoginWindowMins:           10,
		AuthRateLimit:             10,
		AuthRateWindowMins:        10,
		MinSubmitSecs:             3,
		RelayActorName:            "relay",
		PublicRateLimit:           10,
		PublicRateWindowMins:      10,
		PublicThrottleForgetHours: 1,
		SearchRateLimit:           60,
		SearchRateWindowMins:      1,
		GeocodeRateLimit:          20,
		GeocodeRateWindowMins:     5,
		FormTokenMaxAgeMins:       30,
		FormTokenLoginMaxAgeMins:  10,
		FormTokenCleanupMins:      5,
		FormTokenCap:              500,
		TokenRateLimit:            30,
		TokenRateWindowMins:       1,
		EmailRateWindowSecs:       10,
		EmailRateSoftLimit:        5,
		EmailRateHardLimit:        10,
		UserRateLimitGlobal:       100,
		ReadHeaderTimeoutSecs:     5,
		ReadTimeoutSecs:           10,
		WriteTimeoutSecs:          30,
		IdleTimeoutSecs:           60,
		FetchRunTimeoutSecs:       25,
		DataRetentionDays:         90,
		ICalMaxDays:               defaultICalMaxDays,
		ICalMaxCount:              defaultICalMaxCount,
		AuthorizedFetch:           true,
		FollowerMaxFailures:       3,
	}

	configPath := ""
	flag.StringVar(&configPath, "config", "", "path to YAML config file")
	flag.Parse()
	if configPath == "" && flag.NArg() > 0 {
		configPath = flag.Arg(0)
	}

	if configPath != "" {
		data, err := os.ReadFile(configPath)
		if err != nil {
			log.Fatalf("read config: %v", err)
		}
		if err := yaml.Unmarshal(data, cfg); err != nil {
			log.Fatalf("parse config: %v", err)
		}
	}

	applyWebEnvOverrides(cfg)

	if err := cfg.validateICalWindow(); err != nil {
		log.Fatalf("iCal feed window: %v", err)
	}
	if m := cfg.RelayMode; m != "" && m != relayModeBroadcast && m != relayModeBidirectional {
		log.Fatalf("relay_mode must be %q or %q, got %q", relayModeBroadcast, relayModeBidirectional, m)
	}
	if cfg.Domain == "" {
		log.Fatal("domain is required (set via config file or DANSAL_WEB_DOMAIN / DANSAL_DOMAIN env var)")
	}
	if cfg.DansalURL == "" {
		log.Fatal("dansal_url is required (set via config file or DANSAL_WEB_DANSAL_URL / DANSAL_URL env var)")
	}
	if err := cfg.validateUIVariants(); err != nil {
		log.Fatal(err)
	}
	if cfg.TileCacheDir == "" {
		cfg.TileCacheDir = defaultTileCacheDir(cfg)
	}
	if cfg.AdminSocket == "" {
		cfg.AdminSocket = defaultAdminSocket(cfg.DBPath)
	}

	cfg.configPath = configPath
	return cfg
}

// applyWebEnvOverrides overlays environment variables onto cfg, allowing
// container deployments to inject per-environment values without editing YAML.
func applyWebEnvOverrides(cfg *Config) {
	if v := os.Getenv("DANSAL_WEB_LISTEN"); v != "" {
		cfg.Listen = v
	}
	if v := os.Getenv("DANSAL_WEB_INTERNAL_SHARED_SECRET"); v != "" {
		cfg.InternalSharedSecret = v
	}
	if v := os.Getenv("DANSAL_WEB_BASE_URL"); v != "" {
		cfg.BaseURL = v
	}
	// DANSAL_WEB_DOMAIN and legacy DANSAL_DOMAIN are both accepted.
	if v := os.Getenv("DANSAL_WEB_DOMAIN"); v != "" {
		cfg.Domain = v
	} else if v := os.Getenv("DANSAL_DOMAIN"); v != "" {
		cfg.Domain = v
	}
	// DANSAL_WEB_DANSAL_URL and legacy DANSAL_URL are both accepted.
	if v := os.Getenv("DANSAL_WEB_DANSAL_URL"); v != "" {
		cfg.DansalURL = v
	} else if v := os.Getenv("DANSAL_URL"); v != "" {
		cfg.DansalURL = v
	}
}

func (c *Config) timeFormat() string {
	if c.TimeFormat == "12h" {
		return "12h"
	}
	return "24h"
}

// reloadConfig re-reads the YAML file at path and applies DB overrides.
// Returns nil on any error so the caller can keep the current config.
func reloadConfig(path string) *Config {
	cfg := &Config{
		Listen:                    "127.0.0.1:8080",
		DBPath:                    "web.db",
		PollSecs:                  300,
		APOutboxCatchupHours:      24,
		APAnnounceDays:            60,
		EventHashtagPrefix:        "dansal",
		ExternalOverlayPollMins:   30,
		ImagesDir:                 "/var/lib/dansal-web",
		BannerHeightMain:          200,
		BannerHeightSub:           0,
		LogoHeightMain:            48,
		LogoHeightSub:             32,
		DarkMode:                  "auto",
		LoginMaxFailures:          5,
		LoginWindowMins:           10,
		AuthRateLimit:             10,
		AuthRateWindowMins:        10,
		MinSubmitSecs:             3,
		RelayActorName:            "relay",
		PublicRateLimit:           10,
		PublicRateWindowMins:      10,
		PublicThrottleForgetHours: 1,
		SearchRateLimit:           60,
		SearchRateWindowMins:      1,
		GeocodeRateLimit:          20,
		GeocodeRateWindowMins:     5,
		FormTokenMaxAgeMins:       30,
		FormTokenLoginMaxAgeMins:  10,
		FormTokenCleanupMins:      5,
		FormTokenCap:              500,
		TokenRateLimit:            30,
		TokenRateWindowMins:       1,
		EmailRateWindowSecs:       10,
		EmailRateSoftLimit:        5,
		EmailRateHardLimit:        10,
		UserRateLimitGlobal:       100,
		ReadHeaderTimeoutSecs:     5,
		ReadTimeoutSecs:           10,
		WriteTimeoutSecs:          30,
		IdleTimeoutSecs:           60,
		FetchRunTimeoutSecs:       25,
		DataRetentionDays:         90,
		ICalMaxDays:               defaultICalMaxDays,
		ICalMaxCount:              defaultICalMaxCount,
		AuthorizedFetch:           true,
		FollowerMaxFailures:       3,
	}
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			logging.Errorf("reload: read %s: %v", path, err)
			return nil
		}
		if err := yaml.Unmarshal(data, cfg); err != nil {
			logging.Errorf("reload: parse %s: %v", path, err)
			return nil
		}
	}
	applyWebEnvOverrides(cfg)
	if cfg.Domain == "" || cfg.DansalURL == "" {
		logging.Warnf("reload: domain and dansal_url are required; keeping current config")
		return nil
	}
	if err := cfg.validateUIVariants(); err != nil {
		logging.Errorf("reload: %v; keeping current config", err)
		return nil
	}
	if cfg.TileCacheDir == "" {
		cfg.TileCacheDir = defaultTileCacheDir(cfg)
	}
	if cfg.AdminSocket == "" {
		cfg.AdminSocket = defaultAdminSocket(cfg.DBPath) // #2024
	}
	cfg.pagesContent = loadPagesContent(cfg.PagesFile)
	cfg.configPath = path
	return cfg
}

// helpEmail is the address for visitors stuck in a form (#2201):
// webmaster_email, else nodeinfo_maintainer_email, else "" (no help link).
func (c *Config) helpEmail() string {
	if e := strings.TrimSpace(c.WebmasterEmail); e != "" {
		return e
	}
	return strings.TrimSpace(c.NodeInfoMaintainerEmail)
}
