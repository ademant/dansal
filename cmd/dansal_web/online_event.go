package main

import (
	"net/http"
	"strings"
)

// Online and hybrid events (#2044). The API stores attendance_mode
// ("offline", "online", "mixed") and online_url; these helpers are the web
// side's single reading of them.

// onlineAttendance reports whether an event takes place (also) online.
func onlineAttendance(mode string) bool { return mode == "online" || mode == "mixed" }

// onlineOnly reports an online-only event: no venue, no map pin.
func onlineOnly(e Event) bool { return e.AttendanceMode == "online" }

// attendanceSchema maps the mode to its schema.org eventAttendanceMode.
func attendanceSchema(mode string) string {
	switch mode {
	case "online":
		return "https://schema.org/OnlineEventAttendanceMode"
	case "mixed":
		return "https://schema.org/MixedEventAttendanceMode"
	}
	return "https://schema.org/OfflineEventAttendanceMode"
}

// attendanceFromForm reads the event form's attendance fields. An unknown
// mode counts as offline; the API validates the link.
func attendanceFromForm(r *http.Request) (mode, onlineURL string) {
	mode = r.FormValue("attendance_mode")
	if !onlineAttendance(mode) {
		return "offline", ""
	}
	return mode, strings.TrimSpace(r.FormValue("online_url"))
}

// formOnlineOnly reports a form submit for an online-only event, whose
// venue fields are ignored (the picker is hidden but keeps its values).
func formOnlineOnly(r *http.Request) bool { return r.FormValue("attendance_mode") == "online" }
