package main

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// OrgFallbackPlace (#1936) is the city-level schema.org Place emitted for an
// event without a location, derived from its organization's home town. It
// is never a venue (no @id) and carries no coordinates.
type OrgFallbackPlace struct {
	Town    string
	Region  string // "" when the org's locations disagree
	Country string // ISO code, defaults to DE
}

// orgPlaceMinLen: shorter known place names are too likely to occur inside
// ordinary words to be used by the title guard.
const orgPlaceMinLen = 4

// orgFallbackPlace returns the fallback Place for ev, or nil when ev has a
// location, its org has no home town, or the title names another known
// place (title guard). places returns every known location; it is only
// called when a fallback is otherwise possible, and an error means no
// fallback, since the guard could not run.
func orgFallbackPlace(ev Event, org *Organization, places func() ([]Location, error)) *OrgFallbackPlace {
	if ev.Location != nil || org == nil || org.HomeTown == "" {
		return nil
	}
	locs, err := places()
	if err != nil || titleNamesOtherPlace(ev.Title, org.HomeTown, org.HomeRegion, locs) {
		return nil
	}
	country := strings.ToUpper(org.HomeCountryCode)
	if country == "" {
		country = "DE"
	}
	return &OrgFallbackPlace{
		Town:    org.HomeTown,
		Region:  canonicalRegion(org.HomeRegion, country),
		Country: country,
	}
}

// titleNamesOtherPlace reports whether title contains, as a whole word or
// phrase, the town or region of a known location other than the home town.
// Names that are part of the home town or region ("Frankfurt" for
// "Frankfurt am Main") don't count. Known blind spot: a place with no
// location row (e.g. "Neuenhagen") is not caught.
func titleNamesOtherPlace(title, homeTown, homeRegion string, locs []Location) bool {
	t := strings.ToLower(title)
	home := strings.ToLower(homeTown)
	region := strings.ToLower(homeRegion)
	seen := map[string]bool{}
	for _, l := range locs {
		for _, name := range []string{l.Town, l.Region} {
			n := strings.ToLower(strings.TrimSpace(name))
			if utf8.RuneCountInString(n) < orgPlaceMinLen || seen[n] {
				continue
			}
			seen[n] = true
			if strings.Contains(home, n) || (region != "" && strings.Contains(region, n)) {
				continue
			}
			if containsWord(t, n) {
				return true
			}
		}
	}
	return false
}

// containsWord reports whether s contains w not directly preceded or
// followed by a letter or digit ("Essen" matches "Ball in Essen", not
// "Tanzessen"). A hyphen counts as a boundary, so "Potsdam-Babelsberg"
// matches "Potsdam".
func containsWord(s, w string) bool {
	for i := 0; ; {
		j := strings.Index(s[i:], w)
		if j < 0 {
			return false
		}
		start, end := i+j, i+j+len(w)
		before, _ := utf8.DecodeLastRuneInString(s[:start])
		after, _ := utf8.DecodeRuneInString(s[end:])
		if !isWordRune(before) && !isWordRune(after) {
			return true
		}
		i = start + 1
	}
}

func isWordRune(r rune) bool {
	return r != utf8.RuneError && (unicode.IsLetter(r) || unicode.IsDigit(r))
}
