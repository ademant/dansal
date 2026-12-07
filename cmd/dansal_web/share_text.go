package main

import (
	"errors"
	"net/http"
)

// adminEventShareTextHandler serves GET /admin/events/{id}/share-text (#2002)
// for the event page's "post text" dialog: the API's plain-text announcement
// (same format as the Telegram group posts) in the page language, as
// {"text": "..."}. JSON errors rather than a login redirect, since only the
// dialog's fetch calls it.
func adminEventShareTextHandler(client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if getSessionUser(r) == nil {
			writeJSONError(w, r, http.StatusUnauthorized, "login required")
			return
		}
		id, ok := intPathValueOr400(w, r, "id", "invalid id")
		if !ok {
			return
		}
		text, err := client.GetEventShareText(r.Context(), id, i18n.detectLang(r), getSessionToken(r))
		switch {
		case errors.Is(err, errNotFound):
			writeJSONError(w, r, http.StatusNotFound, "event not found")
		case err != nil:
			writeJSONError(w, r, http.StatusBadGateway, "could not build the text: "+err.Error())
		default:
			w.Header().Set("Cache-Control", "no-store")
			writeJSONResponse(w, http.StatusOK, map[string]string{"text": text})
		}
	}
}
