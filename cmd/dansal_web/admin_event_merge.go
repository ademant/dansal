package main

import (
	"database/sql"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"

	"github.com/ademant/dansal/internal/logging"
)

// adminEventMergeHandler merges two or more selected events into one.
// Among user-edited events the newest (by changed_at) is the base; otherwise
// the newest by created_at. Tags, musicians and dances are unioned; other empty
// fields are filled from non-base events. Non-base events are deleted.
func adminEventMergeHandler(cfg *Config, db *sql.DB, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireAdmin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		ids := parseFormIDs(r.Form, "event_ids")
		mergeBack := safeReferer(r, "/admin/events")
		if len(ids) < 2 {
			http.Redirect(w, r, mergeBack, http.StatusSeeOther)
			return
		}
		// Remove duplicate IDs
		idMap := make(map[int]bool)
		uniqueIDs := make([]int, 0, len(ids))
		for _, id := range ids {
			if !idMap[id] {
				idMap[id] = true
				uniqueIDs = append(uniqueIDs, id)
			}
		}
		if len(uniqueIDs) < 2 {
			http.Redirect(w, r, mergeBack, http.StatusSeeOther)
			return
		}
		ids = uniqueIDs
		ctx := r.Context()
		token := getSessionToken(r)

		// Determine base from API (newest user-edited, or newest by created_at).
		type evMeta struct {
			id        int
			changedAt int64
			changedBy string
			createdAt string
		}
		// Each event once, a few at a time (#2425); the dance styles alongside.
		fetched := make([]*Event, len(ids))
		var allDances []Dance
		var dancesErr error
		fetchParallel(
			func() error {
				return fetchEach(len(ids), func(i int) error {
					ev, err := client.GetEventAuthed(ctx, ids[i], token)
					if err != nil {
						logging.Errorf("Event merge: failed to get event %d: %v", ids[i], err)
						return nil
					}
					fetched[i] = &ev
					return nil
				})
			},
			func() error { allDances, dancesErr = client.GetDances(ctx); return nil },
		)
		byID := make(map[int]Event, len(ids))
		var evMetas []evMeta
		for i, id := range ids {
			ev := fetched[i]
			if ev == nil {
				continue
			}
			byID[id] = *ev
			evMetas = append(evMetas, evMeta{
				id:        ev.ID,
				changedAt: parseChangedAt(ev.ChangedAt),
				changedBy: ev.ChangedBy,
				createdAt: ev.CreatedAt,
			})
		}
		if len(evMetas) < 2 {
			http.Redirect(w, r, mergeBack, http.StatusSeeOther)
			return
		}

		hasEdited := false
		for _, em := range evMetas {
			if em.changedBy != "" {
				hasEdited = true
				break
			}
		}
		baseMeta := evMetas[0]
		for _, em := range evMetas[1:] {
			if hasEdited {
				baseEdited := baseMeta.changedBy != ""
				emEdited := em.changedBy != ""
				if !baseEdited && emEdited {
					baseMeta = em
					continue
				}
				if baseEdited && !emEdited {
					continue
				}
				if em.changedAt > baseMeta.changedAt {
					baseMeta = em
				}
			} else {
				if em.createdAt > baseMeta.createdAt {
					baseMeta = em
				}
			}
		}
		baseID := baseMeta.id
		// #1427: the duplicate comparison page lets the admin choose which
		// event survives instead of the automatic pick above.
		var keepID int
		if _, err := fmt.Sscan(r.FormValue("keep_id"), &keepID); err == nil && idMap[keepID] {
			baseID = keepID
		}

		base, ok := byID[baseID]
		if !ok {
			http.Redirect(w, r, mergeBack, http.StatusSeeOther)
			return
		}

		tagSet := make(map[string]bool)
		for _, t := range base.Tags {
			tagSet[t] = true
		}
		musicianSet := make(map[int]bool)
		for _, m := range base.Musicians {
			musicianSet[m.ID] = true
		}
		danceNameSet := make(map[string]bool)
		for _, n := range base.DanceNames {
			danceNameSet[n] = true
		}
		// #1427: series are assigned by hand in dansal, the duplicate usually
		// comes from outside — the merged event keeps whichever series one of
		// the merged events had.
		var keepSeriesID *int

		for _, id := range ids {
			if id == baseID {
				continue
			}
			ev, ok := byID[id]
			if !ok {
				continue
			}
			if base.Description == "" {
				base.Description = ev.Description
			}
			if base.URL == "" {
				base.URL = ev.URL
			}
			if base.BookingURL == "" {
				base.BookingURL = ev.BookingURL
			}
			if base.Availability == "" {
				base.Availability = ev.Availability
			}
			if base.Pricing == nil {
				base.Pricing = ev.Pricing
			}
			if base.Food == "" {
				base.Food = ev.Food
			}
			if base.Drink == "" {
				base.Drink = ev.Drink
			}
			if base.WorkshopDifficulty == "" {
				base.WorkshopDifficulty = ev.WorkshopDifficulty
			}
			if base.SeriesID == nil && keepSeriesID == nil && ev.SeriesID != nil {
				keepSeriesID = ev.SeriesID
			}
			base.HasBall = base.HasBall || ev.HasBall
			base.HasWorkshop = base.HasWorkshop || ev.HasWorkshop
			base.HasFestival = base.HasFestival || ev.HasFestival
			for _, t := range ev.Tags {
				tagSet[t] = true
			}
			for _, m := range ev.Musicians {
				musicianSet[m.ID] = true
			}
			for _, n := range ev.DanceNames {
				danceNameSet[n] = true
			}
			// Prefer a richer location over a stub: coords beat no-coords;
			// a non-"Unknown" name beats "Unknown".
			if locationQuality(ev.Location) > locationQuality(base.Location) {
				base.LocationID = ev.LocationID
				base.Location = ev.Location
			}
		}

		tags := slices.Collect(maps.Keys(tagSet))
		mids := slices.Collect(maps.Keys(musicianSet))

		// event_dances lives only in the API's calendar.db, not in web.db.
		// Resolve dance names (already collected from each event above) to IDs
		// via the API. Abort if the lookup fails to avoid silently wiping dances.
		if err := dancesErr; err != nil {
			logging.Errorf("merge events: could not load dance styles: %v", err)
			http.Error(w, "could not load dance styles", http.StatusBadGateway)
			return
		}
		danceByName := make(map[string]int, len(allDances))
		for _, d := range allDances {
			danceByName[d.Name] = d.ID
		}
		var danceIDs []int
		for name := range danceNameSet {
			if id, ok := danceByName[name]; ok {
				danceIDs = append(danceIDs, id)
			}
		}

		req := EventUpdateReq{
			Title:              base.Title,
			Description:        base.Description,
			StartTime:          base.StartTime,
			EndTime:            base.EndTime,
			HasBall:            base.HasBall,
			HasWorkshop:        base.HasWorkshop,
			HasFestival:        base.HasFestival,
			WorkshopDifficulty: base.WorkshopDifficulty,
			IsCancelled:        base.IsCancelled,
			IsPublished:        base.IsPublished,
			BookingURL:         base.BookingURL,
			Availability:       base.Availability,
			TicketsTotal:       base.TicketsTotal,
			BookingEnabled:     base.BookingEnabled,
			Food:               base.Food,
			Drink:              base.Drink,
			Attributes:         base.Attributes,
			ContactName:        base.ContactName,
			ContactEmail:       base.ContactEmail,
			Tags:               tags,
			URL:                base.URL,
			OrganizationID:     base.OrganizationID,
			Pricing:            base.Pricing,
			LocationID:         base.LocationID,
			Musicians:          mids,
			Dances:             danceIDs,
		}
		if _, err := client.UpdateEvent(ctx, baseID, req, token); err != nil {
			logging.Errorf("merge events: update base %d: %v", baseID, err)
		}
		if keepSeriesID != nil {
			if err := client.AssignEventsToSeries(ctx, *keepSeriesID, []int{baseID}, token); err != nil {
				logging.Errorf("merge events: keep series %d on %d: %v", *keepSeriesID, baseID, err)
			}
		}

		for _, id := range ids {
			if id != baseID {
				if err := client.CreateEntityRedirect(ctx, "event", id, baseID, token); err != nil {
					logging.Errorf("merge events: record redirect %d -> %d: %v", id, baseID, err)
					continue
				}
				if err := client.DeleteEvent(ctx, id, token); err != nil {
					logging.Errorf("merge events: delete %d: %v", id, err)
				}
			}
		}

		client.invalidateEvents()
		// Preserve filter params. They arrive as POST body fields (the JS on the
		// listing page copies window.location.search into hidden inputs), so
		// r.URL.Query() is empty — read from r.Form instead.
		filterKeys := []string{
			"include_past", "org_id", "city", "location_id", "musician_id",
			"type", "dance", "date_from", "date_to", "source",
			"unpublished", "flagged", "created_after", "has_source",
		}
		q := url.Values{}
		for _, k := range filterKeys {
			if v := r.FormValue(k); v != "" {
				q.Set(k, v)
			}
		}
		basePath := "/admin/events"
		if rp := safeReturnPath(r.FormValue("return_path")); rp != "" {
			if u, err := url.Parse(rp); err == nil {
				basePath = u.Path
			}
		}
		redirectURL := basePath
		if len(q) > 0 {
			redirectURL += "?" + q.Encode()
		}
		http.Redirect(w, r, redirectURL, http.StatusSeeOther)
	}
}
