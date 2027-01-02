package main

import (
	"context"
	"html/template"
	"net/http"
	"strings"
	"sync"
	"time"
)

type webContextKey int

const (
	ctxDashboardAttention webContextKey = 1
	ctxUIVariant          webContextKey = 2
)

type TemplateData struct {
	// DocURL is the dansal-doc base for "how to" links; empty hides them (#1881).
	DocURL string
	// PasswordPolicy drives the password hints and minlength/maxlength (#1739).
	PasswordPolicy PasswordPolicy
	// PublishFlash (#1413): one-time warning after publishing events with an
	// unusual date, read from ?pubmsg= for logged-in users; see base.html.
	PublishFlash []PublishedUnusualEvent
	// PublishBlocked (#2366): publishes refused for an open venue check or
	// duplicate review, from the same ?pubmsg= flash.
	PublishBlocked []PublishBlockedEvent
	Title          string
	Domain         string
	SiteName       string // display name; defaults to Domain when empty
	User           *SessionUser
	Strings        I18nStrings
	LangCode       string
	Languages      []LangOption
	Contact        string
	ImpressumURL   string
	PrivacyURL     string
	GuideURL       string // #2006: /guide when an editor has written the newcomer guide
	TermsURL       string
	Data           any
	BannerHeight   int
	BannerSrcset   template.Srcset // #1343; empty = no variants
	LogoHeight     int
	DarkMode       string // "auto", "light", or "dark"
	SiteNoIndex    bool   // #1940: web.yaml noindex — robots meta on every page
	// SiteKeywords (#1943): the site's keyword spellings in this language
	// (siteKeywords); SiteSynonymsLine is the visible "also known as"
	// sentence built from them. Both empty for a vocabulary without synonyms.
	SiteKeywords           []string
	SiteSynonymsLine       string
	TimeFormat             string // "24h" or "12h"
	DateFormat             string // "de" for DD.MM.YYYY; "" for locale-based
	AppVersion             string
	AppBuildTime           string
	HelpEmail              string // #2201: Config.helpEmail, "" = no "Ask for help" link
	SuggestAvailable       bool
	RegistrationEnabled    bool
	SyndicationEnabled     bool // #1409: gates the org/event syndication admin UI, off by default (untested)
	SessionIdleTimeoutMins int
	PendingRegCount        int // verified pending registrations awaiting action (scoped to caller)
	PendingSuggestionCount int // unpublished events awaiting review (scoped to caller)
	PossibleDuplicateCount int // events flagged as possible duplicates (scoped to caller)
	PendingEditCount       int // published events with a pending suggester edit awaiting review
	NotVerifiedEventCount  int // events with email_verified=0, invisible everywhere until verified/backfilled
	// Attention is the whole scoped review count set (#2369); ReviewQueues
	// and ReviewTotal are the review inbox menu and the "Admin N" badge.
	Attention       DashboardAttention
	ReviewQueues    []ReviewQueueLink
	ReviewTotal     int
	Path            string // current request path, for building "return to this page" links
	CanonicalURL    string // absolute canonical URL: the path, no query — one indexed version per page (#2226)
	HreflangBaseURL string // the path without query, base of the footer language links so ?lang=X?lang=Y never chains (#1089)
	// OGType overrides og:type (#1898); empty means "website". Event pages use "article".
	OGType string
	// OGImageAlt is the og:image:alt text for the page's social image (#1897).
	OGImageAlt string
	// OGLocale is the og:locale value (xx_XX) for the page language; empty omits it (#1898).
	OGLocale               string
	MetaDescription        string // page-specific meta description (falls back to i18n string in template)
	OGImage                string // absolute URL of the primary image for OG/Twitter card
	GoogleSiteVerification string
	BingSiteVerification   string
	BannerAIGenerated      bool
	LogoAIGenerated        bool
	RelayActorURL          string          // absolute ActivityPub actor URL of the relay actor, for a site-wide discovery link (#951)
	Nonce                  string          // per-request CSP nonce; every inline <script> must carry nonce="{{$.Nonce}}" (#1141)
	TileToken              string          // #1269: instance's public tile-proxy token, appended to /tiles/... URLs by base.js's makeTileLayer
	SiteSameAs             []string        // #1296: webmin-configured external profile URLs, emitted as the site-wide WebSite JSON-LD's sameAs
	SitePublisher          *SitePublisher  // #2109: the WebSite JSON-LD's publisher, nil when not configured
	UIVariant              templateVariant // #2283: v1 on the main domain, the ui_variants value on a second domain
	// #2284: v2 frame. WordmarkName/WordmarkTLD split the visitor's (allowlisted)
	// domain at its first dot ("balfolk" + ".today"); CommunityURL/CommunityName feed the footer's
	// "more community on …" line (empty URL hides it).
	WordmarkName  string
	WordmarkTLD   string
	CommunityURL  string
	CommunityName string
}

