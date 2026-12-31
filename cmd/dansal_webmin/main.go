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
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ademant/dansal/internal/instance"
	"github.com/ademant/dansal/internal/webcommon"
)

var httpClient = &http.Client{Timeout: 15 * time.Second}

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
	printVersion := flag.Bool("version", false, "print version and build date then exit")

	tag := "dansal-webmin"
	if inst := instance.FromConfigArg(); inst != "" {
		tag = "dansal-webmin@" + inst
	}
	logging.Setup(tag)

	cfg := loadConfig()
	if err := logging.SetLevel(cfg.LogLevel); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	logging.Infof("log level set: %s", cfg.LogLevel)

	if *printVersion {
		fmt.Printf("dansal-webmin %s (built %s)\n", Version, BuildTime)
		os.Exit(0)
	}

	tmpls := loadTemplates()
	// #1922: a configured but unusable web DB stops the start; an empty
	// web_db_path keeps the site-config pages disabled, as documented.
	webDB, err := openWebDB(cfg.WebDBPath)
	if err != nil {
		log.Fatalf("startup: %v", err)
	}
	if webDB == nil {
		logging.Infof("web db disabled (web_db_path empty)")
	} else {
		logging.Infof("web db OK: %s", cfg.WebDBPath)
	}
	// #1461: one-time, idempotent backfill from the pre-#1461 single-blob
	// home_intro/default_desc_* site settings into per-language rows. Safe
	// to also run from dansal-web's startup (see MigrateLegacyLangBlob).
	// A failure keeps the legacy value and is retried on the next start (#1921).
	for _, key := range []string{"home_intro", "default_desc_ball", "default_desc_workshop", "default_desc_festival"} {
		if err := webcommon.MigrateLegacyLangBlob(webDB, key, legalPageLangs); err != nil {
			logging.Errorf("startup: %v", err)
		}
	}

	buildHandler := func(cfg *Config) http.Handler {
		mux := http.NewServeMux()
		mux.HandleFunc("GET /static/qrcode.min.js", qrcodeJSHandler)
		mux.HandleFunc("GET /login", loginPageHandler(cfg, tmpls))
		mux.HandleFunc("POST /login", loginPostHandler(cfg, tmpls))
		mux.HandleFunc("POST /logout", logoutHandler(cfg))
		mux.HandleFunc("GET /", requireLogin(cfg, dashboardHandler(cfg, tmpls)))
		mux.HandleFunc("GET /users", requireLogin(cfg, usersPageHandler(cfg, tmpls)))
		mux.HandleFunc("GET /users/{email}/sessions", requireLogin(cfg, userSessionsPageHandler(cfg, tmpls)))
		mux.HandleFunc("POST /users/{email}/sessions/{id}/revoke", requireLogin(cfg, userRevokeSessionHandler(cfg)))
		mux.HandleFunc("POST /users/{email}/magic-link", requireLogin(cfg, userMagicLinkHandler(cfg)))
		mux.HandleFunc("POST /users/{email}/invite-admin", requireLogin(cfg, userInviteAdminHandler(cfg)))
		mux.HandleFunc("GET /notifications", requireLogin(cfg, notificationsPageHandler(cfg, tmpls)))
		mux.HandleFunc("POST /notifications/smtp", requireLogin(cfg, notificationsSMTPSaveHandler(cfg)))
		mux.HandleFunc("POST /notifications/smtp-test", requireLogin(cfg, notificationsSMTPTestHandler(cfg)))
		mux.HandleFunc("POST /notifications/telegram-test", requireLogin(cfg, notificationsTelegramTestHandler(cfg)))
		mux.HandleFunc("POST /notifications/matrix-login", requireLogin(cfg, notificationsMatrixLoginHandler(cfg)))
		mux.HandleFunc("POST /notifications/matrix-test", requireLogin(cfg, notificationsMatrixTestHandler(cfg)))
		mux.HandleFunc("POST /notifications/telegram", requireLogin(cfg, notificationsTelegramSaveHandler(cfg)))
		mux.HandleFunc("POST /notifications/telegram-group", requireLogin(cfg, notificationsTelegramGroupSaveHandler(cfg))) // #1944
		mux.HandleFunc("POST /notifications/matrix", requireLogin(cfg, notificationsMatrixSaveHandler(cfg)))
		mux.HandleFunc("POST /notifications/matrix-rooms", requireLogin(cfg, notificationsMatrixRoomsSaveHandler(cfg))) // #2136
		mux.HandleFunc("POST /notifications/heartbeat", requireLogin(cfg, notificationsHeartbeatSaveHandler(cfg)))
		mux.HandleFunc("GET /maintenance", requireLogin(cfg, maintenancePageHandler(cfg, tmpls)))
		mux.HandleFunc("POST /maintenance/vacuum", requireLogin(cfg, maintenanceVacuumHandler(cfg)))
		mux.HandleFunc("POST /maintenance/prune-images", requireLogin(cfg, maintenancePruneImagesHandler(cfg)))
		mux.HandleFunc("POST /maintenance/fetch-all", requireLogin(cfg, maintenanceFetchAllHandler(cfg)))
		mux.HandleFunc("POST /maintenance/backup", requireLogin(cfg, maintenanceBackupHandler(cfg)))
		mux.HandleFunc("POST /maintenance/restore", requireLogin(cfg, maintenanceRestoreHandler(cfg)))
		mux.HandleFunc("GET /site-config", requireLogin(cfg, siteConfigPageHandler(cfg, tmpls, webDB)))
		mux.HandleFunc("POST /site-config", requireLogin(cfg, siteConfigSaveHandler(cfg, webDB)))
		mux.HandleFunc("POST /site-config/legal-text", requireLogin(cfg, siteConfigLegalTextSaveHandler(webDB)))
		mux.HandleFunc("GET /site-config/legal-text/export", requireLogin(cfg, siteConfigLegalTextExportHandler(webDB)))
		mux.HandleFunc("POST /site-config/legal-text/import", requireLogin(cfg, siteConfigLegalTextImportHandler(webDB)))
		mux.HandleFunc("POST /site-config/relay/assets", requireLogin(cfg, siteConfigRelayAssetsHandler(cfg)))
		mux.HandleFunc("POST /site-config/relay/redeliver", requireLogin(cfg, siteConfigRelayRedeliverHandler(cfg)))
		mux.HandleFunc("POST /site-config/timezone", requireLogin(cfg, siteConfigTimezoneHandler(cfg)))
		mux.HandleFunc("POST /site-config/places/import", requireLogin(cfg, siteConfigPlacesImportHandler(cfg, webDB)))
		mux.HandleFunc("GET /bot-stats", requireLogin(cfg, botStatsPageHandler(cfg, tmpls)))
		mux.HandleFunc("GET /fediverse", requireLogin(cfg, fediversePageHandler(cfg, tmpls, webDB))) // #2031
		mux.HandleFunc("POST /fediverse/{host}/refresh", requireLogin(cfg, fediverseActionHandler(webDB, "refresh")))
		mux.HandleFunc("POST /fediverse/{host}/block", requireLogin(cfg, fediverseActionHandler(webDB, "block")))
		mux.HandleFunc("POST /fediverse/{host}/unblock", requireLogin(cfg, fediverseActionHandler(webDB, "unblock")))
		return mux
	}

	go watchCRL(cfg) // #2385

	var live liveHandler
	live.store(buildHandler(cfg))

	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGHUP)
		for range sig {
			live.store(buildHandler(loadConfigFrom(cfg.configPath)))
			logging.Infof("configuration reloaded")
		}
	}()

	logging.Infof("dansal-webmin %s listening on %s (timeouts: read=%ds write=%ds idle=%ds)",
		Version, cfg.Listen, cfg.ReadTimeoutSecs, cfg.WriteTimeoutSecs, cfg.IdleTimeoutSecs)
	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           securityHeadersMiddleware(&live),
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
	logging.Infof("dansal-webmin shutting down...")
	shutCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		logging.Errorf("dansal-webmin shutdown error: %v", err)
	}
	logging.Infof("dansal-webmin stopped")
}

