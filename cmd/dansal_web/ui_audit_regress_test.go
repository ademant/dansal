package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// #2277: a card that is itself one <a> must not contain markdownHTML output —
// a link in the source Markdown becomes an <a> inside the card's <a>, which
// browsers repair by closing the card early (empty, unnamed card link).
// Inside a link use markdownPreviewHTML, which unwraps anchors to their text.
// Heuristic: an "<a " opened earlier in the template and not yet closed by
// "</a>" before the markdownHTML call.
func TestNoMarkdownLinksInsideLinks(t *testing.T) {
	entries, err := os.ReadDir("templates")
	if err != nil {
		t.Fatal(err)
	}
	call := regexp.MustCompile(`\bmarkdownHTML\b`)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".html") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("templates", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		s := string(raw)
		for _, loc := range call.FindAllStringIndex(s, -1) {
			pre := s[:loc[0]]
			open := max(strings.LastIndex(pre, "<a "), strings.LastIndex(pre, "<a\n"))
			if open > strings.LastIndex(pre, "</a>") {
				t.Errorf("%s:%d: markdownHTML inside an open <a> — use markdownPreviewHTML",
					e.Name(), strings.Count(pre, "\n")+1)
			}
		}
	}
}

// #2273: the phone footer media query has the same specificity as the base
// .footer-inner grid rule, so it only wins when it comes later in base.css.
func TestPhoneFooterRuleAfterBaseGrid(t *testing.T) {
	raw, err := os.ReadFile("static/base.css")
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	base := strings.Index(s, ".footer-inner{display:grid")
	phone := strings.Index(s, ".footer-inner{display:flex;flex-direction:column")
	if base < 0 || phone < 0 {
		t.Fatalf("footer rules not found (base %d, phone %d)", base, phone)
	}
	if phone < base {
		t.Error("phone .footer-inner rule comes before the base grid rule; the grid wins and the footer never stacks")
	}
}
