package main

import (
	"encoding/json"
	"net/http"
)

// routeMux is the subset of *http.ServeMux that route registration uses, so
// the OpenAPI drift test can record every registered pattern with a fake mux
// (a ServeMux can't enumerate its patterns, #1970).
type routeMux interface {
	Handle(pattern string, handler http.Handler)
	HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request))
}

// registerAPIRoutes registers every API route on smux. Every route here must
// have an entry in openapi.yaml (deprecated aliases with deprecated: true);
// TestOpenAPICoversEveryRoute fails otherwise (#1970).
func registerAPIRoutes(smux routeMux) {
	// OPTIONS schema responders for every schema-discoverable write route
	// come from the registry in schema.go (#1383).
	registerSchemaRoutes(smux)

	registerInfoRoutes(smux)
	registerAuthRoutes(smux)
	registerBoardRoutes(smux)
	registerPublicReadRoutes(smux)
	registerSuggestRoutes(smux)
	registerEventRoutes(smux)
	registerLocationRoutes(smux)
	registerDirectoryRoutes(smux)
	registerImageRoutes(smux)
	registerUserRoutes(smux)
	registerSeriesRoutes(smux)
	registerOrgRoutes(smux)
	registerFeedRoutes(smux)
}

// tokenAuth wraps a handler with TokenMiddleware (requires a valid session
// token). The area functions bind it as auth, optAuth as OptionalTokenMiddleware
// (enriches the response when a token is present but does not require one);
// openapi_test.go reads those two names.
func tokenAuth(h http.HandlerFunc) http.Handler { return TokenMiddleware(http.HandlerFunc(h)) }

// registerInfoRoutes registers public service info: info, health, OpenAPI, JWKS.
func registerInfoRoutes(smux routeMux) {
	// Info endpoint (public)
	smux.HandleFunc("GET /api/v1/info", getInfo)

	// Health endpoint (public)
	smux.HandleFunc("GET /api/v1/health", healthHandler)

	// OpenAPI 3.1 endpoint reference (public, #1970)
	smux.HandleFunc("GET /api/v1/openapi.yaml", getOpenAPISpec)

	// Public key for validating invite-link JWTs (see invite_jwt.go, #769).
	smux.HandleFunc("GET /.well-known/jwks.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		json.NewEncoder(w).Encode(inviteJWKS())
	})
}

// registerAuthRoutes registers login, verification, OIDC, the Telegram webhook and self-registration.
func registerAuthRoutes(smux routeMux) {
	auth := tokenAuth
	optAuth := OptionalTokenMiddleware

	// Authentication endpoints (no token required)
	// Only POST: login mutates server state (it creates a session and returns a
	// token), and GET is defined as safe and idempotent (RFC 9110 §9.1.1). A GET
	// alias here looked harmless to any intermediary and was a latent CSRF shape
	// once a caching proxy or a later refactor started passing a body through.
	// The route was also dead: login() reads a form or a JSON body, so a
	// bodyless GET could never have succeeded. Dropped in #1378; net/http now
	// answers 405 with Allow: POST, DELETE from the surviving patterns.
	smux.HandleFunc("POST /api/v1/login", login)
	smux.HandleFunc("DELETE /api/v1/login", logout)
	smux.HandleFunc("POST /api/v1/cert-login", certLogin)
	smux.HandleFunc("POST /api/v1/login/magic", requestMagicLogin)
	// The consuming GET forms are deprecated (#1968): GET must be safe, and
	// mail scanners prefetching an emailed link burned the token. dansal_web
	// POSTs the token in the body instead.
	smux.HandleFunc("GET /api/v1/login/magic/{token}", deprecatedAlias("/api/v1/login/magic/consume", useMagicLogin))
	smux.HandleFunc("POST /api/v1/login/magic/consume", useMagicLogin)

	// Verification endpoints (public)
	smux.HandleFunc("GET /api/v1/verify/{token}", deprecatedAlias("/api/v1/verify", consumeVerification)) // deprecated (#1968)
	smux.HandleFunc("POST /api/v1/verify", consumeVerification)
	smux.HandleFunc("GET /api/v1/invites/{token}", getInviteInfo)
	smux.HandleFunc("POST /api/v1/invites/{token}", useInvite)
	smux.HandleFunc("POST /api/v1/invites/{token}/publisher", redeemPublisherInvite)
	smux.HandleFunc("POST /api/v1/invites/{token}/webauthn/begin", webauthnInviteBegin)
	smux.HandleFunc("POST /api/v1/invites/{token}/webauthn/finish", webauthnInviteFinish)

	// OIDC/SSO (#1095): providers list is public read; start/callback are
	// unauthenticated (pre-login) but rate-limited inside the handlers;
	// provider management is admin-only (checked inside the handlers).
	smux.Handle("GET /api/v1/oidc/providers", optAuth(http.HandlerFunc(getOIDCProviders)))
	smux.Handle("POST /api/v1/oidc/providers", auth(createOIDCProvider))
	smux.Handle("DELETE /api/v1/oidc/providers/{id}", auth(deleteOIDCProvider))
	smux.HandleFunc("POST /api/v1/oidc/start", oidcStart)
	smux.HandleFunc("POST /api/v1/oidc/callback", oidcCallback)
	// #1096: link/unlink an OIDC identity on an already-existing account.
	smux.Handle("POST /api/v1/oidc/link-start", auth(oidcLinkStart))
	smux.HandleFunc("POST /api/v1/auth/webauthn/login/begin", webauthnLoginBegin)
	smux.HandleFunc("POST /api/v1/auth/webauthn/login/finish", webauthnLoginFinish)
	smux.HandleFunc("POST /api/v1/auth/webauthn/totp-challenge", webauthnTOTPChallenge)

	// Telegram bot webhook (public, called by Telegram servers)
	smux.HandleFunc("POST /telegram/webhook", telegramWebhookHandler)

	// Self-registration endpoints
	smux.HandleFunc("POST /api/v1/register", registerHandler)
	smux.HandleFunc("GET /api/v1/register/status/{id}", registerStatusHandler)
	smux.HandleFunc("POST /api/v1/register/resend/{token}", registerResendHandler)
	smux.HandleFunc("DELETE /api/v1/register/{token}", registerCancelHandler)
	smux.HandleFunc("GET /api/v1/register/verify/email/{token}", deprecatedAlias("/api/v1/register/verify/email", verifyEmailRegHandler)) // deprecated (#1968)
	smux.HandleFunc("POST /api/v1/register/verify/email", verifyEmailRegHandler)
	smux.HandleFunc("POST /api/v1/register/passkey/begin", webauthnRegBegin)
	smux.HandleFunc("POST /api/v1/register/passkey/finish", webauthnRegFinish)
	smux.HandleFunc("POST /api/v1/register/password", registerPasswordHandler)
	smux.Handle("GET /api/v1/pending-registrations", auth(listPendingRegsHandler))
	smux.Handle("GET /api/v1/pending-registrations/count", auth(pendingRegCountHandler))
	smux.Handle("GET /api/v1/dashboard/attention", auth(dashboardAttentionHandler))
	smux.Handle("POST /api/v1/pending-registrations/{id}/approve", auth(approveRegHandler))
	smux.Handle("DELETE /api/v1/pending-registrations/{id}", auth(rejectRegHandler))
}

