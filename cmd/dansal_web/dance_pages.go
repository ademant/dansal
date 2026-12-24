package main

// Public dance-style pages (#2230): /dances lists the styles that have
// published events, /dances/{slug} shows one style's upcoming events (map +
// list), the towns where it is danced and, without upcoming events, the most
// recent past ones. The vocabulary is the API's dances table; event_count /
// upcoming_count come with GET /api/v1/dances.

import (
	"context"
	"html/template"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/ademant/dansal/internal/logging"
	"github.com/ademant/dansal/internal/strutil"
)

// dancePastLimit caps the past events shown when a style has none upcoming.
const dancePastLimit = 20

// danceDisplayName is a dance style's name for visitors: the i18n entry
// "dance_style_<slug>" for the shipped styles (balfolk, bretonic, …), the
// stored name as-is for every other one.
func danceDisplayName(strs I18nStrings, name string) string {
	key := "dance_style_" + strings.ReplaceAll(strutil.Slugify(name), "-", "_")
	if s := strs.T(key); s != key {
		return s
	}
	return name
}

// DanceLink is a dance style shown on an event page, linked to its page
// when it has one.
type DanceLink struct {
	Name string
	Slug string // "" = no public page
}

// danceLinks maps an event's dance names to display names and page slugs.
func danceLinks(ctx context.Context, client *DansalClient, strs I18nStrings, names []string) []DanceLink {
	if len(names) == 0 {
		return nil
	}
	slugs := map[string]string{}
	if dances, err := client.GetDances(ctx); err == nil {
		for _, d := range dances {
			if d.EventCount > 0 {
				slugs[d.Name] = d.Slug
			}
		}
	}
	out := make([]DanceLink, 0, len(names))
	for _, n := range names {
		if n = strings.TrimSpace(n); n != "" {
			out = append(out, DanceLink{Name: danceDisplayName(strs, n), Slug: slugs[n]})
		}
	}
	return out
}

// DanceStyleItem is one style on /dances.
type DanceStyleItem struct {
	Name        string
	Slug        string
	Upcoming    int
	Description string // first line, for the v2 cards (#2348)
}

// DancesIndexData is the template data for GET /dances.
type DancesIndexData struct {
	Styles       []DanceStyleItem
	ItemListJSON template.JS
}

// publicDanceStyles are the styles with a page: at least one published
// event ever. Most upcoming events first, then by display name.
func publicDanceStyles(strs I18nStrings, dances []Dance) []DanceStyleItem {
	var out []DanceStyleItem
	for _, d := range dances {
		if d.EventCount > 0 && d.Slug != "" {
			desc, _, _ := strings.Cut(strings.TrimSpace(d.Description), "\n")
			out = append(out, DanceStyleItem{Name: danceDisplayName(strs, d.Name), Slug: d.Slug, Upcoming: d.UpcomingCount, Description: desc})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Upcoming != out[j].Upcoming {
			return out[i].Upcoming > out[j].Upcoming
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out
}

// UpcomingTotal is the number of upcoming dates over all styles (v2 lead).
func (d DancesIndexData) UpcomingTotal() int {
	n := 0
	for _, s := range d.Styles {
		n += s.Upcoming
	}
	return n
}

func dancesIndexHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		dances, err := client.GetDances(r.Context())
		if err != nil {
			logHTTPError(w, r, err, "could not load dances", http.StatusBadGateway)
			return
		}
		strs := i18n.Strings(i18n.detectLang(r))
		styles := publicDanceStyles(strs, dances)
		if len(styles) == 0 {
			http.NotFound(w, r)
			return
		}
		var items []listItem
		for _, s := range styles {
			if s.Upcoming > 0 {
				items = append(items, listItem{Name: s.Name, URL: "https://" + cfg.Domain + "/dances/" + s.Slug})
			}
		}
		names := make([]string, 0, len(styles))
		for _, s := range styles {
			names = append(names, s.Name)
		}
		td := tmplData(r, cfg, i18n, strs.T("dances_title"), DancesIndexData{Styles: styles, ItemListJSON: itemListJSON(items)})
		td.MetaDescription = padDescription(metaDesc(strs.TF("dances_meta_desc", joinList(strs, names)), metaDescMaxLen), strs.T("seo_tail_dances"))
		renderTemplate(w, tmpls.dances, td)
	}
}

// DanceTown is a town where a style is danced, with its upcoming count.
type DanceTown struct {
	Town  string
	Slug  string
	Count int
}

// DanceStylePageData is the template data for GET /dances/{slug}.
type DanceStylePageData struct {
	Name        string
	Description string
	Events      []Event // upcoming
	PastEvents  []Event // only when there are no upcoming events
	Towns       []DanceTown
	TagMap      map[string]Tag
}

// danceTowns counts the towns of events, most events first, then by name.
func danceTowns(events []Event) []DanceTown {
	n := map[string]int{}
	for _, e := range events {
		if e.Location != nil && e.Location.Town != "" && !e.IsCancelled {
			n[e.Location.Town]++
		}
	}
	out := make([]DanceTown, 0, len(n))
	for t, c := range n {
		out = append(out, DanceTown{Town: t, Slug: townSlug(t), Count: c})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Town < out[j].Town
	})
	return out
}

func danceStyleHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := r.PathValue("slug")
		dances, err := client.GetDances(r.Context())
		if err != nil {
			logHTTPError(w, r, err, "could not load dances", http.StatusBadGateway)
			return
		}
		var dance Dance
		for _, d := range dances {
			if d.Slug == slug {
				dance = d
				break
			}
		}
		// A style no published event ever had has no page.
		if dance.ID == 0 || dance.EventCount == 0 {
			http.NotFound(w, r)
			return
		}
		events, err := client.GetEventsFiltered(r.Context(), (EventFilter{IsPublished: true, DanceID: dance.ID}).Values())
		if err != nil {
			logHTTPError(w, r, err, "could not load dance events", http.StatusBadGateway)
			return
		}
		var past []Event
		if len(events) == 0 {
			past, err = client.GetEventsFiltered(r.Context(), (EventFilter{IsPublished: true, IncludePast: true, DanceID: dance.ID,
				Order: "desc", Limit: dancePastLimit, StartTimeBefore: time.Now().Unix()}).Values())
			if err != nil {
				logging.Errorf("dance %q: could not load past events: %v", slug, err)
			}
		}
		tagMap, _ := client.GetTagMap(r.Context())

		seoStrs, seoLang, seoDateFormat := entitySEOLang(i18n, r)
		name := danceDisplayName(seoStrs, dance.Name)
		td := tmplData(r, cfg, i18n, seoStrs.TF("dance_page_title", name), DanceStylePageData{
			Name:        name,
			Description: dance.Description,
			Events:      events,
			PastEvents:  past,
			Towns:       danceTowns(events),
			TagMap:      tagMap,
		})
		// No upcoming events and no text: "<style>: where and when to dance …"
		// leads, so the name is not repeated by the tail.
		desc := entityDescription(seoStrs, "seo_entity_desc", name, events, seoLang, seoDateFormat, dance.Description)
		if desc == "" {
			desc = seoStrs.TF("seo_tail_dance", name)
		}
		td.MetaDescription = padDescription(desc, lastEventPhrase(seoStrs, seoLang, seoDateFormat, past), seoStrs.T("seo_tail_dances"))
		renderTemplate(w, tmpls.dance, td)
	}
}
