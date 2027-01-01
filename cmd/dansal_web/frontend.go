package main

import (
	"compress/gzip"
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"github.com/ademant/dansal/internal/logging"
	"html"
	"html/template"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"weak"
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

type IndexData struct {
	Events          []Event
	TotalEvents     int // true server-side count; may exceed len(Events) when the API's pagination cap truncated the result
	OrgMap          map[int]Organization
	TagMap          map[string]Tag
	FederatedEvents []FederatedEvent
	Dances          []Dance
	HolidayDates    template.JS // JSON array of "YYYY-MM-DD" strings
	// ExternalOverlayJSON (#1220) is the cached external map overlay (see
	// external_overlay.go) as a JSON array of geoEvent-shaped pins with
	// Ext=true — "[]" when the feature isn't configured, never empty/unset,
	// so index.html's JSON.parse of it always succeeds.
	ExternalOverlayJSON template.JS
	// HomeIntro (#1298) is the webmin-editable introduction shown in the
	// header's info dialog, already resolved to the current page language,
	// with "%s" filled in with the site name and rendered from Markdown
	// (#1991, HomeIntroHTML) — index-page-only (unlike TemplateData's
	// site-wide fields), since it has no relevance to any other page.
	HomeIntro template.HTML
	// Collections (#2043): show_on_home collections with upcoming events,
	// in their sort order.
	Collections []Collection
	// Abroad (#2392): calendars abroad per country, not imported; nil = no
	// section.
	Abroad []AbroadCountry
}

type EventData struct {
	Event             Event
	DanceLinks        []DanceLink // #2230: dance styles with their public pages
	Org               *Organization
	OrgSlug           string
	TagMap            map[string]Tag
	ContactPosts      []ContactPost
	CanManageBoard    bool
	BoardPosted       bool
	BoardTelegramURL  string
	BoardContacted    bool
	BoardContactTgURL string
	BoardError        string
	BoardErrorMsg     string // detailed message from the API, when available (#973); falls back to BoardError's i18n key otherwise
	BoardErrorID      string // error_id to quote when reporting the problem (#985)
	BoardErrorField   string // #2217: the refused post field, marked in the form
	BoardErrorCode    string
	BookingOK         bool
	BookingError      string
	BookingErrorMsg   string
	BookingErrorID    string
	UserOrgs          []Organization
	// GeoToken (#1314) gates the public geocode-search proxy used by the
	// board-post form's location search — a stateless HMAC'd timestamp
	// (newFormToken/validGeoToken, formguard.go), distinct from the form's
	// one-time token: that one is consumed by the real board-post submission,
	// but a visitor can fire several location lookups first, so its token
	// must not be invalidated by being used.
	GeoToken string
	// FediBoosts/FediLikes (#2041): fediverse boosts and favourites of the
	// event's post; counts only.
	FediBoosts int
	FediLikes  int
	PrevEvent  *Event
	NextEvent  *Event
	// NextDate (#2228): the date to go to from a past event's page.
	NextDate *Event
	// Board session prefill (#1047): populated from dsw_board cookie when valid.
	BoardSessionEmail    string
	BoardSessionNickname string
	// SeriesImageURL and SeriesImageAIGenerated carry the series banner for OGImage,
	// JSON-LD fallback, and hero display when the event has no own image (#1072).
	SeriesImageURL         string
	SeriesImageAIGenerated bool
	// TimetableHistory (#1176) is the timetable's change journal, newest
	// first; empty when the event has no timetable or no saves yet.
	TimetableHistory []TimetableHistoryEntry
	// DefaultDescription (#1290) is the auto-composed description used when
	// Event.Description is empty — from the event's type (tags), its
	// dances' own descriptions, and its pricing. "" when Event.Description
	// is already set, or when nothing could be composed (untagged event, no
	// dances, no pricing). event.html uses this same value for both the
	// JSON-LD description and the visible "Description" section, so a
	// crawler and a human visitor always see identical text.
	DefaultDescription string
	// OrgUpcomingCount/VenueUpcomingCount/ShowOrgUpcoming/ShowVenueUpcoming
	// (#1469): "N upcoming events by this organiser/venue" hints shown on a
	// past event's page, visitors included. Only ever populated when the
	// event has actually ended (loadEventPageData skips the fetch
	// entirely otherwise). ShowVenueUpcoming is false when the venue's
	// upcoming events are exactly the organiser's.
	OrgUpcomingCount   int
	VenueUpcomingCount int
	ShowOrgUpcoming    bool
	ShowVenueUpcoming  bool
	// NoIndex (#1934): the event started more than staleEventMonths ago, so
	// the page carries noindex,follow (meta tag + X-Robots-Tag header).
	NoIndex bool
	// OrgFallback (#1936): city-level Place for the JSON-LD of an event
	// without a location; nil when not safe (see orgFallbackPlace).
	OrgFallback *OrgFallbackPlace
}

type OrgData struct {
	Org             Organization
	UpcomingEvents  []Event
	PastEvents      []Event
	AllEvents       []Event
	Musicians       []Musician
	Slug            string
	Handle          string
	FollowerCount   int
	RecurringSeries []SeriesCadenceEntry
	// Follows (#2024): fediverse accounts this org follows as event
	// sources, accepted follows only.
	Follows []APFollowLink
}

// SeriesCadenceEntry is one row in an org page's "recurring events" section
// (#1185): title/cadence/next-occurrence for one series, derived from the
// org's already-loaded upcoming events rather than a separate series API
// call. This is what makes "cadence set AND at least one published event"
// hold by construction — upcoming is already published-only (GetAllEventsByOrg
// requests is_published=true) and by definition in the future, so a series
// only appears here when both conditions are actually true right now.
type SeriesCadenceEntry struct {
	SeriesID     int
	Title        string
	Cadence      string
	NextEventID  int
	NextStart    string
	LocationName string
}

// recurringSeriesFromEvents derives the distinct list of series to show in
// an org page's recurring-events section from that org's upcoming events,
// which are chronologically ordered (GetEvents/GetAllEventsByOrg both sort
// "e.start_time ASC" server-side) — so the first event seen for a given
// series_id is its soonest upcoming occurrence.
func recurringSeriesFromEvents(events []Event) []SeriesCadenceEntry {
	seen := make(map[int]bool)
	var out []SeriesCadenceEntry
	for _, e := range events {
		if e.SeriesID == nil || e.SeriesCadence == "" || seen[*e.SeriesID] {
			continue
		}
		seen[*e.SeriesID] = true
		locName := ""
		if e.Location != nil {
			switch {
			case e.Location.ShortName != "":
				locName = e.Location.ShortName
			case e.Location.Location != "":
				locName = e.Location.Location
			default:
				locName = e.Location.Town
			}
		}
		out = append(out, SeriesCadenceEntry{
			SeriesID: *e.SeriesID, Title: e.Title, Cadence: e.SeriesCadence,
			NextEventID: e.ID, NextStart: e.StartTime, LocationName: locName,
		})
	}
	return out
}

type LocationPageData struct {
	Location        Location
	Events          []Event // upcoming
	PastEvents      []Event // #1437: most recent past events at this location, newest first
	PastEventsTotal int     // #1437: total past events ever held here (X-Total-Count), for the trust-signal count
	NearbyHint      *NearbyHint
}

// NearbyHint is the venue page's "no upcoming events here, but N within
// X km" fallback (#1436) — nil unless the venue has no upcoming events, has
// coordinates, and at least one radius around it has >=1 event in the next
// locationNearbyMonths.
type NearbyHint struct {
	Count     int
	RadiusKm  int
	SearchURL string
}

// locationPastEventsLimit caps the venue page's "recent past events" teaser
// (#1437) — a short list, not a full history.
const locationPastEventsLimit = 5

// locationNearbyMonths is the lookahead window the nearby-radius fallback
// (#1436) checks for events — matches the proposal's "next 3 months".
const locationNearbyMonths = 3

// nearbyHint computes the "no upcoming events here, but N within X km"
// fallback (#1436) around (lat, lon) — nil unless at least one radius has
// >=1 published event in the next locationNearbyMonths. label is the town
// or venue name shown on the /search deep link this builds. Shared by
// locationHandler (venue pages) and cityHubHandler (#1506 — town pages with
// no upcoming events).
func nearbyHint(ctx context.Context, client *DansalClient, lat, lon float64, label string) *NearbyHint {
	from := time.Now().Format("2006-01-02")
	to := time.Now().AddDate(0, locationNearbyMonths, 0).Format("2006-01-02")
	nc, err := client.GetNearbyCounts(ctx, lat, lon, from, to)
	if err != nil {
		logging.Errorf("nearbyHint(%s): could not load nearby counts: %v", label, err)
		return nil
	}
	for _, radius := range nc.RadiiKm {
		if n := nc.Counts[strconv.Itoa(radius)]; n >= 1 {
			qs := url.Values{
				"lat":    {strconv.FormatFloat(lat, 'f', -1, 64)},
				"lng":    {strconv.FormatFloat(lon, 'f', -1, 64)},
				"radius": {strconv.Itoa(radius)},
				"from":   {from},
				"to":     {to},
				"label":  {label},
			}
			return &NearbyHint{Count: n, RadiusKm: radius, SearchURL: "/search?" + qs.Encode()}
		}
	}
	return nil
}

type OrgListItem struct {
	Org  Organization
	Slug string
	// FutureEventCount is the org's published upcoming events (#1954); the
	// tile hides the chip at 0.
	FutureEventCount int
	LocationCount    int
	FirstTown        string
}

type OrgMapPin struct {
	Lat     float64 `json:"lat"`
	Lng     float64 `json:"lng"`
	OrgName string  `json:"org"`
	OrgSlug string  `json:"slug"`
	LocName string  `json:"loc"`
}

type OrgsListData struct {
	Items   []OrgListItem
	MapPins []OrgMapPin
}

//go:embed templates
var templateFS embed.FS

//go:embed static/favicon.svg
var faviconSVG []byte

//go:embed static/logo.avif
var logoAVIF []byte

//go:embed static/banner.avif
var bannerAVIF []byte

//go:embed static/ai-badge.svg
var aiBadgeDefault []byte

//go:embed static/qrcode.min.js
var qrcodeJS []byte

//go:embed static/display.js
var displayJS []byte

//go:embed static/base.js
var baseJS []byte

// Shared and event-page stylesheets (#1901), linked from base.html and
// event.html with a ?v= cache-buster instead of being inlined per response.
//
//go:embed static/base.css
var baseCSS []byte

//go:embed static/event.css
var eventCSS []byte

// Vendored Leaflet/leaflet.markercluster (#1329): the exact same pinned
// bytes previously loaded from unpkg.com in ~15 templates -- verified
// byte-identical against each script/link tag's existing SRI hash before
// vendoring, so this is pure self-hosting, not a version change. Directory
// layout mirrors each package's own dist/ layout (images/ alongside
// leaflet.css) so leaflet.css's relative `url(images/layers.png)` etc.
// resolve correctly without rewriting the CSS.
//
//go:embed static/leaflet/leaflet.js
var leafletJS []byte

//go:embed static/leaflet/leaflet.css
var leafletCSS []byte

//go:embed static/leaflet/images/marker-icon.png
var leafletMarkerIcon []byte

//go:embed static/leaflet/images/marker-icon-2x.png
var leafletMarkerIcon2x []byte

//go:embed static/leaflet/images/marker-shadow.png
var leafletMarkerShadow []byte

//go:embed static/leaflet/images/layers.png
var leafletLayersIcon []byte

//go:embed static/leaflet/images/layers-2x.png
var leafletLayersIcon2x []byte

//go:embed static/leaflet.markercluster/leaflet.markercluster.js
var markerclusterJS []byte

//go:embed static/leaflet.markercluster/MarkerCluster.Default.css
var markerclusterCSS []byte

// Vendored flatpickr (#1448, compliance G11): the exact same pinned bytes
// previously loaded from unpkg.com in embed_calendar.html -- verified
// byte-identical against the existing SRI hashes (embed.go's
// fpLocaleSRI/the template's integrity= attributes) before vendoring, so
// this is pure self-hosting, not a version change.
//
//go:embed static/flatpickr/flatpickr.js
var flatpickrJS []byte

//go:embed static/flatpickr/flatpickr.css
var flatpickrCSS []byte

//go:embed static/flatpickr/l10n
var flatpickrLocalesFS embed.FS

func suggestAvailable(cfg *Config) bool {
	return cfg.SMTPHost != "" || cfg.SMTPSendmail != "" || cfg.TelegramBotToken != ""
}

// registrationEnabled returns whether self-registration is available.
// It is decoupled from suggestAvailable so instances without SMTP/Telegram
// can still accept passkey-only registrations.
func registrationEnabled(_ *Config) bool {
	return true
}

func svgHandler(data []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Vary", "Accept-Encoding")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.Header().Set("Content-Type", "image/svg+xml")
		// For embedded SVG fallback, prefer gzip when client accepts it and
		// Save-Data isn't set. Serve on-the-fly gzip to avoid shipping a separate
		// precompressed asset in the repo.
		if !saveDataOn(r) && strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			w.Header().Set("Content-Encoding", "gzip")
			gw := gzip.NewWriter(w)
			defer gw.Close()
			gw.Write(data)
			return
		}
		w.Write(data)
	}
}

