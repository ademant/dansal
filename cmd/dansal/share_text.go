package main

import "net/http"

// GET /api/v1/events/{id}/share-text?lang=xx (#2002): the event announcement
// as plain text, in the same format as the Telegram group posts, for a
// logged-in user to paste into another group or social network by hand.
// Published events only; an unknown lang falls back like the emails do.
func getEventShareText(w http.ResponseWriter, r *http.Request) {
	id, ok := requireIntPathValue(w, r, "id", "invalid id")
	if !ok {
		return
	}
	lang := r.URL.Query().Get("lang")
	if _, known := emailTexts[lang]; !known {
		lang = ""
	}
	e, err := loadPublishedTgEvent(id)
	if !rowOr404(w, err, "Event not found") {
		return
	}
	writeJSON(w, map[string]string{"text": eventPostText(e, lang, loadExtraHashtags(), false)})
}
