package main

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// TestV2JSPure runs the table tests for v2.js's pure functions (filters,
// date ranges, calendar layout) in node (#2285, #2286).
func TestV2JSPure(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	js, err := filepath.Abs("static/v2/v2.js")
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("node", "testdata/v2_js_test.js", js).CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}