func dynamicSVGHandler(imagesDir, key string, fallback []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data := findSiteAssetOnDisk(imagesDir, key)
		if len(data) == 0 {
			data = fallback
		}
		mime := detectAssetMIME(data)
		if mime == "" {
			mime = "image/svg+xml"
		}
		w.Header().Set("Content-Type", mime)
		w.Header().Set("Cache-Control", "public, max-age=3600")
		// #2000: a content ETag, so after the hour a re-check is a 304, and
		// a newly uploaded asset still gets a new tag.
		writeWithETag(w, r, data)
	}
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

// geoEvent is the compact event projection used for map markers, both in the
// initial page's #events-geo script tag and the /api/events-more incremental fetch.
// Excludes fields the map doesn't need (geohash, osm_id, notes_md, aliases, contact_*, etc).
type geoEvent struct {
	ID        int     `json:"id"`
	Title     string  `json:"t"`
	Start     string  `json:"s"`
	End       string  `json:"e,omitempty"`
	Location  string  `json:"loc,omitempty"`
	ShortName string  `json:"sn,omitempty"`
	Town      string  `json:"town,omitempty"`
	Country   string  `json:"c,omitempty"`
	Lat       float64 `json:"lat"`
	Lng       float64 `json:"lng"`
	URL       string  `json:"url,omitempty"`
	// Tags is the event's raw tag slug list (#1173) — index.html's JS
	// derives per-home-group flags from this against HOME_GROUPS[i].members
	// itself, rather than dansal_web precomputing a fixed Ball/Workshop/
	// Festival/Session/Concert set of booleans for a vocabulary that's no
	// longer fixed. WorkshopDifficulty stays a dedicated field: it's not a
	// tag, it's a separate per-event attribute the "workshop" home-group's
	// badge happens to also show a sub-badge for.
	Tags               []string `json:"tags,omitempty"`
	WorkshopDifficulty string   `json:"wd,omitempty"`
	Cancelled          bool     `json:"x,omitempty"`
	Availability       string   `json:"av,omitempty"`
	BookingEnabled     bool     `json:"book,omitempty"`
	Fee                string   `json:"fee,omitempty"` // "free"|"donation"|"paid"|""
	Food               string   `json:"food,omitempty"`
	Drink              string   `json:"drink,omitempty"`
	Wheelchair         bool     `json:"wc,omitempty"`
	HearingLoop        bool     `json:"hl,omitempty"`
	// Hybrid (#2044): "mixed" for an event that is also online. Online-only
	// events have no pin at all.
	Hybrid string `json:"on,omitempty"`
	// Ext/Src (#1220): set only for the external map overlay (see
	// external_overlay.go) — a live pin sourced from a third-party site
	// (e.g. folkbalbende.be), never a dansal event. index.html's JS uses
	// Ext to give the pin a distinct icon, credit Src in the popup, and
	// link out via URL instead of /events/{id}. Both are omitted (false/
	// empty) for every normal dansal event.
	Ext bool   `json:"ext,omitempty"`
	Src string `json:"src,omitempty"`
}

// eventsToGeo projects events to geoEvent, skipping any without coordinates.
func eventsToGeo(events []Event) []geoEvent {
	var geo []geoEvent
	for _, e := range events {
		if e.Location == nil || e.Location.Latitude == nil || e.Location.Longitude == nil || (*e.Location.Latitude == 0 && *e.Location.Longitude == 0) {
			continue
		}
		if onlineOnly(e) {
			continue // #2044: no place to pin
		}
		lat := *e.Location.Latitude
		lng := *e.Location.Longitude
		fee := ""
		if e.Pricing != nil {
			switch e.Pricing.Type {
			case "free":
				fee = "free"
			case "donation":
				fee = "donation"
			case "single", "multiple":
				fee = "paid"
			}
		}
		end := ""
		if t, err := time.Parse(time.RFC3339, e.EndTime); err == nil {
			end = t.Format("2006-01-02")
		}
		// Merge location + event attributes for accessibility flags (event overrides location).
		merged := map[string]bool{}
		if e.Location != nil {
			for k, v := range e.Location.Attributes {
				merged[k] = v
			}
		}
		for k, v := range e.Attributes {
			merged[k] = v
		}
		var locName, locShortName, locTown, locCountry string
		if l := e.Location; l != nil {
			locName, locShortName, locTown, locCountry = l.Location, l.ShortName, l.Town, l.Country
		}
		var hybrid string
		if e.AttendanceMode == "mixed" {
			hybrid = "mixed"
		}
		geo = append(geo, geoEvent{
			Hybrid: hybrid,
			ID:     e.ID, Title: e.Title, Start: e.StartTime, End: end,
			Location: locName, ShortName: locShortName, Town: locTown, Country: locCountry,
			Lat: lat, Lng: lng, URL: e.URL,
			Tags: e.Tags, WorkshopDifficulty: e.WorkshopDifficulty,
			Cancelled: e.IsCancelled, Availability: e.Availability,
			BookingEnabled: e.BookingEnabled,
			Fee:            fee, Food: e.Food, Drink: e.Drink,
			Wheelchair: merged["wheelchair"], HearingLoop: merged["hearing_loop"],
		})
	}
	return geo
}

// fetchAndRenderEventRows fetches events via fetchEvents (run concurrently with
// the org/tag lookups needed to render them) and renders each one as an
// "event-row" <tr> through tmpl, so any handler producing incremental event
// batches (cmd/dansal_web/events_more.go, search.go) renders identically to the
// page's initial server-rendered rows.
func fetchAndRenderEventRows(r *http.Request, tmpl *template.Template, i18n *I18n, client *DansalClient, fetchEvents func() ([]Event, error)) ([]Event, string, error) {
	var events []Event
	var orgs []Organization
	var tagMap map[string]Tag
	err := fetchParallel(
		func() error { var err error; events, err = fetchEvents(); return err },
		func() error { var err error; orgs, err = client.GetOrganizations(r.Context()); return err },
		func() error { var err error; tagMap, err = client.GetTagMap(r.Context()); return err },
	)
	if err != nil {
		return nil, "", err
	}

	orgMap := orgMapByID(orgs)
	strs := i18n.Strings(i18n.detectLang(r))

	var rowsHTML strings.Builder
	for _, e := range events {
		tmpl.ExecuteTemplate(&rowsHTML, "event-row", map[string]any{
			"Event": e, "OrgMap": orgMap, "TagMap": tagMap, "Strings": strs, "LangCode": i18n.detectLang(r), // LangCode: v2 rows (#2285)
		})
	}
	return events, rowsHTML.String(), nil
}

