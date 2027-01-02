package main

import (
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

type OrgData struct {
	Org             Organization
	UpcomingEvents  []Event
	PastEvents      []Event
	AllEvents       []Event
	Musicians       []Musician
	Slug            string
	Handle          string
	FollowerCount   int
	RecurringSeries []SeriesCadenceEntry
	// Follows (#2024): fediverse accounts this org follows as event
	// sources, accepted follows only.
	Follows []APFollowLink
}

// SeriesCadenceEntry is one row in an org page's "recurring events" section
// (#1185): title/cadence/next-occurrence for one series, derived from the
// org's already-loaded upcoming events rather than a separate series API
// call. This is what makes "cadence set AND at least one published event"
// hold by construction — upcoming is already published-only (GetAllEventsByOrg
// requests is_published=true) and by definition in the future, so a series
// only appears here when both conditions are actually true right now.
type SeriesCadenceEntry struct {
	SeriesID     int
	Title        string
	Cadence      string
	NextEventID  int
	NextStart    string
	LocationName string
}

// recurringSeriesFromEvents derives the distinct list of series to show in
// an org page's recurring-events section from that org's upcoming events,
// which are chronologically ordered (GetEvents/GetAllEventsByOrg both sort
// "e.start_time ASC" server-side) — so the first event seen for a given
// series_id is its soonest upcoming occurrence.
func recurringSeriesFromEvents(events []Event) []SeriesCadenceEntry {
	seen := make(map[int]bool)
	var out []SeriesCadenceEntry
	for _, e := range events {
		if e.SeriesID == nil || e.SeriesCadence == "" || seen[*e.SeriesID] {
			continue
		}
		seen[*e.SeriesID] = true
		locName := ""
		if e.Location != nil {
			switch {
			case e.Location.ShortName != "":
				locName = e.Location.ShortName
			case e.Location.Location != "":
				locName = e.Location.Location
			default:
				locName = e.Location.Town
			}
		}
		out = append(out, SeriesCadenceEntry{
			SeriesID: *e.SeriesID, Title: e.Title, Cadence: e.SeriesCadence,
			NextEventID: e.ID, NextStart: e.StartTime, LocationName: locName,
		})
	}
	return out
}

type OrgListItem struct {
	Org  Organization
	Slug string
	// FutureEventCount is the org's published upcoming events (#1954); the
	// tile hides the chip at 0.
	FutureEventCount int
	LocationCount    int
	FirstTown        string
}

type OrgMapPin struct {
	Lat     float64 `json:"lat"`
	Lng     float64 `json:"lng"`
	OrgName string  `json:"org"`
	OrgSlug string  `json:"slug"`
	LocName string  `json:"loc"`
}

type OrgsListData struct {
	Items   []OrgListItem
	MapPins []OrgMapPin
}

func orgFrontendHandler(cfg *Config, tmpls *Templates, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := r.PathValue("name")

		// The relay actor is synthetic and has no backing org page; send
		// browsers to the homepage instead of a 404 (issue #1057).
		if cfg.RelayActorName != "" && slug == cfg.RelayActorName {
			http.Redirect(w, r, "https://"+cfg.Domain+"/", http.StatusFound)
			return
		}

		actor, err := getActorBySlug(db, slug)
		if errors.Is(err, sql.ErrNoRows) {
			o, found, oErr := client.OrgBySlug(r.Context(), slug)
			if oErr != nil {
				logHTTPError(w, r, oErr, "upstream error", http.StatusBadGateway)
				return
			}
			if found {
				actor, err = ensureActor(db, o.ID, slug)
				// #2416: a failed actor creation is a server error, not a
				// missing org.
				if err != nil {
					logHTTPError(w, r, err, "ensure actor", http.StatusInternalServerError)
					return
				}
			}
			if actor == nil {
				// #1462: no live org claims this slug — it may be a renamed
				// or deleted org's old URL rather than one that never existed.
				if target, gone := resolveOrgSlugRedirect(db, slug); gone {
					htmlError(w, r, http.StatusGone)
					return
				} else if target != "" {
					http.Redirect(w, r, "/org/"+target, http.StatusMovedPermanently)
					return
				}
				http.NotFound(w, r)
				return
			}
		} else if err != nil {
			logHTTPError(w, r, err, "database error", http.StatusInternalServerError)
			return
		}

		org, err := client.GetOrganizationDetail(r.Context(), actor.OrgID)
		if err != nil {
			// #1462: the actor row survives an org delete (nothing currently
			// cleans it up — a documented, accepted orphan, see db.go), so a
			// deleted org's old slug reaches here rather than the actor==nil
			// branch above.
			if target, gone := resolveOrgSlugRedirect(db, actor.OrgSlug); gone {
				htmlError(w, r, http.StatusGone)
				return
			} else if target != "" {
				http.Redirect(w, r, "/org/"+target, http.StatusMovedPermanently)
				return
			}
			http.NotFound(w, r)
			return
		}

		allEvents, err := client.GetAllEventsByOrg(r.Context(), actor.OrgID)
		if err != nil {
			logHTTPError(w, r, err, "could not load org events", http.StatusBadGateway)
			return
		}
		musicians, err := client.GetMusiciansByOrg(r.Context(), actor.OrgID)
		if err != nil {
			logHTTPError(w, r, err, "could not load org musicians", http.StatusBadGateway)
			return
		}
		followerCount, err := countFollowers(db, actor.OrgID)
		if err != nil {
			logHTTPError(w, r, err, "could not load follower count", http.StatusBadGateway)
			return
		}

		upcoming, past := splitUpcomingPast(allEvents, time.Now())
		// Past events: most recent first
		for i, j := 0, len(past)-1; i < j; i, j = i+1, j-1 {
			past[i], past[j] = past[j], past[i]
		}

		handle := "@" + slug + "@" + cfg.Domain
		// #1894: title and description name the place and the next dates.
		seoStrs, seoLang, seoDateFormat := entitySEOLang(i18n, r)
		orgTitle := orgSEOTitle(seoStrs, org.Name, allEvents)
		td := tmplData(r, cfg, i18n, orgTitle, OrgData{
			Org:             org,
			UpcomingEvents:  upcoming,
			PastEvents:      past,
			AllEvents:       allEvents,
			Musicians:       musicians,
			Slug:            slug,
			Handle:          handle,
			FollowerCount:   followerCount,
			RecurringSeries: recurringSeriesFromEvents(upcoming),
			Follows:         acceptedFollowLinks(db, actor.ID),
		})
		orgDesc := entityDescription(seoStrs, "seo_entity_desc", org.Name, upcoming, seoLang, seoDateFormat, org.Description)
		if orgDesc == "" {
			orgDesc = orgTitle
		}
		orgDesc = padDescription(orgDesc, lastEventPhrase(seoStrs, seoLang, seoDateFormat, past), seoStrs.T("seo_tail_org")) // #2227
		renderPage(w, cfg, tmpls.org, td, orgDesc, org.ImageURL)
	}
}

