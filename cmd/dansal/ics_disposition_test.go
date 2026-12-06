package main

import (
	"mime"
	"strings"
	"testing"
)

// #1974: filenames derived from tag/town names must be properly encoded so
// spaces and non-ASCII don't break the Content-Disposition header.
func TestICSDisposition(t *testing.T) {
	cases := []string{"balfolk", "Bad Homburg", "Köln", `weird"name`}
	for _, name := range cases {
		got := icsDisposition(name)
		if !strings.HasPrefix(got, "attachment") {
			t.Fatalf("%q: missing attachment disposition: %q", name, got)
		}
		// Must round-trip through the standard parser without error.
		_, params, err := mime.ParseMediaType(got)
		if err != nil {
			t.Fatalf("%q: produced unparseable header %q: %v", name, got, err)
		}
		if fn := params["filename"]; fn != name+".ics" {
			t.Fatalf("%q: filename round-trip = %q, want %q", name, fn, name+".ics")
		}
	}
}
