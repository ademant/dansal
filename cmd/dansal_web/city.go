package main

// City hub pages (#965): /cities (directory) and /city/{slug} (hub page with
// map + event list, "show past events" on demand).

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/ademant/dansal/internal/logging"
	"html/template"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/ademant/dansal/internal/strutil"
)

// ── Slug helpers ──────────────────────────────────────────────────────────────

// townSlug is shared with the API (strutil.TownSlug) so /city/{slug} routes
// match the slugs the API serves in its /api/v1/locations/cities list (#1035).
func townSlug(town string) string {
	return strutil.TownSlug(town)
}

// ── Template data ─────────────────────────────────────────────────────────────

// cityTile is one card on /cities (#1588).
type cityTile struct {
	Town       string
	Slug       string
	EventCount int
	HasNext    bool      // false when the city has no future event
	NextDays   int       // whole calendar days from today to the next event (0 = today)
	next       time.Time // start of the next event, for ordering only
}

type CitiesData struct {
	Tiles        []cityTile
	MapJSON      template.JS // compact JSON for map markers, colored by event count client-side (#981)
	ItemListJSON template.JS // schema.org ItemList of the cities with future events (#1588)
}

// cityTiles builds the /cities cards in default order (#1588): cities with a
// future event first, soonest next event first, then the rest by name. The
// browser re-sorts alphabetically when the toggle is set.
func cityTiles(cities []City, now time.Time) []cityTile {
	tiles := make([]cityTile, 0, len(cities))
	for _, c := range cities {
		t := cityTile{Town: c.Town, Slug: c.Slug, EventCount: c.EventCount}
		if at, ok := parseTime(c.NextEventStart); ok {
			t.HasNext = true
			t.next = at
			t.NextDays = calendarDaysBetween(now, at)
		}
		tiles = append(tiles, t)
	}
	sort.SliceStable(tiles, func(i, j int) bool {
		a, b := tiles[i], tiles[j]
		if a.HasNext != b.HasNext {
			return a.HasNext
		}
		if a.HasNext && !a.next.Equal(b.next) {
			return a.next.Before(b.next)
		}
		return a.Town < b.Town
	})
	return tiles
}

// calendarDaysBetween returns the whole calendar days from the day of now to
// the day of at, in the server's time zone.
func calendarDaysBetween(now, at time.Time) int {
	loc := now.Location()
	y, m, d := now.Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, loc)
	ay, am, ad := at.In(loc).Date()
	day := time.Date(ay, am, ad, 0, 0, 0, 0, loc)
	return int(math.Round(day.Sub(today).Hours() / 24))
}

// listItem is one entry of a schema.org ItemList.
type listItem struct {
	Name string
	URL  string
}

// itemListJSON renders a schema.org ItemList in the order given. It returns
// the empty string when there are no items, so the template emits nothing.
func itemListJSON(items []listItem) template.JS {
	if len(items) == 0 {
		return ""
	}
	elements := make([]map[string]any, 0, len(items))
	for i, it := range items {
		elements = append(elements, map[string]any{
			"@type":    "ListItem",
			"position": i + 1,
			"name":     it.Name,
			"url":      it.URL,
		})
	}
	b, _ := json.Marshal(map[string]any{
		"@context":        "https://schema.org",
		"@type":           "ItemList",
		"itemListElement": elements,
	})
	return template.JS(b)
}

// cityMapPin is the trimmed shape sent to the browser for the /cities map —
// short key names, only what's needed to place a marker and link/label it.
type cityMapPin struct {
	Town  string  `json:"town"`
	Slug  string  `json:"slug"`
	Lat   float64 `json:"lat"`
	Lng   float64 `json:"lng"`
	Count int     `json:"count"`
}

func citiesMapJSON(cities []City) template.JS {
	var pins []cityMapPin
	for _, c := range cities {
		if c.Latitude == nil || c.Longitude == nil {
			continue
		}
		pins = append(pins, cityMapPin{
			Town: c.Town, Slug: c.Slug, Lat: *c.Latitude, Lng: *c.Longitude, Count: c.EventCount,
		})
	}
	if pins == nil {
		return template.JS("[]")
	}
	b, _ := json.Marshal(pins)
	return template.JS(b)
}

type CityData struct {
	City            City
	Events          []Event
	GeoJSON         template.JS // compact JSON for map markers
	IncludePast     bool
	PastEvents      []Event     // #1506: most recent past events, shown directly when there's nothing upcoming
	PastEventsTotal int         // #1506: total past events ever held in this town (X-Total-Count)
	NearbyHint      *NearbyHint // #1506: "no upcoming events here, but N within X km" fallback
	Banner          string      // #1588: the single organisation's banner, else the site banner
	Intro           CityIntro   // #1891: today / this weekend / generated intro
	Aliases         []string    // #2231: the town's names in other languages (city_aliases, display = 1)
	PlaceJSON       template.JS // #2231: schema.org Place with alternateName; empty without aliases
	EventListJSON   template.JS // #2293: schema.org ItemList of the upcoming events; empty without
	DanceLinks      []DanceLink // #2344: the styles danced here, with their pages (v2 aside)
	Quick           v2Quick     // #2344: quick filters today / weekend / 30 days (v2)
}

