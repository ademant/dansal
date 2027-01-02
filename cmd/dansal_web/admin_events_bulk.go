package main

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/ademant/dansal/internal/logging"
)

func adminEventBulkPublishHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		token := getSessionToken(r)
		var publishedIDs []int
		var blocked []PublishBlockedEvent
		for _, s := range r.Form["event_ids"] {
			if id, err := strconv.Atoi(s); err == nil {
				err := client.PublishEvent(r.Context(), id, token)
				if err == nil {
					publishedIDs = append(publishedIDs, id)
				} else if code := publishBlockCode(err); code != "" {
					blocked = append(blocked, publishBlocked(r.Context(), client, token, id, code))
				}
			}
		}
		go notifyIndexNow(cfg.publicBaseURL(), siteCfg.IndexNowKey(), publishedIDs)
		publishFlashRedirect(w, r, "/admin/events/maintenance", unusualPublished(r.Context(), client, token, publishedIDs), blocked...)
	}
}

func adminEventBulkCancelHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		token := getSessionToken(r)
		var cancelledIDs []int
		for _, s := range r.Form["event_ids"] {
			if id, err := strconv.Atoi(s); err == nil {
				if client.CancelEvent(r.Context(), id, token) == nil {
					cancelledIDs = append(cancelledIDs, id)
				}
			}
		}
		go notifyIndexNow(cfg.publicBaseURL(), siteCfg.IndexNowKey(), cancelledIDs)
		http.Redirect(w, r, safeReferer(r, "/admin/events"), http.StatusSeeOther)
	}
}

// adminEventBulkRecheckSourceHandler re-fetches each selected event's
// import source URL and merges any changes (#1112). Best-effort: failures
// (dead link, no source, ambiguous match) are logged and skipped rather
// than aborting the whole batch.
func adminEventBulkRecheckSourceHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		token := getSessionToken(r)
		for _, s := range r.Form["event_ids"] {
			id, err := strconv.Atoi(s)
			if err != nil {
				continue
			}
			if _, err := client.RecheckEventSource(r.Context(), id, token); err != nil {
				logging.Errorf("recheck source for event %d: %v", id, err)
			}
		}
		http.Redirect(w, r, safeReferer(r, "/admin/events"), http.StatusSeeOther)
	}
}

func adminEventBulkDeleteHandler(cfg *Config, db *sql.DB, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireAdmin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		token := getSessionToken(r)
		for _, s := range r.Form["event_ids"] {
			if id, err := strconv.Atoi(s); err == nil {
				event, fetchErr := client.GetEvent(r.Context(), id)
				if err := client.DeleteEvent(r.Context(), id, token); err != nil {
					logging.Errorf("bulk delete event %d: %v", id, err)
				}
				invalidateAPEventCache(id) // #1471
				if fetchErr == nil && event.OrganizationID != nil {
					go deliverDeleteToFollowers(cfg, db, id, *event.OrganizationID)
				}
			}
		}
		http.Redirect(w, r, safeReferer(r, "/admin/events"), http.StatusSeeOther)
	}
}

func adminEventAssignSeriesHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		seriesID, _ := strconv.Atoi(r.FormValue("series_id"))
		token := getSessionToken(r)
		if seriesID > 0 {
			if err := client.AssignEventsToSeries(r.Context(), seriesID, []int{id}, token); err != nil {
				logging.Errorf("assign event %d to series %d: %v", id, seriesID, err)
			}
		}
		http.Redirect(w, r, fmt.Sprintf("/admin/events/%d/edit", id), http.StatusSeeOther)
	}
}

func adminEventRemoveFromSeriesHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		token := getSessionToken(r)
		if err := client.RemoveEventFromSeries(r.Context(), id, token); err != nil {
			logging.Errorf("remove event %d from series: %v", id, err)
		}
		http.Redirect(w, r, fmt.Sprintf("/admin/events/%d/edit", id), http.StatusSeeOther)
	}
}

func adminEventBulkAssignLocationHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		locationID, err := strconv.Atoi(r.FormValue("bulk_location_id"))
		if err != nil || locationID == 0 {
			http.Redirect(w, r, "/admin/events", http.StatusSeeOther)
			return
		}
		var ids []int
		for _, s := range r.Form["event_ids"] {
			if id, err := strconv.Atoi(s); err == nil {
				ids = append(ids, id)
			}
		}
		if len(ids) > 0 {
			if err := client.BulkSetEventLocation(r.Context(), ids, locationID, getSessionToken(r)); err != nil {
				logging.Errorf("bulk assign location %d to %d events: %v", locationID, len(ids), err)
			}
		}
		http.Redirect(w, r, safeReferer(r, "/admin/events"), http.StatusSeeOther)
	}
}

func adminEventBulkSetTimeHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		startTime := r.FormValue("bulk_start_time")
		endTime := r.FormValue("bulk_end_time")
		if startTime == "" && endTime == "" {
			http.Redirect(w, r, safeReferer(r, "/admin/events"), http.StatusSeeOther)
			return
		}
		var ids []int
		for _, s := range r.Form["event_ids"] {
			if id, err := strconv.Atoi(s); err == nil {
				ids = append(ids, id)
			}
		}
		if len(ids) > 0 {
			if err := client.BulkSetEventTime(r.Context(), ids, startTime, endTime, getSessionToken(r)); err != nil {
				logging.Errorf("bulk set time on %d events: %v", len(ids), err)
			}
		}
		http.Redirect(w, r, safeReferer(r, "/admin/events"), http.StatusSeeOther)
	}
}

func adminEventBulkAssignSeriesHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		var ids []int
		for _, s := range r.Form["event_ids"] {
			if id, err := strconv.Atoi(s); err == nil {
				ids = append(ids, id)
			}
		}
		if len(ids) == 0 {
			http.Redirect(w, r, "/admin/events", http.StatusSeeOther)
			return
		}

		token := getSessionToken(r)
		seriesIDStr := r.FormValue("bulk_series_id")
		seriesID, _ := strconv.Atoi(seriesIDStr)

		if seriesID > 0 {
			// Path A: assign to existing series
			if err := client.AssignEventsToSeries(r.Context(), seriesID, ids, token); err != nil {
				logging.Errorf("bulk assign %d events to series %d: %v", len(ids), seriesID, err)
			}
			http.Redirect(w, r, safeReferer(r, "/admin/events"), http.StatusSeeOther)
			return
		}

		// Path B: new series — validate common org
		orgIDSet := map[int]bool{}
		for _, id := range ids {
			orgStr := r.FormValue(fmt.Sprintf("event_org_%d", id))
			if orgID, err := strconv.Atoi(orgStr); err == nil && orgID > 0 {
				orgIDSet[orgID] = true
			}
		}
		if len(orgIDSet) > 1 {
			// conflicting orgs — show error
			series, _ := client.GetSeriesList(r.Context(), token)
			orgs, _ := client.GetOrganizations(r.Context())
			locs, _ := client.GetLocations(r.Context())
			title := i18n.T(r, "series_new")
			renderTemplate(w, tmpls.adminSeriesNew, tmplData(r, cfg, i18n, title, AdminSeriesNewData{
				Locations: locs,
				Orgs:      orgs,
				IsAdmin:   user.Role == "admin",
				ErrorKey:  "evt_bulk_series_org_error",
				Series:    series,
			}))
			return
		}

		// Build redirect to series/new with prefill
		commonOrgID := 0
		for id := range orgIDSet {
			commonOrgID = id
		}
		firstID := ids[0]
		idStrs := make([]string, len(ids))
		for i, id := range ids {
			idStrs[i] = strconv.Itoa(id)
		}
		q := url.Values{}
		q.Set("ids", strings.Join(idStrs, ","))
		q.Set("prefill_event_id", strconv.Itoa(firstID))
		if commonOrgID > 0 {
			q.Set("org_id", strconv.Itoa(commonOrgID))
		}
		http.Redirect(w, r, "/admin/series/new?"+q.Encode(), http.StatusSeeOther)
	}
}

func adminEventBulkSetAttributesHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		var ids []int
		for _, s := range r.Form["event_ids"] {
			if id, err := strconv.Atoi(s); err == nil {
				ids = append(ids, id)
			}
		}
		if len(ids) == 0 {
			http.Redirect(w, r, "/admin/events", http.StatusSeeOther)
			return
		}
		token := getSessionToken(r)
		// Location and series assignment are handled separately before the
		// generic attributes payload because they use dedicated API endpoints.
		if v := r.FormValue("location_id"); v != "" {
			if locID, err := strconv.Atoi(v); err == nil && locID > 0 {
				if err := client.BulkSetEventLocation(r.Context(), ids, locID, token); err != nil {
					logging.Errorf("bulk assign location %d to %d events: %v", locID, len(ids), err)
				}
			}
		}
		if v := r.FormValue("series_id"); v != "" {
			if seriesID, err := strconv.Atoi(v); err == nil && seriesID > 0 {
				if err := client.AssignEventsToSeries(r.Context(), seriesID, ids, token); err != nil {
					logging.Errorf("bulk assign %d events to series %d: %v", len(ids), seriesID, err)
				}
			}
		}
		payload := map[string]any{"ids": ids}
		// #1612: "no live music" (unchanged, yes or no) and how to resolve a clash
		// with musicians: skip the event (default) or overwrite.
		switch r.FormValue("no_live_music") {
		case "1":
			payload["no_live_music"] = true
		case "0":
			payload["no_live_music"] = false
		}
		if r.FormValue("conflict_mode") == "overwrite" {
			payload["conflict"] = "overwrite"
		} else {
			payload["conflict"] = "skip"
		}
		if v := r.FormValue("org_id"); v != "" {
			id, _ := strconv.Atoi(v)
			payload["org_id"] = id
		}
		if tags := r.Form["add_tags"]; len(tags) > 0 {
			payload["add_tags"] = tags
		}
		if tags := r.Form["remove_tags"]; len(tags) > 0 {
			payload["remove_tags"] = tags
		}
		if danceStrs := r.Form["add_dances"]; len(danceStrs) > 0 {
			var danceIDs []int
			for _, s := range danceStrs {
				if id, err := strconv.Atoi(s); err == nil {
					danceIDs = append(danceIDs, id)
				}
			}
			if len(danceIDs) > 0 {
				payload["add_dances"] = danceIDs
			}
		}
		if danceStrs := r.Form["remove_dances"]; len(danceStrs) > 0 {
			var danceIDs []int
			for _, s := range danceStrs {
				if id, err := strconv.Atoi(s); err == nil {
					danceIDs = append(danceIDs, id)
				}
			}
			if len(danceIDs) > 0 {
				payload["remove_dances"] = danceIDs
			}
		}
		if v := r.FormValue("musician_id"); v != "" {
			if id, err := strconv.Atoi(v); err == nil && id > 0 {
				payload["add_musicians"] = []int{id}
			}
		}
		if v := r.FormValue("instructor_id"); v != "" {
			if id, err := strconv.Atoi(v); err == nil && id > 0 {
				payload["add_instructors"] = []int{id}
			}
		}
		if v := r.FormValue("food"); v != "" && v != "__skip__" {
			s := v
			if s == radioUnset {
				s = ""
			}
			payload["food"] = s
		}
		if v := r.FormValue("drink"); v != "" && v != "__skip__" {
			s := v
			if s == radioUnset {
				s = ""
			}
			payload["drink"] = s
		}
		// #2103: every venue attribute, yes / no / clear; no radio picked
		// leaves it alone. Sent as the API's merging `attributes` map.
		attrs := map[string]*bool{}
		for _, attr := range locAttrKeys {
			switch r.FormValue("attr_" + attr) {
			case "1":
				attrs[attr] = new(true)
			case "0":
				attrs[attr] = new(false)
			case radioUnset:
				attrs[attr] = nil
			}
		}
		if len(attrs) > 0 {
			payload["attributes"] = attrs
		}
		if v := r.FormValue("pricing_type"); v != "" && v != "__skip__" {
			payload["pricing_type"] = v
		}
		if err := client.BulkSetEventAttributes(r.Context(), payload, token); err != nil {
			logging.Errorf("bulk set attributes on %d events: %v", len(ids), err)
		}
		http.Redirect(w, r, safeReferer(r, "/admin/events"), http.StatusSeeOther)
	}
}

// parseEventIDs reads the dance/musician/instructor multi-select fields into
// int slices.
func parseEventIDs(r *http.Request) (danceIDs, musicianIDs, instructorIDs []int) {
	for _, v := range r.Form["dance_ids"] {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			danceIDs = append(danceIDs, n)
		}
	}
	for _, v := range r.Form["musician_ids"] {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			musicianIDs = append(musicianIDs, n)
		}
	}
	for _, v := range r.Form["instructor_ids"] {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			instructorIDs = append(instructorIDs, n)
		}
	}
	return danceIDs, musicianIDs, instructorIDs
}
