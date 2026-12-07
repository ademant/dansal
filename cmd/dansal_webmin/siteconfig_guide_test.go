package main

import "testing"

// #2006: the newcomer guide is one of the multi-language texts, with no
// shipped default (nothing unreviewed is published).
func TestGuideIsEditableWithoutDefault(t *testing.T) {
	if !validLegalDocument("guide") {
		t.Fatal("guide not accepted by the text save handler")
	}
	found := false
	for _, f := range buildMultiLangFields(nil) {
		if f.Key == "guide" {
			found = true
		}
	}
	if !found {
		t.Error("guide missing from the site-config editors")
	}
	if multiLangDefaults["guide"] != nil {
		t.Error("guide must not ship a default text")
	}
}
