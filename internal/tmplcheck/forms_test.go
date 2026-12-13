package tmplcheck

import (
	"html/template"
	"strings"
	"testing"
)

func TestNestedForms(t *testing.T) {
	cases := []struct {
		name, src string
		nested    int
	}{
		{"flat", `<form a></form><form b></form>`, 0},
		{"nested", `<form a><form b></form></form>`, 1},
		{"row form in bulk form",
			`<form id="bulk">{{range .}}<tr><td><form method="post" action="/x/{{.}}/cancel"><button>c</button></form></td></tr>{{end}}</form>`, 1},
		{"standalone row forms after the bulk form (#2138)",
			`<form id="bulk">{{range .}}<button form="row-{{.}}">c</button>{{end}}</form><div hidden>{{range .}}<form id="row-{{.}}"></form>{{end}}</div>`, 0},
		{"same condition opens and closes",
			`{{if .A}}<form id="bulk">{{end}}<table></table>{{if .A}}</form>{{end}}<form id="other"></form>`, 0},
		{"conditional outer form still open",
			`{{if .A}}<form id="bulk">{{end}}<form id="inner"></form>{{if .A}}</form>{{end}}`, 1},
		{"if/else alternatives", `{{if .A}}<form a>{{else}}<form b>{{end}}</form>`, 0},
		{"attribute action splits the tag",
			`<form action="/{{.}}" data-x="{{.}}"><input name="q"></form><form b></form>`, 0},
		{"comment and script ignored",
			`<form a><!-- <form> --><script>el.innerHTML='<form x></form>';</script></form>`, 0},
		{"quoted > in attribute", `<form a data-x="a>b"><form b></form></form>`, 1},
		{"via template call",
			`{{define "row"}}<form r></form>{{end}}<form a>{{template "row" .}}</form>`, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tm := template.Must(template.New("base").Parse(c.src))
			errs := NestedForms(tm)
			if len(errs) != c.nested {
				t.Fatalf("got %d reports, want %d: %s", len(errs), c.nested, strings.Join(errs, "; "))
			}
		})
	}
}