func orgNameByID(orgs []Organization, id int) string {
	for _, o := range orgs {
		if o.ID == id {
			return o.Name
		}
	}
	return ""
}

func orgsHandler(cfg *Config, tmpls *Templates, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var orgs []Organization
		var statMap map[int]OrgStatRecord
		var locs []Location
		err := fetchParallel(
			// #1954: the tile chip counts published upcoming events, not
			// every event the org ever had (drafts included).
			func() error {
				var err error
				orgs, err = client.GetOrganizationsWithEventCounts(r.Context())
				return err
			},
			func() error {
				var err error
				statMap, err = client.GetOrgStats(r.Context())
				if err != nil {
					logging.Errorf("orgs: could not load stats: %v", err)
				}
				return nil
			},
			func() error {
				var err error
				locs, err = client.GetLocations(r.Context())
				if err != nil {
					logging.Errorf("orgs: could not load locations: %v", err)
				}
				return nil
			},
		)
		if err != nil {
			logHTTPError(w, r, err, "could not load organizations", http.StatusBadGateway)
			return
		}

		orgSlugMap := make(map[int]string, len(orgs))
		for _, o := range orgs {
			orgSlugMap[o.ID] = effectiveSlug(o)
		}

		firstTown := map[int]string{}
		var mapPins []OrgMapPin
		for _, l := range locs {
			for _, id := range l.OrganizationIDs {
				if firstTown[id] == "" && l.Town != "" {
					firstTown[id] = l.Town
				}
				if l.Latitude != nil && l.Longitude != nil {
					locName := l.ShortName
					if locName == "" {
						locName = l.Location
					}
					mapPins = append(mapPins, OrgMapPin{
						Lat:     *l.Latitude,
						Lng:     *l.Longitude,
						OrgName: orgNameByID(orgs, id),
						OrgSlug: orgSlugMap[id],
						LocName: locName,
					})
				}
			}
		}

		items := make([]OrgListItem, len(orgs))
		for i, o := range orgs {
			st := statMap[o.ID]
			items[i] = OrgListItem{
				Org:              o,
				Slug:             effectiveSlug(o),
				FutureEventCount: o.FutureEventCount,
				LocationCount:    st.LocationCount, // stats stay the source for locations
				FirstTown:        firstTown[o.ID],
			}
		}
		title := i18n.T(r, "orgs_title")
		td := tmplData(r, cfg, i18n, title, OrgsListData{Items: items, MapPins: mapPins})
		td.MetaDescription = i18n.Strings(i18n.detectLang(r)).TF("meta_desc_orgs", len(orgs))
		renderTemplate(w, tmpls.orgs, td)
	}
}