// registerBoardRoutes registers bulletin board and bookings, public and protected.
func registerBoardRoutes(smux routeMux) {
	auth := tokenAuth
	optAuth := OptionalTokenMiddleware

	// Contact board — public reads and post actions
	smux.HandleFunc("GET /api/v1/contact-posts", listAllContactPosts)
	smux.HandleFunc("GET /api/v1/events/{id}/contact-posts", listContactPosts)
	smux.Handle("POST /api/v1/events/{id}/contact-posts", optAuth(http.HandlerFunc(createContactPost)))
	smux.HandleFunc("GET /api/v1/contact-posts/manage/{token}", getContactPostByToken)
	smux.HandleFunc("POST /api/v1/contact-posts/resend-manage", resendContactManage)
	smux.HandleFunc("POST /api/v1/board-sessions", createBoardSessionHandler)
	smux.HandleFunc("GET /api/v1/board-sessions/me", getBoardSessionMeHandler)
	smux.HandleFunc("DELETE /api/v1/board-sessions/me", deleteBoardSessionMeHandler)
	smux.HandleFunc("POST /api/v1/board-sessions/renew-request", requestBoardSessionRenewHandler)
	smux.HandleFunc("GET /api/v1/board-sessions/renew/{token}", deprecatedAlias("/api/v1/board-sessions/renew", useBoardSessionRenewHandler)) // deprecated (#1968)
	// Header/body forms of the two token-in-path routes below. The GET forms
	// remain registered for emailed click-through links; these exist so an
	// app-driven caller never puts a single-use credential in a path segment,
	// where it lands in access logs (#1382).
	smux.HandleFunc("POST /api/v1/board-sessions/renew", useBoardSessionRenewHandler)
	smux.HandleFunc("GET /api/v1/contact-post-images/{img_id}", getContactPostImage)
	smux.HandleFunc("POST /api/v1/contact-posts/{id}/images", uploadContactPostImage)
	smux.HandleFunc("DELETE /api/v1/contact-posts/{id}/images/{img_id}", deleteContactPostImage)
	smux.HandleFunc("PUT /api/v1/contact-posts/{id}", putContactPost)
	smux.HandleFunc("PATCH /api/v1/contact-posts/{id}", updateContactPost)
	smux.HandleFunc("DELETE /api/v1/contact-posts/token/{token}", deleteContactPostByManageToken)
	smux.Handle("POST /api/v1/contact-posts/{id}/contact", optAuth(http.HandlerFunc(contactPoster)))
	smux.HandleFunc("GET /api/v1/contact-requests/verify/{token}", deprecatedAlias("/api/v1/contact-requests/verify", verifyContactRequest)) // deprecated (#1968)
	smux.HandleFunc("POST /api/v1/contact-requests/verify", verifyContactRequest)

	// Bookings — public create + verify
	smux.HandleFunc("POST /api/v1/events/{id}/bookings", createBooking)
	smux.HandleFunc("GET /api/v1/bookings/verify/{token}", deprecatedAlias("/api/v1/bookings/verify", verifyBooking)) // deprecated (#1968)
	smux.HandleFunc("POST /api/v1/bookings/verify", verifyBooking)

	// Contact board — protected delete
	smux.Handle("DELETE /api/v1/contact-posts/{id}", auth(deleteContactPost))

	// Bookings — protected management
	smux.Handle("GET /api/v1/bookings/checkin/{qr_token}", auth(checkinBooking))
	smux.Handle("PATCH /api/v1/bookings/{id}/status", auth(updateBookingStatus))
	smux.Handle("DELETE /api/v1/bookings/{id}", auth(deleteBooking))
}