// cityPlaceJSON is a schema.org Place for the town with its other-language
// names as alternateName (#2231); "" when there are none.
func cityPlaceJSON(town, url string, aliases []string) template.JS {
	if len(aliases) == 0 {
		return ""
	}
	b, _ := json.Marshal(map[string]any{
		"@context":      "https://schema.org",
		"@type":         "Place",
		"name":          town,
		"alternateName": aliases,
		"url":           url,
	})
	return template.JS(b)
}

type cityGeoEvent struct {
	ID    int     `json:"id"`
	Title string  `json:"title"`
	Venue string  `json:"venue"`
	Lat   float64 `json:"lat"`
	Lng   float64 `json:"lng"`
}

func cityEventsGeoJSON(events []Event) template.JS {
	seen := map[string]bool{}
	var points []cityGeoEvent
	for _, e := range events {
		if e.Location == nil || e.Location.Latitude == nil || e.Location.Longitude == nil {
			continue
		}
		key := fmt.Sprintf("%.6f,%.6f", *e.Location.Latitude, *e.Location.Longitude)
		if seen[key] {
			continue
		}
		seen[key] = true
		points = append(points, cityGeoEvent{
			ID:    e.ID,
			Title: e.Title,
			Venue: e.Location.Location,
			Lat:   *e.Location.Latitude,
			Lng:   *e.Location.Longitude,
		})
	}
	if points == nil {
		return template.JS("[]")
	}
	b, _ := json.Marshal(points)
	return template.JS(b)
}

// cityBanner returns the banner for a city page (#1588): the organisation's
// banner when exactly one organisation is in the city and it has one,
// otherwise the site banner.
func cityBanner(ctx context.Context, client *DansalClient, city City) string {
	const siteBanner = "/banner.avif"
	if city.OrgCount != 1 || city.SingleOrgID == nil {
		return siteBanner
	}
	orgs, err := client.GetOrganizations(ctx)
	if err != nil {
		return siteBanner
	}
	for _, o := range orgs {
		if o.ID == *city.SingleOrgID && o.ImageURL != "" {
			return o.ImageURL
		}
	}
	return siteBanner
}

// ── Handlers ──────────────────────────────────────────────────────────────────

func citiesHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// All cities with a geo-tagged location, including those without a future
		// event: the alphabetical view lists them greyed out (#1588).
		cities, err := client.GetCities(r.Context(), true)
		if err != nil {
			http.Error(w, "could not load cities", http.StatusBadGateway)
			return
		}
		tiles := cityTiles(cities, client.InstanceNow(r.Context()))

		var upcoming []City
		for _, c := range cities {
			if c.EventCount > 0 {
				upcoming = append(upcoming, c)
			}
		}
		var items []listItem
		for _, t := range tiles {
			if t.HasNext {
				items = append(items, listItem{Name: t.Town, URL: "https://" + cfg.Domain + "/city/" + t.Slug})
			}
		}

		lang := i18n.detectLang(r)
		title := citiesPageTitle(i18n.Strings(lang), lang) // #1943
		td := tmplData(r, cfg, i18n, title, CitiesData{
			Tiles:        tiles,
			MapJSON:      citiesMapJSON(upcoming),
			ItemListJSON: itemListJSON(items),
		})
		td.MetaDescription = metaDesc(title, metaDescMaxLen)
		renderTemplate(w, tmpls.cities, td)
	}
}

// cityBySlug resolves a /city/{slug} slug to its town, via the full city
// list including towns with no upcoming event (#1506) — otherwise a town
// whose only events are in the past 404s even though it has a venue and
// history. The city page and its calendar feed (#2388) both use it, so
// they can't disagree on which slugs exist.
func cityBySlug(ctx context.Context, client *DansalClient, slug string) (City, bool, error) {
	cities, err := client.GetCities(ctx, true)
	if err != nil {
		return City{}, false, err
	}
	for _, c := range cities {
		if c.Town != "" && townSlug(c.Town) == slug {
			return c, true, nil
		}
	}
	return City{}, false, nil
}

