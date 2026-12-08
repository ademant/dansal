package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"flag"
	"fmt"
	"github.com/ademant/dansal/internal/logging"
	"log"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ademant/dansal/internal/instance"
	"github.com/ademant/dansal/internal/webcommon"
)

// authThrottle is the shared rate limiter for register, magic-login, and verify endpoints.
// Initialised in main() after config is loaded.
var authThrottle *submissionThrottle

// siteCfg caches contact/site_name/impressum from web.db with a short TTL so
// that webmin changes are visible without a restart or signal.
var siteCfg *siteSettingsCache

// publicThrottle is the shared rate limiter for all public form endpoints (booking, board, suggest).
// Key is IP + "|" + User-Agent. Initialised in main() after config is loaded.
var publicThrottle *submissionThrottle

// searchThrottle is the per-IP rate limiter for GET /search/results.
// Generous limit (default 60/min) blocks scraping/hammering without affecting normal browsing.
var searchThrottle *submissionThrottle

// geocodeThrottle is the per-IP rate limiter for GET /search/geocode. Tighter
// than searchThrottle since each miss triggers an outbound Nominatim call
// (itself additionally paced globally, see geocodeMinInterval in geocode.go).
var geocodeThrottle *submissionThrottle

// tokenThrottle is the per-IP rate limiter for GET handlers that issue form tokens.
var tokenThrottle *submissionThrottle

// liveHandler is an http.Handler whose inner handler can be swapped atomically.
// This lets systemctl reload rebuild all route closures with new config+i18n
// without stopping the server.
type liveHandler struct {
	p atomic.Pointer[http.Handler]
}

func (lh *liveHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	(*lh.p.Load()).ServeHTTP(w, r)
}

func (lh *liveHandler) store(h http.Handler) {
	lh.p.Store(&h)
}

