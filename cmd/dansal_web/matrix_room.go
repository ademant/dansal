package main

import (
	"net/http"
	"strings"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

// matrixRoomThrottle (#2159) bounds how many board rooms one IP can have
// created by clicking "Chat on Matrix": 10 per hour.
var matrixRoomThrottle = newSubmissionThrottleForget(10, time.Hour, 2*time.Hour)

// POST /events/{id}/matrix (#2159): the board's "Chat on Matrix" button when
// the event has no room yet. The API creates it (or returns the one that
// exists by now) and the visitor goes to its matrix.to page. A POST, so
// crawlers and link previews never create rooms.
func matrixRoomHandler(cfg *Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		eventID, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		ip := getClientIP(r)
		if matrixRoomThrottle.isBlocked(ip) {
			logging.Warnf("%s ip=%s path=%s", publicBlock, ip, r.URL.Path)
			boardErrorRedirect(w, r, eventID, "board_throttled")
			return
		}
		matrixRoomThrottle.record(ip)
		var res struct {
			URL string `json:"url"`
		}
		err := apSocketCall(cfg.AdminSocket, apSocketRequest{Cmd: "matrix-room", EventID: eventID}, &res)
		if err != nil || !strings.HasPrefix(res.URL, "https://matrix.to/#/") {
			if err != nil && err.Error() != "unavailable" {
				logging.Errorf("dansal-web: matrix room for event %d: %v", eventID, err)
			}
			boardErrorRedirect(w, r, eventID, "board_matrix_unavailable")
			return
		}
		http.Redirect(w, r, res.URL, http.StatusSeeOther)
	}
}