// registerPublicReadRoutes registers public reads (optAuth enriches the answer for a valid token).
func registerPublicReadRoutes(smux routeMux) {
	auth := tokenAuth
	optAuth := OptionalTokenMiddleware

	// Public reads — OptionalTokenMiddleware enriches the response when a valid
	// token is present (e.g. editable flag, unpublished events).
	smux.HandleFunc("GET /api/v1/vocabulary", getVocabulary)
	smux.Handle("GET /api/v1/events", optAuth(http.HandlerFunc(getEvents)))
	// #1436: always public/published-only, so no optAuth wrapper needed.
	smux.HandleFunc("GET /api/v1/events/nearby-counts", getEventsNearbyCounts)
	smux.HandleFunc("GET /api/v1/events/facets", getEventFacets) // #2363
	smux.Handle("GET /api/v1/events/{id}", optAuth(http.HandlerFunc(getEvent)))
	smux.HandleFunc("GET /api/v1/redirects/{entity}/{id}", getEntityRedirect)
	smux.Handle("GET /api/v1/locations", optAuth(http.HandlerFunc(getLocations)))
	smux.Handle("GET /api/v1/locations/cities", optAuth(http.HandlerFunc(getCities)))
	smux.Handle("GET /api/v1/locations/event-counts", auth(http.HandlerFunc(locationEventCounts)))
	smux.Handle("GET /api/v1/locations/{id}", optAuth(http.HandlerFunc(getLocation)))
	smux.Handle("GET /api/v1/locations/{id}/changes", auth(entityChangesHandler(entityLocation)))                                            // #2438
	smux.Handle("POST /api/v1/locations/{id}/changes/{change_id}/dispute", auth(accountMutationLimit(disputeChangeHandler(entityLocation)))) // #2439
	smux.Handle("POST /api/v1/locations/{id}/changes/{change_id}/dispute/close", auth(accountMutationLimit(closeDisputeHandler(entityLocation))))
	smux.Handle("GET /api/v1/change-disputes", auth(listOpenDisputes))
	smux.Handle("GET /api/v1/organizations", optAuth(http.HandlerFunc(getOrganizations)))
	smux.Handle("GET /api/v1/organizations/stats", optAuth(http.HandlerFunc(getOrganizationStats)))
	smux.Handle("GET /api/v1/organizations/members", auth(getOrganizationMembersBulk))
	smux.Handle("GET /api/v1/organizations/{id}", optAuth(http.HandlerFunc(getOrganization)))
	smux.Handle("GET /api/v1/musicians", optAuth(http.HandlerFunc(getMusicians)))
	smux.Handle("GET /api/v1/musicians/{id}", optAuth(http.HandlerFunc(getMusician)))
	smux.Handle("GET /api/v1/musicians/{id}/changes", auth(entityChangesHandler(entityMusician)))                                            // #2438
	smux.Handle("POST /api/v1/musicians/{id}/changes/{change_id}/dispute", auth(accountMutationLimit(disputeChangeHandler(entityMusician)))) // #2439
	smux.Handle("POST /api/v1/musicians/{id}/changes/{change_id}/dispute/close", auth(accountMutationLimit(closeDisputeHandler(entityMusician))))
	smux.Handle("GET /api/v1/instructors", optAuth(http.HandlerFunc(getInstructors)))
	smux.Handle("GET /api/v1/instructors/{id}", optAuth(http.HandlerFunc(getInstructor)))
	smux.Handle("GET /api/v1/events/{id}/instructors", optAuth(http.HandlerFunc(getEventInstructors)))
	smux.Handle("GET /api/v1/tags", optAuth(http.HandlerFunc(getTags)))
	smux.Handle("GET /api/v1/category-aliases", optAuth(http.HandlerFunc(getCategoryAliases)))
	smux.Handle("POST /api/v1/category-aliases", auth(createCategoryAlias))
	smux.Handle("DELETE /api/v1/category-aliases", auth(deleteCategoryAlias))
	smux.Handle("GET /api/v1/dances", optAuth(http.HandlerFunc(getDances)))
	smux.Handle("GET /api/v1/collections", http.HandlerFunc(listCollections))
	smux.Handle("GET /api/v1/collections/{id}", http.HandlerFunc(getCollection))
	smux.Handle("POST /api/v1/collections", auth(createCollection))
	smux.Handle("POST /api/v1/collections/preview", auth(previewCollection))
	smux.Handle("PUT /api/v1/collections/{id}", auth(updateCollection))
	smux.Handle("DELETE /api/v1/collections/{id}", auth(deleteCollection))
	smux.Handle("GET /api/v1/images/{event_id}", optAuth(http.HandlerFunc(getEventImage)))
	smux.HandleFunc("GET /api/v1/musician-images/{id}", getMusicianImage)
	smux.HandleFunc("GET /api/v1/gallery-images/{id}", getGalleryImage)
	smux.HandleFunc("GET /api/v1/org-images/{id}", getOrgImage)
	smux.HandleFunc("GET /api/v1/event-banner/{event_id}", getEventBannerImage)
	smux.HandleFunc("GET /api/v1/events/{id}/social/{file}", getEventSocialImage) // #2036
	// optAuth: an org member's token unlocks ?qr_url=/?more_text= (#2101).
	smux.Handle("GET /api/v1/organizations/{id}/social/{file}", optAuth(http.HandlerFunc(getOrgSocialImage))) // #2036
}

// registerSuggestRoutes registers anonymous event suggestions.
func registerSuggestRoutes(smux routeMux) {
	// Anonymous suggestion endpoints
	smux.HandleFunc("POST /api/v1/events/suggest-preview", suggestPreviewHandler)
	smux.HandleFunc("POST /api/v1/events/suggest", suggestHandler)
	smux.HandleFunc("POST /api/v1/events/suggest/similar", suggestSimilarHandler)                                                        // #2365
	smux.HandleFunc("GET /api/v1/events/suggest/verify/{token}", deprecatedAlias("/api/v1/events/suggest/verify", suggestVerifyHandler)) // deprecated (#1968)
	smux.HandleFunc("POST /api/v1/events/suggest/verify", suggestVerifyHandler)
	smux.HandleFunc("GET /api/v1/events/suggest/manage/{token}", getSuggestManageEvent)
	smux.HandleFunc("PATCH /api/v1/events/suggest/manage/{token}", patchSuggestManageEvent)
	smux.HandleFunc("POST /api/v1/events/suggest/manage/{token}/image", postSuggestManageImage)
}

