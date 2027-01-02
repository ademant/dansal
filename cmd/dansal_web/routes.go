package main

import (
	"database/sql"
	"net/http"
)

// server holds what the route handlers are built from (#2419). buildHandler
// makes a new one on every SIGHUP reload, so a handler always sees the cfg
// and i18n it was registered with.
type server struct {
	cfg    *Config
	tmpls  *Templates
	db     *sql.DB
	client *DansalClient
	i18n   *I18n
	help   *HelpSystem
}

// buildHandler registers every route, area by area, and wraps the mux in
// the request middleware. Called at startup and again on each SIGHUP reload.
func buildHandler(cfg *Config, i18n *I18n, tmpls *Templates, db *sql.DB, client *DansalClient) http.Handler {
	setErrorPageDeps(cfg, tmpls, i18n)
	s := &server{cfg: cfg, tmpls: tmpls, db: db, client: client, i18n: i18n, help: newHelpSystem(cfg.HelpDir)}
	r := http.NewServeMux()

	s.registerDiscoveryRoutes(r)
	s.registerFederationRoutes(r)
	s.registerSuggestRoutes(r)
	s.registerAccountRoutes(r)
	s.registerAssetRoutes(r)
	s.registerLegacyRoutes(r)
	s.registerPublicRoutes(r)
	s.registerLoginRoutes(r)
	s.registerAdminEventRoutes(r)
	s.registerAdminOrgRoutes(r)
	s.registerAdminSeriesRoutes(r)
	s.registerAdminFeedRoutes(r)
	s.registerAdminPeopleRoutes(r)
	s.registerAdminLocationRoutes(r)
	s.registerAdminEnrichRoutes(r)
	s.registerEmbedRoutes(r)

	indexNowDisabled.Store(cfg.NoIndex)
	setAdminAllowedDomains(cfg)
	return uiVariantMiddleware(cfg)(pageVariantGuard(cfg)(uiVariantAPGuard(noindexMiddleware(cfg.NoIndex)(authRefreshMiddleware(client)(dashboardAttentionMiddleware(client)(certAuthMiddleware(cfg, client)(adminAuthMiddleware(uiLangMiddleware(i18n)(feedRouter(cfg, db, client, i18n)(r))))))))))
}

// registerDiscoveryRoutes: discovery: well-known files, NodeInfo, sitemaps, robots, manifest.
func (s *server) registerDiscoveryRoutes(r *http.ServeMux) {
	cfg, db, client := s.cfg, s.db, s.client
	r.HandleFunc("GET /actors", requireAPSignature(cfg, actorsListHandler(cfg, db)))
	r.HandleFunc("GET /.well-known/webfinger", webfingerHandler(cfg, db, client))
	r.HandleFunc("GET /.well-known/nodeinfo", nodeinfoIndexHandler(cfg))
	r.HandleFunc("GET /nodeinfo/2.0", nodeinfoHandler(cfg, client, "2.0"))
	r.HandleFunc("GET /nodeinfo/2.1", nodeinfoHandler(cfg, client, "2.1"))
	r.HandleFunc("GET /.well-known/security.txt", securityTxtHandler(cfg))
	r.HandleFunc("GET /security.txt", redirectHandler("/.well-known/security.txt", http.StatusMovedPermanently))
	r.HandleFunc("GET /.well-known/change-password", redirectHandler("/settings", http.StatusFound))
	r.HandleFunc("GET /.well-known/passkey-endpoints", passkeyEndpointsHandler(cfg))
	r.HandleFunc("GET /.well-known/webauthn", webauthnRelatedOriginsHandler(cfg))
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
}

// registerFederationRoutes: venue and org pages, ActivityPub actors and inboxes, image proxy.
func (s *server) registerFederationRoutes(r *http.ServeMux) {
	cfg, tmpls, db, client, i18n := s.cfg, s.tmpls, s.db, s.client, s.i18n
	r.HandleFunc("GET /location/{id}", locationPageHandler(cfg, tmpls, client, i18n))
	r.HandleFunc("GET /org/{name}", actorOrFrontendHandler(cfg, tmpls, db, client, i18n))
	r.HandleFunc("GET /org/{name}/outbox", requireAPSignature(cfg, outboxHandler(cfg, db, client)))
	r.HandleFunc("GET /org/{name}/followers", requireAPSignature(cfg, followersHandler(cfg, db)))
	r.HandleFunc("GET /org/{name}/following", requireAPSignature(cfg, followingHandler(cfg, db)))
	r.HandleFunc("POST /org/{name}/inbox", inboxHandler(cfg, db, client))
	r.HandleFunc("POST /inbox", sharedInboxHandler(cfg, db, client))
	// #2259: an inbox only accepts POST. Without these, "GET /" catches
	// a GET and answers a plain 404.
	r.HandleFunc("GET /inbox", inboxMethodNotAllowed)
	r.HandleFunc("GET /org/{name}/inbox", inboxMethodNotAllowed)
	r.HandleFunc("GET /tags/{slug}/inbox", inboxMethodNotAllowed)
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
}

