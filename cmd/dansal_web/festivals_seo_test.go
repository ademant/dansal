package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// #1953: the /festivals title and <h1> carry the site keywords per language.
func TestFestivalsHeadingSynonyms(t *testing.T) {
	setTagVocab([]Tag{
		{Slug: "festival", SortOrder: 1},
		{Slug: "bal-folk", SortOrder: 2, Synonyms: map[string][]string{
			"de": {"Balfolk", "Bal Folk", "Folkball"},
			"fr": {"bal folk", "bal trad"},
			"nl": {"Balfolk", "Folkbal"},
			"en": {"balfolk", "bal folk", "folk ball"},
		}},
	})
	t.Cleanup(func() { tagVocab.Store(nil) })
	i18n := loadI18n("")
	for lang, want := range map[string]string{
		"de": "Balfolk & Folkball: Festivals 2027",
		"fr": "Festivals de bal folk & bal trad 2027",
		"nl": "Balfolk & Folkbal-festivals 2027",
		"en": "Balfolk & folk ball festivals 2027",
		"es": "Festivales de balfolk & folk ball 2027", // en synonyms as fallback
	} {
		title, h1 := festivalsHeading(i18n.Strings(lang), lang, 2027)
		if title != want || h1 != want {
			t.Errorf("%s: title=%q h1=%q, want %q", lang, title, h1, want)
		}
	}

	// A vocabulary without synonyms keeps the previous title and heading.
	setTagVocab([]Tag{{Slug: "festival"}})
	strs := i18n.Strings("en")
	title, h1 := festivalsHeading(strs, "en", 2027)
	if title != strs.TF("festivals_page_title", 2027) || h1 != strs.T("festivals_title") {
		t.Errorf("no keywords: title=%q h1=%q", title, h1)
	}
}

// #1953: ItemList JSON-LD of the year's festivals parses and lists each one.
func TestFestivalItemListJSON(t *testing.T) {
	if got := festivalItemListJSON("example.test", nil); got != "" {
		t.Errorf("empty list = %q, want empty", got)
	}
	events := []Event{
		{ID: 1, Title: `Bal "in" <the> park`, StartTime: "2027-05-01T18:00:00Z", EndTime: "2027-05-03T12:00:00Z",
			Location: &Location{Location: "Hof", Town: "Gent", CountryCode: "be"}},
		{ID: 2, Title: "Festival Two", StartTime: "2027-07-10T10:00:00Z", IsCancelled: true},
	}
	raw := festivalItemListJSON("example.test", events)
	var doc struct {
		Type     string `json:"@type"`
		N        int    `json:"numberOfItems"`
		Elements []struct {
			Position int `json:"position"`
			Item     struct {
				Type                                       string `json:"@type"`
				Name, StartDate, EndDate, URL, EventStatus string
				Location                                   *struct {
					Name    string
					Address struct{ AddressLocality, AddressCountry string }
				}
			} `json:"item"`
		} `json:"itemListElement"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("JSON-LD does not parse: %v\n%s", err, raw)
	}
	if doc.Type != "ItemList" || doc.N != 2 || len(doc.Elements) != 2 {
		t.Fatalf("got %+v", doc)
	}
	first := doc.Elements[0].Item
	if first.Type != "Event" || first.Name != `Bal "in" <the> park` || first.URL != "https://example.test/events/1" ||
		first.EndDate == "" || first.Location == nil || first.Location.Address.AddressCountry != "BE" || first.Location.Address.AddressLocality != "Gent" {
		t.Errorf("first item = %+v", first)
	}
	if doc.Elements[1].Position != 2 || !strings.HasSuffix(doc.Elements[1].Item.EventStatus, "EventCancelled") {
		t.Errorf("second item = %+v", doc.Elements[1])
	}
	if strings.Contains(string(raw), "<the>") {
		t.Errorf("raw < > not escaped for a <script> block: %s", raw)
	}
}
