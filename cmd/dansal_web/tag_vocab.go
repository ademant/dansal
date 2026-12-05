package main

import (
	"context"
	"fmt"
	"github.com/ademant/dansal/internal/hashtags"
	"slices"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"
)

// tagVocab is the last tag vocabulary GetTags fetched, for code that has no
// client at hand (the ActivityPub builders, #1942). Empty until the first
// fetch; the helpers below then fall back to what the slug alone gives.
var tagVocab atomic.Pointer[[]Tag]

func setTagVocab(tags []Tag) {
	cp := slices.Clone(tags)
	slices.SortStableFunc(cp, func(a, b Tag) int { return a.SortOrder - b.SortOrder })
	tagVocab.Store(&cp)
}

func loadTagVocab() []Tag {
	if p := tagVocab.Load(); p != nil {
		return *p
	}
	return nil
}

func vocabTag(slug string) (Tag, bool) {
	for _, t := range loadTagVocab() {
		if t.Slug == slug {
			return t, true
		}
	}
	return Tag{}, false
}

// maxEventHashtags caps the hashtags of one federated post (#1942): enough
// for the tags and their synonyms, few enough not to look like spam.
// eventHashtags returns the hashtags for an event's tags (#1942); the
// rules live in internal/hashtags, shared with the Telegram group posts.
func eventHashtags(tags []string) []hashtags.Hashtag {
	return hashtags.Build(tags, func(slug string) []string {
		if t, ok := vocabTag(slug); ok {
			return t.Hashtags
		}
		return nil
	})
}

// apHashtags maps eventHashtags to ActivityStreams Hashtag objects.
func apHashtags(cfg *Config, tags []string) []APHashtag {
	var out []APHashtag
	for _, h := range eventHashtags(tags) {
		out = append(out, APHashtag{
			Type: "Hashtag",
			Name: "#" + h.Name,
			Href: fmt.Sprintf("https://%s/tags/%s", cfg.Domain, h.Slug),
		})
	}
	return out
}

// tagSynonyms returns slug's synonyms for lang (#1943), falling back to the
// "en" list; nil when the tag has none.
func tagSynonyms(slug, lang string) []string {
	t, ok := vocabTag(slug)
	if !ok {
		return nil
	}
	if s := t.Synonyms[lang]; len(s) > 0 {
		return s
	}
	return t.Synonyms["en"]
}

// siteKeywords returns the site's keyword spellings for lang (#1943): the
// synonyms of the first tag, in vocabulary order, that has any. With the
// shipped vocabulary that is bal-folk; a custom vocabulary without
// synonyms gets none, and every use below then drops out.
func siteKeywords(lang string) []string {
	for _, t := range loadTagVocab() {
		if len(t.Synonyms) > 0 {
			return tagSynonyms(t.Slug, lang)
		}
	}
	return nil
}

// normSearchTerm folds case and drops spaces, hyphens and underscores, so
// "Bal Folk", "bal-folk" and "BalFolk" compare equal.
func normSearchTerm(s string) string {
	return strings.Map(func(r rune) rune {
		if r == ' ' || r == '-' || r == '_' {
			return -1
		}
		return unicode.ToLower(r)
	}, s)
}

// tagForSearchTerm finds the tag whose slug, name, synonym (any language) or
// hashtag matches term (#1943).
func tagForSearchTerm(term string) (string, bool) {
	n := normSearchTerm(strings.TrimPrefix(strings.TrimSpace(term), "#"))
	if n == "" {
		return "", false
	}
	for _, t := range loadTagVocab() {
		cands := []string{t.Slug, t.Name}
		cands = append(cands, t.Hashtags...)
		for _, list := range t.Synonyms {
			cands = append(cands, list...)
		}
		for _, c := range cands {
			if normSearchTerm(c) == n {
				return t.Slug, true
			}
		}
	}
	return "", false
}

// siteSynonymsLine is the one visible mention of the site keywords on the
// home and city pages (#1943), e.g. "Also known as balfolk, bal folk and
// folk ball."; "" without keywords.
func siteSynonymsLine(strs I18nStrings, lang string) string {
	kw := siteKeywords(lang)
	if len(kw) == 0 {
		return ""
	}
	return strs.TF("site_synonyms_line", joinList(strs, kw))
}

// citiesPageTitle is the /cities title (#1943): "Balfolk & Bal Folk by
// city" from the first two site keywords, else the plain cities_title.
func citiesPageTitle(strs I18nStrings, lang string) string {
	kw := siteKeywords(lang)
	if len(kw) == 0 {
		return strs.T("cities_title")
	}
	if len(kw) > 2 {
		kw = kw[:2]
	}
	return strs.TF("cities_page_title", upperFirst(strings.Join(kw, " & ")))
}

// siteKeywordPair names the site's topic in two words for titles (#1953):
// the first and the last keyword spelling ("Balfolk & Folkball", "bal folk &
// bal trad") — the ends of the list are the most distinct, the middle ones
// are usually spelling variants of the first. "" without keywords.
func siteKeywordPair(lang string) string {
	kw := siteKeywords(lang)
	switch len(kw) {
	case 0:
		return ""
	case 1:
		return kw[0]
	}
	return kw[0] + " & " + kw[len(kw)-1]
}

// festivalsHeading is the /festivals title and <h1> (#1953): the keyword
// pair plus the year ("Festivals de bal folk & bal trad 2026"); without
// keywords the previous title (festivals_page_title) and the plain
// festivals_title heading.
func festivalsHeading(strs I18nStrings, lang string, year int) (title, h1 string) {
	pair := siteKeywordPair(lang)
	if pair == "" {
		return strs.TF("festivals_page_title", year), strs.T("festivals_title")
	}
	t := upperFirst(strs.TF("festivals_kw_title", pair, year))
	return t, t
}

func upperFirst(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	if n == 0 {
		return s
	}
	return string(unicode.ToUpper(r)) + s[n:]
}

// searchTermTag reports the tag a home-page town search term names (#1943),
// unless a known location sits in a town of that name: a real town always
// wins over a tag spelling.
func searchTermTag(ctx context.Context, client *DansalClient, term string) (string, bool) {
	if strings.TrimSpace(term) == "" {
		return "", false
	}
	if _, err := client.GetTags(ctx); err != nil { // refreshes tagVocab
		return "", false
	}
	slug, ok := tagForSearchTerm(term)
	if !ok {
		return "", false
	}
	locs, err := client.GetLocations(ctx)
	if err != nil {
		return "", false
	}
	n := normSearchTerm(term)
	for _, l := range locs {
		if l.Town != "" && normSearchTerm(l.Town) == n {
			return "", false
		}
	}
	return slug, true
}
