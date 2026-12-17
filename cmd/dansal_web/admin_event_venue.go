package main

// Venue check on the event form (#2204): when the venue was created by the
// event's suggestion, the form says so and offers existing venues. These two
// routes back it: a JSON search for the form's script and the decision.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/ademant/dansal/internal/logging"
)

// GET /admin/events/{id}/venue-candidates?q=&lat=&lon= — JSON VenueCheck.
func adminEventVenueCandidatesHandler(client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := requireLogin(w, r); !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		q := r.URL.Query()
		vc, err := client.GetVenueCheck(r.Context(), id, q.Get("q"), q.Get("lat"), q.Get("lon"), getSessionToken(r))
		switch {
		case errors.Is(err, errForbidden):
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		case errors.Is(err, errNotFound):
			http.NotFound(w, r)
			return
		case err != nil:
			logging.Errorf("venue candidates event=%d: %v", id, err)
			http.Error(w, "upstream error", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(vc)
	}
}

// POST /admin/events/{id}/venue-check — use_location_id=N, or keep=1.
// Back to the edit form with ?venue=used|kept|error.
func adminEventVenueResolveHandler(client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := requireLogin(w, r); !ok {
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
		useID, _ := strconv.Atoi(r.FormValue("use_location_id"))
		outcome := "kept"
		if useID > 0 {
			outcome = "used"
		} else if r.FormValue("keep") == "" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if err := client.ResolveVenueCheck(r.Context(), id, useID, getSessionToken(r)); err != nil {
			logging.Errorf("venue check event=%d use=%d: %v", id, useID, err)
			outcome = "error"
		}
		http.Redirect(w, r, fmt.Sprintf("/admin/events/%d/edit?venue=%s#sec-location", id, outcome), http.StatusSeeOther)
	}
}
