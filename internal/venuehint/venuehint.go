// Package venuehint finds an explicit venue field in an event's free-text
// description (#2003). Shared by the feed import (cmd/dansal, which uses it
// match-only when a feed has no location) and the admin "no venue" worklist
// (cmd/dansal_web, which shows it as a hint), so both read the same rule.
package venuehint

import (
	"regexp"
	"strings"
)

// reVenueField matches "Ort: X" (or "Veranstaltungsort: X") at the start of
// a line or after a comma/semicolon — folkstanz.in-berlin.de writes
// "…, Musik: …, Ort: Wasserturm Kreuzberg, 10 €". The value runs to the next
// comma, semicolon or line end. Prose like "im Nachbarschaftshaus …" is
// deliberately not a venue field.
var reVenueField = regexp.MustCompile(`(?im)(?:^|[,;])[ \t]*(?:Veranstaltungs)?ort[ \t]*:[ \t]*([^,;\r\n]+)`)

// FromDescription returns the venue named by an explicit venue field in
// description, or "" when there is none.
func FromDescription(description string) string {
	m := reVenueField.FindStringSubmatch(description)
	if m == nil {
		return ""
	}
	return strings.TrimSpace(m[1])
}
