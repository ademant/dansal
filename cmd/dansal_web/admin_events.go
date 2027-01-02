package main

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

func parseChangedAt(changedAt string) int64 {
	if changedAt == "" {
		return 0
	}
	if n, err := strconv.ParseInt(changedAt, 10, 64); err == nil {
		return n
	}
	// If it's not a Unix timestamp, try to parse as ISO timestamp
	if t, err := time.Parse(time.RFC3339, changedAt); err == nil {
		return t.Unix()
	}
	return 0
}

// ── Events ────────────────────────────────────────────────────────────────────

func adminEventPublishHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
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
		if err := client.PublishEvent(r.Context(), id, token); err != nil {
			if code := publishBlockCode(err); code != "" {
				publishFlashRedirect(w, r, "/admin/events?unpublished=1", nil, publishBlocked(r.Context(), client, token, id, code))
				return
			}
			http.Error(w, "publish failed: "+err.Error(), http.StatusBadGateway)
			return
		}
		publishFlashRedirect(w, r, "/admin/events?unpublished=1", unusualPublished(r.Context(), client, token, []int{id}))
	}
}

// adminEventRejectHandler rejects (or un-rejects) an imported event (#2026):
// it stays unpublished and later imports keep it so.
func adminEventRejectHandler(client *DansalClient, reject bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := requireAdmin(w, r); !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		do := client.UnrejectEvent
		if reject {
			do = client.RejectEvent
		}
		if err := do(r.Context(), id, getSessionToken(r)); err != nil {
			http.Error(w, "reject failed: "+err.Error(), http.StatusBadGateway)
			return
		}
		http.Redirect(w, r, safeReferer(r, "/admin/events?import_review=1"), http.StatusSeeOther)
	}
}

// adminPendingEditHandler approves or rejects a suggester's post-publish
// edit proposal (#928), reusing the same admin/org authorization patchEvent
// already enforces on the API side.
func adminPendingEditHandler(cfg *Config, client *DansalClient, approve bool) http.HandlerFunc {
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
		var actionErr error
		if approve {
			actionErr = client.ApprovePendingEdit(r.Context(), id, token)
		} else {
			r.ParseForm()
			actionErr = client.RejectPendingEdit(r.Context(), id, token, strings.TrimSpace(r.FormValue("reason")))
		}
		if actionErr != nil {
			http.Error(w, "pending edit action failed: "+actionErr.Error(), http.StatusBadGateway)
			return
		}
		http.Redirect(w, r, reviewReturn(r, fmt.Sprintf("/admin/events/%d/edit", id)), http.StatusSeeOther)
	}
}

func adminEventCancelHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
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
		if err := client.CancelEvent(r.Context(), id, token); err != nil {
			http.Error(w, "cancel failed: "+err.Error(), http.StatusBadGateway)
			return
		}
		go notifyIndexNow(cfg.publicBaseURL(), siteCfg.IndexNowKey(), []int{id})
		http.Redirect(w, r, safeReferer(r, fmt.Sprintf("/events/%d", id)), http.StatusSeeOther)
	}
}

func adminEventDeleteHandler(cfg *Config, db *sql.DB, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		event, fetchErr := client.GetEvent(r.Context(), id)
		if err := client.DeleteEvent(r.Context(), id, getSessionToken(r)); err != nil {
			logging.Errorf("delete event %d: %v", id, err)
		}
		invalidateAPEventCache(id) // #1471
		if fetchErr == nil && event.OrganizationID != nil {
			go deliverDeleteToFollowers(cfg, db, id, *event.OrganizationID)
		}
		http.Redirect(w, r, reviewReturn(r, "/admin/events"), http.StatusSeeOther)
	}
}

// adminEventDeclineHandler declines an unpublished suggested event (#1463): the
// API deletes it and emails the suggester the admin's reason (DSA Art. 17
// statement of reasons, #1442).
func adminEventDeclineHandler(client *DansalClient) http.HandlerFunc {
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
		reason := strings.TrimSpace(r.FormValue("reason"))
		if err := client.DeclineEvent(r.Context(), id, getSessionToken(r), reason); err != nil {
			logging.Errorf("decline event %d: %v", id, err)
		}
		http.Redirect(w, r, reviewReturn(r, "/admin/events"), http.StatusSeeOther)
	}
}

func adminEventImageDeleteHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		if err := client.DeleteEventImage(r.Context(), id, getSessionToken(r)); err != nil {
			logging.Errorf("delete event image %d: %v", id, err)
		}
		http.Redirect(w, r, fmt.Sprintf("/admin/events/%d/edit", id), http.StatusSeeOther)
	}
}

// orgIDSet converts a slice of org IDs to a set for O(1) membership tests.
func orgIDSet(ids []int) map[int]bool {
	m := make(map[int]bool, len(ids))
	for _, id := range ids {
		m[id] = true
	}
	return m
}

// getUserOrgIDs returns the IDs of all organisations the given user belongs to.
func getUserOrgIDs(ctx context.Context, client *DansalClient, userID int, token string) []int {
	ids, _ := client.GetUserOrganizationIDs(ctx, userID, token)
	return ids
}

func locationDisplayName(l Location) string {
	name := l.ShortName
	if name == "" {
		name = l.Location
	}
	if l.Town != "" {
		name += ", " + l.Town
	}
	return name
}

// ── Dedicated template-creation mode (#841) ──────────────────────────────────
//
// /admin/templates/new reuses admin_event_form.html (IsTemplateMode:true hides
// Title/Description/Date and the apply-template panel, and promotes the
// name/org fields) but never calls client.CreateEvent — it builds a
// templateEventData directly from the submitted fields and saves it, so no
// draft event is created as a side effect the way the old "save as template"
// intent on a real event did.

// ── Shared event-form parsing ────────────────────────────────────────────────

// ── Admin org dashboard (/admin/organization/{slug}) ─────────────────────────

// ── Admin location dashboard (/admin/location/{id}) ──────────────────────────

// ── Admin instructor dashboard (/admin/instructor/{id}) ──────────────────────

// ── Admin musician dashboard (/admin/musician/{id}) ──────────────────────────
