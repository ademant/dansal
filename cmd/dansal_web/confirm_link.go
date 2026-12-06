package main

import (
	"net/http"
)

// Emailed one-time links (#1968).
//
// Mail-security gateways (Microsoft Defender Safe Links, Proofpoint,
// Mimecast, Gmail's link checks, …) fetch every URL in an incoming mail
// before the recipient clicks it. When the GET of an emailed link consumed
// its token, the scanner burned it — the user then got "link expired" — and
// for magic login the scanner even received the session cookie.
//
// So every emailed single-use link is split into "show" and "act": the GET
// only renders a confirmation page (confirm_link.html) with one button, and
// the POST that button submits — guarded by the usual one-time form token,
// plus fetchMetadataMiddleware against cross-site posts — calls the API's
// consuming POST endpoint. Register the pair with confirmLinkRoute.

// ConfirmLinkData is passed to confirm_link.html.
type ConfirmLinkData struct {
	HeadingKey string // i18n key of the page heading
	IntroKey   string // i18n key of the explanatory paragraph
	ButtonKey  string // i18n key of the submit button
	FormToken  string
	Retry      bool // the previous submit's form token was rejected
}

// confirmLinkRoute returns the GET handler (confirmation page) and wraps act
// as the POST handler, which only runs once the form guard passed. The form
// posts back to the same URL, so the {token} path value and any query string
// (magic login's ?next=) reach act unchanged.
func confirmLinkRoute(cfg *Config, tmpls *Templates, i18n *I18n, page ConfirmLinkData, act http.HandlerFunc) (get, post http.HandlerFunc) {
	render := func(w http.ResponseWriter, r *http.Request, retry bool) {
		d := page
		d.FormToken = issueFormToken(getClientIP(r))
		d.Retry = retry
		// The token sits in this page's URL: keep it out of caches and out
		// of the Referer of anything the page loads or links to.
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Robots-Tag", "noindex, nofollow")
		renderTemplate(w, tmpls.confirmLink, tmplData(r, cfg, i18n, i18n.T(r, page.HeadingKey), d))
	}
	get = func(w http.ResponseWriter, r *http.Request) {
		render(w, r, false)
	}
	post = func(w http.ResponseWriter, r *http.Request) {
		if guardFormSubmit(w, r, cfg, getClientIP(r)) != formGuardOK {
			// Stale or too-fast submit: show the button again with a fresh
			// form token instead of failing — the emailed token is intact.
			render(w, r, true)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		act(w, r)
	}
	return get, post
}

// handleConfirmLink registers both halves of an emailed one-time link at
// pattern ("/login/magic/{token}", …) on mux.
func handleConfirmLink(mux *http.ServeMux, pattern string, cfg *Config, tmpls *Templates, i18n *I18n, page ConfirmLinkData, act http.HandlerFunc) {
	get, post := confirmLinkRoute(cfg, tmpls, i18n, page, act)
	mux.HandleFunc("GET "+pattern, get)
	mux.HandleFunc("POST "+pattern, post)
}

// The confirmation pages of the emailed one-time links.
var (
	confirmMagicLoginPage     = ConfirmLinkData{HeadingKey: "confirm_magic_heading", IntroKey: "confirm_magic_intro", ButtonKey: "confirm_magic_button"}
	confirmVerifyPage         = ConfirmLinkData{HeadingKey: "confirm_verify_heading", IntroKey: "confirm_verify_intro", ButtonKey: "confirm_verify_button"}
	confirmRegisterPage       = ConfirmLinkData{HeadingKey: "confirm_verify_heading", IntroKey: "confirm_register_intro", ButtonKey: "confirm_verify_button"}
	confirmSuggestPage        = ConfirmLinkData{HeadingKey: "confirm_suggest_heading", IntroKey: "confirm_suggest_intro", ButtonKey: "confirm_suggest_button"}
	confirmContactRequestPage = ConfirmLinkData{HeadingKey: "confirm_contact_heading", IntroKey: "confirm_contact_intro", ButtonKey: "confirm_contact_button"}
	confirmBookingPage        = ConfirmLinkData{HeadingKey: "confirm_booking_heading", IntroKey: "confirm_booking_intro", ButtonKey: "confirm_booking_button"}
	confirmBoardRenewPage     = ConfirmLinkData{HeadingKey: "confirm_board_renew_heading", IntroKey: "confirm_board_renew_intro", ButtonKey: "confirm_board_renew_button"}
)