// webminCSP builds the per-request CSP header. #1141/#1147: every <script>
// element now carries nonce="{{$.Nonce}}" — inline blocks (step 1) and,
// since #1149 converted every onclick=/onchange=/onsubmit=/oninput=/
// onkeydown=/onfocus=/onload= attribute to the delegated data-fn dispatcher,
// the one remaining external <script src> tag (users.html's QR code
// library, now self-hosted too, #1448 -- no external script host left at
// all) too. script-src therefore drops 'unsafe-inline' in favor of
// 'nonce-<value>' 'strict-dynamic' (see cmd/dansal_web/main.go's baselineCSP
// for the full rationale, identical here). style-src keeps 'unsafe-inline'
// regardless (out of scope for #1141).
func webminCSP(nonce string) string {
	return "default-src 'self'; " +
		"img-src 'self' data:; " +
		"font-src 'self' data:; " +
		"style-src 'self' 'unsafe-inline'; " +
		"script-src 'self' 'nonce-" + nonce + "' 'strict-dynamic'; " +
		"object-src 'none'; base-uri 'self'; form-action 'self'; frame-ancestors 'none'"
}

// cspNonceKey is the context key securityHeadersMiddleware stores the
// per-request CSP nonce under; nonceFromRequest reads it back so tmplData can
// put the same value the header advertises into the template's nonce="" attributes.
type cspNonceKey struct{}

// newCSPNonce returns a fresh base64-encoded 128-bit random nonce, suitable
// for both the Content-Security-Policy header and a matching nonce="" attribute.
func newCSPNonce() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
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

// securityHeadersMiddleware sets X-Frame-Options, Content-Security-Policy
// (plus the nonce plumbing), and Cross-Origin-Resource-Policy. X-Content-
// Type-Options, Referrer-Policy, Permissions-Policy, HSTS, Cross-Origin-
// Opener-Policy, and Cache-Control are deliberately NOT set here: nginx
// (deploy/nginx/dansal-webmin.conf) already applies them unconditionally to
// every response, including ones nginx itself generates that never reach
// this middleware — setting them here too produced duplicate, and for
// Permissions-Policy/HSTS actually conflicting (different max-age/usb=
// values), header lines (#1142). X-Frame-Options and CSP stay app-side as
// the single source of truth for those. Cross-Origin-Resource-Policy is a
// flat 'same-origin' (unlike dansal_web/dansal's route-aware value, #1148):
// webmin is entirely private/admin, with no route meant to be fetched
// (no-cors) from another origin.
func securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nonce := newCSPNonce()
		r = r.WithContext(context.WithValue(r.Context(), cspNonceKey{}, nonce))
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", webminCSP(nonce))
		w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}