// tmplFuncMap is the merged template function map, assembled from per-domain
// fragments in templatefuncs_*.go (time, location, tags, chat, misc) so the
// literal no longer dominates frontend.go (#1031).
var tmplFuncMap = func() template.FuncMap {
	m := template.FuncMap{}
	for _, part := range []template.FuncMap{tmplFuncsTime, tmplFuncsLocation, tmplFuncsTags, tmplFuncsChat, tmplFuncsMisc} {
		for k, v := range part {
			// #1518: a name reused across two templatefuncs_*.go fragments
			// would otherwise have the second silently win, hiding a
			// collision behind whichever slice order happens to iterate
			// last. Panicking at init time catches it at build/test time
			// (this var initializer runs as soon as the package loads, so
			// any `go test ./cmd/dansal_web/...` run exercises it) rather
			// than at some unrelated page render.
			if _, dup := m[k]; dup {
				panic("tmplFuncMap: duplicate template func name " + k)
			}
			m[k] = v
		}
	}
	return m
}()

type templateFamily string

const (
	familyPages templateFamily = "pages"
	familyEmbed templateFamily = "embed"
)

type templateVariant string

const (
	variantV1 templateVariant = "v1"
	variantV2 templateVariant = "v2"
	// variantPage (#2314) is the lean event list for a second domain
	// (balfolk.page): only "/" is served, every other path redirects to the
	// main domain (pageVariantGuard).
	variantPage templateVariant = "page"
)

var templateVariantDirs = map[templateFamily]map[templateVariant]string{
	familyPages: {variantV1: "templates/v1", variantV2: "templates/v2", variantPage: "templates/page"},
	familyEmbed: {variantV1: "templates/embed"},
}

// templateSharedFiles lists the files parsed before each page of a family and
// variant, in order. A v2 page (#2284) parses the v1 shared partials first and
// then v2/base.html, whose "base" replaces v1's; the v1 partials
// (nav-links, event-attr-icons, …) stay available to v2 pages. Pages a
// variant lacks fall back to v1 (resolvePage).
var templateSharedFiles = map[templateFamily]map[templateVariant][]string{
	familyPages: {
		variantV1:   {"templates/v1/base.html", "templates/v1/partials_admin_event_rows.html", "templates/v1/partials_event.html", "templates/v1/partials_login.html", "templates/v1/partials_register.html", "templates/v1/partials_search.html", "templates/v1/partials_suggest.html", "templates/v1/partials_forms.html"},
		variantV2:   {"templates/v1/base.html", "templates/v1/partials_admin_event_rows.html", "templates/v1/partials_event.html", "templates/v1/partials_login.html", "templates/v1/partials_register.html", "templates/v1/partials_search.html", "templates/v1/partials_suggest.html", "templates/v1/partials_forms.html", "templates/v2/base.html", "templates/v2/partials_v2.html"},
		variantPage: {"templates/page/base.html"},
	},
	familyEmbed: {variantV1: {"templates/embed/embed_tokens.html"}},
}

func withUIVariant(r *http.Request, variant templateVariant) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), ctxUIVariant, variant))
}

func uiVariantMiddleware(cfg *Config) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, withUIVariant(r, cfg.uiVariantForHost(r.Host)))
		})
	}
}

func variantForRequest(r *http.Request) templateVariant {
	if v, ok := r.Context().Value(ctxUIVariant).(templateVariant); ok {
		return v
	}
	return variantV1
}

func (t *Templates) pageTemplate(r *http.Request, family templateFamily, page string) *template.Template {
	return t.resolvePage(variantForRequest(r), family, page)
}

// page is pageTemplate for the pages family: the request's variant of a
// page (#2284), else the v1 page.
func (t *Templates) page(r *http.Request, name string) *template.Template {
	return t.pageTemplate(r, familyPages, name)
}

func (t *Templates) resolvePage(variant templateVariant, family templateFamily, page string) *template.Template {
	if tpl := t.variantSets[variant][family][page]; tpl != nil {
		return tpl
	}
	return t.variantSets[variantV1][family][page]
}

func loadVariantSet(family templateFamily, variant templateVariant) map[string]*template.Template {
	dir := templateVariantDirs[family][variant]
	entries, err := fs.ReadDir(templateFS, dir)
	if err != nil {
		log.Fatalf("read %s templates in %s: %v", family, dir, err)
	}
	shared := templateSharedFiles[family][variant]
	set := map[string]*template.Template{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".html") {
			continue
		}
		page := strings.TrimSuffix(name, ".html")
		switch family {
		case familyPages:
			if name == "base.html" || strings.HasPrefix(name, "partials_") {
				continue
			}
			files := append(append([]string{}, shared...), dir+"/"+name)
			t, err := template.New("base").Funcs(tmplFuncMap).ParseFS(templateFS, files...)
			if err != nil {
				log.Fatalf("load template %s/%s: %v", dir, name, err)
			}
			set[page] = t
		case familyEmbed:
			if name == "embed_tokens.html" {
				continue
			}
			files := append([]string{dir + "/" + name}, shared...)
			t, err := template.New(name).Funcs(tmplFuncMap).ParseFS(templateFS, files...)
			if err != nil {
				log.Fatalf("load embed template %s/%s: %v", dir, name, err)
			}
			named := t.Lookup(name)
			if named == nil {
				log.Fatalf("load embed template %s/%s: no template named %q", dir, name, name)
			}
			set[page] = named
		}
	}
	if family == familyPages && variant == variantV2 {
		addV2AdminPages(set)
	}
	return set
}

// v2AdminShared is what a v1 admin page is parsed with in the v2 variant
// (#2368): the v1 partials, v2/base.html for its icons and logo, the v2
// partials, and last the v2 admin frame, whose "base" replaces both others.
var v2AdminShared = append(append([]string{}, templateSharedFiles[familyPages][variantV1]...),
	"templates/v2/base.html", "templates/v2/partials_v2.html", "templates/v2/partials_admin.html")

// addV2AdminPages adds every v1 admin_*.html page the v2 directory lacks to
// the v2 set, framed by templates/v2/partials_admin.html (#2368): the page's
// content block, scripts and handler stay the v1 ones, only the frame and
// the styling (static/v2/admin.css) change.
func addV2AdminPages(set map[string]*template.Template) {
	dir := templateVariantDirs[familyPages][variantV1]
	entries, err := fs.ReadDir(templateFS, dir)
	if err != nil {
		log.Fatalf("read %s: %v", dir, err)
	}
	for _, e := range entries {
		name := e.Name()
		page := strings.TrimSuffix(name, ".html")
		if e.IsDir() || !strings.HasPrefix(name, "admin_") || !strings.HasSuffix(name, ".html") || set[page] != nil {
			continue
		}
		files := append(append([]string{}, v2AdminShared...), dir+"/"+name)
		t, err := template.New("base").Funcs(tmplFuncMap).ParseFS(templateFS, files...)
		if err != nil {
			log.Fatalf("load v2 admin template %s: %v", name, err)
		}
		set[page] = t
	}
}

type Templates struct {
	variantSets               map[templateVariant]map[templateFamily]map[string]*template.Template
	index                     *template.Template
	search                    *template.Template
	event                     *template.Template
	org                       *template.Template
	location                  *template.Template
	login                     *template.Template
	settings                  *template.Template
	verify                    *template.Template
	bookingVerify             *template.Template
	confirmLink               *template.Template
	checkin                   *template.Template
	adminUsers                *template.Template
	adminBookings             *template.Template
	adminOrgs                 *template.Template
	adminOrgEdit              *template.Template
	adminOrgMerge             *template.Template
	adminFetchurls            *template.Template
	adminFetchurlNew          *template.Template
	adminFetchurlEdit         *template.Template
	adminLocations            *template.Template
	adminLocationsMaintenance *template.Template
	adminLocationEdit         *template.Template
	musicians                 *template.Template
	musician                  *template.Template
	tag                       *template.Template
	tagsIndex                 *template.Template
	dances                    *template.Template // #2230
	dance                     *template.Template
	cities                    *template.Template
	city                      *template.Template
	collection                *template.Template
	adminCollections          *template.Template
	adminCollectionEdit       *template.Template
	adminMusicians            *template.Template
	adminMusicianEdit         *template.Template
	instructors               *template.Template
	instructor                *template.Template
	adminInstructors          *template.Template
	adminInstructorEdit       *template.Template
	adminEvents               *template.Template
	adminEventsMaintenance    *template.Template
	adminEventForm            *template.Template
	adminDuplicate            *template.Template
	adminRemoteImages         *template.Template // #2034
	adminReview               *template.Template // #2369
	adminEventsImport         *template.Template
	adminTemplates            *template.Template
	adminTemplateAssign       *template.Template
	adminDances               *template.Template
	adminCategoryMappings     *template.Template
	adminOIDCProviders        *template.Template
	adminInfo                 *template.Template
	adminStats                *template.Template
	impressum                 *template.Template
	watchlist                 *template.Template
	offline                   *template.Template
	agenda                    *template.Template
	orgs                      *template.Template
	suggestEvent              *template.Template
	suggestDone               *template.Template
	suggestVerified           *template.Template
	suggestLink               *template.Template
	suggestFetch              *template.Template
	suggestFetchDone          *template.Template
	invite                    *template.Template
	register                  *template.Template
	registerDone              *template.Template
	registerVerified          *template.Template
	adminRegistrations        *template.Template
	adminFetchurlSuggestions  *template.Template
	adminManagement           *template.Template
	adminRecentChanges        *template.Template
	help                      *template.Template
	contactManage             *template.Template
	board                     *template.Template
	adminSeries               *template.Template
	adminSeriesNew            *template.Template
	adminSeriesEdit           *template.Template
	adminEnrich               *template.Template
	adminOrgDashboard         *template.Template
	adminLocationDashboard    *template.Template
	adminInstructorDashboard  *template.Template
	adminMusicianDashboard    *template.Template
	adminTimetable            *template.Template
	adminEventDescription     *template.Template
	seriesToken               *template.Template
	embedEvents               *template.Template
	display                   *template.Template // #2035
	timetablePrint            *template.Template // #2104
	embedEvent                *template.Template
	embedTimetable            *template.Template
	embedOrg                  *template.Template
	embedNext                 *template.Template
	embedMonth                *template.Template // #2172
	embedCalendar             *template.Template
	embedLocations            *template.Template
	dashboard                 *template.Template
	festivals                 *template.Template
	errorPage                 *template.Template
}

