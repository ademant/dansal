package main

import (
	"net/http"
	"strings"
)

// uiVariantAPGuard keeps a ui_variants domain (#2283) free of any fediverse
// identity and of domain-bound login endpoints: ActivityPub actors, inboxes,
// outboxes and Event objects, WebFinger, NodeInfo, host-meta, the Telegram
// webhook and the WebAuthn/passkey endpoints answer 404 there. Content
// negotiation on the shared HTML/AP URLs is disabled in isAPRequest. The main
// domain and unlisted hosts are not affected.
func uiVariantAPGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if variantForRequest(r) != variantV1 && isUIVariantAPPath(r.URL.Path) {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// isUIVariantAPPath reports whether p is one of the paths uiVariantAPGuard
// refuses on a ui_variants domain.
func isUIVariantAPPath(p string) bool {
	switch p {
	case "/actors", "/.well-known/webfinger", "/.well-known/nodeinfo",
		"/nodeinfo/2.0", "/nodeinfo/2.1", "/.well-known/host-meta",
		"/.well-known/host-meta.json", "/.well-known/passkey-endpoints",
		"/inbox", "/federation/inbox", "/telegram/webhook":
		return true
	}
	parts := strings.Split(strings.Trim(p, "/"), "/")
	if len(parts) == 3 {
		switch {
		case parts[0] == "org" && (parts[2] == "outbox" || parts[2] == "followers" || parts[2] == "following" || parts[2] == "inbox"):
			return true
		case parts[0] == "tags" && parts[2] == "inbox":
			return true
		case parts[0] == "events" && parts[2] == "ap-event":
			return true
		}
	}
	if len(parts) == 4 && parts[0] == "federation" && parts[1] == "u" && parts[3] == "inbox" {
		return true
	}
	for _, part := range parts {
		if part == "webauthn" || part == "passkeys" {
			return true
		}
	}
	return false
}
