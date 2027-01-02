package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// feedSuggestErrorI18nKeys maps a writeErrorCode value (cmd/dansal's
// fetchurl_suggest.go) to the i18n key that explains it to an anonymous
// submitter (#1376) — apiErrUserMessageT prefers this over the API's raw
// English Message when a code is present and mapped.
var feedSuggestErrorI18nKeys = map[string]string{
	"no_machine_readable_events": "fetch_suggest_error_no_machine_events",
	"no_events_in_feed":          "fetch_suggest_error_no_events",
}

type Event struct {
	ID                 int             `json:"id"`
	Title              string          `json:"title"`
	Description        string          `json:"description"`
	StartTime          string          `json:"start_time"`
	EndTime            string          `json:"end_time"`
	HasBall            bool            `json:"has_ball"`
	HasWorkshop        bool            `json:"has_workshop"`
	HasFestival        bool            `json:"has_festival"`
	WorkshopDifficulty string          `json:"workshop_difficulty,omitempty"`
	IsCancelled        bool            `json:"is_cancelled"`
	NoLiveMusic        bool            `json:"no_live_music,omitempty"`
	Tags               []string        `json:"tags"`
	IsPublished        bool            `json:"is_published"`
	ShortCode          string          `json:"short_code"`
	URL                string          `json:"url,omitempty"`
	ImageURL           string          `json:"image_url,omitempty"`
	ImageAIGenerated   bool            `json:"image_ai_generated,omitempty"`
	OrganizationID     *int            `json:"organization_id,omitempty"`
	LocationID         *int            `json:"location_id,omitempty"`
	Location           *Location       `json:"location,omitempty"`
	Attributes         map[string]bool `json:"attributes,omitempty"`
	FloorCondition     string          `json:"floor_condition,omitempty"`
	// AttendanceMode (#2044): "offline" (in person), "online" or "mixed"
	// (hybrid); OnlineURL is the stream/meeting link for online and mixed.
	AttendanceMode string `json:"attendance_mode,omitempty"`
	OnlineURL      string `json:"online_url,omitempty"`
	// ImportRejected (#2026): an admin rejected this imported event.
	ImportRejected bool `json:"import_rejected,omitempty"`
	// SourceMissing (#2028): missing from two runs of its fetch source.
	SourceMissing bool `json:"source_missing,omitempty"`
	// RemoteImageURL/Alt (#2034): an approved fediverse photo, shown where
	// ImageURL is empty. Absolute, remote — never append ?w=/?format=.
	RemoteImageURL       string           `json:"remote_image_url,omitempty"`
	RemoteImageAlt       string           `json:"remote_image_alt,omitempty"`
	RemoteImageSource    string           `json:"remote_image_source,omitempty"`
	ContactName          string           `json:"contact_name,omitempty"`
	ContactEmail         string           `json:"contact_email,omitempty"`
	BookingURL           string           `json:"booking_url,omitempty"`
	Availability         string           `json:"availability,omitempty"`
	TicketsTotal         int              `json:"tickets_total,omitempty"`
	BookingEnabled       bool             `json:"booking_enabled,omitempty"`
	ReservationRequested bool             `json:"reservation_requested,omitempty"`
	Food                 string           `json:"food,omitempty"`
	Drink                string           `json:"drink,omitempty"`
	Pricing              *Pricing         `json:"pricing,omitempty"`
	Locations            []Location       `json:"locations,omitempty"`
	Musicians            []Musician       `json:"musicians,omitempty"`
	Instructors          []Instructor     `json:"instructors,omitempty"`
	DanceNames           []string         `json:"dance_names,omitempty"`
	Timetable            []TimetableEntry `json:"timetable,omitempty"`
	TimetableTracks      []TimetableTrack `json:"timetable_tracks,omitempty"`
	// TimetableRoomOrder (#1278) persists the admin timetable editor's
	// room-column drag order (#1237) — a list of location IDs in display
	// order. Empty means no custom order saved yet.
	TimetableRoomOrder []int `json:"timetable_room_order,omitempty"`
	// BoardUpdatedAt (#1279): newest created_at across this event's visible
	// board posts/images, set only by the single-event GET. See
	// eventHandler's conditional-GET check in frontend.go.
	BoardUpdatedAt string `json:"board_updated_at,omitempty"`
	// MatrixRoomURL (#2136): the event's public board room on Matrix.
	MatrixChat    bool   `json:"matrix_chat,omitempty"` // #2159
	MatrixRoomURL string `json:"matrix_room_url,omitempty"`
	// BoardCounts (#1716) and BoardLatestAt (#1722) — see cmd/dansal's doc
	// comments. BoardCounts is "0,0,0,0" when none (omitempty → absent in JSON).
	BoardCounts            string `json:"board_counts,omitempty"`
	BoardLatestAt          int64  `json:"board_latest_at,omitempty"`
	CreatedAt              string `json:"created_at"`
	Source                 string `json:"source,omitempty"`
	SourceURL              string `json:"source_url,omitempty"`
	ChangedAt              string `json:"changed_at,omitempty"`
	ChangedBy              string `json:"changed_by,omitempty"`
	FetchSourceID          int    `json:"fetch_source_id,omitempty"`
	Editable               bool   `json:"editable,omitempty"`
	Cancelable             bool   `json:"cancelable,omitempty"`
	Deletable              bool   `json:"deletable,omitempty"`
	CreatedByID            *int   `json:"created_by_id,omitempty"`
	SeriesID               *int   `json:"series_id,omitempty"`
	SeriesImageURL         string `json:"series_image_url,omitempty"`
	SeriesImageAIGenerated bool   `json:"series_image_ai_generated,omitempty"`
	// SeriesCadence (#1185) mirrors event_series.cadence for this event's
	// series — see cmd/dansal's Event.SeriesCadence doc comment.
	SeriesCadence string `json:"series_cadence,omitempty"`
	// SourceAttribution/SourceLicence/SourceTermsURL (#1485) mirror
	// cmd/dansal's Event fields of the same name — see its doc comment.
	SourceAttribution string `json:"source_attribution,omitempty"`
	SourceLicence     string `json:"source_licence,omitempty"`
	SourceTermsURL    string `json:"source_terms_url,omitempty"`
	// SourceSyncedAt (#2151): when the import source was last fetched. With
	// SourceURL (declared above: the page to check an imported event on) and
	// SourceAttribution, always set for imported events by the API
	// (applySourceCredit).
	SourceSyncedAt         string `json:"source_synced_at,omitempty"`
	NeedsDuplicateReview   bool   `json:"needs_duplicate_review,omitempty"`
	VenueUnchecked         bool   `json:"venue_unchecked,omitempty"` // #2204, #2221
	DuplicateOfID          *int   `json:"duplicate_of_id,omitempty"`
	SuggestionGroupID      *int   `json:"suggestion_group_id,omitempty"` // #2383
	PreviousStartTime      string `json:"previous_start_time,omitempty"`
	SuggesterEmail         string `json:"suggester_email,omitempty"`
	SuggesterName          string `json:"suggester_name,omitempty"`
	PendingEditJSON        string `json:"pending_edit_json,omitempty"`
	PendingEditSubmittedAt string `json:"pending_edit_submitted_at,omitempty"`
	EmailVerified          bool   `json:"email_verified"`
	// federated (#2042): built from a federated_events row; its ID is not an
	// event of ours (no banner, no organizer).
	federated bool
}

