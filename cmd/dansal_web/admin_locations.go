package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/ademant/dansal/internal/logging"
	"io"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// ── Locations ─────────────────────────────────────────────────────────────────

type AdminLocationsData struct {
	Locations   []Location
	OrgMap      map[int]Organization
	Orgs        []Organization
	IsAdmin     bool
	EditableIDs map[int]bool
	UserOrgs    []Organization
	EventCounts map[int]int
	ReturnURL   string
}

type AdminLocationEditData struct {
	Location              Location
	Parent                *Location // set when Location.ParentID is set — the building this room belongs to
	UserOrgs              []Organization
	PreselectOrgID        int // pre-checks this org's checkbox in UserOrgs on the "new location" form (?org_id=, #1302)
	AssignedOrgs          []Organization
	AvailableOrgs         []Organization
	ReadOnly              bool
	ErrorKey              string
	ErrorDetail           string // #1421: API validation message / reference
	ErrorField, ErrorCode string // #2217: the field the API refused, marked by base.js
	ErrorRef              string
	ConflictID            int      // set when API returns 409: location with same OSM ID or geohash already exists
	ConflictNearby        bool     // #2238: the 409 was a geohash one (venue within ~150 m) -- "save anyway" is offered
	ConflictLocation      Location // best-effort lookup of ConflictID, for showing its name (#1302)
	ReturnURL             string
	From                  string
	Saved                 bool
	History               EntityChangeLog // #2438: edit page GET only
}

// safeLocationsReturnURL validates that raw is a same-site path under
// /admin/locations, to avoid open-redirect via the "return" parameter.
// Falls back to /admin/locations for anything else (empty, absolute URL,
// protocol-relative URL, or unrelated path).
func safeLocationsReturnURL(raw string) string {
	if raw == "" || raw[0] != '/' || strings.HasPrefix(raw, "//") || strings.HasPrefix(raw, "/\\") {
		return "/admin/locations"
	}
	if raw != "/admin/locations" && !strings.HasPrefix(raw, "/admin/locations/") && !strings.HasPrefix(raw, "/admin/locations?") {
		return "/admin/locations"
	}
	return raw
}

func parseAliases(raw string) []string {
	var out []string
	for _, line := range strings.Split(raw, "\n") {
		if s := strings.TrimSpace(line); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func buildOrgMap(orgs []Organization) map[int]Organization {
	m := make(map[int]Organization, len(orgs))
	for _, o := range orgs {
		m[o.ID] = o
	}
	return m
}

func adminLocationsHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, ok := requireLogin(w, r)
		if !ok {
			return
		}
		locs, err := client.GetLocations(r.Context())
		if err != nil {
			http.Error(w, "could not load locations", http.StatusBadGateway)
			return
		}
		orgs, _ := client.GetOrganizations(r.Context())
		token := getSessionToken(r)
		eventCounts, _ := client.GetLocationEventCounts(r.Context(), token)
		rollUpChildEventCounts(locs, eventCounts)
		// Rooms are shown nested under their building (.Children), not as
		// separate top-level rows (#882).
		locs = topLevelLocations(locs)
		sort.Slice(locs, func(i, j int) bool {
			if locs[i].Town != locs[j].Town {
				return locs[i].Town < locs[j].Town
			}
			return locs[i].Location < locs[j].Location
		})
		isAdmin := user.Role == "admin"
		var editableIDs map[int]bool
		var userOrgs []Organization
		if memberSet := memberOrgSet(r, client, user); memberSet != nil {
			editableIDs = map[int]bool{}
			for _, loc := range locs {
				for _, oid := range loc.OrganizationIDs {
					if memberSet[oid] {
						editableIDs[loc.ID] = true
						break
					}
				}
			}
			for _, o := range orgs {
				if memberSet[o.ID] {
					userOrgs = append(userOrgs, o)
				}
			}
		}
		title := i18n.T(r, "admin_locations_title")
		renderTemplate(w, tmpls.adminLocations, tmplData(r, cfg, i18n, title, AdminLocationsData{
			Locations:   locs,
			OrgMap:      buildOrgMap(orgs),
			Orgs:        orgs,
			IsAdmin:     isAdmin,
			EditableIDs: editableIDs,
			UserOrgs:    userOrgs,
			EventCounts: eventCounts,
			ReturnURL:   r.URL.RequestURI(),
		}))
	}
}

func adminLocationMaintenanceHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireAdmin(w, r)
		if !ok {
			return
		}
		locs, err := client.GetLocations(r.Context())
		if err != nil {
			http.Error(w, "could not load locations", http.StatusBadGateway)
			return
		}
		sort.Slice(locs, func(i, j int) bool {
			if locs[i].Town != locs[j].Town {
				return locs[i].Town < locs[j].Town
			}
			return locs[i].Location < locs[j].Location
		})
		orgs, _ := client.GetOrganizations(r.Context())
		token := getSessionToken(r)
		eventCounts, _ := client.GetLocationEventCounts(r.Context(), token)
		title := i18n.T(r, "admin_loc_maintenance_title")
		renderTemplate(w, tmpls.adminLocationsMaintenance, tmplData(r, cfg, i18n, title, AdminLocationsData{
			Locations:   locs,
			OrgMap:      buildOrgMap(orgs),
			Orgs:        orgs,
			IsAdmin:     true,
			EventCounts: eventCounts,
			ReturnURL:   r.URL.RequestURI(),
		}))
	}
}

// adminLocationJSONHandler serves GET /admin/locations/{id}/json — a thin
// proxy over the API's GET /api/v1/locations/{id} so the maintenance page JS
// doesn't call the API directly (#1068).
func adminLocationJSONHandler(client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, ok := requireAdmin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOrJSON400(w, r, "id", "invalid id")
		if !ok {
			return
		}
		loc, err := client.GetLocation(r.Context(), id)
		if err != nil {
			writeJSONError(w, r, http.StatusNotFound, "not found")
			return
		}
		json.NewEncoder(w).Encode(loc)
	}
}

func adminLocationUpdateJSONHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, ok := requireAdmin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOrJSON400(w, r, "id", "invalid id")
		if !ok {
			return
		}
		existing, err := client.GetLocation(r.Context(), id)
		if err != nil {
			writeJSONError(w, r, http.StatusNotFound, "not found")
			return
		}
		if err := r.ParseForm(); err != nil {
			writeJSONError(w, r, http.StatusBadRequest, "bad request")
			return
		}
		loc := Location{
			ID:                id,
			Location:          strings.TrimSpace(r.FormValue("location")),
			ShortName:         strings.TrimSpace(r.FormValue("short_name")),
			Address:           strings.TrimSpace(r.FormValue("address")),
			Zipcode:           strings.TrimSpace(r.FormValue("zipcode")),
			Town:              strings.TrimSpace(r.FormValue("town")),
			Country:           strings.TrimSpace(r.FormValue("country")),
			CountryCode:       strings.ToUpper(strings.TrimSpace(r.FormValue("country_code"))),
			Region:            strings.TrimSpace(r.FormValue("region")),
			Latitude:          parseLatLng(r.FormValue("latitude")),
			Longitude:         parseLatLng(r.FormValue("longitude")),
			Internetsite:      strings.TrimSpace(r.FormValue("internetsite")),
			OsmID:             existing.OsmID,
			OsmType:           existing.OsmType,
			OrganizationIDs:   existing.OrganizationIDs,
			NotesMd:           strings.TrimSpace(r.FormValue("notes_md")),
			Attributes:        existing.Attributes,
			Parking:           existing.Parking,
			FloorCondition:    existing.FloorCondition,
			NoStreetShoes:     existing.NoStreetShoes,
			AccessibilityNote: existing.AccessibilityNote,
			Aliases:           existing.Aliases,
			Capacity:          existing.Capacity,
			SizeSqm:           existing.SizeSqm,
		}
		if err := validateURLDomain(r.Context(), loc.Internetsite); err != nil {
			writeJSONError(w, r, http.StatusUnprocessableEntity, err.Error())
			return
		}
		token := getSessionToken(r)
		if err := client.UpdateLocation(r.Context(), id, loc, token); err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, err.Error())
			return
		}
		w.Write([]byte(`{"ok":true}`))
	}
}

func adminLocationBulkAssignHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireAdmin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		ids := parseFormIDs(r.Form, "loc_ids")
		if len(ids) > 0 {
			client.BulkAssignLocationOrg(r.Context(), ids, parseFormOptionalInt(r.Form, "organization_id"), getSessionToken(r))
		}
		http.Redirect(w, r, safeReferer(r, "/admin/locations"), http.StatusSeeOther)
	}
}

