package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
)

type EnrichEventReq struct {
	AddMusicianIDs []int    `json:"add_musician_ids,omitempty"`
	Pricing        *Pricing `json:"pricing,omitempty"`
}

// enrichEvent adds musicians additively and sets pricing if currently null.
// Like every event write it is limited to members of the event's organization;
// admins are unrestricted, and an event without one is admin-only (#2435).
func enrichEvent(w http.ResponseWriter, r *http.Request) {
	callerID, callerRole := callerFromRequest(r)
	if callerRole != RoleAdmin && callerRole != RolePublisher {
		writeError(w, "Forbidden", http.StatusForbidden)
		return
	}
	id, ok := requireIntPathValue(w, r, "id", "invalid event id")
	if !ok {
		return
	}
	if id <= 0 {
		writeError(w, "invalid event id", http.StatusBadRequest)
		return
	}
	var req EnrichEventReq
	if !decodeJSONBody(w, r, &req) {
		return
	}
	orgID, err := eventOrgID(db, id)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, "Event not found", http.StatusNotFound)
		return
	}
	if err != nil {
		writeInternalError(w, err)
		return
	}
	if callerRole != RoleAdmin && !requireExistingOrgMember(w, callerID, orgID) {
		return
	}
	changed, err := applyEnrichment(id, req)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	if changed {
		touchEvent(id, callerID)
	}
	writeJSON(w, map[string]any{"ok": true})
}

// applyEnrichment writes the additions in one transaction and reports whether
// anything changed. Unknown musician IDs are skipped.
func applyEnrichment(eventID int, req EnrichEventReq) (bool, error) {
	tx, err := db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var changed int64
	exec := func(query string, args ...any) error {
		res, err := tx.Exec(query, args...)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		changed += n
		return err
	}
	for _, mid := range req.AddMusicianIDs {
		if err := exec("INSERT OR IGNORE INTO event_musicians(event_id, musician_id) SELECT ?, id FROM musicians WHERE id=?", eventID, mid); err != nil {
			return false, err
		}
	}
	if req.Pricing != nil {
		b, err := json.Marshal(req.Pricing)
		if err != nil {
			return false, err
		}
		if err := exec("UPDATE events SET pricing=jsonb(?) WHERE id=? AND pricing IS NULL", string(b), eventID); err != nil {
			return false, err
		}
	}
	return changed > 0, tx.Commit()
}
