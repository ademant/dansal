package main

import (
	"html/template"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func templateFiles(t *testing.T) []string {
	t.Helper()
	var files []string
	for family, variants := range templateVariantDirs {
		for variant, dir := range variants {
			err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if !d.IsDir() && strings.HasSuffix(p, ".html") {
					files = append(files, p)
				}
				return nil
			})
			if err != nil {
				t.Fatalf("walk %s/%s (%s): %v", family, variant, dir, err)
			}
		}
	}
	if len(files) == 0 {
		t.Fatal("no templates found — the embedded FS path changed?")
	}
	sort.Strings(files)
	return files
}

// Every page template is parsed lazily at request time from the embedded FS
// (see frontend.go), so a syntax error in any of them — including templates
// only reachable behind admin auth, which no other test renders — would
// otherwise surface as a broken page in production rather than in CI.
func TestAllTemplatesParse(t *testing.T) {
	sub, err := fs.Sub(templateFS, "templates")
	if err != nil {
		t.Fatalf("sub FS: %v", err)
	}

	count := 0
	for family, variants := range templateVariantDirs {
		for variant, dir := range variants {
			rel := strings.TrimPrefix(dir, "templates/")
			entries, err := fs.ReadDir(sub, rel)
			if err != nil {
				t.Errorf("%s/%s: %v", family, variant, err)
				continue
			}
			for _, e := range entries {
				if e.IsDir() || !strings.HasSuffix(e.Name(), ".html") {
					continue
				}
				p := rel + "/" + e.Name()
				b, err := fs.ReadFile(sub, p)
				if err != nil {
					t.Errorf("%s: %v", p, err)
					continue
				}
				if _, err := template.New(p).Funcs(tmplFuncMap).Parse(string(b)); err != nil {
					t.Errorf("%s: %v", p, err)
				}
				count++
			}
		}
	}
	if count == 0 {
		t.Fatal("no templates found — the embedded FS path changed?")
	}
	t.Logf("parsed %d templates", count)
}