// registerEventRoutes registers protected event writes, syndication and event sub-resources.
func registerEventRoutes(smux routeMux) {
	auth := tokenAuth
	optAuth := OptionalTokenMiddleware

	// Protected event writes
	smux.Handle("POST /api/v1/events/preview", auth(previewEventsHandler))
	smux.Handle("POST /api/v1/events/bulk-set-location", auth(http.HandlerFunc(bulkSetEventLocation)))
	smux.Handle("POST /api/v1/events/bulk-set-time", auth(http.HandlerFunc(bulkSetEventTime)))
	smux.Handle("POST /api/v1/events/bulk-set-attributes", auth(http.HandlerFunc(bulkSetEventAttributes)))
	smux.Handle("POST /api/v1/events", auth(accountMutationLimit(createEvent)))
	smux.Handle("PUT /api/v1/events/{id}", auth(accountMutationLimit(updateEvent)))
	smux.Handle("PATCH /api/v1/events/{id}", auth(accountMutationLimit(patchEvent)))
	smux.Handle("POST /api/v1/events/{id}/publish", auth(publishEvent))
	smux.Handle("GET /api/v1/events/{id}/venue-check", auth(getEventVenueCheck))           // #2204
	smux.Handle("POST /api/v1/events/{id}/venue-check", auth(postEventVenueCheck))         // #2204
	smux.Handle("POST /api/v1/events/{id}/reject", auth(rejectEventHandler))               // #2026
	smux.Handle("DELETE /api/v1/events/{id}/reject", auth(rejectEventHandler))             // #2026
	smux.Handle("GET /api/v1/remote-images", auth(listRemoteImagesHandler))                // #2034
	smux.Handle("POST /api/v1/remote-images/{id}/approve", auth(remoteImageActionHandler)) // #2034
	smux.Handle("DELETE /api/v1/remote-images/{id}", auth(remoteImageActionHandler))       // #2034
	smux.Handle("POST /api/v1/events/{id}/cancel", auth(cancelEvent))
	smux.Handle("POST /api/v1/events/{id}/clone", auth(cloneEvent))
	smux.Handle("POST /api/v1/events/{id}/recheck-source", auth(recheckEventSource))
	smux.Handle("POST /api/v1/events/{id}/assign-org", auth(assignEventOrg)) // deprecated (#1380): PUT .../organization
	smux.Handle("POST /api/v1/events/bulk-assign-org", auth(bulkAssignEventOrg))
	smux.Handle("POST /api/v1/events/{id}/pending-edit/approve", auth(approvePendingEdit))
	smux.Handle("POST /api/v1/events/{id}/pending-edit/reject", auth(rejectPendingEdit))
	smux.Handle("POST /api/v1/events/{id}/remove-from-series", auth(http.HandlerFunc(removeEventFromSeries)))
	smux.Handle("POST /api/v1/events/{id}/decline", auth(declineEventHandler))
	smux.Handle("DELETE /api/v1/events/{id}", auth(deleteEvent))
	smux.Handle("POST /api/v1/entity-redirects", auth(putEntityRedirect))
	smux.Handle("GET /api/v1/events/{id}/duplicate-check", auth(http.HandlerFunc(duplicateCheckHandler)))
	smux.Handle("POST /api/v1/events/{id}/duplicate-resolve", auth(http.HandlerFunc(duplicateResolveHandler)))
	smux.Handle("POST /api/v1/events/{id}/timetable", auth(addTimetableEntries))
	smux.Handle("POST /api/v1/events/{id}/enrich", auth(http.HandlerFunc(enrichEvent)))
	smux.Handle("PUT /api/v1/events/{id}/timetable", auth(replaceTimetable))
	smux.Handle("DELETE /api/v1/events/{id}/timetable", auth(deleteTimetable))
	smux.Handle("PUT /api/v1/events/{id}/timetable/{entry_id}", auth(updateTimetableEntry))
	smux.Handle("DELETE /api/v1/events/{id}/timetable/{entry_id}", auth(deleteTimetableEntry))
	smux.Handle("GET /api/v1/events/{id}/timetable/history", optAuth(http.HandlerFunc(getTimetableHistory)))
	smux.Handle("GET /api/v1/events/{id}/bookings", auth(listBookings))
	smux.Handle("GET /api/v1/bookings/waiting", auth(listWaitingBookings)) // #2369
	// Syndication (#971, #953)
	smux.Handle("GET /api/v1/events/{id}/share-text", auth(http.HandlerFunc(getEventShareText)))
	smux.Handle("GET /api/v1/events/{id}/syndication", auth(http.HandlerFunc(getEventSyncStatus)))
	smux.Handle("POST /api/v1/events/{id}/syndication", auth(syndicateEvent))
	// Deprecated (#1379): vendor names in the path; use POST .../syndication {"target": ...}.
	smux.Handle("POST /api/v1/events/{id}/syndicate/eventbrite", auth(syndicateEventLegacy(syndicationTargetEventbrite)))
	smux.Handle("POST /api/v1/events/{id}/syndicate/social-dance-today", auth(syndicateEventLegacy(syndicationTargetSocialDanceToday)))

	// Event relationship sub-resources (#727)
	smux.Handle("PUT /api/v1/events/{id}/location", auth(http.HandlerFunc(setEventLocationRef)))
	smux.Handle("DELETE /api/v1/events/{id}/location", auth(http.HandlerFunc(unsetEventLocationRef)))
	smux.Handle("PUT /api/v1/events/{id}/locations/{location_id}", auth(addEventExtraLocation))
	smux.Handle("DELETE /api/v1/events/{id}/locations/{location_id}", auth(removeEventExtraLocation))
	smux.Handle("PUT /api/v1/events/{id}/locations/{location_id}/primary", auth(setEventExtraLocationPrimary))
	smux.Handle("PUT /api/v1/events/{id}/organization", auth(http.HandlerFunc(setEventOrganizationRef)))
	smux.Handle("DELETE /api/v1/events/{id}/organization", auth(http.HandlerFunc(unsetEventOrganizationRef)))
	smux.Handle("PUT /api/v1/events/{id}/musicians/{musician_id}", auth(http.HandlerFunc(addEventJoinRow("musician_id", "musicians", "Musician", "event_musicians"))))
	smux.Handle("DELETE /api/v1/events/{id}/musicians/{musician_id}", auth(http.HandlerFunc(removeEventJoinRow("musician_id", "event_musicians"))))
	smux.Handle("PUT /api/v1/events/{id}/instructors/{instructor_id}", auth(http.HandlerFunc(addEventJoinRow("instructor_id", "instructors", "Instructor", "event_instructors"))))
	smux.Handle("DELETE /api/v1/events/{id}/instructors/{instructor_id}", auth(http.HandlerFunc(removeEventJoinRow("instructor_id", "event_instructors"))))
	smux.Handle("PUT /api/v1/events/{id}/dances/{dance_id}", auth(http.HandlerFunc(addEventJoinRow("dance_id", "dances", "Dance", "event_dances"))))
	smux.Handle("DELETE /api/v1/events/{id}/dances/{dance_id}", auth(http.HandlerFunc(removeEventJoinRow("dance_id", "event_dances"))))
}

