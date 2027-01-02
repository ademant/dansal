package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

type locationWrite struct {
	Location
	Media *[]MediaLink `json:"media,omitempty"`
	// AllowNearby: save despite another venue in the same geohash cell
	// (#2238). Write-only, from Location.AllowNearby.
	AllowNearby bool `json:"allow_nearby,omitempty"`
}

type Location struct {
	// AllowNearby is write-only (sent via locationWrite, never decoded from
	// the API): the admin chose "save anyway" on a geohash conflict (#2238).
	AllowNearby     bool            `json:"-"`
	ID              int             `json:"id"`
	Location        string          `json:"location"`
	ShortName       string          `json:"short_name,omitempty"`
	Address         string          `json:"address"`
	Zipcode         string          `json:"zipcode"`
	Town            string          `json:"town"`
	Country         string          `json:"country,omitempty"`
	CountryCode     string          `json:"country_code,omitempty"`
	Region          string          `json:"region,omitempty"`
	Latitude        *float64        `json:"latitude,omitempty"`
	Longitude       *float64        `json:"longitude,omitempty"`
	Internetsite    string          `json:"internetsite"`
	OsmID           *int64          `json:"osm_id,omitempty"`
	OsmType         string          `json:"osm_type,omitempty"`
	WikidataID      string          `json:"wikidata_id,omitempty"`
	MBPlaceID       string          `json:"mb_place_id,omitempty"`
	Geohash         string          `json:"geohash,omitempty"`
	CreatedAt       string          `json:"created_at"`
	OrganizationIDs []int           `json:"organization_ids,omitempty"`
	NotesMd         string          `json:"notes_md,omitempty"`
	Attributes      map[string]bool `json:"attributes,omitempty"`
	Parking         string          `json:"parking,omitempty"`
	FloorCondition  string          `json:"floor_condition,omitempty"`
	NoStreetShoes   bool            `json:"no_street_shoes,omitempty"`
	// AccessibilityNote (#2027) has no omitempty: UpdateLocation sends a
	// merge-patch, and an emptied note must reach the API to clear it.
	// ParentAccessibilityNote is the building's note on a room (read-only).
	AccessibilityNote       string   `json:"accessibility_note"`
	ParentAccessibilityNote string   `json:"parent_accessibility_note,omitempty"`
	Aliases                 []string `json:"aliases,omitempty"`
	UpdatedAt               int64    `json:"updated_at,omitempty"`
	UpdatedBy               string   `json:"updated_by,omitempty"`

	// A room is a child Location with ParentID set, inheriting
	// address/coordinates from its parent (#687) rather than copying them.
	ParentID        *int       `json:"parent_id,omitempty"`
	ParentName      string     `json:"parent_name,omitempty"`
	ParentShortName string     `json:"parent_short_name,omitempty"`
	Children        []Location `json:"children,omitempty"`

	// Capacity/size are informal, display-only hints (#875) — not inherited
	// from a parent since they describe the room itself, not the building.
	Capacity *int `json:"capacity,omitempty"`
	SizeSqm  *int `json:"size_sqm,omitempty"`

	// A room's position (0-1 percentage) on its building's site-plan image
	// (#877). SitePlanURL is set on the building itself when it has an
	// uploaded site-plan image.
	PlanX       *float64 `json:"plan_x,omitempty"`
	PlanY       *float64 `json:"plan_y,omitempty"`
	SitePlanURL string   `json:"site_plan_url,omitempty"`

	FutureEventCount int `json:"future_event_count,omitempty"`
	PastEventCount   int `json:"past_event_count,omitempty"`
	// Media is the external link list (#1361), read from the single-location
	// GET; see locationWrite for how writes send it.
	Media []MediaLink `json:"media,omitempty"`
}

