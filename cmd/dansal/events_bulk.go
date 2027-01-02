package main

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"
)

// bulkEventPermitted mirrors the bulk handlers' rule: admins may change any
// event; others only events without an organisation or of an organisation they
// belong to.
func bulkEventPermitted(role string, callerID, id int) bool {
	if role == RoleAdmin {
		return true
	}
	var existingOrg int
	if err := db.QueryRow("SELECT COALESCE(organization_id,0) FROM events WHERE id=?", id).Scan(&existingOrg); err != nil {
		return false
	}
	return existingOrg == 0 || isOrgMember(callerID, existingOrg)
}

// bulkNoLiveMusicConflict reports whether a bulk change would leave the event
// with both "no live music" and musicians. flag is the requested value (nil
// keeps the event's current flag); addsMusicians is true when the change adds
// musicians.
func bulkNoLiveMusicConflict(id int, flag *bool, addsMusicians bool) bool {
	var current int
	db.QueryRow("SELECT no_live_music FROM events WHERE id=?", id).Scan(&current)
	effFlag := current == 1
	if flag != nil {
		effFlag = *flag
	}
	var n int
	db.QueryRow("SELECT COUNT(*) FROM event_musicians WHERE event_id=?", id).Scan(&n)
	return effFlag && (n > 0 || addsMusicians)
}

// POST /api/v1/events/bulk-set-attributes — set org, tags, dances, musicians,
// instructors, food/drink, accessibility attributes, and/or pricing type on
// multiple events. Nil fields are skipped. Tags, dances, musicians and
// instructors are additive (existing kept).
// bulkAttrKeys are the venue/event attributes bulk-set-attributes accepts
// (the same eight the event and location forms edit).
var bulkAttrKeys = []string{"wheelchair", "hearing_loop", "visual_support", "smoke_free", "quiet_room", "bar", "kitchen", "toilet"}

