package main

import (
	"io/fs"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

func TestFormRadio(t *testing.T) {
	for _, c := range []struct{ body, want string }{
		{"food=__unset__", ""},
		{"food=potluck", "potluck"},
		{"food=", ""},
		{"", ""},
	} {
		r := httptest.NewRequest("POST", "/", strings.NewReader(c.body))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if got := formRadio(r, "food"); got != c.want {
			t.Errorf("formRadio(%q) = %q, want %q", c.body, got, c.want)
		}
	}
	// The attribute radios: the sentinel (and Ladybird's "on") leave the
	// attribute unset, only "1"/"0" record a value.
	r := httptest.NewRequest("POST", "/", strings.NewReader(url.Values{
		"attr_bar": {radioUnset}, "attr_kitchen": {"on"}, "attr_toilet": {"1"}, "attr_wheelchair": {"0"},
	}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	got := eventAttrsFromForm(r)
	if len(got) != 2 || got["toilet"] != true || got["wheelchair"] != false {
		t.Errorf("eventAttrsFromForm = %v, want toilet:true wheelchair:false only", got)
	}
}

// #2093: a radio with value="" makes Ladybird submit "on". Every radio's
// "not specified" option must use radioUnset instead.
func TestNoRadioWithEmptyValue(t *testing.T) {
	re := regexp.MustCompile(`<input[^>]*type="radio"[^>]*\svalue=""`)
	fs.WalkDir(templateFS, "templates", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".html") {
			return err
		}
		b, _ := fs.ReadFile(templateFS, path)
		for _, m := range re.FindAll(b, -1) {
			t.Errorf("%s: radio with value=\"\" (use %s): %s", path, radioUnset, m)
		}
		return nil
	})
}
