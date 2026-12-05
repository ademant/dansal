package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// shippedVocab mirrors the bal-folk entry of cmd/dansal/tags.yaml.
var shippedVocab = []Tag{
	{Slug: "festival", Name: "Festival", SortOrder: 0},
	{Slug: "bal-folk", Name: "Ball", SortOrder: 1,
		Synonyms: map[string][]string{
			"de": {"Balfolk", "Bal Folk", "Folkball"},
			"nl": {"Balfolk", "Folkbal"},
			"fr": {"bal folk", "bal trad"},
			"en": {"balfolk", "bal folk", "folk ball"},
		},
		Hashtags: []string{"Balfolk", "Folkbal", "BalTrad"}},
	{Slug: "fest-noz", Name: "Fest Noz", SortOrder: 2},
	{Slug: "dance-workshop", Name: "Dance Workshop", SortOrder: 6},
}

// withVocab installs tags as the vocabulary for one test.
func withVocab(t *testing.T, tags []Tag) {
	t.Helper()
	old := tagVocab.Load()
	setTagVocab(tags)
	t.Cleanup(func() { tagVocab.Store(old) })
}

func TestSlugHashtag(t *testing.T) {
	for slug, want := range map[string]string{
		"bal-folk": "BalFolk", "fest-noz": "FestNoz", "music-course": "MusicCourse",
		"open-air": "OpenAir", "festival": "Festival", "dance-workshop": "DanceWorkshop",
	} {
		if got := slugHashtag(slug); got != want {
			t.Errorf("slugHashtag(%q) = %q, want %q", slug, got, want)
		}
	}
}

// TestEventHashtags (#1942): no hyphen in any name, synonyms after the
// derived ones, case-insensitive dedup (Balfolk = BalFolk), capped.
func TestEventHashtags(t *testing.T) {
	withVocab(t, shippedVocab)
	var names []string
	for _, h := range eventHashtags([]string{"bal-folk", "fest-noz"}) {
		names = append(names, h.Name)
		if strings.Contains(h.Name, "-") {
			t.Errorf("hashtag %q contains a hyphen", h.Name)
		}
	}
	if got := strings.Join(names, " "); got != "BalFolk FestNoz Folkbal BalTrad" {
		t.Errorf("hashtags = %q", got)
	}

	many := []string{"a-1", "b-2", "c-3", "d-4", "e-5", "f-6", "g-7", "h-8", "i-9", "bal-folk"}
	if n := len(eventHashtags(many)); n != maxEventHashtags {
		t.Errorf("got %d hashtags, want the cap %d", n, maxEventHashtags)
	}

	// Without a loaded vocabulary: slug-derived only.
	tagVocab.Store(nil)
	if hs := eventHashtags([]string{"bal-folk"}); len(hs) != 1 || hs[0].Name != "BalFolk" {
		t.Errorf("without vocabulary: %+v", hs)
	}
}

// TestAPNoteHashtags (#1942): Hashtag objects and the inline content links
// carry the same valid names; hrefs keep pointing at /tags/{slug}.
func TestAPNoteHashtags(t *testing.T) {
	withVocab(t, shippedVocab)
	cfg := &Config{Domain: "example.test"}
	e := Event{ID: 5, Title: "Ball", Tags: []string{"bal-folk"}}

	note := buildNoteFromEvent(cfg, "org", e)
	if len(note.Tag) != 3 || note.Tag[0].Name != "#BalFolk" || note.Tag[1].Name != "#Folkbal" {
		t.Fatalf("note tags = %+v", note.Tag)
	}
	for _, h := range note.Tag {
		if h.Href != "https://example.test/tags/bal-folk" {
			t.Errorf("href = %q", h.Href)
		}
	}
	if !strings.Contains(note.Content, `#<span>BalTrad</span>`) || strings.Contains(note.Content, "#<span>bal-folk") {
		t.Errorf("content hashtags wrong: %s", note.Content)
	}
	if ev := buildAPEvent(cfg, "org", e); len(ev.Tag) != 3 || ev.Tag[0].Name != "#BalFolk" {
		t.Errorf("event tags = %+v", ev.Tag)
	}
}