// City is a town with geo-tagged venues and upcoming events (#965).
type City struct {
	Town           string   `json:"town"`
	Slug           string   `json:"slug"`
	LocationCount  int      `json:"location_count"`
	EventCount     int      `json:"event_count"` // future published events
	Latitude       *float64 `json:"latitude,omitempty"`
	Longitude      *float64 `json:"longitude,omitempty"`
	NextEventID    int      `json:"next_event_id,omitempty"`
	NextEventTitle string   `json:"next_event_title,omitempty"`
	NextEventStart string   `json:"next_event_start,omitempty"`
	// OrgCount and SingleOrgID mirror the API (#1588): SingleOrgID is set only
	// when exactly one organisation has a location in the town. It is legacy:
	// OrgIDs (#1891) carries the same information (#1915).
	OrgCount    int   `json:"org_count"`
	SingleOrgID *int  `json:"single_org_id,omitempty"`
	OrgIDs      []int `json:"org_ids,omitempty"` // #1891
}

type TimetableEntry struct {
	ID             int    `json:"id"`
	StartTime      string `json:"start_time"`
	EndTime        string `json:"end_time"`
	Title          string `json:"title"`
	Description    string `json:"description,omitempty"`
	Room           string `json:"room,omitempty"`
	EntryType      string `json:"entry_type,omitempty"`
	EntryDate      string `json:"entry_date,omitempty"`
	LocationID     *int   `json:"location_id,omitempty"`
	LocationName   string `json:"location_name,omitempty"`
	MusicianID     *int   `json:"musician_id,omitempty"`
	MusicianName   string `json:"musician_name,omitempty"`
	InstructorID   *int   `json:"instructor_id,omitempty"`
	InstructorName string `json:"instructor_name,omitempty"`
	// Difficulty (#1232): "", "beginner", "advanced", or "profi" — same enum
	// as Event.WorkshopDifficulty, but scoped to this one timetable slot.
	Difficulty string `json:"difficulty,omitempty"`
}

// TimetablePanel is one timetable entry positioned within a TimetableGrid
// column, in pixels relative to the grid's shared time axis (#887). Lane/
// TotalLanes side-by-side overlapping entries within the column, mirroring
// admin_timetable.html's assignLanes() JS (#888).
type TimetablePanel struct {
	Entry      TimetableEntry
	TopPx      float64
	HeightPx   float64
	Lane       int
	TotalLanes int
	// LeftPct/WidthPct (0-100) subdivide the column when TotalLanes > 1;
	// meaningless (and ignored by the template) when TotalLanes == 1.
	LeftPct  float64
	WidthPct float64
}

// TimetableGridColumn is one room's positioned entries, for the multi-room
// calendar grid layout on /event/{id} (#886, #887; see timetableGrid in
// frontend.go). IsOther marks the shared fallback column for entries with
// neither a LocationID nor a free-text Room.
type TimetableGridColumn struct {
	Label   string
	IsOther bool
	Panels  []TimetablePanel
}

// TimetableGridMark is one hour/half-hour gridline on the shared time axis.
type TimetableGridMark struct {
	Label string
	TopPx float64
}

// TimetableGrid is the full computed layout for the multi-room timetable
// calendar grid: columns of positioned panels, sharing one time axis whose
// range only spans the timetable's own earliest start to latest end (#887).
type TimetableGrid struct {
	Columns  []TimetableGridColumn
	Marks    []TimetableGridMark
	HeightPx float64
}

type Pricing struct {
	Type     string  `json:"type"`
	Amount   float64 `json:"amount,omitempty"`
	Currency string  `json:"currency,omitempty"`
	Prices   []Price `json:"prices,omitempty"`
}

type Price struct {
	Label  string  `json:"label"`
	Amount float64 `json:"amount"`
}

// TimetableHistoryEntry is one journal row (#1176): a full snapshot of an
// event's timetable right after one save. ChangedAt is always shown;
// ChangedBy follows the same privacy split as Event.ChangedAt/ChangedBy
// (event.html's "Last update" block) — the API always returns it, the
// template only displays it to a logged-in viewer.
type TimetableHistoryEntry struct {
	ID        int              `json:"id"`
	EventID   int              `json:"event_id"`
	ChangedAt string           `json:"changed_at"`
	ChangedBy string           `json:"changed_by,omitempty"`
	Snapshot  []TimetableEntry `json:"snapshot"`
}

// TimetableTrack is one entry-type option in an event's timetable editor
// (#1174): a slug used by TimetableEntry.EntryType, a display name, and a
// CSS color. The API always returns an effective (non-empty) list — the
// default 8-slug palette when the event has no custom tracks of its own.
type TimetableTrack struct {
	Slug  string `json:"slug"`
	Name  string `json:"name"`
	Color string `json:"color"`
}

// bulkSetEvents posts a bulk event-mutation payload and invalidates the shared
// events cache on success. The API answers 204 or 200 for all three variants.
func (c *DansalClient) bulkSetEvents(ctx context.Context, path string, payload map[string]any, token string) error {
	body, _ := json.Marshal(payload)
	if err := c.do(ctx, http.MethodPost, path, token, body, nil, http.StatusNoContent, http.StatusOK); err != nil {
		return err
	}
	c.invalidateEvents()
	return nil
}

func (c *DansalClient) BulkSetEventLocation(ctx context.Context, ids []int, locationID int, token string) error {
	return c.bulkSetEvents(ctx, "/api/v1/events/bulk-set-location", map[string]any{"ids": ids, "location_id": locationID}, token)
}

func (c *DansalClient) BulkSetEventTime(ctx context.Context, ids []int, startTime, endTime, token string) error {
	return c.bulkSetEvents(ctx, "/api/v1/events/bulk-set-time", map[string]any{"ids": ids, "start_time": startTime, "end_time": endTime}, token)
}

func (c *DansalClient) BulkSetEventAttributes(ctx context.Context, payload map[string]any, token string) error {
	return c.bulkSetEvents(ctx, "/api/v1/events/bulk-set-attributes", payload, token)
}

// BulkEventConflicts asks which events a bulk attribute change would clash on
// ("no live music" together with musicians). The API writes nothing (#1612).
func (c *DansalClient) BulkEventConflicts(ctx context.Context, payload map[string]any, token string) ([]int, error) {
	p := make(map[string]any, len(payload)+1)
	for k, v := range payload {
		p[k] = v
	}
	p["dry_run"] = true
	var out struct {
		Conflicts []int `json:"conflicts"`
	}
	body, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	if err := c.do(ctx, http.MethodPost, "/api/v1/events/bulk-set-attributes", token, body, &out); err != nil {
		return nil, err
	}
	return out.Conflicts, nil
}

// getAllEventsPaged fetches all events matching baseURL by paging through
// limit=1000 chunks until a short page, preventing the default 100-row API
// cap from silently truncating large result sets (#1719).
func (c *DansalClient) getAllEventsPaged(ctx context.Context, baseURL string) ([]Event, error) {
	return pageAll(baseURL, func(u string, out *[]Event) error {
		return c.get(ctx, u, out)
	})
}

// GetAllEvents fetches all published events including past ones; used by the
// sitemap. Pages through the API to avoid the 100-row default cap (#1719).
func (c *DansalClient) GetAllEvents(ctx context.Context) ([]Event, error) {
	return c.getAllEventsPaged(ctx, "/api/v1/events?is_published=true&include_past=true")
}

// EventFilter is a typed builder for the /api/v1/events query string. Public
// handlers set fields instead of hand-rolling url.Values with strconv.FormatInt
// (#1038); zero-valued fields are omitted from the encoded query.
type EventFilter struct {
	IsPublished     bool
	IncludePast     bool
	EndTimeAfter    int64 // unix seconds — events that haven't already ended before this
	StartTimeAfter  int64 // unix seconds
	StartTimeBefore int64 // unix seconds
	Limit           int
	Offset          int
	Town            string
	Tag             string
	Title           string // substring match on the event title (API LIKE)
	DanceID         int    // events of this dance style (#2230)
	Order           string // "desc" = newest first (past lists)
}

