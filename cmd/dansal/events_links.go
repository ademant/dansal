package main

import (
	"net/http"
	"strings"
)

// EventLocationRefRequest is the body for PUT /api/v1/events/{id}/location.
type EventLocationRefRequest struct {
	LocationID int `json:"location_id"`
}

// EventOrganizationRefRequest is the body for PUT /api/v1/events/{id}/organization.
type EventOrganizationRefRequest struct {
	OrganizationID int `json:"organization_id"`
}

// PUT /api/v1/events/{id}/location — set the event's location.
func setEventLocationRef(w http.ResponseWriter, r *http.Request) {
	callerID, userRole := callerFromRequest(r)
	if !requireRole(w, userRole, RoleAdmin, RoleUser) {
		return
	}
	eventID, ok := requireIntPathValue(w, r, "id", "invalid event id")
	if !ok {
		return
	}
	if !timetableAuthCheck(w, userRole, callerID, eventID) {
		return
	}
	var req EventLocationRefRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.LocationID <= 0 {
		writeError(w, "location_id is required", http.StatusBadRequest)
		return
	}
	if !locationExists(db, req.LocationID) {
		writeError(w, "Location not found", http.StatusNotFound)
		return
	}
	if _, err := db.Exec("UPDATE events SET location_id=? WHERE id=?", req.LocationID, eventID); err != nil {
		writeInternalError(w, err)
		return
	}
	insertJunctionRow(db, "event_locations", "event_id", "location_id", eventID, req.LocationID)
	syncEventLocationGeohash(db, eventID)
	touchEvent(eventID, callerID)
	w.WriteHeader(http.StatusNoContent)
}

// DELETE /api/v1/events/{id}/location — clear the event's location.
func unsetEventLocationRef(w http.ResponseWriter, r *http.Request) {
	callerID, userRole := callerFromRequest(r)
	if !requireRole(w, userRole, RoleAdmin, RoleUser) {
		return
	}
	eventID, ok := requireIntPathValue(w, r, "id", "invalid event id")
	if !ok {
		return
	}
	if !timetableAuthCheck(w, userRole, callerID, eventID) {
		return
	}
	db.Exec("UPDATE events SET location_id=NULL WHERE id=?", eventID)
	touchEvent(eventID, callerID)
	w.WriteHeader(http.StatusNoContent)
}

// PUT /api/v1/events/{id}/organization — set the event's organization.
// Non-admins must be a member of the target organization and, unless the
// event is orphaned (no organization yet — claiming it), of its current one.
// Publishers are allowed since this replaced POST .../assign-org (#1380).
func setEventOrganizationRef(w http.ResponseWriter, r *http.Request) {
	callerID, userRole := callerFromRequest(r)
	if !requireRole(w, userRole, RoleAdmin, RoleUser, RolePublisher) {
		return
	}
	eventID, ok := requireIntPathValue(w, r, "id", "invalid event id")
	if !ok {
		return
	}
	// requireEventOrg(..., &req.OrganizationID, true) covers both "existing
	// org" and "target org" in one call — timetableAuthCheck was built for
	// timetable edits specifically (no target-org concept, see its own doc
	// comment), so borrowing it here plus a hand-rolled target-org check
	// below was reimplementing exactly what this call already expresses
	// (#1245).
	existingOrgID, err := eventOrgID(db, eventID)
	if !rowOr404(w, err, "Event not found") {
		return
	}
	var req EventOrganizationRefRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.OrganizationID <= 0 {
		writeError(w, "organization_id is required", http.StatusBadRequest)
		return
	}
	if !requireEventOrg(w, userRole, callerID, existingOrgID, &req.OrganizationID, true) {
		return
	}
	if !orgExists(db, req.OrganizationID) {
		writeError(w, "Organization not found", http.StatusNotFound)
		return
	}
	if _, err := db.Exec("UPDATE events SET organization_id=? WHERE id=?", req.OrganizationID, eventID); err != nil {
		writeInternalError(w, err)
		return
	}
	touchEvent(eventID, callerID)
	w.WriteHeader(http.StatusNoContent)
}

// DELETE /api/v1/events/{id}/organization — clear the event's organization
// (event becomes orphaned; see assignEventOrg to reassign).
func unsetEventOrganizationRef(w http.ResponseWriter, r *http.Request) {
	callerID, userRole := callerFromRequest(r)
	if !requireRole(w, userRole, RoleAdmin, RoleUser) {
		return
	}
	eventID, ok := requireIntPathValue(w, r, "id", "invalid event id")
	if !ok {
		return
	}
	if !timetableAuthCheck(w, userRole, callerID, eventID) {
		return
	}
	db.Exec("UPDATE events SET organization_id=NULL WHERE id=?", eventID)
	touchEvent(eventID, callerID)
	w.WriteHeader(http.StatusNoContent)
}

// PUT /api/v1/events/{id}/musicians/{musician_id} — add one musician to the event.
// addEventJoinRow/removeEventJoinRow back the six PUT/DELETE
// /api/v1/events/{id}/{musicians,instructors,dances}/{ref_id} endpoints —
// previously six near-identical handlers (add/remove x musician/instructor/
// dance) differing only in which ref table, join table, and path param name.
// refParam doubles as both the path value name (e.g. "musician_id") and the
// join table's column for that reference, which happens to hold for all
// three entities. refTable/joinTable/refLabel are always hardcoded literals
// from the route registrations in main.go, never request-derived, so the
// string-built SQL below carries no injection risk despite the concatenation.
func addEventJoinRow(refParam, refTable, refLabel, joinTable string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		callerID, userRole := callerFromRequest(r)
		if !requireRole(w, userRole, RoleAdmin, RoleUser) {
			return
		}
		eventID, ok := requireIntPathValue(w, r, "id", "invalid event id")
		if !ok {
			return
		}
		refID, ok := requireIntPathValue(w, r, refParam, "invalid "+strings.TrimSuffix(refParam, "_id")+" id")
		if !ok {
			return
		}
		if !timetableAuthCheck(w, userRole, callerID, eventID) {
			return
		}
		var exists int
		db.QueryRow("SELECT COUNT(*) FROM "+refTable+" WHERE id=?", refID).Scan(&exists)
		if exists == 0 {
			writeError(w, refLabel+" not found", http.StatusNotFound)
			return
		}
		db.Exec("INSERT OR IGNORE INTO "+joinTable+" (event_id, "+refParam+") VALUES (?,?)", eventID, refID)
		touchEvent(eventID, callerID)
		w.WriteHeader(http.StatusNoContent)
	}
}

func removeEventJoinRow(refParam, joinTable string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		callerID, userRole := callerFromRequest(r)
		if !requireRole(w, userRole, RoleAdmin, RoleUser) {
			return
		}
		eventID, ok := requireIntPathValue(w, r, "id", "invalid event id")
		if !ok {
			return
		}
		refID, ok := requireIntPathValue(w, r, refParam, "invalid "+strings.TrimSuffix(refParam, "_id")+" id")
		if !ok {
			return
		}
		if !timetableAuthCheck(w, userRole, callerID, eventID) {
			return
		}
		db.Exec("DELETE FROM "+joinTable+" WHERE event_id=? AND "+refParam+"=?", eventID, refID)
		touchEvent(eventID, callerID)
		w.WriteHeader(http.StatusNoContent)
	}
}