func actorOrFrontendHandler(cfg *Config, tmpls *Templates, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
	frontendH := orgFrontendHandler(cfg, tmpls, db, client, i18n)
	// #1614: the actor document is public, so it is served without a signature.
	// Requiring one made every fediverse fetch in a fan-out burst cost a key
	// fetch from the sender's instance. Outbox, followers and inbox stay signed.
	apH := apActorHandler(cfg, db, client)
	return func(w http.ResponseWriter, r *http.Request) {
		// #2253: /org/folksaar → 301 to the canonical /org/Folksaar, for the
		// HTML page and the actor alike (the actor id stays canonical).
		slug := r.PathValue("name")
		if canon, ok := foldActorSlug(r.Context(), cfg, db, client, slug); ok && canon != slug {
			target := "/org/" + url.PathEscape(canon)
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			addVary(w.Header(), "Accept")
			http.Redirect(w, r, target, http.StatusMovedPermanently)
			return
		}
		if negotiateAP(w, r) {
			apH(w, r)
		} else {
			frontendH(w, r)
		}
	}
}

func apActorHandler(cfg *Config, db *sql.DB, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Actor documents are cacheable for a short TTL (5 min matches the
		// Mastodon recommendation) — but only on the AP JSON path, never the
		// HTML org page (issue #1058).
		w.Header().Set("Cache-Control", "public, max-age=300")
		slug := r.PathValue("name")
		if body, ok := getAPActorBody(slug); ok {
			writeAPActorBody(w, body)
			return
		}
		actor, err := getActorBySlug(db, slug)
		if errors.Is(err, sql.ErrNoRows) {
			if slug == "relay" {
				writeJSONError(w, r, http.StatusNotFound, "actor not found")
				return
			}
			org, found, err := client.OrgBySlug(r.Context(), slug)
			if err != nil {
				writeJSONError(w, r, http.StatusInternalServerError, "upstream error")
				return
			}
			if found {
				actor, err = ensureActor(db, org.ID, slug)
				if err != nil {
					writeJSONError(w, r, http.StatusInternalServerError, "actor init error")
					return
				}
			}
			if actor == nil {
				writeJSONError(w, r, http.StatusNotFound, "actor not found")
				return
			}
		} else if err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, err.Error())
			return
		}

		// Relay actor: synthetic profile with no backing org.
		if actor.OrgID == 0 {
			writeAPActor(w, slug, relayActorFromRecord(cfg, actor))
			return
		}

		org, err := client.GetOrganization(r.Context(), actor.OrgID)
		if err != nil {
			writeJSONError(w, r, http.StatusNotFound, "org not found")
			return
		}

		a := actorFromOrg(cfg, org, actor)
		writeAPActor(w, slug, a)
	}
}
