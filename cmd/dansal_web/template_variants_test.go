package main

import (
	"html/template"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTemplateVariantFallbackToV1(t *testing.T) {
	tmpls := loadTemplates()
	v2Base, err := template.New("base").Funcs(tmplFuncMap).Parse(`{{define "base"}}V2 FRAME{{template "content" .}}{{end}}`)
	if err != nil {
		t.Fatal(err)
	}
	v2Index, err := v2Base.Clone()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v2Index.Parse(`{{define "content"}}V2 HOME{{end}}`); err != nil {
		t.Fatal(err)
	}
	tmpls.variantSets["v2"] = map[templateFamily]map[string]*template.Template{
		familyPages: {"index": v2Index},
	}

	req := httptest.NewRequest("GET", "/", nil)
	if got := tmpls.resolvePage("v2", familyPages, "index"); got != v2Index {
		t.Error("index did not resolve to the v2 variant")
	}
	if got := variantForRequest(req); got != variantV1 {
		t.Errorf("variantForRequest = %q, want v1", got)
	}

	fallback := tmpls.resolvePage("v2", familyPages, "event")
	if fallback != tmpls.variantSets[variantV1][familyPages]["event"] {
		t.Fatal("missing v2 page did not fall back to the v1 event template")
	}
	rec := httptest.NewRecorder()
	renderTemplate(rec, fallback, TemplateData{Nonce: "n", Data: EventData{}})
	body := rec.Body.String()
	if !strings.HasPrefix(body, "<!DOCTYPE html>") || !strings.Contains(body, `<html lang=""`) {
		t.Errorf("fallback page did not render the whole v1 base.html: %s", body[:min(120, len(body))])
	}
	if strings.Contains(body, "V2 FRAME") {
		t.Error("fallback page mixed in the v2 frame")
	}

	if got := tmpls.resolvePage("v2", familyEmbed, "embed_events"); got != tmpls.variantSets[variantV1][familyEmbed]["embed_events"] {
		t.Error("embed family did not resolve to its v1 set")
	}
}
