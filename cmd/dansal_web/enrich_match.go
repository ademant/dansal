package main

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// enrichSimilarMax caps the "similar existing musician" options offered for
// an unknown folkdance.page band name (#2236).
const enrichSimilarMax = 5

// enrichEventGrace keeps events that ended within the last day in the
// candidate set: the fd.p feed still lists today's events.
const enrichEventGrace = 24 * time.Hour

// loadEnrichEvents loads every published event that hasn't ended more than a
// day ago, page by page (#2235). The fd.p feed holds no past events, and the
// API caps a page at apiListLimit — a larger limit silently falls back to 100.
func loadEnrichEvents(ctx context.Context, client *DansalClient, now time.Time) ([]Event, error) {
	var all []Event
	for offset := 0; ; offset += apiListLimit {
		params := url.Values{}
		params.Set("is_published", "true")
		params.Set("include_past", "true")
		params.Set("end_time_after", strconv.FormatInt(now.Add(-enrichEventGrace).Unix(), 10))
		params.Set("with_musicians", "true")
		params.Set("limit", strconv.Itoa(apiListLimit))
		params.Set("offset", strconv.Itoa(offset))
		page, total, err := client.GetEventsFilteredWithTotal(ctx, params)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if len(page) < apiListLimit || (total > 0 && len(all) >= total) {
			return all, nil
		}
		if offset > 100*apiListLimit {
			return all, fmt.Errorf("enrich: more than %d events, stopped paging", len(all))
		}
	}
}

// startsWithin reports whether ev starts within fdpMatchWindow of fdpStart.
func startsWithin(ev Event, fdpStart int64) bool {
	evStart := eventStartUnix(ev.StartTime)
	if evStart == 0 || fdpStart == 0 {
		return false
	}
	d := evStart - fdpStart
	if d < 0 {
		d = -d
	}
	return d <= fdpMatchWindow
}

// bestByTitle picks the candidate whose title is most like name (first wins
// a tie).
func bestByTitle(name string, cands []Event) Event {
	best, bestScore := cands[0], titleSimilarity(name, cands[0].Title)
	for _, c := range cands[1:] {
		if s := titleSimilarity(name, c.Title); s > bestScore {
			best, bestScore = c, s
		}
	}
	return best
}

// matchFDPEvent finds the dansal event an fd.p event refers to. Tier 1: one of
// its links equals the event URL **and** the start is within ±3 h — feeds
// reuse one URL for every date (#2235, same rule as dedup tier 2, #702).
// Tier 2: same town (city aliases applied) and start within ±3 h.
func matchFDPEvent(fdp FDPEvent, byURL map[string][]Event, events []Event, cityMap map[string]string) (Event, string, bool) {
	fdpStart := fdpStartUnix(fdp)
	if fdpStart == 0 {
		return Event{}, "", false
	}
	var urlCands []Event
	for _, link := range fdp.Links {
		for _, ev := range byURL[link] {
			if startsWithin(ev, fdpStart) && !slices.ContainsFunc(urlCands, func(e Event) bool { return e.ID == ev.ID }) {
				urlCands = append(urlCands, ev)
			}
		}
	}
	if len(urlCands) > 0 {
		return bestByTitle(fdp.Name, urlCands), "url", true
	}
	normCity := normalizeForMatch(translateCity(fdp.City, cityMap))
	var cands []Event
	for _, ev := range events {
		if ev.Location != nil && normalizeForMatch(ev.Location.Town) == normCity && startsWithin(ev, fdpStart) {
			cands = append(cands, ev)
		}
	}
	if len(cands) == 0 {
		return Event{}, "", false
	}
	return bestByTitle(fdp.Name, cands), "city+date", true
}

// musicianKeys are the normalized names a musician is known by: name, short
// name and name variants (#2202).
func musicianKeys(m Musician) []string {
	keys := []string{normalizeForMatch(m.Bandname)}
	if m.ShortName != "" {
		keys = append(keys, normalizeForMatch(m.ShortName))
	}
	for _, a := range m.Aliases {
		keys = append(keys, normalizeForMatch(a))
	}
	return keys
}