func bulkSetEventAttributes(w http.ResponseWriter, r *http.Request) {
	callerID, role := callerFromRequest(r)
	if role != RoleAdmin && role != RoleUser {
		writeError(w, "Forbidden", http.StatusForbidden)
		return
	}
	var req struct {
		IDs            []int    `json:"ids"`
		OrgID          *int     `json:"org_id"`          // nil = skip; set to apply (can be 0 to unset)
		AddTags        []string `json:"add_tags"`        // nil = skip; additive
		RemoveTags     []string `json:"remove_tags"`     // nil = skip; subtractive
		AddDances      []int    `json:"add_dances"`      // nil = skip; additive (dance IDs)
		RemoveDances   []int    `json:"remove_dances"`   // nil = skip; subtractive
		AddMusicians   []int    `json:"add_musicians"`   // nil = skip; additive (musician IDs)
		AddInstructors []int    `json:"add_instructors"` // nil = skip; additive (instructor IDs)
		Food           *string  `json:"food"`            // nil = skip; "" unsets
		Drink          *string  `json:"drink"`           // nil = skip; "" unsets
		Wheelchair     *bool    `json:"wheelchair"`      // nil = skip
		Bar            *bool    `json:"bar"`             // nil = skip
		Kitchen        *bool    `json:"kitchen"`         // nil = skip
		// Attributes (#2103): any venue attribute, merged per event --
		// true/false set it, null clears it ("not specified"), keys left
		// out are untouched. Wheelchair/Bar/Kitchen above remain as aliases.
		Attributes  map[string]*bool `json:"attributes"`
		PricingType *string          `json:"pricing_type"`  // nil = skip; "free"/"donation"
		NoLiveMusic *bool            `json:"no_live_music"` // nil = skip; sets the flag (#1612)
		Conflict    string           `json:"conflict"`      // "skip" (default) or "overwrite" when the flag and musicians clash
		DryRun      bool             `json:"dry_run"`       // report conflicting event IDs, write nothing
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if len(req.IDs) == 0 {
		writeError(w, "ids required", http.StatusBadRequest)
		return
	}
	if req.NoLiveMusic != nil && *req.NoLiveMusic && len(req.AddMusicians) > 0 {
		writeError(w, errNoLiveMusicWithMusicians.Error(), http.StatusBadRequest)
		return
	}
	if req.Conflict != "" && req.Conflict != "skip" && req.Conflict != "overwrite" {
		writeError(w, "conflict must be skip or overwrite", http.StatusBadRequest)
		return
	}
	if req.Food != nil && !validFood(*req.Food) {
		writeError(w, "invalid food value", http.StatusBadRequest)
		return
	}
	if req.Drink != nil && !validDrink(*req.Drink) {
		writeError(w, "invalid drink value", http.StatusBadRequest)
		return
	}
	for k := range req.Attributes {
		if !slices.Contains(bulkAttrKeys, k) {
			writeError(w, "unknown attribute: "+k, http.StatusBadRequest)
			return
		}
	}
	// The legacy single fields are folded into the attributes patch; an
	// explicit attributes entry for the same key wins.
	attrPatch := map[string]*bool{}
	for k, v := range map[string]*bool{"wheelchair": req.Wheelchair, "bar": req.Bar, "kitchen": req.Kitchen} {
		if v != nil {
			attrPatch[k] = v
		}
	}
	maps.Copy(attrPatch, req.Attributes)
	// Non-admins may only reassign to an org they belong to, and may not unset the org.
	if role != RoleAdmin && req.OrgID != nil {
		if *req.OrgID == 0 || !isOrgMember(callerID, *req.OrgID) {
			writeError(w, "Forbidden", http.StatusForbidden)
			return
		}
	}
	// #1612: musicians and "no live music" exclude each other. A conflicting
	// event is skipped, unless conflict is "overwrite"; dry_run only reports.
	conflicts := map[int]bool{}
	var conflictList []int
	if req.NoLiveMusic != nil || len(req.AddMusicians) > 0 {
		for _, id := range req.IDs {
			if !bulkEventPermitted(role, callerID, id) {
				continue
			}
			if bulkNoLiveMusicConflict(id, req.NoLiveMusic, len(req.AddMusicians) > 0) {
				conflicts[id] = true
				conflictList = append(conflictList, id)
			}
		}
	}
	if req.DryRun {
		writeJSON(w, map[string]any{"conflicts": conflictList})
		return
	}
	for _, id := range req.IDs {
		if role != RoleAdmin {
			var existingOrg int
			if err := db.QueryRow("SELECT COALESCE(organization_id,0) FROM events WHERE id=?", id).Scan(&existingOrg); err != nil {
				continue
			}
			if existingOrg != 0 && !isOrgMember(callerID, existingOrg) {
				continue
			}
		}
		if conflicts[id] {
			if req.Conflict != "overwrite" {
				continue
			}
			if req.NoLiveMusic != nil && *req.NoLiveMusic {
				db.Exec("DELETE FROM event_musicians WHERE event_id=?", id)
			}
			if len(req.AddMusicians) > 0 {
				db.Exec("UPDATE events SET no_live_music=0 WHERE id=?", id)
			}
		}
		if req.NoLiveMusic != nil {
			db.Exec("UPDATE events SET no_live_music=? WHERE id=?", boolToInt(*req.NoLiveMusic), id)
		}
		if req.OrgID != nil {
			if *req.OrgID == 0 {
				db.Exec("UPDATE events SET organization_id=NULL WHERE id=?", id)
			} else {
				db.Exec("UPDATE events SET organization_id=? WHERE id=?", *req.OrgID, id)
			}
		}
		if req.AddTags != nil {
			clean := make([]string, 0, len(req.AddTags))
			for _, t := range req.AddTags {
				if t = strings.TrimSpace(t); t != "" {
					clean = append(clean, t)
				}
			}
			batchInsertPairs(db, "event_tags", "event_id", "tag", id, clean)
		}
		if req.RemoveTags != nil {
			for _, t := range req.RemoveTags {
				if t = strings.TrimSpace(t); t != "" {
					db.Exec("DELETE FROM event_tags WHERE event_id=? AND tag=?", id, t)
				}
			}
		}
		if req.AddDances != nil {
			batchInsertPairs(db, "event_dances", "event_id", "dance_id", id, req.AddDances)
		}
		if req.RemoveDances != nil {
			for _, did := range req.RemoveDances {
				db.Exec("DELETE FROM event_dances WHERE event_id=? AND dance_id=?", id, did)
			}
		}
		if req.AddMusicians != nil {
			batchInsertPairs(db, "event_musicians", "event_id", "musician_id", id, req.AddMusicians)
		}
		if req.AddInstructors != nil {
			batchInsertPairs(db, "event_instructors", "event_id", "instructor_id", id, req.AddInstructors)
		}
		if req.Food != nil {
			db.Exec("UPDATE events SET food=? WHERE id=?", *req.Food, id)
		}
		if req.Drink != nil {
			db.Exec("UPDATE events SET drink=? WHERE id=?", *req.Drink, id)
		}
		if len(attrPatch) > 0 {
			var attrsRaw string
			db.QueryRow("SELECT COALESCE(json(attributes),'{}') FROM events WHERE id=?", id).Scan(&attrsRaw)
			attrs := make(map[string]bool)
			json.Unmarshal([]byte(attrsRaw), &attrs)
			db.Exec("UPDATE events SET attributes=? WHERE id=?", attrsJSON(mergeAttributes(attrs, attrPatch)), id)
		}
		if req.PricingType != nil {
			var pricingRaw string
			db.QueryRow("SELECT COALESCE(json(pricing),'') FROM events WHERE id=?", id).Scan(&pricingRaw)
			p := Pricing{Type: *req.PricingType}
			if pricingRaw != "" {
				var existing Pricing
				if json.Unmarshal([]byte(pricingRaw), &existing) == nil {
					existing.Type = *req.PricingType
					p = existing
				}
			}
			b, _ := json.Marshal(p)
			db.Exec("UPDATE events SET pricing=? WHERE id=?", string(b), id)
		}
		touchEvent(id, callerID)
	}
	w.WriteHeader(http.StatusNoContent)
}

// POST /api/v1/events/bulk-set-location — set location_id on multiple events.
// admin: unrestricted. user: skips events where caller is not an org member.
func bulkSetEventLocation(w http.ResponseWriter, r *http.Request) {
	callerID, role := callerFromRequest(r)
	if role != RoleAdmin && role != RoleUser {
		writeError(w, "Forbidden", http.StatusForbidden)
		return
	}
	var req struct {
		IDs        []int `json:"ids"`
		LocationID int   `json:"location_id"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if len(req.IDs) == 0 || req.LocationID == 0 {
		writeError(w, "ids and location_id are required", http.StatusBadRequest)
		return
	}
	for _, id := range req.IDs {
		if role != RoleAdmin && !isOrgMemberOfEvent(callerID, id) {
			continue
		}
		db.Exec("UPDATE events SET location_id=? WHERE id=?", req.LocationID, id)
		touchEvent(id, callerID)
	}
	w.WriteHeader(http.StatusNoContent)
}

// BulkAssignOrgRequest is the body of POST /api/v1/events/bulk-assign-org
// (#1380). organization_id null clears the organization (admin only).
type BulkAssignOrgRequest struct {
	IDs            []int `json:"ids"`
	OrganizationID *int  `json:"organization_id"`
}

// POST /api/v1/events/bulk-assign-org — set (or, admin only, clear) the
// organization of several events. Non-admins must belong to the target
// organization; events whose current organization they don't belong to are
// skipped (orphaned events can be claimed), like the other events bulk-*
// endpoints skip events outside the caller's organizations.
func bulkAssignEventOrg(w http.ResponseWriter, r *http.Request) {
	callerID, role := callerFromRequest(r)
	if !requireRole(w, role, RoleAdmin, RoleUser, RolePublisher) {
		return
	}
	var req BulkAssignOrgRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if len(req.IDs) == 0 {
		writeError(w, "ids required", http.StatusBadRequest)
		return
	}
	if role != RoleAdmin {
		if req.OrganizationID == nil {
			writeError(w, "Forbidden: admin only for clearing the organization", http.StatusForbidden)
			return
		}
		if !isOrgMember(callerID, *req.OrganizationID) {
			writeError(w, "Forbidden: not a member of the specified organization", http.StatusForbidden)
			return
		}
	}
	if req.OrganizationID != nil && !orgExists(db, *req.OrganizationID) {
		writeError(w, "Organization not found", http.StatusNotFound)
		return
	}
	for _, id := range req.IDs {
		if role != RoleAdmin {
			existing, err := eventOrgID(db, id)
			if err != nil || (existing.Valid && !isOrgMember(callerID, int(existing.Int64))) {
				continue
			}
		}
		if _, err := db.Exec("UPDATE events SET organization_id=? WHERE id=?", req.OrganizationID, id); err == nil {
			touchEvent(id, callerID)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// POST /api/v1/events/bulk-set-time — set the time-of-day of start_time/end_time
// on multiple events, keeping each event's own calendar date. Mirrors the
// single-day time semantics used by addSeriesDate (series.go). Either field
// may be omitted to leave it unchanged.
// admin: unrestricted. user: skips events where caller is not an org member.
func bulkSetEventTime(w http.ResponseWriter, r *http.Request) {
	callerID, role := callerFromRequest(r)
	if role != RoleAdmin && role != RoleUser {
		writeError(w, "Forbidden", http.StatusForbidden)
		return
	}
	var req struct {
		IDs       []int  `json:"ids"`
		StartTime string `json:"start_time"` // "HH:MM"; empty = leave unchanged
		EndTime   string `json:"end_time"`   // "HH:MM"; empty = leave unchanged
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if len(req.IDs) == 0 {
		writeError(w, "ids required", http.StatusBadRequest)
		return
	}
	if req.StartTime == "" && req.EndTime == "" {
		writeError(w, "start_time or end_time required", http.StatusBadRequest)
		return
	}
	for _, id := range req.IDs {
		if role != RoleAdmin && !isOrgMemberOfEvent(callerID, id) {
			continue
		}
		var startEpoch, endEpoch int64
		if err := db.QueryRow("SELECT start_time, end_time FROM events WHERE id=?", id).Scan(&startEpoch, &endEpoch); err != nil {
			continue
		}
		d := time.Unix(startEpoch, 0).In(instanceLoc())
		newStart, newEnd := startEpoch, endEpoch
		if req.StartTime != "" {
			newStart = combineDateAndTime(d, req.StartTime)
		}
		if req.EndTime != "" {
			newEnd = combineDateAndTime(d, req.EndTime)
		}
		if newEnd <= newStart {
			newEnd = newStart + 3*3600
		}
		db.Exec("UPDATE events SET start_time=?, end_time=? WHERE id=?", newStart, newEnd, id)
		touchEvent(id, callerID)
	}
	w.WriteHeader(http.StatusNoContent)
}

// POST /api/v1/events/{id}/remove-from-series
func removeEventFromSeries(w http.ResponseWriter, r *http.Request) {
	callerID, role := callerFromRequest(r)
	if role != RoleAdmin && role != RoleUser {
		writeError(w, "Forbidden", http.StatusForbidden)
		return
	}
	eventID, ok := requireIntPathValue(w, r, "id", "invalid id")
	if !ok {
		return
	}
	if role != RoleAdmin && !isOrgMemberOfEvent(callerID, eventID) {
		writeError(w, "Forbidden", http.StatusForbidden)
		return
	}
	db.Exec("UPDATE events SET series_id=NULL WHERE id=?", eventID)
	w.WriteHeader(http.StatusNoContent)
}