// newLocationUserOrgs returns the orgs selectable when creating a location:
// all orgs for admin, the caller's own orgs for everyone else.
func newLocationUserOrgs(r *http.Request, user *SessionUser, client *DansalClient) []Organization {
	allOrgs, _ := client.GetOrganizations(r.Context())
	if user.Role == "admin" {
		return allOrgs
	}
	set := memberOrgSet(r, client, user)
	var out []Organization
	for _, o := range allOrgs {
		if set[o.ID] {
			out = append(out, o)
		}
	}
	return out
}

func adminLocationNewPageHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, ok := requireLogin(w, r)
		if !ok {
			return
		}
		orgID, _ := strconv.Atoi(r.URL.Query().Get("org_id"))
		title := i18n.T(r, "admin_new")
		renderTemplate(w, tmpls.adminLocationEdit, tmplData(r, cfg, i18n, title, AdminLocationEditData{
			UserOrgs:       newLocationUserOrgs(r, user, client),
			PreselectOrgID: orgID,
		}))
	}
}

func adminLocationCreateHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		loc := Location{
			Location:          strings.TrimSpace(r.FormValue("location")),
			ShortName:         strings.TrimSpace(r.FormValue("short_name")),
			Address:           strings.TrimSpace(r.FormValue("address")),
			Zipcode:           strings.TrimSpace(r.FormValue("zipcode")),
			Town:              strings.TrimSpace(r.FormValue("town")),
			Country:           strings.TrimSpace(r.FormValue("country")),
			CountryCode:       strings.ToUpper(strings.TrimSpace(r.FormValue("country_code"))),
			Region:            strings.TrimSpace(r.FormValue("region")),
			Latitude:          parseLatLng(r.FormValue("latitude")),
			Longitude:         parseLatLng(r.FormValue("longitude")),
			Internetsite:      strings.TrimSpace(r.FormValue("internetsite")),
			OsmID:             parseOsmID(r.FormValue("osm_id")),
			OsmType:           strings.TrimSpace(r.FormValue("osm_type")),
			AllowNearby:       r.FormValue("allow_nearby") == "1", // #2238
			Aliases:           parseAliases(r.FormValue("aliases")),
			NotesMd:           strings.TrimSpace(r.FormValue("notes_md")),
			Attributes:        locationAttrsFromForm(r),
			Parking:           r.FormValue("parking"),
			FloorCondition:    r.FormValue("floor_condition"),
			NoStreetShoes:     r.FormValue("no_street_shoes") == "1",
			AccessibilityNote: strings.TrimSpace(r.FormValue("accessibility_note")),
			Capacity:          parseFormOptionalInt(r.Form, "capacity"),
			SizeSqm:           parseFormOptionalInt(r.Form, "size_sqm"),
			Media:             mediaLinksFromForm(r),
		}
		// Parse multi-value organization_ids checkboxes. Non-admin callers must
		// include these so the API can authorize the create request.
		for _, idStr := range r.Form["organization_ids"] {
			if orgID, err2 := strconv.Atoi(idStr); err2 == nil && orgID > 0 {
				loc.OrganizationIDs = append(loc.OrganizationIDs, orgID)
			}
		}
		if err := validateURLDomain(r.Context(), loc.Internetsite); err != nil {
			title := i18n.T(r, "admin_new")
			renderTemplate(w, tmpls.adminLocationEdit, tmplData(r, cfg, i18n, title, AdminLocationEditData{
				Location: loc,
				ErrorKey: "url_domain_not_found",
				UserOrgs: newLocationUserOrgs(r, user, client),
			}))
			return
		}
		token := getSessionToken(r)
		created, err := client.CreateLocation(r.Context(), loc, token)
		if err != nil {
			title := i18n.T(r, "admin_new")
			se := adminSaveError(err)
			data := AdminLocationEditData{
				Location:    loc,
				UserOrgs:    newLocationUserOrgs(r, user, client),
				ErrorKey:    se.Key,
				ErrorDetail: se.Detail,
				ErrorField:  se.Field, ErrorCode: se.Code,
				ErrorRef: se.Ref,
			}
			var conflictErr *LocationConflictError
			if errors.As(err, &conflictErr) {
				data.ErrorKey = ""
				data.ConflictID = conflictErr.ExistingID
				data.ConflictNearby = conflictErr.Reason == "geohash"
				if existing, gerr := client.GetLocation(r.Context(), conflictErr.ExistingID); gerr == nil {
					data.ConflictLocation = existing
				}
			}
			renderTemplate(w, tmpls.adminLocationEdit, tmplData(r, cfg, i18n, title, data))
			return
		}
		client.invalidateLocations()
		go notifyIndexNowPaths(cfg.publicBaseURL(), siteCfg.IndexNowKey(), []string{fmt.Sprintf("/location/%d", created.ID)})
		http.Redirect(w, r, "/admin/locations", http.StatusSeeOther)
	}
}

func adminLocationEditPageHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		loc, err := client.GetLocation(r.Context(), id)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		readOnly := false
		if user.Role != "admin" {
			userOrgSet := memberOrgSet(r, client, user)
			editable := false
			for _, oid := range loc.OrganizationIDs {
				if userOrgSet[oid] {
					editable = true
					break
				}
			}
			readOnly = !editable
		}
		assignedSet := map[int]bool{}
		for _, oid := range loc.OrganizationIDs {
			assignedSet[oid] = true
		}
		allOrgs, _ := client.GetOrganizations(r.Context())
		var assignedOrgs, availableOrgs []Organization
		for _, o := range allOrgs {
			if assignedSet[o.ID] {
				assignedOrgs = append(assignedOrgs, o)
			} else {
				availableOrgs = append(availableOrgs, o)
			}
		}
		sort.Slice(assignedOrgs, func(i, j int) bool { return assignedOrgs[i].Name < assignedOrgs[j].Name })
		sort.Slice(availableOrgs, func(i, j int) bool { return availableOrgs[i].Name < availableOrgs[j].Name })

		var parent *Location
		if loc.ParentID != nil {
			if p, err := client.GetLocation(r.Context(), *loc.ParentID); err == nil {
				parent = &p
			}
		}

		var history EntityChangeLog
		loc.UpdatedBy, history = loadEditHistory(r.Context(), client, "locations", id, getSessionToken(r))
		history.Notice = historyNotice(r)

		title := i18n.T(r, "admin_edit")
		flash := flashTake(r.URL.Query().Get("msg"))
		renderTemplate(w, tmpls.adminLocationEdit, tmplData(r, cfg, i18n, title, AdminLocationEditData{
			History:       history,
			Location:      loc,
			Parent:        parent,
			ReadOnly:      readOnly,
			ReturnURL:     safeLocationsReturnURL(r.URL.Query().Get("return")),
			From:          safeReturnPath(r.URL.Query().Get("from")),
			AssignedOrgs:  assignedOrgs,
			AvailableOrgs: availableOrgs,
			Saved:         flash.LocationSaved,
		}))
	}
}

func adminLocationSaveHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		// Fetch existing location to preserve its org assignments.
		existing, err := client.GetLocation(r.Context(), id)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		loc := Location{
			ID:                id,
			Location:          strings.TrimSpace(r.FormValue("location")),
			ShortName:         strings.TrimSpace(r.FormValue("short_name")),
			Address:           strings.TrimSpace(r.FormValue("address")),
			Zipcode:           strings.TrimSpace(r.FormValue("zipcode")),
			Town:              strings.TrimSpace(r.FormValue("town")),
			Country:           strings.TrimSpace(r.FormValue("country")),
			CountryCode:       strings.ToUpper(strings.TrimSpace(r.FormValue("country_code"))),
			Region:            strings.TrimSpace(r.FormValue("region")),
			Latitude:          parseLatLng(r.FormValue("latitude")),
			Longitude:         parseLatLng(r.FormValue("longitude")),
			Internetsite:      strings.TrimSpace(r.FormValue("internetsite")),
			OsmID:             parseOsmID(r.FormValue("osm_id")),
			OsmType:           strings.TrimSpace(r.FormValue("osm_type")),
			AllowNearby:       r.FormValue("allow_nearby") == "1", // #2238
			OrganizationIDs:   existing.OrganizationIDs,
			NotesMd:           strings.TrimSpace(r.FormValue("notes_md")),
			Attributes:        locationAttrsFromForm(r),
			Parking:           r.FormValue("parking"),
			FloorCondition:    r.FormValue("floor_condition"),
			NoStreetShoes:     r.FormValue("no_street_shoes") == "1",
			AccessibilityNote: strings.TrimSpace(r.FormValue("accessibility_note")),
			Aliases:           existing.Aliases,
			Capacity:          parseFormOptionalInt(r.Form, "capacity"),
			SizeSqm:           parseFormOptionalInt(r.Form, "size_sqm"),
			Media:             mediaLinksFromForm(r),
		}
		returnURL := safeLocationsReturnURL(r.FormValue("return"))
		from := safeReturnPath(r.FormValue("from"))
		if err := validateURLDomain(r.Context(), loc.Internetsite); err != nil {
			title := i18n.T(r, "admin_edit")
			renderTemplate(w, tmpls.adminLocationEdit, tmplData(r, cfg, i18n, title, AdminLocationEditData{
				Location:  loc,
				ErrorKey:  "url_domain_not_found",
				ReturnURL: returnURL,
				From:      from,
			}))
			return
		}
		token := getSessionToken(r)
		if err := client.UpdateLocation(r.Context(), id, loc, token); err != nil {
			title := i18n.T(r, "admin_edit")
			se := adminSaveError(err)
			data := AdminLocationEditData{
				Location:    loc,
				ErrorKey:    se.Key,
				ErrorDetail: se.Detail,
				ErrorField:  se.Field, ErrorCode: se.Code,
				ErrorRef:  se.Ref,
				ReturnURL: returnURL,
				From:      from,
			}
			var conflictErr *LocationConflictError
			if errors.As(err, &conflictErr) {
				data.ErrorKey = ""
				data.ConflictID = conflictErr.ExistingID
				data.ConflictNearby = conflictErr.Reason == "geohash"
				if existing, gerr := client.GetLocation(r.Context(), conflictErr.ExistingID); gerr == nil {
					data.ConflictLocation = existing
				}
			}
			renderTemplate(w, tmpls.adminLocationEdit, tmplData(r, cfg, i18n, title, data))
			return
		}
		client.invalidateLocations()
		resolveDisputesOnSave(r, client, "locations", id)
		go notifyIndexNowPaths(cfg.publicBaseURL(), siteCfg.IndexNowKey(), []string{fmt.Sprintf("/location/%d", id)})
		flashRedirect(w, r, fmt.Sprintf("/admin/locations/%d/edit", id), flashToken(nil), FlashMsg{LocationSaved: true})
	}
}

func adminLocationDeleteHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		if err := client.DeleteLocation(r.Context(), id, getSessionToken(r)); err != nil {
			logging.Errorf("delete location %d: %v", id, err)
		}
		client.invalidateLocations()
		target := safeLocationsReturnURL(r.FormValue("return"))
		if p := safeReturnPath(target); p != "" {
			target = p
		} else {
			target = "/admin/locations"
		}
		http.Redirect(w, r, target, http.StatusSeeOther)
	}
}