func loadTemplates() *Templates {
	sets := map[templateVariant]map[templateFamily]map[string]*template.Template{}
	for family, variants := range templateVariantDirs {
		for variant := range variants {
			if sets[variant] == nil {
				sets[variant] = map[templateFamily]map[string]*template.Template{}
			}
			sets[variant][family] = loadVariantSet(family, variant)
		}
	}
	pages := sets[variantV1][familyPages]
	embeds := sets[variantV1][familyEmbed]
	load := func(page string) *template.Template {
		t := pages[page]
		if t == nil {
			log.Fatalf("load template %s: no template in %s", page, templateVariantDirs[familyPages][variantV1])
		}
		return t
	}
	loadEmbed := func(page string) *template.Template {
		t := embeds[page]
		if t == nil {
			log.Fatalf("load embed template %s: no template in %s", page, templateVariantDirs[familyEmbed][variantV1])
		}
		return t
	}
	t := &Templates{
		variantSets:               sets,
		index:                     load("index"),
		search:                    load("search"),
		event:                     load("event"),
		org:                       load("org"),
		location:                  load("location"),
		login:                     load("login"),
		settings:                  load("settings"),
		verify:                    load("verify"),
		bookingVerify:             load("booking_verify"),
		confirmLink:               load("confirm_link"),
		checkin:                   load("checkin"),
		adminUsers:                load("admin_users"),
		adminBookings:             load("admin_bookings"),
		adminOrgs:                 load("admin_orgs"),
		adminOrgEdit:              load("admin_org_edit"),
		adminOrgMerge:             load("admin_org_merge"),
		adminFetchurls:            load("admin_fetchurls"),
		adminFetchurlNew:          load("admin_fetchurl_new"),
		adminFetchurlEdit:         load("admin_fetchurl_edit"),
		adminLocations:            load("admin_locations"),
		adminLocationsMaintenance: load("admin_locations_maintenance"),
		adminLocationEdit:         load("admin_location_edit"),
		musicians:                 load("musicians"),
		musician:                  load("musician"),
		tag:                       load("tag"),
		tagsIndex:                 load("tags"),
		dances:                    load("dances"),
		dance:                     load("dance"),
		cities:                    load("cities"),
		city:                      load("city"),
		collection:                load("collection"),
		adminCollections:          load("admin_collections"),
		adminCollectionEdit:       load("admin_collection_edit"),
		adminMusicians:            load("admin_musicians"),
		adminMusicianEdit:         load("admin_musician_edit"),
		instructors:               load("instructors"),
		instructor:                load("instructor"),
		adminInstructors:          load("admin_instructors"),
		adminInstructorEdit:       load("admin_instructor_edit"),
		adminEvents:               load("admin_events"),
		adminEventsMaintenance:    load("admin_events_maintenance"),
		adminEventForm:            load("admin_event_form"),
		adminDuplicate:            load("admin_duplicate"),
		adminRemoteImages:         load("admin_remote_images"),
		adminReview:               load("admin_review"),
		adminEventsImport:         load("admin_events_import"),
		adminTemplates:            load("admin_templates"),
		adminTemplateAssign:       load("admin_template_assign"),
		adminDances:               load("admin_dances"),
		adminCategoryMappings:     load("admin_category_mappings"),
		adminOIDCProviders:        load("admin_oidc_providers"),
		adminInfo:                 load("admin_info"),
		adminStats:                load("admin_stats"),
		impressum:                 load("impressum"),
		watchlist:                 load("watchlist"),
		offline:                   load("offline"),
		agenda:                    load("agenda"),
		orgs:                      load("orgs"),
		suggestEvent:              load("events_suggest"),
		suggestDone:               load("events_suggest_done"),
		suggestVerified:           load("events_suggest_verified"),
		suggestLink:               load("events_suggest_link"),
		suggestFetch:              load("fetchurl_suggest"),
		suggestFetchDone:          load("fetchurl_suggest_done"),
		invite:                    load("invite"),
		register:                  load("register"),
		registerDone:              load("register_done"),
		registerVerified:          load("register_verified"),
		adminRegistrations:        load("admin_registrations"),
		adminFetchurlSuggestions:  load("admin_fetchurl_suggestions"),
		adminManagement:           load("admin_management"),
		adminRecentChanges:        load("admin_recent_changes"),
		help:                      load("help"),
		contactManage:             load("contact_manage"),
		board:                     load("board"),
		adminSeries:               load("admin_series"),
		adminSeriesNew:            load("admin_series_new"),
		adminSeriesEdit:           load("admin_series_edit"),
		adminEnrich:               load("admin_enrich"),
		adminOrgDashboard:         load("admin_org_dashboard"),
		adminLocationDashboard:    load("admin_location_dashboard"),
		adminInstructorDashboard:  load("admin_instructor_dashboard"),
		adminMusicianDashboard:    load("admin_musician_dashboard"),
		adminTimetable:            load("admin_timetable"),
		adminEventDescription:     load("admin_event_description"),
		seriesToken:               load("series_token"),
		embedEvents:               loadEmbed("embed_events"),
		display:                   loadEmbed("display"),
		timetablePrint:            loadEmbed("timetable_print"),
		embedEvent:                loadEmbed("embed_event"),
		embedTimetable:            loadEmbed("embed_timetable"),
		embedOrg:                  loadEmbed("embed_org"),
		embedNext:                 loadEmbed("embed_next"),
		embedMonth:                loadEmbed("embed_month"),
		embedCalendar:             loadEmbed("embed_calendar"),
		embedLocations:            loadEmbed("embed_locations"),
		dashboard:                 load("dashboard"),
		festivals:                 load("festivals"),
		errorPage:                 load("error"),
	}
	for family, set := range sets[variantV1] {
		for page, tpl := range set {
			vs := map[templateVariant]*template.Template{}
			for v := range sets {
				if v != variantV1 && sets[v][family][page] != nil {
					vs[v] = sets[v][family][page]
				}
			}
			if len(vs) == 0 {
				continue
			}
			key := weak.Make(tpl)
			variantRegistry.Store(key, vs)
			runtime.AddCleanup(tpl, func(k weak.Pointer[template.Template]) { variantRegistry.Delete(k) }, key)
		}
	}
	return t
}

// variantRegistry maps every loaded v1 page template that has a version in
// another ui variant to those versions, so renderTemplate can serve the
// request's variant of a page a handler picked as tmpls.<page>
// (#2319–#2331) without each handler calling tmpls.page. The key is weak and
// the entry is dropped with its v1 template (tests load templates many
// times); the entry holds only the variant templates, never the key.
var variantRegistry sync.Map // weak.Pointer[template.Template] → map[templateVariant]*template.Template

// variantTemplate returns the variant's version of a v1 page template, or
// tmpl itself (v1 request, unknown template, page the variant lacks).
func variantTemplate(tmpl *template.Template, variant templateVariant) *template.Template {
	if variant == "" || variant == variantV1 {
		return tmpl
	}
	e, ok := variantRegistry.Load(weak.Make(tmpl))
	if !ok {
		return tmpl
	}
	if v := e.(map[templateVariant]*template.Template)[variant]; v != nil {
		return v
	}
	return tmpl
}

func federatedEventHandler(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		rows, err := db.QueryContext(r.Context(),
			"SELECT url FROM federated_events WHERE id = ? AND NOT EXISTS (SELECT 1 FROM remote_instances ri WHERE ri.blocked = 1 AND federated_events.actor_id LIKE 'https://' || ri.host || '/%')", id)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer rows.Close()
		if !rows.Next() {
			http.NotFound(w, r)
			return
		}
		var eventURL string
		if err := rows.Scan(&eventURL); err != nil {
			logHTTPError(w, r, err, "could not read federated event URL", http.StatusInternalServerError)
			return
		}
		// Defense-in-depth (#1000): apObjectToFederatedEvent already drops
		// unsafe URLs at ingest, but re-validate here too in case a row was
		// written before that check existed.
		if eventURL == "" || validateAPURL(eventURL) != nil {
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, eventURL, http.StatusFound)
	}
}

// legacyGancioRedirect 301s an unsupported Gancio-era URL pattern to target.
// dansal's IDs/slugs don't correspond 1:1 to Gancio's (different DB), so we
// can't resolve these to a specific equivalent page — a permanent redirect
// to the closest generic target still transfers SEO signal, unlike letting
// the request silently fall through to "/" with a 200 (issue #823).
func legacyGancioRedirect(target string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target, http.StatusMovedPermanently)
	}
}