// Values encodes the filter as API query parameters.
func (f EventFilter) Values() url.Values {
	q := url.Values{}
	if f.IsPublished {
		q.Set("is_published", "true")
	}
	if f.IncludePast {
		q.Set("include_past", "true")
	}
	if f.EndTimeAfter != 0 {
		q.Set("end_time_after", strconv.FormatInt(f.EndTimeAfter, 10))
	}
	if f.StartTimeAfter != 0 {
		q.Set("start_time_after", strconv.FormatInt(f.StartTimeAfter, 10))
	}
	if f.StartTimeBefore != 0 {
		q.Set("start_time_before", strconv.FormatInt(f.StartTimeBefore, 10))
	}
	if f.Limit > 0 {
		q.Set("limit", strconv.Itoa(f.Limit))
	}
	if f.Offset > 0 {
		q.Set("offset", strconv.Itoa(f.Offset))
	}
	if f.Town != "" {
		q.Set("town", f.Town)
	}
	if f.Tag != "" {
		q.Set("tag", f.Tag)
	}
	if f.Title != "" {
		q.Set("title", f.Title)
	}
	if f.DanceID > 0 {
		q.Set("dance_id", strconv.Itoa(f.DanceID))
	}
	if f.Order != "" {
		q.Set("order", f.Order)
	}
	return q
}

// GetEventsFiltered fetches published events from /api/v1/events with arbitrary
// additional query parameters (e.g. start_time_after/before, tag, include_past).
func (c *DansalClient) GetEventsFiltered(ctx context.Context, params url.Values) ([]Event, error) {
	var events []Event
	return events, c.get(ctx, "/api/v1/events?"+params.Encode(), &events)
}

// GetEventsFilteredWithTotal is GetEventsFiltered plus the server's X-Total-Count
// header, so callers (e.g. /search) can tell whether the result was truncated by
// the limit param without guessing from len(events) alone.
func (c *DansalClient) GetEventsFilteredWithTotal(ctx context.Context, params url.Values) ([]Event, int, error) {
	var events []Event
	total, err := c.getWithTotal(ctx, "/api/v1/events?"+params.Encode(), &events)
	return events, total, err
}

// EventPlaceFacet is one row of GET /api/v1/events/facets (#2363).
type EventPlaceFacet struct {
	CountryCode string `json:"country_code"`
	Country     string `json:"country"`
	Region      string `json:"region"`
	Town        string `json:"town"`
	Count       int    `json:"count"`
}

// GetEventFacets returns the event counts per country/region/town for the
// list filters in params (#2363).
func (c *DansalClient) GetEventFacets(ctx context.Context, params url.Values) ([]EventPlaceFacet, error) {
	var out []EventPlaceFacet
	return out, c.get(ctx, "/api/v1/events/facets?"+params.Encode(), &out)
}

func (c *DansalClient) GetEventsByLocation(ctx context.Context, locationID int) ([]Event, error) {
	var events []Event
	return events, c.get(ctx, fmt.Sprintf("/api/v1/events?location_id=%d&with_musicians=true", locationID), &events)
}

// GetPastEventsByLocationWithTotal fetches the most recent limit past
// (already-ended) events at a location, newest first, plus the total number
// of past events ever held there via X-Total-Count (#1437's venue page past-
// events section, and its optional "N events here" trust-signal count).
// Requires the API's ?order=desc support (#1437).
func (c *DansalClient) GetPastEventsByLocationWithTotal(ctx context.Context, locationID, limit int) ([]Event, int, error) {
	var events []Event
	total, err := c.getWithTotal(ctx, fmt.Sprintf(
		"/api/v1/events?location_id=%d&include_past=true&end_time_before=%d&order=desc&limit=%d",
		locationID, time.Now().Unix(), limit,
	), &events)
	return events, total, err
}

// GetPastEventsByTownWithTotal is GetPastEventsByLocationWithTotal's town
// equivalent, for /city/{slug} hub pages with no upcoming events (#1506).
func (c *DansalClient) GetPastEventsByTownWithTotal(ctx context.Context, town string, limit int) ([]Event, int, error) {
	var events []Event
	total, err := c.getWithTotal(ctx, fmt.Sprintf(
		"/api/v1/events?town=%s&include_past=true&end_time_before=%d&order=desc&limit=%d",
		url.QueryEscape(town), time.Now().Unix(), limit,
	), &events)
	return events, total, err
}

// NearbyCounts is the /api/v1/events/nearby-counts response (#1436): how
// many published events fall within each of RadiiKm, cumulatively, around a
// point in a given date range.
type NearbyCounts struct {
	RadiiKm []int          `json:"radii_km"`
	Counts  map[string]int `json:"counts"`
}

// GetNearbyCounts calls the nearby-counts endpoint for a venue page's "no
// upcoming events here, but N within X km" fallback (#1436). from/to are
// ISO dates (YYYY-MM-DD).
func (c *DansalClient) GetNearbyCounts(ctx context.Context, lat, lon float64, from, to string) (NearbyCounts, error) {
	var out NearbyCounts
	err := c.get(ctx, fmt.Sprintf(
		"/api/v1/events/nearby-counts?lat=%s&lon=%s&from=%s&to=%s",
		strconv.FormatFloat(lat, 'f', -1, 64), strconv.FormatFloat(lon, 'f', -1, 64), from, to,
	), &out)
	return out, err
}

// GetUpcomingEventCount reports how many published, not-yet-ended events
// match filterQuery (already a raw, URL-encoded query string, e.g.
// "organization_id=5" or "location_id=3,7") — the past-event page's "N
// upcoming events by this organiser/venue" hint (#1469). limit=1 keeps the
// response to a single event body; the count itself comes from
// X-Total-Count, which the API computes via a separate COUNT(*) unaffected
// by limit.
func (c *DansalClient) GetUpcomingEventCount(ctx context.Context, filterQuery string) (int, error) {
	_, total, err := c.GetNextEvent(ctx, filterQuery)
	return total, err
}

// GetNextEvent is GetUpcomingEventCount plus the soonest of those events
// (the API lists upcoming events by start time) — nil when there is none
// (#2228: the "next date" box on a past event's page).
func (c *DansalClient) GetNextEvent(ctx context.Context, filterQuery string) (*Event, int, error) {
	var events []Event
	total, err := c.getWithTotal(ctx, "/api/v1/events?"+filterQuery+"&is_published=true&limit=1", &events)
	if err != nil || len(events) == 0 {
		return nil, total, err
	}
	return &events[0], total, nil
}

func (c *DansalClient) GetEventsBySeries(ctx context.Context, seriesID int) ([]Event, error) {
	var events []Event
	return events, c.get(ctx, fmt.Sprintf("/api/v1/events?series_id=%d&include_past=true&include_cancelled=true", seriesID), &events)
}

