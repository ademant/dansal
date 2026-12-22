package main

import (
	"fmt"
	"strings"
)

// v2 home page and event lists (#2285): template helpers.

// v2Weekdays holds the full weekday names (Sunday first) for every UI
// language; locWeekdays only has short forms for some.
var v2Weekdays = map[string][7]string{
	"br": {"Sul", "Lun", "Meurzh", "Merc'her", "Yaou", "Gwener", "Sadorn"},
	"ca": {"diumenge", "dilluns", "dimarts", "dimecres", "dijous", "divendres", "dissabte"},
	"cs": {"neděle", "pondělí", "úterý", "středa", "čtvrtek", "pátek", "sobota"},
	"de": {"Sonntag", "Montag", "Dienstag", "Mittwoch", "Donnerstag", "Freitag", "Samstag"},
	"en": {"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"},
	"es": {"domingo", "lunes", "martes", "miércoles", "jueves", "viernes", "sábado"},
	"fr": {"dimanche", "lundi", "mardi", "mercredi", "jeudi", "vendredi", "samedi"},
	"it": {"domenica", "lunedì", "martedì", "mercoledì", "giovedì", "venerdì", "sabato"},
	"nl": {"zondag", "maandag", "dinsdag", "woensdag", "donderdag", "vrijdag", "zaterdag"},
	"pl": {"niedziela", "poniedziałek", "wtorek", "środa", "czwartek", "piątek", "sobota"},
	"pt": {"domingo", "segunda-feira", "terça-feira", "quarta-feira", "quinta-feira", "sexta-feira", "sábado"},
	"uk": {"неділя", "понеділок", "вівторок", "середа", "четвер", "пʼятниця", "субота"},
}

// v2DayParts is an event start split for the v2 date cell: "31.12.",
// "Donnerstag", "20:00" (in the event's own UTC offset, as the API sends it).
type v2DayParts struct {
	Date, Weekday, Time, ISO string
}

// v2Day splits an RFC3339 start time for display in lang. Day/month order
// and separator follow the language's usual numeric short date.
func v2Day(lang, start string) v2DayParts {
	t, ok := parseTime(start)
	if !ok {
		return v2DayParts{Date: start}
	}
	names, ok := v2Weekdays[lang]
	if !ok {
		names = v2Weekdays["en"]
	}
	var date string
	switch lang {
	case "de", "cs", "pl", "uk":
		date = fmt.Sprintf("%02d.%02d.", t.Day(), int(t.Month()))
	case "nl":
		date = fmt.Sprintf("%02d-%02d", t.Day(), int(t.Month()))
	default:
		date = fmt.Sprintf("%02d/%02d", t.Day(), int(t.Month()))
	}
	return v2DayParts{Date: date, Weekday: names[t.Weekday()], Time: t.Format("15:04"), ISO: t.Format("2006-01-02")}
}

// v2KindClass maps a home group key to the design's chip colour class
// (f festival, b ball, c concert, w workshop, s session); other groups of a
// custom vocabulary get the neutral chip.
func v2KindClass(key string) string {
	switch key {
	case "festival":
		return "f"
	case "ball":
		return "b"
	case "concert":
		return "c"
	case "workshop":
		return "w"
	case "session":
		return "s"
	}
	return "n"
}

// v2Kind is the event's first home group (vocabulary order): its kind chip.
func v2Kind(tags []string, groups []HomeGroup) *HomeGroup {
	for i := range groups {
		if tagsAnyOf(tags, groups[i].Members) {
			return &groups[i]
		}
	}
	return nil
}

// v2Kicker is the hero's kicker line: the site keyword plus the other tags
// of that keyword's home group, e.g. "Balfolk · Fest Noz". Empty for a
// vocabulary without synonyms (the kicker is then left out).
func v2Kicker(strs I18nStrings, lang string) string {
	kw := siteKeywords(lang)
	if len(kw) == 0 {
		return ""
	}
	parts := []string{kw[0]}
	var group, slug string
	vocab := loadTagVocab()
	for _, t := range vocab {
		if len(t.Synonyms) > 0 {
			group, slug = t.HomeGroup, t.Slug
			break
		}
	}
	if group != "" {
		for _, t := range vocab {
			if t.HomeGroup == group && t.Slug != slug {
				parts = append(parts, tagLabel(strs, t.Slug, t.Name))
			}
		}
	}
	return strings.Join(parts, " · ")
}

// v2Towns counts the distinct towns among events (the hero's stats).
func v2Towns(events []Event) int {
	seen := map[string]bool{}
	for _, e := range events {
		if e.Location != nil && e.Location.Town != "" {
			seen[strings.ToLower(e.Location.Town)] = true
		}
	}
	return len(seen)
}
