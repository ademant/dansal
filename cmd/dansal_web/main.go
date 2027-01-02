package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ademant/dansal/internal/bg"
	"github.com/ademant/dansal/internal/logging"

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
	setAdminAllowedDomains(cfg)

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

	i18n := loadI18n(cfg.I18nFile)
	setAPNoteStrings(i18n) // #2032

	var live liveHandler
	live.store(buildHandler(cfg, i18n, tmpls, db, client))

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
			live.store(buildHandler(newCfg, newI18n, tmpls, db, client))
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
	go startExternalCalendars(cfg, client) // #2392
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
	// #2420/#2429: background work ends before web.db closes.
	bg.Shutdown(shutCtx)
	if err := db.Close(); err != nil {
		logging.Errorf("close web.db: %v", err)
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