// registerSuggestRoutes: event and feed suggestions.
func (s *server) registerSuggestRoutes(r *http.ServeMux) {
	cfg, tmpls, client, i18n := s.cfg, s.tmpls, s.client, s.i18n
	r.HandleFunc("GET /events/suggest", suggestPageHandler(cfg, tmpls, client, i18n))
	r.HandleFunc("POST /events/suggest", suggestPreviewHandler(cfg, tmpls, client, i18n))
	r.HandleFunc("GET /events/suggest/url-dates", suggestURLDatesHandler(cfg, client))
	r.HandleFunc("GET /events/suggest/similar", suggestSimilarHandler(cfg, client, i18n)) // #2365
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
}

// registerAccountRoutes: invites, passkeys, registration and its review.
func (s *server) registerAccountRoutes(r *http.ServeMux) {
	cfg, tmpls, client, i18n := s.cfg, s.tmpls, s.client, s.i18n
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
}

// registerAssetRoutes: tiles, icons, relay images, internal relay endpoints.
func (s *server) registerAssetRoutes(r *http.ServeMux) {
	cfg, db, client := s.cfg, s.db, s.client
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
	registerStaticAssets(r) // /static/* (staticjs.go)
}

// registerLegacyRoutes: federated events and old Gancio URLs.
func (s *server) registerLegacyRoutes(r *http.ServeMux) {
	db, client := s.db, s.client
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
}

// registerPublicRoutes: public pages: home, events, board, bookings, directories, watchlist.
func (s *server) registerPublicRoutes(r *http.ServeMux) {
	cfg, tmpls, db, client, i18n, help := s.cfg, s.tmpls, s.db, s.client, s.i18n, s.help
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
	r.HandleFunc("POST /board/post", boardNewPostHandler(contactBoardPostHandler(cfg, db, client, i18n)))
	r.HandleFunc("POST /events/{id}/matrix", matrixRoomHandler(cfg)) // #2159
	// The board form's action URL is POST-only; crawlers that GET it got the
	// catch-all's 404 (#1354).
	r.HandleFunc("GET /events/{id}/board", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	})
	r.HandleFunc("GET /events/{id}/board/form-token", boardFormTokenHandler(cfg))
	r.HandleFunc("GET /api-internal/refresh-form-token", refreshFormTokenHandler(cfg))
	r.HandleFunc("POST /api-internal/form-blocked", formBlockedHandler) // #2220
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
	r.HandleFunc("GET /dances", dancesIndexHandler(cfg, tmpls, client, i18n))       // #2230
	r.HandleFunc("GET /dances/{slug}", danceStyleHandler(cfg, tmpls, client, i18n)) // #2230
	r.HandleFunc("GET /tags/{slug}/followers", requireAPSignature(cfg, tagFollowersHandler(cfg, db, client)))
	r.HandleFunc("POST /tags/{slug}/inbox", tagInboxHandler(cfg, db, client))
	r.HandleFunc("GET /api/v1/tags/search", tagSearchHandler(client))
	r.HandleFunc("GET /cities", citiesHandler(cfg, tmpls, client, i18n))
	r.HandleFunc("GET /city/{slug}", cityHubHandler(cfg, tmpls, db, client, i18n))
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
}

// registerLoginRoutes: login, settings, magic links.
func (s *server) registerLoginRoutes(r *http.ServeMux) {
	cfg, tmpls, client, i18n := s.cfg, s.tmpls, s.client, s.i18n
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
	r.HandleFunc("POST /settings/password/remove", settingsRemovePasswordHandler(cfg, tmpls, client, i18n))
	r.HandleFunc("POST /settings/sessions/revoke-others", settingsRevokeOtherSessionsHandler(cfg, tmpls, client, i18n))
	r.HandleFunc("POST /settings/keepalive", settingsKeepaliveHandler(client))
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
}

