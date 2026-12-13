package main

import (
	"html/template"
	"reflect"
	"testing"

	"github.com/ademant/dansal/internal/tmplcheck"
)

// TestNoNestedForms (#2142): no page renders a <form> inside another <form>.
// The parser drops the inner one — its buttons submit the outer form and its
// </form> closes the outer one early (#2138, #2141). Fix a report with a
// standalone form after the outer one and form="<id>" on the controls.
func TestNoNestedForms(t *testing.T) {
	tmpls := reflect.ValueOf(loadTemplates()).Elem()
	checked := 0
	for i := range tmpls.NumField() {
		f := tmpls.Field(i)
		if f.Type() != reflect.TypeFor[*template.Template]() || f.IsNil() {
			continue
		}
		tm := (*template.Template)(f.UnsafePointer()) // fields are unexported
		checked++
		for _, e := range tmplcheck.NestedForms(tm) {
			t.Errorf("%s: %s", tmpls.Type().Field(i).Name, e)
		}
	}
	if checked < 5 {
		t.Fatalf("only %d templates checked — Templates fields not reachable?", checked)
	}
}
