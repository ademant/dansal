package main

import (
	"html/template"
	"strings"
	"testing"
)

// #1951: websiteURL makes stored website values absolute and hides invalid
// ones, so no template renders a relative href or a bad JSON-LD url.
func TestWebsiteURLTemplateFunc(t *testing.T) {
	f, ok := tmplFuncsChat["websiteURL"].(func(string) string)
	if !ok {
		t.Fatal("websiteURL missing from tmplFuncsChat")
	}
	for in, want := range map[string]string{
		"www.wandernundtanzen.de": "https://www.wandernundtanzen.de",
		"https://x.de/p":          "https://x.de/p",
		"Kulturkreis -Mülheim.de": "",
		"javascript:alert(1)":     "",
		"":                        "",
	} {
		if got := f(in); got != want {
			t.Errorf("websiteURL(%q) = %q, want %q", in, got, want)
		}
	}

	tpl := template.Must(template.New("t").Funcs(tmplFuncsChat).Parse(
		`{{with websiteURL .}}<a href="{{.}}">web</a>{{end}}`))
	for in, want := range map[string]string{
		"Kulturforum-Logenhaus.de": `<a href="https://Kulturforum-Logenhaus.de">web</a>`,
		"Kulturkreis -Mülheim.de":  ``,
	} {
		var b strings.Builder
		if err := tpl.Execute(&b, in); err != nil {
			t.Fatal(err)
		}
		if b.String() != want {
			t.Errorf("render(%q) = %q, want %q", in, b.String(), want)
		}
	}
}