// registerLocationRoutes registers protected location writes.
func registerLocationRoutes(smux routeMux) {
	auth := tokenAuth
	optAuth := OptionalTokenMiddleware

	// Protected location writes
	smux.Handle("POST /api/v1/locations", auth(accountMutationLimit(createLocation)))
	smux.Handle("POST /api/v1/locations/merge", auth(mergeLocations))
	smux.Handle("POST /api/v1/organizations/merge", auth(mergeOrganizations))
	smux.Handle("GET /api/v1/organizations/{id}/merge-preview", auth(getOrgMergePreview))
	smux.Handle("POST /api/v1/locations/bulk-assign-org", auth(bulkAssignLocationOrg))
	smux.Handle("POST /api/v1/locations/unassign-org", auth(unassignLocationOrg)) // deprecated (#1380): DELETE .../organizations/{org_id}
	smux.Handle("PUT /api/v1/locations/{id}/organizations/{org_id}", auth(addLocationOrganization))
	smux.Handle("DELETE /api/v1/locations/{id}/organizations/{org_id}", auth(removeLocationOrganization))
	smux.Handle("PUT /api/v1/locations/{id}", auth(accountMutationLimit(putLocation)))
	smux.Handle("PATCH /api/v1/locations/{id}", auth(accountMutationLimit(patchLocation)))
	smux.Handle("POST /api/v1/locations/{id}/assign-org", auth(assignLocationOrg)) // deprecated (#1380): PUT .../organizations/{org_id}
	smux.Handle("GET /api/v1/locations/{id}/children", optAuth(http.HandlerFunc(getLocationChildren)))
	smux.Handle("POST /api/v1/locations/{id}/children", auth(createLocationChild))
	smux.Handle("POST /api/v1/locations/{id}/site-plan", auth(uploadLocationSitePlan))
	smux.Handle("DELETE /api/v1/locations/{id}/site-plan", auth(deleteLocationSitePlan))
	smux.HandleFunc("GET /api/v1/location-images/{id}", getLocationImage)
	smux.Handle("DELETE /api/v1/locations/{id}", auth(deleteLocation))
}

// registerDirectoryRoutes registers dances, musicians and instructors.
func registerDirectoryRoutes(smux routeMux) {
	auth := tokenAuth

	// Dance endpoints (protected writes)
	smux.Handle("POST /api/v1/dances", auth(createDance))
	smux.Handle("PUT /api/v1/dances/{id}", auth(updateDance))
	smux.Handle("DELETE /api/v1/dances/{id}", auth(deleteDance))

	// Protected musician writes
	smux.Handle("POST /api/v1/musicians", auth(accountMutationLimit(createMusician)))
	smux.Handle("PUT /api/v1/musicians/{id}", auth(accountMutationLimit(updateMusician)))
	smux.Handle("PATCH /api/v1/musicians/{id}", auth(accountMutationLimit(patchMusician)))
	smux.Handle("DELETE /api/v1/musicians/{id}", auth(deleteMusician))
	smux.Handle("GET /api/v1/musicians/{id}/merge-preview", auth(getMusicianMergePreview)) // #2202
	smux.Handle("POST /api/v1/musicians/{id}/merge", auth(mergeMusicians))                 // #2202

	// Instructor endpoints
	smux.Handle("POST /api/v1/instructors", auth(accountMutationLimit(createInstructor)))
	smux.Handle("PUT /api/v1/instructors/{id}", auth(accountMutationLimit(updateInstructor)))
	smux.Handle("PATCH /api/v1/instructors/{id}", auth(accountMutationLimit(patchInstructor)))
	smux.Handle("DELETE /api/v1/instructors/{id}", auth(deleteInstructor))
	smux.Handle("PUT /api/v1/events/{id}/instructors", auth(setEventInstructors))
}

// registerImageRoutes registers event, entity and avatar images.
func registerImageRoutes(smux routeMux) {
	auth := tokenAuth

	// Protected image writes
	smux.Handle("POST /api/v1/events/{event_id}/image", auth(uploadEventImage))
	smux.Handle("POST /api/v1/images/{event_id}", auth(deprecatedAlias("/api/v1/events/{event_id}/image", uploadEventImage))) // deprecated (#1384)
	smux.Handle("DELETE /api/v1/events/{event_id}/image", auth(deleteEventImage))
	smux.Handle("DELETE /api/v1/images/{event_id}", auth(deprecatedAlias("/api/v1/events/{event_id}/image", deleteEventImage))) // deprecated (#1384)
	smux.Handle("POST /api/v1/musicians/{id}/image", auth(uploadMusicianImage))
	smux.Handle("POST /api/v1/musician-images/{id}", auth(deprecatedAlias("/api/v1/musicians/{id}/image", uploadMusicianImage))) // deprecated (#1384)
	smux.Handle("DELETE /api/v1/musicians/{id}/image", auth(deleteMusicianImage))
	smux.Handle("DELETE /api/v1/musician-images/{id}", auth(deprecatedAlias("/api/v1/musicians/{id}/image", deleteMusicianImage))) // deprecated (#1384)
	smux.Handle("POST /api/v1/musicians/{id}/gallery-images", auth(accountMutationLimit(musicianGallery.upload)))
	smux.Handle("PUT /api/v1/musicians/{id}/gallery", auth(accountMutationLimit(musicianGallery.update)))
	smux.Handle("DELETE /api/v1/musicians/{id}/gallery/{gid}", auth(musicianGallery.remove))
	smux.Handle("POST /api/v1/organizations/{id}/image", auth(uploadOrgImage))
	smux.Handle("POST /api/v1/org-images/{id}", auth(deprecatedAlias("/api/v1/organizations/{id}/image", uploadOrgImage))) // deprecated (#1384)
	smux.Handle("DELETE /api/v1/organizations/{id}/image", auth(deleteOrgImage))
	smux.Handle("DELETE /api/v1/org-images/{id}", auth(deprecatedAlias("/api/v1/organizations/{id}/image", deleteOrgImage))) // deprecated (#1384)

	// Avatar endpoints (JPEG, 400×400 max)
	smux.HandleFunc("GET /api/v1/org-avatars/{id}", avatarGetHandler(orgAvatars))
	smux.Handle("POST /api/v1/organizations/{id}/avatar", auth(avatarUploadHandler(orgAvatars, "organizations", "organization", isOrgMember)))
	smux.Handle("POST /api/v1/org-avatars/{id}", auth(deprecatedAlias("/api/v1/organizations/{id}/avatar", avatarUploadHandler(orgAvatars, "organizations", "organization", isOrgMember)))) // deprecated (#1384)
	smux.Handle("DELETE /api/v1/organizations/{id}/avatar", auth(avatarDeleteHandler(orgAvatars, "organization", isOrgMember)))
	smux.Handle("DELETE /api/v1/org-avatars/{id}", auth(deprecatedAlias("/api/v1/organizations/{id}/avatar", avatarDeleteHandler(orgAvatars, "organization", isOrgMember)))) // deprecated (#1384)
	smux.HandleFunc("GET /api/v1/musician-avatars/{id}", avatarGetHandler(musicianAvatars))
	smux.Handle("POST /api/v1/musicians/{id}/avatar", auth(avatarUploadHandler(musicianAvatars, "musicians", "musician", func(_, _ int) bool { return false })))
	smux.Handle("POST /api/v1/musician-avatars/{id}", auth(deprecatedAlias("/api/v1/musicians/{id}/avatar", avatarUploadHandler(musicianAvatars, "musicians", "musician", func(_, _ int) bool { return false })))) // deprecated (#1384)
	smux.Handle("DELETE /api/v1/musicians/{id}/avatar", auth(avatarDeleteHandler(musicianAvatars, "musician", func(_, _ int) bool { return false })))
	smux.Handle("DELETE /api/v1/musician-avatars/{id}", auth(deprecatedAlias("/api/v1/musicians/{id}/avatar", avatarDeleteHandler(musicianAvatars, "musician", func(_, _ int) bool { return false })))) // deprecated (#1384)
	smux.HandleFunc("GET /api/v1/instructor-avatars/{id}", avatarGetHandler(instructorAvatars))
	smux.Handle("POST /api/v1/instructors/{id}/avatar", auth(avatarUploadHandler(instructorAvatars, "instructors", "instructor", func(_, _ int) bool { return false })))
	smux.Handle("POST /api/v1/instructor-avatars/{id}", auth(deprecatedAlias("/api/v1/instructors/{id}/avatar", avatarUploadHandler(instructorAvatars, "instructors", "instructor", func(_, _ int) bool { return false })))) // deprecated (#1384)
	smux.Handle("DELETE /api/v1/instructors/{id}/avatar", auth(avatarDeleteHandler(instructorAvatars, "instructor", func(_, _ int) bool { return false })))
	smux.Handle("DELETE /api/v1/instructor-avatars/{id}", auth(deprecatedAlias("/api/v1/instructors/{id}/avatar", avatarDeleteHandler(instructorAvatars, "instructor", func(_, _ int) bool { return false })))) // deprecated (#1384)
}