func TestTagSynonymsAndSiteKeywords(t *testing.T) {
	withVocab(t, shippedVocab)
	if got := strings.Join(tagSynonyms("bal-folk", "nl"), ","); got != "Balfolk,Folkbal" {
		t.Errorf("nl synonyms = %q", got)
	}
	if got := strings.Join(tagSynonyms("bal-folk", "pl"), ","); got != "balfolk,bal folk,folk ball" {
		t.Errorf("pl falls back to en, got %q", got)
	}
	if tagSynonyms("fest-noz", "de") != nil {
		t.Error("fest-noz has no synonyms")
	}
	// festival comes first but has no synonyms: bal-folk supplies them.
	if got := strings.Join(siteKeywords("fr"), ","); got != "bal folk,bal trad" {
		t.Errorf("fr site keywords = %q", got)
	}

	strs := loadI18n("").Strings("en")
	if got := siteSynonymsLine(strs, "en"); !strings.HasPrefix(got, "Also known as balfolk, bal folk") || !strings.Contains(got, "folk ball") {
		t.Errorf("synonyms line = %q", got)
	}
	if got := citiesPageTitle(loadI18n("").Strings("de"), "de"); got != "Balfolk & Bal Folk nach Stadt" {
		t.Errorf("de cities title = %q", got)
	}
	if got := citiesPageTitle(strs, "en"); got != "Balfolk & bal folk by city" {
		t.Errorf("en cities title = %q", got)
	}

	// A custom vocabulary without synonyms: every use drops out.
	withVocab(t, []Tag{{Slug: "tango", Name: "Tango"}})
	if siteKeywords("de") != nil || siteSynonymsLine(strs, "en") != "" || citiesPageTitle(strs, "en") != strs.T("cities_title") {
		t.Error("a vocabulary without synonyms must not produce keyword text")
	}
}

func TestTagForSearchTerm(t *testing.T) {
	withVocab(t, shippedVocab)
	for term, want := range map[string]string{
		"Folkbal": "bal-folk", "bal trad": "bal-folk", "BAL-FOLK": "bal-folk", "#BalTrad": "bal-folk",
		"Fest Noz": "fest-noz", "folkball": "bal-folk",
	} {
		if got, ok := tagForSearchTerm(term); !ok || got != want {
			t.Errorf("tagForSearchTerm(%q) = %q,%v want %q", term, got, ok, want)
		}
	}
	for _, term := range []string{"", "Berlin", "bal"} {
		if got, ok := tagForSearchTerm(term); ok {
			t.Errorf("tagForSearchTerm(%q) = %q, want no match", term, got)
		}
	}
}

// TestSearchTermTagPrefersRealTown: a synonym search leads to the tag page,
// unless a location sits in a town of that name.
func TestSearchTermTagPrefersRealTown(t *testing.T) {
	old := tagVocab.Load()
	t.Cleanup(func() { tagVocab.Store(old) })
	tags := []any{
		map[string]any{"slug": "bal-folk", "name": "Ball", "category": "format", "sort_order": 1,
			"synonyms": map[string]any{"nl": []any{"Folkbal"}}, "hashtags": []any{"BalTrad"}},
		map[string]any{"slug": "festival", "name": "Festival", "category": "format", "sort_order": 0},
	}
	locs := []any{map[string]any{"id": 1, "location": "Hall", "town": "Festival"}}
	api := sitemapFakeAPI(t, map[string]any{"/api/v1/tags": tags, "/api/v1/locations": locs})
	defer api.Close()
	client := &DansalClient{BaseURL: api.URL, HTTP: api.Client()}

	if slug, ok := searchTermTag(context.Background(), client, "folkbal"); !ok || slug != "bal-folk" {
		t.Errorf("folkbal → %q,%v", slug, ok)
	}
	if slug, ok := searchTermTag(context.Background(), client, "Festival"); ok {
		t.Errorf("a real town named Festival must win, got tag %q", slug)
	}
	if _, ok := searchTermTag(context.Background(), client, ""); ok {
		t.Error("empty term matched")
	}

	// The home page redirects a synonym search; a real town renders normally.
	h := indexHandler(&Config{Domain: "example.test"}, loadTemplates(), nil, client, loadI18n(""))
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodGet, "/?town=Folkbal", nil))
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/tags/bal-folk" {
		t.Errorf("synonym search: status %d location %q", rec.Code, rec.Header().Get("Location"))
	}
}

// TestSiteKeywordsJSONLD (#1943): the WebSite node names the keyword
// spellings as alternateName, the event's keywords include its tag's
// synonyms, and the visible line is not on event pages.
func TestSiteKeywordsJSONLD(t *testing.T) {
	withVocab(t, shippedVocab)
	ev := Event{ID: 3, Title: "Ball", StartTime: "2099-07-01T20:00:00+02:00", Tags: []string{"bal-folk"}}
	body := renderEventPageForTest(t, ev, EventData{TagMap: map[string]Tag{"bal-folk": shippedVocab[1]}})
	if !strings.Contains(body, `"alternateName":["balfolk","bal folk","folk ball"]`) {
		t.Error("WebSite JSON-LD lacks alternateName")
	}
	if !strings.Contains(body, `"folk ball"`) || strings.Count(body, `"keywords"`) != 1 {
		t.Error("event keywords lack the tag synonyms")
	}
	if strings.Contains(body, `class="site-synonyms"`) {
		t.Error("the synonyms line belongs on home and city pages only")
	}
}