func (c *DansalClient) GetEvents(ctx context.Context, after string) ([]Event, error) {
	if after != "" {
		var events []Event
		if err := c.get(ctx, "/api/v1/events?is_published=true&start_time_after="+after, &events); err != nil {
			return nil, err
		}
		return events, nil
	}
	// The after=="" path goes through cached: fresh TTL is served from memory,
	// stale values are kept on transient fetch errors, and the fetch itself
	// uses a conditional GET so an unchanged server state costs no payload.
	return cachedSlice(ctx, &c.mu, &c.eventsCache, eventsTTL, func(ctx context.Context) ([]Event, error) {
		c.mu.Lock()
		cachedETag := c.eventsCache.etag
		c.mu.Unlock()

		var events []Event
		newETag, notModified, hdr, err := c.getConditional(ctx, "/api/v1/events?is_published=true", cachedETag, &events)
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		if notModified {
			// cached() stores the value back with a fresh fetchedAt below,
			// which is exactly the TTL extension we want.
			c.eventsCache.etag = newETag
			events = c.eventsCache.val
		} else {
			c.eventsCache.etag = newETag
			// An unchanged ETag means the total is unchanged too; only update on
			// a real refetch.
			if total, err := strconv.Atoi(hdr.Get("X-Total-Count")); err == nil {
				c.eventsTotal = total
			}
		}
		c.mu.Unlock()
		return events, nil
	})
}

// EventsTotal returns the total number of future published events server-side,
// as of the last GetEvents(ctx, "") call. Call GetEvents first to populate it.
func (c *DansalClient) EventsTotal() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.eventsTotal
}

// EventsETag returns the conditional-GET ETag backing the last GetEvents(ctx,
// "") call, for reuse as the index page's own ETag (#1129). Call GetEvents
// first to populate it.
func (c *DansalClient) EventsETag() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.eventsCache.etag
}

// RefreshEventsTotal re-syncs the shared events total with the server. It goes
// through GetEvents(ctx, "")'s cached conditional-GET path, so it is free
// (in-memory) while the events cache is fresh and costs at most one 304
// round-trip per TTL window — never a full payload on an unchanged server.
// Paging endpoints call it so their totals don't drift from page-load values
// (perf #1032).
func (c *DansalClient) RefreshEventsTotal(ctx context.Context) {
	_, _ = c.GetEvents(ctx, "")
}

// maxEventsPages caps how many 1000-event pages GetAllFutureEvents will fetch,
// so a data anomaly (e.g. a buggy importer flooding the table) can't turn one
// feed request into an unbounded fetch loop.
const maxEventsPages = 50

// GetAllFutureEvents fetches every future published event by looping through
// the API's offset pagination, deliberately bypassing GetEvents's shared,
// 100-event-capped cache (eventsCache) used by the index page, embeds, and
// the actor outbox. Used by feed handlers, where subscribers expect every
// upcoming event, not just the index page's first page. extra adds API
// parameters (e.g. feedPastParams for ?past_days=, #1862); nil keeps the
// request future-only.
func (c *DansalClient) GetAllFutureEvents(ctx context.Context, extra url.Values) ([]Event, error) {
	var all []Event
	for page := 0; page < maxEventsPages; page++ {
		params := url.Values{"is_published": {"true"}, "limit": {"1000"}, "offset": {strconv.Itoa(page * 1000)}}
		maps.Copy(params, extra)
		batch, err := c.GetEventsFiltered(ctx, params)
		if err != nil {
			return nil, err
		}
		all = append(all, batch...)
		if len(batch) < 1000 {
			break
		}
	}
	return all, nil
}

// GetFutureEventsCached is GetAllFutureEvents behind a short cache, for
// pages that filter the whole future (the embeds and /agenda, #2168) and are
// loaded on every view of third-party sites. Like GetEvents(ctx, "") it is a
// burst-guard TTL plus a conditional GET: the public list ETag covers every
// table behind the list (#2421), so a 304 on the first page means nothing
// changed on the other pages either, and the cached ones are reused.
func (c *DansalClient) GetFutureEventsCached(ctx context.Context) ([]Event, error) {
	return cachedSlice(ctx, &c.mu, &c.futureCache, eventsTTL, func(ctx context.Context) ([]Event, error) {
		c.mu.Lock()
		cachedETag := c.futureCache.etag
		hasVal := !c.futureCache.fetchedAt.IsZero()
		c.mu.Unlock()
		if !hasVal {
			cachedETag = "" // never answer a first fetch from an empty cache
		}

		var first []Event
		params := url.Values{"is_published": {"true"}, "limit": {"1000"}}
		newETag, notModified, _, err := c.getConditional(ctx, "/api/v1/events?"+params.Encode(), cachedETag, &first)
		if err != nil {
			return nil, err
		}
		if notModified {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.futureCache.etag = newETag
			return c.futureCache.val, nil
		}
		all := first
		for page := 1; len(all) == page*1000 && page < maxEventsPages; page++ {
			params.Set("offset", strconv.Itoa(page*1000))
			batch, err := c.GetEventsFiltered(ctx, params)
			if err != nil {
				return nil, err
			}
			all = append(all, batch...)
		}
		c.mu.Lock()
		c.futureCache.etag = newETag
		c.mu.Unlock()
		return all, nil
	})
}

// GetUpcomingPublishedEvents returns every published event that started
// at most two days ago, all pages — the complete set the fediverse
// reconciliation (#2032) compares against, so an event missing from it is
// really gone, unpublished or over. Not cached.
func (c *DansalClient) GetUpcomingPublishedEvents(ctx context.Context) ([]Event, error) {
	after := time.Now().Add(-48 * time.Hour).Unix()
	return pageAll(fmt.Sprintf("/api/v1/events?is_published=true&start_time_after=%d", after), func(u string, out *[]Event) error {
		return c.get(ctx, u, out)
	})
}

func (c *DansalClient) GetEvent(ctx context.Context, id int) (Event, error) {
	var event Event
	if err := c.get(ctx, fmt.Sprintf("/api/v1/events/%d", id), &event); err != nil {
		return Event{}, err
	}
	return event, nil
}

// GetTimetableHistory fetches an event's timetable change journal (#1176),
// newest first. Public/unauthenticated like GetEvent — the API applies the
// same published-event visibility rule.
func (c *DansalClient) GetTimetableHistory(ctx context.Context, eventID int) ([]TimetableHistoryEntry, error) {
	var history []TimetableHistoryEntry
	if err := c.get(ctx, fmt.Sprintf("/api/v1/events/%d/timetable/history", eventID), &history); err != nil {
		return nil, err
	}
	return history, nil
}

func (c *DansalClient) GetEventAuthed(ctx context.Context, id int, token string) (Event, error) {
	var event Event
	return event, c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/events/%d", id), token, nil, &event)
}

func (c *DansalClient) PublishEvent(ctx context.Context, id int, token string) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/events/%d/publish", id), token, nil, nil, http.StatusNoContent)
}

// RejectEvent / UnrejectEvent (#2026): admin rejection of an imported event.
func (c *DansalClient) RejectEvent(ctx context.Context, id int, token string) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/events/%d/reject", id), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) UnrejectEvent(ctx context.Context, id int, token string) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/events/%d/reject", id), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) CancelEvent(ctx context.Context, id int, token string) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/events/%d/cancel", id), token, nil, nil, http.StatusNoContent)
}

// RecheckEventSource re-fetches the URL an event was originally imported
// from and merges any changes (#1112). Returns the merge outcome
// ("new"/"updated"/"unchanged") reported by the API.
func (c *DansalClient) RecheckEventSource(ctx context.Context, id int, token string) (string, error) {
	var res struct {
		Outcome string `json:"outcome"`
	}
	err := c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/events/%d/recheck-source", id), token, nil, &res, http.StatusOK)
	return res.Outcome, err
}

func (c *DansalClient) AssignEventOrg(ctx context.Context, id, orgID int, token string) error {
	body, _ := json.Marshal(map[string]int{"organization_id": orgID})
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v1/events/%d/organization", id), token, body, nil, http.StatusNoContent)
}