// legacyGancioGone is used for old Gancio routes whose identifiers belonged to
// a different database and therefore cannot be mapped reliably. A permanent
// redirect to the homepage is a crawler soft-404 and sends visitors somewhere
// unrelated; 410 lets both clients stop retrying the dead URL (#1433).
// Only /media/ still uses it; page routes go through legacyGoneHandler,
// which adds suggestions for browsers (#1661).
func legacyGancioGone(w http.ResponseWriter, r *http.Request) {
	htmlError(w, r, http.StatusGone)
}

func indexHandler(cfg *Config, tmpls *Templates, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		if variantForRequest(r) == variantPage { // #2314
			pageIndex(w, r, cfg, tmpls, client, i18n)
			return
		}
		// #1943: the OpenSearch box sends /?town={searchTerms}; a term that
		// is a tag spelling ("Folkbal", "bal trad") rather than a town leads
		// to that tag's events.
		if slug, ok := searchTermTag(r.Context(), client, r.URL.Query().Get("town")); ok {
			http.Redirect(w, r, "/tags/"+slug, http.StatusFound)
			return
		}
		var events []Event
		var orgs []Organization
		var dances []Dance
		var tagMap map[string]Tag
		var collections []Collection
		err := fetchParallel(
			func() error { var err error; events, err = client.GetHomeEvents(r.Context()); return err }, // #2147
			func() error { collections = homeCollections(r.Context(), client); return nil },
			func() error {
				var err error
				orgs, err = client.GetOrganizations(r.Context())
				if err != nil {
					logging.Errorf("index: could not load organizations: %v", err)
				}
				return nil
			},
			func() error {
				var err error
				dances, err = client.GetDances(r.Context())
				if err != nil {
					logging.Errorf("index: could not load dances: %v", err)
				}
				return nil
			},
			func() error {
				var err error
				tagMap, err = client.GetTagMap(r.Context())
				if err != nil {
					logging.Errorf("index: could not load tag map: %v", err)
				}
				return nil
			},
		)
		if err != nil {
			logHTTPError(w, r, err, "could not load events", http.StatusBadGateway)
			return
		}
		orgMap := orgMapByID(orgs)
		var fedEvents []FederatedEvent
		if cfg.ShowFederatedEvents {
			fedEvents, err = listFederatedEvents(db)
			if err != nil {
				logHTTPError(w, r, err, "could not load federated events", http.StatusBadGateway)
				return
			}
		}
		// #1890: the home page title leads with "Balfolk"; the <h1> keeps
		// events_title.
		title := i18n.T(r, "home_title")
		// Count unique towns from loaded events for the meta description (#1720).
		towns := make(map[string]bool)
		for _, ev := range events {
			if ev.Location != nil && ev.Location.Town != "" {
				towns[ev.Location.Town] = true
			}
		}
		td := tmplData(r, cfg, i18n, title, IndexData{})
		td.MetaDescription = i18n.Strings(i18n.detectLang(r)).TF("meta_desc_index", client.EventsTotal(), len(towns))
		holidayDates := template.JS("[]")
		if hc := siteCfg.HolidayCountry(); hc != "" {
			now := time.Now()
			h := publicHolidays(hc, now.Year())
			if now.Month() >= 10 {
				for k, v := range publicHolidays(hc, now.Year()+1) {
					h[k] = v
				}
			}
			if len(h) > 0 {
				dates := make([]string, 0, len(h))
				for d := range h {
					dates = append(dates, `"`+d+`"`)
				}
				holidayDates = template.JS("[" + strings.Join(dates, ",") + "]")
			}
		}
		homeIntro := HomeIntroHTML(siteCfg.HomeIntro(i18n.detectLang(r)), effectiveSiteName(cfg))
		td.Data = IndexData{Events: events, TotalEvents: client.EventsTotal(), OrgMap: orgMap, TagMap: tagMap, FederatedEvents: fedEvents, Dances: dances, HolidayDates: holidayDates, ExternalOverlayJSON: template.JS(currentExternalOverlayJSON()), HomeIntro: homeIntro, Collections: collections, Abroad: abroadCountries(cfg, i18n.detectLang(r), time.Now())}
		renderTemplate(w, tmpls.page(r, "index"), td)
	}
}

func eventHandler(cfg *Config, db *sql.DB, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		idStr := r.PathValue("id")
		// #1457: some crawlers resolve the geo: navigation link (event.html)
		// as if it were relative, requesting /events/geo:lat,lon -- a 410
		// drains their retry queue faster than a plain 404 would.
		if strings.HasPrefix(idStr, "geo:") {
			htmlError(w, r, http.StatusGone)
			return
		}
		id, err := strconv.Atoi(idStr)
		if err != nil {
			http.NotFound(w, r)
			return
		}

		// #1471: the common case of a fan-out burst (~1000 fediverse
		// instances fetching the same just-federated object within 1-2
		// minutes) is served from the coalesced+cached fast path before
		// ever touching fetchEventWithFallback below — concurrent misses
		// for the same id share one GetEvent/GetOrganization/Note-build via
		// singleflight. "Not cacheable" covers only the rare edge cases
		// (an ID that was never allocated, possibly redirected elsewhere;
		// a genuine upstream error) — those fall through to the unchanged
		// logic below, which also now populates the cache so a repeat of
		// the same edge case within the TTL is cheap too.
		if negotiateAP(w, r) {
			if entry, cacheable := getAPEventResponse(cfg, client, id); cacheable {
				serveAPEventEntry(w, r, entry)
				return
			}
		}

		event, err := fetchEventWithFallback(r, client, id)
		if err != nil {
			if errors.Is(err, errNotFound) || errors.Is(err, errExpired) {
				// AP clients don't follow 301 for object IDs — respond with
				// 410 + Tombstone for confirmed-gone events; 404 for IDs that
				// were never allocated (above the high-water mark).
				if isAPRequest(r) && errors.Is(err, errExpired) {
					entry := buildAPTombstoneEntry(cfg, id)
					apEventCache.Store(id, entry)
					serveAPEventEntry(w, r, entry)
					return
				}
				if redir, rerr := client.GetEntityRedirect(r.Context(), "event", id); rerr == nil {
					http.Redirect(w, r, fmt.Sprintf("/events/%d", redir.NewID), http.StatusMovedPermanently)
					return
				}
				if errors.Is(err, errExpired) {
					htmlError(w, r, http.StatusGone)
				} else {
					http.NotFound(w, r)
				}
			} else {
				logHTTPError(w, r, err, "could not load event", http.StatusBadGateway)
			}
			return
		}

		// ActivityPub: serve the event as a Note when requested by an AP client.
		// Conditional GET is safe here — AP JSON carries no CSP nonce.
		if isAPRequest(r) {
			entry := buildAPNoteEntry(r.Context(), cfg, client, event)
			apEventCache.Store(id, entry)
			serveAPEventEntry(w, r, entry)
			return
		}

		su := getSessionUser(r)

		epd := loadEventPageData(r, client, event, su)
		canManage := eventCanManage(su, event, epd.members)

		// One-time flash (#985): the redirect after a board/booking form
		// submission carries only an opaque ?msg=<token>; flashTake reads and
		// deletes the payload in one shot, so reopening the same URL later
		// (bookmark, history, a shared link) renders a clean page instead of
		// the banner forever.
		flash := flashTake(r.URL.Query().Get("msg"))

		lang := i18n.detectLang(r)
		pageTitle := eventPageTitle(event, lang)

		// Board session prefill (#1047): fetch email/nickname from dsw_board cookie.
		var bsEmail, bsNickname string
		if bsToken := getBoardSessionToken(r); bsToken != "" && getSessionUser(r) == nil {
			if info, err := client.GetBoardSessionMe(r.Context(), bsToken); err == nil {
				bsEmail = info.Email
				bsNickname = info.Nickname
			}
		}

		// #1290: only composed when the event has no description of its
		// own — loadEventPageData already skipped fetching danceDescByName
		// in that same case, so this is a pure computation, no extra I/O.
		var defaultDesc string
		if event.Description == "" {
			defaultDesc = defaultEventDescription(i18n.Strings(lang), lang, event, epd.danceDescByName)
		}

		noIndex := eventIsStale(event, time.Now())
		fediBoosts, fediLikes := eventReactionCounts(db, event.ID)                        // #2041
		evDances := danceLinks(r.Context(), client, i18n.Strings(lang), event.DanceNames) // #2230
		td := tmplData(r, cfg, i18n, pageTitle, EventData{
			Event:                  event,
			DanceLinks:             evDances,
			Org:                    epd.org,
			OrgSlug:                epd.slug,
			TagMap:                 epd.tagMap,
			ContactPosts:           epd.posts,
			CanManageBoard:         canManage,
			BoardPosted:            flash.BoardPosted,
			DefaultDescription:     defaultDesc,
			BoardTelegramURL:       flash.BoardTelegramURL,
			BoardContacted:         flash.BoardContacted,
			BoardContactTgURL:      flash.BoardContactTgURL,
			BoardError:             flash.BoardError,
			BoardErrorMsg:          flash.BoardErrorMsg,
			BoardErrorID:           flash.BoardErrorID,
			BoardErrorField:        flash.BoardErrorField,
			BoardErrorCode:         flash.BoardErrorCode,
			BookingOK:              flash.BookingOK,
			BookingError:           flash.BookingError,
			BookingErrorMsg:        flash.BookingErrorMsg,
			BookingErrorID:         flash.BookingErrorID,
			UserOrgs:               epd.userOrgs,
			GeoToken:               newFormToken(),
			PrevEvent:              epd.prevEvent,
			FediBoosts:             fediBoosts,
			FediLikes:              fediLikes,
			NextEvent:              epd.nextEvent,
			NextDate:               epd.nextDate,
			BoardSessionEmail:      bsEmail,
			BoardSessionNickname:   bsNickname,
			SeriesImageURL:         epd.seriesImageURL,
			SeriesImageAIGenerated: epd.seriesImageAIGenerated,
			TimetableHistory:       epd.timetableHistory,
			OrgUpcomingCount:       epd.orgUpcomingCount,
			VenueUpcomingCount:     epd.venueUpcomingCount,
			ShowOrgUpcoming:        epd.showOrgUpcoming,
			ShowVenueUpcoming:      epd.showVenueUpcoming,
			NoIndex:                noIndex,
			OrgFallback: orgFallbackPlace(event, epd.org, func() ([]Location, error) {
				locs, err := client.GetLocations(r.Context())
				if err != nil {
					logging.Errorf("event %d: locations for the JSON-LD title guard: %v", event.ID, err)
				}
				return locs, err
			}),
		})
		if noIndex && !cfg.NoIndex { // instance-wide noindex,nofollow (#1940) wins
			w.Header().Set("X-Robots-Tag", "noindex, follow")
		}
		// OGImage: use JPEG variant so WhatsApp/Facebook/some messengers can
		// render it (#1721). Without an own image the generated banner is used
		// (#1897): series or org banner, else a plain per-event canvas.
		ogImg := event.ImageURL
		switch {
		case ogImg != "":
			ogImg += "?format=jpeg"
		case event.RemoteImageURL != "": // #2034: absolute, as is
			ogImg = event.RemoteImageURL
			if event.RemoteImageAlt != "" {
				td.OGImageAlt = event.RemoteImageAlt
			}
		default:
			ogImg = fmt.Sprintf("/api/v1/event-banner/%d?format=jpeg", event.ID)
		}
		if td.OGImageAlt == "" {
			td.OGImageAlt = event.Title
		}
		td.OGType = "article"
		td.OGLocale = ogLocale(lang)
		// #2227: a short description gets the dance styles and a generic tail.
		evStrs := i18n.Strings(lang)
		var evStyles []string
		for _, d := range evDances {
			evStyles = append(evStyles, d.Name)
		}
		renderPage(w, cfg, tmpls.page(r, "event"), td, padDescription(eventMetaDesc(event, epd.posts, lang), strings.Join(evStyles, ", "), evStrs.T("seo_tail_event")), ogImg)
	}
}

func eventAssignOrgHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su := getSessionUser(r)
		if su == nil {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			logHTTPError(w, r, err, "bad request", http.StatusBadRequest)
			return
		}
		orgID, err := strconv.Atoi(r.FormValue("org_id"))
		if err != nil || orgID == 0 {
			logHTTPError(w, r, err, "invalid org_id", http.StatusBadRequest)
			return
		}
		token := getSessionToken(r)
		members, err := client.GetOrganizationMembers(r.Context(), orgID, token)
		if err != nil {
			logHTTPError(w, r, err, "forbidden", http.StatusForbidden)
			return
		}
		isMember := false
		for _, m := range members {
			if m.UserID == su.ID {
				isMember = true
				break
			}
		}
		if !isMember {
			logHTTPError(w, r, nil, "forbidden", http.StatusForbidden)
			return
		}
		if err := client.AssignEventOrg(r.Context(), id, orgID, token); err != nil {
			logHTTPError(w, r, err, "assign failed", http.StatusBadGateway)
			return
		}
		http.Redirect(w, r, fmt.Sprintf("/events/%d", id), http.StatusSeeOther)
	}
}

func orgFrontendHandler(cfg *Config, tmpls *Templates, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := r.PathValue("name")

		// The relay actor is synthetic and has no backing org page; send
		// browsers to the homepage instead of a 404 (issue #1057).
		if cfg.RelayActorName != "" && slug == cfg.RelayActorName {
			http.Redirect(w, r, "https://"+cfg.Domain+"/", http.StatusFound)
			return
		}

		actor, err := getActorBySlug(db, slug)
		if err == sql.ErrNoRows {
			o, found, oErr := client.OrgBySlug(r.Context(), slug)
			if oErr != nil {
				logHTTPError(w, r, oErr, "upstream error", http.StatusBadGateway)
				return
			}
			if found {
				actor, err = ensureActor(db, o.ID, slug)
			}
			if actor == nil {
				// #1462: no live org claims this slug — it may be a renamed
				// or deleted org's old URL rather than one that never existed.
				if target, gone := resolveOrgSlugRedirect(db, slug); gone {
					htmlError(w, r, http.StatusGone)
					return
				} else if target != "" {
					http.Redirect(w, r, "/org/"+target, http.StatusMovedPermanently)
					return
				}
				http.NotFound(w, r)
				return
			}
		} else if err != nil {
			logHTTPError(w, r, err, "database error", http.StatusInternalServerError)
			return
		}

		org, err := client.GetOrganizationDetail(r.Context(), actor.OrgID)
		if err != nil {
			// #1462: the actor row survives an org delete (nothing currently
			// cleans it up — a documented, accepted orphan, see db.go), so a
			// deleted org's old slug reaches here rather than the actor==nil
			// branch above.
			if target, gone := resolveOrgSlugRedirect(db, actor.OrgSlug); gone {
				htmlError(w, r, http.StatusGone)
				return
			} else if target != "" {
				http.Redirect(w, r, "/org/"+target, http.StatusMovedPermanently)
				return
			}
			http.NotFound(w, r)
			return
		}

		allEvents, err := client.GetAllEventsByOrg(r.Context(), actor.OrgID)
		if err != nil {
			logHTTPError(w, r, err, "could not load org events", http.StatusBadGateway)
			return
		}
		musicians, err := client.GetMusiciansByOrg(r.Context(), actor.OrgID)
		if err != nil {
			logHTTPError(w, r, err, "could not load org musicians", http.StatusBadGateway)
			return
		}
		followerCount, err := countFollowers(db, actor.OrgID)
		if err != nil {
			logHTTPError(w, r, err, "could not load follower count", http.StatusBadGateway)
			return
		}

		upcoming, past := splitUpcomingPast(allEvents, time.Now())
		// Past events: most recent first
		for i, j := 0, len(past)-1; i < j; i, j = i+1, j-1 {
			past[i], past[j] = past[j], past[i]
		}

		handle := "@" + slug + "@" + cfg.Domain
		// #1894: title and description name the place and the next dates.
		seoStrs, seoLang, seoDateFormat := entitySEOLang(i18n, r)
		orgTitle := orgSEOTitle(seoStrs, org.Name, allEvents)
		td := tmplData(r, cfg, i18n, orgTitle, OrgData{
			Org:             org,
			UpcomingEvents:  upcoming,
			PastEvents:      past,
			AllEvents:       allEvents,
			Musicians:       musicians,
			Slug:            slug,
			Handle:          handle,
			FollowerCount:   followerCount,
			RecurringSeries: recurringSeriesFromEvents(upcoming),
			Follows:         acceptedFollowLinks(db, actor.ID),
		})
		orgDesc := entityDescription(seoStrs, "seo_entity_desc", org.Name, upcoming, seoLang, seoDateFormat, org.Description)
		if orgDesc == "" {
			orgDesc = orgTitle
		}
		orgDesc = padDescription(orgDesc, lastEventPhrase(seoStrs, seoLang, seoDateFormat, past), seoStrs.T("seo_tail_org")) // #2227
		renderPage(w, cfg, tmpls.org, td, orgDesc, org.ImageURL)
	}
}

func locationPageHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// #1457: some crawlers resolve the geo: navigation link
		// (location.html) as if it were relative, requesting
		// /location/geo:lat,lon -- a 410 drains their retry queue faster
		// than a plain 404 would.
		if strings.HasPrefix(r.PathValue("id"), "geo:") {
			htmlError(w, r, http.StatusGone)
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		loc, err := client.GetLocation(r.Context(), id)
		if err != nil {
			if errors.Is(err, errNotFound) || errors.Is(err, errExpired) {
				if redir, rerr := client.GetEntityRedirect(r.Context(), "location", id); rerr == nil {
					http.Redirect(w, r, fmt.Sprintf("/location/%d", redir.NewID), http.StatusMovedPermanently)
					return
				}
				if errors.Is(err, errExpired) {
					htmlError(w, r, http.StatusGone)
				} else {
					http.NotFound(w, r)
				}
			} else {
				logHTTPError(w, r, err, "could not load location", http.StatusBadGateway)
			}
			return
		}
		// A parent (building) page aggregates events across all its rooms
		// (#687) — a room is a child Location, so its events live under its
		// own location_id and wouldn't otherwise show up on the building page.
		// Fetch the parent and every room in parallel instead of one N+1
		// round-trip per child (perf #1032).
		ids := []int{id}
		for _, child := range loc.Children {
			ids = append(ids, child.ID)
		}
		eventsByLoc := make([][]Event, len(ids))
		fns := make([]func() error, len(ids))
		for i, lid := range ids {
			i, lid := i, lid
			fns[i] = func() error {
				ev, eErr := client.GetEventsByLocation(r.Context(), lid)
				if eErr != nil {
					return eErr
				}
				eventsByLoc[i] = ev
				return nil
			}
		}
		if err := fetchParallel(fns...); err != nil {
			logHTTPError(w, r, err, "could not load location events", http.StatusBadGateway)
			return
		}
		var events []Event
		for _, ev := range eventsByLoc {
			events = append(events, ev...)
		}
		if len(loc.Children) > 0 {
			sort.Slice(events, func(i, j int) bool { return events[i].StartTime < events[j].StartTime })
		}

		title := loc.ShortName
		if title == "" {
			title = loc.Location
		}

		// #1437: recent past events at this location (not aggregated across
		// a building's rooms the way upcoming Events is above — a room's own
		// past-events teaser is a smaller, separate concern than this page's
		// "is this venue still active" signal).
		pastEvents, pastTotal, pErr := client.GetPastEventsByLocationWithTotal(r.Context(), id, locationPastEventsLimit)
		if pErr != nil {
			logging.Errorf("location %d: could not load past events: %v", id, pErr)
		}

		// #1436: when there's nothing upcoming, offer the nearest radius
		// with at least one event instead of a dead end.
		var hint *NearbyHint
		if len(events) == 0 && loc.Latitude != nil && loc.Longitude != nil {
			hint = nearbyHint(r.Context(), client, *loc.Latitude, *loc.Longitude, title)
		}

		// #1894: title and description name the town and the next dates.
		seoStrs, seoLang, seoDateFormat := entitySEOLang(i18n, r)
		td := tmplData(r, cfg, i18n, venueSEOTitle(seoStrs, title, loc.Town), LocationPageData{
			Location:        loc,
			Events:          events,
			PastEvents:      pastEvents,
			PastEventsTotal: pastTotal,
			NearbyHint:      hint,
		})
		venueName := title
		if loc.Town != "" && !mentions(title, loc.Town) {
			venueName = title + ", " + loc.Town
		}
		renderPage(w, cfg, tmpls.location, td, venueMetaDescription(seoStrs, seoLang, seoDateFormat, venueName, loc, events, pastEvents), "")
	}
}