// adminLocationMergeHandler merges two or more selected locations into one.
// The newest location (by created_at) is the base; missing fields are filled
// from the others. Events and org assignments are transferred; remaining
// locations are deleted.
func adminLocationMergeHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireAdmin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		ids := parseFormIDs(r.Form, "loc_ids")
		if len(ids) < 2 {
			http.Redirect(w, r, "/admin/locations", http.StatusSeeOther)
			return
		}
		ctx := r.Context()
		token := getSessionToken(r)

		var locs []Location
		for _, id := range ids {
			if loc, err := client.GetLocation(ctx, id); err == nil {
				locs = append(locs, loc)
			}
		}
		if len(locs) < 2 {
			http.Redirect(w, r, "/admin/locations", http.StatusSeeOther)
			return
		}

		// Survivor is always the location with the lowest ID so external
		// subscribers (iCal feeds, bookmarked URLs) keep their reference stable.
		sort.Slice(locs, func(i, j int) bool { return locs[i].ID < locs[j].ID })
		// Base keeps all its existing fields. Values from the other locations
		// only fill in fields that are blank on the base — never overwrite.
		base := locs[0]
		orgSet := make(map[int]bool)
		for _, oid := range base.OrganizationIDs {
			orgSet[oid] = true
		}
		aliasSet := make(map[string]bool)
		for _, a := range base.Aliases {
			aliasSet[a] = true
		}
		for _, l := range locs[1:] {
			if base.Location == "" {
				base.Location = l.Location
			}
			if base.ShortName == "" {
				base.ShortName = l.ShortName
			}
			if base.Address == "" {
				base.Address = l.Address
			}
			if base.Zipcode == "" {
				base.Zipcode = l.Zipcode
			}
			if base.Town == "" {
				base.Town = l.Town
			}
			if base.Country == "" {
				base.Country = l.Country
			}
			if base.CountryCode == "" {
				base.CountryCode = l.CountryCode
			}
			if base.Region == "" {
				base.Region = l.Region
			}
			if base.Latitude == nil {
				base.Latitude = l.Latitude
			}
			if base.Longitude == nil {
				base.Longitude = l.Longitude
			}
			if base.Internetsite == "" {
				base.Internetsite = l.Internetsite
			}
			if base.OsmID == nil {
				base.OsmID = l.OsmID
			}
			if base.OsmType == "" {
				base.OsmType = l.OsmType
			}
			if base.NotesMd == "" {
				base.NotesMd = l.NotesMd
			}
			if base.AccessibilityNote == "" {
				base.AccessibilityNote = l.AccessibilityNote
			}
			if base.Parking == "" {
				base.Parking = l.Parking
			}
			if base.FloorCondition == "" {
				base.FloorCondition = l.FloorCondition
			}
			// The dropped location's external links move to the survivor
			// (deleting it clears its own rows).
			base.Media = mergeMediaLists(base.Media, l.Media)
			// Attribute map: base value wins per key; only add keys base lacks.
			for k, v := range l.Attributes {
				if base.Attributes == nil {
					base.Attributes = make(map[string]bool)
				}
				if _, exists := base.Attributes[k]; !exists {
					base.Attributes[k] = v
				}
			}
			for _, oid := range l.OrganizationIDs {
				orgSet[oid] = true
			}
			// Collect old names as aliases so feed deduplication still works.
			if l.Location != base.Location {
				aliasSet[l.Location] = true
			}
			for _, a := range l.Aliases {
				aliasSet[a] = true
			}
		}
		base.OrganizationIDs = slices.Collect(maps.Keys(orgSet))
		mergedAliases := make([]string, 0, len(aliasSet))
		for a := range aliasSet {
			if a != base.Location {
				mergedAliases = append(mergedAliases, a)
			}
		}
		base.Aliases = mergedAliases

		// Update base location (applies merged fields + org assignments).
		if err := client.UpdateLocation(ctx, base.ID, base, token); err != nil {
			logging.Errorf("merge location: update base %d: %v", base.ID, err)
		}

		// Delete dropped locations. MergeLocation passes ?reassign_to=base.ID so
		// the API reassigns events and event_locations before deleting, satisfying
		// the FK constraint on events.location_id without touching the wrong DB.
		for _, l := range locs[1:] {
			if err := client.MergeLocation(ctx, l.ID, base.ID, token); err != nil {
				logging.Errorf("merge location: delete %d: %v", l.ID, err)
			}
		}

		client.invalidateLocations()
		client.invalidateEvents()
		// The two bulk-select-and-merge callers (admin_locations.html,
		// admin_locations_maintenance.html) stay on their own list page via
		// Referer, same as before -- they don't submit a return field. The
		// single-location edit page's conflict-banner merge form does submit
		// one, and must: its Referer is the edit URL for the location this
		// merge is about to delete, which would otherwise send the admin
		// straight back to editing a now-gone location.
		target := safeReferer(r, "/admin/locations")
		if ret := r.FormValue("return"); ret != "" {
			target = safeLocationsReturnURL(ret)
		}
		http.Redirect(w, r, target, http.StatusSeeOther)
	}
}

func adminLocationAssignOrgHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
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
		orgID, err := strconv.Atoi(r.FormValue("org_id"))
		if err != nil || orgID == 0 {
			http.Redirect(w, r, fmt.Sprintf("/admin/locations/%d/edit", id), http.StatusSeeOther)
			return
		}
		token := getSessionToken(r)
		if r.FormValue("action") == "remove" {
			if err := client.UnassignLocationOrg(r.Context(), id, orgID, token); err != nil {
				logging.Errorf("unassign org %d from location %d: %v", orgID, id, err)
			}
		} else {
			if err := client.BulkAssignLocationOrg(r.Context(), []int{id}, &orgID, token); err != nil {
				logging.Errorf("assign org %d to location %d: %v", orgID, id, err)
			}
		}
		http.Redirect(w, r, fmt.Sprintf("/admin/locations/%d/edit", id), http.StatusSeeOther)
	}
}

func adminLocationRoomCreateHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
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
		name := strings.TrimSpace(r.FormValue("name"))
		if name == "" {
			http.Redirect(w, r, fmt.Sprintf("/admin/locations/%d/edit", id), http.StatusSeeOther)
			return
		}
		floorCondition := r.FormValue("floor_condition")
		token := getSessionToken(r)
		capacity := parseFormOptionalInt(r.Form, "capacity")
		sizeSqm := parseFormOptionalInt(r.Form, "size_sqm")
		child, err := client.CreateLocationChild(r.Context(), id, name, floorCondition, capacity, sizeSqm, token)
		if err != nil {
			logging.Errorf("create child location under %d: %v", id, err)
		} else {
			// organization_ids: only sent by the "add as a room instead" action
			// on the create-conflict prompt (#1302) — a room has no org
			// checkboxes of its own on this quick-add form, so a plain "add
			// room" submit never carries this field.
			for _, idStr := range r.Form["organization_ids"] {
				if orgID, oerr := strconv.Atoi(idStr); oerr == nil && orgID > 0 {
					if aerr := client.BulkAssignLocationOrg(r.Context(), []int{child.ID}, &orgID, token); aerr != nil {
						logging.Errorf("assign org %d to new room %d: %v", orgID, child.ID, aerr)
					}
				}
			}
		}
		client.invalidateLocations()
		http.Redirect(w, r, fmt.Sprintf("/admin/locations/%d/edit", id), http.StatusSeeOther)
	}
}

// adminLocationConflictAssignOrgsHandler is POST /admin/locations/{id}/assign-orgs
// — one of the two resolution actions on the "location already exists"
// create-conflict prompt (#1302): assign every org the admin had checked on
// the abandoned new-location form to the existing location at {id} instead
// of creating a duplicate. Loops BulkAssignLocationOrg once per org since it
// bulk-assigns one org to many locations, not many orgs to one location.
func adminLocationConflictAssignOrgsHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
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
		token := getSessionToken(r)
		for _, idStr := range r.Form["organization_ids"] {
			if orgID, oerr := strconv.Atoi(idStr); oerr == nil && orgID > 0 {
				if aerr := client.BulkAssignLocationOrg(r.Context(), []int{id}, &orgID, token); aerr != nil {
					logging.Errorf("assign org %d to location %d: %v", orgID, id, aerr)
				}
			}
		}
		http.Redirect(w, r, fmt.Sprintf("/admin/locations/%d/edit", id), http.StatusSeeOther)
	}
}

// POST /admin/api/location/{id}/room/quick-create — inline room creation from
// the event form's room picker (#884), mirroring adminMusicianQuickCreateHandler.
func adminRoomQuickCreateHandler(client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		id, ok := intPathValueOrJSON400(w, r, "id", "invalid location id")
		if !ok {
			return
		}
		var req struct {
			Name string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Name) == "" {
			writeJSONError(w, r, http.StatusBadRequest, "invalid")
			return
		}
		child, err := client.CreateLocationChild(r.Context(), id, strings.TrimSpace(req.Name), "", nil, nil, getSessionToken(r))
		if err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "create failed")
			return
		}
		client.invalidateLocations()
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{"id": child.ID, "name": child.Location})
	}
}

// POST /admin/locations/{id}/rooms/{room_id}/quick-edit — auto-saves room
// attributes (floor, capacity, size, accessibility, kitchen/bar, no_street_shoes)
// from the building edit page's inline fast-edit row.
func adminRoomQuickEditHandler(client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		roomID, ok := intPathValueOrJSON400(w, r, "room_id", "bad room_id")
		if !ok {
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			writeJSONError(w, r, http.StatusBadRequest, "read error")
			return
		}
		var probe map[string]any
		if err := json.Unmarshal(body, &probe); err != nil {
			writeJSONError(w, r, http.StatusBadRequest, "invalid json")
			return
		}
		if err := client.PatchLocationAttrs(r.Context(), roomID, body, getSessionToken(r)); err != nil {
			logging.Errorf("room quick-edit %d: %v", roomID, err)
			writeJSONError(w, r, http.StatusBadGateway, "save failed")
			return
		}
		w.Write([]byte(`{"ok":true}`))
	}
}

func adminLocationRoomDeleteHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		locID, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		roomID, ok := intPathValueOr404(w, r, "room_id")
		if !ok {
			return
		}
		token := getSessionToken(r)
		if err := client.DeleteLocationChild(r.Context(), roomID, token); err != nil {
			logging.Errorf("delete room %d: %v", roomID, err)
		}
		client.invalidateLocations()
		http.Redirect(w, r, fmt.Sprintf("/admin/locations/%d/edit", locID), http.StatusSeeOther)
	}
}

// POST /admin/locations/{room_id}/plan-position — saves a room's dragged
// position on its building's site-plan image (#877). Called via fetch() from
// the drag-and-drop JS on the building's edit page, not a full page submit.
// adminLocationSitePlanUploadHandler is the AJAX proxy for site-plan image
// uploads (#878). The browser POSTs multipart/form-data directly here on file
// selection — decoupled from the main location form save so the slow AVIF
// re-encode doesn't stall the whole page.
//
// POST /admin/locations/{id}/site-plan
func adminLocationSitePlanUploadHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOrJSON400(w, r, "id", "invalid id")
		if !ok {
			return
		}
		// Extend deadline: AVIF re-encode can take 20-40 s.
		adminWriteDeadline(w)
		if err := parseMultipartWithLimit(w, r, maxEventImageMultipartSize); err != nil {
			writeJSONError(w, r, multipartErrStatus(err), "invalid multipart")
			return
		}
		file, header, ferr := r.FormFile("site_plan")
		if ferr != nil {
			writeJSONError(w, r, http.StatusBadRequest, "missing site_plan field")
			return
		}
		data, _ := io.ReadAll(file)
		file.Close()
		token := getSessionToken(r)
		if uerr := client.UploadLocationSitePlan(r.Context(), id, data, header.Filename, token); uerr != nil {
			logging.Errorf("upload location site plan %d: %v", id, uerr)
			// error_key (#1285) lets the JS show a specific, localized message
			// ("too large"/"wrong format") instead of the generic fallback it
			// already had; see imageUploadErrorKey for the classification.
			writeJSONResponse(w, http.StatusBadGateway, map[string]string{"error": "upload failed", "error_key": imageUploadErrorKey(uerr)})
			return
		}
		// Return the new URL so the JS can update the preview immediately.
		loc, lerr := client.GetLocation(r.Context(), id)
		if lerr != nil {
			w.Write([]byte(`{"ok":true}`))
			return
		}
		type resp struct {
			OK  bool   `json:"ok"`
			URL string `json:"url"`
		}
		b, _ := json.Marshal(resp{OK: true, URL: loc.SitePlanURL})
		w.Write(b)
	}
}

// adminLocationSitePlanDeleteHandler is the AJAX proxy that removes a
// location's site-plan image when the user clicks "Remove" (#878).
//
// POST /admin/locations/{id}/site-plan/delete
func adminLocationSitePlanDeleteHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOrJSON400(w, r, "id", "invalid id")
		if !ok {
			return
		}
		token := getSessionToken(r)
		if derr := client.DeleteLocationSitePlan(r.Context(), id, token); derr != nil {
			logging.Errorf("delete location site plan %d: %v", id, derr)
			writeJSONError(w, r, http.StatusBadGateway, "delete failed")
			return
		}
		w.Write([]byte(`{"ok":true}`))
	}
}

func adminLocationPlanPositionHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		roomID, ok := intPathValueOrJSON400(w, r, "id", "invalid id")
		if !ok {
			return
		}
		var req struct {
			X float64 `json:"x"`
			Y float64 `json:"y"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.X < 0 || req.X > 1 || req.Y < 0 || req.Y > 1 {
			writeJSONError(w, r, http.StatusBadRequest, "x/y must be between 0 and 1")
			return
		}
		token := getSessionToken(r)
		if err := client.UpdateLocationPlanPosition(r.Context(), roomID, req.X, req.Y, token); err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, err.Error())
			return
		}
		w.Write([]byte(`{"ok":true}`))
	}
}
