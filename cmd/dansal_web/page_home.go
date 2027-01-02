package main

import (
	"database/sql"
	"html/template"
	"net/http"
	"strings"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

type IndexData struct {
	Events          []Event
	TotalEvents     int // true server-side count; may exceed len(Events) when the API's pagination cap truncated the result
	OrgMap          map[int]Organization
	TagMap          map[string]Tag
	FederatedEvents []FederatedEvent
	Dances          []Dance
	HolidayDates    template.JS // JSON array of "YYYY-MM-DD" strings
	// ExternalOverlayJSON (#1220) is the cached external map overlay (see
	// external_overlay.go) as a JSON array of geoEvent-shaped pins with
	// Ext=true — "[]" when the feature isn't configured, never empty/unset,
	// so index.html's JSON.parse of it always succeeds.
	ExternalOverlayJSON template.JS
	// HomeIntro (#1298) is the webmin-editable introduction shown in the
	// header's info dialog, already resolved to the current page language,
	// with "%s" filled in with the site name and rendered from Markdown
	// (#1991, HomeIntroHTML) — index-page-only (unlike TemplateData's
	// site-wide fields), since it has no relevance to any other page.
	HomeIntro template.HTML
	// Collections (#2043): show_on_home collections with upcoming events,
	// in their sort order.
	Collections []Collection
	// Abroad (#2392): calendars abroad per country, not imported; nil = no
	// section.
	Abroad []AbroadCountry
}

// geoEvent is the compact event projection used for map markers, both in the
// initial page's #events-geo script tag and the /api/events-more incremental fetch.
// Excludes fields the map doesn't need (geohash, osm_id, notes_md, aliases, contact_*, etc).
type geoEvent struct {
	ID        int     `json:"id"`
	Title     string  `json:"t"`
	Start     string  `json:"s"`
	End       string  `json:"e,omitempty"`
	Location  string  `json:"loc,omitempty"`
	ShortName string  `json:"sn,omitempty"`
	Town      string  `json:"town,omitempty"`
	Country   string  `json:"c,omitempty"`
	Lat       float64 `json:"lat"`
	Lng       float64 `json:"lng"`
	URL       string  `json:"url,omitempty"`
	// Tags is the event's raw tag slug list (#1173) — index.html's JS
	// derives per-home-group flags from this against HOME_GROUPS[i].members
	// itself, rather than dansal_web precomputing a fixed Ball/Workshop/
	// Festival/Session/Concert set of booleans for a vocabulary that's no
	// longer fixed. WorkshopDifficulty stays a dedicated field: it's not a
	// tag, it's a separate per-event attribute the "workshop" home-group's
	// badge happens to also show a sub-badge for.
	Tags               []string `json:"tags,omitempty"`
	WorkshopDifficulty string   `json:"wd,omitempty"`
	Cancelled          bool     `json:"x,omitempty"`
	Availability       string   `json:"av,omitempty"`
	BookingEnabled     bool     `json:"book,omitempty"`
	Fee                string   `json:"fee,omitempty"` // "free"|"donation"|"paid"|""
	Food               string   `json:"food,omitempty"`
	Drink              string   `json:"drink,omitempty"`
	Wheelchair         bool     `json:"wc,omitempty"`
	HearingLoop        bool     `json:"hl,omitempty"`
	// Hybrid (#2044): "mixed" for an event that is also online. Online-only
	// events have no pin at all.
	Hybrid string `json:"on,omitempty"`
	// Ext/Src (#1220): set only for the external map overlay (see
	// external_overlay.go) — a live pin sourced from a third-party site
	// (e.g. folkbalbende.be), never a dansal event. index.html's JS uses
	// Ext to give the pin a distinct icon, credit Src in the popup, and
	// link out via URL instead of /events/{id}. Both are omitted (false/
	// empty) for every normal dansal event.
	Ext bool   `json:"ext,omitempty"`
	Src string `json:"src,omitempty"`
}

// eventsToGeo projects events to geoEvent, skipping any without coordinates.
func eventsToGeo(events []Event) []geoEvent {
	var geo []geoEvent
	for _, e := range events {
		if e.Location == nil || e.Location.Latitude == nil || e.Location.Longitude == nil || (*e.Location.Latitude == 0 && *e.Location.Longitude == 0) {
			continue
		}
		if onlineOnly(e) {
			continue // #2044: no place to pin
		}
		lat := *e.Location.Latitude
		lng := *e.Location.Longitude
		fee := ""
		if e.Pricing != nil {
			switch e.Pricing.Type {
			case "free":
				fee = "free"
			case "donation":
				fee = "donation"
			case "single", "multiple":
				fee = "paid"
			}
		}
		end := ""
		if t, err := time.Parse(time.RFC3339, e.EndTime); err == nil {
			end = t.Format("2006-01-02")
		}
		// Merge location + event attributes for accessibility flags (event overrides location).
		merged := map[string]bool{}
		if e.Location != nil {
			for k, v := range e.Location.Attributes {
				merged[k] = v
			}
		}
		for k, v := range e.Attributes {
			merged[k] = v
		}
		var locName, locShortName, locTown, locCountry string
		if l := e.Location; l != nil {
			locName, locShortName, locTown, locCountry = l.Location, l.ShortName, l.Town, l.Country
		}
		var hybrid string
		if e.AttendanceMode == "mixed" {
			hybrid = "mixed"
		}
		geo = append(geo, geoEvent{
			Hybrid: hybrid,
			ID:     e.ID, Title: e.Title, Start: e.StartTime, End: end,
			Location: locName, ShortName: locShortName, Town: locTown, Country: locCountry,
			Lat: lat, Lng: lng, URL: e.URL,
			Tags: e.Tags, WorkshopDifficulty: e.WorkshopDifficulty,
			Cancelled: e.IsCancelled, Availability: e.Availability,
			BookingEnabled: e.BookingEnabled,
			Fee:            fee, Food: e.Food, Drink: e.Drink,
			Wheelchair: merged["wheelchair"], HearingLoop: merged["hearing_loop"],
		})
	}
	return geo
}

// fetchAndRenderEventRows fetches events via fetchEvents (run concurrently with
// the org/tag lookups needed to render them) and renders each one as an
// "event-row" <tr> through tmpl, so any handler producing incremental event
// batches (cmd/dansal_web/events_more.go, search.go) renders identically to the
// page's initial server-rendered rows.
func fetchAndRenderEventRows(r *http.Request, tmpl *template.Template, i18n *I18n, client *DansalClient, fetchEvents func() ([]Event, error)) ([]Event, string, error) {
	var events []Event
	var orgs []Organization
	var tagMap map[string]Tag
	err := fetchParallel(
		func() error { var err error; events, err = fetchEvents(); return err },
		func() error { var err error; orgs, err = client.GetOrganizations(r.Context()); return err },
		func() error { var err error; tagMap, err = client.GetTagMap(r.Context()); return err },
	)
	if err != nil {
		return nil, "", err
	}

	orgMap := orgMapByID(orgs)
	strs := i18n.Strings(i18n.detectLang(r))

	var rowsHTML strings.Builder
	for _, e := range events {
		tmpl.ExecuteTemplate(&rowsHTML, "event-row", map[string]any{
			"Event": e, "OrgMap": orgMap, "TagMap": tagMap, "Strings": strs, "LangCode": i18n.detectLang(r), // LangCode: v2 rows (#2285)
		})
	}
	return events, rowsHTML.String(), nil
}

func indexHandler(cfg *Config, tmpls *Templates, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		if variantForRequest(r) == variantPage { // #2314
			pageIndex(w, r, cfg, tmpls, client, i18n)
			return
		}
		// #1943: the OpenSearch box sends /?town={searchTerms}; a term that
		// is a tag spelling ("Folkbal", "bal trad") rather than a town leads
		// to that tag's events.
		if slug, ok := searchTermTag(r.Context(), client, r.URL.Query().Get("town")); ok {
			http.Redirect(w, r, "/tags/"+slug, http.StatusFound)
			return
		}
		var events []Event
		var orgs []Organization
		var dances []Dance
		var tagMap map[string]Tag
		var collections []Collection
		err := fetchParallel(
			func() error { var err error; events, err = client.GetHomeEvents(r.Context()); return err }, // #2147
			func() error { collections = homeCollections(r.Context(), client); return nil },
			func() error {
				var err error
				orgs, err = client.GetOrganizations(r.Context())
				if err != nil {
					logging.Errorf("index: could not load organizations: %v", err)
				}
				return nil
			},
			func() error {
				var err error
				dances, err = client.GetDances(r.Context())
				if err != nil {
					logging.Errorf("index: could not load dances: %v", err)
				}
				return nil
			},
			func() error {
				var err error
				tagMap, err = client.GetTagMap(r.Context())
				if err != nil {
					logging.Errorf("index: could not load tag map: %v", err)
				}
				return nil
			},
		)
		if err != nil {
			logHTTPError(w, r, err, "could not load events", http.StatusBadGateway)
			return
		}
		orgMap := orgMapByID(orgs)
		var fedEvents []FederatedEvent
		if cfg.ShowFederatedEvents {
			fedEvents, err = listFederatedEvents(db)
			if err != nil {
				logHTTPError(w, r, err, "could not load federated events", http.StatusBadGateway)
				return
			}
		}
		// #1890: the home page title leads with "Balfolk"; the <h1> keeps
		// events_title.
		title := i18n.T(r, "home_title")
		// Count unique towns from loaded events for the meta description (#1720).
		towns := make(map[string]bool)
		for _, ev := range events {
			if ev.Location != nil && ev.Location.Town != "" {
				towns[ev.Location.Town] = true
			}
		}
		td := tmplData(r, cfg, i18n, title, IndexData{})
		td.MetaDescription = i18n.Strings(i18n.detectLang(r)).TF("meta_desc_index", client.EventsTotal(), len(towns))
		holidayDates := template.JS("[]")
		if hc := siteCfg.HolidayCountry(); hc != "" {
			now := time.Now()
			h := publicHolidays(hc, now.Year())
			if now.Month() >= 10 {
				for k, v := range publicHolidays(hc, now.Year()+1) {
					h[k] = v
				}
			}
			if len(h) > 0 {
				dates := make([]string, 0, len(h))
				for d := range h {
					dates = append(dates, `"`+d+`"`)
				}
				holidayDates = template.JS("[" + strings.Join(dates, ",") + "]")
			}
		}
		homeIntro := HomeIntroHTML(siteCfg.HomeIntro(i18n.detectLang(r)), effectiveSiteName(cfg))
		td.Data = IndexData{Events: events, TotalEvents: client.EventsTotal(), OrgMap: orgMap, TagMap: tagMap, FederatedEvents: fedEvents, Dances: dances, HolidayDates: holidayDates, ExternalOverlayJSON: template.JS(currentExternalOverlayJSON()), HomeIntro: homeIntro, Collections: collections, Abroad: abroadCountries(cfg, i18n.detectLang(r), time.Now())}
		renderTemplate(w, tmpls.page(r, "index"), td)
	}
}