// registerUserRoutes registers the caller's account, users, API keys, publishers, invites and sessions.
func registerUserRoutes(smux routeMux) {
	auth := tokenAuth

	// User endpoints (protected). create-user, delete-user, and set-password
	// are intentionally CLI-only (dansal_admin) — not exposed via this API.
	smux.Handle("GET /api/v1/users", auth(getUsers))
	// The caller's own account (#1381): one prefix, /api/v1/me. The pre-#1381
	// spellings (/users/me, /user/…, /auth/totp) stay as deprecated aliases.
	smux.Handle("GET /api/v1/me", auth(getMe))
	smux.Handle("GET /api/v1/me/stats", auth(getMeStats))
	smux.Handle("GET /api/v1/me/export", auth(getMeExport))
	smux.Handle("DELETE /api/v1/me", auth(deleteOwnAccount))
	smux.Handle("POST /api/v1/me/password", auth(changeOwnPassword))
	smux.Handle("POST /api/v1/me/magic-link", auth(generateSelfMagicLink))
	smux.Handle("GET /api/v1/me/oidc-identities", auth(listUserOIDCIdentities))
	smux.Handle("DELETE /api/v1/me/oidc-identities/{id}", auth(deleteUserOIDCIdentity))
	smux.Handle("GET /api/v1/me/webauthn/credentials", auth(webauthnUserCredentialsList))
	smux.Handle("DELETE /api/v1/me/webauthn/credentials/{id}", auth(webauthnUserCredentialDelete))
	smux.Handle("POST /api/v1/me/webauthn/register/begin", auth(webauthnUserRegisterBegin))
	smux.Handle("POST /api/v1/me/webauthn/register/finish", auth(webauthnUserRegisterFinish))
	smux.Handle("GET /api/v1/me/totp/setup", auth(totpSetupHandler))
	smux.Handle("POST /api/v1/me/totp/confirm", auth(totpConfirmHandler))
	smux.Handle("DELETE /api/v1/me/totp", auth(totpDisableHandler))
	smux.Handle("DELETE /api/v1/users/me", auth(deprecatedAlias("/api/v1/me", deleteOwnAccount)))
	smux.Handle("POST /api/v1/user/password", auth(deprecatedAlias("/api/v1/me/password", changeOwnPassword)))
	smux.Handle("POST /api/v1/users/me/magic-link", auth(deprecatedAlias("/api/v1/me/magic-link", generateSelfMagicLink)))
	smux.Handle("GET /api/v1/user/oidc-identities", auth(deprecatedAlias("/api/v1/me/oidc-identities", listUserOIDCIdentities)))
	smux.Handle("DELETE /api/v1/user/oidc-identities/{id}", auth(deprecatedAlias("/api/v1/me/oidc-identities/{id}", deleteUserOIDCIdentity)))
	smux.Handle("GET /api/v1/user/webauthn/credentials", auth(deprecatedAlias("/api/v1/me/webauthn/credentials", webauthnUserCredentialsList)))
	smux.Handle("DELETE /api/v1/user/webauthn/credentials/{id}", auth(deprecatedAlias("/api/v1/me/webauthn/credentials/{id}", webauthnUserCredentialDelete)))
	smux.Handle("POST /api/v1/user/webauthn/register/begin", auth(deprecatedAlias("/api/v1/me/webauthn/register/begin", webauthnUserRegisterBegin)))
	smux.Handle("POST /api/v1/user/webauthn/register/finish", auth(deprecatedAlias("/api/v1/me/webauthn/register/finish", webauthnUserRegisterFinish)))
	smux.Handle("GET /api/v1/auth/totp/setup", auth(deprecatedAlias("/api/v1/me/totp/setup", totpSetupHandler)))
	smux.Handle("POST /api/v1/auth/totp/confirm", auth(deprecatedAlias("/api/v1/me/totp/confirm", totpConfirmHandler)))
	smux.Handle("DELETE /api/v1/auth/totp", auth(deprecatedAlias("/api/v1/me/totp", totpDisableHandler)))
	smux.Handle("GET /api/v1/users/{id}", auth(getUser))
	smux.Handle("GET /api/v1/users/{id}/organizations", auth(getUserOrganizations))
	smux.Handle("PUT /api/v1/users/{id}", auth(updateUser))
	smux.Handle("GET /api/v1/pending-invites", auth(listPendingInvites))
	smux.Handle("POST /api/v1/pending-invites/{id}/resend", auth(resendInvite))
	smux.Handle("POST /api/v1/users/{id}/verify", auth(sendVerification))
	smux.Handle("POST /api/v1/users/{id}/magic-link", auth(generateAdminMagicLink))
	smux.Handle("POST /api/v1/users/{id}/telegram/message", auth(sendTelegramMessageToUser))

	// API key endpoints (protected)
	smux.Handle("GET /api/v1/apikeys", auth(listAPIKeys))
	smux.Handle("POST /api/v1/apikeys", auth(createAPIKey))
	smux.Handle("DELETE /api/v1/apikeys/{id}", auth(deleteAPIKey))
	// Not wrapped in auth(): renewAPIKey looks up the api_keys row directly
	// (needs its id/expires_at/created_at, which resolveCaller doesn't expose)
	// rather than going through the generic session/API-key resolver.
	smux.Handle("POST /api/v1/apikeys/renew", http.HandlerFunc(renewAPIKey))
	// Not wrapped in auth(): revokeCurrentAPIKey authenticates by the presented
	// key itself (self-revoke), same reasoning as renewAPIKey above.
	smux.Handle("DELETE /api/v1/apikeys/current", http.HandlerFunc(revokeCurrentAPIKey))
	// #1366: same self-authenticated-by-presenting-the-key shape as renewAPIKey.
	smux.Handle("POST /api/v1/apikeys/rotate-signing-secret", http.HandlerFunc(rotateSigningSecret))
	smux.Handle("POST /api/v1/publishers", auth(createPublisher))
	smux.Handle("POST /api/v1/publishers/token", auth(publisherToken))
	smux.Handle("POST /api/v1/publishers/{id}/regenerate-key", auth(regeneratePublisherKey))
	// #1370: publisher webhook subscriptions.
	smux.Handle("GET /api/v1/publishers/{id}/webhooks", auth(listPublisherWebhooks))
	smux.Handle("POST /api/v1/publishers/{id}/webhooks", auth(accountMutationLimit(createPublisherWebhook)))
	smux.Handle("PATCH /api/v1/publishers/{id}/webhooks/{webhook_id}", auth(accountMutationLimit(patchPublisherWebhook)))
	smux.Handle("DELETE /api/v1/publishers/{id}/webhooks/{webhook_id}", auth(accountMutationLimit(deletePublisherWebhook)))
	smux.Handle("POST /api/v1/publishers/{id}/webhooks/{webhook_id}/test", auth(accountMutationLimit(testPublisherWebhook)))
	smux.Handle("POST /api/v1/publishers/{id}/reconnect-invite", auth(createPublisherReconnectInvite))
	smux.Handle("DELETE /api/v1/publishers/{id}", auth(deletePublisher))

	// Invite management (protected)
	smux.Handle("GET /api/v1/invites", auth(listInvites))
	smux.Handle("POST /api/v1/invites", auth(createInvite))
	smux.Handle("DELETE /api/v1/invites/{token}", auth(revokeInvite))

	// Session endpoints (protected)
	smux.Handle("GET /api/v1/sessions", auth(getSessions))
	smux.Handle("DELETE /api/v1/sessions/{id}", auth(deleteSession))
	smux.Handle("POST /api/v1/sessions/revoke-others", auth(revokeOtherSessions))
}