func orgNameByID(orgs []Organization, id int) string {
	for _, o := range orgs {
		if o.ID == id {
			return o.Name
		}
	}
	return ""
}

func orgsHandler(cfg *Config, tmpls *Templates, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var orgs []Organization
		var statMap map[int]OrgStatRecord
		var locs []Location
		err := fetchParallel(
			// #1954: the tile chip counts published upcoming events, not
			// every event the org ever had (drafts included).
			func() error {
				var err error
				orgs, err = client.GetOrganizationsWithEventCounts(r.Context())
				return err
			},
			func() error {
				var err error
				statMap, err = client.GetOrgStats(r.Context())
				if err != nil {
					logging.Errorf("orgs: could not load stats: %v", err)
				}
				return nil
			},
			func() error {
				var err error
				locs, err = client.GetLocations(r.Context())
				if err != nil {
					logging.Errorf("orgs: could not load locations: %v", err)
				}
				return nil
			},
		)
		if err != nil {
			logHTTPError(w, r, err, "could not load organizations", http.StatusBadGateway)
			return
		}

		orgSlugMap := make(map[int]string, len(orgs))
		for _, o := range orgs {
			orgSlugMap[o.ID] = effectiveSlug(o)
		}

		firstTown := map[int]string{}
		var mapPins []OrgMapPin
		for _, l := range locs {
			for _, id := range l.OrganizationIDs {
				if firstTown[id] == "" && l.Town != "" {
					firstTown[id] = l.Town
				}
				if l.Latitude != nil && l.Longitude != nil {
					locName := l.ShortName
					if locName == "" {
						locName = l.Location
					}
					mapPins = append(mapPins, OrgMapPin{
						Lat:     *l.Latitude,
						Lng:     *l.Longitude,
						OrgName: orgNameByID(orgs, id),
						OrgSlug: orgSlugMap[id],
						LocName: locName,
					})
				}
			}
		}

		items := make([]OrgListItem, len(orgs))
		for i, o := range orgs {
			st := statMap[o.ID]
			items[i] = OrgListItem{
				Org:              o,
				Slug:             effectiveSlug(o),
				FutureEventCount: o.FutureEventCount,
				LocationCount:    st.LocationCount, // stats stay the source for locations
				FirstTown:        firstTown[o.ID],
			}
		}
		title := i18n.T(r, "orgs_title")
		td := tmplData(r, cfg, i18n, title, OrgsListData{Items: items, MapPins: mapPins})
		td.MetaDescription = i18n.Strings(i18n.detectLang(r)).TF("meta_desc_orgs", len(orgs))
		renderTemplate(w, tmpls.orgs, td)
	}
}

func actorOrFrontendHandler(cfg *Config, tmpls *Templates, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
	frontendH := orgFrontendHandler(cfg, tmpls, db, client, i18n)
	// #1614: the actor document is public, so it is served without a signature.
	// Requiring one made every fediverse fetch in a fan-out burst cost a key
	// fetch from the sender's instance. Outbox, followers and inbox stay signed.
	apH := apActorHandler(cfg, db, client)
	return func(w http.ResponseWriter, r *http.Request) {
		// #2253: /org/folksaar → 301 to the canonical /org/Folksaar, for the
		// HTML page and the actor alike (the actor id stays canonical).
		slug := r.PathValue("name")
		if canon, ok := foldActorSlug(r.Context(), cfg, db, client, slug); ok && canon != slug {
			target := "/org/" + url.PathEscape(canon)
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			addVary(w.Header(), "Accept")
			http.Redirect(w, r, target, http.StatusMovedPermanently)
			return
		}
		if negotiateAP(w, r) {
			apH(w, r)
		} else {
			frontendH(w, r)
		}
	}
}

func apActorHandler(cfg *Config, db *sql.DB, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Actor documents are cacheable for a short TTL (5 min matches the
		// Mastodon recommendation) — but only on the AP JSON path, never the
		// HTML org page (issue #1058).
		w.Header().Set("Cache-Control", "public, max-age=300")
		slug := r.PathValue("name")
		if body, ok := getAPActorBody(slug); ok {
			writeAPActorBody(w, body)
			return
		}
		actor, err := getActorBySlug(db, slug)
		if err == sql.ErrNoRows {
			if slug == "relay" {
				writeJSONError(w, r, http.StatusNotFound, "actor not found")
				return
			}
			org, found, err := client.OrgBySlug(r.Context(), slug)
			if err != nil {
				writeJSONError(w, r, http.StatusInternalServerError, "upstream error")
				return
			}
			if found {
				actor, err = ensureActor(db, org.ID, slug)
				if err != nil {
					writeJSONError(w, r, http.StatusInternalServerError, "actor init error")
					return
				}
			}
			if actor == nil {
				writeJSONError(w, r, http.StatusNotFound, "actor not found")
				return
			}
		} else if err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, err.Error())
			return
		}

		// Relay actor: synthetic profile with no backing org.
		if actor.OrgID == 0 {
			writeAPActor(w, slug, relayActorFromRecord(cfg, actor))
			return
		}

		org, err := client.GetOrganization(r.Context(), actor.OrgID)
		if err != nil {
			writeJSONError(w, r, http.StatusNotFound, "org not found")
			return
		}

		a := actorFromOrg(cfg, org, actor)
		writeAPActor(w, slug, a)
	}
}

// imageProxyHandler forwards a GET for one image to the API backend, streaming
// the response (including Content-Type) back to the browser. This makes
// /api/v1/*-images/{id} URLs work when the browser hits the web frontend
// instead of the API directly (#1374). idParam is the path-value name the
// route was registered with, mirroring the API's own route.
func imageProxyHandler(client *DansalClient, prefix, idParam string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		proxyAPIImage(w, r, client, prefix+r.PathValue(idParam))
	}
}

// imageProxySamePathHandler proxies routes whose web path is the API path
// (the social-media images, #2036).
func imageProxySamePathHandler(client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		proxyAPIImage(w, r, client, r.URL.Path)
	}
}