// DisplayCountry/DisplayRegion resolve Country/Region through
// country_aliases/region_aliases (#1284) so every public page shows one
// normalized name regardless of which raw spelling ("Germany"/"Deutschland"/
// "de") got stored on this particular location. The raw Country/Region
// fields are left untouched — admin_location_edit.html reads them directly
// so admins still see/edit the actual stored text.
// PublicName is the venue's name for public texts (#2256): the short name,
// else the full name, and for a room "Room — Building".
func (l Location) PublicName() string {
	name := cmp.Or(l.ShortName, l.Location)
	if l.ParentID != nil {
		if parent := cmp.Or(l.ParentShortName, l.ParentName); parent != "" && name != "" && !strings.Contains(name, parent) {
			name += " — " + parent
		}
	}
	return name
}

// PublicLabel is PublicName plus the town, unless the name already holds it.
func (l Location) PublicLabel() string {
	name := l.PublicName()
	switch {
	case name == "":
		return l.Town
	case l.Town == "" || strings.Contains(strings.ToLower(name), strings.ToLower(l.Town)):
		return name
	}
	return name + ", " + l.Town
}

func (l Location) DisplayCountry() string {
	return canonicalCountry(l.Country)
}

func (l Location) DisplayRegion() string {
	return canonicalRegion(l.Region, l.CountryCode)
}

func (c *DansalClient) DeleteLocation(ctx context.Context, id int, token string) error {
	return c.deleteLocation(ctx, id, 0, token)
}

func (c *DansalClient) MergeLocation(ctx context.Context, dropID, targetID int, token string) error {
	return c.deleteLocation(ctx, dropID, targetID, token)
}

// VenueCandidate / VenueCheck mirror GET /api/v1/events/{id}/venue-check
// (#2204): is the event's venue new from its suggestion, and which existing
// venues it may be.
type VenueCandidate struct {
	ID        int    `json:"id"`
	Name      string `json:"name"`
	Town      string `json:"town,omitempty"`
	Address   string `json:"address,omitempty"`
	DistanceM *int   `json:"distance_m,omitempty"`
	Match     string `json:"match"`
}

// Dist is DistanceM for templates (0 when unknown).
func (c VenueCandidate) Dist() int {
	if c.DistanceM == nil {
		return 0
	}
	return *c.DistanceM
}

type VenueCheck struct {
	NewVenue   bool             `json:"new_venue"`
	Location   *VenueCandidate  `json:"location,omitempty"`
	Candidates []VenueCandidate `json:"candidates"`
}

// GetVenueCheck asks for the venue check; q, lat, lon (may be empty) search
// instead of the new venue's own name and position.
func (c *DansalClient) GetVenueCheck(ctx context.Context, eventID int, q, lat, lon, token string) (VenueCheck, error) {
	v := url.Values{}
	if q != "" {
		v.Set("q", q)
	}
	if lat != "" && lon != "" {
		v.Set("lat", lat)
		v.Set("lon", lon)
	}
	path := fmt.Sprintf("/api/v1/events/%d/venue-check", eventID)
	if len(v) > 0 {
		path += "?" + v.Encode()
	}
	var out VenueCheck
	err := c.do(ctx, http.MethodGet, path, token, nil, &out)
	return out, err
}

// ResolveVenueCheck uses an existing venue instead of the suggested new one
// (useID > 0; the new row is merged into it) or keeps the new one (useID 0).
func (c *DansalClient) ResolveVenueCheck(ctx context.Context, eventID, useID int, token string) error {
	body := []byte(`{"keep":true}`)
	if useID > 0 {
		body = []byte(fmt.Sprintf(`{"use_location_id":%d}`, useID))
	}
	if err := c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/events/%d/venue-check", eventID), token, body, nil); err != nil {
		return err
	}
	c.invalidateLocations()
	return nil
}

func (c *DansalClient) deleteLocation(ctx context.Context, id, reassignTo int, token string) error {
	path := fmt.Sprintf("/api/v1/locations/%d", id)
	if reassignTo != 0 {
		path += fmt.Sprintf("?reassign_to=%d", reassignTo)
	}
	if err := c.do(ctx, http.MethodDelete, path, token, nil, nil, http.StatusNoContent); err != nil {
		return err
	}
	c.invalidateLocations()
	return nil
}

func (c *DansalClient) UploadLocationSitePlan(ctx context.Context, id int, data []byte, filename, token string) error {
	if err := c.uploadAvatar(ctx, fmt.Sprintf("/api/v1/locations/%d/site-plan", id), data, filename, token); err != nil {
		return err
	}
	c.invalidateLocations()
	return nil
}