// registerAdminEventRoutes: admin: users, publishers, events, bookings, duplicates, templates.
func (s *server) registerAdminEventRoutes(r *http.ServeMux) {
	cfg, tmpls, db, client, i18n := s.cfg, s.tmpls, s.db, s.client, s.i18n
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
	r.HandleFunc("GET /admin/review", adminReviewHandler(cfg, tmpls, client, i18n)) // #2369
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
	r.HandleFunc("POST /admin/events/import", adminRateLimit(s.adminImportEventsHandler()))
	r.HandleFunc("POST /admin/events/import/confirm", adminRateLimit(adminImportConfirmHandler(cfg, client)))
	r.HandleFunc("GET /admin/events/new", s.adminEventNewPageHandler())
	r.HandleFunc("POST /admin/events/new", adminRateLimit(s.adminEventCreateHandler()))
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
	r.HandleFunc("GET /admin/events/{id}/edit", s.adminEventEditPageHandler())
	r.HandleFunc("GET /admin/events/{id}/venue-candidates", adminEventVenueCandidatesHandler(client))          // #2204
	r.HandleFunc("POST /admin/events/{id}/venue-check", adminRateLimit(adminEventVenueResolveHandler(client))) // #2204
	r.HandleFunc("POST /admin/events/{id}/edit", adminRateLimit(s.adminEventSaveHandler()))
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
}

// registerAdminOrgRoutes: admin: dashboards and organizations.
func (s *server) registerAdminOrgRoutes(r *http.ServeMux) {
	cfg, tmpls, db, client, i18n := s.cfg, s.tmpls, s.db, s.client, s.i18n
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
}

// registerAdminSeriesRoutes: admin: series, collections, dances, category mappings, OIDC providers.
func (s *server) registerAdminSeriesRoutes(r *http.ServeMux) {
	cfg, tmpls, client, i18n := s.cfg, s.tmpls, s.client, s.i18n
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
}

// registerAdminFeedRoutes: admin: management, stats, feeds and feed suggestions.
func (s *server) registerAdminFeedRoutes(r *http.ServeMux) {
	cfg, tmpls, db, client, i18n := s.cfg, s.tmpls, s.db, s.client, s.i18n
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
}

// registerAdminPeopleRoutes: admin: musicians and instructors.
func (s *server) registerAdminPeopleRoutes(r *http.ServeMux) {
	cfg, tmpls, client, i18n := s.cfg, s.tmpls, s.client, s.i18n
	r.HandleFunc("POST /admin/api/musician/quick-create", adminRateLimit(adminMusicianQuickCreateHandler(client)))
	r.HandleFunc("POST /admin/musicians/{id}/changes/{change_id}/dispute", adminRateLimit(adminDisputeHandler(client, "musicians", false))) // #2439
	r.HandleFunc("POST /admin/musicians/{id}/changes/{change_id}/dispute/close", adminRateLimit(adminDisputeHandler(client, "musicians", true)))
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
	r.HandleFunc("GET /admin/musicians/{id}/merge", adminMusicianMergePageHandler(cfg, tmpls, client, i18n))                    // #2202
	r.HandleFunc("POST /admin/musicians/{id}/merge", adminRateLimit(adminMusicianMergeSubmitHandler(cfg, tmpls, client, i18n))) // #2202

	r.HandleFunc("GET /admin/instructors", instructorEntity.List(cfg, tmpls, client, i18n))
	r.HandleFunc("GET /admin/instructors/new", instructorEntity.NewPage(cfg, tmpls, i18n))
	r.HandleFunc("POST /admin/instructors/new", adminRateLimit(instructorEntity.Create(cfg, tmpls, client, i18n)))
	r.HandleFunc("GET /admin/instructors/{id}/edit", instructorEntity.EditPage(cfg, tmpls, client, i18n))
	r.HandleFunc("POST /admin/instructors/{id}/edit", adminRateLimit(instructorEntity.Save(cfg, tmpls, client, i18n)))
	r.HandleFunc("POST /admin/instructors/{id}/delete", adminRateLimit(instructorEntity.Delete(cfg, client)))
}