func cityHubHandler(cfg *Config, tmpls *Templates, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		city, ok, err := cityBySlug(r.Context(), client, r.PathValue("slug"))
		if err != nil {
			http.Error(w, "could not load cities", http.StatusBadGateway)
			return
		}
		if !ok {
			http.NotFound(w, r)
			return
		}

		includePast := r.URL.Query().Get("include_past") == "true"

		filter := EventFilter{IsPublished: true, Town: city.Town, IncludePast: includePast}
		events, err := client.GetEventsFiltered(r.Context(), filter.Values())
		if err != nil {
			logHTTPError(w, r, err, "could not load city events", http.StatusBadGateway)
			return
		}
		if events == nil {
			events = []Event{}
		}

		// #1506: no upcoming events — load the town's recent past events
		// directly (like location.html) and offer a nearby-radius fallback
		// (#1436's helper) instead of a dead end.
		var pastEvents []Event
		var pastTotal int
		var hint *NearbyHint
		if len(events) == 0 && !includePast {
			var pErr error
			pastEvents, pastTotal, pErr = client.GetPastEventsByTownWithTotal(r.Context(), city.Town, locationPastEventsLimit)
			if pErr != nil {
				logging.Errorf("city %q: could not load past events: %v", city.Town, pErr)
			}
			if city.Latitude != nil && city.Longitude != nil {
				hint = nearbyHint(r.Context(), client, *city.Latitude, *city.Longitude, city.Town)
			}
		}

		banner := cityBanner(r.Context(), client, city)

		// #1891: the organisations of the city, by name, for the description
		// and the intro. GetOrganizations is cached.
		var orgs []cityOrgRef
		if len(city.OrgIDs) > 0 {
			if all, oErr := client.GetOrganizations(r.Context()); oErr == nil {
				orgs = cityOrgs(city.OrgIDs, all)
			} else {
				// Organisations are optional; the page renders without them (#1913).
				logging.Errorf("city %q: could not load organisations: %v", city.Town, oErr)
			}
		}
		now := client.InstanceNow(r.Context())
		upcoming := notEndedEvents(events, now)
		intro := buildCityIntro(upcoming, orgs, now)

		lang := i18n.detectLang(r)
		strs := i18n.Strings(lang)
		aliases := cityDisplayAliases(db, city.Town) // #2231
		// #2227: the dance styles danced here lead the title
		// ("Balfolk & Volkstanz in Nürnberg"); upcoming events win over past.
		styles := danceStyles(strs, upcoming, pastEvents)
		title := stylesTitle(strs, styles, city.Town)
		if title == "" {
			title = i18n.T(r, "city_title_prefix") + city.Town
		}
		td := tmplData(r, cfg, i18n, title, CityData{
			City:            city,
			Events:          events,
			GeoJSON:         cityEventsGeoJSON(events),
			IncludePast:     includePast,
			PastEvents:      pastEvents,
			PastEventsTotal: pastTotal,
			NearbyHint:      hint,
			Banner:          banner,
			Intro:           intro,
			Aliases:         aliases,
			EventListJSON:   eventItemListJSON(cfg.Domain, upcoming),
			DanceLinks:      danceLinks(r.Context(), client, strs, topDanceNames(upcoming, pastEvents)),
			Quick:           buildV2Quick(upcoming, now),
		})
		// #1891: the description names today's / this weekend's events or the
		// next dates; without upcoming events the last past date (#2227).
		td.MetaDescription = cityMetaDescription(strs, lang, siteCfg.DateFormat(), city, intro, orgs, pastEvents, styles)
		if len(aliases) > 0 { // #2231: when it still fits
			td.MetaDescription = appendIfFits(td.MetaDescription, " · "+strs.TF("city_aka", joinList(strs, aliases)))
			cd := td.Data.(CityData)
			cd.PlaceJSON = cityPlaceJSON(city.Town, td.CanonicalURL, aliases)
			td.Data = cd
		}
		if strings.HasPrefix(banner, "/") {
			td.OGImage = "https://" + cfg.Domain + banner
		} else {
			td.OGImage = banner
		}
		renderTemplate(w, tmpls.city, td)
	}
}

// cityPastEventsHandler serves GET /city/{slug}/past-events — returns
// server-rendered HTML rows for past events (called by JS on demand).
func cityPastEventsHandler(tmpls *Templates, i18n *I18n, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := r.PathValue("slug")

		cities, err := client.GetCities(r.Context(), true)
		if err != nil {
			http.Error(w, "could not load cities", http.StatusBadGateway)
			return
		}
		var town string
		for _, c := range cities {
			if townSlug(c.Town) == slug {
				town = c.Town
				break
			}
		}
		if town == "" {
			http.NotFound(w, r)
			return
		}

		filter := EventFilter{
			IsPublished: true,
			Town:        town,
			IncludePast: true,
			// Only past events: end_time before now (approximate via start_time_before).
			// Actual filtering happens client-side or via a future API param.
		}
		events, err := client.GetEventsFiltered(r.Context(), filter.Values())
		if err != nil {
			http.Error(w, "could not load city events", http.StatusBadGateway)
			return
		}

		// Render as JSON array for the JS to consume.
		type pastEvent struct {
			ID        int    `json:"id"`
			Title     string `json:"title"`
			StartTime string `json:"start_time"`
			EndTime   string `json:"end_time"`
			Venue     string `json:"venue"`
			Town      string `json:"town"`
			URL       string `json:"url"`
			Cancelled bool   `json:"is_cancelled"`
		}
		var past []pastEvent
		for _, e := range events {
			var venue, town string
			if e.Location != nil {
				venue = e.Location.Location
				town = e.Location.Town
			}
			past = append(past, pastEvent{
				ID:        e.ID,
				Title:     e.Title,
				StartTime: e.StartTime,
				EndTime:   e.EndTime,
				Venue:     venue,
				Town:      town,
				URL:       fmt.Sprintf("/events/%d", e.ID),
				Cancelled: e.IsCancelled,
			})
		}
		if past == nil {
			past = []pastEvent{}
		}
		writeJSONResponse(w, http.StatusOK, past)
	}
}
