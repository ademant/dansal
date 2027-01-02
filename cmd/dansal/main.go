package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ademant/dansal/internal/bg"
	"github.com/ademant/dansal/internal/instance"
	"github.com/ademant/dansal/internal/logging"
	"github.com/ademant/dansal/internal/sqlitedb"
	_ "github.com/mattn/go-sqlite3"
)

var db *sql.DB
var configFilePath string

func reloadConfig(path string) {
	confMu.Lock()
	defer confMu.Unlock()
	newCfg, err := loadConfig(path)
	if err != nil {
		logging.Errorf("Config reload failed: %v", err)
		return
	}
	applyDefaults(newCfg)
	old := conf()

	if newCfg.Server.Port != old.Server.Port ||
		newCfg.Server.DBPath != old.Server.DBPath ||
		newCfg.Server.AdminSocket != old.Server.AdminSocket {
		logging.Warnf("port, db_path and admin_socket changes require a restart to take effect")
	}

	// #1394: unlike the startup path, an invalid zone here must not take the
	// whole process down — log and keep the previous (already-valid) zone,
	// same as loadConfig's own "keep running on a bad reload" philosophy.
	if newCfg.Server.Timezone != old.Server.Timezone {
		if loc, err := validateInstanceTimezone(newCfg.Server.Timezone); err != nil {
			logging.Errorf("Config reload: %v — keeping %q", err, old.Server.Timezone)
			newCfg.Server.Timezone = old.Server.Timezone
		} else {
			setInstanceLoc(loc)
			logging.Infof("server.timezone changed to %q — every event now displays in this zone", newCfg.Server.Timezone)
		}
	}

	setConf(newCfg)
	initLimiters(&newCfg.Server)
	logging.Infof("Config reloaded from %s", path)
}