// attentionCache serves the scoped "needs attention" counts from a short-TTL
// cache keyed by user ID, so the nav badge doesn't block every page render on
// a round-trip to the API. The 10s window matches siteSettingsCache and is
// fine for a badge: admin actions that change the counts are visible within
// a refresh or two (perf #1032).
type attentionCache struct {
	ttl time.Duration
	mu  sync.Mutex
	at  map[int]time.Time
	val map[int]DashboardAttention
}

func newAttentionCache() *attentionCache {
	return &attentionCache{
		ttl: 10 * time.Second,
		at:  make(map[int]time.Time),
		val: make(map[int]DashboardAttention),
	}
}

// get returns the cached attention for userID, ok=false when missing or stale.
func (c *attentionCache) get(userID int) (DashboardAttention, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.at[userID]
	if !ok || time.Since(t) > c.ttl {
		return DashboardAttention{}, false
	}
	return c.val[userID], true
}

func (c *attentionCache) put(userID int, a DashboardAttention) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at[userID] = time.Now()
	c.val[userID] = a
}

// dashboardAttentionMiddleware fetches the scoped "needs attention" counts for
// logged-in admin/user roles and stores them in the request context so tmplData
// can inject them into every rendered page without each handler needing to ask.
// The fetch is served from attentionCache so a slow API stalls at most one
// request per user per 10s window instead of every page render (#1032).
func dashboardAttentionMiddleware(client *DansalClient) func(http.Handler) http.Handler {
	cache := newAttentionCache()
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			su := getSessionUser(r)
			if su != nil && (su.Role == "admin" || su.Role == "user") {
				if att, ok := cache.get(su.ID); ok {
					r = r.WithContext(context.WithValue(r.Context(), ctxDashboardAttention, att))
				} else if att, err := client.GetDashboardAttention(r.Context(), getSessionToken(r)); err == nil {
					cache.put(su.ID, att)
					r = r.WithContext(context.WithValue(r.Context(), ctxDashboardAttention, att))
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// dashAttention returns the request-scoped "needs attention" counts stashed
// by dashboardAttentionMiddleware, or a zero value when unset (public/publisher).
func dashAttention(r *http.Request) DashboardAttention {
	if v, ok := r.Context().Value(ctxDashboardAttention).(DashboardAttention); ok {
		return v
	}
	return DashboardAttention{}
}

// effectiveSiteName resolves the display name shown site-wide: the
// webmin-configured site_settings value, else web.yaml's own SiteName,
// else the bare domain — shared by tmplData and indexHandler (#1298's
// HomeIntro needs it before IndexData is built, ahead of tmplData's own
// TemplateData.SiteName field).
func effectiveSiteName(cfg *Config) string {
	if v := siteCfg.SiteName(); v != "" {
		return v
	}
	if cfg.SiteName != "" {
		return cfg.SiteName
	}
	return cfg.Domain
}

func tmplData(r *http.Request, cfg *Config, i18n *I18n, title string, data any) TemplateData {
	if g, ok := data.(guardedFormData); ok { // #2380
		data = g.withFormTokens(func() string { return issueFormToken(getClientIP(r)) })
	}
	lang := i18n.detectLang(r)
	contact := siteCfg.Contact()
	if contact == "" {
		contact = cfg.pagesContent.ContactText(lang)
	}
	impressumURL := ""
	if siteCfg.ImpressumText(lang) != "" || cfg.pagesContent.ImpressumText(lang) != "" {
		impressumURL = "/impressum"
	}
	privacyURL := ""
	if siteCfg.HasLegalPage("privacy") || LegalMarkdownFileAvailable(cfg.LegalDir, "privacy") {
		privacyURL = "/privacy"
	}
	guideURL := ""
	if siteCfg.HasLegalPage("guide") { // #2006: only once an editor has written it
		guideURL = "/guide"
	}
	termsURL := ""
	if siteCfg.HasLegalPage("terms") || LegalMarkdownFileAvailable(cfg.LegalDir, "terms") {
		termsURL = "/terms"
	}
	isMain := r.URL.Path == "/"
	bannerHeight := cfg.BannerHeightSub
	logoHeight := cfg.LogoHeightSub
	if isMain {
		bannerHeight = cfg.BannerHeightMain
		logoHeight = cfg.LogoHeightMain
	}
	siteName := effectiveSiteName(cfg)
	strs := i18n.Strings(lang)

	// #2226: the canonical is the bare path. Only the frame is translated —
	// event, venue and org texts, titles and the site name are not — so the
	// ?lang= versions were near-duplicates that search engines flagged by the
	// hundred; filter queries (/agenda?location=…) collapse onto the path too.
	// No hreflang alternates either; the footer language links stay for
	// visitors (rel=nofollow). HreflangBaseURL never carries ?lang= so the
	// footer links never chain ?lang=X?lang=Y (#1089).
	// #2283: on a ui_variants domain the canonical points at the same path on
	// the main domain, while the footer language links stay on the domain the
	// visitor is on.
	hreflangBase := cfg.requestBaseURL(r) + r.URL.Path
	canonical := cfg.publicBaseURL() + r.URL.Path
	wmName, wmTLD := wordmarkParts(cfg.requestBaseURL(r))

	var relayActorURL string
	if cfg.RelayActorName != "" {
		relayActorURL = actorURL(cfg, cfg.RelayActorName)
	}

	var bannerSrcsetVal template.Srcset
	if bannerHeight > 0 {
		bannerSrcsetVal = bannerSrcset(cfg.ImagesDir)
	}

	var publishFlash []PublishedUnusualEvent
	var publishBlockedFlash []PublishBlockedEvent
	user := getSessionUser(r)
	if tok := r.URL.Query().Get("pubmsg"); tok != "" && user != nil {
		m := flashTake(tok)
		publishFlash, publishBlockedFlash = m.PublishedUnusual, m.PublishBlocked
	}

	att := dashAttention(r)
	var reviewLinks []ReviewQueueLink
	var reviewN int
	if user != nil && (user.Role == "admin" || user.Role == "user") {
		reviewLinks = reviewQueueLinks(att, user.Role == "admin", "")
		reviewN = reviewTotal(att, user.Role == "admin")
	}
	return TemplateData{
		Attention:        att,
		ReviewQueues:     reviewLinks,
		ReviewTotal:      reviewN,
		DocURL:           strings.TrimRight(cfg.DocURL, "/"),
		PasswordPolicy:   currentPasswordPolicy(),
		PublishFlash:     publishFlash,
		PublishBlocked:   publishBlockedFlash,
		Title:            title,
		Domain:           cfg.Domain,
		SiteName:         siteName,
		User:             user,
		Strings:          strs,
		LangCode:         lang,
		Languages:        i18n.Options(lang),
		Contact:          contact,
		ImpressumURL:     impressumURL,
		PrivacyURL:       privacyURL,
		TermsURL:         termsURL,
		GuideURL:         guideURL,
		Data:             data,
		BannerHeight:     bannerHeight,
		BannerSrcset:     bannerSrcsetVal,
		LogoHeight:       logoHeight,
		DarkMode:         cfg.DarkMode,
		SiteNoIndex:      cfg.NoIndex,
		SiteKeywords:     siteKeywords(lang),
		SiteSynonymsLine: siteSynonymsLine(strs, lang),
		TimeFormat: func() string {
			if tf := siteCfg.TimeFormatSite(); tf != "" {
				return tf
			}
			return cfg.timeFormat()
		}(),
		DateFormat:             siteCfg.DateFormat(),
		AppVersion:             Version,
		AppBuildTime:           BuildTime,
		HelpEmail:              cfg.helpEmail(),
		SuggestAvailable:       suggestAvailable(cfg),
		RegistrationEnabled:    registrationEnabled(cfg),
		SyndicationEnabled:     cfg.EnableSyndication,
		SessionIdleTimeoutMins: cfg.SessionIdleTimeoutMins,
		PendingRegCount:        dashAttention(r).PendingRegistrations,
		PendingSuggestionCount: dashAttention(r).PendingEventSuggestions,
		PossibleDuplicateCount: dashAttention(r).PossibleDuplicates,
		PendingEditCount:       dashAttention(r).PendingEdits,
		NotVerifiedEventCount:  dashAttention(r).NotVerifiedEventCount,
		Path:                   r.URL.Path,
		CanonicalURL:           canonical,
		HreflangBaseURL:        hreflangBase,
		GoogleSiteVerification: cfg.GoogleSiteVerification,
		BingSiteVerification:   cfg.BingSiteVerification,
		OGImage:                "https://" + cfg.Domain + "/banner.avif",
		BannerAIGenerated:      siteCfg.BannerAIGenerated(),
		LogoAIGenerated:        siteCfg.LogoAIGenerated(),
		RelayActorURL:          relayActorURL,
		Nonce:                  nonceFromRequest(r),
		TileToken:              siteCfg.TileToken(),
		SiteSameAs:             siteCfg.SameAs(),
		SitePublisher:          siteCfg.Publisher(),
		UIVariant:              variantForRequest(r),
		WordmarkName:           wmName,
		WordmarkTLD:            wmTLD,
		CommunityURL:           cfg.CommunityURL,
		CommunityName:          communityName(cfg),
	}
}

func suggestAvailable(cfg *Config) bool {
	return cfg.SMTPHost != "" || cfg.SMTPSendmail != "" || cfg.TelegramBotToken != ""
}

// registrationEnabled returns whether self-registration is available.
// It is decoupled from suggestAvailable so instances without SMTP/Telegram
// can still accept passkey-only registrations.
func registrationEnabled(_ *Config) bool {
	return true
}

// geoEvent is the compact event projection used for map markers, both in the
func emailLocal(email string) string {
	if local, _, ok := strings.Cut(email, "@"); ok && local != "" {
		return local
	}
	return email
}

// displayNameOrEmail returns u.DisplayName if non-empty, else the email local part.
func displayNameOrEmail(u UserInfo) string {
	if u.DisplayName != "" {
		return u.DisplayName
	}
	return emailLocal(u.Email)
}

// ogLocaleByLang maps the UI language codes to Open Graph locales (#1898).
var ogLocaleByLang = map[string]string{
	"br": "br_FR", "ca": "ca_ES", "cs": "cs_CZ", "de": "de_DE", "en": "en_GB",
	"es": "es_ES", "fr": "fr_FR", "it": "it_IT", "nl": "nl_NL", "pl": "pl_PL",
	"pt": "pt_PT", "uk": "uk_UA",
}

// ogLocale returns the og:locale value for lang, or "" when lang is unknown.
func ogLocale(lang string) string {
	return ogLocaleByLang[lang]
}