// registerSeriesRoutes registers event series.
func registerSeriesRoutes(smux routeMux) {
	auth := tokenAuth

	// Event series endpoints
	smux.Handle("GET /api/v1/series", auth(getSeries))
	smux.Handle("POST /api/v1/series", auth(createSeries))
	smux.HandleFunc("GET /api/v1/series-by-token/{token}", getSeriesByToken)
	smux.HandleFunc("PATCH /api/v1/series-by-token/{token}/events/{eventID}", patchSeriesEventDescription)
	smux.Handle("GET /api/v1/series/{id}", auth(getSeriesByID))
	smux.Handle("PUT /api/v1/series/{id}", auth(updateSeries))
	smux.Handle("DELETE /api/v1/series/{id}", auth(deleteSeries))
	smux.Handle("POST /api/v1/series/{id}/add-date", auth(addSeriesDate))
	smux.Handle("POST /api/v1/series/{id}/apply-to-events", auth(http.HandlerFunc(applySeriesEventsHandler)))
	smux.Handle("POST /api/v1/series/{id}/descriptions", auth(http.HandlerFunc(updateSeriesDescriptions)))
	smux.Handle("POST /api/v1/series/{id}/assign-events", auth(http.HandlerFunc(assignSeriesEvents)))
	smux.Handle("POST /api/v1/series/{id}/token/regenerate", auth(regenerateSeriesToken))
	smux.Handle("POST /api/v1/series/{id}/token/revoke", auth(revokeSeriesToken))
	smux.Handle("GET /api/v1/series/{id}/events", auth(http.HandlerFunc(getSeriesEvents)))
	smux.Handle("PUT /api/v1/series/{id}/events/{event_id}", auth(http.HandlerFunc(addSeriesEvent)))
	smux.Handle("DELETE /api/v1/series/{id}/events/{event_id}", auth(http.HandlerFunc(removeSeriesEvent)))

	// Series image endpoints
	smux.HandleFunc("GET /api/v1/series-images/{id}", getSeriesImage)
	smux.Handle("POST /api/v1/series/{id}/image", auth(uploadSeriesImage))
	smux.Handle("POST /api/v1/series-images/{id}", auth(deprecatedAlias("/api/v1/series/{id}/image", uploadSeriesImage))) // deprecated (#1384)
	smux.Handle("DELETE /api/v1/series/{id}/image", auth(http.HandlerFunc(deleteSeriesImage)))
	smux.Handle("DELETE /api/v1/series-images/{id}", auth(deprecatedAlias("/api/v1/series/{id}/image", http.HandlerFunc(deleteSeriesImage)))) // deprecated (#1384)
}