// getEvents fetches /api/v1/events with the given query string. The authed
// variant (token != "") also includes events the caller may not yet publish;
// the public variant goes through the retrying get path.
func (c *DansalClient) getEvents(ctx context.Context, query, token string, out any) error {
	path := "/api/v1/events?" + query
	if token != "" {
		return c.do(ctx, http.MethodGet, path, token, nil, out)
	}
	return c.get(ctx, path, out)
}

// feedEventsQuery fetches every published event the API matches for query,
// following the API's pages of 1000 (#1590). A single request is capped at the
// API's default limit of 100, which silently truncated the scoped feeds.
func (c *DansalClient) feedEventsQuery(ctx context.Context, query string) ([]Event, error) {
	const pageSize = 1000
	var all []Event
	for offset := 0; ; offset += pageSize {
		var page []Event
		total, err := c.getWithTotal(ctx, fmt.Sprintf("/api/v1/events?%s&limit=%d&offset=%d", query, pageSize, offset), &page)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if len(page) < pageSize || offset+len(page) >= total {
			break
		}
	}
	return all, nil
}

func (c *DansalClient) GetEventsByMusician(ctx context.Context, musicianID int, token string) ([]Event, error) {
	var events []Event
	return events, c.getEvents(ctx, fmt.Sprintf("musician_id=%d", musicianID), token, &events)
}

func (c *DansalClient) GetPublicEventsByMusician(ctx context.Context, musicianID int) ([]Event, error) {
	var events []Event
	return events, c.getEvents(ctx, fmt.Sprintf("musician_id=%d", musicianID), "", &events)
}

func (c *DansalClient) GetAllPublicEventsByMusician(ctx context.Context, musicianID int) ([]Event, error) {
	var events []Event
	return events, c.getEvents(ctx, fmt.Sprintf("musician_id=%d&include_past=true", musicianID), "", &events)
}

func (c *DansalClient) GetEventsByInstructor(ctx context.Context, instructorID int, token string) ([]Event, error) {
	var events []Event
	return events, c.getEvents(ctx, fmt.Sprintf("instructor_id=%d", instructorID), token, &events)
}

func (c *DansalClient) GetPublicEventsByInstructor(ctx context.Context, instructorID int) ([]Event, error) {
	var events []Event
	return events, c.getEvents(ctx, fmt.Sprintf("instructor_id=%d", instructorID), "", &events)
}

func (c *DansalClient) GetAllPublicEventsByInstructor(ctx context.Context, instructorID int) ([]Event, error) {
	var events []Event
	return events, c.getEvents(ctx, fmt.Sprintf("instructor_id=%d&include_past=true", instructorID), "", &events)
}

func (c *DansalClient) GetEventInstructors(ctx context.Context, eventID int) ([]Instructor, error) {
	var out []Instructor
	return out, c.get(ctx, fmt.Sprintf("/api/v1/events/%d/instructors", eventID), &out)
}

func (c *DansalClient) SetEventInstructors(ctx context.Context, eventID int, ids []int, token string) error {
	body, _ := json.Marshal(ids)
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v1/events/%d/instructors", eventID), token, body, nil)
}

func (c *DansalClient) GetEventsByOrg(ctx context.Context, orgID int) ([]Event, error) {
	all, err := c.GetEvents(ctx, "")
	if err != nil {
		return nil, err
	}
	var events []Event
	for _, e := range all {
		if e.OrganizationID != nil && *e.OrganizationID == orgID {
			events = append(events, e)
		}
	}
	return events, nil
}

func (c *DansalClient) GetAllEventsByOrg(ctx context.Context, orgID int) ([]Event, error) {
	return c.getAllEventsPaged(ctx, fmt.Sprintf("/api/v1/events?is_published=true&include_past=true&organization_id=%d&with_musicians=true", orgID))
}

type EventCreateReq struct {
	// CreateAnyway confirms a manual create past a URL and start-time match
	// with an existing event (#1637).
	CreateAnyway       bool            `json:"create_anyway,omitempty"`
	Title              string          `json:"title"`
	Description        string          `json:"description,omitempty"`
	StartTime          string          `json:"start_time"`
	EndTime            string          `json:"end_time,omitempty"`
	HasBall            bool            `json:"has_ball"`
	HasWorkshop        bool            `json:"has_workshop"`
	HasFestival        bool            `json:"has_festival"`
	WorkshopDifficulty string          `json:"workshop_difficulty,omitempty"`
	BookingURL         string          `json:"booking_url,omitempty"`
	Food               string          `json:"food,omitempty"`
	Drink              string          `json:"drink,omitempty"`
	FloorCondition     string          `json:"floor_condition,omitempty"`
	AttendanceMode     string          `json:"attendance_mode,omitempty"` // #2044
	OnlineURL          string          `json:"online_url,omitempty"`
	Attributes         map[string]bool `json:"attributes,omitempty"`
	ContactName        string          `json:"contact_name,omitempty"`
	ContactEmail       string          `json:"contact_email,omitempty"`
	Tags               []string        `json:"tags,omitempty"`
	URL                string          `json:"url,omitempty"`
	OrganizationID     *int            `json:"organization_id,omitempty"`
	Pricing            *Pricing        `json:"pricing,omitempty"`
	LocationID         *int            `json:"location_id,omitempty"`
	Location           EventLocReq     `json:"location"`
	Musicians          []int           `json:"musicians,omitempty"`
	NoLiveMusic        bool            `json:"no_live_music"`
	Instructors        []int           `json:"instructors,omitempty"`
	Dances             []int           `json:"dances,omitempty"`
	ImageAIGenerated   bool            `json:"image_ai_generated,omitempty"`
	// IsPublished lets the admin create form save a new event as an
	// unpublished draft (#1254) — nil means "not specified", matching the
	// API's EventCreateRequest.IsPublished semantics (defaults to published).
	IsPublished *bool `json:"is_published,omitempty"`
}

type EventUpdateReq struct {
	Title              string `json:"title"`
	Description        string `json:"description,omitempty"`
	StartTime          string `json:"start_time"`
	EndTime            string `json:"end_time,omitempty"`
	HasBall            bool   `json:"has_ball"`
	HasWorkshop        bool   `json:"has_workshop"`
	HasFestival        bool   `json:"has_festival"`
	WorkshopDifficulty string `json:"workshop_difficulty,omitempty"`
	BookingURL         string `json:"booking_url,omitempty"`
	Food               string `json:"food,omitempty"`
	Drink              string `json:"drink,omitempty"`
	FloorCondition     string `json:"floor_condition,omitempty"`
	// #2044: offline/online/mixed and the online link; sent always, so a
	// form save can switch back to "offline" and clear the link.
	AttendanceMode       string          `json:"attendance_mode,omitempty"`
	OnlineURL            string          `json:"online_url"`
	Attributes           map[string]bool `json:"attributes,omitempty"`
	ContactName          string          `json:"contact_name,omitempty"`
	ContactEmail         string          `json:"contact_email,omitempty"`
	IsCancelled          bool            `json:"is_cancelled"`
	Availability         string          `json:"availability,omitempty"`
	TicketsTotal         int             `json:"tickets_total,omitempty"`
	BookingEnabled       bool            `json:"booking_enabled,omitempty"`
	ReservationRequested bool            `json:"reservation_requested,omitempty"`
	IsPublished          bool            `json:"is_published"`
	Tags                 []string        `json:"tags,omitempty"`
	URL                  string          `json:"url,omitempty"`
	OrganizationID       *int            `json:"organization_id,omitempty"`
	Pricing              *Pricing        `json:"pricing,omitempty"`
	LocationID           *int            `json:"location_id,omitempty"`
	Location             EventLocReq     `json:"location"`
	Musicians            []int           `json:"musicians,omitempty"`
	NoLiveMusic          bool            `json:"no_live_music"`
	Instructors          []int           `json:"instructors,omitempty"`
	Dances               []int           `json:"dances,omitempty"`
	ImageAIGenerated     bool            `json:"image_ai_generated,omitempty"`
}

