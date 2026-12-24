package main

import (
	"net/http"
	"time"
)

type InstructorsPageData struct {
	Instructors []Instructor
}

type InstructorPageData struct {
	Instructor     Instructor
	Events         []Event
	UpcomingEvents []Event // follow-up to #1161: always upcoming-only, feeds the monthly calendar regardless of IncludePast
	HasPast        bool
	IncludePast    bool
	DanceLinks     []DanceLink // #2347: the styles taught, with their pages (v2 aside)
}

func instructorsHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		instructors, err := client.GetInstructors(r.Context())
		if err != nil {
			http.Error(w, "could not load instructors", http.StatusBadGateway)
			return
		}
		title := i18n.T(r, "instructors_title")
		td := tmplData(r, cfg, i18n, title, InstructorsPageData{Instructors: instructors})
		td.MetaDescription = i18n.Strings(i18n.detectLang(r)).TF("meta_desc_instructors", len(instructors))
		renderTemplate(w, tmpls.instructors, td)
	}
}

func instructorHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		instructor, err := client.GetInstructor(r.Context(), id)
		if err != nil {
			http.NotFound(w, r)
			return
		}

		allEvents, err := client.GetAllPublicEventsByInstructor(r.Context(), id)
		if err != nil {
			logHTTPError(w, r, err, "could not load instructor events", http.StatusBadGateway)
			return
		}

		upcoming, past := splitUpcomingPast(allEvents, time.Now())

		includePast := r.URL.Query().Get("include_past") == "1"
		displayEvents := upcoming
		if includePast {
			displayEvents = allEvents
		}

		title := instructor.Name
		td := tmplData(r, cfg, i18n, title, InstructorPageData{
			Instructor:     instructor,
			Events:         displayEvents,
			UpcomingEvents: upcoming,
			HasPast:        len(past) > 0,
			IncludePast:    includePast,
			DanceLinks:     danceLinks(r.Context(), client, i18n.Strings(i18n.detectLang(r)), topDanceNames(upcoming, past)),
		})
		// #1894: the description names the next workshops' dates; the bio follows
		// when it still fits. Without either, the site default applies.
		seoStrs, seoLang, seoDateFormat := entitySEOLang(i18n, r)
		td.MetaDescription = padDescription(orName(entityDescription(seoStrs, "seo_entity_desc", instructor.Name, upcoming, seoLang, seoDateFormat, instructor.Bio), instructor.Name), seoStrs.T("seo_tail_instructor")) // #2227
		renderTemplate(w, tmpls.instructor, td)
	}
}
