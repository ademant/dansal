package main

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
)

// Review mode for fetch sources (#2026). A source in publish_mode "review"
// stores the events it creates unpublished; admins publish or reject them
// from the admin event list's "awaiting review" filter
// (?import_review=awaiting). Rejecting keeps the event, unpublished, with
// events.import_rejected set: later imports match it through the usual
// dedup and, since feed updates never touch is_published, leave it hidden —
// unlike a hard delete, whose tombstone is by id and doesn't stop the feed
// from creating the event again.

const (
	publishModeAuto   = "auto"
	publishModeReview = "review"
	errPublishMode    = "publish_mode must be 'auto' or 'review'"
)

// validPublishMode accepts "" (not given) and the two modes.
func validPublishMode(m string) bool {
	return m == "" || m == publishModeAuto || m == publishModeReview
}

// sourcePublishesAtOnce reports whether events newly created from the
// source are published immediately: true unless the source is in review
// mode. fetchSourceID 0 (no source) publishes as before.
func sourcePublishesAtOnce(q querier, fetchSourceID int) bool {
	if fetchSourceID <= 0 {
		return true
	}
	var mode string
	if err := q.QueryRow("SELECT publish_mode FROM fetch_sources WHERE id = ?", fetchSourceID).Scan(&mode); err != nil {
		return true
	}
	return mode != publishModeReview
}

// notifyReviewImports tells admins how many new events of one fetch run
// await review; a var so tests can count the calls.
var notifyReviewImports = func(src FetchSource, n int) {
	subject := "Imported events awaiting review"
	msg := fmt.Sprintf("%d new event(s) from %s are waiting to be published or rejected.", n, src.URL)
	forEachAdmin(func(id int, email, chatID, matrixID string, matrixVerified bool) {
		notifyUser(chatID, matrixID, matrixVerified, email, subject, msg+" — "+adminReviewLink(id, "/admin/events?import_review=1"))
	})
}

// noteReviewRun sends one notice per fetch run of a review-mode source that
// created events (in a goroutine).
func noteReviewRun(src FetchSource, counts ImportCounts) {
	if src.PublishMode == publishModeReview && counts.New > 0 {
		go notifyReviewImports(src, counts.New)
	}
}

// importReviewFilter is the WHERE clause for ?import_review= on the admin
// event list: "awaiting" (from a review-mode source, unpublished, not
// rejected) or "rejected".
func importReviewFilter(v string) string {
	switch v {
	case "awaiting":
		return " AND e.is_published = 0 AND COALESCE(e.import_rejected,0) = 0" +
			" AND e.fetch_source_id IN (SELECT id FROM fetch_sources WHERE publish_mode = 'review')"
	case "rejected":
		return " AND COALESCE(e.import_rejected,0) = 1"
	}
	return ""
}

// POST /api/v1/events/{id}/reject — admin only: unpublish the event and
// mark it rejected, so later imports keep it hidden (#2026).
// DELETE /api/v1/events/{id}/reject — un-reject: the event goes back to
// awaiting review (still unpublished); publishing also un-rejects.
func rejectEventHandler(w http.ResponseWriter, r *http.Request) {
	if !requireAdminCaller(w, r) {
		return
	}
	id, ok := requireIntPathValue(w, r, "id", "invalid id")
	if !ok {
		return
	}
	callerID, _ := callerFromRequest(r)
	var wasPublished, wasCancelled bool
	err := db.QueryRow("SELECT is_published, is_cancelled FROM events WHERE id = ?", id).Scan(&wasPublished, &wasCancelled)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, "Event not found", http.StatusNotFound)
		return
	} else if err != nil {
		writeInternalError(w, err)
		return
	}
	if r.Method == http.MethodDelete {
		_, err = db.Exec("UPDATE events SET import_rejected = 0 WHERE id = ?", id)
	} else {
		_, err = db.Exec("UPDATE events SET import_rejected = 1, is_published = 0 WHERE id = ?", id)
	}
	if err != nil {
		writeInternalError(w, err)
		return
	}
	if r.Method != http.MethodDelete {
		emitEventStateWebhooks(id, wasPublished, wasCancelled, false, wasCancelled, callerID)
	}
	w.WriteHeader(http.StatusNoContent)
}