type EventLocReq struct {
	Location    string   `json:"location"`
	ShortName   string   `json:"short_name,omitempty"`
	Address     string   `json:"address,omitempty"`
	Zipcode     string   `json:"zipcode,omitempty"`
	Town        string   `json:"town,omitempty"`
	Country     string   `json:"country,omitempty"`
	CountryCode string   `json:"country_code,omitempty"`
	Region      string   `json:"region,omitempty"`
	Latitude    *float64 `json:"latitude,omitempty"`
	Longitude   *float64 `json:"longitude,omitempty"`
}

type TimetableEntryReq struct {
	StartTime    string `json:"start_time"`
	EndTime      string `json:"end_time,omitempty"`
	Title        string `json:"title"`
	Description  string `json:"description,omitempty"`
	Room         string `json:"room,omitempty"`
	EntryType    string `json:"entry_type,omitempty"`
	EntryDate    string `json:"entry_date,omitempty"`
	LocationID   *int   `json:"location_id,omitempty"`
	MusicianID   *int   `json:"musician_id,omitempty"`
	InstructorID *int   `json:"instructor_id,omitempty"`
	// Difficulty (#1232) was missing here even though the response struct
	// (TimetableEntry above) and the API's own request type both have it —
	// adminTimetableSaveHandler unmarshals the admin UI's PUT body into
	// this struct before re-marshaling it for the API, so every save
	// silently dropped whatever difficulty the editor's widget had set,
	// regardless of what the browser actually sent.
	Difficulty string `json:"difficulty,omitempty"`
}

func (c *DansalClient) GetAdminEvents(ctx context.Context, token string, params url.Values) ([]Event, error) {
	path := "/api/v1/events"
	if len(params) > 0 {
		path += "?" + params.Encode()
	}
	var events []Event
	return events, c.do(ctx, http.MethodGet, path, token, nil, &events)
}

func (c *DansalClient) GetAdminEventsWithTotal(ctx context.Context, token string, params url.Values) ([]Event, int, error) {
	path := "/api/v1/events"
	if len(params) > 0 {
		path += "?" + params.Encode()
	}
	var events []Event
	total, err := c.getWithTotalAuthed(ctx, path, token, &events)
	return events, total, err
}

// DuplicateEventError is returned by CreateEvent when the API refuses a manual
// create because an event with the same URL and start time exists (#1637).
// The matched event's details are empty when the caller may not see it.
type DuplicateEventError struct {
	ExistingID        int    `json:"existing_id"`
	ExistingTitle     string `json:"existing_title"`
	ExistingStartTime int64  `json:"existing_start_time"`
	ExistingShortCode string `json:"existing_short_code"`
}

func (e *DuplicateEventError) Error() string {
	return fmt.Sprintf("event with this URL and start time already exists (id %d)", e.ExistingID)
}

func (c *DansalClient) CreateEvent(ctx context.Context, req EventCreateReq, token string) (Event, error) {
	body, _ := json.Marshal(req)
	resp, err := c.authed(ctx, http.MethodPost, "/api/v1/events", token, body)
	if err != nil {
		return Event{}, err
	}
	if resp.StatusCode == http.StatusConflict {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxAPIErrorBody))
		var dup DuplicateEventError
		json.Unmarshal(b, &dup)
		return Event{}, &dup
	}
	var result []Event
	if err := decodeAPIResponse(resp, &result, http.StatusCreated, http.StatusOK); err != nil {
		return Event{}, err
	}
	if len(result) == 0 {
		return Event{}, fmt.Errorf("no event in response")
	}
	c.invalidateEvents()
	return result[0], nil
}

func (c *DansalClient) DeleteEvent(ctx context.Context, id int, token string) error {
	if err := c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/events/%d", id), token, nil, nil, http.StatusNoContent); err != nil {
		return err
	}
	c.invalidateEvents()
	return nil
}

type EnrichEventReq struct {
	AddMusicianIDs []int    `json:"add_musician_ids,omitempty"`
	Pricing        *Pricing `json:"pricing,omitempty"`
}

func (c *DansalClient) EnrichEvent(ctx context.Context, eventID int, req EnrichEventReq, token string) error {
	body, _ := json.Marshal(req)
	if err := c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/events/%d/enrich", eventID), token, body, nil); err != nil {
		return err
	}
	c.invalidateEvents()
	return nil
}

func (c *DansalClient) DeleteEventImage(ctx context.Context, eventID int, token string) error {
	return c.deleteAvatar(ctx, fmt.Sprintf("/api/v1/events/%d/image", eventID), token)
}

func (c *DansalClient) UploadSuggestManageImage(ctx context.Context, manageToken string, data []byte, filename string) error {
	return c.uploadAvatar(ctx, fmt.Sprintf("/api/v1/events/suggest/manage/%s/image", manageToken), data, filename, "")
}

// UploadSuggestGroupImage uploads the image of a send of several dates
// once; the API gives it to the send's other unpublished dates (#2383).
func (c *DansalClient) UploadSuggestGroupImage(ctx context.Context, manageToken string, data []byte, filename string) error {
	return c.uploadAvatar(ctx, fmt.Sprintf("/api/v1/events/suggest/manage/%s/image?group=1", manageToken), data, filename, "")
}

func (c *DansalClient) UploadEventImage(ctx context.Context, eventID int, data []byte, filename, token string) error {
	return c.uploadAvatar(ctx, fmt.Sprintf("/api/v1/events/%d/image", eventID), data, filename, token)
}

func (c *DansalClient) UpdateEvent(ctx context.Context, id int, req EventUpdateReq, token string) (Event, error) {
	body, _ := json.Marshal(req)
	var event Event
	if err := c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v1/events/%d", id), token, body, &event); err != nil {
		return Event{}, err
	}
	c.invalidateEvents()
	return event, nil
}

func (c *DansalClient) ReplaceTimetable(ctx context.Context, eventID int, entries []TimetableEntryReq, token string) error {
	body, _ := json.Marshal(entries)
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v1/events/%d/timetable", eventID), token, body, nil)
}

func (c *DansalClient) AddTimetableEntries(ctx context.Context, eventID int, entries []TimetableEntryReq, token string) error {
	body, _ := json.Marshal(entries)
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/events/%d/timetable", eventID), token, body, nil)
}

func (c *DansalClient) DeleteTimetable(ctx context.Context, eventID int, token string) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/events/%d/timetable", eventID), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) AddEventExtraLocation(ctx context.Context, eventID, locationID int, token string) error {
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v1/events/%d/locations/%d", eventID, locationID), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) RemoveEventExtraLocation(ctx context.Context, eventID, locationID int, token string) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/events/%d/locations/%d", eventID, locationID), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) SetEventExtraLocationPrimary(ctx context.Context, eventID, locationID int, token string) error {
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v1/events/%d/locations/%d/primary", eventID, locationID), token, nil, nil, http.StatusNoContent)
}

// PatchEventDescription saves just the description field — used by the
// dedicated /admin/events/{id}/description editor (#1159) so it doesn't
// need to resubmit the whole event form.
func (c *DansalClient) PatchEventDescription(ctx context.Context, eventID int, description, token string) error {
	body, _ := json.Marshal(map[string]string{"description": description})
	return c.doMergePatch(ctx, fmt.Sprintf("/api/v1/events/%d", eventID), token, body, nil)
}