func main() {
	// Register --version before loadConfig() calls flag.Parse().
	printVersion := flag.Bool("version", false, "print version and build date then exit")
	backfillTileAVIFFlag := flag.Bool("backfill-tile-avif", false, "convert cached PNG map tiles to AVIF in place (no upstream fetch) then exit")

	tag := "dansal-web"
	if inst := instance.FromConfigArg(); inst != "" {
		tag = "dansal-web@" + inst
	}
	logging.Setup(tag)

	cfg := loadConfig()
	if err := logging.SetLevel(cfg.LogLevel); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	logging.Infof("log level set: %s", cfg.LogLevel)

	if *backfillTileAVIFFlag {
		converted, skipped, failed := backfillTileAVIF(cfg.TileCacheDir)
		fmt.Printf("tile AVIF backfill (%s): converted=%d skipped=%d failed=%d\n", cfg.TileCacheDir, converted, skipped, failed)
		os.Exit(0)
	}

	authThrottle = newSubmissionThrottle(
		cfg.AuthRateLimit,
		time.Duration(cfg.AuthRateWindowMins)*time.Minute,
	)
	publicThrottle = newSubmissionThrottleForget(
		cfg.PublicRateLimit,
		time.Duration(cfg.PublicRateWindowMins)*time.Minute,
		time.Duration(cfg.PublicThrottleForgetHours)*time.Hour,
	)
	searchThrottle = newSubmissionThrottle(
		cfg.SearchRateLimit,
		time.Duration(cfg.SearchRateWindowMins)*time.Minute,
	)
	geocodeThrottle = newSubmissionThrottle(
		cfg.GeocodeRateLimit,
		time.Duration(cfg.GeocodeRateWindowMins)*time.Minute,
	)
	tokenThrottle = newSubmissionThrottle(
		cfg.TokenRateLimit,
		time.Duration(cfg.TokenRateWindowMins)*time.Minute,
	)
	// Use the longer of login/non-login max-ages as the cleanup cutoff.
	formTokenMaxAge := time.Duration(cfg.FormTokenMaxAgeMins) * time.Minute
	startFormTokenCleanup(formTokenMaxAge, cfg.FormTokenCleanupMins)
	startPendingSubmissionCleanup(formTokenMaxAge * 2)
	formTokenCap = int64(cfg.FormTokenCap)
	globalEmailSendRate = newEmailSendThrottle(
		time.Duration(cfg.EmailRateWindowSecs)*time.Second,
		cfg.EmailRateSoftLimit,
		cfg.EmailRateHardLimit,
	)
	userRateLimiter = newUserRateLimiter(cfg.UserRateLimitGlobal, cfg.UserRateLimits)
	userRateLimiter.startCleanup(2 * time.Minute)
	adminAllowedHost = cfg.Domain

	if *printVersion {
		fmt.Printf("dansal-web %s (built %s)\n", Version, BuildTime)
		os.Exit(0)
	}
	cfg.pagesContent = loadPagesContent(cfg.PagesFile)
	initDBKey()
	db := initDB(cfg.DBPath)
	migrateActorKeyEncryption(db)
	// #1461: one-time, idempotent backfill from the pre-#1461 single-blob
	// home_intro/default_desc_* site settings into per-language rows.
	// Harmless to also run from dansal-webmin's startup — see
	// MigrateLegacyLangBlob's own doc comment for why order doesn't matter.
	for _, key := range []string{"home_intro", "default_desc_ball", "default_desc_workshop", "default_desc_festival"} {
		if err := webcommon.MigrateLegacyLangBlob(db, key, legalPageLangs); err != nil {
			logging.Errorf("startup: %v", err) // #1921: legacy value kept, retried next start
		}
	}
	siteCfg = newSiteSettingsCache(db)
	locAliasCache = newLocationAliasCache(db)
	getOrCreateTileToken(db) // #1269: ensure the public tile token exists before the cache's first read
	go warmAVIFEncoder()     // #1327: pay the WASM encoder's ~2s init cost here, not on a visitor's first tile/image request
	if cfg.InternalSharedSecret == "" {
		logging.Warnf("internal_shared_secret is unset — backend calls to dansal will NOT be exempt from its rate/connection limiter and share the same per-IP budget as all public traffic; set it to match server.internal_shared_secret in dansal's config.yaml (see #1118)")
	}
	client := &DansalClient{
		BaseURL: cfg.DansalURL,
		// DisableCompression: this client only ever talks to dansal over
		// loopback (see BaseURL), where bandwidth is effectively unlimited
		// and latency is sub-millisecond. Without it, Go's default Transport
		// silently advertises Accept-Encoding: gzip on every request, and
		// dansal's GzipMiddleware compresses every response accordingly --
		// a compress+decompress cycle on every backend call for a transfer
		// that would've been free either way (see #1122).
		// MaxIdleConnsPerHost: every request this client makes goes to the
		// same host (BaseURL), so Go's default of 2 forces connections to be
		// closed and reopened under any real concurrency instead of being
		// pooled -- raised well above expected concurrent page-render
		// traffic (#1321).
		HTTP: &http.Client{Timeout: 180 * time.Second, Transport: &http.Transport{
			DisableCompression:  true,
			MaxIdleConnsPerHost: 100,
		}},
		InternalSecret:  cfg.InternalSharedSecret,
		FetchRunTimeout: time.Duration(cfg.FetchRunTimeoutSecs) * time.Second,
	}
	startTemplatePruning(db, client) // #1792: drop templates whose org/location was deleted
	startProcessedInboxCleanup(db)   // #2024
	startInstanceLoop(db)            // #2031
	go migrateFollowsToSources(cfg, db)
	startAPOutboxCatchup(cfg, db, fedHTTPClient) // #2025

	tmpls := loadTemplates()

	// buildHandler constructs all route closures from the given cfg and i18n.
	// Called at startup and again on each SIGHUP reload.
	buildHandler := func(cfg *Config, i18n *I18n) http.Handler {
		setErrorPageDeps(cfg, tmpls, i18n)
		r := http.NewServeMux()
		help := newHelpSystem(cfg.HelpDir)

		r.HandleFunc("GET /actors", requireAPSignature(cfg, actorsListHandler(cfg, db)))
		r.HandleFunc("GET /.well-known/webfinger", webfingerHandler(cfg, db, client))
		r.HandleFunc("GET /.well-known/nodeinfo", nodeinfoIndexHandler(cfg))
		r.HandleFunc("GET /nodeinfo/2.0", nodeinfoHandler(cfg, client, "2.0"))
		r.HandleFunc("GET /nodeinfo/2.1", nodeinfoHandler(cfg, client, "2.1"))
		r.HandleFunc("GET /.well-known/security.txt", securityTxtHandler(cfg))
		r.HandleFunc("GET /security.txt", redirectHandler("/.well-known/security.txt", http.StatusMovedPermanently))
		r.HandleFunc("GET /.well-known/change-password", redirectHandler("/settings", http.StatusFound))
		r.HandleFunc("GET /.well-known/passkey-endpoints", passkeyEndpointsHandler(cfg))
		r.HandleFunc("GET /.well-known/traffic-advice", trafficAdviceHandler())
		r.HandleFunc("GET /.well-known/host-meta", hostMetaHandler(cfg))
		r.HandleFunc("GET /.well-known/host-meta.json", hostMetaJSONHandler(cfg))
		r.HandleFunc("GET /.well-known/dnt-policy.txt", dntPolicyHandler())
		r.HandleFunc("GET /.well-known/dnt", dntStatusHandler(cfg))
		r.HandleFunc("GET /health", healthHandler())
		r.HandleFunc("GET /robots.txt", robotsTxtHandler(cfg))
		r.HandleFunc("GET /sitemap.xml", sitemapHandler(cfg, client, sitemapIndexName))
		r.HandleFunc("GET /sitemap-current.xml", sitemapHandler(cfg, client, sitemapCurrentName))
		r.HandleFunc("GET /sitemap-archive.xml", sitemapHandler(cfg, client, sitemapArchiveName))
		r.HandleFunc("GET /{name}", indexNowKeyFileHandler)
		r.HandleFunc("GET /llms.txt", llmsTxtHandler(cfg))
		r.HandleFunc("GET /manifest.json", manifestHandler(cfg))
		r.HandleFunc("GET /opensearch.xml", opensearchHandler(cfg))

		r.HandleFunc("GET /location/{id}", locationPageHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /org/{name}", actorOrFrontendHandler(cfg, tmpls, db, client, i18n))
		r.HandleFunc("GET /org/{name}/outbox", requireAPSignature(cfg, outboxHandler(cfg, db, client)))
		r.HandleFunc("GET /org/{name}/followers", requireAPSignature(cfg, followersHandler(cfg, db)))
		r.HandleFunc("GET /org/{name}/following", requireAPSignature(cfg, followingHandler(cfg, db)))
		r.HandleFunc("POST /org/{name}/inbox", inboxHandler(cfg, db, client))
		r.HandleFunc("POST /inbox", sharedInboxHandler(cfg, db, client))
		// Gancio's old inboxes (#1432): servers that still have the former
		// Gancio relay/accounts subscribed keep delivering here. 202 and
		// drop — a 405/410 is equally permanent for them and unsubscribes
		// nobody, it just fills the logs.
		r.HandleFunc("POST /federation/u/{name}/inbox", legacyGancioInboxHandler)
		r.HandleFunc("POST /federation/inbox", legacyGancioInboxHandler)
		r.HandleFunc("POST /telegram/webhook", telegramWebhookProxyHandler(cfg))

		// #1374: the API hands out root-relative /api/v1/... image URLs and
		// the templates render them as-is, so the web origin has to serve
		// them even when no reverse proxy fronts the API.
		registerImageProxy(r, client)

		r.HandleFunc("GET /events/suggest", suggestPageHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /events/suggest", suggestPreviewHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /events/suggest/url-dates", suggestURLDatesHandler(cfg, client))
		r.HandleFunc("POST /events/suggest/submit", suggestSubmitHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /events/suggest/done", suggestDoneHandler(cfg, tmpls, i18n))
		handleConfirmLink(r, "/events/suggest/verify/{token}", cfg, tmpls, i18n, confirmSuggestPage, suggestVerifyHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /events/suggest/manage/{token}", suggestManagePageHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /events/suggest/manage/{token}", suggestManageSubmitHandler(cfg, tmpls, client, i18n))

		// #1333 phase 1: suggest a new .ics/.json feed for dansal to import.
		r.HandleFunc("GET /feeds/suggest", fetchSuggestPageHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /feeds/suggest", fetchSuggestPreviewPageHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /feeds/suggest/submit", fetchSuggestSubmitPageHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /feeds/suggest/done", fetchSuggestDoneHandler(cfg, tmpls, i18n))

		r.HandleFunc("GET /invites/{token}", invitePageHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /invites/{token}/password", invitePasswordHandler(cfg, client, i18n))
		r.HandleFunc("POST /invites/{token}/webauthn/begin", webauthnInviteProxy(cfg, client, "begin"))
		r.HandleFunc("POST /invites/{token}/webauthn/finish", webauthnInviteProxy(cfg, client, "finish"))
		r.HandleFunc("POST /auth/webauthn/login/begin", webauthnProxy(cfg, client, "/api/v1/auth/webauthn/login/begin"))
		r.HandleFunc("POST /auth/webauthn/login/finish", webauthnProxy(cfg, client, "/api/v1/auth/webauthn/login/finish"))
		r.HandleFunc("POST /auth/webauthn/totp-challenge", webauthnProxy(cfg, client, "/api/v1/auth/webauthn/totp-challenge"))
		r.HandleFunc("POST /auth/webauthn/register/passkey/begin", webauthnProxy(cfg, client, "/api/v1/register/passkey/begin"))
		r.HandleFunc("POST /auth/webauthn/register/passkey/finish", webauthnProxy(cfg, client, "/api/v1/register/passkey/finish"))
		r.HandleFunc("GET /register", registerPageHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /register", registerSubmitHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /register/done", registerDoneHandler(cfg, tmpls, i18n))
		handleConfirmLink(r, "/register/verify/email/{token}", cfg, tmpls, i18n, confirmRegisterPage, registerVerifyHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /register/password", registerPasswordSubmitHandler(cfg, client, i18n))
		r.HandleFunc("POST /register/resend", registerResendHandler(cfg, client))
		r.HandleFunc("POST /register/cancel", registerCancelHandler(cfg, client))
		r.HandleFunc("GET /register/status", registerStatusHandler(client))
		r.HandleFunc("GET /admin/registrations", adminRegistrationsHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /admin/registrations/{id}/approve", adminRateLimit(adminRegistrationApproveHandler(cfg, client)))
		r.HandleFunc("POST /admin/registrations/{id}/reject", adminRateLimit(adminRegistrationRejectHandler(cfg, client)))
		r.HandleFunc("POST /admin/registrations/{id}/resend-invite", adminRateLimit(adminRegistrationResendInviteHandler(cfg, client)))

		r.HandleFunc("GET /tiles/token", tileTokenHandler)
		r.HandleFunc("GET /tiles/{scheme}/{z}/{x}/{yfile}", tileProxyHandler(cfg, client))
		r.HandleFunc("GET /favicon.svg", dynamicSVGHandler(cfg.ImagesDir, "favicon", faviconSVG))
		r.HandleFunc("GET /favicon.ico", faviconICOHandler(cfg.ImagesDir, faviconSVG))
		r.HandleFunc("GET /apple-touch-icon.png", appleTouchIconHandler(cfg.ImagesDir, faviconSVG))
		r.HandleFunc("GET /icon-192.png", pwaIconHandler(cfg.ImagesDir, faviconSVG, 192))
		r.HandleFunc("GET /icon-512.png", pwaIconHandler(cfg.ImagesDir, faviconSVG, 512))
		r.HandleFunc("GET /logo.avif", dynamicSVGHandler(cfg.ImagesDir, "logo", logoAVIF))
		r.HandleFunc("GET /banner.avif", bannerHandler(cfg.ImagesDir, bannerAVIF))
		r.HandleFunc("GET /relay-icon", func(w http.ResponseWriter, r *http.Request) {
			if !maybeServeSiteAsset(w, r, cfg.ImagesDir, "relay-avatar") {
				http.NotFound(w, r)
			}
		})
		r.HandleFunc("GET /relay-banner", func(w http.ResponseWriter, r *http.Request) {
			if !maybeServeSiteAsset(w, r, cfg.ImagesDir, "relay-banner") {
				http.NotFound(w, r)
			}
		})
		r.HandleFunc("GET /ai-badge", aiBadgeHandler(cfg.ImagesDir, aiBadgeDefault))
		r.HandleFunc("POST /internal/relay/redeliver", internalRelayRedeliverHandler(cfg, db, client))
		r.HandleFunc("POST /internal/relay/profile-update", internalRelayProfileUpdateHandler(cfg, db))
		r.HandleFunc("GET /internal/relay/status", internalRelayStatusHandler(cfg, client))
		r.HandleFunc("GET /static/qrcode.min.js", func(w http.ResponseWriter, r *http.Request) {
			// Respect Save-Data: return a tiny stub to reduce traffic.
			if saveDataOn(r) {
				w.Header().Set("Content-Type", "application/javascript")
				w.Write([]byte("/* Save-Data: on - script omitted */"))
				return
			}
			serveNegotiatedStatic(w, r, "application/javascript", qrcodeJS, qrcodeJSGzip, qrcodeJSBrotli)
		})
		r.HandleFunc("GET /static/base.js", func(w http.ResponseWriter, r *http.Request) {
			// No Save-Data stub here (unlike qrcode.min.js): this file carries
			// the data-fn dispatcher, nav/menu toggles, and map-init helpers
			// every page depends on for basic interactivity — a stub would
			// break the page rather than just skip an optional feature.
			serveNegotiatedStatic(w, r, "application/javascript", baseJSMin, baseJSMinGzip, baseJSMinBrotli)
		})
		r.HandleFunc("GET /static/base.css", func(w http.ResponseWriter, r *http.Request) {
			serveNegotiatedStatic(w, r, "text/css; charset=utf-8", baseCSSMin, baseCSSMinGzip, baseCSSMinBrotli)
		})
		r.HandleFunc("GET /static/event.css", func(w http.ResponseWriter, r *http.Request) {
			serveNegotiatedStatic(w, r, "text/css; charset=utf-8", eventCSSMin, eventCSSMinGzip, eventCSSMinBrotli)
		})
		// Vendored Leaflet/markercluster (#1329) -- see frontend.go's embed
		// comment for why these are the exact same bytes unpkg.com served.
		r.HandleFunc("GET /static/leaflet/leaflet.js", func(w http.ResponseWriter, r *http.Request) {
			serveNegotiatedStatic(w, r, "application/javascript", leafletJSMin, leafletJSMinGzip, leafletJSMinBrotli)
		})
		r.HandleFunc("GET /static/leaflet/leaflet.css", func(w http.ResponseWriter, r *http.Request) {
			serveNegotiatedStatic(w, r, "text/css", leafletCSSMin, leafletCSSMinGzip, leafletCSSMinBrotli)
		})
		r.HandleFunc("GET /static/leaflet.markercluster/leaflet.markercluster.js", func(w http.ResponseWriter, r *http.Request) {
			serveNegotiatedStatic(w, r, "application/javascript", markerclusterJSMin, markerclusterJSGzip, markerclusterJSBrotli)
		})
		r.HandleFunc("GET /static/leaflet.markercluster/MarkerCluster.Default.css", func(w http.ResponseWriter, r *http.Request) {
			serveNegotiatedStatic(w, r, "text/css", markerclusterCSSMin, markerclusterCSSGzip, markerclusterCSSBrotli)
		})
		// Vendored flatpickr (#1448) -- see frontend.go's embed comment.
		r.HandleFunc("GET /static/flatpickr/flatpickr.js", func(w http.ResponseWriter, r *http.Request) {
			serveNegotiatedStatic(w, r, "application/javascript", flatpickrJSMin, flatpickrJSGzip, flatpickrJSBrotli)
		})
		r.HandleFunc("GET /static/flatpickr/flatpickr.css", func(w http.ResponseWriter, r *http.Request) {
			serveNegotiatedStatic(w, r, "text/css", flatpickrCSSMin, flatpickrCSSGzip, flatpickrCSSBrotli)
		})
		r.HandleFunc("GET /static/flatpickr/l10n/{locale}", func(w http.ResponseWriter, r *http.Request) {
			// net/http's ServeMux wildcard must span the whole path segment
			// ("{locale}.js" panics at startup: "bad wildcard segment") — so
			// the ".js" suffix is stripped in the handler instead of the pattern.
			locale := strings.TrimSuffix(r.PathValue("locale"), ".js")
			asset, ok := flatpickrLocales[locale]
			if !ok {
				http.NotFound(w, r)
				return
			}
			serveNegotiatedStatic(w, r, "application/javascript", asset.plain, asset.gzip, asset.brotli)
		})
		// leaflet.css references these by relative path (url(images/...)) --
		// served at the same relative layout as upstream's dist/ so the CSS
		// needs no rewriting. Small, already-compressed PNGs: no minify/br/gzip
		// negotiation, just a long cache lifetime.
		for path, data := range map[string][]byte{
			"/static/leaflet/images/marker-icon.png":    leafletMarkerIcon,
			"/static/leaflet/images/marker-icon-2x.png": leafletMarkerIcon2x,
			"/static/leaflet/images/marker-shadow.png":  leafletMarkerShadow,
			"/static/leaflet/images/layers.png":         leafletLayersIcon,
			"/static/leaflet/images/layers-2x.png":      leafletLayersIcon2x,
		} {
			path, data := path, data
			r.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "image/png")
				w.Header().Set("Cache-Control", "public, max-age=604800")
				w.Write(data)
			})
		}
		r.HandleFunc("GET /federated-events/{id}", federatedEventHandler(db))
		// Legacy Gancio identifiers belonged to a different database, so they
		// cannot be safely redirected to a current Dansal resource. 410 is
		// truthful and avoids homepage soft-404s in search engines (#1433).
		// Browsers get matching events/venues from the old slug (#1661).
		legacyGone := legacyGoneHandler(client)
		r.HandleFunc("GET /event/{slug}", legacyGone)
		r.HandleFunc("GET /tag/{slug}", legacyGone)
		r.HandleFunc("GET /collection/{name}", legacyGone)
		r.HandleFunc("GET /place/{id}/{slug...}", legacyGone)
		r.HandleFunc("GET /export", legacyGone)
		// Legacy Gancio event images (#1458): no mapping exists from Gancio's
		// media hashes to current images, same reasoning as the identifiers above.
		r.HandleFunc("GET /media/{file...}", legacyGancioGone)
		// Gancio's RSS endpoints do have an unambiguous modern equivalent.
		r.HandleFunc("GET /feed/rss", legacyGancioRedirect("/feed/events.rss"))
		r.HandleFunc("GET /feed/rss/", legacyGancioRedirect("/feed/events.rss"))
		r.HandleFunc("GET /feed/rss/place/{id}", legacyGancioRedirect("/feed/events.rss"))
		r.HandleFunc("GET /feed/", legacyGancioRedirect("/feed/events.rss"))
		r.HandleFunc("GET /add", legacyGancioRedirect("/events/suggest"))
		r.HandleFunc("GET /", indexHandler(cfg, tmpls, db, client, i18n))
		r.HandleFunc("GET /events-more", eventsMoreHandler(tmpls, i18n, client))
		r.HandleFunc("GET /events-past", eventsPastHandler(tmpls, i18n, client))
		r.HandleFunc("GET /dashboard", dashboardHandler(cfg, tmpls, db, client, i18n))
		r.HandleFunc("GET /search", searchPageHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /search/results", searchResultsHandler(tmpls, i18n, client))
		r.HandleFunc("GET /search/geocode", geocodeHandler(cfg, db))
		r.HandleFunc("GET /search/geocode/search", nominatimGeocodeSearchHandler(cfg))
		r.HandleFunc("GET /search/geocode/reverse", nominatimGeocodeReverseHandler(cfg, db))
		r.HandleFunc("GET /events/{id}", eventHandler(cfg, db, tmpls, client, i18n))
		r.HandleFunc("GET /events/{id}/ap-event", requireAPSignature(cfg, apEventObjectHandler(cfg, client))) // #2022
		r.HandleFunc("POST /events/{id}/assign-org", adminRateLimit(eventAssignOrgHandler(cfg, client)))
		r.HandleFunc("POST /events/{id}/board", contactBoardPostHandler(cfg, db, client, i18n))
		// The board form's action URL is POST-only; crawlers that GET it got the
		// catch-all's 404 (#1354).
		r.HandleFunc("GET /events/{id}/board", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		})
		r.HandleFunc("GET /events/{id}/board/form-token", boardFormTokenHandler(cfg))
		r.HandleFunc("GET /api-internal/refresh-form-token", refreshFormTokenHandler(cfg))
		r.HandleFunc("POST /events/{id}/board/{post_id}/delete", contactBoardDeleteHandler(cfg, client))
		r.HandleFunc("POST /events/{id}/board/{post_id}/contact", contactBoardContactHandler(cfg, client))
		r.HandleFunc("GET /contact-posts/verify/{token}", contactBoardVerifyRedirect)
		r.HandleFunc("GET /contact-posts/delete/{token}", contactBoardDeleteRedirect)
		r.HandleFunc("GET /contact-posts/manage/{token}", contactManageGetHandler(cfg, db, tmpls, client, i18n))
		r.HandleFunc("POST /contact-posts/manage/{token}", contactManagePostHandler(cfg, client, i18n))
		r.HandleFunc("POST /contact-posts/manage/{token}/images", contactManageImageUploadHandler(client))
		r.HandleFunc("POST /contact-posts/manage/{token}/images/{img_id}/delete", contactManageImageDeleteHandler(client))
		r.HandleFunc("POST /contact-posts/manage/{token}/remember", contactManageRememberHandler(cfg, client))
		r.HandleFunc("POST /contact-posts/manage/{token}/forget", contactManageForgetHandler(cfg, client))
		handleConfirmLink(r, "/contact-requests/verify/{token}", cfg, tmpls, i18n, confirmContactRequestPage, contactRequestVerifyHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /checkin/{qr_token}", checkinGetHandler(cfg, tmpls, i18n))
		r.HandleFunc("POST /checkin/{qr_token}", checkinPostHandler(cfg, client))
		r.HandleFunc("POST /events/{id}/book", bookingPostHandler(cfg, client, i18n))
		handleConfirmLink(r, "/bookings/verify/{token}", cfg, tmpls, i18n, confirmBookingPage, bookingVerifyHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /board", boardHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /board/resend-manage", boardResendManageHandler(cfg, client, i18n))
		r.HandleFunc("POST /board/renew-session", boardRenewRequestHandler(cfg, client))
		handleConfirmLink(r, "/board/renew-session/{token}", cfg, tmpls, i18n, confirmBoardRenewPage, boardRenewUseHandler(client))
		r.HandleFunc("GET /tags", tagsIndexHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /tags/{slug}", tagHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /tags/{slug}/followers", requireAPSignature(cfg, tagFollowersHandler(cfg, db, client)))
		r.HandleFunc("POST /tags/{slug}/inbox", tagInboxHandler(cfg, db, client))
		r.HandleFunc("GET /api/v1/tags/search", tagSearchHandler(client))
		r.HandleFunc("GET /cities", citiesHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /city/{slug}", cityHubHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /c/{slug}", collectionHandler(cfg, tmpls, db, client, i18n)) // #2043, also .ics/.rss/.json
		r.HandleFunc("GET /city/{slug}/past-events", cityPastEventsHandler(tmpls, i18n, client))
		r.HandleFunc("GET /search/people", peopleSearchHandler(client))
		r.HandleFunc("GET /search/locations", locationSearchHandler(client))
		r.HandleFunc("GET /musicians", musiciansHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /musicians/{id}", musicianHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /instructors", instructorsHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /instructors/{id}", instructorHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /organizations", orgsHandler(cfg, tmpls, db, client, i18n))
		r.HandleFunc("GET /festivals", festivalsPageHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /impressum", impressumHandler(cfg, tmpls, i18n))
		r.HandleFunc("GET /privacy", legalPageHandler(cfg, tmpls, i18n, "privacy", "nav_privacy"))
		r.HandleFunc("GET /terms", legalPageHandler(cfg, tmpls, i18n, "terms", "nav_terms"))
		r.HandleFunc("GET /guide", guideHandler(cfg, tmpls, i18n))
		r.HandleFunc("GET /help", helpHandler(cfg, tmpls, i18n, help))
		r.HandleFunc("GET /agenda", agendaHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /watchlist", watchlistPageHandler(cfg, db, tmpls, i18n))
		r.HandleFunc("GET /sw.js", swHandler())
		r.HandleFunc("GET /offline", offlineHandler(cfg, tmpls, i18n))
		r.HandleFunc("POST /watchlist/events", watchlistLookupHandler(client))
		r.HandleFunc("GET /watchlist/form-token", watchlistFormTokenHandler())
		r.HandleFunc("POST /watchlist/save", watchlistSaveHandler(cfg, db))
		r.HandleFunc("GET /watchlist/load", watchlistLoadHandler(db))
		r.HandleFunc("POST /watchlist/feed", watchlistFeedCreateHandler(cfg, db))               // #2029
		r.HandleFunc("GET /watchlist/feed/{file}", watchlistFeedHandler(cfg, db, client, i18n)) // #2029

		r.HandleFunc("GET /login", loginPageHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /login", loginHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /logout", logoutHandler(cfg, client))
		r.HandleFunc("GET /lang", langHandler(i18n))
		r.HandleFunc("GET /settings", settingsPageHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /settings", settingsUpdateHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /settings/verify", settingsSendVerifyHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /settings/verify-telegram", settingsTelegramVerifyHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /settings/verify-matrix", settingsMatrixVerifyHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /settings/sessions/{id}/revoke", settingsSessionRevokeHandler(cfg, client))
		r.HandleFunc("POST /settings/apikeys/new", settingsCreateAPIKeyHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /settings/apikeys/{id}/delete", settingsDeleteAPIKeyHandler(cfg, client))
		r.HandleFunc("POST /settings/password", settingsChangePasswordHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /settings/magic-link", settingsMagicLinkHandler(cfg, client))
		r.HandleFunc("GET /settings/export", settingsExportHandler(cfg, client))
		r.HandleFunc("POST /settings/passkeys/register/begin", settingsPasskeyRegisterBeginHandler(cfg, client))
		r.HandleFunc("POST /settings/passkeys/register/finish", settingsPasskeyRegisterFinishHandler(cfg, client))
		r.HandleFunc("POST /settings/passkeys/{id}/delete", settingsPasskeyDeleteHandler(cfg, client))
		r.HandleFunc("GET /settings/oidc/{id}/link-start", oidcLinkStartHandler(cfg, client))
		r.HandleFunc("GET /settings/oidc/{id}/link-callback", oidcLinkCallbackHandler(cfg, client))
		r.HandleFunc("POST /settings/oidc/{id}/unlink", settingsOIDCIdentityDeleteHandler(cfg, client))
		r.HandleFunc("GET /settings/totp/setup", settingsTOTPSetupHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /settings/totp/confirm", settingsTOTPConfirmHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /settings/totp/disable", settingsTOTPDisableHandler(cfg, client))
		r.HandleFunc("POST /settings/delete", settingsDeleteAccountHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /magic", magicRequestHandler(cfg, tmpls, client, i18n))
		// Emailed one-time links: GET shows a confirm button, POST consumes (#1968).
		handleConfirmLink(r, "/login/magic/{token}", cfg, tmpls, i18n, confirmMagicLoginPage, magicLoginHandler(cfg, tmpls, client, i18n))
		handleConfirmLink(r, "/verify/{token}", cfg, tmpls, i18n, confirmVerifyPage, verifyEmailHandler(cfg, tmpls, client, i18n))

		r.HandleFunc("GET /admin/users", adminUsersHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /admin/users/bulk", adminRateLimit(adminUsersBulkHandler(cfg, client)))
		r.HandleFunc("POST /admin/users/{id}/disable", adminRateLimit(adminUserDisableHandler(cfg, client)))
		r.HandleFunc("POST /admin/users/{id}/magic-link", adminRateLimit(adminGenerateMagicLinkHandler(cfg, client)))
		r.HandleFunc("POST /admin/users/{id}/telegram/message", adminRateLimit(adminUserTelegramMessageHandler(cfg, client)))
		r.HandleFunc("POST /admin/users/{id}/role", adminRateLimit(adminUserRoleHandler(cfg, client)))
		r.HandleFunc("POST /admin/users/{id}/org", adminRateLimit(adminUserOrgHandler(cfg, client)))
		r.HandleFunc("POST /admin/invites/new", adminRateLimit(adminInviteCreateHandler(cfg, client)))
		r.HandleFunc("POST /admin/invites/{token}/revoke", adminRateLimit(adminInviteRevokeHandler(cfg, client)))
		r.HandleFunc("POST /admin/invites/{token}/resend", adminRateLimit(adminInviteResendHandler(cfg, client)))
		r.HandleFunc("POST /admin/publishers/new", adminRateLimit(adminPublisherCreateHandler(cfg, client)))
		r.HandleFunc("POST /admin/publishers/invite", adminRateLimit(adminPublisherInviteHandler(cfg, client)))
		r.HandleFunc("POST /admin/publishers/{id}/regenerate-key", adminRateLimit(adminPublisherRegenerateKeyHandler(cfg, client)))
		r.HandleFunc("POST /admin/publishers/{id}/reconnect-invite", adminRateLimit(adminPublisherReconnectLinkHandler(cfg, client)))
		r.HandleFunc("POST /admin/publishers/{id}/delete", adminRateLimit(adminPublisherDeleteHandler(cfg, client)))

		r.HandleFunc("GET /admin/events/{id}/bookings", adminBookingsHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /admin/bookings/{id}/approve", adminRateLimit(adminBookingApproveHandler(cfg, client)))
		r.HandleFunc("POST /admin/bookings/{id}/cancel", adminRateLimit(adminBookingCancelHandler(cfg, client)))
		r.HandleFunc("POST /admin/bookings/{id}/delete", adminRateLimit(adminBookingDeleteHandler(cfg, client)))
		r.HandleFunc("POST /admin/events/{id}/publish", adminRateLimit(adminEventPublishHandler(cfg, client)))
		r.HandleFunc("POST /admin/events/{id}/reject", adminRateLimit(adminEventRejectHandler(client, true)))    // #2026
		r.HandleFunc("POST /admin/events/{id}/unreject", adminRateLimit(adminEventRejectHandler(client, false))) // #2026
		r.HandleFunc("POST /admin/events/{id}/cancel", adminRateLimit(adminEventCancelHandler(cfg, client)))
		r.HandleFunc("POST /admin/events/{id}/pending-edit/approve", adminRateLimit(adminPendingEditHandler(cfg, client, true)))
		r.HandleFunc("POST /admin/events/{id}/pending-edit/reject", adminRateLimit(adminPendingEditHandler(cfg, client, false)))
		r.HandleFunc("POST /admin/events/{id}/delete", adminRateLimit(adminEventDeleteHandler(cfg, db, client)))
		r.HandleFunc("POST /admin/events/{id}/decline", adminRateLimit(adminEventDeclineHandler(client)))
		r.HandleFunc("POST /admin/events/merge", adminRateLimit(adminEventMergeHandler(cfg, db, client)))
		// #1427: compare & resolve a flagged possible-duplicate pair.
		r.HandleFunc("GET /admin/duplicates/{id}", adminDuplicatePageHandler(cfg, tmpls, client, i18n))
		// #2034: fediverse photos tagged with an event hashtag.
		r.HandleFunc("GET /admin/remote-images", adminRemoteImagesHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /admin/remote-images/{id}/approve", adminRateLimit(adminRemoteImageActionHandler(client, true)))
		r.HandleFunc("POST /admin/remote-images/{id}/delete", adminRateLimit(adminRemoteImageActionHandler(client, false)))
		r.HandleFunc("POST /admin/duplicates/{id}/save", adminRateLimit(adminDuplicateSaveHandler(client)))
		r.HandleFunc("POST /admin/duplicates/{id}/accept", adminRateLimit(adminDuplicateAcceptHandler(client)))
		r.HandleFunc("GET /admin/duplicates/{id}/status", adminDuplicateStatusHandler(client))
		r.HandleFunc("POST /admin/duplicates/{id}/clear", adminRateLimit(adminDuplicateClearHandler(client)))
		r.HandleFunc("POST /admin/events/bulk-publish", adminRateLimit(adminEventBulkPublishHandler(cfg, client)))
		r.HandleFunc("POST /admin/events/bulk-cancel", adminRateLimit(adminEventBulkCancelHandler(cfg, client)))
		r.HandleFunc("POST /admin/events/bulk-delete", adminRateLimit(adminEventBulkDeleteHandler(cfg, db, client)))
		r.HandleFunc("POST /admin/events/bulk-assign-location", adminRateLimit(adminEventBulkAssignLocationHandler(cfg, client)))
		r.HandleFunc("POST /admin/events/bulk-set-time", adminRateLimit(adminEventBulkSetTimeHandler(cfg, client)))
		r.HandleFunc("POST /admin/events/bulk-set-attributes", adminRateLimit(adminEventBulkSetAttributesHandler(cfg, client)))
		r.HandleFunc("POST /admin/events/bulk-conflicts", adminRateLimit(adminEventBulkConflictsHandler(client)))
		r.HandleFunc("POST /admin/events/bulk-assign-series", adminRateLimit(adminEventBulkAssignSeriesHandler(cfg, tmpls, client, i18n)))
		r.HandleFunc("POST /admin/events/bulk-recheck-source", adminRateLimit(adminEventBulkRecheckSourceHandler(cfg, client)))
		r.HandleFunc("POST /admin/events/{id}/image/delete", adminRateLimit(adminEventImageDeleteHandler(cfg, client)))
		r.HandleFunc("POST /admin/musicians/{id}/image/delete", adminRateLimit(adminMusicianImageDeleteHandler(cfg, client)))
		r.HandleFunc("POST /admin/musicians/{id}/avatar/delete", adminRateLimit(adminMusicianAvatarDeleteHandler(cfg, client)))
		r.HandleFunc("POST /admin/organizations/{id}/image/delete", adminRateLimit(adminOrgImageDeleteHandler(cfg, client)))
		r.HandleFunc("POST /admin/organizations/{id}/avatar/delete", adminRateLimit(adminOrgAvatarDeleteHandler(cfg, client)))
		r.HandleFunc("POST /admin/instructors/{id}/avatar/delete", adminRateLimit(adminInstructorAvatarDeleteHandler(cfg, client)))
		r.HandleFunc("GET /admin/events/maintenance", adminEventsMaintenanceHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /admin/events/export.csv", adminEventsExportHandler(cfg, client))
		r.HandleFunc("GET /admin/events", adminEventsHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /admin/events/import", adminImportEventsPageHandler(cfg, tmpls, i18n))
		r.HandleFunc("POST /admin/events/import", adminRateLimit(adminImportEventsHandler(cfg, tmpls, db, client, i18n)))
		r.HandleFunc("POST /admin/events/import/confirm", adminRateLimit(adminImportConfirmHandler(cfg, client)))
		r.HandleFunc("GET /admin/events/new", adminEventNewPageHandler(cfg, tmpls, db, client, i18n))
		r.HandleFunc("POST /admin/events/new", adminRateLimit(adminEventCreateHandler(cfg, tmpls, db, client, i18n)))
		r.HandleFunc("GET /admin/events/{id}/timetable", adminTimetablePageHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("PUT /admin/events/{id}/timetable", adminRateLimit(adminTimetableSaveHandler(client)))
		r.HandleFunc("PUT /admin/events/{id}/timetable/tracks", adminRateLimit(adminTimetableTracksSaveHandler(client)))
		r.HandleFunc("PUT /admin/events/{id}/timetable/room-order", adminRateLimit(adminTimetableRoomOrderSaveHandler(client)))
		r.HandleFunc("DELETE /admin/events/{id}/timetable", adminRateLimit(adminTimetableDeleteHandler(client)))
		r.HandleFunc("POST /admin/events/{id}/timetable/sync-times", adminRateLimit(adminTimetableSyncTimesHandler(client)))
		r.HandleFunc("GET /admin/events/{id}/description", adminEventDescriptionPageHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /admin/events/{id}/description", adminRateLimit(adminEventDescriptionSaveHandler(client)))
		r.HandleFunc("PUT /admin/events/{id}/locations/{location_id}", adminRateLimit(adminAddEventExtraLocationHandler(client)))
		r.HandleFunc("DELETE /admin/events/{id}/locations/{location_id}", adminRateLimit(adminRemoveEventExtraLocationHandler(client)))
		r.HandleFunc("PUT /admin/events/{id}/locations/{location_id}/primary", adminRateLimit(adminSetEventExtraLocationPrimaryHandler(client)))
		r.HandleFunc("GET /admin/events/{id}/edit", adminEventEditPageHandler(cfg, tmpls, db, client, i18n))
		r.HandleFunc("POST /admin/events/{id}/edit", adminRateLimit(adminEventSaveHandler(cfg, tmpls, db, client, i18n)))
		r.HandleFunc("POST /admin/events/{id}/assign-series", adminRateLimit(adminEventAssignSeriesHandler(cfg, client)))
		r.HandleFunc("POST /admin/events/{id}/remove-from-series", adminRateLimit(adminEventRemoveFromSeriesHandler(cfg, client)))
		r.HandleFunc("POST /admin/events/{id}/save-template", adminRateLimit(adminTemplateSaveHandler(cfg, db, client)))
		r.HandleFunc("GET /admin/events/template-assign", adminTemplateAssignPageHandler(cfg, tmpls, db, client, i18n))
		r.HandleFunc("POST /admin/events/template-assign", adminRateLimit(adminTemplateAssignApplyHandler(cfg, db, client)))
		r.HandleFunc("GET /admin/templates", adminTemplatesHandler(cfg, tmpls, db, client, i18n))
		r.HandleFunc("GET /admin/templates/new", adminTemplateNewPageHandler(cfg, tmpls, db, client, i18n))
		r.HandleFunc("POST /admin/templates/new", adminRateLimit(adminTemplateCreateHandler(cfg, tmpls, db, client, i18n)))
		r.HandleFunc("GET /admin/templates/{id}/edit", adminTemplateEditPageHandler(cfg, tmpls, db, client, i18n))
		r.HandleFunc("POST /admin/templates/{id}/edit", adminRateLimit(adminTemplateEditSaveHandler(cfg, tmpls, db, client, i18n)))
		r.HandleFunc("POST /admin/templates/{id}/delete", adminRateLimit(adminTemplateDeleteHandler(db)))
		r.HandleFunc("GET /admin/templates/{id}/data", adminTemplateDataHandler(db, client))
		r.HandleFunc("POST /admin/templates/{id}/pin", adminRateLimit(adminTemplatePinHandler(db)))
		r.HandleFunc("POST /admin/templates/{id}/unpin", adminRateLimit(adminTemplateUnpinHandler(db)))

		r.HandleFunc("GET /admin/organization/{slug}", adminOrgDashboardHandler(cfg, tmpls, db, client, i18n))
		r.HandleFunc("GET /admin/location/{id}", adminLocationDashboardHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /admin/instructor/{id}", adminInstructorDashboardHandler(cfg, tmpls, db, client, i18n))
		r.HandleFunc("GET /admin/musician/{id}", adminMusicianDashboardHandler(cfg, tmpls, db, client, i18n))
		r.HandleFunc("GET /admin/organizations", adminOrgsHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /admin/organizations/check-actor-name", adminOrgCheckActorNameHandler(cfg, client))
		r.HandleFunc("GET /admin/organizations/new", adminOrgNewPageHandler(cfg, tmpls, i18n))
		r.HandleFunc("POST /admin/organizations/new", adminRateLimit(adminOrgCreateHandler(cfg, tmpls, client, i18n)))
		r.HandleFunc("GET /admin/organizations/{id}/edit", adminOrgEditPageHandler(cfg, tmpls, client, i18n, db))
		r.HandleFunc("POST /admin/organizations/{id}/edit", adminRateLimit(adminOrgSaveHandler(cfg, tmpls, db, client, i18n)))
		r.HandleFunc("POST /admin/organizations/{id}/delete", adminRateLimit(adminOrgDeleteHandler(cfg, db, client)))
		r.HandleFunc("GET /admin/organizations/{id}/merge", adminOrgMergePageHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /admin/organizations/{id}/merge", adminRateLimit(adminOrgMergeSubmitHandler(cfg, tmpls, db, client, i18n)))
		r.HandleFunc("POST /admin/organizations/{id}/run-feeds", adminRateLimit(adminOrgRunFeedsHandler(cfg, client)))
		r.HandleFunc("POST /admin/organizations/{id}/redeliver", adminRateLimit(adminOrgRedeliverHandler(cfg, db, client)))
		r.HandleFunc("POST /admin/organizations/{id}/members", adminRateLimit(adminOrgMemberHandler(cfg, client)))
		r.HandleFunc("POST /admin/organizations/{id}/locations", adminRateLimit(adminOrgLocationsHandler(cfg, client)))
		r.HandleFunc("POST /admin/organizations/{id}/follow", adminRateLimit(adminOrgFollowHandler(cfg, db, client)))
		r.HandleFunc("POST /admin/organizations/{id}/unfollow", adminRateLimit(adminOrgUnfollowHandler(cfg, db, client)))

		r.HandleFunc("GET /admin/series", adminSeriesListHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /admin/series/new", adminSeriesNewPageHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /admin/series/new", adminRateLimit(adminSeriesCreateHandler(cfg, client)))
		r.HandleFunc("GET /admin/series/{id}", adminSeriesEditPageHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /admin/series/{id}/edit", adminRateLimit(adminSeriesSaveHandler(cfg, client)))
		r.HandleFunc("POST /admin/series/{id}/descriptions", adminRateLimit(adminSeriesSaveDescriptionsHandler(cfg, client)))
		r.HandleFunc("POST /admin/series/{id}/delete", adminRateLimit(adminSeriesDeleteHandler(cfg, client)))
		r.HandleFunc("POST /admin/series/{id}/add-date", adminRateLimit(adminSeriesAddDateHandler(cfg, client)))
		r.HandleFunc("POST /admin/series/{id}/add-dates", adminRateLimit(adminSeriesAddDatesHandler(cfg, client))) // #2037
		r.HandleFunc("GET /admin/api/series/date-rule", adminSeriesDateRuleHandler(client))                        // #2037
		r.HandleFunc("POST /admin/series/{id}/token/regenerate", adminRateLimit(adminSeriesRegenerateTokenHandler(cfg, client)))
		r.HandleFunc("POST /admin/series/{id}/token/revoke", adminRateLimit(adminSeriesRevokeTokenHandler(cfg, client)))
		r.HandleFunc("POST /admin/series/{id}/apply-to-events", adminRateLimit(adminSeriesApplyToEventsHandler(cfg, client)))
		r.HandleFunc("POST /admin/series/{id}/apply-conflicts", adminRateLimit(adminSeriesApplyConflictsHandler(client)))
		r.HandleFunc("POST /admin/series/{id}/image", adminRateLimit(adminSeriesImageUploadHandler(cfg, client)))
		r.HandleFunc("POST /admin/series/{id}/image/delete", adminRateLimit(adminSeriesImageDeleteHandler(cfg, client)))
		r.HandleFunc("GET /series_token/{token}", seriesTokenPageHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /series_token/{token}/events/{eventID}/description", seriesTokenSaveDescriptionHandler(cfg, client))

		r.HandleFunc("GET /admin/collections", adminCollectionsHandler(cfg, tmpls, client, i18n)) // #2043
		r.HandleFunc("GET /admin/collections/new", adminCollectionNewHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /admin/collections/{id}/edit", adminCollectionEditHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /admin/collections", adminRateLimit(adminCollectionSaveHandler(cfg, tmpls, client, i18n)))
		r.HandleFunc("POST /admin/collections/preview", adminRateLimit(adminCollectionPreviewHandler(client)))
		r.HandleFunc("POST /admin/collections/{id}", adminRateLimit(adminCollectionSaveHandler(cfg, tmpls, client, i18n)))
		r.HandleFunc("POST /admin/collections/{id}/delete", adminRateLimit(adminCollectionDeleteHandler(client)))
		r.HandleFunc("GET /admin/dances", adminDancesHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /admin/dances", adminRateLimit(adminDanceCreateHandler(cfg, client)))
		r.HandleFunc("POST /admin/dances/{id}/edit", adminRateLimit(adminDanceEditHandler(cfg, client)))
		r.HandleFunc("POST /admin/dances/{id}/delete", adminRateLimit(adminDanceDeleteHandler(cfg, client)))

		r.HandleFunc("GET /admin/category-mappings", adminCategoryMappingsHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /admin/category-mappings", adminRateLimit(adminCategoryMappingCreateHandler(cfg, client)))
		r.HandleFunc("POST /admin/category-mappings/delete", adminRateLimit(adminCategoryMappingDeleteHandler(cfg, client)))

		r.HandleFunc("GET /admin/oidc-providers", adminOIDCProvidersHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /admin/oidc-providers", adminRateLimit(adminOIDCProviderCreateHandler(cfg, client)))
		r.HandleFunc("POST /admin/oidc-providers/delete", adminRateLimit(adminOIDCProviderDeleteHandler(cfg, client)))

		r.HandleFunc("GET /oidc/{id}/start", oidcStartHandler(cfg, client))
		r.HandleFunc("GET /oidc/{id}/callback", oidcCallbackHandler(cfg, client))

		r.HandleFunc("GET /admin/management", adminManagementHandler(cfg, tmpls, i18n))
		r.HandleFunc("GET /admin/recent-changes", adminRecentChangesHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /admin/info", adminInfoHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /admin/stats", adminStatsHandler(cfg, tmpls, client, i18n))

		r.HandleFunc("GET /admin/fetchurls", adminFetchurlsHandler(cfg, tmpls, db, client, i18n))
		r.HandleFunc("GET /admin/fetchurls/new", adminFetchurlNewPageHandler(cfg, tmpls, db, client, i18n))
		r.HandleFunc("POST /admin/fetchurls/new", adminRateLimit(adminFetchurlNewPostHandler(cfg, tmpls, db, client, i18n)))
		r.HandleFunc("POST /admin/fetchurls/bulk", adminRateLimit(adminFetchurlBulkHandler(cfg, client)))
		r.HandleFunc("GET /admin/fetchurls/{id}/edit", adminFetchurlEditPageHandler(cfg, tmpls, db, client, i18n))
		r.HandleFunc("POST /admin/fetchurls/{id}/edit", adminRateLimit(adminFetchurlSaveHandler(cfg, tmpls, db, client, i18n)))
		r.HandleFunc("POST /admin/fetchurls/{id}/delete", adminRateLimit(adminFetchurlDeleteHandler(cfg, db, client)))
		r.HandleFunc("POST /admin/fetchurls/{id}/run", adminRateLimit(adminFetchurlRunHandler(cfg, client)))
		// Polling is read-only and frequent, so it skips the write rate limit (#1709).
		r.HandleFunc("GET /admin/fetchurls/{id}/run/{job}", adminFetchurlRunJobHandler(cfg, client))
		r.HandleFunc("POST /admin/fetchurls/{id}/robots-ack", adminRateLimit(adminFetchurlRobotsAckHandler(cfg, client)))

		// Pending feed-suggestion review (#1333 phase 2).
		r.HandleFunc("GET /admin/fetchurl-suggestions", adminFetchurlSuggestionsHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /admin/fetchurl-suggestions/{id}/approve", adminRateLimit(adminFetchurlSuggestionApproveHandler(client)))
		r.HandleFunc("POST /admin/fetchurl-suggestions/{id}/reject", adminRateLimit(adminFetchurlSuggestionRejectHandler(client)))

		r.HandleFunc("POST /admin/api/musician/quick-create", adminRateLimit(adminMusicianQuickCreateHandler(client)))
		r.HandleFunc("POST /admin/api/instructor/quick-create", adminRateLimit(adminInstructorQuickCreateHandler(client)))
		r.HandleFunc("GET /admin/api/musicbrainz/search", musicBrainzSearchHandler(cfg))
		r.HandleFunc("GET /admin/api/musicbrainz/artist/{mbid}", musicBrainzArtistHandler(cfg))
		r.HandleFunc("GET /admin/api/discogs/search", discogsSearchHandler(cfg))
		r.HandleFunc("GET /admin/api/wikidata/qid", wikidataQIDHandler(cfg))
		r.HandleFunc("GET /admin/musicians", musicianEntity.List(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /admin/musicians/new", musicianEntity.NewPage(cfg, tmpls, i18n))
		r.HandleFunc("POST /admin/musicians/new", adminRateLimit(musicianEntity.Create(cfg, tmpls, client, i18n)))
		r.HandleFunc("GET /admin/musicians/{id}/edit", musicianEntity.EditPage(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /admin/musicians/{id}/edit", adminRateLimit(musicianEntity.Save(cfg, tmpls, client, i18n)))
		r.HandleFunc("POST /admin/musicians/{id}/delete", adminRateLimit(musicianEntity.Delete(cfg, client)))

		r.HandleFunc("GET /admin/instructors", instructorEntity.List(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /admin/instructors/new", instructorEntity.NewPage(cfg, tmpls, i18n))
		r.HandleFunc("POST /admin/instructors/new", adminRateLimit(instructorEntity.Create(cfg, tmpls, client, i18n)))
		r.HandleFunc("GET /admin/instructors/{id}/edit", instructorEntity.EditPage(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /admin/instructors/{id}/edit", adminRateLimit(instructorEntity.Save(cfg, tmpls, client, i18n)))
		r.HandleFunc("POST /admin/instructors/{id}/delete", adminRateLimit(instructorEntity.Delete(cfg, client)))

		r.HandleFunc("GET /admin/locations", adminLocationsHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /admin/locations/maintenance", adminLocationMaintenanceHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /admin/locations/new", adminLocationNewPageHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /admin/locations/new", adminRateLimit(adminLocationCreateHandler(cfg, tmpls, client, i18n)))
		r.HandleFunc("POST /admin/locations/bulk-assign", adminRateLimit(adminLocationBulkAssignHandler(cfg, client)))
		r.HandleFunc("POST /admin/locations/merge", adminRateLimit(adminLocationMergeHandler(cfg, client)))
		r.HandleFunc("GET /admin/locations/{id}/json", adminLocationJSONHandler(client))
		r.HandleFunc("POST /admin/locations/{id}/update-json", adminRateLimit(adminLocationUpdateJSONHandler(cfg, client)))
		r.HandleFunc("GET /admin/locations/{id}/edit", adminLocationEditPageHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("POST /admin/locations/{id}/edit", adminRateLimit(adminLocationSaveHandler(cfg, tmpls, client, i18n)))
		r.HandleFunc("POST /admin/locations/{id}/delete", adminRateLimit(adminLocationDeleteHandler(cfg, client)))
		r.HandleFunc("POST /admin/locations/{id}/assign-org", adminRateLimit(adminLocationAssignOrgHandler(cfg, client)))
		r.HandleFunc("POST /admin/locations/{id}/assign-orgs", adminRateLimit(adminLocationConflictAssignOrgsHandler(cfg, client)))
		r.HandleFunc("POST /admin/locations/{id}/rooms/new", adminRateLimit(adminLocationRoomCreateHandler(cfg, client)))
		r.HandleFunc("POST /admin/locations/{id}/rooms/{room_id}/delete", adminRateLimit(adminLocationRoomDeleteHandler(cfg, client)))
		r.HandleFunc("POST /admin/locations/{id}/rooms/{room_id}/quick-edit", adminRateLimit(adminRoomQuickEditHandler(client)))
		r.HandleFunc("POST /admin/locations/{id}/plan-position", adminRateLimit(adminLocationPlanPositionHandler(cfg, client)))
		r.HandleFunc("POST /admin/locations/{id}/site-plan", adminRateLimit(adminLocationSitePlanUploadHandler(cfg, client)))
		r.HandleFunc("POST /admin/locations/{id}/site-plan/delete", adminRateLimit(adminLocationSitePlanDeleteHandler(cfg, client)))
		r.HandleFunc("POST /admin/api/location/{id}/room/quick-create", adminRateLimit(adminRoomQuickCreateHandler(client)))
		r.HandleFunc("GET /admin/api/org/{id}/venue-picks", adminVenuePicksHandler(client)) // #2038

		r.HandleFunc("GET /admin/enrich", adminEnrichPageHandler(cfg, tmpls, db, client, i18n))
		r.HandleFunc("POST /admin/enrich/preview", adminRateLimit(adminEnrichPreviewHandler(cfg, tmpls, db, client, i18n)))
		r.HandleFunc("POST /admin/enrich/apply", adminRateLimit(adminEnrichApplyHandler(cfg, client)))
		r.HandleFunc("POST /admin/enrich/city-aliases/new", adminRateLimit(adminEnrichAliasNewHandler(db)))
		r.HandleFunc("POST /admin/enrich/city-aliases/{id}/delete", adminRateLimit(adminEnrichAliasDeleteHandler(db)))
		r.HandleFunc("POST /admin/enrich/country-aliases/new", adminRateLimit(genericAliasNewHandler(db, "country_aliases", []string{"alias", "canonical"})))
		r.HandleFunc("POST /admin/enrich/country-aliases/{id}/delete", adminRateLimit(genericAliasDeleteHandler(db, "country_aliases")))
		r.HandleFunc("POST /admin/enrich/region-aliases/new", adminRateLimit(genericAliasNewHandler(db, "region_aliases", []string{"country_code", "alias", "canonical"})))
		r.HandleFunc("POST /admin/enrich/region-aliases/{id}/delete", adminRateLimit(genericAliasDeleteHandler(db, "region_aliases")))

		// Syndication (#971, #953)
		r.HandleFunc("GET /admin/orgs/{id}/syndication", adminSyndicationGetHandler(cfg, client))
		r.HandleFunc("POST /admin/orgs/{id}/syndication", adminRateLimit(adminSyndicationSaveHandler(cfg, client)))
		r.HandleFunc("GET /admin/orgs/{id}/telegram", adminOrgTelegramGetHandler(client))                   // #1945
		r.HandleFunc("POST /admin/orgs/{id}/telegram", adminRateLimit(adminOrgTelegramSaveHandler(client))) // #1945
		r.HandleFunc("POST /admin/events/{id}/syndicate/{platform}", adminRateLimit(adminSyndicatePlatformHandler(cfg, client)))
		r.HandleFunc("GET /admin/events/{id}/syndication", adminGetSyncStatusHandler(cfg, client))
		r.HandleFunc("GET /admin/events/{id}/share-text", adminEventShareTextHandler(client, i18n))

		r.HandleFunc("GET /embed/events", embedEventsHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /display", displayHandler(cfg, tmpls, displayDB{db}, client, i18n))            // #2035
		r.HandleFunc("GET /display/events.json", displayEventsHandler(cfg, displayDB{db}, client, i18n)) // #2035
		r.HandleFunc("GET /embed/event/{id}", embedEventHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /embed/timetable/{id}", embedTimetableHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /embed/org/{slug}", embedOrgHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /embed/collection/{slug}", embedCollectionHandler(cfg, tmpls, client, i18n)) // #2043
		r.HandleFunc("GET /embed/next", embedNextHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /embed/calendar", embedCalendarHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /embed/locations", embedLocationsHandler(cfg, tmpls, client, i18n))
		r.HandleFunc("GET /embed/manifest.json", embedManifestHandler(cfg))

		indexNowDisabled.Store(cfg.NoIndex)
		return noindexMiddleware(cfg.NoIndex)(authRefreshMiddleware(client)(dashboardAttentionMiddleware(client)(certAuthMiddleware(cfg, client)(adminAuthMiddleware(feedRouter(cfg, db, client, i18n)(r))))))
	}

	i18n := loadI18n(cfg.I18nFile)
	setAPNoteStrings(i18n) // #2032

	var live liveHandler
	live.store(buildHandler(cfg, i18n))

	// Reload config+i18n on SIGHUP without restarting the server.
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGHUP)
		for range sig {
			newCfg := reloadConfig(cfg.configPath)
			if newCfg == nil {
				logging.Errorf("reload failed, keeping current configuration")
				continue
			}
			newI18n := loadI18n(newCfg.I18nFile)
			setAPNoteStrings(newI18n)
			live.store(buildHandler(newCfg, newI18n))
			logging.Infof("configuration reloaded")
		}
	}()

	relayActor, err := ensureRelayActor(db, cfg.RelayActorName)
	if err != nil {
		logging.Errorf("relay actor init: %v", err)
	} else {
		setKeyFetchSigner(actorKeyID(cfg, relayActor.OrgSlug), relayActor.PrivateKeyPEM)
	}
	// Warm the tag vocabulary for the ActivityPub builders (#1942); until it
	// loads they emit only slug-derived hashtags. Page renders refresh it.
	go func() {
		if _, err := client.GetTags(context.Background()); err != nil {
			logging.Warnf("tag vocabulary not loaded at startup: %v", err)
		}
	}()
	go startDelivery(cfg, db, client, relayActor)
	go startExternalOverlay(cfg, client)
	startFlashSweeper()
	startDataRetentionSweep(cfg, db)
	startTileCacheSweeper(cfg) // #2047

	logging.Infof("dansal-web %s (built %s) listening on %s (domain: %s, public base URL: %s, timeouts: read=%ds write=%ds idle=%ds)",
		Version, BuildTime, cfg.Listen, cfg.Domain, cfg.publicBaseURL(), cfg.ReadTimeoutSecs, cfg.WriteTimeoutSecs, cfg.IdleTimeoutSecs)
	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           malformedQueryMiddleware(panicRecoveryMiddleware(securityHeadersMiddleware(htmlCacheControlMiddleware(fetchMetadataMiddleware(&live))))),
		ReadHeaderTimeout: time.Duration(cfg.ReadHeaderTimeoutSecs) * time.Second,
		ReadTimeout:       time.Duration(cfg.ReadTimeoutSecs) * time.Second,
		WriteTimeout:      time.Duration(cfg.WriteTimeoutSecs) * time.Second,
		IdleTimeout:       time.Duration(cfg.IdleTimeoutSecs) * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()

	<-ctx.Done()
	stop()
	logging.Infof("web server shutting down...")
	shutCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		logging.Errorf("web server shutdown error: %v", err)
	}
	logging.Infof("web server stopped")
}

// baselineCSP builds the per-request CSP header. #1141/#1147: every <script>
// element in the templates now carries nonce="{{$.Nonce}}" — inline blocks
// (step 1) and, since #1149 converted every onclick=/onchange=/onsubmit=/
// oninput=/onkeydown=/onfocus=/onload= attribute to the delegated data-fn
// dispatcher, every remaining external <script src> tag too (Leaflet,
// flatpickr — both self-hosted now, #1329/#1448, no external script host
// left at all). script-src therefore drops 'unsafe-inline' in favor of
// 'nonce-<value>' 'strict-dynamic': a nonce'd script is trusted, and any
// script IT creates dynamically (e.g. admin_event_form.html's deferred
// Leaflet loader) inherits that trust automatically, without needing its own
// nonce or a host allowlist entry. style-src keeps 'unsafe-inline' regardless
// (inline style= attributes are lower risk and out of scope for #1141).
// img-src allows https: for map tiles (OpenStreetMap/CARTO) and data: for
// inline SVG/icons.
func baselineCSP(nonce string) string {
	return "default-src 'self'; " +
		"img-src 'self' data: https:; " +
		"font-src 'self' data:; " +
		"style-src 'self' 'unsafe-inline'; " +
		"script-src 'self' 'nonce-" + nonce + "' 'strict-dynamic'; " +
		// #1589: the service worker script is same-origin. worker-src is set
		// explicitly, since strict-dynamic does not cover worker scripts.
		"worker-src 'self'; " +
		// #1313: Nominatim/MusicBrainz/Discogs/Wikidata are no longer called
		// from the browser — all four are proxied server-side now (geocode.go,
		// enrichment_proxy.go), so the browser only ever needs 'self' here.
		"connect-src 'self'; " +
		"object-src 'none'; base-uri 'self'; form-action 'self'; "
}

// cspNonceKey is the context key securityHeadersMiddleware stores the
// per-request CSP nonce under; nonceFromRequest reads it back so tmplData and
// the embed handlers can put the same value the header advertises into the
// template's nonce="" attributes.
type cspNonceKey struct{}

// newCSPNonce returns a fresh base64-encoded 128-bit random nonce, suitable
// for both the Content-Security-Policy header and a matching nonce="" attribute.
func newCSPNonce() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand failing is effectively unrecoverable; a predictable
		// fallback would silently defeat the nonce's purpose, so panic loudly
		// instead (caught by panicRecoveryMiddleware as a 500).
		panic("csp nonce: crypto/rand: " + err.Error())
	}
	return base64.RawStdEncoding.EncodeToString(b)
}

// nonceFromRequest returns the CSP nonce securityHeadersMiddleware generated
// for this request, or "" if called outside that middleware (e.g. in a test).
func nonceFromRequest(r *http.Request) string {
	if v, ok := r.Context().Value(cspNonceKey{}).(string); ok {
		return v
	}
	return ""
}

// malformedQueryMiddleware rejects requests whose raw query string contains a
// literal '?' character. A second '?' can only appear through a bot following
// malformed hreflang links (e.g. /organizations?lang=uk?lang=de). No
// legitimate browser ever generates such a URL (#1091).
func malformedQueryMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.RawQuery, "?") {
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// panicRecoveryMiddleware recovers from a panic anywhere downstream, logs the
// stack trace with the request method/path, and writes a generic 500 instead
// of letting net/http kill the connection with a bare stack trace (#991). It
// is outermost so it also covers a panic inside securityHeadersMiddleware.
func panicRecoveryMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				logging.Errorf("panic: %v method=%s path=%s\n%s", rec, r.Method, r.URL.Path, debug.Stack())
				http.Error(w, "Internal server error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// corpAllowCrossOrigin lists path prefixes for static assets that are
// deliberately hotlinked/embedded from other origins: the site logo/banner/
// favicon/AI badge, and the relay actor's avatar/banner shown on remote
// Mastodon/Fediverse profiles (#1148). These are the only dansal_web
// subresources a browser plausibly loads via a cross-origin <img>/<link>.
var corpAllowCrossOrigin = []string{
	"/favicon.svg", "/favicon.ico", "/apple-touch-icon.png", "/logo.avif", "/banner.avif",
	"/relay-icon", "/relay-banner", "/ai-badge",
}

// corpSameOrigin lists path prefixes for private/session-bound areas where
// Cross-Origin-Resource-Policy: same-origin is unambiguously safe: nothing
// under them is meant to be fetched (no-cors) from another origin.
var corpSameOrigin = []string{"/admin/", "/settings", "/internal/"}

// corpForPath returns the Cross-Origin-Resource-Policy value for path, or ""
// to omit the header entirely (#1148). Most of dansal_web's surface —
// ordinary HTML pages, ActivityPub actor/webfinger/inbox JSON, embed pages —
// is intentionally left unset rather than forced to 'same-origin': CORP only
// governs no-cors subresource fetches (img/script/no-cors fetch), not
// top-level navigation or iframe loads, and federation JSON is fetched
// server-to-server (CORP is a browser-only mechanism), so blanket
// same-origin would add no real protection there while risking false
// positives if that assumption ever changes. See #1148 for the audit.
func corpForPath(path string) string {
	for _, p := range corpAllowCrossOrigin {
		if strings.HasPrefix(path, p) {
			return "cross-origin"
		}
	}
	for _, p := range corpSameOrigin {
		if strings.HasPrefix(path, p) {
			return "same-origin"
		}
	}
	return ""
}

// securityHeadersMiddleware sets X-Frame-Options, Content-Security-Policy,
// and (route-aware) Cross-Origin-Resource-Policy. X-Content-Type-Options,
// Referrer-Policy, Permissions-Policy, HSTS, and Cross-Origin-Opener-Policy
// are deliberately NOT set here: nginx (deploy/nginx/dansal.conf) already
// applies them unconditionally to every response in this server block,
// including ones proxied to the API and ones nginx itself generates (errors,
// rate limits) that never reach this middleware at all — setting them here
// too produced duplicate, and for Permissions-Policy actually conflicting,
// header lines (#1142). X-Frame-Options, CSP, and CORP stay app-side because
// they're path-dependent (/embed/* needs different framing rules than
// everything else, and CORP differs for static assets vs. admin pages) —
// nginx no longer sets X-Frame-Options at all, precisely so this per-path
// value is the only one that reaches the client.
func securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nonce := newCSPNonce()
		r = r.WithContext(context.WithValue(r.Context(), cspNonceKey{}, nonce))
		csp := baselineCSP(nonce)
		// Embed pages must be iframeable by any origin; all other pages restrict to same-origin.
		if strings.HasPrefix(r.URL.Path, "/embed/") {
			w.Header().Set("Content-Security-Policy", csp+"frame-ancestors *")
		} else {
			w.Header().Set("X-Frame-Options", "SAMEORIGIN")
			w.Header().Set("Content-Security-Policy", csp+"frame-ancestors 'self'")
		}
		if corp := corpForPath(r.URL.Path); corp != "" {
			w.Header().Set("Cross-Origin-Resource-Policy", corp)
		}
		next.ServeHTTP(w, r)
	})
}

// fetchMetadataMiddleware rejects state-changing requests that carry a
// Sec-Fetch-Site header indicating a cross-site origin (#1138).
//
// Modern browsers attach Sec-Fetch-Site on every request. When the header is
// present and the value is "cross-site", the request did not originate from
// this site and must not mutate state — it is an attempted CSRF. Requests
// without the header (older browsers, curl, server-to-server) pass through
// unchanged so the existing form-token defence remains the primary guard.
//
// "same-site" is also allowed: the admin uses the same registrable domain and
// sub-paths such as the webmin UI may POST to the main site from a sibling
// subdomain. "none" covers top-level navigations (e.g. a form POST from a
// bookmark) which are legitimate.
func fetchMetadataMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if site := r.Header.Get("Sec-Fetch-Site"); site == "cross-site" {
			switch r.Method {
			case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
				htmlError(w, r, http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// noindexMiddleware sets X-Robots-Tag: noindex, nofollow on every response
// of a noindex instance (web.yaml noindex, #1940). The header also covers
// non-HTML responses (feeds, images, .ics) that a robots meta tag can't.
func noindexMiddleware(on bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if !on {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Robots-Tag", "noindex, nofollow")
			next.ServeHTTP(w, r)
		})
	}
}
