package main

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// #2096: every /static/ URL a template or base.js references must be
// served by registerStaticAssets. display.js was embedded nowhere and
// routed nowhere, so /display rendered only its footer.
func TestStaticAssetsReferencedAreServed(t *testing.T) {
	mux := http.NewServeMux()
	registerStaticAssets(mux)

	ref := regexp.MustCompile(`["'](/static/[^"'?{ ]+)`)
	paths := map[string]string{} // path -> first file referencing it
	add := func(file string, b []byte) {
		for _, m := range ref.FindAllSubmatch(b, -1) {
			p := string(m[1])
			if strings.HasSuffix(p, "/") {
				// A prefix completed at run time: flatpickr/l10n/<code>.js.
				if p == "/static/flatpickr/l10n/" {
					p += "de.js"
				} else {
					t.Errorf("%s: unchecked /static/ prefix %s", file, p)
					continue
				}
			}
			if _, ok := paths[p]; !ok {
				paths[p] = file
			}
		}
	}
	fs.WalkDir(templateFS, "templates", func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(path, ".html") {
			b, _ := fs.ReadFile(templateFS, path)
			add(path, b)
		}
		return err
	})
	add("static/base.js", baseJS)
	if _, ok := paths["/static/display.js"]; !ok {
		t.Fatal("display.html no longer references /static/display.js; the test's regexp is out of date")
	}
	for p, file := range paths {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", p, nil))
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Errorf("%s (referenced in %s): status %d, %d bytes", p, file, rec.Code, rec.Body.Len())
		}
	}
}