func main() {
	configPath := flag.String("config", "/etc/dansal/config.yaml", "path to config.yaml")
	printVersion := flag.Bool("version", false, "print version and build date then exit")
	flag.Parse()

	if *printVersion {
		fmt.Printf("dansal %s (built %s)\n", Version, BuildTime)
		os.Exit(0)
	}

	tag := "dansal"
	if inst := instance.FromConfigArg(); inst != "" {
		tag = "dansal@" + inst
	}
	logging.Setup(tag)

	configFilePath = *configPath
	cfg, err := loadConfig(*configPath)
	if err != nil {
		logging.Warnf("could not load %s, using defaults: %v", *configPath, err)
		cfg = &Config{}
	}
	applyDefaults(cfg)
	setConf(cfg)

	// #1645: a bad server.log_level stops startup here, on stderr, because the
	// level filter would hide a Fatal message written through the logger.
	if err := logging.SetLevel(conf().Server.LogLevel); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	logging.Infof("log level set: %s", conf().Server.LogLevel)

	// #1394: server.timezone is the authoritative instance-wide zone every
	// timezone-less event input is parsed in and every stored epoch is
	// rendered in (see instanceLoc, ical_time.go). Validated
	// here, before anything starts serving: an invalid IANA name fails
	// startup outright rather than silently misdisplaying every event with
	// no indication anything is wrong.
	loc, err := validateInstanceTimezone(cfg.Server.Timezone)
	if err != nil {
		log.Fatal(err)
	}
	setInstanceLoc(loc)

	if conf().Server.InternalSharedSecret == "" {
		logging.Warnf("server.internal_shared_secret is unset — dansal-web's loopback API calls are NOT exempt from RateLimitMiddleware/ConnLimitMiddleware and share the same per-IP budget as all public traffic (rate_limit=%d/min, max_conns_per_ip=%d); set it to match dansal-web's internal_shared_secret (see #1118)", conf().Server.RateLimit, conf().Server.MaxConnsPerIP)
	}

	if len(conf().Server.AllowedOrigins) == 0 {
		if u, err := url.Parse(conf().Server.BaseURL); err == nil && u.Host != "" {
			logging.Infof("server.allowed_origins is unset — CORS restricted to base_url origin (%s://%s)", u.Scheme, u.Host)
		} else {
			logging.Infof("warning: server.allowed_origins and base_url are both unset — CORS blocked for all origins; set base_url or allowed_origins in config")
		}
	}

	if err := loadOrGenerateInviteSigningKey(); err != nil {
		log.Fatal(err)
	}
	initSigningKey()

	// #1732: at debug level open through the tracking driver, which records
	// where each open result set and transaction was started (dbtrack.go).
	// #2429: shared settings (internal/sqlitedb); #2423: statement cache,
	// so eventListSelect isn't compiled again on every call.
	opts := sqlitedb.Options{
		MaxOpen:   conf().Server.DBMaxConns,
		MaxIdle:   max(1, conf().Server.DBMaxConns/2),
		StmtCache: apiStmtCacheSize,
	}
	if logging.Debugging() {
		opts.Driver = trackedDriverName
		trackingDB = true
	}
	db, err = sqlitedb.Open(conf().Server.DBPath, opts)
	if err != nil {
		log.Fatal(err)
	}
	if err = createTables(); err != nil {
		log.Fatal(err)
	}
	migrateDB()
	logOrgSlugCollisions() // #2218: report orgs sharing a page URL
	logUnmappedCountries()
	initImageCache(conf().Server.ImagesDir)
	initMusicianImageCache(conf().Server.ImagesDir + "/musicians")
	initGalleryImages(conf().Server.ImagesDir + "/gallery")
	initOrgImageCache(conf().Server.ImagesDir + "/orgs")
	initLocationImageCache(conf().Server.ImagesDir + "/locations")
	initSeriesImageCache(conf().Server.ImagesDir + "/series")
	initAvatarCaches(conf().Server.ImagesDir)
	initMetrics()
	startTokenCleanup()
	startDBPoolLogger()
	startScheduledBackup()
	logging.Infof("Database initialized successfully")

	initLimiters(&conf().Server)
	initResendRateLimiter()
	startAutoDeclineJob()
	initWebAuthn()

	smux := http.NewServeMux()
	registerAPIRoutes(smux)

	// Middleware chain: MetricsMiddleware is outermost to capture all status codes.
	handler := MetricsMiddleware(smux)(middlewareChain(icsRouter(smux),
		CORSMiddleware,
		SecurityHeadersMiddleware,
		GzipMiddleware,
		ErrorIDMiddleware,       // inside Gzip so it sees uncompressed JSON
		PanicRecoveryMiddleware, // inside ErrorID so a recovered panic still gets an error_id (#991)
		MaxBodyMiddleware,
		MalformedQueryMiddleware, // reject ?foo=bar?baz=qux before rate-limit accounting
		ConnLimitMiddleware,
		RateLimitMiddleware,
	))

	adminLn := startAdminSocket(conf().Server.AdminSocket)
	startMetricsServer()
	go runHeartbeat()
	runTelegramChannels() // #1944, #1945: no-op until a group is configured
	runMatrixRooms()      // #2136: no-op until matrix_event_rooms is on

	listenAddr := getListenAddr()
	logging.Infof("dansal %s (built %s) starting on %s", Version, BuildTime, listenAddr)
	srv := &http.Server{
		Addr:              listenAddr,
		Handler:           handler,
		ReadHeaderTimeout: time.Duration(conf().Server.ReadHeaderTimeoutSecs) * time.Second,
		ReadTimeout:       time.Duration(conf().Server.ReadTimeoutSecs) * time.Second,
		WriteTimeout:      time.Duration(conf().Server.WriteTimeoutSecs) * time.Second,
		IdleTimeout:       time.Duration(conf().Server.IdleTimeoutSecs) * time.Second,
	}

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		log.Fatal(err)
	}
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()
	sdNotify("READY=1")

	watchCtx, stopWatch := context.WithCancel(context.Background())
	defer stopWatch()
	if interval := watchdogInterval(); interval > 0 {
		go runWatchdog(watchCtx, interval/4, dbAlive, sdNotify)
	}

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	for sig := range sigs {
		if sig == syscall.SIGHUP {
			reloadConfig(*configPath)
			continue
		}
		break
	}
	logging.Infof("Shutting down...")
	sdNotify("STOPPING=1")
	stopWatch()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if adminLn != nil {
		adminLn.Close()
	}
	if err := srv.Shutdown(ctx); err != nil {
		logging.Errorf("Shutdown error: %v", err)
	}
	// #2420/#2429: background work ends before the database closes.
	bg.Shutdown(ctx)
	if err := db.Close(); err != nil {
		logging.Errorf("close database: %v", err)
	}
	logging.Infof("Server stopped")
}

// apiStmtCacheSize is go-sqlite3's prepared-statement cache per pool
// connection (#2423): a single-event read went 0.64 → 0.12 ms, since the
// long eventListSelect is no longer compiled on every call. Memory is
// about this × db_max_conns statements; only constant SQL text benefits.
const apiStmtCacheSize = 64
