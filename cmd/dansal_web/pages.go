package main

import (
	"bytes"
	"github.com/ademant/dansal/internal/logging"
	"html"
	"html/template"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"gopkg.in/yaml.v2"
)

// legalMarkdown is the shared renderer for impressum/privacy/terms (#1464):
// GFM (tables, strikethrough, autolinks, task lists) on top of base
// CommonMark. The bare goldmark.Convert() convenience function used before
// only ran CommonMark — the privacy policy's data-category/cookie/transfer
// tables (GFM pipe-table syntax, written per #1438's checklist) rendered as
// raw "| pipe | text |" blobs inside a <p> instead of an HTML <table>.
var legalMarkdown = goldmark.New(goldmark.WithExtensions(extension.GFM))

type PagesContent struct {
	Contact   map[string]string `yaml:"contact"`
	Impressum map[string]string `yaml:"impressum"`
}

func loadPagesContent(path string) *PagesContent {
	if path == "" {
		return &PagesContent{}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		logging.Errorf("pages: read %s: %v", path, err)
		return &PagesContent{}
	}
	var pc PagesContent
	if err := yaml.Unmarshal(data, &pc); err != nil {
		logging.Errorf("pages: parse %s: %v", path, err)
		return &PagesContent{}
	}
	return &pc
}

func (pc *PagesContent) ContactText(lang string) string {
	if pc == nil || pc.Contact == nil {
		return ""
	}
	if v, ok := pc.Contact[lang]; ok {
		return v
	}
	if v, ok := pc.Contact["de"]; ok {
		return v
	}
	return ""
}

func (pc *PagesContent) ImpressumText(lang string) string {
	if pc == nil || pc.Impressum == nil {
		return ""
	}
	if v, ok := pc.Impressum[lang]; ok {
		return v
	}
	if v, ok := pc.Impressum["de"]; ok {
		return v
	}
	return ""
}

func (pc *PagesContent) ImpressumHTML(lang string) template.HTML {
	text := pc.ImpressumText(lang)
	if text == "" {
		return ""
	}
	return template.HTML(`<pre class="impressum-text">` + html.EscapeString(text) + `</pre>`)
}

// LegalMarkdownHTML reads {dir}/{name}.md, renders it as sanitised HTML.
// Returns "" when the file does not exist or dir is empty.
func LegalMarkdownHTML(dir, name string) template.HTML {
	if dir == "" {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(dir, name+".md"))
	if err != nil {
		return ""
	}
	return LegalMarkdownTextHTML(name, string(data))
}

func LegalMarkdownFileAvailable(dir, name string) bool {
	if dir == "" {
		return false
	}
	info, err := os.Stat(filepath.Join(dir, name+".md"))
	return err == nil && !info.IsDir()
}

// homeIntroReplacer fills the home intro's placeholders. "%%" → "%" keeps
// intros written for the old fmt.Sprintf rendering (which needed "%%" for a
// literal percent sign) unchanged; a lone "%" now simply stays a "%".
func homeIntroReplacer(siteName string) *strings.Replacer {
	return strings.NewReplacer("%%", "%", "%s", escapeMarkdownText(siteName))
}

// escapeMarkdownText backslash-escapes every ASCII punctuation character
// (CommonMark allows that for all of them), so a site name is inserted as
// plain text: "*" can't start emphasis and "example.org" isn't autolinked.
func escapeMarkdownText(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r < 128 && (unicode.IsPunct(r) || unicode.IsSymbol(r)) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// HomeIntroHTML renders the webmin-editable homepage intro (#1298) as
// Markdown (#1991) with the legal pages' renderer and sanitiser: raw HTML is
// omitted, link schemes are limited to safeSchemes. "%s" becomes the site
// name. Plain-text intros render as before, one <p> per paragraph.
func HomeIntroHTML(text, siteName string) template.HTML {
	return LegalMarkdownTextHTML("home_intro", homeIntroReplacer(siteName).Replace(text))
}

func LegalMarkdownTextHTML(name, text string) template.HTML {
	if text == "" {
		return ""
	}
	var buf bytes.Buffer
	if err := legalMarkdown.Convert([]byte(text), &buf); err != nil {
		logging.Errorf("legal markdown %s: render error: %v", name, err)
		return template.HTML(`<pre>` + html.EscapeString(text) + `</pre>`)
	}
	return template.HTML(sanitizeMarkdownHTML(buf.String()))
}