// proxyAPIImage fetches apiPath (plus the request's query) from the API
// and streams the answer back with its caching headers.
func proxyAPIImage(w http.ResponseWriter, r *http.Request, client *DansalClient, apiPath string) {
	apiURL := client.BaseURL + apiPath
	// The query string selects the variant the caller wants and must be
	// preserved: ?format=jpeg is the Fediverse JPEG sibling (#1054) and
	// ?thumb=sq|wide the grid-thumbnail crops (#1158). Dropping it would
	// silently hand back the canonical image instead.
	if r.URL.RawQuery != "" {
		apiURL += "?" + r.URL.RawQuery
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, apiURL, nil)
	if err != nil {
		logHTTPError(w, r, err, "proxy error", http.StatusBadGateway)
		return
	}
	// A caller-supplied If-None-Match / If-Modified-Since is passed
	// through so revalidations still answer 304 instead of re-sending
	// the whole image.
	for _, h := range []string{"If-None-Match", "If-Modified-Since", "Authorization"} {
		if v := r.Header.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}
	resp, err := client.HTTP.Do(req)
	if err != nil {
		logHTTPError(w, r, err, "proxy error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for _, h := range []string{
		"Content-Type", "Cache-Control", "ETag", "Last-Modified",
		"Vary", "Cross-Origin-Resource-Policy", "Content-Disposition",
	} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	// Write through the upstream status so a missing image stays a 404
	// rather than becoming a broken image on the client.
	w.WriteHeader(resp.StatusCode)
	if resp.StatusCode == http.StatusNotModified {
		return
	}
	io.Copy(w, resp.Body) //nolint:errcheck
}

// boardPageTitle returns a dynamic title for the /board page based on which
// type groups are present in posts. Falls back to the bare nav_board label
// when there are no posts.
func boardPageTitle(strs I18nStrings, posts []ContactPost) string {
	if len(posts) == 0 {
		return strs.T("nav_board")
	}
	var hasRides, hasSleep, hasTickets, hasLostFound bool
	for _, p := range posts {
		switch p.Type {
		case "ride_offer", "ride_request":
			hasRides = true
		case "sleep_offer", "sleep_request":
			hasSleep = true
		case "ticket_offer", "ticket_request":
			hasTickets = true
		case "lost_item", "found_item":
			hasLostFound = true
		}
	}
	n := 0
	if hasRides {
		n++
	}
	if hasSleep {
		n++
	}
	if hasTickets {
		n++
	}
	if hasLostFound {
		n++
	}
	key := "board_page_title_mixed"
	if n == 1 {
		switch {
		case hasRides:
			key = "board_page_title_rides"
		case hasSleep:
			key = "board_page_title_sleep"
		case hasTickets:
			key = "board_page_title_tickets"
		case hasLostFound:
			key = "board_page_title_lostfound"
		}
	}
	return strs.TNF(key, len(posts), len(posts))
}

// boardMetaDesc builds a meta description for /board: a fixed lead saying what
// the board is, then the top events by post count (up to 3 names + dates),
// truncated to metaDescMaxLen. With no posts it is just the lead, so the page
// never gets an empty description (#1741).
func boardMetaDesc(posts []ContactPost, strs I18nStrings, lang string) string {
	lead := strs.T("board_meta_lead")
	if len(posts) == 0 {
		return lead
	}
	type evGroup struct {
		title string
		start string
		count int
	}
	groups := map[int]*evGroup{}
	var order []int
	for _, p := range posts {
		if p.Event == nil {
			continue
		}
		g, ok := groups[p.EventID]
		if !ok {
			g = &evGroup{title: p.Event.Title, start: p.Event.StartTime}
			groups[p.EventID] = g
			order = append(order, p.EventID)
		}
		g.count++
	}
	sort.Slice(order, func(i, j int) bool {
		return groups[order[i]].count > groups[order[j]].count
	})
	var parts []string
	for i, id := range order {
		if i >= 3 {
			break
		}
		g := groups[id]
		dateStr := formatDateStr(lang, siteCfg.DateFormat(), g.start)
		entry := g.title
		if dateStr != g.start {
			entry += " (" + dateStr + ")"
		}
		parts = append(parts, entry)
	}
	desc := strings.Join(parts, ", ")
	if more := len(order) - 3; more > 0 {
		desc += " +" + strconv.Itoa(more)
	}
	if desc == "" {
		return lead
	}
	return truncate(lead+" "+desc, metaDescMaxLen)
}

type BoardData struct {
	Posts         []ContactPost
	TownFilter    string
	Query         string
	Towns         []string
	ShowRides     bool
	ShowSleep     bool
	ShowTickets   bool
	ShowLostFound bool
	ResendSent    bool    // true when redirected back from POST /board/resend-manage
	RenewSent     bool    // true when redirected back from POST /board/renew-session
	RenewDone     bool    // true when redirected back from GET /board/renew-session/{token} (session set)
	Events        []Event // v2 (#2288): upcoming events for the new-entry form's picker
}

func boardHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()

		// Type group toggles: default all on; individual group off only if explicitly excluded.
		showRides := q.Get("rides") != "0"
		showSleep := q.Get("sleep") != "0"
		showTickets := q.Get("tickets") != "0"
		showLostFound := q.Get("lostfound") != "0"

		var typeList []string
		if showRides {
			typeList = append(typeList, "ride_offer", "ride_request")
		}
		if showSleep {
			typeList = append(typeList, "sleep_offer", "sleep_request")
		}
		if showTickets {
			typeList = append(typeList, "ticket_offer", "ticket_request")
		}
		if showLostFound {
			typeList = append(typeList, "lost_item", "found_item")
		}

		params := url.Values{}
		if len(typeList) < 8 { // if not all types, pass the filter
			params.Set("type", strings.Join(typeList, ","))
		}
		townFilter := q.Get("town")
		search := q.Get("q")
		if townFilter != "" {
			params.Set("town", townFilter)
		}
		if search != "" {
			params.Set("q", search)
		}

		var posts, allPosts []ContactPost
		if len(params) > 0 {
			// Filtered view: the town dropdown needs the unfiltered list, so
			// run both fetches concurrently instead of back-to-back (#1032).
			err := fetchParallel(
				func() error {
					p, eErr := client.GetAllContactPosts(r.Context(), params)
					if eErr != nil {
						return eErr
					}
					posts = p
					return nil
				},
				func() error {
					p, eErr := client.GetAllContactPosts(r.Context(), url.Values{})
					if eErr != nil {
						return eErr
					}
					allPosts = p
					return nil
				},
			)
			if err != nil {
				logHTTPError(w, r, err, "could not load board posts", http.StatusBadGateway)
				return
			}
		} else {
			var err error
			posts, err = client.GetAllContactPosts(r.Context(), params)
			if err != nil {
				logHTTPError(w, r, err, "could not load board posts", http.StatusBadGateway)
				return
			}
			allPosts = posts
		}
		townSet := map[string]struct{}{}
		for _, p := range allPosts {
			if p.Event != nil && p.Event.Town != "" {
				townSet[p.Event.Town] = struct{}{}
			}
		}
		towns := make([]string, 0, len(townSet))
		for t := range townSet {
			towns = append(towns, t)
		}
		sort.Strings(towns)

		strs := i18n.Strings(i18n.detectLang(r))
		title := boardPageTitle(strs, allPosts)
		data := BoardData{
			Posts:         posts,
			TownFilter:    townFilter,
			Query:         search,
			Towns:         towns,
			ShowRides:     showRides,
			ShowSleep:     showSleep,
			ShowTickets:   showTickets,
			ShowLostFound: showLostFound,
			// #1486: tokens issued lazily in JS on first user interaction
			ResendSent: q.Get("resend") == "1",
			RenewSent:  q.Get("renew") == "1",
			RenewDone:  q.Get("renewed") == "1",
		}
		if variantForRequest(r) != variantV1 {
			// The cached upcoming list; without it the form only lacks choices.
			if evs, err := client.GetEvents(r.Context(), ""); err == nil {
				data.Events = evs
			}
		}
		td := tmplData(r, cfg, i18n, title, data)
		td.MetaDescription = boardMetaDesc(allPosts, strs, i18n.detectLang(r))
		renderTemplate(w, tmpls.page(r, "board"), td)
	}
}

func impressumHandler(cfg *Config, tmpls *Templates, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		lang := i18n.detectLang(r)
		var body template.HTML
		// #1464: shares LegalMarkdownTextHTML's GFM-enabled renderer with
		// privacy/terms instead of duplicating a goldmark.Convert call here.
		if text := siteCfg.ImpressumText(lang); text != "" {
			body = LegalMarkdownTextHTML("impressum", text)
		} else if md := LegalMarkdownHTML(cfg.LegalDir, "impressum"); md != "" {
			body = md
		} else {
			body = cfg.pagesContent.ImpressumHTML(lang)
		}
		if body == "" {
			http.NotFound(w, r)
			return
		}
		title := i18n.T(r, "nav_impressum")
		renderTemplate(w, tmpls.impressum, tmplData(r, cfg, i18n, title, body))
	}
}

// guideHandler serves the newcomer guide (#2006): Markdown written and
// reviewed by the instance's editors in webmin (site_settings guide_<lang>),
// so every instance — balfolk or another dance community — writes its own.
// No shipped default: without text the page is a 404 and not linked. The
// title is the text's first "# " heading, the description its first
// paragraph. A language without its own text shows the fallback text. The
// canonical is the bare path, except for a text in another language than
// the default, which is a page of its own (#2226).
func guideHandler(cfg *Config, tmpls *Templates, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		lang := i18n.detectLang(r)
		text, textLang := siteCfg.LegalPageTextLang("guide", lang)
		if text == "" {
			http.NotFound(w, r)
			return
		}
		title, desc := guideTitleAndDescription(text)
		if title == "" {
			title = i18n.T(r, "nav_guide")
		}
		td := tmplData(r, cfg, i18n, title, LegalMarkdownTextHTML("guide", text))
		td.MetaDescription = metaDesc(desc, metaDescMaxLen)
		// #2226: one indexed version; only a guide text in another language
		// than the default is a page of its own.
		if textLang != i18n.DefaultLang {
			td.CanonicalURL += "?lang=" + textLang
		}
		renderTemplate(w, tmpls.impressum, td)
	}
}

// guideTitleAndDescription takes the first level-1 heading and the first
// plain paragraph of a Markdown text, with inline markup removed.
func guideTitleAndDescription(md string) (title, desc string) {
	plain := strings.NewReplacer("**", "", "__", "", "*", "", "`", "").Replace
	for _, block := range strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n\n") {
		block = strings.TrimSpace(block)
		switch {
		case block == "":
		case strings.HasPrefix(block, "# "):
			if title == "" {
				title = plain(strings.TrimSpace(strings.TrimPrefix(strings.SplitN(block, "\n", 2)[0], "# ")))
			}
		case strings.HasPrefix(block, "#"), strings.HasPrefix(block, "-"), strings.HasPrefix(block, "* "),
			strings.HasPrefix(block, ">"), strings.HasPrefix(block, "|"), strings.HasPrefix(block, "1."):
		default:
			if desc == "" {
				desc = plain(mdLinkRe.ReplaceAllString(strings.Join(strings.Fields(block), " "), "$1"))
			}
		}
		if title != "" && desc != "" {
			break
		}
	}
	return title, desc
}

var mdLinkRe = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)

func legalPageHandler(cfg *Config, tmpls *Templates, i18n *I18n, file, titleKey string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body := LegalMarkdownTextHTML(file, siteCfg.LegalPageText(file, i18n.detectLang(r)))
		if body == "" {
			body = LegalMarkdownHTML(cfg.LegalDir, file)
		}
		if body == "" {
			http.NotFound(w, r)
			return
		}
		// #2220: what the product itself sends, below the operator's text.
		if file == "privacy" {
			body += template.HTML(`<p class="legal-tech-note">` + html.EscapeString(i18n.T(r, "privacy_form_blocked")) + `</p>`)
		}
		title := i18n.T(r, titleKey)
		renderTemplate(w, tmpls.impressum, tmplData(r, cfg, i18n, title, body))
	}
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
