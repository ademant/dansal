package main

import (
	"net/http"
	"strings"
)

// doNotTrack returns true when the request signals the user doesn't want tracking.
// Checks DNT and Sec-GPC headers.
func doNotTrack(r *http.Request) bool {
	return r.Header.Get("DNT") == "1" || r.Header.Get("Sec-GPC") == "1"
}

// saveDataOn returns true if the client requested reduced data usage.
func saveDataOn(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Save-Data"), "on")
}
