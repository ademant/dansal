// Package hashtags derives the hashtags an event is announced with, from its
// tag slugs (#1942). Shared by the fediverse posts (dansal_web) and the
// Telegram group posts (dansal, #1944), so both spell them the same way.
package hashtags

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Max is the most hashtags one event carries.
const Max = 8

// Hashtag is one hashtag: its name without "#", and the tag slug it came from.
type Hashtag struct {
	Name, Slug string
}

// FromSlug derives a hashtag Mastodon and Telegram accept (letters, digits,
// underscore; no hyphen) from a tag slug: bal-folk → BalFolk.
func FromSlug(slug string) string {
	var b strings.Builder
	for _, part := range strings.FieldsFunc(slug, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		r, n := utf8.DecodeRuneInString(part)
		b.WriteRune(unicode.ToUpper(r))
		b.WriteString(part[n:])
	}
	return b.String()
}

// Build returns the hashtags for an event's tag slugs: per slug the derived
// one, then the extra hashtags extra(slug) names (tags.yaml "hashtags"),
// deduplicated case-insensitively and capped at Max. extra may be nil.
func Build(slugs []string, extra func(slug string) []string) []Hashtag {
	var out []Hashtag
	seen := map[string]bool{}
	add := func(name, slug string) {
		k := strings.ToLower(name)
		if name == "" || seen[k] || len(out) >= Max {
			return
		}
		seen[k] = true
		out = append(out, Hashtag{name, slug})
	}
	for _, slug := range slugs {
		add(FromSlug(slug), slug)
	}
	if extra != nil {
		for _, slug := range slugs {
			for _, h := range extra(slug) {
				add(h, slug)
			}
		}
	}
	return out
}
