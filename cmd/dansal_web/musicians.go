package main

import (
	"encoding/json"
	"net/http"
	"time"
)

type MusiciansPageData struct {
	Musicians []Musician
}

type MusicianPageData struct {
	Musician       Musician
	Events         []Event
	UpcomingEvents []Event // follow-up to #1161: always upcoming-only, feeds the monthly calendar regardless of IncludePast
	Slug           string
	Members        []string
	Albums         []string
	HasPast        bool
	IncludePast    bool
}

func musiciansHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		musicians, err := client.GetMusicians(r.Context())
		if err != nil {
			http.Error(w, "could not load musicians", http.StatusBadGateway)
			return
		}
		title := i18n.T(r, "musicians_title")
		td := tmplData(r, cfg, i18n, title, MusiciansPageData{Musicians: musicians})
		td.MetaDescription = i18n.Strings(i18n.detectLang(r)).TF("meta_desc_musicians", len(musicians))
		renderTemplate(w, tmpls.musicians, td)
	}
}

func musicianHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		musician, err := client.GetMusician(r.Context(), id)
		if err != nil {
			http.NotFound(w, r)
			return
		}

		allEvents, err := client.GetAllPublicEventsByMusician(r.Context(), id)
		if err != nil {
			logHTTPError(w, r, err, "could not load musician events", http.StatusBadGateway)
			return
		}

		upcoming, past := splitUpcomingPast(allEvents, time.Now())

		includePast := r.URL.Query().Get("include_past") == "1"
		displayEvents := upcoming
		if includePast {
			displayEvents = allEvents
		}

		var members, albums []string
		json.Unmarshal([]byte(musician.MembersJSON), &members)
		json.Unmarshal([]byte(musician.AlbumsJSON), &albums)
		title := musician.Bandname
		td := tmplData(r, cfg, i18n, title, MusicianPageData{
			Musician:       musician,
			Events:         displayEvents,
			UpcomingEvents: upcoming,
			Slug:           orgSlug(musician.Bandname),
			Members:        members,
			Albums:         albums,
			HasPast:        len(past) > 0,
			IncludePast:    includePast,
		})
		// #1894: the description names the next dates; the biography follows
		// when it still fits. Without either, the site default applies.
		desc := musician.Biography
		if desc == "" {
			desc = musician.Description
		}
		seoStrs, seoLang, seoDateFormat := entitySEOLang(i18n, r)
		td.MetaDescription = padDescription(orName(entityDescription(seoStrs, "seo_entity_desc", musician.Bandname, upcoming, seoLang, seoDateFormat, desc), musician.Bandname), lastEventPhrase(seoStrs, seoLang, seoDateFormat, past), seoStrs.T("seo_tail_musician")) // #2227
		if musician.ImageURL != "" {
			td.OGImage = "https://" + cfg.Domain + musician.ImageURL
		}
		renderTemplate(w, tmpls.musician, td)
	}
}