func (c *DansalClient) DeleteLocationSitePlan(ctx context.Context, id int, token string) error {
	if err := c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/locations/%d/site-plan", id), token, nil, nil, http.StatusNoContent); err != nil {
		return err
	}
	c.invalidateLocations()
	return nil
}

// UpdateLocationPlanPosition saves a room's position (0-1 percentage) on its
// building's site-plan image (#877). Marshals its own minimal body rather
// than going through UpdateLocation, which marshals the full Location struct
// — most of its string fields lack omitempty, so a sparse Location{PlanX,
// PlanY} literal would still serialize other fields as "" and merge-patch
// them over the room's real values (#880).
func (c *DansalClient) UpdateLocationPlanPosition(ctx context.Context, id int, x, y float64, token string) error {
	body, _ := json.Marshal(struct {
		PlanX *float64 `json:"plan_x"`
		PlanY *float64 `json:"plan_y"`
	}{PlanX: &x, PlanY: &y})
	if err := c.doMergePatch(ctx, fmt.Sprintf("/api/v1/locations/%d", id), token, body, nil); err != nil {
		return err
	}
	c.invalidateLocations()
	return nil
}

func (c *DansalClient) GetLocations(ctx context.Context) ([]Location, error) {
	return cachedList(ctx, c, &c.locationsCache, locationsTTL, "/api/v1/locations", true)
}

// GetLocationsWithEventCounts fetches all locations with future/past event
// counts; used by the /embed/locations map.
func (c *DansalClient) GetLocationsWithEventCounts(ctx context.Context) ([]Location, error) {
	return pageAll("/api/v1/locations?with_event_counts=true", func(u string, out *[]Location) error {
		return c.get(ctx, u, out)
	})
}

func (c *DansalClient) GetLocationEventCounts(ctx context.Context, token string) (map[int]int, error) {
	var counts map[int]int
	return counts, c.do(ctx, http.MethodGet, "/api/v1/locations/event-counts", token, nil, &counts)
}

func (c *DansalClient) GetLocation(ctx context.Context, id int) (Location, error) {
	var loc Location
	if err := c.get(ctx, fmt.Sprintf("/api/v1/locations/%d", id), &loc); err != nil {
		return Location{}, err
	}
	return loc, nil
}

// LocationConflictError is returned by CreateLocation when the API responds
// 409 because a location with the same OSM place already exists.
type LocationConflictError struct {
	ExistingID int
	// Reason is the API's: "geohash" (another venue within ~150 m, may be
	// saved anyway with AllowNearby, #2238) or "osm" (same OSM place).
	Reason string
}

func (e *LocationConflictError) Error() string {
	return fmt.Sprintf("location already exists (id %d)", e.ExistingID)
}