// PatchEventTimetableTracks replaces an event's timetable track palette
// (#1174) via merge-patch. tracks may be empty (but non-nil) to explicitly
// reset a custom palette back to the default.
func (c *DansalClient) PatchEventTimetableTracks(ctx context.Context, eventID int, tracks []TimetableTrack, token string) error {
	body, _ := json.Marshal(map[string][]TimetableTrack{"timetable_tracks": tracks})
	return c.doMergePatch(ctx, fmt.Sprintf("/api/v1/events/%d", eventID), token, body, nil)
}

// PatchEventTimetableRoomOrder persists the admin timetable editor's
// room-column drag order (#1237/#1278) via merge-patch. order is a list of
// room location IDs in display order; may be empty (but non-nil) to
// explicitly reset back to the default derivation.
func (c *DansalClient) PatchEventTimetableRoomOrder(ctx context.Context, eventID int, order []int, token string) error {
	body, _ := json.Marshal(map[string][]int{"timetable_room_order": order})
	return c.doMergePatch(ctx, fmt.Sprintf("/api/v1/events/%d", eventID), token, body, nil)
}

func (c *DansalClient) PatchEventTimes(ctx context.Context, eventID int, startTime, endTime, token string) error {
	body, _ := json.Marshal(map[string]string{"start_time": startTime, "end_time": endTime})
	return c.doMergePatch(ctx, fmt.Sprintf("/api/v1/events/%d", eventID), token, body, nil)
}

// PreviewEvent mirrors the EventCreateRequest JSON returned by POST /api/v1/events/preview.
type PreviewEvent struct {
	Title          string     `json:"title"`
	Description    string     `json:"description,omitempty"`
	StartTime      string     `json:"start_time"`
	EndTime        string     `json:"end_time,omitempty"`
	HasBall        bool       `json:"has_ball"`
	HasWorkshop    bool       `json:"has_workshop"`
	HasFestival    bool       `json:"has_festival"`
	IsCancelled    bool       `json:"is_cancelled"`
	Tags           []string   `json:"tags,omitempty"`
	URL            string     `json:"url,omitempty"`
	Location       PreviewLoc `json:"location"`
	OrganizationID *int       `json:"organization_id,omitempty"`
	Pricing        *Pricing   `json:"pricing,omitempty"`
	Status         string     `json:"duplicate_status,omitempty"`
	// DuplicateHintID (#1424): for a "new" row, the existing event it would be
	// flagged against as a possible duplicate (same venue & time, or tier 5).
	DuplicateHintID int `json:"duplicate_hint_id,omitempty"`
	// TimezoneFallback (#1392) marks a previewed event whose start time was
	// anchored from the feed's VTIMEZONE or the instance zone because its TZID
	// was not resolvable, so the admin can see which rows were guessed.
	TimezoneFallback bool `json:"timezone_fallback,omitempty"`
}

type PreviewLoc struct {
	Location  string   `json:"location"`
	Town      string   `json:"town,omitempty"`
	Country   string   `json:"country,omitempty"`
	Address   string   `json:"address,omitempty"`
	Zipcode   string   `json:"zipcode,omitempty"`
	Latitude  *float64 `json:"latitude,omitempty"`
	Longitude *float64 `json:"longitude,omitempty"`
	OsmID     *int64   `json:"osm_id,omitempty"`
	OsmType   string   `json:"osm_type,omitempty"`
}

func (c *DansalClient) PreviewEvents(ctx context.Context, body io.Reader, contentType, token string) ([]PreviewEvent, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/v1/events/preview", body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Authorization", "Bearer "+token)
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, apiErr(resp)
	}
	var events []PreviewEvent
	if err := json.NewDecoder(resp.Body).Decode(&events); err != nil {
		return nil, err
	}
	return events, nil
}

func (c *DansalClient) CreateEventBatch(ctx context.Context, events []json.RawMessage, token string) ([]Event, error) {
	body, _ := json.Marshal(events)
	var result []Event
	if err := c.do(ctx, http.MethodPost, "/api/v1/events", token, body, &result, http.StatusCreated, http.StatusOK); err != nil {
		return nil, err
	}
	c.invalidateEvents()
	return result, nil
}

// SuggestEventReq is the JSON body for POST /api/v1/events/suggest.
// SuggestDateReq is one date of a suggestion with several (#2383).
type SuggestDateReq struct {
	StartTime string `json:"start_time"`
	EndTime   string `json:"end_time,omitempty"`
}

type SuggestEventReq struct {
	Title              string              `json:"title"`
	Description        string              `json:"description"`
	StartTime          string              `json:"start_time"`
	EndTime            string              `json:"end_time,omitempty"`
	HasBall            bool                `json:"has_ball"`
	HasWorkshop        bool                `json:"has_workshop"`
	HasFestival        bool                `json:"has_festival"`
	WorkshopDifficulty string              `json:"workshop_difficulty,omitempty"`
	Tags               []string            `json:"tags,omitempty"`
	DanceIDs           []int               `json:"dance_ids,omitempty"`
	URL                string              `json:"url,omitempty"`
	Food               string              `json:"food,omitempty"`
	Drink              string              `json:"drink,omitempty"`
	Location           PreviewLoc          `json:"location"`
	Email              string              `json:"email"`
	SuggesterName      string              `json:"suggester_name,omitempty"`
	Phone2             string              `json:"phone2"` // honeypot
	Pricing            *Pricing            `json:"pricing,omitempty"`
	ContactName        string              `json:"contact_name,omitempty"`
	ContactEmail       string              `json:"contact_email,omitempty"`
	Musicians          []string            `json:"musicians,omitempty"`
	NoLiveMusic        bool                `json:"no_live_music,omitempty"`
	Instructors        []string            `json:"instructors,omitempty"`
	Timetable          []TimetableEntryReq `json:"timetable,omitempty"`
	// CloneOf (#2381): the expired manage token of the event this
	// suggestion repeats on a new date.
	CloneOf string `json:"clone_of,omitempty"`
	// Dates (#2383): every date of a send with several, the first included;
	// the API then ignores StartTime/EndTime.
	Dates []SuggestDateReq `json:"dates,omitempty"`
}

// SuggestEventPreview calls POST /api/v1/events/suggest-preview with a multipart body.
func (c *DansalClient) SuggestEventPreview(ctx context.Context, body io.Reader, contentType string) ([]PreviewEvent, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/v1/events/suggest-preview", body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, apiErr(resp)
	}
	var events []PreviewEvent
	if err := json.NewDecoder(resp.Body).Decode(&events); err != nil {
		return nil, err
	}
	return events, nil
}

// SuggestVenueDatesError (#2383): a send of several dates was over the
// venue's limit; VenueRemaining is how many dates it may still have. It
// wraps the *apiHTTPError, so errors.As finds that too.
type SuggestVenueDatesError struct {
	Err            error
	VenueRemaining int
}

func (e *SuggestVenueDatesError) Error() string { return e.Err.Error() }

func (e *SuggestVenueDatesError) Unwrap() error { return e.Err }

// suggestRefusal is apiErr, plus the venue's remaining dates of a refused
// send of several dates (#2383).
func suggestRefusal(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	resp.Body = io.NopCloser(bytes.NewReader(body))
	err := apiErr(resp)
	var extra struct {
		VenueRemaining *int `json:"venue_remaining"`
	}
	if resp.StatusCode == http.StatusTooManyRequests && json.Unmarshal(body, &extra) == nil && extra.VenueRemaining != nil {
		return &SuggestVenueDatesError{Err: err, VenueRemaining: *extra.VenueRemaining}
	}
	return err
}