// registerOrgRoutes registers organization writes.
func registerOrgRoutes(smux routeMux) {
	auth := tokenAuth

	// Organization writes (protected)
	smux.Handle("POST /api/v1/organizations", auth(accountMutationLimit(createOrganization)))
	smux.Handle("GET /api/v1/organizations/check-actor-name", auth(checkActorName))
	smux.Handle("PUT /api/v1/organizations/{id}", auth(accountMutationLimit(updateOrganization)))
	smux.Handle("PATCH /api/v1/organizations/{id}", auth(accountMutationLimit(patchOrganization)))
	smux.Handle("DELETE /api/v1/organizations/{id}", auth(deleteOrganization))
	smux.Handle("GET /api/v1/organizations/{id}/members", auth(getOrganizationMembers))
	smux.Handle("POST /api/v1/organizations/{id}/members", auth(addOrganizationMember))
	smux.Handle("DELETE /api/v1/organizations/{id}/members/{user_id}", auth(removeOrganizationMember))
	smux.Handle("GET /api/v1/organizations/{id}/syndication", auth(http.HandlerFunc(getSyndicationConfig)))
	smux.Handle("PUT /api/v1/organizations/{id}/syndication", auth(http.HandlerFunc(putSyndicationConfig)))
	smux.Handle("GET /api/v1/organizations/{id}/telegram", auth(http.HandlerFunc(getOrgTelegram)))                       // #1945
	smux.Handle("PUT /api/v1/organizations/{id}/telegram", auth(accountMutationLimit(http.HandlerFunc(putOrgTelegram)))) // #1945
}

// registerFeedRoutes registers fetch sources and feed suggestions.
func registerFeedRoutes(smux routeMux) {
	auth := tokenAuth

	// Fetch URL endpoints (protected)
	smux.Handle("GET /api/v1/feeds", auth(getFetchSources))
	smux.Handle("GET /api/v1/fetchurl", auth(deprecatedAlias("/api/v1/feeds", getFetchSources))) // deprecated (#1384)
	smux.Handle("POST /api/v1/feeds", auth(fetchURL))
	smux.Handle("POST /api/v1/fetchurl", auth(deprecatedAlias("/api/v1/feeds", fetchURL))) // deprecated (#1384)
	// Anonymous feed suggestion (#1333 phase 1) — no auth, rate-limited like
	// the anonymous event-suggestion endpoints above.
	smux.HandleFunc("POST /api/v1/feeds/suggest-preview", fetchSuggestPreviewHandler)
	smux.HandleFunc("POST /api/v1/fetchurl/suggest-preview", deprecatedAlias("/api/v1/feeds/suggest-preview", fetchSuggestPreviewHandler)) // deprecated (#1384)
	smux.HandleFunc("POST /api/v1/feeds/suggest", fetchSuggestHandler)
	smux.HandleFunc("POST /api/v1/fetchurl/suggest", deprecatedAlias("/api/v1/feeds/suggest", fetchSuggestHandler)) // deprecated (#1384)
	smux.Handle("POST /api/v1/feeds/bulk-delete", auth(bulkDeleteFetchSources))
	smux.Handle("POST /api/v1/fetchurl/bulk-delete", auth(deprecatedAlias("/api/v1/feeds/bulk-delete", bulkDeleteFetchSources))) // deprecated (#1384)
	smux.Handle("POST /api/v1/feeds/bulk-fetch", auth(bulkFetchURLsByIDs))
	smux.Handle("POST /api/v1/fetchurl/bulk-fetch", auth(deprecatedAlias("/api/v1/feeds/bulk-fetch", bulkFetchURLsByIDs))) // deprecated (#1384)
	smux.Handle("POST /api/v1/feeds/bulk-assign-org", auth(bulkAssignFetchSourceOrg))
	smux.Handle("POST /api/v1/fetchurl/bulk-assign-org", auth(deprecatedAlias("/api/v1/feeds/bulk-assign-org", bulkAssignFetchSourceOrg))) // deprecated (#1384)
	smux.Handle("GET /api/v1/feeds/{id}", auth(getFetchSource))
	smux.Handle("POST /api/v1/feeds/{id}/robots-ack", auth(robotsAckFetchSource))
	smux.Handle("GET /api/v1/fetchurl/{id}", auth(deprecatedAlias("/api/v1/feeds/{id}", getFetchSource))) // deprecated (#1384)
	smux.Handle("PATCH /api/v1/feeds/{id}", auth(patchFetchSource))
	smux.Handle("PATCH /api/v1/fetchurl/{id}", auth(deprecatedAlias("/api/v1/feeds/{id}", patchFetchSource))) // deprecated (#1384)
	smux.Handle("DELETE /api/v1/feeds/{id}", auth(deleteFetchSource))
	smux.Handle("DELETE /api/v1/fetchurl/{id}", auth(deprecatedAlias("/api/v1/feeds/{id}", deleteFetchSource))) // deprecated (#1384)
	smux.Handle("POST /api/v1/feeds/{id}/fetch", auth(fetchURLByID))
	smux.Handle("GET /api/v1/feeds/{id}/fetch/{job}", auth(getFetchJob))
	smux.Handle("POST /api/v1/fetchurl/{id}/fetch", auth(deprecatedAlias("/api/v1/feeds/{id}/fetch", fetchURLByID))) // deprecated (#1384)

	// Pending feed suggestions review (#1333 phase 2) — same admin-or-org-member
	// posture as pending_registrations; enforced inside each handler.
	smux.Handle("GET /api/v1/feeds/suggestions", auth(listPendingFetchSuggestionsHandler))
	smux.Handle("GET /api/v1/fetchurl-suggestions", auth(deprecatedAlias("/api/v1/feeds/suggestions", listPendingFetchSuggestionsHandler))) // deprecated (#1384)
	smux.Handle("POST /api/v1/feeds/suggestions/{id}/approve", auth(approveFetchSuggestionHandler))
	smux.Handle("POST /api/v1/fetchurl-suggestions/{id}/approve", auth(deprecatedAlias("/api/v1/feeds/suggestions/{id}/approve", approveFetchSuggestionHandler))) // deprecated (#1384)
	smux.Handle("POST /api/v1/feeds/suggestions/{id}/reject", auth(rejectFetchSuggestionHandler))
	smux.Handle("POST /api/v1/fetchurl-suggestions/{id}/reject", auth(deprecatedAlias("/api/v1/feeds/suggestions/{id}/reject", rejectFetchSuggestionHandler))) // deprecated (#1384)
}