// registerAdminLocationRoutes: admin: locations and rooms.
func (s *server) registerAdminLocationRoutes(r *http.ServeMux) {
	cfg, tmpls, client, i18n := s.cfg, s.tmpls, s.client, s.i18n
	r.HandleFunc("GET /admin/locations", adminLocationsHandler(cfg, tmpls, client, i18n))
	r.HandleFunc("GET /admin/locations/maintenance", adminLocationMaintenanceHandler(cfg, tmpls, client, i18n))
	r.HandleFunc("GET /admin/locations/new", adminLocationNewPageHandler(cfg, tmpls, client, i18n))
	r.HandleFunc("POST /admin/locations/new", adminRateLimit(adminLocationCreateHandler(cfg, tmpls, client, i18n)))
	r.HandleFunc("POST /admin/locations/bulk-assign", adminRateLimit(adminLocationBulkAssignHandler(cfg, client)))
	r.HandleFunc("POST /admin/locations/merge", adminRateLimit(adminLocationMergeHandler(cfg, client)))
	r.HandleFunc("GET /admin/locations/{id}/json", adminLocationJSONHandler(client))
	r.HandleFunc("POST /admin/locations/{id}/update-json", adminRateLimit(adminLocationUpdateJSONHandler(cfg, client)))
	r.HandleFunc("GET /admin/locations/{id}/edit", adminLocationEditPageHandler(cfg, tmpls, client, i18n))
	r.HandleFunc("POST /admin/locations/{id}/changes/{change_id}/dispute", adminRateLimit(adminDisputeHandler(client, "locations", false))) // #2439
	r.HandleFunc("POST /admin/locations/{id}/changes/{change_id}/dispute/close", adminRateLimit(adminDisputeHandler(client, "locations", true)))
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
}

// registerAdminEnrichRoutes: admin: enrichment aliases and syndication.
func (s *server) registerAdminEnrichRoutes(r *http.ServeMux) {
	cfg, tmpls, db, client, i18n := s.cfg, s.tmpls, s.db, s.client, s.i18n
	r.HandleFunc("GET /admin/enrich", adminEnrichPageHandler(cfg, tmpls, db, client, i18n))
	r.HandleFunc("POST /admin/enrich/preview", adminRateLimit(adminEnrichPreviewHandler(cfg, tmpls, db, client, i18n)))
	r.HandleFunc("POST /admin/enrich/apply", adminRateLimit(adminEnrichApplyHandler(cfg, client)))
	r.HandleFunc("POST /admin/enrich/city-aliases/new", adminRateLimit(adminEnrichAliasNewHandler(db)))
	r.HandleFunc("POST /admin/enrich/city-aliases/{id}/delete", adminRateLimit(adminEnrichAliasDeleteHandler(db)))
	r.HandleFunc("POST /admin/enrich/city-aliases/{id}/display", adminRateLimit(adminEnrichAliasDisplayHandler(db))) // #2231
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
}

// registerEmbedRoutes: embeds, display, timetable print.
func (s *server) registerEmbedRoutes(r *http.ServeMux) {
	cfg, tmpls, db, client, i18n := s.cfg, s.tmpls, s.db, s.client, s.i18n
	r.HandleFunc("GET /embed/events", embedEventsHandler(cfg, tmpls, client, i18n))
	r.HandleFunc("GET /display", displayHandler(cfg, tmpls, displayDB{db}, client, i18n))             // #2035
	r.HandleFunc("GET /display/events.json", displayEventsHandler(cfg, displayDB{db}, client, i18n))  // #2035
	r.HandleFunc("GET /display/manifest.json", displayManifestHandler(cfg))                           // #2129
	r.HandleFunc("GET /events/{id}/timetable.svg", timetableSVGHandler(cfg, client, i18n))            // #2104
	r.HandleFunc("GET /events/{id}/timetable/print", timetablePrintHandler(cfg, tmpls, client, i18n)) // #2104
	r.HandleFunc("GET /embed/event/{id}", embedEventHandler(cfg, tmpls, client, i18n))
	r.HandleFunc("GET /embed/timetable/{id}", embedTimetableHandler(cfg, tmpls, client, i18n))
	r.HandleFunc("GET /embed/org/{slug}", embedOrgHandler(cfg, tmpls, client, i18n))
	r.HandleFunc("GET /embed/collection/{slug}", embedCollectionHandler(cfg, tmpls, client, i18n)) // #2043
	r.HandleFunc("GET /embed/next", embedNextHandler(cfg, tmpls, client, i18n))
	r.HandleFunc("GET /embed/calendar", embedCalendarHandler(cfg, tmpls, client, i18n))
	r.HandleFunc("GET /embed/month", embedMonthHandler(cfg, tmpls, client, i18n)) // #2172
	r.HandleFunc("GET /embed/locations", embedLocationsHandler(cfg, tmpls, client, i18n))
	r.HandleFunc("GET /embed/manifest.json", embedManifestHandler(cfg))
}