// SuggestEventResult is SuggestEvent's decoded response. Remaining/Limit
// are nil when the API omitted them (#1468: the per-address cap doesn't
// apply — no email, or SMTP not configured). Since #2382 they count
// venues; VenueRemaining/VenueLimit are the further open suggestions at
// this suggestion's venue (for the done page's clone button, #2381).
type SuggestEventResult struct {
	Token string
	// Tokens (#2383): every date's manage token (authenticated callers, a
	// send of several dates); Count the events stored.
	Tokens         []string
	Count          int
	Remaining      *int
	Limit          *int
	VenueRemaining *int
	VenueLimit     *int
}

// SuggestEvent submits a suggestion. sessionToken is the logged-in submitter's
// API token ("" for anonymous): the API returns the manage token only to an
// authenticated caller (#2379).
func (c *DansalClient) SuggestEvent(ctx context.Context, req SuggestEventReq, baseURL, bsToken, sessionToken string) (SuggestEventResult, error) {
	body, _ := json.Marshal(req)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/v1/events/suggest", bytes.NewReader(body))
	if err != nil {
		return SuggestEventResult{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if baseURL != "" {
		httpReq.Header.Set("X-Base-URL", baseURL)
	}
	if bsToken != "" {
		httpReq.Header.Set("X-Board-Session", bsToken)
	}
	if sessionToken != "" {
		httpReq.Header.Set("Authorization", "Bearer "+sessionToken)
	}
	c.setInternalHeader(httpReq)
	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return SuggestEventResult{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		return SuggestEventResult{}, suggestRefusal(resp)
	}
	// The API returns the standing manage token for this suggestion (#1050) so
	// an authenticated submitter can attach an event image right away, and
	// (#1468) how many more suggestions this address has left. Older API
	// versions send an empty body; a decode error is fine then.
	var out struct {
		Token          string   `json:"token"`
		Tokens         []string `json:"tokens,omitempty"`
		Count          int      `json:"count"`
		Remaining      *int     `json:"remaining,omitempty"`
		Limit          *int     `json:"limit,omitempty"`
		VenueRemaining *int     `json:"venue_remaining,omitempty"`
		VenueLimit     *int     `json:"venue_limit,omitempty"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err == nil {
		return SuggestEventResult{Token: out.Token, Tokens: out.Tokens, Count: out.Count, Remaining: out.Remaining, Limit: out.Limit,
			VenueRemaining: out.VenueRemaining, VenueLimit: out.VenueLimit}, nil
	}
	return SuggestEventResult{}, nil
}

// SuggestFetchPreview calls POST /api/v1/feeds/suggest-preview with a
// multipart body — the anonymous, no-org-required dry-run parse backing the
// public "suggest a feed" form's preview step (#1333 phase 1). Mirrors
// SuggestEventPreview's shape exactly since both endpoints return the same
// []EventCreateRequest JSON shape.
func (c *DansalClient) SuggestFetchPreview(ctx context.Context, body io.Reader, contentType string) ([]PreviewEvent, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/v1/feeds/suggest-preview", body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, apiErr(resp)
	}
	var events []PreviewEvent
	if err := json.NewDecoder(resp.Body).Decode(&events); err != nil {
		return nil, err
	}
	return events, nil
}

// VerifySuggestion calls POST /api/v1/events/suggest/verify (#1968).
func (c *DansalClient) VerifySuggestion(ctx context.Context, token string) error {
	return c.do(ctx, http.MethodPost, "/api/v1/events/suggest/verify", "", tokenBody(token), nil)
}

// GetSuggestManageEvent fetches a suggestion's current data via its standing
// manage token (#928), for pre-filling the wizard on the manage page.
// SuggestClone is the public part of an event whose manage link expired
// (#2381): what the clone wizard starts from. Mirrors cmd/dansal.
type SuggestClone struct {
	Title       string   `json:"title"`
	Description string   `json:"description"`
	URL         string   `json:"url"`
	Tags        []string `json:"tags"`
	DanceIDs    []int    `json:"dance_ids"`
	Location    *struct {
		Location  string   `json:"location"`
		Address   string   `json:"address"`
		Zipcode   string   `json:"zipcode"`
		Town      string   `json:"town"`
		Country   string   `json:"country"`
		Latitude  *float64 `json:"latitude"`
		Longitude *float64 `json:"longitude"`
	} `json:"location"`
	Musicians   []string `json:"musicians"`
	Instructors []string `json:"instructors"`
}

// SuggestExpiredError is GetSuggestManageEvent's error for an expired link
// of a published event (API 410, #2381); errors.Is(err, errExpired) holds.
type SuggestExpiredError struct {
	Clone         SuggestClone `json:"clone"`
	EmailOptional bool         `json:"email_optional"`
}

func (e *SuggestExpiredError) Error() string { return "suggestion link expired" }

func (e *SuggestExpiredError) Is(target error) bool { return target == errExpired }

func (c *DansalClient) GetSuggestManageEvent(ctx context.Context, token string) (Event, error) {
	var ev Event
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/api/v1/events/suggest/manage/"+token, nil)
	if err != nil {
		return ev, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return ev, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusGone {
		var exp SuggestExpiredError
		if json.NewDecoder(resp.Body).Decode(&exp) != nil {
			return ev, errExpired
		}
		return ev, &exp
	}
	if resp.StatusCode != http.StatusOK {
		return ev, apiErr(resp)
	}
	return ev, json.NewDecoder(resp.Body).Decode(&ev)
}

// PatchSuggestManageEvent submits an edit to a suggestion via its manage
// token (#928). Before publish it's applied directly; after publish only a
// safe subset auto-applies and the rest goes to pending_edit_json for review.
// Returns needsReview=true when changes were queued for admin review.
func (c *DansalClient) PatchSuggestManageEvent(ctx context.Context, token string, req SuggestEventReq) (needsReview bool, err error) {
	body, _ := json.Marshal(req)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPatch, c.BaseURL+"/api/v1/events/suggest/manage/"+token, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, apiErr(resp)
	}
	var result struct {
		NeedsReview bool `json:"needs_review"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return false, err
	}
	return result.NeedsReview, nil
}

// ApprovePendingEdit / RejectPendingEdit act on an event's pending_edit_json
// (#928), using the same authorization patchEvent already enforces.
func (c *DansalClient) ApprovePendingEdit(ctx context.Context, id int, token string) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/events/%d/pending-edit/approve", id), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) RejectPendingEdit(ctx context.Context, id int, token, reason string) error {
	body, _ := json.Marshal(map[string]string{"reason": reason})
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/events/%d/pending-edit/reject", id), token, body, nil, http.StatusNoContent)
}

// DeclineEvent declines an unpublished suggested event (#1463): the API deletes
// it and emails the suggester the admin's reason (DSA Art. 17 statement of
// reasons, #1442).
func (c *DansalClient) DeclineEvent(ctx context.Context, id int, token, reason string) error {
	body, _ := json.Marshal(map[string]string{"reason": reason})
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/events/%d/decline", id), token, body, nil, http.StatusNoContent)
}

// GetCities returns towns with geo-tagged venues (#965). includeInactive
// also returns towns with no upcoming published event (#1506) — used to
// resolve /city/{slug} for towns whose only events are in the past; the
// /cities directory and sitemap pass false to keep listing active towns only.
func (c *DansalClient) GetCities(ctx context.Context, includeInactive bool) ([]City, error) {
	path := "/api/v1/locations/cities"
	if includeInactive {
		path += "?include_inactive=true"
	}
	var cities []City
	return cities, c.get(ctx, path, &cities)
}