func (c *DansalClient) CreateLocation(ctx context.Context, loc Location, token string) (Location, error) {
	body, _ := json.Marshal(locationWrite{Location: loc, Media: mediaPtr(loc.Media), AllowNearby: loc.AllowNearby})
	resp, err := c.authed(ctx, http.MethodPost, "/api/v1/locations", token, body)
	if err != nil {
		return Location{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden {
		return Location{}, fmt.Errorf("forbidden")
	}
	if resp.StatusCode == http.StatusConflict {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxAPIErrorBody))
		var body struct {
			ExistingID int    `json:"existing_id"`
			Reason     string `json:"reason"`
		}
		json.Unmarshal(b, &body)
		return Location{}, &LocationConflictError{ExistingID: body.ExistingID, Reason: body.Reason}
	}
	if resp.StatusCode != http.StatusCreated {
		return Location{}, apiErr(resp)
	}
	var results []struct {
		Location Location `json:"location"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&results); err != nil || len(results) == 0 {
		return Location{}, fmt.Errorf("unexpected response from create location")
	}
	c.invalidateLocations()
	return results[0].Location, nil
}

// locationPatchBody is UpdateLocation's merge-patch body. The API merges
// `attributes` key by key since #2103, so a full write of a known attribute
// map must send null for every known attribute it leaves out -- otherwise
// clearing one back to "not specified" would be ignored. A nil map (caller
// has no attribute information) is omitted and leaves the stored ones alone.
func locationPatchBody(loc Location) []byte {
	body, _ := json.Marshal(locationWrite{Location: loc, Media: mediaPtr(loc.Media), AllowNearby: loc.AllowNearby})
	if loc.Attributes == nil {
		return body
	}
	attrs := make(map[string]*bool, len(locAttrKeys)+len(loc.Attributes))
	for _, k := range locAttrKeys {
		attrs[k] = nil
	}
	for k, v := range loc.Attributes {
		attrs[k] = &v
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil {
		return body
	}
	m["attributes"], _ = json.Marshal(attrs)
	out, _ := json.Marshal(m)
	return out
}

func (c *DansalClient) UpdateLocation(ctx context.Context, id int, loc Location, token string) error {
	body := locationPatchBody(loc)
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, fmt.Sprintf("%s/api/v1/locations/%d", c.BaseURL, id), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/merge-patch+json")
	req.Header.Set("Authorization", "Bearer "+token)
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("forbidden")
	}
	if resp.StatusCode == http.StatusConflict {
		// #1302: same shape as CreateLocation's 409 — an OSM-ID or (since
		// #1302) geohash collision with a different location. Previously
		// unhandled here, so adminLocationSaveHandler's ConflictID/merge UI
		// was silently unreachable from the edit form; only create hit it.
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxAPIErrorBody))
		var body struct {
			ExistingID int    `json:"existing_id"`
			Reason     string `json:"reason"`
		}
		json.Unmarshal(b, &body)
		return &LocationConflictError{ExistingID: body.ExistingID, Reason: body.Reason}
	}
	if resp.StatusCode != http.StatusOK {
		return apiErr(resp)
	}
	c.invalidateLocations()
	return nil
}

// PatchLocationAttrs sends a raw JSON merge-patch to PATCH /api/v1/locations/{id}.
// body must be valid JSON; only the fields it contains are updated.
func (c *DansalClient) PatchLocationAttrs(ctx context.Context, id int, body []byte, token string) error {
	if err := c.doMergePatch(ctx, fmt.Sprintf("/api/v1/locations/%d", id), token, body, nil); err != nil {
		return err
	}
	c.invalidateLocations()
	return nil
}

func (c *DansalClient) GetLocationChildren(ctx context.Context, locationID int) ([]Location, error) {
	var children []Location
	if err := c.get(ctx, fmt.Sprintf("/api/v1/locations/%d/children", locationID), &children); err != nil {
		return nil, err
	}
	return children, nil
}

func (c *DansalClient) CreateLocationChild(ctx context.Context, locationID int, name, floorCondition string, capacity, sizeSqm *int, token string) (Location, error) {
	body, _ := json.Marshal(map[string]any{"name": name, "floor_condition": floorCondition, "capacity": capacity, "size_sqm": sizeSqm})
	var child Location
	return child, c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/locations/%d/children", locationID), token, body, &child, http.StatusCreated)
}

// DeleteLocationChild removes a child location — a room is just a location,
// so this is the same DELETE /api/v1/locations/{id} endpoint used everywhere else.
func (c *DansalClient) DeleteLocationChild(ctx context.Context, childID int, token string) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/locations/%d", childID), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) UnassignLocationOrg(ctx context.Context, locationID, orgID int, token string) error {
	if err := c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/locations/%d/organizations/%d", locationID, orgID), token, nil, nil, http.StatusNoContent); err != nil {
		return err
	}
	c.invalidateLocations()
	return nil
}

func (c *DansalClient) BulkAssignLocationOrg(ctx context.Context, ids []int, orgID *int, token string) error {
	body, _ := json.Marshal(map[string]any{"ids": ids, "organization_id": orgID})
	if err := c.do(ctx, http.MethodPost, "/api/v1/locations/bulk-assign-org", token, body, nil, http.StatusNoContent); err != nil {
		return err
	}
	c.invalidateLocations()
	return nil
}