// similarMusicians returns up to enrichSimilarMax stored musicians whose name,
// short name or variant is like name (the suggest form's "did you mean" rule,
// personSimilarity), closest first (#2236).
func similarMusicians(name string, musicians []Musician) []Musician {
	typed := strings.Join(normalizePersonName(name), " ")
	type scored struct {
		m     Musician
		score int
	}
	var out []scored
	for _, m := range musicians {
		names := append([]string{m.Bandname, m.ShortName}, m.Aliases...)
		best, found := 0, false
		for _, n := range names {
			if n == "" {
				continue
			}
			if s, ok := personSimilarity(typed, strings.Join(normalizePersonName(n), " ")); ok && (!found || s < best) {
				best, found = s, true
			}
		}
		if found {
			out = append(out, scored{m, best})
		}
	}
	slices.SortStableFunc(out, func(a, b scored) int {
		if a.score != b.score {
			return a.score - b.score
		}
		return strings.Compare(a.m.Bandname, b.m.Bandname)
	})
	res := make([]Musician, 0, min(len(out), enrichSimilarMax))
	for _, s := range out[:min(len(out), enrichSimilarMax)] {
		res = append(res, s.m)
	}
	return res
}

// buildEnrichRows matches the fd.p feed against the dansal events and builds
// one proposal per matched event with something to add (#2235). Pure.
func buildEnrichRows(fdpEvents []FDPEvent, events []Event, musicians []Musician, cityMap map[string]string) []EnrichRow {
	byURL := make(map[string][]Event, len(events))
	for _, ev := range events {
		if ev.URL != "" {
			byURL[ev.URL] = append(byURL[ev.URL], ev)
		}
	}
	// #2202: name variants first, so a real name wins a clash.
	normMusician := make(map[string]int, len(musicians))
	for _, m := range musicians {
		for _, a := range m.Aliases {
			normMusician[normalizeForMatch(a)] = m.ID
		}
	}
	for _, m := range musicians {
		normMusician[normalizeForMatch(m.Bandname)] = m.ID
	}

	var rows []EnrichRow
	seen := make(map[int]bool)
	for _, fdp := range fdpEvents {
		if len(fdp.Bands) == 0 && fdp.Price == "" {
			continue
		}
		matched, matchType, ok := matchFDPEvent(fdp, byURL, events, cityMap)
		if !ok || seen[matched.ID] {
			continue
		}
		linked := make(map[int]bool, len(matched.Musicians))
		for _, m := range matched.Musicians {
			linked[m.ID] = true
		}
		var opts []MusicianOption
		toAdd := 0
		for _, band := range fdp.Bands {
			opt := MusicianOption{Name: band, SelectedID: normMusician[normalizeForMatch(band)]}
			switch {
			case opt.SelectedID > 0 && linked[opt.SelectedID]:
				opt.Linked = true
			case opt.SelectedID == 0:
				opt.Similar = similarMusicians(band, musicians)
				toAdd++
			default:
				toAdd++
			}
			opts = append(opts, opt)
		}
		proposed := parseFDPPrice(fdp.Price)
		hasPricing := matched.Pricing != nil
		if toAdd == 0 && (hasPricing || proposed == nil) {
			continue // everything already there
		}
		seen[matched.ID] = true
		startDate := ""
		if len(matched.StartTime) >= 10 {
			startDate = matched.StartTime[:10]
		}
		rows = append(rows, EnrichRow{
			FDPEvent:        fdp,
			Event:           matched,
			StartDate:       startDate,
			MatchType:       matchType,
			Musicians:       opts,
			HasPricing:      hasPricing,
			PricingStr:      fdp.Price,
			ProposedPricing: proposed,
			PricingGuess:    proposed != nil && proposed.Type == "multiple",
		})
	}
	return rows
}

// enrichAliasToAdd reports whether fdpName should become a name variant of m
// (#2236): the admin mapped it to m, and none of m's names match it yet.
func enrichAliasToAdd(m Musician, fdpName string) bool {
	n := normalizeForMatch(fdpName)
	return n != "" && !slices.Contains(musicianKeys(m), n)
}
