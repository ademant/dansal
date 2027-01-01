package main

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/ademant/dansal/internal/httpcond"
	"github.com/ademant/dansal/internal/logging"
	"io"
	"maps"
	"math"
	"mime"
	"net/http"
	neturl "net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	ics "github.com/arran4/golang-ical"

	"github.com/ademant/dansal/internal/strutil"
)

// querier is satisfied by both *sql.DB and *sql.Tx, allowing helpers to
// participate in a caller-managed transaction without changing their signature.
type querier interface {
	QueryRow(query string, args ...any) *sql.Row
	Query(query string, args ...any) (*sql.Rows, error)
	Exec(query string, args ...any) (sql.Result, error)
}

type Event struct {
	ID                 int              `json:"id"`
	UID                string           `json:"uid,omitempty"`
	Title              string           `json:"title"`
	Description        string           `json:"description"`
	StartTime          string           `json:"start_time"`
	EndTime            string           `json:"end_time"`
	HasBall            bool             `json:"has_ball"`
	HasWorkshop        bool             `json:"has_workshop"`
	HasFestival        bool             `json:"has_festival"`
	WorkshopDifficulty string           `json:"workshop_difficulty,omitempty"`
	IsCancelled        bool             `json:"is_cancelled"`
	NoLiveMusic        bool             `json:"no_live_music"`
	Tags               []string         `json:"tags"`
	IsPublished        bool             `json:"is_published"`
	ShortCode          string           `json:"short_code"`
	URL                string           `json:"url,omitempty"`
	Source             string           `json:"source,omitempty"`
	CreatedAt          string           `json:"created_at"`
	ImageURL           string           `json:"image_url,omitempty"`
	ImageAIGenerated   bool             `json:"image_ai_generated,omitempty"`
	OrganizationID     *int             `json:"organization_id,omitempty"`
	Editable           *bool            `json:"editable,omitempty"`
	Cancelable         *bool            `json:"cancelable,omitempty"`
	Deletable          *bool            `json:"deletable,omitempty"`
	CreatedByID        *int             `json:"created_by_id,omitempty"`
	Timetable          []TimetableEntry `json:"timetable,omitempty"`
	TimetableTracks    []TimetableTrack `json:"timetable_tracks,omitempty"`
	// TimetableRoomOrder (#1278) persists the admin timetable editor's
	// room-column drag order (#1237) — a list of location IDs (rooms) in
	// display order. Empty/absent means "no custom order saved yet", so
	// the editor falls back to its default building→room derivation.
	TimetableRoomOrder []int           `json:"timetable_room_order,omitempty"`
	Pricing            *Pricing        `json:"pricing,omitempty"`
	Locations          []Location      `json:"locations,omitempty"`
	Musicians          []Musician      `json:"musicians,omitempty"`
	Instructors        []Instructor    `json:"instructors,omitempty"`
	LocationID         *int            `json:"location_id,omitempty"`
	Location           *Location       `json:"location,omitempty"`
	Attributes         map[string]bool `json:"attributes,omitempty"`
	FloorCondition     string          `json:"floor_condition,omitempty"`
	// AttendanceMode (#2044): "offline" (default), "online" or "mixed"
	// (hybrid); OnlineURL is the stream/meeting link for online and mixed.
	AttendanceMode string `json:"attendance_mode"`
	OnlineURL      string `json:"online_url,omitempty"`
	// ImportRejected (#2026): an admin rejected this imported event; it stays
	// unpublished whatever later imports of it bring.
	ImportRejected bool `json:"import_rejected,omitempty"`
	// SourceMissing (#2028): the event was missing from two successful runs
	// of its fetch source.
	SourceMissing bool `json:"source_missing,omitempty"`
	// RemoteImageURL/RemoteImageAlt (#2034): an approved fediverse photo
	// (e.g. Pixelfed) tagged with the event's hashtag. Only the reference
	// is stored; the image is never downloaded. image_url (a local upload)
	// takes precedence where both exist.
	RemoteImageURL string `json:"remote_image_url,omitempty"`
	RemoteImageAlt string `json:"remote_image_alt,omitempty"`
	// RemoteImageSource is the post it came from, for the credit link.
	RemoteImageSource      string   `json:"remote_image_source,omitempty"`
	ContactName            string   `json:"contact_name,omitempty"`
	ContactEmail           string   `json:"contact_email,omitempty"`
	BookingURL             string   `json:"booking_url,omitempty"`
	Availability           string   `json:"availability,omitempty"`
	TicketsTotal           int      `json:"tickets_total,omitempty"`
	BookingEnabled         bool     `json:"booking_enabled,omitempty"`
	ReservationRequested   bool     `json:"reservation_requested,omitempty"`
	Food                   string   `json:"food,omitempty"`
	Drink                  string   `json:"drink,omitempty"`
	DanceNames             []string `json:"dance_names,omitempty"`
	ChangedAt              string   `json:"changed_at,omitempty"`
	ChangedBy              string   `json:"changed_by,omitempty"`
	FetchSourceID          int      `json:"fetch_source_id,omitempty"`
	SeriesID               *int     `json:"series_id,omitempty"`
	SeriesImageURL         string   `json:"series_image_url,omitempty"`
	SeriesImageAIGenerated bool     `json:"series_image_ai_generated,omitempty"`
	// SeriesCadence (#1185) mirrors event_series.cadence for this event's
	// series, if any — a human-readable recurrence description (e.g. "every
	// 2nd + 4th Thursday, except holidays"). Denormalized onto every event
	// response the same way SeriesImageURL already is, so consumers (the
	// event detail page, the org page's recurring-events section) don't
	// need a separate series lookup.
	SeriesCadence string `json:"series_cadence,omitempty"`
	// SourceAttribution/SourceLicence/SourceTermsURL (#1485, compliance G9
	// phase-67) mirror fetch_sources.attribution/licence/terms_url for this
	// event's import source, if any — same denormalization pattern as
	// SeriesCadence above, so the public event page and JSON-LD don't need
	// a separate fetch_sources lookup. Empty when FetchSourceID is 0 or the
	// admin never filled these in (see event.html's org-name fallback).
	SourceAttribution string `json:"source_attribution,omitempty"`
	SourceLicence     string `json:"source_licence,omitempty"`
	SourceTermsURL    string `json:"source_terms_url,omitempty"`
	// SourceURL/SourceSyncedAt (#2151): where a visitor can check an imported
	// event (its original page, else the source's terms or website) and when
	// the source was last fetched. SourceAttribution is never empty for an
	// imported event: see applySourceCredit.
	SourceURL      string `json:"source_url,omitempty"`
	SourceSyncedAt string `json:"source_synced_at,omitempty"`
	// BoardUpdatedAt (#1279) is the newest created_at across this event's
	// currently-visible board posts and their images — set only by getEvent
	// (single-event fetch), never by the list endpoints. dansal_web's
	// conditional-GET check (#1129) takes max(ChangedAt, BoardUpdatedAt) so a
	// new board post/image busts an anonymous visitor's cached page even
	// though it never touches the event row's own changed_at.
	BoardUpdatedAt string `json:"board_updated_at,omitempty"`
	// MatrixRoomURL (#2136): matrix.to link to the event's open board room;
	// single-event GET only.
	MatrixRoomURL string `json:"matrix_room_url,omitempty"`
	// MatrixChat (#2159): the board offers "Chat on Matrix" — open room, or
	// none yet and a click creates it. Single-event GET only.
	MatrixChat           bool `json:"matrix_chat,omitempty"`
	NeedsDuplicateReview bool `json:"needs_duplicate_review,omitempty"`
	// VenueUnchecked (#2204, #2221): an unpublished event still points at the
	// venue its suggestion created and nothing else uses it -- the approval
	// form's venue check is open. Same rule as eventNewVenue (venueUncheckedSQL).
	VenueUnchecked bool `json:"venue_unchecked,omitempty"`
	DuplicateOfID  *int `json:"duplicate_of_id,omitempty"`
	// SuggestionGroupID (#2383): the events suggested together in one send
	// share it (the id of the first); nil for a single date.
	SuggestionGroupID      *int   `json:"suggestion_group_id,omitempty"`
	PreviousStartTime      string `json:"previous_start_time,omitempty"`
	SuggesterEmail         string `json:"suggester_email,omitempty"`
	SuggesterName          string `json:"suggester_name,omitempty"`
	PendingEditJSON        string `json:"pending_edit_json,omitempty"`
	PendingEditSubmittedAt string `json:"pending_edit_submitted_at,omitempty"`
	EmailVerified          bool   `json:"email_verified"`
	TagsJSON               string `json:"-"`
	PricingJSON            string `json:"-"`
	TimetableTracksJSON    string `json:"-"`
	TimetableRoomOrderJSON string `json:"-"`
	// BoardCounts (#1716) is a compact "R,S,T,L" string of active (verified,
	// unexpired) board-post counts per type group: rides, sleeps, tickets,
	// lost/found. Denormalized onto every list-endpoint row via a scalar
	// subquery so event cards can show a badge without a separate call.
	// "0,0,0,0" when none; omitempty → absent when all zero.
	BoardCounts string `json:"board_counts,omitempty"`
	// BoardLatestAt (#1722) is the Unix epoch of the newest active board post
	// for this event, used by the sitemap to set a more accurate lastmod when
	// a post was created after the event was last edited.
	BoardLatestAt int64 `json:"board_latest_at,omitempty"`
	// ChangedAtEpoch is the raw changed_at scanEventRow already reads (ChangedAt
	// is the formatted-for-display string derived from it) — getEvent uses this
	// for its ETag instead of a second query for the same column (#1248).
	ChangedAtEpoch int64 `json:"-"`
}

type EventDate struct {
	Description string `json:"description"`
	StartTime   string `json:"start_time"`
	EndTime     string `json:"end_time"`
}

// EventWriteRequest holds the fields shared by both create and update requests.
type EventWriteRequest struct {
	Title              string               `json:"title"`
	Description        string               `json:"description"`
	StartTime          string               `json:"start_time"`
	EndTime            string               `json:"end_time"`
	HasBall            bool                 `json:"has_ball"`
	HasWorkshop        bool                 `json:"has_workshop"`
	HasFestival        bool                 `json:"has_festival"`
	WorkshopDifficulty string               `json:"workshop_difficulty,omitempty" enum:"beginner,advanced,profi"`
	IsCancelled        bool                 `json:"is_cancelled"`
	NoLiveMusic        bool                 `json:"no_live_music"`
	IsPublished        bool                 `json:"is_published"`
	Tags               []string             `json:"tags"`
	URL                string               `json:"url"`
	OrganizationID     *int                 `json:"organization_id"`
	LocationID         *int                 `json:"location_id,omitempty"`
	Location           EventLocationRequest `json:"location"`
	Pricing            *Pricing             `json:"pricing"`
	Musicians          []int                `json:"musicians"`
	Instructors        []int                `json:"instructors,omitempty"`
	Dances             []int                `json:"dances,omitempty"`
	// TimetableTracks, when non-empty, replaces the event's timetable track
	// palette (#1174); left empty, the existing/default palette is preserved
	// rather than being cleared — use PATCH with an explicit [] to reset a
	// custom palette back to the default.
	TimetableTracks []TimetableTrack `json:"timetable_tracks,omitempty"`
	// TimetableRoomOrder, when non-empty, replaces the event's saved
	// room-column order (#1278); left empty, the existing order is
	// preserved rather than being cleared — same semantics as TimetableTracks.
	TimetableRoomOrder   []int           `json:"timetable_room_order,omitempty"`
	BookingURL           string          `json:"booking_url,omitempty"`
	Availability         string          `json:"availability,omitempty"`
	TicketsTotal         int             `json:"tickets_total,omitempty"`
	BookingEnabled       bool            `json:"booking_enabled,omitempty"`
	ReservationRequested bool            `json:"reservation_requested,omitempty"`
	Food                 string          `json:"food,omitempty" enum:"sold,potluck,none"`
	Drink                string          `json:"drink,omitempty" enum:"alcohol,soft,none"`
	FloorCondition       string          `json:"floor_condition,omitempty" enum:"parquet,stone,tiles,grass,sand,pavement"`
	Attributes           map[string]bool `json:"attributes,omitempty"`
	ContactName          string          `json:"contact_name,omitempty"`
	ContactEmail         string          `json:"contact_email,omitempty"`
	ImageAIGenerated     bool            `json:"image_ai_generated,omitempty"`
	// AttendanceMode/OnlineURL (#2044). On PUT an empty attendance_mode
	// keeps the stored mode and link (older clients don't send them); on
	// create it means "offline".
	AttendanceMode string `json:"attendance_mode,omitempty" enum:"offline,online,mixed"`
	OnlineURL      string `json:"online_url,omitempty"`
}

// EventMergePatchRequest is the body accepted by PATCH /api/v1/events/{id}
// (Content-Type: application/merge-patch+json — RFC 7396). Every field is a
// pointer: an omitted key leaves the existing value unchanged; a present key
// sets it (an explicit "" clears a plain text field). Array/map fields
// (tags, musicians, instructors, dances, attributes) are replaced wholesale
// when present, never merged element-by-element.
//
// There is no nested "location" field here (unlike EventWriteRequest): PATCH
// only supports repointing an event at an existing location via location_id.
// Creating/updating the location itself is a separate concern — use the
// locations endpoints, or PUT the event with a full location payload.
//
// As with locations (#722), fields that are already optional at the domain
// level (organization_id, location_id, pricing) can't distinguish "omitted"
// from "explicitly cleared" through a single Go pointer — send a full PUT
// for that case.
type EventMergePatchRequest struct {
	Title                *string           `json:"title,omitempty"`
	Description          *string           `json:"description,omitempty"`
	StartTime            *string           `json:"start_time,omitempty"`
	EndTime              *string           `json:"end_time,omitempty"`
	HasBall              *bool             `json:"has_ball,omitempty"`
	HasWorkshop          *bool             `json:"has_workshop,omitempty"`
	HasFestival          *bool             `json:"has_festival,omitempty"`
	WorkshopDifficulty   *string           `json:"workshop_difficulty,omitempty" enum:"beginner,advanced,profi"`
	IsCancelled          *bool             `json:"is_cancelled,omitempty"`
	NoLiveMusic          *bool             `json:"no_live_music,omitempty"`
	IsPublished          *bool             `json:"is_published,omitempty"`
	Tags                 *[]string         `json:"tags,omitempty"`
	URL                  *string           `json:"url,omitempty"`
	OrganizationID       *int              `json:"organization_id,omitempty"`
	LocationID           *int              `json:"location_id,omitempty"`
	Pricing              *Pricing          `json:"pricing,omitempty"`
	Musicians            *[]int            `json:"musicians,omitempty"`
	Instructors          *[]int            `json:"instructors,omitempty"`
	Dances               *[]int            `json:"dances,omitempty"`
	TimetableTracks      *[]TimetableTrack `json:"timetable_tracks,omitempty"`
	TimetableRoomOrder   *[]int            `json:"timetable_room_order,omitempty"`
	BookingURL           *string           `json:"booking_url,omitempty"`
	Availability         *string           `json:"availability,omitempty"`
	TicketsTotal         *int              `json:"tickets_total,omitempty"`
	BookingEnabled       *bool             `json:"booking_enabled,omitempty"`
	ReservationRequested *bool             `json:"reservation_requested,omitempty"`
	Food                 *string           `json:"food,omitempty" enum:"sold,potluck,none"`
	Drink                *string           `json:"drink,omitempty" enum:"alcohol,soft,none"`
	FloorCondition       *string           `json:"floor_condition,omitempty" enum:"parquet,stone,tiles,grass,sand,pavement"`
	Attributes           *map[string]bool  `json:"attributes,omitempty"`
	ContactName          *string           `json:"contact_name,omitempty"`
	ContactEmail         *string           `json:"contact_email,omitempty"`
	AttendanceMode       *string           `json:"attendance_mode,omitempty" enum:"offline,online,mixed"`
	OnlineURL            *string           `json:"online_url,omitempty"`
}

type EventCreateRequest struct {
	EventWriteRequest
	UID                string      `json:"uid,omitempty"`
	Date               []EventDate `json:"date"`
	Source             string      `json:"source,omitempty"`
	SourceLastModified int64       `json:"source_last_modified,omitempty"`
	// ICalSequence (#1578): the feed's VEVENT SEQUENCE for this event; an
	// unchanged sequence on re-import skips the update. Set by the iCal importer.
	ICalSequence  int `json:"-"`
	FetchSourceID int `json:"fetch_source_id,omitempty"`
	// CreateAnyway (#1637) confirms a manual create whose URL and start time
	// match an existing event: the event is inserted as new and flagged for
	// review, instead of the request being refused with 409.
	CreateAnyway    bool   `json:"create_anyway,omitempty"`
	DuplicateStatus string `json:"duplicate_status,omitempty"`
	// DuplicateHintID (#1424) is preview-response only: the existing event a
	// row would be flagged against (tier-3 review / tier 5) — reported as
	// "new", with this as the "possible duplicate of #N" hint.
	DuplicateHintID int `json:"duplicate_hint_id,omitempty"`
	// TimezoneFallback (#1392) marks a previewed event whose start time was
	// anchored from the feed's VTIMEZONE or the instance zone because its TZID
	// was not resolvable. Preview-response only, so an admin can see which rows
	// had their time guessed rather than approving them silently; it is never
	// written to the database.
	TimezoneFallback bool `json:"timezone_fallback,omitempty"`
	// IsPublished, when present, overrides createEvent's default "any
	// authenticated caller ⇒ published immediately" behavior (#1254), so an
	// admin/publisher can save a new event as an unpublished draft in one
	// step. A pointer — rather than reusing EventWriteRequest's own plain
	// bool IsPublished field below, which this shadows for both marshaling
	// and unmarshaling since Go resolves same-JSON-name fields by shallowest
	// depth — is required to distinguish "omitted" (every existing caller
	// that never sends this on create: feed imports, wp-dansal, etc., which
	// must keep defaulting to published) from an explicit false.
	IsPublished *bool `json:"is_published,omitempty"`
}

type EventLocationRequest struct {
	Location    string   `json:"location"`
	ShortName   string   `json:"short_name,omitempty"`
	Address     string   `json:"address"`
	Zipcode     string   `json:"zipcode"`
	Town        string   `json:"town"`
	Country     string   `json:"country"`
	CountryCode string   `json:"country_code,omitempty"`
	Region      string   `json:"region,omitempty"`
	Latitude    *float64 `json:"latitude,omitempty"`
	Longitude   *float64 `json:"longitude,omitempty"`
	Eventsite   string   `json:"eventsite"`
	OsmID       *int64   `json:"osm_id,omitempty"`
	OsmType     string   `json:"osm_type,omitempty"`
	// matchOnly (#2003): the name was read from the event description, not
	// from a location field, so ensureLocation may only match it against an
	// existing location (name or alias) and never creates one from it.
	matchOnly bool
}

// Price is one entry in a multi-tier pricing list.
type Price struct {
	Label  string  `json:"label"`
	Amount float64 `json:"amount"`
}

// Pricing describes the admission cost for an event.
// Type must be one of: "free", "donation", "single", "multiple".
// Amount is used for type "single"; Prices is used for type "multiple".
// Currency is optional (ISO 4217, e.g. "EUR").
type Pricing struct {
	Type     string  `json:"type"`
	Amount   float64 `json:"amount,omitempty"`
	Currency string  `json:"currency,omitempty"`
	Prices   []Price `json:"prices,omitempty"`
}

// TimetableTrack is one entry-type option offered by an event's timetable
// editor: a slug used by TimetableEntry.EntryType, a display name, and a CSS
// color (any valid CSS color value, e.g. "rgba(74,127,203,.78)" or "#4a7fcb").
type TimetableTrack struct {
	Slug  string `json:"slug"`
	Name  string `json:"name"`
	Color string `json:"color"`
}

// defaultTimetableTracks is the palette used when an event has no custom
// timetable_tracks of its own (#1174) — today's fixed 8 slugs sharing 5
// colors, matching admin_timetable.html's former hardcoded .tt-panel CSS
// exactly, so existing events see no visual change until an organizer
// customizes their own event's tracks.
var defaultTimetableTracks = []TimetableTrack{
	{Slug: "bal", Name: "Bal", Color: "rgba(74,127,203,.78)"},
	{Slug: "concert", Name: "Concert", Color: "rgba(74,127,203,.78)"},
	{Slug: "talk", Name: "Talk", Color: "rgba(74,127,203,.78)"},
	{Slug: "workshop", Name: "Workshop", Color: "rgba(201,80,10,.78)"},
	{Slug: "dance-workshop", Name: "Dance workshop", Color: "rgba(201,80,10,.78)"},
	{Slug: "musician-workshop", Name: "Musician workshop", Color: "rgba(138,42,176,.78)"},
	{Slug: "break", Name: "Break", Color: "rgba(102,102,102,.78)"},
	{Slug: "session", Name: "Session", Color: "rgba(42,138,74,.78)"},
	{Slug: "meal", Name: "Meal", Color: "rgba(196,158,20,.78)"},
}

// VocabEntry describes one allowed value in a closed vocabulary, pairing the
// value stored on the record with the i18n key dansal's admin UI uses to
// render it. Clients may translate label_key themselves or fall back to slug.
type VocabEntry struct {
	Slug     string `json:"slug"`
	LabelKey string `json:"label_key"`
}

// Closed vocabularies for event/location fields. "" is always accepted and
// means "inherit from venue" (event floor_condition) or "not set" (all other
// fields, and floor_condition/parking on a location).
var (
	validFoodValues           = map[string]bool{"": true, "sold": true, "potluck": true, "none": true}
	validDrinkValues          = map[string]bool{"": true, "alcohol": true, "soft": true, "none": true}
	validFloorConditionValues = map[string]bool{"": true, "parquet": true, "stone": true, "tiles": true, "grass": true, "sand": true, "pavement": true, "carpet": true}
	validParkingValues        = map[string]bool{"": true, "none": true, "free": true, "paid": true}
)

func validFood(s string) bool           { return validFoodValues[s] }
func validDrink(s string) bool          { return validDrinkValues[s] }
func validFloorCondition(s string) bool { return validFloorConditionValues[s] }

// validAttendanceModes (#2044); "" means "not given" (keep / offline).
var validAttendanceModes = map[string]bool{"": true, "offline": true, "online": true, "mixed": true}

// normalizeAttendance validates and tidies an event's attendance mode and
// online link (#2044): the mode must be offline/online/mixed (or empty), the
// link an https URL with a host (or empty). An offline event keeps no link.
// Returns the error message for a 400, or "".
func normalizeAttendance(mode, onlineURL *string) string {
	*mode = strings.ToLower(strings.TrimSpace(*mode))
	*onlineURL = strings.TrimSpace(*onlineURL)
	if !validAttendanceModes[*mode] {
		return "invalid attendance_mode value (offline, online or mixed)"
	}
	if *onlineURL != "" {
		u, err := neturl.Parse(*onlineURL)
		if err != nil || u.Scheme != "https" || u.Host == "" || len(*onlineURL) > 2000 {
			return "online_url must be an https URL"
		}
	}
	if *mode == "offline" {
		*onlineURL = ""
	}
	return ""
}
func validParking(s string) bool { return validParkingValues[s] }

// stampEvent stamps changed_at/changed_by on an event without notifying
// webhook subscribers — for callers that emit a more specific event type
// themselves (e.g. cancel).
func stampEvent(eventID, callerID int) {
	by := changedBySystem
	if callerID > 0 {
		by = resolveDisplayName(callerID)
	}
	db.Exec("UPDATE events SET changed_at=?, changed_by=? WHERE id=?",
		time.Now().UTC().Unix(), by, eventID)
}

// changedBySystem is changed_by for an automatic change with no person
// behind it (callerID 0, e.g. a fediverse photo). It does not count as a
// manual edit for the import (#2394, personEditedSQL).
const changedBySystem = "system"

// touchEvent stamps changed_at/changed_by on an event after a sub-resource
// mutation and notifies webhook subscribers (#1370, event.update). It is the
// central post-mutation hook, so every caller gets webhook coverage for free.
func touchEvent(eventID, callerID int) {
	stampEvent(eventID, callerID)
	go emitEventWebhook(eventID, "update", callerID)
}

// emitEventStateWebhooks emits publish/cancel for the transitions that
// happened in a full/partial event update, or a plain update when neither did.
func emitEventStateWebhooks(eventID int, wasPublished, wasCancelled, nowPublished, nowCancelled bool, actorID int) {
	emitted := false
	if !wasPublished && nowPublished {
		go emitEventWebhook(eventID, "publish", actorID)
		emitted = true
	}
	if !wasCancelled && nowCancelled {
		go emitEventWebhook(eventID, "cancel", actorID)
		emitted = true
	}
	if !emitted {
		go emitEventWebhook(eventID, "update", actorID)
	}
}

// resolveLocationID returns the location ID to use for a write request.
// If location_id is supplied directly it is used without a DB round-trip.
// Otherwise ensureLocation does the find-or-create lookup.
func resolveLocationID(q querier, locID *int, loc EventLocationRequest) (int64, error) {
	if locID != nil {
		return int64(*locID), nil
	}
	return ensureLocation(q, loc)
}

// ── package-level state ────────────────────────────────────────────────────

// instanceTimezone is the configured server.timezone (#1394), loaded by
// time.LoadLocation in main() before anything serves requests and
// re-validated on a SIGHUP config reload. See instanceLoc (ical_time.go),
// which every parsing/rendering call site goes through instead of reading
// this directly.
var instanceTimezone *time.Location

func epochToLocal(epoch int64) string {
	return time.Unix(epoch, 0).In(instanceTimezone).Format(time.RFC3339)
}

// parseTimeToUnix converts a time string to a Unix epoch. RFC3339 strings
// carry their own offset; naive layouts have no zone and are treated as the
// configured instance zone (server.timezone, #1394; instanceTimezone despite the
// name) to match how events are displayed. The layouts come from
// strutil.TimeLayouts (shared with the web frontend, #1035).
func parseTimeToUnix(s string) (int64, error) {
	for _, layout := range strutil.TimeLayouts {
		if layout == time.RFC3339 {
			if t, err := time.Parse(layout, s); err == nil {
				return t.Unix(), nil
			}
		} else {
			if t, err := time.ParseInLocation(layout, s, instanceTimezone); err == nil {
				return t.Unix(), nil
			}
		}
	}
	return 0, fmt.Errorf("unrecognised time format: %q", s)
}

// SELECT used by all event list / single-event queries.
// Dance names are aggregated once via a derived table JOIN rather than a
// correlated subquery, so GROUP_CONCAT runs O(n) total instead of O(n) per row.
const eventListSelect = `SELECT e.id, e.uid, e.title, e.description, e.start_time, e.end_time, e.has_ball, e.has_workshop, e.has_festival, e.is_cancelled, e.no_live_music, COALESCE((SELECT GROUP_CONCAT(et.tag, ',') FROM event_tags et WHERE et.event_id = e.id), ''), e.is_published, COALESCE(e.short_code,''), COALESCE(e.url,''), COALESCE(e.source,''), e.created_at, COALESCE(l.location,''), COALESCE(l.short_name,''), COALESCE(NULLIF(l.address,''), lp.address, ''), COALESCE(NULLIF(l.zipcode,''), lp.zipcode, ''), e.organization_id, COALESCE(json(e.pricing),''), e.location_id, COALESCE(NULLIF(l.town,''), lp.town, ''), COALESCE(NULLIF(l.country,''), lp.country, ''), COALESCE(NULLIF(l.country_code,''), lp.country_code, ''), COALESCE(NULLIF(l.region,''), lp.region, ''), COALESCE(l.latitude, lp.latitude), COALESCE(l.longitude, lp.longitude), COALESCE(e.workshop_difficulty,''), COALESCE(e.booking_url,''), COALESCE(e.availability,''), COALESCE(e.tickets_total,0), COALESCE(e.booking_enabled,0), COALESCE(dn.dance_names,''), COALESCE(e.changed_at,0), COALESCE(e.changed_by,''), COALESCE(e.fetch_source_id,0), COALESCE(e.food,''), COALESCE(e.drink,''), COALESCE(l.attributes,'{}'), COALESCE(json(e.attributes),'{}'), COALESCE(NULLIF(e.contact_name,''), o.contact_name, ''), COALESCE(NULLIF(e.contact_email,''), o.contact_email, ''), COALESCE(NULLIF(l.parking,''), lp.parking, ''), COALESCE(l.floor_condition,''), COALESCE(e.floor_condition,''), e.created_by_id, l.osm_id, COALESCE(l.osm_type,''), COALESCE(NULLIF(l.geohash,''), lp.geohash, ''), e.series_id, e.needs_duplicate_review, e.duplicate_of_id, l.parent_id, e.previous_start_time, COALESCE(e.suggester_email,''), COALESCE(e.suggester_name,''), COALESCE(e.pending_edit_json,''), COALESCE(e.pending_edit_submitted_at,0), COALESCE(e.image_ai_generated,0), e.email_verified, COALESCE((SELECT image_ai_generated FROM event_series WHERE id = e.series_id), 0), COALESCE((SELECT cadence FROM event_series WHERE id = e.series_id), ''), COALESCE(json(e.timetable_tracks),''), COALESCE(json(e.timetable_room_order),''), COALESCE(e.reservation_requested,0), COALESCE((SELECT attribution FROM fetch_sources WHERE id = e.fetch_source_id), ''), COALESCE((SELECT licence FROM fetch_sources WHERE id = e.fetch_source_id), ''), COALESCE((SELECT terms_url FROM fetch_sources WHERE id = e.fetch_source_id), ''), COALESCE((SELECT COALESCE(fs.url,'')||char(31)||COALESCE(so.name,'')||char(31)||COALESCE(so.website,'')||char(31)||COALESCE(fs.last_fetched_at,0) FROM fetch_sources fs LEFT JOIN organizations so ON so.id = fs.organization_id WHERE fs.id = e.fetch_source_id), ''), COALESCE((SELECT CAST(SUM(CASE WHEN type IN ('ride_offer','ride_request') THEN 1 ELSE 0 END) AS TEXT)||','||CAST(SUM(CASE WHEN type IN ('sleep_offer','sleep_request') THEN 1 ELSE 0 END) AS TEXT)||','||CAST(SUM(CASE WHEN type IN ('ticket_offer','ticket_request') THEN 1 ELSE 0 END) AS TEXT)||','||CAST(SUM(CASE WHEN type IN ('lost_item','found_item') THEN 1 ELSE 0 END) AS TEXT) FROM contact_posts WHERE event_id=e.id AND email_verified=1 AND expires_at>strftime('%s','now')),'0,0,0,0'), COALESCE((SELECT MAX(CAST(strftime('%s',created_at) AS INTEGER)) FROM contact_posts WHERE event_id=e.id AND email_verified=1 AND expires_at>strftime('%s','now')),0), COALESCE(l.accessibility_note,''), COALESCE(e.attendance_mode,'offline'), COALESCE(e.online_url,''), COALESCE(e.import_rejected,0), COALESCE(e.source_missing_handled,0), COALESCE((SELECT url FROM event_remote_images ri WHERE ri.event_id = e.id AND ri.status = 'approved' ORDER BY ri.updated_at DESC LIMIT 1), ''), COALESCE((SELECT alt FROM event_remote_images ri WHERE ri.event_id = e.id AND ri.status = 'approved' ORDER BY ri.updated_at DESC LIMIT 1), ''), COALESCE((SELECT note_id FROM event_remote_images ri WHERE ri.event_id = e.id AND ri.status = 'approved' ORDER BY ri.updated_at DESC LIMIT 1), ''), ` + venueUncheckedSQL + `, e.suggestion_group_id FROM events e LEFT JOIN locations l ON e.location_id = l.id LEFT JOIN (SELECT ed.event_id, GROUP_CONCAT(d.name,',') AS dance_names FROM event_dances ed JOIN dances d ON d.id=ed.dance_id GROUP BY ed.event_id) dn ON dn.event_id = e.id LEFT JOIN locations lp ON l.parent_id = lp.id LEFT JOIN organizations o ON e.organization_id = o.id`

// boolToInt is the SQLite integer for a flag column.
func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// errNoLiveMusicWithMusicians: an event that lists musicians has live music, so
// it cannot also be marked "no live music" (#1612). The UI keeps the two apart;
// the API refuses the combination as a safety net.
var errNoLiveMusicWithMusicians = errors.New("an event with listed musicians cannot be marked as no live music")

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

// boolParam converts a "true"/"false" query param string to a SQLite integer.
func boolParam(s string) int {
	if s == "true" {
		return 1
	}
	return 0
}

// eventImageURL returns the API path for an event's image if the cache knows one exists.
func eventImageURL(id int) string {
	if hasImage(id) {
		return fmt.Sprintf("/api/v1/images/%d", id)
	}
	return ""
}

// scanner is satisfied by both *sql.Row and *sql.Rows.
type scanner interface {
	Scan(dest ...any) error
}

// rescheduleThresholdSeconds matches the ±3h dedup tolerance used elsewhere
// (see threeHours in insertEvent): a start_time shift smaller than this is
// treated as a minor time correction, not a genuine reschedule (#927).
const rescheduleThresholdSeconds = int64(3 * 60 * 60)

// isReschedule reports whether a start_time change on an existing event
// should be recorded as a reschedule (events.previous_start_time / JSON-LD
// EventRescheduled). Only fires for events that were already published and
// not cancelled before the edit, and only for shifts >= rescheduleThresholdSeconds.
func isReschedule(oldStart, newStart int64, wasPublished, wasCancelled bool) bool {
	if !wasPublished || wasCancelled || oldStart <= 0 || newStart == oldStart {
		return false
	}
	diff := newStart - oldStart
	if diff < 0 {
		diff = -diff
	}
	return diff >= rescheduleThresholdSeconds
}

// scanEventRow decodes one row from the eventListSelect query.
// setEventGeohash fills an event location's geohash from its coordinates
// when the row carries none (after a room inherited its building's).
func setEventGeohash(loc *Location) {
	if loc.Geohash == "" && loc.Latitude != nil && loc.Longitude != nil {
		loc.Geohash = geohashEncode(*loc.Latitude, *loc.Longitude, 7)
	}
}

// queryEvents runs an eventListSelect query and returns its events with room
// locations resolved (#2295). The buildings are looked up in one query after
// rows is closed, never while it still holds its connection.
func queryEvents(q querier, query string, args ...any) ([]Event, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	var events []Event
	for rows.Next() {
		e, err := scanEventRow(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		events = append(events, e)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	resolveEventLocations(q, events)
	return events, nil
}

// scanOneEvent is scanEventRow for a single row: Scan has released the
// connection, so the building can be looked up right away.
func scanOneEvent(q querier, row *sql.Row) (Event, error) {
	e, err := scanEventRow(row)
	if err != nil {
		return e, err
	}
	resolveEventLocations(q, []Event{e})
	return e, nil
}

// resolveEventLocations gives every event in a room its building's address,
// coordinates, parking and name (#687), with one query for all buildings.
// Must not run while a rows of the same pool is open (#2295).
func resolveEventLocations(q querier, events []Event) {
	var ids []any
	seen := map[int]bool{}
	for _, e := range events {
		if e.Location != nil && e.Location.ParentID != nil && !seen[*e.Location.ParentID] {
			seen[*e.Location.ParentID] = true
			ids = append(ids, *e.Location.ParentID)
		}
	}
	if len(ids) == 0 {
		return
	}
	rows, err := q.Query(`SELECT `+locationCols+`
		FROM locations l LEFT JOIN location_organizations lo ON l.id=lo.location_id
		WHERE l.id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")+`) GROUP BY l.id`, ids...)
	if err != nil {
		return
	}
	parents := map[int]Location{}
	for rows.Next() {
		var p Location
		if scanLocation(rows, &p) == nil {
			parents[p.ID] = p
		}
	}
	rows.Close()
	for _, e := range events {
		loc := e.Location
		if loc == nil || loc.ParentID == nil {
			continue
		}
		if p, ok := parents[*loc.ParentID]; ok {
			adoptParent(loc, &p)
			setEventGeohash(loc)
		}
	}
}

func scanEventRow(s scanner) (Event, error) {
	var event Event
	var loc Location
	var noLiveMusicInt int
	var hasBallInt, hasWorkshopInt, hasFestivalInt, isCancelledInt, isPublishedInt, bookingEnabledInt, imageAIGeneratedInt, emailVerifiedInt, seriesImageAIGeneratedInt, reservationRequestedInt int
	var locAttrsJSON, evtAttrsJSON string
	var startEpoch, endEpoch, changedAtEpoch int64
	var orgID, locID sql.NullInt64
	var uid sql.NullString
	var danceNamesCSV string
	var locLat, locLng sql.NullFloat64
	var createdByID, seriesID, duplicateOfID, locParentID, previousStartTime sql.NullInt64
	var needsDuplicateReviewInt int
	var pendingEditSubmittedEpoch int64
	var boardCountsStr, sourceCreditRaw string
	var boardLatestAt int64
	var venueUncheckedInt int
	var suggestionGroupID sql.NullInt64
	if err := s.Scan(&event.ID, &uid, &event.Title, &event.Description, &startEpoch, &endEpoch,
		&hasBallInt, &hasWorkshopInt, &hasFestivalInt, &isCancelledInt, &noLiveMusicInt, &event.TagsJSON, &isPublishedInt,
		&event.ShortCode, &event.URL, &event.Source, &event.CreatedAt, &loc.Location,
		&loc.ShortName, &loc.Address, &loc.Zipcode, &orgID,
		&event.PricingJSON, &locID, &loc.Town, &loc.Country, &loc.CountryCode, &loc.Region,
		&locLat, &locLng, &event.WorkshopDifficulty, &event.BookingURL,
		&event.Availability, &event.TicketsTotal, &bookingEnabledInt, &danceNamesCSV,
		&changedAtEpoch, &event.ChangedBy, &event.FetchSourceID, &event.Food, &event.Drink,
		&locAttrsJSON, &evtAttrsJSON,
		&event.ContactName, &event.ContactEmail,
		&loc.Parking, &loc.FloorCondition, &event.FloorCondition,
		&createdByID, &loc.OsmID, &loc.OsmType, &loc.Geohash, &seriesID,
		&needsDuplicateReviewInt, &duplicateOfID, &locParentID, &previousStartTime,
		&event.SuggesterEmail, &event.SuggesterName, &event.PendingEditJSON, &pendingEditSubmittedEpoch,
		&imageAIGeneratedInt, &emailVerifiedInt, &seriesImageAIGeneratedInt, &event.SeriesCadence, &event.TimetableTracksJSON, &event.TimetableRoomOrderJSON, &reservationRequestedInt,
		&event.SourceAttribution, &event.SourceLicence, &event.SourceTermsURL, &sourceCreditRaw,
		&boardCountsStr, &boardLatestAt, &loc.AccessibilityNote,
		&event.AttendanceMode, &event.OnlineURL, &event.ImportRejected, &event.SourceMissing, &event.RemoteImageURL, &event.RemoteImageAlt, &event.RemoteImageSource, &venueUncheckedInt, &suggestionGroupID); err != nil {
		return Event{}, err
	}
	if previousStartTime.Valid {
		event.PreviousStartTime = epochToLocal(previousStartTime.Int64)
	}
	applySourceCredit(&event, sourceCreditRaw)
	if pendingEditSubmittedEpoch > 0 {
		event.PendingEditSubmittedAt = epochToLocal(pendingEditSubmittedEpoch)
	}
	event.NeedsDuplicateReview = needsDuplicateReviewInt == 1
	event.VenueUnchecked = venueUncheckedInt == 1 && isPublishedInt == 0
	if duplicateOfID.Valid {
		v := int(duplicateOfID.Int64)
		event.DuplicateOfID = &v
	}
	if suggestionGroupID.Valid {
		v := int(suggestionGroupID.Int64)
		event.SuggestionGroupID = &v
	}
	if seriesID.Valid {
		v := int(seriesID.Int64)
		event.SeriesID = &v
	}
	if createdByID.Valid {
		v := int(createdByID.Int64)
		event.CreatedByID = &v
	}
	event.ChangedAtEpoch = changedAtEpoch
	if changedAtEpoch > 0 {
		event.ChangedAt = epochToLocal(changedAtEpoch)
	}
	if uid.Valid {
		event.UID = uid.String
	}
	event.StartTime = epochToLocal(startEpoch)
	event.EndTime = epochToLocal(endEpoch)
	event.HasBall = hasBallInt == 1
	event.HasWorkshop = hasWorkshopInt == 1
	event.HasFestival = hasFestivalInt == 1
	event.IsCancelled = isCancelledInt == 1
	event.NoLiveMusic = noLiveMusicInt == 1
	event.IsPublished = isPublishedInt == 1
	event.BookingEnabled = bookingEnabledInt == 1
	event.ImageAIGenerated = imageAIGeneratedInt == 1
	event.EmailVerified = emailVerifiedInt == 1
	event.SeriesImageAIGenerated = seriesImageAIGeneratedInt == 1
	event.ReservationRequested = reservationRequestedInt == 1
	if boardCountsStr != "0,0,0,0" && boardCountsStr != "" {
		event.BoardCounts = boardCountsStr
	}
	event.BoardLatestAt = boardLatestAt
	if evtAttrsJSON != "" && evtAttrsJSON != "{}" {
		json.Unmarshal([]byte(evtAttrsJSON), &event.Attributes)
	}
	event.ImageURL = eventImageURL(event.ID)
	if event.SeriesID != nil {
		event.SeriesImageURL = seriesImageURL(*event.SeriesID)
	}
	if orgID.Valid {
		v := int(orgID.Int64)
		event.OrganizationID = &v
	}
	if locID.Valid {
		id := int(locID.Int64)
		event.LocationID = &id
		loc.ID = id
		if locParentID.Valid {
			v := int(locParentID.Int64)
			loc.ParentID = &v
		}
		if locLat.Valid {
			v := locLat.Float64
			loc.Latitude = &v
		}
		if locLng.Valid {
			v := locLng.Float64
			loc.Longitude = &v
		}
		if locAttrsJSON != "" && locAttrsJSON != "{}" {
			json.Unmarshal([]byte(locAttrsJSON), &loc.Attributes)
		}
		// A room (loc.ParentID set) inherits address/coordinates from its
		// building at read time (#687), but not here: scanEventRow may run
		// inside an open rows loop, and a second query there needs a second
		// pooled connection — parallel list requests deadlocked the pool
		// (#2295). Callers resolve afterwards: queryEvents / scanOneEvent.
		setEventGeohash(&loc)
		event.Location = &loc
	}
	if event.TagsJSON != "" {
		event.Tags = strings.Split(event.TagsJSON, ",")
	}
	if event.PricingJSON != "" {
		var p Pricing
		if json.Unmarshal([]byte(event.PricingJSON), &p) == nil {
			event.Pricing = &p
		}
	}
	if event.TimetableTracksJSON != "" {
		json.Unmarshal([]byte(event.TimetableTracksJSON), &event.TimetableTracks)
	}
	// #1174: no custom tracks set on this event — expose the default palette
	// so every consumer (admin editor, future export) always sees an
	// effective list, without needing to know about the fallback itself.
	if len(event.TimetableTracks) == 0 {
		event.TimetableTracks = defaultTimetableTracks
	}
	if event.TimetableRoomOrderJSON != "" {
		json.Unmarshal([]byte(event.TimetableRoomOrderJSON), &event.TimetableRoomOrder)
	}
	if danceNamesCSV != "" {
		event.DanceNames = strings.Split(danceNamesCSV, ",")
	}
	return event, nil
}

// getEventByID loads a single event by primary key using the shared eventListSelect query.
func getEventByID(q querier, id int) (Event, error) {
	return scanOneEvent(q, q.QueryRow(eventListSelect+" WHERE e.id = ?", id))
}

// ── iCal helpers ───────────────────────────────────────────────────────────

// attachURL returns the canonical event URL from a vevent.
// The iCal URL: property is preferred; ATTACH http(s) values are the fallback.
func attachURL(event *ics.VEvent) string {
	if p := event.GetProperty(ics.ComponentPropertyUrl); p != nil {
		v := strings.TrimSpace(p.Value)
		if strings.HasPrefix(v, "http://") || strings.HasPrefix(v, "https://") {
			return v
		}
	}
	for _, prop := range event.GetProperties(ics.ComponentPropertyAttach) {
		if strings.HasPrefix(prop.Value, "http://") || strings.HasPrefix(prop.Value, "https://") {
			return prop.Value
		}
	}
	return ""
}

// addEventToCalendar appends one Event to an iCal calendar object.
func addEventToCalendar(cal *ics.Calendar, event Event) {
	vevent := cal.AddEvent(fmt.Sprintf("event-%d@go-calendar", event.ID))
	vevent.SetSummary(event.Title)
	if desc := icalDescriptionWithOnline(event.Description, event.AttendanceMode, event.OnlineURL); desc != "" {
		vevent.SetDescription(desc)
	}
	if start, err := time.Parse(time.RFC3339, event.StartTime); err == nil {
		vevent.SetProperty(ics.ComponentPropertyDtStart, start.UTC().Format("20060102T150405Z"))
	}
	if end, err := time.Parse(time.RFC3339, event.EndTime); err == nil {
		vevent.SetProperty(ics.ComponentPropertyDtEnd, end.UTC().Format("20060102T150405Z"))
	}
	if event.Location != nil && event.Location.Location != "" {
		vevent.SetLocation(event.Location.Location)
	} else if event.AttendanceMode == "online" {
		vevent.SetLocation("Online")
	}
	addICalConference(vevent, event.AttendanceMode, event.OnlineURL)
}

// addICalConference adds the RFC 7986 CONFERENCE property for an online or
// hybrid event's link (#2044).
func addICalConference(vevent *ics.VEvent, mode, onlineURL string) {
	if onlineURL == "" || (mode != "online" && mode != "mixed") {
		return
	}
	vevent.AddProperty(ics.ComponentProperty("CONFERENCE"), onlineURL,
		ics.WithValue("URI"), &ics.KeyValues{Key: "FEATURE", Value: []string{"VIDEO"}})
}

// icalDescriptionWithOnline appends the online link to the description, for
// calendar apps that ignore CONFERENCE (#2044).
func icalDescriptionWithOnline(desc, mode, onlineURL string) string {
	if onlineURL == "" || (mode != "online" && mode != "mixed") {
		return desc
	}
	line := "Online: " + onlineURL
	if desc == "" {
		return line
	}
	return desc + "\n\n" + line
}

// buildEventsCalendar assembles an ics.Calendar from events, shared by the
// text/calendar and application/calendar+json (jCal, #1153) GET response
// branches — the jCal branch just transcodes the same serialized text via
// icalTextToJCal instead of writing it out directly.
func buildEventsCalendar(events []Event) *ics.Calendar {
	cal := ics.NewCalendar()
	cal.SetMethod(ics.MethodPublish)
	for _, event := range events {
		addEventToCalendar(cal, event)
	}
	return cal
}

// ── query-building helpers ─────────────────────────────────────────────────

func haversineKm(lat1, lon1, lat2, lon2 float64) float64 {
	const R = 6371.0
	dLat := (lat2 - lat1) * math.Pi / 180
	dLon := (lon2 - lon1) * math.Pi / 180
	a := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(lat1*math.Pi/180)*math.Cos(lat2*math.Pi/180)*
			math.Sin(dLon/2)*math.Sin(dLon/2)
	return R * 2 * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))
}

// parseCountryCodes splits a comma-separated country param and validates each code.
// parseIDList reads positive-looking integers from repeated and/or
// comma-separated query values and keeps at most max of them. Parts that are
// not integers are skipped.
func parseIDList(raw []string, max int) []int {
	ids := make([]int, 0, len(raw))
	for _, v := range raw {
		for _, p := range strings.Split(v, ",") {
			if n, err := strconv.Atoi(strings.TrimSpace(p)); err == nil {
				ids = append(ids, n)
				if len(ids) == max {
					return ids
				}
			}
		}
	}
	return ids
}

// maxOrgIDFilter bounds how many organization_id values a single GET
// /api/v1/events call accepts (#1365), protecting the query budget the same
// way wp-dansal's own MAX_ORG_FILTER already bounds its shortcode input.
const maxOrgIDFilter = 10

func parseCountryCodes(param string) ([]string, error) {
	if param == "" {
		return nil, nil
	}
	parts := strings.Split(param, ",")
	codes := make([]string, 0, len(parts))
	for _, p := range parts {
		code := strings.TrimSpace(p)
		if !validCountryCode(code) || code == "" {
			return nil, fmt.Errorf("invalid country_code %q: must be 2 uppercase letters (e.g. 'DE')", code)
		}
		codes = append(codes, code)
	}
	return codes, nil
}

// applyEventFilters appends shared WHERE clauses from query parameters.
// #2175: a room (a location with parent_id) usually has no coordinates,
// country or town of its own and inherits the building's at read time
// (eventListSelect). Filters must compare the same inherited values, so every
// query using these expressions joins the parent as lp (eventLocationJoins).
const (
	evLatSQL     = "COALESCE(l.latitude, lp.latitude)"
	evLonSQL     = "COALESCE(l.longitude, lp.longitude)"
	evCountrySQL = "COALESCE(NULLIF(l.country_code,''), lp.country_code)"
	evTownSQL    = "COALESCE(NULLIF(l.town,''), lp.town)"
	evRegionSQL  = "COALESCE(NULLIF(l.region,''), lp.region)"

	eventLocationJoins = "LEFT JOIN locations l ON e.location_id = l.id LEFT JOIN locations lp ON l.parent_id = lp.id"
)

// applyEventFilters appends the list filters of the query string to query.
// The query must join the event's location as l and its parent as lp
// (eventLocationJoins), as eventListSelect does.
func applyEventFilters(r *http.Request, query *string, args *[]any) error {
	q := r.URL.Query()

	if title := q.Get("title"); title != "" {
		*query += ` AND e.title LIKE ? ESCAPE '\'`
		*args = append(*args, "%"+escapeLike(title)+"%")
	}
	if desc := q.Get("description"); desc != "" {
		*query += ` AND e.description LIKE ? ESCAPE '\'`
		*args = append(*args, "%"+escapeLike(desc)+"%")
	}
	if v := q.Get("start_time_after"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			*query += " AND e.start_time > ?"
			*args = append(*args, n)
		}
	}
	if v := q.Get("start_time_before"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			*query += " AND e.start_time < ?"
			*args = append(*args, n)
		}
	}
	if loc := q.Get("location"); loc != "" {
		*query += ` AND l.location LIKE ? ESCAPE '\'`
		*args = append(*args, "%"+escapeLike(loc)+"%")
	}
	// ?has_ball, ?has_workshop, ?has_festival are kept as aliases for backward
	// compatibility; they map to their canonical tag equivalents.
	if q.Get("has_ball") == "true" {
		*query += " AND EXISTS (SELECT 1 FROM event_tags et WHERE et.event_id = e.id AND et.tag = 'bal-folk')"
	}
	if q.Get("has_workshop") == "true" {
		*query += " AND EXISTS (SELECT 1 FROM event_tags et WHERE et.event_id = e.id AND et.tag = 'workshop')"
	}
	if q.Get("has_festival") == "true" {
		*query += " AND EXISTS (SELECT 1 FROM event_tags et WHERE et.event_id = e.id AND et.tag = 'festival')"
	}
	// #2362: tag=a,b = any of the tags.
	if tags := parseValueList(q.Get("tag"), maxListFilter); len(tags) > 0 {
		*query += " AND EXISTS (SELECT 1 FROM event_tags et WHERE et.event_id = e.id AND et.tag IN (" + sqlPlaceholders(len(tags)) + "))"
		for _, t := range tags {
			*args = append(*args, t)
		}
	}
	if country := q.Get("country"); country != "" {
		codes, err := parseCountryCodes(country)
		if err != nil {
			return err
		}
		*query += " AND " + evCountrySQL + " IN (" + sqlPlaceholders(len(codes)) + ")"
		for _, c := range codes {
			*args = append(*args, c)
		}
	}
	if v := q.Get("musician_id"); v != "" {
		*query += " AND (EXISTS (SELECT 1 FROM event_musicians em WHERE em.event_id = e.id AND em.musician_id = ?) OR EXISTS (SELECT 1 FROM timetable_entries t WHERE t.event_id = e.id AND t.musician_id = ?))"
		*args = append(*args, v, v)
	}
	if v := q.Get("instructor_id"); v != "" {
		*query += " AND (EXISTS (SELECT 1 FROM event_instructors ei WHERE ei.event_id = e.id AND ei.instructor_id = ?) OR EXISTS (SELECT 1 FROM timetable_entries t WHERE t.event_id = e.id AND t.instructor_id = ?))"
		*args = append(*args, v, v)
	}
	// #1584 (maintenance view): event-level performers only, any of the
	// given ids (OR). Repeated or comma-separated, like organization_id.
	// Unlike musician_id, performers listed only in timetable entries don't
	// match.
	if ids := parseIDList(q["event_musician_id"], maxOrgIDFilter); len(ids) > 0 {
		*query += " AND EXISTS (SELECT 1 FROM event_musicians em WHERE em.event_id = e.id AND em.musician_id IN (" + sqlPlaceholders(len(ids)) + "))"
		for _, n := range ids {
			*args = append(*args, n)
		}
	}
	if ids := parseIDList(q["event_instructor_id"], maxOrgIDFilter); len(ids) > 0 {
		*query += " AND EXISTS (SELECT 1 FROM event_instructors ei WHERE ei.event_id = e.id AND ei.instructor_id IN (" + sqlPlaceholders(len(ids)) + "))"
		for _, n := range ids {
			*args = append(*args, n)
		}
	}
	// #1584: "has source" = any feed source recorded (the maintenance view's
	// checkbox). The exact-match source= filter is unchanged.
	if v := q.Get("has_source"); v == "1" || v == "true" {
		*query += " AND COALESCE(e.source, '') <> ''"
	}
	if dance := q.Get("dance"); dance != "" {
		*query += " AND EXISTS (SELECT 1 FROM event_dances ed JOIN dances d ON d.id=ed.dance_id WHERE ed.event_id=e.id AND d.name=?)"
		*args = append(*args, dance)
	}
	if latStr, lonStr, radStr := q.Get("lat"), q.Get("lon"), q.Get("radius_km"); latStr != "" && lonStr != "" && radStr != "" {
		lat, latErr := strconv.ParseFloat(latStr, 64)
		lon, lonErr := strconv.ParseFloat(lonStr, 64)
		radius, radErr := strconv.ParseFloat(radStr, 64)
		if latErr == nil && lonErr == nil && radErr == nil && radius > 0 {
			latDelta := radius / 111.0
			lonDelta := radius / (111.0 * math.Cos(lat*math.Pi/180))
			*query += " AND " + evLatSQL + " BETWEEN ? AND ? AND " + evLonSQL + " BETWEEN ? AND ?"
			*args = append(*args, lat-latDelta, lat+latDelta, lon-lonDelta, lon+lonDelta)
		}
	}
	// Task C: bbox geo filter
	if bboxStr := q.Get("bbox"); bboxStr != "" {
		parts := strings.Split(bboxStr, ",")
		if len(parts) == 4 {
			minLng, e1 := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
			minLat, e2 := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
			maxLng, e3 := strconv.ParseFloat(strings.TrimSpace(parts[2]), 64)
			maxLat, e4 := strconv.ParseFloat(strings.TrimSpace(parts[3]), 64)
			if e1 == nil && e2 == nil && e3 == nil && e4 == nil {
				*query += " AND " + evLatSQL + " BETWEEN ? AND ? AND " + evLonSQL + " BETWEEN ? AND ?"
				*args = append(*args, minLat, maxLat, minLng, maxLng)
			}
		}
	}
	// Task C: geohash filter
	if ghStr := q.Get("geohash"); ghStr != "" {
		minLat, maxLat, minLng, maxLng := geohashBBox(ghStr)
		*query += " AND " + evLatSQL + " BETWEEN ? AND ? AND " + evLonSQL + " BETWEEN ? AND ?"
		*args = append(*args, minLat, maxLat, minLng, maxLng)
	}
	// Task D: type filter (ball, workshop, festival)
	if typeStr := q.Get("type"); typeStr != "" {
		types := strings.Split(typeStr, ",")
		var typeClauses []string
		for _, t := range types {
			switch strings.TrimSpace(t) {
			case "ball":
				typeClauses = append(typeClauses, "e.has_ball=1")
			case "workshop":
				typeClauses = append(typeClauses, "e.has_workshop=1")
			case "festival":
				typeClauses = append(typeClauses, "e.has_festival=1")
			}
		}
		if len(typeClauses) > 0 {
			*query += " AND (" + strings.Join(typeClauses, " OR ") + ")"
		}
	}
	// Task D: dance_id filter
	if v := q.Get("dance_id"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			*query += " AND EXISTS (SELECT 1 FROM event_dances ed WHERE ed.event_id=e.id AND ed.dance_id=?)"
			*args = append(*args, n)
		}
	}
	// Task D: difficulty filter
	if v := q.Get("difficulty"); v != "" {
		*query += " AND e.workshop_difficulty=?"
		*args = append(*args, v)
	}
	// Task D: pricing=free filter
	if v := q.Get("pricing"); v == "free" {
		*query += ` AND json_extract(e.pricing,'$.type')='free'`
	}
	// Task D: wheelchair filter
	if q.Get("wheelchair") == "1" {
		*query += ` AND json_extract(e.attributes,'$.wheelchair')=1`
	}
	// #2044: online filter — "online" = online or hybrid, "offline" = hide
	// online-only events (hybrid ones still have a place).
	switch q.Get("online") {
	case "online":
		*query += " AND COALESCE(e.attendance_mode,'offline') IN ('online','mixed')"
	case "offline":
		*query += " AND COALESCE(e.attendance_mode,'offline') <> 'online'"
	}
	// Task D: bookable filter
	if q.Get("bookable") == "1" {
		*query += " AND e.booking_enabled=1"
	}
	// Task D: is_cancelled filter
	if q.Get("is_cancelled") == "1" {
		*query += " AND e.is_cancelled=1"
	}
	// #1365: accept organization_id either repeated (?organization_id=1&organization_id=2)
	// or comma-separated (?organization_id=1,2), same as location_id below —
	// lets a client like wp-dansal's remote_events shortcode (which shows
	// events from up to MAX_ORG_FILTER orgs) fetch them in one request
	// instead of fanning out one request per org.
	if raw := q["organization_id"]; len(raw) > 0 {
		ids := parseIDList(raw, maxOrgIDFilter)
		if len(ids) > 0 {
			*query += " AND e.organization_id IN (" + sqlPlaceholders(len(ids)) + ")"
			for _, n := range ids {
				*args = append(*args, n)
			}
		}
	}
	if v := q.Get("location_id"); v != "" {
		parts := strings.Split(v, ",")
		ids := make([]int, 0, len(parts))
		for _, p := range parts {
			if n, err := strconv.Atoi(strings.TrimSpace(p)); err == nil {
				ids = append(ids, n)
			}
		}
		if len(ids) > 0 {
			*query += " AND e.location_id IN (" + sqlPlaceholders(len(ids)) + ")"
			for _, n := range ids {
				*args = append(*args, n)
			}
		}
	}
	if v := q.Get("series_id"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			*query += " AND e.series_id = ?"
			*args = append(*args, n)
		}
	}
	if v := q.Get("created_after"); v != "" {
		*query += " AND e.created_at >= ?"
		*args = append(*args, v)
	}
	if v := q.Get("source"); v != "" {
		*query += " AND e.source = ?"
		*args = append(*args, v)
	}
	// ?town=Berlin — case-insensitive match on the location's town field.
	// Inherits parent location town (lp.town) when the primary location is a room.
	if town := q.Get("town"); town != "" {
		*query += " AND LOWER(COALESCE(NULLIF(l.town,''), lp.town, '')) = LOWER(?)"
		*args = append(*args, town)
	}
	// #2363: region=a,b — any of the raw region values, case-insensitive,
	// a room inheriting the building's (clients merge spellings themselves).
	if regions := parseValueList(q.Get("region"), maxListFilter); len(regions) > 0 {
		*query += " AND LOWER(COALESCE(" + evRegionSQL + ", '')) IN (" + sqlPlaceholders(len(regions)) + ")"
		for _, rg := range regions {
			*args = append(*args, strings.ToLower(rg))
		}
	}
	return nil
}

// maxListFilter caps the values of a comma-separated list filter.
const maxListFilter = 30

// parseValueList splits a comma-separated filter value, trims and drops
// empty entries and duplicates, keeping at most max.
func parseValueList(raw string, max int) []string {
	var out []string
	seen := map[string]bool{}
	for _, p := range strings.Split(raw, ",") {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] || len(p) > 100 {
			continue
		}
		seen[p] = true
		out = append(out, p)
		if len(out) == max {
			break
		}
	}
	return out
}

// applyListPagination appends "ORDER BY <orderBy> LIMIT ? OFFSET ?" to a list query.
// orderBy is a literal SQL fragment (never user-supplied).
func applyListPagination(r *http.Request, orderBy string, query *string, args *[]any) {
	q := r.URL.Query()
	limit, offset := 100, 0
	if l := q.Get("limit"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 && parsed <= 1000 {
			limit = parsed
		}
	}
	if o := q.Get("offset"); o != "" {
		if parsed, err := strconv.Atoi(o); err == nil && parsed >= 0 {
			offset = parsed
		}
	}
	*query += " ORDER BY " + orderBy + " LIMIT ? OFFSET ?"
	*args = append(*args, limit, offset)
}

// writeTotalCountHeader sets X-Total-Count to the number of rows listQuery
// would return before pagination, by wrapping it as a subquery. Must be
// called with listQuery/args exactly as they stand right before
// applyListPagination appends "ORDER BY ... LIMIT ? OFFSET ?" to the same
// query string and the same two args — call this first (#1510). Silently
// omits the header on a count-query error, matching db.QueryRow usage
// elsewhere in list handlers.
func writeTotalCountHeader(w http.ResponseWriter, listQuery string, args []any) {
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM ("+listQuery+")", args...).Scan(&n); err == nil {
		w.Header().Set("X-Total-Count", strconv.Itoa(n))
	}
}

// GET /api/v1/vocabulary
//
// Empty-string ("") semantics for food/drink/floor_condition/parking:
//   - floor_condition on an event: inherit from the venue's own floor_condition
//   - all other fields, and floor_condition/parking on a location: not set
func getVocabulary(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{
		"event_types": []map[string]string{
			{"key": "ball", "label": "Ball"},
			{"key": "workshop", "label": "Workshop"},
			{"key": "festival", "label": "Festival"},
		},
		"workshop_difficulties": []VocabEntry{
			{"beginner", "workshop_difficulty_beginner"},
			{"advanced", "workshop_difficulty_advanced"},
			{"profi", "workshop_difficulty_profi"},
		},
		"pricing_types": []VocabEntry{
			{"free", "evt_free"},
			{"donation", "evt_donation"},
			{"single", "evt_pricing_single"},
			{"multiple", "evt_pricing_multiple"},
		},
		"attributes": []string{"wheelchair", "bar", "kitchen"},
		"osm_types":  []string{"node", "way", "relation"},
		"food": []VocabEntry{
			{"sold", "food_sold"},
			{"potluck", "food_potluck"},
			{"none", "food_none"},
		},
		"drink": []VocabEntry{
			{"alcohol", "drink_alcohol"},
			{"soft", "drink_soft"},
			{"none", "drink_none"},
		},
		"floor_condition": []VocabEntry{
			{"parquet", "floor_parquet"},
			{"stone", "floor_stone"},
			{"tiles", "floor_tiles"},
			{"grass", "floor_grass"},
			{"sand", "floor_sand"},
			{"pavement", "floor_pavement"},
		},
		"parking": []VocabEntry{
			{"none", "parking_none"},
			{"free", "parking_free"},
			{"paid", "parking_paid"},
		},
		"contact_post_types": []VocabEntry{
			{"ride_offer", "board_ride_offer"},
			{"ride_request", "board_ride_request"},
			{"sleep_offer", "board_sleep_offer"},
			{"sleep_request", "board_sleep_request"},
			{"ticket_offer", "board_ticket_offer"},
			{"ticket_request", "board_ticket_request"},
			{"lost_item", "board_lost_item"},
			{"found_item", "board_found_item"},
		},
		"timetable_entry_types": []VocabEntry{
			{"bal", "tt_type_bal"},
			{"workshop", "tt_type_workshop"},
		},
		// price_labels are suggestions only — Price.Label remains free text
		// with no server-side validation against this list.
		"price_labels": []VocabEntry{
			{"normal", "price_label_normal"},
			{"reduced", "price_label_reduced"},
			{"presale", "price_label_presale"},
			{"member", "price_label_member"},
			{"supporter", "price_label_supporter"},
		},
	})
}

// ── event insert / update ──────────────────────────────────────────────────

func generateShortCode() (string, error) {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", b), nil
}

// urlVal returns nil when s is empty so the DB column stays NULL.
func urlVal(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// titlesFuzzyOverlap reports whether one title is a case-insensitive substring
// of the other (e.g. "ABGESAGT - Tanzabend" contains "Tanzabend"). Used only
// for the low-confidence duplicate-review tier; titles shorter than 8
// characters are excluded since short substrings would match too broadly.
func titlesFuzzyOverlap(a, b string) bool {
	a, b = strings.ToLower(strings.TrimSpace(a)), strings.ToLower(strings.TrimSpace(b))
	if len(a) < 8 || len(b) < 8 {
		return false
	}
	return strings.Contains(a, b) || strings.Contains(b, a)
}

// flagDuplicateReview marks two events as needing admin review for a possible
// merge, and notifies admin users. Best-effort: errors are logged, not fatal,
// since the events themselves were already inserted/updated successfully.
func flagDuplicateReview(q querier, newID, candidateID int, title string) {
	if _, err := q.Exec("UPDATE events SET needs_duplicate_review = 1, duplicate_of_id = ? WHERE id = ?", candidateID, newID); err != nil {
		logging.Errorf("flagDuplicateReview: update new event %d: %v", newID, err)
	}
	if _, err := q.Exec("UPDATE events SET needs_duplicate_review = 1, duplicate_of_id = ? WHERE id = ?", newID, candidateID); err != nil {
		logging.Errorf("flagDuplicateReview: update candidate event %d: %v", candidateID, err)
	}
	go notifyAdminsDuplicateReview(title)
}

// Outcome values returned by insertEvent, describing what happened to the row.
const (
	outcomeNew       = "new"
	outcomeUpdated   = "updated"
	outcomeUnchanged = "unchanged"
)

// ImportCounts tallies insertEvent outcomes across a batch import run.
type ImportCounts struct {
	New       int
	Updated   int
	Unchanged int
	Failed    int
	// TimezoneFallback and Unparsed (#1392) account for events a feed parse
	// could not turn into an importable event. Failed already means the
	// *insert* failed, so parse-time losses need their own counters: an
	// unresolvable TZID is anchored from the feed's VTIMEZONE or the instance
	// zone and imported, while anything still unreadable is dropped. Both are
	// surfaced in the admin run summary so a feed silently degrading no longer
	// imports as if it were empty.
	TimezoneFallback int
	Unparsed         int
	// Filtered (#2028): UIDs the source's category filter dropped this run,
	// so their absence isn't taken for a deletion.
	Filtered []string
	// Incomplete (#2391): why the run did not read the whole source (a page
	// failed, page cap); the missing-event check is skipped.
	Incomplete string
}

// Add tallies a single insertEvent outcome.
func (c *ImportCounts) Add(outcome string) {
	switch outcome {
	case outcomeNew:
		c.New++
	case outcomeUpdated:
		c.Updated++
	case outcomeUnchanged:
		c.Unchanged++
	}
}

// Merge folds another batch's counts into c.
func (c *ImportCounts) Merge(other ImportCounts) {
	c.New += other.New
	c.Updated += other.Updated
	c.Unchanged += other.Unchanged
	c.Failed += other.Failed
	c.Filtered = append(c.Filtered, other.Filtered...)
	if other.Incomplete != "" {
		c.Incomplete = strings.TrimPrefix(c.Incomplete+"; "+other.Incomplete, "; ")
	}
}

// AllNew reports whether every event in the batch was newly inserted.
func (c ImportCounts) AllNew() bool {
	return c.Updated == 0 && c.Unchanged == 0
}

// EventInput is insertEvent's upsert payload. Replaces insertEvent's former
// 28 positional parameters — two call sites passed ~30 positional args each,
// which was easy to get subtly wrong (e.g. transposing two strings) with no
// compiler help (#1008).
type EventInput struct {
	Title, Description                string
	StartTime, EndTime                int64
	LocationID                        int64
	HasBall, HasWorkshop, HasFestival bool
	IsCancelled                       bool
	NoLiveMusic                       bool
	// ConfirmNew (#1637): a manual create (no FetchSourceID) that matches an
	// existing event by URL and start time is inserted as new, flagged for
	// review, rather than refused with duplicateURLError.
	ConfirmNew                  bool
	WorkshopDifficulty          string
	BookingURL                  string
	IsPublished                 bool
	OrganizationID              *int
	UID, URL, Source            string
	SourceLastModified          int64
	ICalSequence                int
	Pricing                     *Pricing
	TimetableTracks             []TimetableTrack
	FetchSourceID               int
	Food, Drink, FloorCondition string
	Attributes                  map[string]bool
	ContactName, ContactEmail   string
	CreatedByID                 *int
	ImageAIGenerated            bool
	ReservationRequested        bool
	// AttendanceMode/OnlineURL (#2044). Empty = not given: a new event is
	// offline, and a feed update keeps what is stored (a feed without
	// online information must not undo a mode set by hand).
	AttendanceMode, OnlineURL string
}

// duplicateURLError is returned by insertEvent when a manual create (no feed
// source) matches an existing event by URL and start time (#1637). Nothing is
// written; the caller reports it so the admin can choose between correcting
// the entry and creating the event anyway.
type duplicateURLError struct {
	ExistingID int
	ShortCode  string
	Title      string
	StartTime  int64
}

func (e *duplicateURLError) Error() string {
	return fmt.Sprintf("an event with this URL and start time already exists (id %d)", e.ExistingID)
}

// writeDuplicateURLConflict answers a refused manual create with 409. The
// matched event's details are included only for callers who may open it
// (admins and members of its organisation): a URL and time match must not
// reveal another organisation's draft.
func writeDuplicateURLConflict(w http.ResponseWriter, dup *duplicateURLError, callerID int, callerRole string) {
	body := map[string]any{"error": "an event with this URL and start time already exists"}
	var orgID sql.NullInt64
	db.QueryRow("SELECT organization_id FROM events WHERE id = ?", dup.ExistingID).Scan(&orgID)
	if callerRole == RoleAdmin || (orgID.Valid && isOrgMember(callerID, int(orgID.Int64))) {
		body["existing_id"] = dup.ExistingID
		body["existing_title"] = dup.Title
		body["existing_start_time"] = dup.StartTime
		body["existing_short_code"] = dup.ShortCode
	}
	writeJSONStatus(w, http.StatusConflict, body)
}

// insertEvent upserts an event. Returns (id, shortCode, outcome, error) where
// outcome is one of outcomeNew/outcomeUpdated/outcomeUnchanged.
// Deduplication runs findExistingEvent's shared 5-tier hierarchy (#1005),
// also used by previewDuplicateStatus so the two paths can't drift.
// insertEvent stores an event or updates the matched one. It also records the
// feed's VEVENT SEQUENCE on the row (#1578), so the next import can skip an
// update when the sequence hasn't moved.
func insertEvent(q querier, in EventInput) (int, string, string, error) {
	id, shortCode, outcome, err := insertEventCore(q, in)
	if err == nil && id > 0 && in.ICalSequence > 0 && outcome != outcomeUnchanged {
		q.Exec("UPDATE events SET ical_sequence = ? WHERE id = ?", in.ICalSequence, id)
	}
	return id, shortCode, outcome, err
}

func insertEventCore(q querier, in EventInput) (int, string, string, error) {
	title := decodeHTMLEntities(in.Title)
	description := decodeHTMLEntities(sanitizeFeedHTML(in.Description))
	startTime, endTime := in.StartTime, in.EndTime
	locationID := in.LocationID
	hasBall, hasWorkshop, hasFestival := in.HasBall, in.HasWorkshop, in.HasFestival
	isCancelled := in.IsCancelled
	noLiveMusic := in.NoLiveMusic
	workshopDifficulty, bookingURL := in.WorkshopDifficulty, in.BookingURL
	isPublished := in.IsPublished
	organizationID := in.OrganizationID
	uid, url, source := in.UID, in.URL, in.Source
	sourceLastModified := in.SourceLastModified
	pricing := in.Pricing
	timetableTracks := in.TimetableTracks
	fetchSourceID := in.FetchSourceID
	food, drink, floorCondition := in.Food, in.Drink, in.FloorCondition
	attributes := in.Attributes
	contactName, contactEmail := in.ContactName, in.ContactEmail
	createdByID := in.CreatedByID
	imageAIGenerated := in.ImageAIGenerated
	attendanceMode, onlineURL := in.AttendanceMode, in.OnlineURL
	insAttendanceMode := attendanceMode
	if insAttendanceMode == "" {
		insAttendanceMode = "offline"
	}
	reservationRequested := in.ReservationRequested

	var uidArg any
	if uid != "" {
		uidArg = uid
	}

	existing, tier, err := findExistingEvent(q, title, url, &startTime, locationID, uid, fetchSourceID)
	if err != nil {
		return 0, "", "", err
	}
	// #2389: the feed re-uses a past event's ID for a new date — that row
	// gives the UID up, before this event takes it.
	if existing.ReusedUIDOf > 0 {
		if err := releaseReusedUID(q, existing.ReusedUIDOf); err != nil {
			return 0, "", "", err
		}
		logging.Infof("import: feed %d reuses the ID of past event %d for a new date; stored as a new event", fetchSourceID, existing.ReusedUIDOf)
	}
	// #1637: a manual create is not a re-send of the event it URL-matches
	// (tier 2 is meant for feed re-imports). Refuse it so the admin decides;
	// with ConfirmNew insert a new event and flag both rows for review.
	if tier == TierURL && fetchSourceID == 0 {
		if !in.ConfirmNew {
			return 0, "", "", &duplicateURLError{
				ExistingID: existing.ID, ShortCode: existing.ShortCode,
				Title: existing.Title, StartTime: existing.StartTime,
			}
		}
		tier = TierLocationReview
	}
	existingID := existing.ID
	existingShortCode := existing.ShortCode
	existingSourceLastModified := existing.SourceLastModified
	existingStartTime := existing.StartTime
	existingIsPublished := existing.IsPublished
	existingIsCancelled := existing.IsCancelled

	// Tier 5 and a tier-3 review (#1424) are review hints, not matches:
	// proceed as if nothing was found, but remember the candidate to flag
	// after insert.
	var duplicateReviewCandidateID int
	lookupErr := sql.ErrNoRows
	if tier.IsReview() {
		duplicateReviewCandidateID = existing.ID
	} else if tier != TierNone {
		lookupErr = nil
	}

	var pricingArg any
	if pricing != nil {
		if b, err := json.Marshal(pricing); err == nil {
			pricingArg = string(b)
		}
	}

	var timetableTracksArg any
	if len(timetableTracks) > 0 {
		if b, err := json.Marshal(timetableTracks); err == nil {
			timetableTracksArg = string(b)
		}
	}

	var locIDArg any
	if locationID != 0 {
		locIDArg = locationID
	}

	var orgIDArg any
	if organizationID != nil {
		orgIDArg = *organizationID
	}

	if lookupErr == nil {
		// Feed SEQUENCE (#1578): an unchanged revision count, with no newer
		// LAST-MODIFIED, means nothing changed. Skip the update.
		var storedSequence int
		q.QueryRow("SELECT COALESCE(ical_sequence, 0) FROM events WHERE id = ?", existingID).Scan(&storedSequence)
		if in.ICalSequence > 0 && in.ICalSequence == storedSequence &&
			(sourceLastModified == 0 || sourceLastModified <= existingSourceLastModified) {
			return existingID, existingShortCode, outcomeUnchanged, nil
		}

		// Skip update when the source tells us nothing has changed since last import.
		if sourceLastModified > 0 && sourceLastModified <= existingSourceLastModified {
			return existingID, existingShortCode, outcomeUnchanged, nil
		}

		var slmArg any
		if sourceLastModified > 0 {
			slmArg = sourceLastModified
		}

		// previous_start_time (#927): only set when this update is a genuine
		// reschedule of an already-published, non-cancelled event; nil otherwise
		// so the COALESCE below leaves any earlier recorded value untouched.
		var previousStartTimeArg any
		if isReschedule(existingStartTime, startTime, existingIsPublished, existingIsCancelled) {
			previousStartTimeArg = existingStartTime
		}

		// A feed re-import (source != ""): decideFeedUpdate says whether to
		// write (#2394). Protects a person's edits; the import's own writes
		// are no manual edit.
		if source != "" {
			ff := feedFieldsOf(in)
			switch decideFeedUpdate(q, existing, sourceLastModified, ff) {
			case feedSkip:
				return existingID, existingShortCode, outcomeUnchanged, nil
			case feedStoreHash:
				if _, err := q.Exec("UPDATE events SET source_hash = ? WHERE id = ?", ff.hash(), existingID); err != nil {
					return 0, "", "", err
				}
				return existingID, existingShortCode, outcomeUnchanged, nil
			case feedKeepEdit:
				logging.Infof("import: event %d was edited by hand; the feed's change is not applied (source %d)", existingID, fetchSourceID)
				return existingID, existingShortCode, outcomeUnchanged, nil
			}
			// Merge update: only overwrite fields where the source provides
			// non-empty content, and preserve user-set fields
			// (has_ball/workshop/festival, is_published, booking_url) that
			// iCal/RSS sources never populate.
			var fsArg any
			if fetchSourceID > 0 {
				fsArg = fetchSourceID
			}
			_, err := q.Exec(`UPDATE events SET
				uid=COALESCE(uid,?),
				title=?,
				description=CASE WHEN ?!='' THEN ? ELSE description END,
				start_time=?, end_time=?,
				location_id=CASE WHEN ?!=0 THEN ? ELSE location_id END,
				is_cancelled=?,
				workshop_difficulty=CASE WHEN ?!='' THEN ? ELSE workshop_difficulty END,
				url=CASE WHEN ? IS NOT NULL THEN ? ELSE url END,
				source_last_modified=?,
				pricing=CASE WHEN ? IS NOT NULL THEN jsonb(?) ELSE pricing END,
				fetch_source_id=COALESCE(?,fetch_source_id),
				organization_id=COALESCE(organization_id,?),
				previous_start_time=COALESCE(?,previous_start_time),
				attendance_mode=CASE WHEN ?!='' THEN ? ELSE attendance_mode END,
				online_url=CASE WHEN ?!='' THEN ? ELSE online_url END,
				source_hash=?,
				email_verified=1
				WHERE id=?`,
				uidArg,
				title,
				description, description,
				startTime, endTime,
				locationID, locationID,
				isCancelled,
				workshopDifficulty, workshopDifficulty,
				urlVal(url), urlVal(url),
				slmArg,
				pricingArg, pricingArg,
				fsArg,
				orgIDArg,
				previousStartTimeArg,
				attendanceMode, attendanceMode,
				onlineURL, onlineURL,
				ff.hash(),
				existingID,
			)
			if err != nil {
				return 0, "", "", err
			}
			checkTitleCancellation(fetchSourceID, existingID, existing.Title, title, isCancelled)
			return existingID, existingShortCode, outcomeUpdated, nil
		}

		var err error
		{
			_, err = q.Exec(
				"UPDATE events SET title=?, description=?, start_time=?, end_time=?, location_id=COALESCE(?,location_id), has_ball=?, has_workshop=?, has_festival=?, is_cancelled=?, workshop_difficulty=?, is_published=CASE WHEN ? THEN is_published ELSE ? END, url=?, source_last_modified=?, pricing=jsonb(?), organization_id=COALESCE(organization_id,?), previous_start_time=COALESCE(?,previous_start_time), attendance_mode=CASE WHEN ?!='' THEN ? ELSE attendance_mode END, online_url=CASE WHEN ?!='' THEN ? ELSE online_url END, email_verified=1 WHERE id=?",
				title, description, startTime, endTime, locIDArg, hasBall, hasWorkshop, hasFestival, isCancelled, workshopDifficulty, fetchSourceID > 0, isPublished, urlVal(url), slmArg, pricingArg, orgIDArg, previousStartTimeArg, attendanceMode, attendanceMode, onlineURL, onlineURL, existingID,
			)
		}
		if err != nil {
			return 0, "", "", err
		}
		checkTitleCancellation(fetchSourceID, existingID, existing.Title, title, isCancelled)
		return existingID, existingShortCode, outcomeUpdated, nil
	}

	var slmArg any
	if sourceLastModified > 0 {
		slmArg = sourceLastModified
	}
	// short_code is pre-computed so the INSERT is a single round-trip (no follow-up UPDATE).
	// Retry up to 5 times on the rare collision of the 4-byte random short code.
	var result sql.Result
	var shortCode string
	insChangedAt := time.Now().UTC().Unix()
	// #1865: attribute a manual insert to its creator; "admin" only when no
	// creator is known.
	insChangedBy := "admin"
	var insChangedByID, insFetchSourceID any
	if fetchSourceID > 0 {
		insChangedBy = "fetch"
		insFetchSourceID = fetchSourceID
	} else if createdByID != nil && *createdByID > 0 {
		insChangedBy = resolveDisplayNameQ(q, *createdByID)
		insChangedByID = *createdByID
	}
	for range 5 {
		shortCode, err = generateShortCode()
		if err != nil {
			return 0, "", "", err
		}
		var sourceArg any
		if source != "" {
			sourceArg = source
		}
		var createdByArg any
		if createdByID != nil {
			createdByArg = *createdByID
		}
		result, err = q.Exec(
			"INSERT INTO events (uid, title, description, start_time, end_time, location_id, has_ball, has_workshop, has_festival, is_cancelled, no_live_music, workshop_difficulty, is_published, organization_id, short_code, url, source, source_last_modified, pricing, booking_url, changed_at, changed_by, changed_by_id, fetch_source_id, food, drink, floor_condition, attributes, contact_name, contact_email, created_by_id, image_ai_generated, email_verified, timetable_tracks, reservation_requested, attendance_mode, online_url) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, jsonb(?), ?, ?, ?, ?, ?, ?, ?, ?, jsonb(?), ?, ?, ?, ?, 1, jsonb(?), ?, ?, ?)",
			uidArg, title, description, startTime, endTime, locIDArg, hasBall, hasWorkshop, hasFestival, isCancelled, noLiveMusic, workshopDifficulty, isPublished, orgIDArg, shortCode, urlVal(url), sourceArg, slmArg, pricingArg, urlVal(bookingURL), insChangedAt, insChangedBy, insChangedByID, insFetchSourceID, food, drink, floorCondition, attrsJSON(attributes), contactName, contactEmail, createdByArg, imageAIGenerated, timetableTracksArg, reservationRequested, insAttendanceMode, onlineURL,
		)
		if err == nil {
			break
		}
		if !strings.Contains(err.Error(), "short_code") {
			return 0, "", "", err
		}
	}
	if err != nil {
		return 0, "", "", err
	}
	id, _ := result.LastInsertId()
	if source != "" {
		q.Exec("UPDATE events SET source_hash = ? WHERE id = ?", feedFieldsOf(in).hash(), id)
	}
	syncEventLocationGeohash(q, int(id))
	if locationID != 0 {
		insertJunctionRow(q, "event_locations", "event_id", "location_id", int(id), locationID)
	}
	if duplicateReviewCandidateID > 0 {
		flagDuplicateReview(q, int(id), duplicateReviewCandidateID, title)
	}
	checkTitleCancellation(fetchSourceID, int(id), "", title, isCancelled)
	return int(id), shortCode, outcomeNew, nil
}

// syncEventLocationGeohash updates location_geohash on an event from its location's coordinates.
// A room without coordinates of its own uses the building's (#2187); an event
// without coordinates at all gets NULL, so a stale value never survives.
// It runs on q so that, inside a transaction, it uses the transaction's
// connection: taking a second connection from the pool while the transaction
// holds one can deadlock the pool under load (#1639).
func syncEventLocationGeohash(q querier, eventID int) {
	var lat, lng sql.NullFloat64
	if err := q.QueryRow(
		`SELECT `+evLatSQL+`, `+evLonSQL+` FROM events e `+eventLocationJoins+` WHERE e.id=?`, eventID,
	).Scan(&lat, &lng); err != nil {
		return
	}
	var gh any // NULL without coordinates
	if lat.Valid && lng.Valid {
		gh = geohashEncode(lat.Float64, lng.Float64, 7)
	}
	q.Exec("UPDATE events SET location_geohash=? WHERE id=?", gh, eventID)
}

// syncLocationEventsGeohash re-syncs location_geohash of every event held at
// locationID or in one of its rooms (#2187). Call it after a location's
// coordinates or parent changed, or after events were moved onto it.
func syncLocationEventsGeohash(q querier, locationID int) {
	rows, err := q.Query(
		`SELECT e.id FROM events e JOIN locations l ON e.location_id = l.id
		 WHERE l.id = ? OR l.parent_id = ?`, locationID, locationID)
	if err != nil {
		logging.Errorf("syncLocationEventsGeohash %d: %v", locationID, err)
		return
	}
	var ids []int
	for rows.Next() {
		var id int
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		syncEventLocationGeohash(q, id)
	}
}

// backfillEventLocationGeohash recomputes location_geohash for every event
// (migration v68, #2187): events in rooms never got one, and events whose
// location's coordinates changed kept the old value.
func backfillEventLocationGeohash() {
	rows, err := db.Query(`SELECT e.id, ` + evLatSQL + `, ` + evLonSQL + `, COALESCE(e.location_geohash,'') FROM events e ` + eventLocationJoins)
	if err != nil {
		logging.Errorf("backfillEventLocationGeohash: %v", err)
		return
	}
	type fix struct {
		id int
		gh any
	}
	var fixes []fix
	for rows.Next() {
		var id int
		var lat, lng sql.NullFloat64
		var cur string
		if rows.Scan(&id, &lat, &lng, &cur) != nil {
			continue
		}
		var want string
		if lat.Valid && lng.Valid {
			want = geohashEncode(lat.Float64, lng.Float64, 7)
		}
		if want == cur {
			continue
		}
		if want == "" {
			fixes = append(fixes, fix{id, nil})
		} else {
			fixes = append(fixes, fix{id, want})
		}
	}
	rows.Close()
	for _, f := range fixes {
		db.Exec("UPDATE events SET location_geohash=? WHERE id=?", f.gh, f.id)
	}
	if len(fixes) > 0 {
		logging.Infof("backfillEventLocationGeohash: %d events updated", len(fixes))
	}
}

// createEventFromRequest inserts or updates all events described by req.
// Returns (events, counts, error) tallying how many events were new/updated/unchanged.
func createEventFromRequest(q querier, req EventCreateRequest, locationID int64, isPublished bool, createdByID *int) ([]Event, ImportCounts, error) {
	syncEventTypeTags(&req.EventWriteRequest)
	var createdEvents []Event
	var counts ImportCounts

	type dateEntry struct {
		description, startTime, endTime string
	}

	var entries []dateEntry
	if len(req.Date) > 0 {
		for _, d := range req.Date {
			desc := d.Description
			if desc == "" {
				desc = req.Description
			}
			entries = append(entries, dateEntry{desc, d.StartTime, d.EndTime})
		}
	} else {
		entries = []dateEntry{{req.Description, req.StartTime, req.EndTime}}
	}

	for _, entry := range entries {
		// #2215: a *fieldError, so the create handler answers 400 naming
		// the field; imports log its text as before.
		startTime, err := parseTimeToUnix(entry.startTime)
		if err != nil {
			return nil, counts, timeFieldError("start_time", entry.startTime, err)
		}
		endTime, err := parseTimeToUnix(entry.endTime)
		if err != nil {
			return nil, counts, timeFieldError("end_time", entry.endTime, err)
		}

		id, shortCode, outcome, err := insertEvent(q, EventInput{
			Title:              req.Title,
			Description:        entry.description,
			StartTime:          startTime,
			EndTime:            endTime,
			LocationID:         locationID,
			HasBall:            req.HasBall,
			HasWorkshop:        req.HasWorkshop,
			HasFestival:        req.HasFestival,
			IsCancelled:        req.IsCancelled,
			NoLiveMusic:        req.NoLiveMusic,
			ConfirmNew:         req.CreateAnyway,
			WorkshopDifficulty: req.WorkshopDifficulty,
			BookingURL:         req.BookingURL,
			IsPublished:        isPublished,
			OrganizationID:     req.OrganizationID,
			UID:                req.UID,
			URL:                req.URL,
			Source:             req.Source,
			SourceLastModified: req.SourceLastModified,
			ICalSequence:       req.ICalSequence,
			Pricing:            req.Pricing,
			TimetableTracks:    req.TimetableTracks,
			FetchSourceID:      req.FetchSourceID,
			Food:               req.Food,
			Drink:              req.Drink,
			FloorCondition:     req.FloorCondition,
			Attributes:         req.Attributes,
			ContactName:        req.ContactName,
			ContactEmail:       req.ContactEmail,
			CreatedByID:        createdByID,
			ImageAIGenerated:   req.ImageAIGenerated,
			AttendanceMode:     req.AttendanceMode,
			OnlineURL:          req.OnlineURL,
		})
		if err != nil {
			return nil, counts, err
		}
		counts.Add(outcome)

		if len(req.Musicians) > 0 {
			if _, err := q.Exec("DELETE FROM event_musicians WHERE event_id = ?", id); err != nil {
				return nil, counts, err
			}
			if err := batchInsertPairs(q, "event_musicians", "event_id", "musician_id", id, req.Musicians); err != nil {
				return nil, counts, err
			}
		}
		if len(req.Instructors) > 0 {
			if _, err := q.Exec("DELETE FROM event_instructors WHERE event_id = ?", id); err != nil {
				return nil, counts, err
			}
			if err := batchInsertPairs(q, "event_instructors", "event_id", "instructor_id", id, req.Instructors); err != nil {
				return nil, counts, err
			}
		}
		if len(req.Dances) > 0 {
			if _, err := q.Exec("DELETE FROM event_dances WHERE event_id = ?", id); err != nil {
				return nil, counts, err
			}
			if err := batchInsertPairs(q, "event_dances", "event_id", "dance_id", id, req.Dances); err != nil {
				return nil, counts, err
			}
		}
		if err := syncEventTags(q, id, req.Tags); err != nil {
			return nil, counts, err
		}

		event, err := getEventByID(q, id)
		if err != nil {
			return nil, counts, err
		}
		event.ShortCode = shortCode
		createdEvents = append(createdEvents, event)
	}

	return createdEvents, counts, nil
}

// userOrgSet returns the set of organization IDs the user is a member of.
func userOrgSet(userID int) map[int]bool {
	rows, err := db.Query("SELECT organization_id FROM organization_members WHERE user_id = ?", userID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	orgs := make(map[int]bool)
	for rows.Next() {
		var id int
		rows.Scan(&id)
		orgs[id] = true
	}
	return orgs
}

// annotateEditable sets Editable, Cancelable and Deletable on each event based
// on the caller's role.
// editable/cancelable: admin=any; user/publisher=own orgs.
// deletable: admin=any; user/publisher=own orgs, and only within
// eventDeletionDeadline (see deleteEvent).
// The org membership set is fetched once to avoid N+1 queries.
func annotateEditable(events []Event, userRole string, userID int) {
	isAdmin := userRole == RoleAdmin
	var memberOrgs map[int]bool
	if userRole == RoleUser || userRole == RolePublisher {
		memberOrgs = userOrgSet(userID)
	}
	for i := range events {
		inOrg := memberOrgs != nil && events[i].OrganizationID != nil && memberOrgs[*events[i].OrganizationID]
		editable := isAdmin || inOrg
		cancelable := editable
		deletable := isAdmin || (inOrg && withinDeletionDeadline(events[i]))
		events[i].Editable = &editable
		events[i].Cancelable = &cancelable
		events[i].Deletable = &deletable
	}
}

// withinDeletionDeadline reports whether event's CreatedAt/StartTime are
// still inside the non-admin deletion window (see eventDeletionDeadline).
func withinDeletionDeadline(event Event) bool {
	createdUnix, err := parseTimeToUnix(event.CreatedAt)
	if err != nil {
		return false
	}
	startUnix, err := parseTimeToUnix(event.StartTime)
	if err != nil {
		return false
	}
	deadline := eventDeletionDeadline(time.Unix(createdUnix, 0), time.Unix(startUnix, 0))
	return !time.Now().After(deadline)
}

// fetchEventMusicians returns musicians linked to an event via event_musicians.
func fetchEventMusicians(eventID int) ([]Musician, error) {
	rows, err := db.Query(
		`SELECT m.id, m.bandname, COALESCE(m.short_name,''), COALESCE(m.internetsite,''),
		 COALESCE(m.description,''), COALESCE(m.mbid,''), COALESCE(m.wikidata_id,''),
		 COALESCE(m.discogs_id,''), m.created_at
		 FROM musicians m JOIN event_musicians em ON m.id = em.musician_id
		 WHERE em.event_id = ? ORDER BY m.bandname`,
		eventID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var musicians []Musician
	for rows.Next() {
		var m Musician
		if err := rows.Scan(&m.ID, &m.Bandname, &m.ShortName, &m.Internetsite, &m.Description,
			&m.MBID, &m.WikidataID, &m.DiscogsID, &m.CreatedAt); err != nil {
			return nil, err
		}
		m.ImageURL = musicianImageURL(m.ID)
		musicians = append(musicians, m)
	}
	return musicians, nil
}

// attachMusiciansToEvents batch-fetches musicians for all events in the slice
// with a single SQL query and attaches them in place. Used by getEvents when
// ?with_musicians=true is set — O(1) queries for an N-event list.
func attachMusiciansToEvents(events []Event) {
	if len(events) == 0 {
		return
	}
	ids := make([]any, len(events))
	idx := make(map[int]int, len(events)) // event ID → slice index
	for i, e := range events {
		ids[i] = e.ID
		idx[e.ID] = i
	}
	placeholders := make([]byte, 0, len(ids)*2)
	for i := range ids {
		if i > 0 {
			placeholders = append(placeholders, ',')
		}
		placeholders = append(placeholders, '?')
	}
	rows, err := db.Query(
		`SELECT em.event_id, m.id, m.bandname, COALESCE(m.short_name,'')
		 FROM musicians m JOIN event_musicians em ON m.id = em.musician_id
		 WHERE em.event_id IN (`+string(placeholders)+`) ORDER BY em.event_id, m.bandname`,
		ids...,
	)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var eventID int
		var m Musician
		if err := rows.Scan(&eventID, &m.ID, &m.Bandname, &m.ShortName); err != nil {
			continue
		}
		if i, ok := idx[eventID]; ok {
			events[i].Musicians = append(events[i].Musicians, m)
		}
	}
}

// attachInstructorsToEvents is attachMusiciansToEvents for instructors
// (?with_instructors=true, #2105): one query for the whole list, and only id
// and name, so a list never exposes contact details.
func attachInstructorsToEvents(events []Event) {
	if len(events) == 0 {
		return
	}
	ids := make([]any, len(events))
	idx := make(map[int]int, len(events))
	for i, e := range events {
		ids[i] = e.ID
		idx[e.ID] = i
	}
	rows, err := db.Query(
		`SELECT ei.event_id, i.id, i.name
		 FROM instructors i JOIN event_instructors ei ON i.id = ei.instructor_id
		 WHERE ei.event_id IN (`+sqlPlaceholders(len(ids))+`) ORDER BY ei.event_id, i.name`,
		ids...,
	)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var eventID int
		var in Instructor
		if err := rows.Scan(&eventID, &in.ID, &in.Name); err != nil {
			continue
		}
		if i, ok := idx[eventID]; ok {
			events[i].Instructors = append(events[i].Instructors, in)
		}
	}
}

// syncEventTypeTags reconciles has_ball / has_workshop / has_festival with the
// tags slice so that either source of truth (explicit booleans from importers,
// or tag slugs from the web UI) produces consistent DB state.
//
// Booleans → tags: if an importer set HasBall=true without including "bal-folk"
// in Tags, we add the tag. Likewise for workshop and festival.
// Tags → booleans: after the tag list is complete the booleans are re-derived
// so that tags are always authoritative.
// The "workshop" catch-all tag is added whenever any specific workshop tag is
// present, enabling a single ?tag=workshop filter later.
func syncEventTypeTags(w *EventWriteRequest) {
	has := func(slug string) bool {
		return slices.Contains(w.Tags, slug)
	}
	add := func(slug string) {
		if !has(slug) {
			w.Tags = append(w.Tags, slug)
		}
	}
	// booleans → tags (for importers that set booleans directly)
	if w.HasBall {
		add("bal-folk")
	}
	if w.HasFestival {
		add("festival")
	}
	if w.HasWorkshop && !has("dance-workshop") && !has("musician-workshop") && !has("workshop") {
		add("workshop")
	}
	// tags → booleans (tags are now authoritative)
	w.HasBall = has("bal-folk")
	w.HasFestival = has("festival")
	w.HasWorkshop = has("dance-workshop") || has("musician-workshop") || has("workshop")
	// ensure workshop catch-all is always present when any workshop tag is set
	if w.HasWorkshop {
		add("workshop")
	}
}

// batchInsertPairs inserts (leftID, rightVal) rows into a junction table with
// a single multi-row INSERT, avoiding one query per row.
func batchInsertPairs[T any](q querier, table, leftCol, rightCol string, leftID int, rightVals []T) error {
	if len(rightVals) == 0 {
		return nil
	}
	placeholders := make([]string, len(rightVals))
	args := make([]any, 0, len(rightVals)*2)
	for i, v := range rightVals {
		placeholders[i] = "(?, ?)"
		args = append(args, leftID, v)
	}
	_, err := q.Exec("INSERT OR IGNORE INTO "+table+" ("+leftCol+", "+rightCol+") VALUES "+strings.Join(placeholders, ","), args...)
	return err
}

// syncEventTags replaces all event_tags rows for eventID with the given tags.
func syncEventTags(q querier, eventID int, tags []string) error {
	if _, err := q.Exec("DELETE FROM event_tags WHERE event_id = ?", eventID); err != nil {
		return err
	}
	clean := make([]string, 0, len(tags))
	for _, tag := range tags {
		if t := strings.TrimSpace(tag); t != "" {
			clean = append(clean, t)
		}
	}
	return batchInsertPairs(q, "event_tags", "event_id", "tag", eventID, clean)
}

// fetchEventLocation returns the primary location for an event as a full
// Location object (including OrganizationIDs via location_organizations).
func fetchEventLocation(eventID int) ([]Location, error) {
	const sel = `SELECT l.id, l.location, COALESCE(l.short_name,''), COALESCE(l.address,''),
		COALESCE(l.zipcode,''), COALESCE(l.town,''), COALESCE(l.country,''),
		COALESCE(l.country_code,''), COALESCE(l.region,''), l.latitude,
		l.longitude, COALESCE(l.internetsite,''), l.osm_id, COALESCE(l.osm_type,''),
		COALESCE(l.geohash,''), COALESCE(l.wikidata_id,''), COALESCE(l.mb_place_id,''),
		l.created_at, COALESCE(GROUP_CONCAT(lo.organization_id),'')
		FROM locations l
		LEFT JOIN location_organizations lo ON l.id=lo.location_id
		JOIN events e ON l.id=e.location_id
		WHERE e.id=? GROUP BY l.id`
	var loc Location
	var orgIDsStr string
	var lat, lng sql.NullFloat64
	err := db.QueryRow(sel, eventID).Scan(
		&loc.ID, &loc.Location, &loc.ShortName, &loc.Address,
		&loc.Zipcode, &loc.Town, &loc.Country, &loc.CountryCode, &loc.Region, &lat, &lng,
		&loc.Internetsite, &loc.OsmID, &loc.OsmType,
		&loc.Geohash, &loc.WikidataID, &loc.MBPlaceID,
		&loc.CreatedAt, &orgIDsStr,
	)
	if err != nil {
		return nil, err
	}
	if lat.Valid {
		v := lat.Float64
		loc.Latitude = &v
	}
	if lng.Valid {
		v := lng.Float64
		loc.Longitude = &v
	}
	if loc.Geohash == "" && loc.Latitude != nil && loc.Longitude != nil {
		loc.Geohash = geohashEncode(*loc.Latitude, *loc.Longitude, 7)
	}
	loc.OrganizationIDs = parseOrgIDs(orgIDsStr)
	return []Location{loc}, nil
}

// fetchEventLocations returns all locations assigned to an event via event_locations,
// including the primary. Used by getEvent to populate Event.Locations.
func fetchEventLocations(eventID int) ([]Location, error) {
	const sel = `SELECT l.id, l.location, COALESCE(l.short_name,''), COALESCE(l.address,''),
		COALESCE(l.zipcode,''), COALESCE(l.town,''), COALESCE(l.country,''),
		COALESCE(l.country_code,''), COALESCE(l.region,''), l.latitude,
		l.longitude, COALESCE(l.internetsite,''), l.osm_id, COALESCE(l.osm_type,''),
		COALESCE(l.geohash,''), COALESCE(l.wikidata_id,''), COALESCE(l.mb_place_id,''),
		l.created_at, COALESCE(GROUP_CONCAT(lo.organization_id),'')
		FROM locations l
		LEFT JOIN location_organizations lo ON l.id=lo.location_id
		JOIN event_locations el ON l.id=el.location_id
		WHERE el.event_id=? GROUP BY l.id`
	rows, err := db.Query(sel, eventID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var locs []Location
	for rows.Next() {
		var loc Location
		var orgIDsStr string
		var lat, lng sql.NullFloat64
		if err := rows.Scan(
			&loc.ID, &loc.Location, &loc.ShortName, &loc.Address,
			&loc.Zipcode, &loc.Town, &loc.Country, &loc.CountryCode, &loc.Region, &lat, &lng,
			&loc.Internetsite, &loc.OsmID, &loc.OsmType,
			&loc.Geohash, &loc.WikidataID, &loc.MBPlaceID,
			&loc.CreatedAt, &orgIDsStr,
		); err != nil {
			return nil, err
		}
		if lat.Valid {
			v := lat.Float64
			loc.Latitude = &v
		}
		if lng.Valid {
			v := lng.Float64
			loc.Longitude = &v
		}
		if loc.Geohash == "" && loc.Latitude != nil && loc.Longitude != nil {
			loc.Geohash = geohashEncode(*loc.Latitude, *loc.Longitude, 7)
		}
		loc.OrganizationIDs = parseOrgIDs(orgIDsStr)
		locs = append(locs, loc)
	}
	return locs, rows.Err()
}

// ── HTTP handlers ──────────────────────────────────────────────────────────

// GET /api/v1/events
func getEvents(w http.ResponseWriter, r *http.Request) {
	accept := r.Header.Get("Accept")
	callerID, userRole := callerFromRequest(r)
	isAuthorizedAdmin := userRole == RoleUser || userRole == RoleAdmin || userRole == RolePublisher

	// Short-code lookup for public clients (e.g. ?code=a1b2c3d4).
	if !isAuthorizedAdmin {
		if shortCode := r.URL.Query().Get("code"); shortCode != "" {
			w.Header().Set("Content-Type", "application/json")
			event, err := scanOneEvent(db, db.QueryRow(
				eventListSelect+" WHERE e.short_code = ? AND e.is_published = 1", shortCode,
			))
			if !rowOr404(w, err, "Event not found") {
				return
			}
			json.NewEncoder(w).Encode(event)
			return
		}
	}

	// Built as a bare WHERE clause (not eventListSelect+WHERE) so the count
	// query below can reuse it without pulling in eventListSelect's
	// correlated subqueries/dance-name join, which COUNT(*) never needs
	// (#1247) — applyEventFilters only ever appends to *query as an opaque
	// string, so it works identically whether that prefix is the full SELECT
	// or just "WHERE ...".
	// #1272: is_published is the sole visibility gate now — email_verified no
	// longer restricts anything by default. It's still tracked (and still
	// flipped by a suggester confirming, or by the #982 startup backfill for
	// feed-imported events), just no longer required to see or publish an
	// event; admins can still narrow to just one state via ?email_verified=.
	where := "WHERE 1=1"
	args := []any{}

	if isAuthorizedAdmin {
		switch r.URL.Query().Get("email_verified") {
		case "false":
			where += " AND e.email_verified = 0"
		case "true":
			where += " AND e.email_verified = 1"
		}
		// #1427: the admin "possible duplicates" view filtered in memory after
		// fetching at most one page (oldest first with include_past), so on an
		// instance with more events than that page, flagged future events
		// never showed up. Filter here, before LIMIT.
		if r.URL.Query().Get("needs_duplicate_review") == "true" {
			where += " AND e.needs_duplicate_review = 1"
		}
		// #1986: same truncation for the "not verified" view (unpublished or
		// carrying a pending edit) — filter before LIMIT.
		if r.URL.Query().Get("not_verified") == "true" {
			where += " AND (e.is_published = 0 OR COALESCE(e.pending_edit_json, '') <> '')"
		}
		// #2003: the "no venue" worklist — events without a real location.
		// #2026: imported events awaiting review / rejected.
		where += importReviewFilter(r.URL.Query().Get("import_review"))
		// #2369: one review inbox queue, same clause as its count.
		where += reviewQueueWhere[r.URL.Query().Get("review_queue")]
		where += sourceMissingFilter(r.URL.Query().Get("source_missing"))
		if r.URL.Query().Get("no_location") == "true" {
			// An online-only event has no venue by design (#2044).
			where += " AND e.location_id IS NULL AND COALESCE(e.attendance_mode,'offline') <> 'online'"
		}
	}

	// #2043: ?collection={slug} applies a saved collection's filter. Its
	// own edits don't show in the whole-table fingerprint below, so a
	// collection request skips that shortcut.
	var coll *Collection
	if ref := r.URL.Query().Get("collection"); ref != "" {
		c, err := getCollectionByRef(ref)
		if errors.Is(err, errCollectionNotFound) {
			writeError(w, "Collection not found", http.StatusNotFound)
			return
		}
		if err != nil {
			writeInternalError(w, err)
			return
		}
		coll = &c
	}

	if !isAuthorizedAdmin {
		where += " AND e.is_published = 1"
		// Cache fingerprint for public clients: count + latest creation time.
		if coll == nil && !strings.Contains(accept, "text/calendar") {
			if checkPublicCacheHeaders(w, r, "SELECT COUNT(*), MAX(COALESCE(datetime(changed_at,'unixepoch'), created_at)) FROM events WHERE is_published = 1") {
				return
			}
		}
	} else if v := r.URL.Query().Get("is_published"); v != "" {
		where += " AND e.is_published = ?"
		args = append(args, boolParam(v))
		// Publisher may only see unpublished events belonging to their own org.
		if userRole == RolePublisher && boolParam(v) == 0 {
			where += " AND e.organization_id IN (SELECT organization_id FROM organization_members WHERE user_id = ?)"
			args = append(args, callerID)
		}
	} else if userRole == RolePublisher {
		// No is_published filter supplied: restrict publisher's view of unpublished events to their org.
		where += " AND (e.is_published = 1 OR e.organization_id IN (SELECT organization_id FROM organization_members WHERE user_id = ?))"
		args = append(args, callerID)
	}

	// Exclude past events by default; authorized users can opt in with include_past=true.
	if r.URL.Query().Get("include_past") != "true" {
		where += " AND e.end_time >= ?"
		args = append(args, time.Now().Unix())
	}

	if v := r.URL.Query().Get("end_time_after"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			where += " AND e.end_time > ?"
			args = append(args, n)
		}
	}
	if v := r.URL.Query().Get("end_time_before"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			where += " AND e.end_time < ?"
			args = append(args, n)
		}
	}

	if err := applyEventFilters(r, &where, &args); err != nil {
		writeError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if coll != nil {
		applyCollectionFilter(coll.Filter, time.Now(), &where, &args)
	}

	// Total count ignoring LIMIT/OFFSET, so clients (e.g. the index page) can tell
	// pagination truncated the result. Doesn't account for the in-Go geo radius
	// post-filter below, since that can't be expressed in the count query.
	// Only the event's location and its parent are joined (#2175: the geo,
	// country and town filters compare the room's inherited values) — never
	// the organizations (o) or dance-name (dn) joins that eventListSelect's
	// full column list needs.
	var totalCount int
	var maxChanged sql.NullInt64
	db.QueryRow("SELECT COUNT(*), MAX(e.changed_at) FROM events e "+eventLocationJoins+" "+where, args...).Scan(&totalCount, &maxChanged)

	// #1364: authenticated (role/org-scoped) lists get their own private
	// ETag validator over the caller's own filtered+counted result set —
	// e.g. wp-dansal's org-scoped pull sync (?organization_id=...) can now
	// send If-None-Match and get a 304 instead of the full payload every
	// poll. This is deliberately separate from the public branch's own
	// checkPublicCacheHeaders above: that one is a public, whole-table
	// fingerprint safe to cache shared; this one depends on the caller's
	// role/org membership, so it's marked private and skipped for
	// alternate representations (ICS/Atom/OpenActive) the same way the
	// public branch already skips text/calendar.
	if isAuthorizedAdmin && !strings.Contains(accept, "text/calendar") {
		etag := fmt.Sprintf(`"%d-%d"`, totalCount, maxChanged.Int64)
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", "private, no-cache")
		if httpcond.ETagMatches(r.Header.Get("If-None-Match"), etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}

	// #1437: ?order=desc flips to newest-first, for a venue page's "most
	// recent N past events" (ascending + limit would give the OLDEST N
	// instead). Defaults to the existing ascending order so every other
	// caller is unaffected.
	orderBy := "e.start_time ASC"
	if r.URL.Query().Get("order") == "desc" {
		orderBy = "e.start_time DESC"
	}
	query := eventListSelect + " " + where
	applyListPagination(r, orderBy, &query, &args)

	events, err := queryEvents(db, query, args...)
	if err != nil {
		writeInternalError(w, err)
		return
	}

	annotateEditable(events, userRole, callerID)

	// Batch-attach musicians when the caller opts in (?with_musicians=true).
	// A single query fetches all musicians for all events in the result set —
	// O(1) extra query regardless of list length.
	if r.URL.Query().Get("with_musicians") == "true" && len(events) > 0 {
		attachMusiciansToEvents(events)
	}
	if r.URL.Query().Get("with_instructors") == "true" && len(events) > 0 {
		attachInstructorsToEvents(events)
	}

	// Post-filter with haversine when a geo radius was requested.
	if latStr, lonStr, radStr := r.URL.Query().Get("lat"), r.URL.Query().Get("lon"), r.URL.Query().Get("radius_km"); latStr != "" && lonStr != "" && radStr != "" {
		lat, latErr := strconv.ParseFloat(latStr, 64)
		lon, lonErr := strconv.ParseFloat(lonStr, 64)
		radius, radErr := strconv.ParseFloat(radStr, 64)
		if latErr == nil && lonErr == nil && radErr == nil && radius > 0 {
			filtered := events[:0]
			for _, ev := range events {
				if ev.Location != nil && ev.Location.Latitude != nil && ev.Location.Longitude != nil {
					if haversineKm(lat, lon, *ev.Location.Latitude, *ev.Location.Longitude) <= radius {
						filtered = append(filtered, ev)
					}
				}
			}
			events = filtered
		}
	}
	if coll != nil && coll.Filter.Lat != nil {
		filtered := events[:0]
		for _, ev := range events {
			if collectionInRadius(coll.Filter, ev) {
				filtered = append(filtered, ev)
			}
		}
		events = filtered
	}

	if r.URL.Query().Get("format") == "openactive" {
		out := make([]map[string]any, len(events))
		base := "https://" + r.Host
		for i, e := range events {
			out[i] = buildOpenActiveEvent(e, base)
		}
		writeJSON(w, out)
	} else if strings.Contains(accept, "text/calendar") {
		w.Header().Set("Content-Type", "text/calendar")
		w.Write([]byte(buildEventsCalendar(events).Serialize()))
	} else if strings.Contains(accept, "application/calendar+json") {
		jcal, err := icalTextToJCal(buildEventsCalendar(events).Serialize())
		if err != nil {
			writeInternalError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/calendar+json")
		w.Write(jcal)
	} else if strings.Contains(accept, "application/atom+xml") {
		writeEventsAtom(w, r, events)
	} else {
		w.Header().Set("X-Total-Count", strconv.Itoa(totalCount))
		writeJSON(w, events)
	}
}

func writeEventsAtom(w http.ResponseWriter, r *http.Request, events []Event) {
	host := r.Host
	entries := make([]apiFeedEntry, 0, len(events))
	for _, ev := range events {
		updatedAt := ev.ChangedAt
		if updatedAt == "" {
			updatedAt = ev.CreatedAt
		}
		summary := truncateUTF8(ev.Description, 300)
		e := apiFeedEntry{
			Title:   ev.Title,
			ID:      "https://" + host + "/api/v1/events/" + strconv.Itoa(ev.ID),
			Updated: atomTimeStr(updatedAt),
			Summary: summary,
		}
		href := ev.URL
		if href == "" {
			href = "https://" + host + "/events/" + strconv.Itoa(ev.ID)
		}
		e.Links = append(e.Links, apiFeedLink{Rel: "alternate", Href: href})
		entries = append(entries, e)
	}
	writeAtom(w, apiFeed{
		XMLNS:   "http://www.w3.org/2005/Atom",
		Title:   "Events",
		ID:      "https://" + r.Host + "/api/v1/events",
		Updated: atomTime(0),
		Entries: entries,
	})
}

// eventRequestsFromICalText parses RFC 5545 calendar text into
// EventCreateRequests, writing badFormatMsg as a 400 on a parse failure or
// "No events found in iCal file" when parsing succeeds but yields nothing.
// Shared by the text/calendar and application/calendar+json (jCal, #1153)
// POST branches — the jCal branch transcodes to iCal text via
// jcalToICalText first, so both end up going through the identical
// extraction below rather than two parallel implementations.
func eventRequestsFromICalText(w http.ResponseWriter, r *http.Request, icsText, badFormatMsg string) ([]EventCreateRequest, []*ics.VEvent, bool) {
	cal, _, err := parseICalendar(strings.NewReader(icsText))
	if err != nil {
		writeError(w, badFormatMsg, http.StatusBadRequest)
		return nil, nil, false
	}
	var icalOrgID *int
	if s := r.URL.Query().Get("organization_id"); s != "" {
		if v, err2 := strconv.Atoi(s); err2 == nil {
			icalOrgID = &v
		}
	}
	requests, vevents := veventsToEventRequests(cal.Events(), icalOrgID)
	if len(requests) == 0 {
		writeError(w, "No events found in iCal file", http.StatusBadRequest)
		return nil, nil, false
	}
	return requests, vevents, true
}

// veventsToEventRequests converts parsed VEVENTs into EventCreateRequests,
// expanding RRULE occurrences and falling back to icalOrgID when a VEVENT
// has no ORGANIZER dansal recognizes.
func veventsToEventRequests(events []*ics.VEvent, icalOrgID *int) ([]EventCreateRequest, []*ics.VEvent) {
	var requests []EventCreateRequest
	var vevents []*ics.VEvent
	for _, event := range events {
		startT, err := event.GetStartAt()
		if err != nil {
			continue
		}
		endT := icalEventEnd(event, startT)
		if p := event.GetProperty(ics.ComponentPropertySummary); p == nil || p.Value == "" {
			continue
		}

		orgID := icalOrgID
		if orgID == nil {
			// Not inside a transaction here, so the shared pool is the right querier.
			var err error
			orgID, err = ensureOrgFromOrganizer(db, event)
			if err != nil {
				logging.Warnf("iCal organiser for event %q not linked: %v", event.GetProperty(ics.ComponentPropertySummary).Value, err)
				orgID = nil
			}
		}
		var isCancelled bool
		if p := event.GetProperty(ics.ComponentPropertyStatus); p != nil {
			isCancelled = p.Value == "CANCELLED"
		}
		baseUID := event.GetProperty(ics.ComponentPropertyUniqueId)
		var baseUIDStr string
		if baseUID != nil {
			baseUIDStr = baseUID.Value
		}

		// DESCRIPTION is optional (RFC 5545); a VEVENT without one used to
		// panic here.
		var description string
		if p := event.GetProperty(ics.ComponentPropertyDescription); p != nil {
			description = p.Value
		}

		occs, _ := expandRRuleOccurrences(event, startT, endT)
		if occs == nil {
			occs = [][2]time.Time{{startT, endT}}
		}

		for _, occ := range occs {
			uid := baseUIDStr
			if len(occs) > 1 && !occ[0].Equal(startT) {
				uid = fmt.Sprintf("%s_%d", baseUIDStr, occ[0].UTC().Unix())
			}
			requests = append(requests, EventCreateRequest{
				UID: uid,
				EventWriteRequest: EventWriteRequest{
					Title:          event.GetProperty(ics.ComponentPropertySummary).Value,
					Description:    description,
					StartTime:      occ[0].UTC().Format(time.RFC3339),
					EndTime:        occ[1].UTC().Format(time.RFC3339),
					IsCancelled:    isCancelled,
					Tags:           parseICalCategories(event),
					URL:            attachURL(event),
					OrganizationID: orgID,
					// parseICalLocation is the same "Apple structured location,
					// else plain LOCATION+GEO" logic this used to reimplement
					// inline — but that copy had drifted from it (missing the
					// X-STREET-ADDRESS/X-POSTAL-CODE/X-LOCALITY extraction,
					// and the LOCATION value wasn't run through
					// icalUnescapeText), #1243.
					Location: parseICalLocation(event),
				},
			})
			last := &requests[len(requests)-1]
			last.AttendanceMode, last.OnlineURL = parseICalOnline(event, &last.Location)
			vevents = append(vevents, event)
		}
	}
	return requests, vevents
}

// POST /api/v1/events
func createEvent(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	callerID, callerRole := callerFromRequest(r)
	isPublished := callerRole == RoleUser || callerRole == RoleAdmin || callerRole == RolePublisher

	contentType := r.Header.Get("Content-Type")
	var requests []EventCreateRequest
	var vevents []*ics.VEvent

	if contentType == "application/json" {
		body, ok := readBodyOrError(w, r)
		if !ok {
			return
		}
		var arrayReqs []EventCreateRequest
		if err := json.Unmarshal(body, &arrayReqs); err == nil && len(arrayReqs) > 0 && arrayReqs[0].Title != "" {
			requests = arrayReqs
		} else {
			var singleReq EventCreateRequest
			if err := json.Unmarshal(body, &singleReq); err != nil {
				writeError(w, "Invalid JSON: must be a single event object or array of events", http.StatusBadRequest)
				return
			}
			requests = []EventCreateRequest{singleReq}
		}
	} else if contentType == "text/calendar" {
		body, ok := readBodyOrError(w, r)
		if !ok {
			return
		}
		reqs, ves, ok2 := eventRequestsFromICalText(w, r, string(body), "Invalid iCal format")
		if !ok2 {
			return
		}
		requests, vevents = reqs, ves
	} else if contentType == "application/calendar+json" {
		body, ok := readBodyOrError(w, r)
		if !ok {
			return
		}
		icsText, err := jcalToICalText(body)
		if err != nil {
			writeError(w, "Invalid jCal format: "+err.Error(), http.StatusBadRequest)
			return
		}
		reqs, ves, ok2 := eventRequestsFromICalText(w, r, icsText, "Invalid jCal format")
		if !ok2 {
			return
		}
		requests, vevents = reqs, ves
	} else {
		writeError(w, "Content-Type must be application/json, text/calendar, or application/calendar+json", http.StatusUnsupportedMediaType)
		return
	}

	// syncEventTypeTags is not called here — createEventFromRequest already
	// calls it per-request (#1015), and nothing between here and that call
	// depends on the synced tags/booleans.
	for _, req := range requests {
		if !validFood(req.Food) {
			writeError(w, "invalid food value", http.StatusBadRequest)
			return
		}
		if !validDrink(req.Drink) {
			writeError(w, "invalid drink value", http.StatusBadRequest)
			return
		}
		if !validFloorCondition(req.FloorCondition) {
			writeError(w, "invalid floor_condition value", http.StatusBadRequest)
			return
		}
	}
	for i := range requests {
		if msg := normalizeAttendance(&requests[i].AttendanceMode, &requests[i].OnlineURL); msg != "" {
			writeError(w, msg, http.StatusBadRequest)
			return
		}
	}

	if callerRole != RoleAdmin {
		checked := make(map[int]bool)
		for _, req := range requests {
			if req.OrganizationID == nil {
				writeError(w, "organization_id is required", http.StatusBadRequest)
				return
			}
			orgID := *req.OrganizationID
			member, seen := checked[orgID]
			if !seen {
				member = isOrgMember(callerID, orgID)
				checked[orgID] = member
			}
			if !member {
				writeError(w, "Forbidden: not a member of the specified organization", http.StatusForbidden)
				return
			}
		}
	}

	tx, err := db.Begin()
	if err != nil {
		writeInternalError(w, err)
		return
	}
	defer tx.Rollback()

	var allCreatedEvents []Event
	// Feed images are fetched after the commit (#1708), not inside the transaction.
	type pendingImage struct {
		eventID int
		vevent  *ics.VEvent
	}
	var pendingImages []pendingImage
	var totalCounts ImportCounts
	for i, req := range requests {
		if req.NoLiveMusic && len(req.Musicians) > 0 {
			writeError(w, errNoLiveMusicWithMusicians.Error(), http.StatusBadRequest)
			return
		}
		locationID, err := resolveLocationID(tx, req.LocationID, req.Location)
		if err != nil {
			writeInternalError(w, err)
			return
		}

		reqIsPublished := isPublished
		if req.IsPublished != nil {
			reqIsPublished = *req.IsPublished
		}
		createdEvents, counts, err := createEventFromRequest(tx, req, locationID, reqIsPublished, &callerID)
		if err != nil {
			var dup *duplicateURLError
			if errors.As(err, &dup) {
				writeDuplicateURLConflict(w, dup, callerID, callerRole)
				return
			}
			if writeFieldErr(w, err) {
				return
			}
			writeInternalError(w, err)
			return
		}
		totalCounts.Merge(counts)
		allCreatedEvents = append(allCreatedEvents, createdEvents...)
		if i < len(vevents) {
			for _, ev := range createdEvents {
				pendingImages = append(pendingImages, pendingImage{eventID: ev.ID, vevent: vevents[i]})
			}
		}
	}

	if err := tx.Commit(); err != nil {
		writeInternalError(w, err)
		return
	}
	for _, p := range pendingImages {
		attachImagesFromICalEvent(r.Context(), p.eventID, p.vevent)
	}

	webhookAction := "update"
	if totalCounts.AllNew() {
		webhookAction = "create"
	}
	for _, ev := range allCreatedEvents {
		go emitEventWebhook(ev.ID, webhookAction, callerID)
	}

	if totalCounts.AllNew() {
		if len(allCreatedEvents) == 1 {
			w.Header().Set("Location", fmt.Sprintf("/api/v1/events/%d", allCreatedEvents[0].ID))
		}
		w.WriteHeader(http.StatusCreated)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	json.NewEncoder(w).Encode(allCreatedEvents)
}

// GET /api/v1/events/{id}
func getEvent(w http.ResponseWriter, r *http.Request) {
	accept := r.Header.Get("Accept")
	callerID, userRole := callerFromRequest(r)
	id := r.PathValue("id")

	// Unauthenticated callers only see published non-suggestion events.
	var query string
	if userRole != "" {
		query = eventListSelect + " WHERE e.id = ?"
	} else {
		query = eventListSelect + " WHERE e.id = ? AND e.is_published = 1"
	}
	event, err := scanOneEvent(db, db.QueryRow(query, id))
	if err == sql.ErrNoRows {
		// A row that exists but is hidden from this caller (an unpublished
		// draft) is not gone: it may be published later, so answer 404, not
		// 410, which would tell clients the id was deleted (#1634).
		var exists int
		if db.QueryRow("SELECT 1 FROM events WHERE id = ?", id).Scan(&exists) == nil {
			writeError(w, "Event not found", http.StatusNotFound)
			return
		}
		if idWasAllocated("events", id) {
			writeError(w, "Event is gone", http.StatusGone)
			return
		}
		writeError(w, "Event not found", http.StatusNotFound)
		return
	} else if err != nil {
		writeInternalError(w, err)
		return
	}

	// Only the single-event fetch needs the building's rooms/site-plan (#885,
	// for showing which room each timetable slot is in) — list queries don't
	// pay for this extra per-row query.
	attachSitePlanData(event.Location)

	inOrg := (userRole == RoleUser || userRole == RolePublisher) && event.OrganizationID != nil && isOrgMember(callerID, *event.OrganizationID)
	editable := userRole == RoleAdmin || inOrg
	cancelable := editable
	deletable := userRole == RoleAdmin || (inOrg && withinDeletionDeadline(event))
	event.Editable = &editable
	event.Cancelable = &cancelable
	event.Deletable = &deletable

	var (
		timetable      []TimetableEntry
		locs           []Location
		musicians      []Musician
		instructors    []Instructor
		boardUpdatedAt int64
		wg             sync.WaitGroup
	)
	wg.Add(5)
	go func() { defer wg.Done(); timetable, _ = fetchTimetable(db, event.ID) }()
	go func() { defer wg.Done(); locs, _ = fetchEventLocations(event.ID) }()
	go func() { defer wg.Done(); musicians, _ = fetchEventMusicians(event.ID) }()
	go func() { defer wg.Done(); instructors, _ = fetchEventInstructors(event.ID) }()
	go func() { defer wg.Done(); boardUpdatedAt = latestBoardActivity(event.ID) }()
	wg.Wait()
	if len(timetable) > 0 {
		event.Timetable = timetable
	}
	if len(locs) > 0 {
		event.Locations = locs
	}
	if len(musicians) > 0 {
		event.Musicians = musicians
	}
	if len(instructors) > 0 {
		event.Instructors = instructors
	}
	if boardUpdatedAt > 0 {
		event.BoardUpdatedAt = epochToLocal(boardUpdatedAt)
	}
	event.MatrixRoomURL, event.MatrixChat = matrixRoomLink(event.ID, time.Now().Unix()) // #2136, #2159

	w.Header().Set("ETag", etagFromEpoch(event.ChangedAtEpoch))

	if r.URL.Query().Get("format") == "openactive" {
		writeJSON(w, buildOpenActiveEvent(event, "https://"+r.Host))
	} else if strings.Contains(accept, "text/calendar") {
		w.Header().Set("Content-Type", "text/calendar")
		w.Write([]byte(buildEventsCalendar([]Event{event}).Serialize()))
	} else if strings.Contains(accept, "application/calendar+json") {
		jcal, err := icalTextToJCal(buildEventsCalendar([]Event{event}).Serialize())
		if err != nil {
			writeInternalError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/calendar+json")
		w.Write(jcal)
	} else if strings.Contains(accept, "application/atom+xml") {
		writeEventsAtom(w, r, []Event{event})
	} else {
		writeJSON(w, event)
	}
}

// requireExistingOrgMember writes a 403 and returns false unless callerID is
// a member of the org referenced by existingOrgID (existingOrgID being unset
// is always denied — an org-less event isn't "your org's event"). This is
// the single check duplicated (with only variable names differing) across
// event/location/image/suggestion handlers; requireEventOrg builds on it for
// handlers that also need to validate a target org (#1007).
func requireExistingOrgMember(w http.ResponseWriter, callerID int, existingOrgID sql.NullInt64) bool {
	if !existingOrgID.Valid || !isOrgMember(callerID, int(existingOrgID.Int64)) {
		writeError(w, "Forbidden", http.StatusForbidden)
		return false
	}
	return true
}

// requireEventOrg enforces the standard event-mutation access rule that
// recurred, copy-pasted, across updateEvent/patchEvent and others (#1007):
// admin is unrestricted; a publisher/user who belongs to the event's
// current org may keep editing it, and — unless requireTarget is false —
// must also belong to targetOrgID, the org they want the event to end up
// in after this request.
//
// An event with no current org at all is treated as unclaimed rather than
// admin-only (#1275), but *only* when the caller is actively naming a
// target org to claim it into (targetOrgID != nil): the current-org
// membership check is skipped and the caller only needs to belong to
// targetOrgID, so an org member can self-serve claim one of "their"
// unassigned feed-imported events instead of needing an admin for every
// single one. When no target org is named at all — timetableAuthCheck's
// call, which has no target-org concept and always passes targetOrgID =
// nil; or a PUT that simply omits organization_id — an org-less event
// stays untouchable by non-admins exactly as before #1275: there's
// nothing to claim it into, so nothing to check membership of. An event
// that already belongs to a *different* org is unaffected either way —
// that still denies exactly as before.
func requireEventOrg(w http.ResponseWriter, role string, callerID int, existingOrgID sql.NullInt64, targetOrgID *int, requireTarget bool) bool {
	if role == RoleAdmin {
		return true
	}
	if existingOrgID.Valid || targetOrgID == nil {
		if !requireExistingOrgMember(w, callerID, existingOrgID) {
			return false
		}
	}
	if targetOrgID == nil {
		if !requireTarget {
			return true
		}
		writeError(w, "Forbidden: not a member of the target organisation", http.StatusForbidden)
		return false
	}
	if !isOrgMember(callerID, *targetOrgID) {
		writeError(w, "Forbidden: not a member of the target organisation", http.StatusForbidden)
		return false
	}
	return true
}

// PUT /api/v1/events/{id} — full event update
func updateEvent(w http.ResponseWriter, r *http.Request) {
	callerID, userRole := callerFromRequest(r)
	if !requireRole(w, userRole, RoleAdmin, RoleUser, RolePublisher) {
		return
	}
	id, ok := requireIntPathValue(w, r, "id", "invalid id")
	if !ok {
		return
	}

	var req EventWriteRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.NoLiveMusic && len(req.Musicians) > 0 {
		writeError(w, errNoLiveMusicWithMusicians.Error(), http.StatusBadRequest)
		return
	}
	if req.Title == "" {
		writeFieldError(w, "title", fieldRequired, "title is required", http.StatusBadRequest)
		return
	}
	req.Title = decodeHTMLEntities(req.Title)
	req.Description = decodeHTMLEntities(req.Description)
	if err := validateTags(req.Tags); err != nil {
		writeError(w, "invalid tag: "+err.Error(), http.StatusBadRequest)
		return
	}
	if !validFood(req.Food) {
		writeError(w, "invalid food value", http.StatusBadRequest)
		return
	}
	if !validDrink(req.Drink) {
		writeError(w, "invalid drink value", http.StatusBadRequest)
		return
	}
	if !validFloorCondition(req.FloorCondition) {
		writeError(w, "invalid floor_condition value", http.StatusBadRequest)
		return
	}
	if msg := normalizeAttendance(&req.AttendanceMode, &req.OnlineURL); msg != "" {
		writeError(w, msg, http.StatusBadRequest)
		return
	}

	var existingOrgID sql.NullInt64
	var existingCreatedBy sql.NullInt64
	var existingStartTime, existingChangedAt int64
	var existingIsPublished, existingIsCancelled bool
	if err := db.QueryRow("SELECT organization_id, created_by_id, start_time, is_published, is_cancelled, COALESCE(changed_at,0) FROM events WHERE id = ?", id).Scan(
		&existingOrgID, &existingCreatedBy, &existingStartTime, &existingIsPublished, &existingIsCancelled, &existingChangedAt,
	); err == sql.ErrNoRows {
		writeError(w, "Event not found", http.StatusNotFound)
		return
	} else if err != nil {
		writeInternalError(w, err)
		return
	}
	if !requireEventOrg(w, userRole, callerID, existingOrgID, req.OrganizationID, userRole != RolePublisher) {
		return
	}
	if checkIfMatchConflict(w, r, existingChangedAt) {
		return
	}

	startTime, err := parseTimeToUnix(req.StartTime)
	if err != nil {
		fe := timeFieldError("start_time", req.StartTime, err)
		writeFieldError(w, fe.Field, fe.Code, "invalid start_time: "+err.Error(), http.StatusBadRequest)
		return
	}
	endTime, err := parseTimeToUnix(req.EndTime)
	if err != nil {
		endTime = startTime
	}

	tx, err := db.Begin()
	if err != nil {
		writeInternalError(w, err)
		return
	}
	defer tx.Rollback()

	syncEventTypeTags(&req)

	locationID, err := resolveLocationID(tx, req.LocationID, req.Location)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	var locationIDArg any
	if locationID > 0 {
		locationIDArg = locationID
	}

	var pricingArg any
	if req.Pricing != nil {
		if b, err := json.Marshal(req.Pricing); err == nil {
			pricingArg = string(b)
		}
	}
	// timetable_tracks (#1174): PUT is a full-resource replace for most
	// fields, but a plain []TimetableTrack here can't distinguish "the
	// caller omitted this field" from "clear back to default" — unlike
	// Pricing's *Pricing. Only overwrite when the request actually carries
	// tracks, so an ordinary event-edit-form PUT that knows nothing about
	// tracks can't silently wipe an organizer's custom palette.
	var timetableTracksArg any
	if len(req.TimetableTracks) > 0 {
		if b, err := json.Marshal(req.TimetableTracks); err == nil {
			timetableTracksArg = string(b)
		}
	}
	// timetable_room_order (#1278): same "only overwrite when explicitly
	// carried" semantics as timetable_tracks above — an ordinary PUT that
	// knows nothing about room order must not wipe a saved drag order.
	var timetableRoomOrderArg any
	if len(req.TimetableRoomOrder) > 0 {
		if b, err := json.Marshal(req.TimetableRoomOrder); err == nil {
			timetableRoomOrderArg = string(b)
		}
	}
	var orgIDArg any
	if req.OrganizationID != nil {
		orgIDArg = *req.OrganizationID
	}

	changedByUser := resolveDisplayName(callerID)

	var callerIDArg any
	if callerID > 0 {
		callerIDArg = callerID
	}
	var previousStartTimeArg any
	if isReschedule(existingStartTime, startTime, existingIsPublished, existingIsCancelled) {
		previousStartTimeArg = existingStartTime
	}

	if _, err := tx.Exec(
		`UPDATE events SET title=?, description=?, start_time=?, end_time=?, location_id=?,
		 has_ball=?, has_workshop=?, has_festival=?, is_cancelled=?, no_live_music=?, is_published=?,
		 workshop_difficulty=?, url=?, booking_url=?, organization_id=?, pricing=jsonb(?),
		 availability=?, tickets_total=?, booking_enabled=?, reservation_requested=?, food=?, drink=?, floor_condition=?, attributes=jsonb(?),
		 contact_name=?, contact_email=?, image_ai_generated=?, changed_at=?, changed_by=?, changed_by_id=?,
		 previous_start_time=COALESCE(?,previous_start_time),
		 attendance_mode=CASE WHEN ?!='' THEN ? ELSE attendance_mode END,
		 online_url=CASE WHEN ?!='' THEN ? ELSE online_url END,
		 timetable_tracks=CASE WHEN ? IS NOT NULL THEN jsonb(?) ELSE timetable_tracks END,
		 timetable_room_order=CASE WHEN ? IS NOT NULL THEN jsonb(?) ELSE timetable_room_order END WHERE id=?`,
		req.Title, req.Description, startTime, endTime, locationIDArg,
		req.HasBall, req.HasWorkshop, req.HasFestival, req.IsCancelled, req.NoLiveMusic, req.IsPublished,
		req.WorkshopDifficulty, urlVal(req.URL), urlVal(req.BookingURL), orgIDArg, pricingArg,
		req.Availability, req.TicketsTotal, req.BookingEnabled, req.ReservationRequested, req.Food, req.Drink, req.FloorCondition, attrsJSON(req.Attributes),
		req.ContactName, req.ContactEmail, req.ImageAIGenerated, time.Now().UTC().Unix(), changedByUser, callerIDArg,
		previousStartTimeArg, req.AttendanceMode, req.AttendanceMode,
		// online_url follows the mode: given mode → its (possibly empty) link.
		req.AttendanceMode, req.OnlineURL,
		timetableTracksArg, timetableTracksArg, timetableRoomOrderArg, timetableRoomOrderArg, id,
	); err != nil {
		writeInternalError(w, err)
		return
	}

	if _, err := tx.Exec("DELETE FROM event_musicians WHERE event_id = ?", id); err != nil {
		writeError(w, "failed to update musicians", http.StatusInternalServerError)
		return
	}
	if err := batchInsertPairs(tx, "event_musicians", "event_id", "musician_id", id, req.Musicians); err != nil {
		writeError(w, "failed to update musicians", http.StatusInternalServerError)
		return
	}
	if _, err := tx.Exec("DELETE FROM event_instructors WHERE event_id = ?", id); err != nil {
		writeError(w, "failed to update instructors", http.StatusInternalServerError)
		return
	}
	if err := batchInsertPairs(tx, "event_instructors", "event_id", "instructor_id", id, req.Instructors); err != nil {
		writeError(w, "failed to update instructors", http.StatusInternalServerError)
		return
	}
	if _, err := tx.Exec("DELETE FROM event_dances WHERE event_id = ?", id); err != nil {
		writeError(w, "failed to update dances", http.StatusInternalServerError)
		return
	}
	if err := batchInsertPairs(tx, "event_dances", "event_id", "dance_id", id, req.Dances); err != nil {
		writeError(w, "failed to update dances", http.StatusInternalServerError)
		return
	}
	if err := syncEventTags(tx, id, req.Tags); err != nil {
		writeError(w, "failed to update tags", http.StatusInternalServerError)
		return
	}

	syncEventLocationGeohash(tx, id)
	if err := tx.Commit(); err != nil {
		writeInternalError(w, err)
		return
	}
	recheckDuplicatePair(db, id) // #1427: a by-hand fix of date/room/venue resolves the flag

	event, err := getEventByID(db, id)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	if musicians, err := fetchEventMusicians(id); err == nil {
		event.Musicians = musicians
	}
	if instructors, err := fetchEventInstructors(id); err == nil {
		event.Instructors = instructors
	}
	if timetable, err := fetchTimetable(db, id); err == nil {
		event.Timetable = timetable
	}

	emitEventStateWebhooks(id, existingIsPublished, existingIsCancelled, event.IsPublished, event.IsCancelled, callerID)
	writeJSON(w, event)
}

// PATCH /api/v1/events/{id} — partial event update (RFC 7396 JSON Merge Patch)
func patchEvent(w http.ResponseWriter, r *http.Request) {
	if ct := r.Header.Get("Content-Type"); ct != "application/merge-patch+json" {
		writeError(w, "PATCH requires Content-Type: application/merge-patch+json", http.StatusUnsupportedMediaType)
		return
	}
	callerID, userRole := callerFromRequest(r)
	if !requireRole(w, userRole, RoleAdmin, RoleUser, RolePublisher) {
		return
	}
	id, ok := requireIntPathValue(w, r, "id", "invalid id")
	if !ok {
		return
	}

	var req EventMergePatchRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.NoLiveMusic != nil && *req.NoLiveMusic {
		if req.Musicians != nil {
			if len(*req.Musicians) > 0 {
				writeError(w, errNoLiveMusicWithMusicians.Error(), http.StatusBadRequest)
				return
			}
		} else {
			var n int
			db.QueryRow("SELECT COUNT(*) FROM event_musicians WHERE event_id=?", id).Scan(&n)
			if n > 0 {
				writeError(w, errNoLiveMusicWithMusicians.Error(), http.StatusBadRequest)
				return
			}
		}
	}
	if req.Title != nil && *req.Title == "" {
		writeFieldError(w, "title", fieldRequired, "title is required", http.StatusBadRequest)
		return
	}
	if req.Tags != nil {
		if err := validateTags(*req.Tags); err != nil {
			writeError(w, "invalid tag: "+err.Error(), http.StatusBadRequest)
			return
		}
	}
	if req.Food != nil && !validFood(*req.Food) {
		writeError(w, "invalid food value", http.StatusBadRequest)
		return
	}
	if req.Drink != nil && !validDrink(*req.Drink) {
		writeError(w, "invalid drink value", http.StatusBadRequest)
		return
	}
	if req.FloorCondition != nil && !validFloorCondition(*req.FloorCondition) {
		writeError(w, "invalid floor_condition value", http.StatusBadRequest)
		return
	}
	if req.AttendanceMode != nil && *req.AttendanceMode == "" {
		writeError(w, "invalid attendance_mode value (offline, online or mixed)", http.StatusBadRequest)
		return
	}

	var (
		title, description, url, workshopDifficulty, bookingURL, availability string
		food, drink, floorCondition, contactName, contactEmail, attrsRaw      string
		startUnix, endUnix                                                    int64
		hasBall, hasWorkshop, hasFestival, isCancelled, isPublished           bool
		bookingEnabled, reservationRequested                                  bool
		ticketsTotal                                                          int
		existingOrgID, existingLocationID                                     sql.NullInt64
		existingCreatedBy                                                     sql.NullInt64
		pricingRaw                                                            sql.NullString
		ttTracksRaw                                                           sql.NullString
		ttRoomOrderRaw                                                        sql.NullString
		existingChangedAt                                                     int64
		attendanceMode, onlineURL                                             string
	)
	err := db.QueryRow(`SELECT title, description, start_time, end_time, location_id, organization_id,
		has_ball, has_workshop, has_festival, is_cancelled, is_published, COALESCE(url,''), json(pricing),
		COALESCE(workshop_difficulty,''), COALESCE(booking_url,''), COALESCE(availability,''), tickets_total, booking_enabled,
		COALESCE(food,''), COALESCE(drink,''), COALESCE(floor_condition,''), COALESCE(json(attributes),'{}'),
		COALESCE(contact_name,''), COALESCE(contact_email,''), created_by_id, COALESCE(changed_at,0), json(timetable_tracks), json(timetable_room_order),
		COALESCE(reservation_requested,0), COALESCE(attendance_mode,'offline'), COALESCE(online_url,'')
		FROM events WHERE id=?`, id).Scan(
		&title, &description, &startUnix, &endUnix, &existingLocationID, &existingOrgID,
		&hasBall, &hasWorkshop, &hasFestival, &isCancelled, &isPublished, &url, &pricingRaw,
		&workshopDifficulty, &bookingURL, &availability, &ticketsTotal, &bookingEnabled,
		&food, &drink, &floorCondition, &attrsRaw,
		&contactName, &contactEmail, &existingCreatedBy, &existingChangedAt, &ttTracksRaw, &ttRoomOrderRaw,
		&reservationRequested, &attendanceMode, &onlineURL,
	)
	if !rowOr404(w, err, "Event not found") {
		return
	}
	// Captured before startUnix/isPublished/isCancelled are overwritten below by
	// the patch fields, so isReschedule can compare old vs. new start_time (#927).
	oldStartUnix, wasPublished, wasCancelled := startUnix, isPublished, isCancelled

	newOrgID := existingOrgID
	if req.OrganizationID != nil {
		newOrgID = sql.NullInt64{Int64: int64(*req.OrganizationID), Valid: true}
	}
	var newOrgIDArg *int
	if newOrgID.Valid {
		v := int(newOrgID.Int64)
		newOrgIDArg = &v
	}
	// requireTarget=true unconditionally: newOrgIDArg already resolves to the
	// existing org when the request omits organization_id, so it's only nil
	// when the event has no org at all — in which case requireEventOrg
	// (#1275) still denies here too, since with no organization_id in the
	// PATCH body there's nothing for a non-admin to claim the event into.
	if !requireEventOrg(w, userRole, callerID, existingOrgID, newOrgIDArg, true) {
		return
	}
	if checkIfMatchConflict(w, r, existingChangedAt) {
		return
	}

	if req.Title != nil {
		title = decodeHTMLEntities(*req.Title)
	}
	if req.Description != nil {
		description = decodeHTMLEntities(*req.Description)
	}
	if req.StartTime != nil {
		startUnix, err = parseTimeToUnix(*req.StartTime)
		if err != nil {
			fe := timeFieldError("start_time", *req.StartTime, err)
			writeFieldError(w, fe.Field, fe.Code, "invalid start_time: "+err.Error(), http.StatusBadRequest)
			return
		}
	}
	if req.EndTime != nil {
		if v, err := parseTimeToUnix(*req.EndTime); err == nil {
			endUnix = v
		} else {
			endUnix = startUnix
		}
	}
	if req.HasBall != nil {
		hasBall = *req.HasBall
	}
	if req.HasWorkshop != nil {
		hasWorkshop = *req.HasWorkshop
	}
	if req.HasFestival != nil {
		hasFestival = *req.HasFestival
	}
	if req.WorkshopDifficulty != nil {
		workshopDifficulty = *req.WorkshopDifficulty
	}
	if req.IsCancelled != nil {
		isCancelled = *req.IsCancelled
	}
	var nlmArg any
	if req.NoLiveMusic != nil {
		nlmArg = boolToInt(*req.NoLiveMusic)
	}
	if req.IsPublished != nil {
		isPublished = *req.IsPublished
	}
	if req.URL != nil {
		url = *req.URL
	}
	if req.BookingURL != nil {
		bookingURL = *req.BookingURL
	}
	if req.Availability != nil {
		availability = *req.Availability
	}
	if req.TicketsTotal != nil {
		ticketsTotal = *req.TicketsTotal
	}
	if req.BookingEnabled != nil {
		bookingEnabled = *req.BookingEnabled
	}
	if req.ReservationRequested != nil {
		reservationRequested = *req.ReservationRequested
	}
	if req.Food != nil {
		food = *req.Food
	}
	if req.Drink != nil {
		drink = *req.Drink
	}
	if req.FloorCondition != nil {
		floorCondition = *req.FloorCondition
	}
	if req.ContactName != nil {
		contactName = *req.ContactName
	}
	if req.ContactEmail != nil {
		contactEmail = *req.ContactEmail
	}
	if req.AttendanceMode != nil {
		attendanceMode = *req.AttendanceMode
	}
	if req.OnlineURL != nil {
		onlineURL = *req.OnlineURL
	}
	if msg := normalizeAttendance(&attendanceMode, &onlineURL); msg != "" {
		writeError(w, msg, http.StatusBadRequest)
		return
	}
	if req.Attributes != nil {
		attrsRaw = attrsJSON(*req.Attributes)
	}

	var locationIDArg any
	if req.LocationID != nil {
		if *req.LocationID > 0 {
			locationIDArg = *req.LocationID
		}
	} else if existingLocationID.Valid {
		locationIDArg = existingLocationID.Int64
	}

	var pricingArg any
	if req.Pricing != nil {
		if b, err := json.Marshal(req.Pricing); err == nil {
			pricingArg = string(b)
		}
	} else if pricingRaw.Valid && pricingRaw.String != "" {
		pricingArg = pricingRaw.String
	}

	var ttTracksArg any
	if req.TimetableTracks != nil {
		if b, err := json.Marshal(*req.TimetableTracks); err == nil {
			ttTracksArg = string(b)
		}
	} else if ttTracksRaw.Valid && ttTracksRaw.String != "" {
		ttTracksArg = ttTracksRaw.String
	}

	var ttRoomOrderArg any
	if req.TimetableRoomOrder != nil {
		if b, err := json.Marshal(*req.TimetableRoomOrder); err == nil {
			ttRoomOrderArg = string(b)
		}
	} else if ttRoomOrderRaw.Valid && ttRoomOrderRaw.String != "" {
		ttRoomOrderArg = ttRoomOrderRaw.String
	}

	var orgIDArg any
	if newOrgID.Valid {
		orgIDArg = newOrgID.Int64
	}

	// syncEventTypeTags derives tags like "bal-folk"/"workshop"/"festival" from
	// the has_ball/has_workshop/has_festival booleans, so re-run it whenever
	// either the tags or any of those booleans are part of this patch.
	var tagsToSync []string
	syncTags := req.Tags != nil || req.HasBall != nil || req.HasWorkshop != nil || req.HasFestival != nil
	if syncTags {
		if req.Tags != nil {
			tagsToSync = *req.Tags
		} else {
			rows, err := db.Query("SELECT tag FROM event_tags WHERE event_id=?", id)
			if err == nil {
				for rows.Next() {
					var t string
					if rows.Scan(&t) == nil {
						tagsToSync = append(tagsToSync, t)
					}
				}
				rows.Close()
			}
		}
		tmp := EventWriteRequest{HasBall: hasBall, HasWorkshop: hasWorkshop, HasFestival: hasFestival, Tags: tagsToSync}
		syncEventTypeTags(&tmp)
		tagsToSync = tmp.Tags
	}

	changedByUser := resolveDisplayName(callerID)
	var callerIDArg any
	if callerID > 0 {
		callerIDArg = callerID
	}

	tx, err := db.Begin()
	if err != nil {
		writeInternalError(w, err)
		return
	}
	defer tx.Rollback()

	var previousStartTimeArg any
	if isReschedule(oldStartUnix, startUnix, wasPublished, wasCancelled) {
		previousStartTimeArg = oldStartUnix
	}

	if _, err := tx.Exec(
		`UPDATE events SET title=?, description=?, start_time=?, end_time=?, location_id=?,
		 has_ball=?, has_workshop=?, has_festival=?, is_cancelled=?, no_live_music=COALESCE(?, no_live_music), is_published=?,
		 workshop_difficulty=?, url=?, booking_url=?, organization_id=?, pricing=jsonb(?),
		 availability=?, tickets_total=?, booking_enabled=?, reservation_requested=?, food=?, drink=?, floor_condition=?, attributes=jsonb(?),
		 contact_name=?, contact_email=?, changed_at=?, changed_by=?, changed_by_id=?,
		 previous_start_time=COALESCE(?,previous_start_time), timetable_tracks=jsonb(?), timetable_room_order=jsonb(?),
		 attendance_mode=?, online_url=? WHERE id=?`,
		title, description, startUnix, endUnix, locationIDArg,
		hasBall, hasWorkshop, hasFestival, isCancelled, nlmArg, isPublished,
		workshopDifficulty, urlVal(url), urlVal(bookingURL), orgIDArg, pricingArg,
		availability, ticketsTotal, bookingEnabled, reservationRequested, food, drink, floorCondition, attrsRaw,
		contactName, contactEmail, time.Now().UTC().Unix(), changedByUser, callerIDArg,
		previousStartTimeArg, ttTracksArg, ttRoomOrderArg,
		attendanceMode, onlineURL, id,
	); err != nil {
		writeInternalError(w, err)
		return
	}

	if req.Musicians != nil {
		if _, err := tx.Exec("DELETE FROM event_musicians WHERE event_id = ?", id); err != nil {
			writeError(w, "failed to update musicians", http.StatusInternalServerError)
			return
		}
		if err := batchInsertPairs(tx, "event_musicians", "event_id", "musician_id", id, *req.Musicians); err != nil {
			writeError(w, "failed to update musicians", http.StatusInternalServerError)
			return
		}
	}
	if req.Instructors != nil {
		if _, err := tx.Exec("DELETE FROM event_instructors WHERE event_id = ?", id); err != nil {
			writeError(w, "failed to update instructors", http.StatusInternalServerError)
			return
		}
		if err := batchInsertPairs(tx, "event_instructors", "event_id", "instructor_id", id, *req.Instructors); err != nil {
			writeError(w, "failed to update instructors", http.StatusInternalServerError)
			return
		}
	}
	if req.Dances != nil {
		if _, err := tx.Exec("DELETE FROM event_dances WHERE event_id = ?", id); err != nil {
			writeError(w, "failed to update dances", http.StatusInternalServerError)
			return
		}
		if err := batchInsertPairs(tx, "event_dances", "event_id", "dance_id", id, *req.Dances); err != nil {
			writeError(w, "failed to update dances", http.StatusInternalServerError)
			return
		}
	}
	if syncTags {
		if err := syncEventTags(tx, id, tagsToSync); err != nil {
			writeError(w, "failed to update tags", http.StatusInternalServerError)
			return
		}
	}

	syncEventLocationGeohash(tx, id)
	if err := tx.Commit(); err != nil {
		writeInternalError(w, err)
		return
	}
	recheckDuplicatePair(db, id) // #1427: a by-hand fix of date/room/venue resolves the flag

	event, err := getEventByID(db, id)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	if musicians, err := fetchEventMusicians(id); err == nil {
		event.Musicians = musicians
	}
	if instructors, err := fetchEventInstructors(id); err == nil {
		event.Instructors = instructors
	}
	if timetable, err := fetchTimetable(db, id); err == nil {
		event.Timetable = timetable
	}

	emitEventStateWebhooks(id, wasPublished, wasCancelled, event.IsPublished, event.IsCancelled, callerID)
	writeJSON(w, event)
}

// POST /api/v1/events/{id}/publish — set is_published=1.
// Admin/publisher: can publish any event. Regular user: only events assigned to their org.
func publishEvent(w http.ResponseWriter, r *http.Request) {
	callerID, userRole := callerFromRequest(r)
	id := r.PathValue("id")

	if (userRole == RoleAdmin || userRole == RoleUser || userRole == RolePublisher) && !requirePublishable(w, id) {
		return
	}

	if userRole == RoleAdmin {
		// suggester_email has served its purpose (rate-limiting + the
		// verification/manage-link email) once the event is published, and the
		// privacy notice promises minimal retention — clear it here (#944).
		result, err := db.Exec("UPDATE events SET is_published=1, import_rejected=0, email_verified=1, suggester_email='' WHERE id=?", id)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		if n, _ := result.RowsAffected(); n == 0 {
			writeError(w, "Event not found", http.StatusNotFound)
			return
		}
		if eid, err := strconv.Atoi(id); err == nil {
			go emitEventWebhook(eid, "publish", callerID)
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}

	// User and publisher: must belong to the event's org.
	if userRole == RoleUser || userRole == RolePublisher {
		var orgID sql.NullInt64
		if err := db.QueryRow("SELECT organization_id FROM events WHERE id=? AND is_published=0", id).Scan(&orgID); err == sql.ErrNoRows {
			writeError(w, "Event not found", http.StatusNotFound)
			return
		} else if err != nil {
			writeInternalError(w, err)
			return
		}
		if !requireExistingOrgMember(w, callerID, orgID) {
			return
		}
		db.Exec("UPDATE events SET is_published=1, import_rejected=0, email_verified=1, suggester_email='' WHERE id=?", id)
		if eid, err := strconv.Atoi(id); err == nil {
			go emitEventWebhook(eid, "publish", callerID)
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}

	writeError(w, "Forbidden", http.StatusForbidden)
}

// Publish refusal codes (#2366).
const (
	publishVenueUnchecked = "venue_unchecked"  // the venue the suggestion/import created is unchecked
	publishDuplicate      = "duplicate_review" // flagged as a possible duplicate
)

// requirePublishable answers 409 with a field error while the event's venue
// check (#2204, venueUncheckedSQL) or a duplicate review (#1427) is open —
// both are one click to resolve, so there is no override (#2366). An
// unknown event passes: the caller answers 404 as before.
func requirePublishable(w http.ResponseWriter, id string) bool {
	var unchecked, dup int
	var dupOf sql.NullInt64
	err := db.QueryRow(`SELECT `+venueUncheckedSQL+`, COALESCE(e.needs_duplicate_review,0), e.duplicate_of_id FROM events e WHERE e.id = ?`, id).
		Scan(&unchecked, &dup, &dupOf)
	switch {
	case err != nil:
		return true
	case unchecked == 1:
		writeFieldError(w, "location_id", publishVenueUnchecked, "the venue check is open: keep or replace the new venue first", http.StatusConflict)
		return false
	case dup == 1:
		writeFieldError(w, "duplicate_of_id", publishDuplicate, "the duplicate review is open: resolve it first", http.StatusConflict)
		return false
	}
	return true
}

// POST /api/v1/events/{id}/assign-org — deprecated alias (#1380) of
// PUT /api/v1/events/{id}/organization; its body {"org_id": N} is rewritten
// to that route's {"organization_id": N}. Claiming an orphaned event works
// the same way there: requireEventOrg only checks the existing org when the
// event has one.
var assignEventOrg = deprecatedAlias("/api/v1/events/{id}/organization", func(w http.ResponseWriter, r *http.Request) {
	var req struct {
		OrgID int `json:"org_id"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.OrgID == 0 {
		writeError(w, "org_id required", http.StatusBadRequest)
		return
	}
	body, _ := json.Marshal(EventOrganizationRefRequest{OrganizationID: req.OrgID})
	r.Body = io.NopCloser(bytes.NewReader(body))
	setEventOrganizationRef(w, r)
})

// DELETE /api/v1/events/{id}
// admin: unrestricted. user/publisher: own org, and only within a shrinking
// window after creation — see eventDeletionDeadline.
func deleteEvent(w http.ResponseWriter, r *http.Request) {
	callerID, userRole := callerFromRequest(r)
	id, ok := requireIntPathValue(w, r, "id", "invalid id")
	if !ok {
		return
	}

	switch userRole {
	case RoleAdmin:
		// unrestricted
	case RoleUser, RolePublisher:
		var orgID sql.NullInt64
		var startTime int64
		var createdAt time.Time
		if err := db.QueryRow("SELECT organization_id, start_time, created_at FROM events WHERE id=?", id).Scan(&orgID, &startTime, &createdAt); err == sql.ErrNoRows {
			writeError(w, "Event not found", http.StatusNotFound)
			return
		} else if err != nil {
			writeInternalError(w, err)
			return
		}
		if !requireExistingOrgMember(w, callerID, orgID) {
			return
		}
		deadline := eventDeletionDeadline(createdAt, time.Unix(startTime, 0))
		if time.Now().After(deadline) {
			writeError(w, "Forbidden: this event can no longer be deleted, only cancelled", http.StatusForbidden)
			return
		}
	default:
		writeError(w, "Forbidden", http.StatusForbidden)
		return
	}

	n, err := hardDeleteEvent(id, callerID)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	if n == 0 {
		writeError(w, "Event not found", http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// hardDeleteEvent removes an event row and its side-effects (duplicate-review
// cleanup, tombstone, delete webhook) and returns the number of rows deleted.
// Shared by DELETE /events/{id} and the suggested-event decline (#1463).
func hardDeleteEvent(id, callerID int) (int64, error) {
	// Clear duplicate-review flags on partners of this event, but only when
	// the partner has no OTHER flagged event still pointing to it.  If three
	// events are mutually flagged and one is deleted, the remaining two may
	// still be duplicates of each other and must keep their flags.
	// The FK ON DELETE SET NULL handles duplicate_of_id itself;
	// needs_duplicate_review must be cleared explicitly.
	db.Exec(`UPDATE events
	          SET needs_duplicate_review=0, duplicate_of_id=NULL
	          WHERE duplicate_of_id=?
	            AND NOT EXISTS (
	              SELECT 1 FROM events z
	              WHERE z.duplicate_of_id = events.id
	                AND z.id != ?
	                AND z.needs_duplicate_review = 1
	            )`, id, id)

	// Capture the org before the row is gone: a delete webhook still has to
	// reach that org's publishers.
	var deletedOrg sql.NullInt64
	db.QueryRow("SELECT organization_id FROM events WHERE id=?", id).Scan(&deletedOrg)

	insertEntityTombstone("event", id)
	result, err := db.Exec("DELETE FROM events WHERE id = ?", id)
	if err != nil {
		return 0, err
	}
	n, _ := result.RowsAffected()
	if deletedOrg.Valid {
		o := int(deletedOrg.Int64)
		go dispatchEventWebhooks(id, &o, "delete", callerID)
	}
	return n, nil
}

// POST /api/v1/events/{id}/decline — decline an unpublished suggested event:
// delete it and email the suggester the admin's statement of reasons (#1442,
// DSA Art. 17). Distinct from DELETE /events/{id}: the event must still be an
// unpublished suggestion and a non-empty reason is required.
func declineEventHandler(w http.ResponseWriter, r *http.Request) {
	callerID, userRole := callerFromRequest(r)
	id, ok := requireIntPathValue(w, r, "id", "invalid id")
	if !ok {
		return
	}

	reason := ""
	if r.Body != nil {
		var rb struct {
			Reason string `json:"reason"`
		}
		json.NewDecoder(r.Body).Decode(&rb)
		reason = strings.TrimSpace(rb.Reason)
	}

	var suggesterEmail, title string
	var orgID sql.NullInt64
	var isPublished int
	err := db.QueryRow("SELECT COALESCE(suggester_email,''), COALESCE(title,''), organization_id, is_published FROM events WHERE id=?", id).
		Scan(&suggesterEmail, &title, &orgID, &isPublished)
	if !rowOr404(w, err, "Event not found") {
		return
	}
	if userRole != RoleAdmin && !requireExistingOrgMember(w, callerID, orgID) {
		return
	}
	if reason == "" {
		writeError(w, "a reason is required to decline a suggestion", http.StatusBadRequest)
		return
	}
	if isPublished != 0 {
		writeError(w, "only unpublished suggestions can be declined", http.StatusConflict)
		return
	}

	n, err := hardDeleteEvent(id, callerID)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	if n == 0 {
		writeError(w, "Event not found", http.StatusNotFound)
		return
	}
	logging.Infof("events: declined suggestion %d (title=%q) — reason=%q", id, title, reason)
	sendDeclineNotice(suggesterEmail, "Your suggested event was not published",
		"Your suggested event was reviewed and not published.", reason)
	w.WriteHeader(http.StatusNoContent)
}

// sendDeclineNotice emails a submitter the admin's statement of reasons for a
// declined submission (#1442, DSA Art. 17). Sent from a goroutine so the HTTP
// handler never blocks on SMTP; no contact address or an empty reason is a
// no-op (DSA Art. 17(2): no notice where the recipient is unknown). The SMTP
// config is captured on the calling goroutine so it stays race-free.
func sendDeclineNotice(to, subject, intro, reason string) {
	if to == "" || reason == "" {
		return
	}
	body := intro + "\n\nReason: " + reason +
		"\n\nIf you believe this decision was made in error, please contact the site administrators."
	cfg := config.SMTP
	go func() {
		if _, err := sendEmailWithConfig(cfg, to, subject, body, false); err != nil {
			logging.Errorf("decline notice to %s: %v", to, err)
		}
	}()
}

// eventDeletionDeadline computes the last moment a non-admin org member may
// hard-delete an event. Normally that's 1 month after creation, but never
// later than 1 month before the event starts (close-in events should be
// cancelled, not deleted). When those two limits collide — the event starts
// soon after creation — a 1 week floor guarantees a minimum deletion window.
// The result is never later than the event's own start time.
func eventDeletionDeadline(createdAt, startTime time.Time) time.Time {
	deadline := createdAt.AddDate(0, 1, 0)
	if beforeStart := startTime.AddDate(0, -1, 0); beforeStart.Before(deadline) {
		deadline = beforeStart
	}
	if floor := createdAt.AddDate(0, 0, 7); deadline.Before(floor) {
		deadline = floor
	}
	if deadline.After(startTime) {
		deadline = startTime
	}
	return deadline
}

// POST /api/v1/events/{id}/cancel — set is_cancelled=1.
// admin: any event. user/publisher: own orgs.
func cancelEvent(w http.ResponseWriter, r *http.Request) {
	callerID, userRole := callerFromRequest(r)
	id, ok := requireIntPathValue(w, r, "id", "invalid id")
	if !ok {
		return
	}

	switch userRole {
	case RoleAdmin:
		// unrestricted
	case RoleUser, RolePublisher:
		orgID, err := eventOrgID(db, id)
		if !rowOr404(w, err, "Event not found") {
			return
		}
		if !requireExistingOrgMember(w, callerID, orgID) {
			return
		}
	default:
		writeError(w, "Forbidden", http.StatusForbidden)
		return
	}

	result, err := db.Exec("UPDATE events SET is_cancelled=1 WHERE id=?", id)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	if n, _ := result.RowsAffected(); n == 0 {
		writeError(w, "Event not found", http.StatusNotFound)
		return
	}
	stampEvent(id, callerID)
	go emitEventWebhook(id, "cancel", callerID)
	w.WriteHeader(http.StatusNoContent)
}

// POST /api/v1/events/{id}/clone — create an unpublished pre-filled draft from an existing event.
// Timetable times are copied; description and musician links are not.
// start_time and end_time are cleared (user fills before publishing).
func cloneEvent(w http.ResponseWriter, r *http.Request) {
	callerID, userRole := callerFromRequest(r)
	if !requireRole(w, userRole, RoleAdmin, RoleUser) {
		return
	}

	srcID, ok := requireIntPathValue(w, r, "id", "invalid id")
	if !ok {
		return
	}

	var req struct {
		TargetOrgID *int `json:"target_org_id"`
	}
	json.NewDecoder(r.Body).Decode(&req)

	// Fetch the source event.
	src, err := getEventByID(db, srcID)
	if !rowOr404(w, err, "Event not found") {
		return
	}

	// Determine target org.
	var targetOrgID *int
	if userRole == RoleAdmin {
		targetOrgID = src.OrganizationID
	} else {
		if src.OrganizationID != nil && isOrgMember(callerID, *src.OrganizationID) {
			targetOrgID = src.OrganizationID
		} else {
			// Source org is foreign — resolve from caller's memberships.
			if req.TargetOrgID != nil {
				if !isOrgMember(callerID, *req.TargetOrgID) {
					writeError(w, "Forbidden: not a member of the specified target organization", http.StatusForbidden)
					return
				}
				targetOrgID = req.TargetOrgID
			} else {
				// Auto-assign if caller has exactly one org.
				orgs := userOrgSet(callerID)
				if len(orgs) == 1 {
					for id := range orgs {
						targetOrgID = &id
					}
				} else if len(orgs) > 1 {
					writeError(w, "target_org_id is required when you belong to multiple organizations", http.StatusBadRequest)
					return
				}
			}
		}
	}

	tx, err := db.Begin()
	if err != nil {
		writeInternalError(w, err)
		return
	}
	defer tx.Rollback()

	// Build create request from source, clearing time and publish state.
	cloneReq := EventCreateRequest{
		EventWriteRequest: EventWriteRequest{
			Title:              src.Title,
			Description:        src.Description,
			HasBall:            src.HasBall,
			HasWorkshop:        src.HasWorkshop,
			HasFestival:        src.HasFestival,
			WorkshopDifficulty: src.WorkshopDifficulty,
			BookingURL:         src.BookingURL,
			Food:               src.Food,
			Drink:              src.Drink,
			FloorCondition:     src.FloorCondition,
			Attributes:         src.Attributes,
			ContactName:        src.ContactName,
			ContactEmail:       src.ContactEmail,
			OrganizationID:     targetOrgID,
		},
	}
	if src.Pricing != nil {
		cloneReq.Pricing = src.Pricing
	}
	// Custom track palette (#1174) carries over to the clone; scanEventRow
	// already substitutes the default palette when src had none of its own,
	// so this is a no-op copy-of-default in that case, not a forced override.
	cloneReq.TimetableTracks = src.TimetableTracks
	// Tags.
	cloneReq.Tags = append([]string(nil), src.Tags...)

	// Location: re-use existing location_id directly without creating a new one.
	var locationID int64
	if src.LocationID != nil {
		locationID = int64(*src.LocationID)
	}

	// Insert the clone with no start/end time (zero = not set).
	cloneID, shortCode, _, err := insertEvent(tx, EventInput{
		Title:              cloneReq.Title,
		Description:        cloneReq.Description,
		StartTime:          0, // cleared
		EndTime:            0, // cleared
		LocationID:         locationID,
		HasBall:            cloneReq.HasBall,
		HasWorkshop:        cloneReq.HasWorkshop,
		HasFestival:        cloneReq.HasFestival,
		IsCancelled:        false,
		NoLiveMusic:        src.NoLiveMusic,
		WorkshopDifficulty: cloneReq.WorkshopDifficulty,
		BookingURL:         cloneReq.BookingURL,
		IsPublished:        false,
		OrganizationID:     targetOrgID,
		UID:                "", // cleared
		URL:                cloneReq.URL,
		Source:             "", // cleared
		SourceLastModified: 0,  // cleared
		Pricing:            cloneReq.Pricing,
		TimetableTracks:    cloneReq.TimetableTracks,
		FetchSourceID:      0,
		Food:               cloneReq.Food,
		Drink:              cloneReq.Drink,
		FloorCondition:     cloneReq.FloorCondition,
		Attributes:         cloneReq.Attributes,
		ContactName:        cloneReq.ContactName,
		ContactEmail:       cloneReq.ContactEmail,
		CreatedByID:        &callerID,
		ImageAIGenerated:   false,
		AttendanceMode:     src.AttendanceMode,
		OnlineURL:          src.OnlineURL,
	})
	if err != nil {
		writeInternalError(w, err)
		return
	}

	// Copy tags.
	syncEventTags(tx, cloneID, cloneReq.Tags)

	// Copy timetable times only (no description, no musicians).
	// Read first, insert after rows is closed (#2295).
	rows, err := tx.Query("SELECT start_time, end_time FROM timetable WHERE event_id=? ORDER BY start_time", srcID)
	if err == nil {
		var slots [][2]int64
		for rows.Next() {
			var st, et int64
			if rows.Scan(&st, &et) == nil {
				slots = append(slots, [2]int64{st, et})
			}
		}
		rows.Close()
		for _, sl := range slots {
			tx.Exec("INSERT INTO timetable (event_id, start_time, end_time) VALUES (?, ?, ?)", cloneID, sl[0], sl[1])
		}
	}

	if err := tx.Commit(); err != nil {
		writeInternalError(w, err)
		return
	}

	event, err := getEventByID(db, cloneID)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	event.ShortCode = shortCode

	writeJSONStatus(w, http.StatusCreated, event)
}

// GET /api/v1/events.ics — public iCal feed of future published events, filterable by tag and location
func getEventsICS(w http.ResponseWriter, r *http.Request) {
	now := time.Now().Unix()
	tag := r.URL.Query().Get("tag")
	loc := r.URL.Query().Get("location")

	cntQ := "SELECT COUNT(*), MAX(COALESCE(datetime(e.changed_at,'unixepoch'), e.created_at)) FROM events e LEFT JOIN locations l ON e.location_id = l.id WHERE e.is_published = 1 AND e.start_time >= ?"
	cntArgs := []any{now}
	if tag != "" {
		cntQ += " AND EXISTS (SELECT 1 FROM event_tags et WHERE et.event_id = e.id AND et.tag = ?)"
		cntArgs = append(cntArgs, tag)
	}
	if loc != "" {
		cntQ += ` AND l.location LIKE ? ESCAPE '\'`
		cntArgs = append(cntArgs, "%"+escapeLike(loc)+"%")
	}
	if checkPublicCacheHeaders(w, r, cntQ, cntArgs...) {
		return
	}

	query := eventListSelect + " WHERE e.is_published = 1 AND e.start_time >= ?"
	args := []any{now}

	if tag != "" {
		query += " AND EXISTS (SELECT 1 FROM event_tags et WHERE et.event_id = e.id AND et.tag = ?)"
		args = append(args, tag)
	}
	if loc != "" {
		query += ` AND l.location LIKE ? ESCAPE '\'`
		args = append(args, "%"+escapeLike(loc)+"%")
	}

	query += " ORDER BY e.start_time ASC"

	events, err := queryEvents(db, query, args...)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	cal := ics.NewCalendar()
	cal.SetMethod(ics.MethodPublish)
	for _, event := range events {
		addEventToCalendar(cal, event)
	}

	w.Header().Set("Content-Type", "text/calendar; charset=utf-8")
	w.Header().Set("Content-Disposition", "attachment; filename=events.ics")
	w.Write([]byte(cal.Serialize()))
}

// icsDisposition builds a Content-Disposition value for a .ics download whose
// filename is derived from user/URL-controlled text (a tag or town name).
// mime.FormatMediaType quotes/encodes it correctly — a raw concatenation
// broke on spaces ("Bad Homburg") and non-ASCII ("Köln"), and it also emits a
// filename* (RFC 5987) form so non-ASCII names survive (#1974).
func icsDisposition(name string) string {
	v := mime.FormatMediaType("attachment", map[string]string{"filename": name + ".ics"})
	if v == "" { // FormatMediaType returns "" if it can't encode; fall back safely
		return `attachment; filename="download.ics"`
	}
	return v
}

// GET /api/v1/events/{id}.ics — single-event iCal download
func getEventICS(w http.ResponseWriter, r *http.Request) {
	id, err := intPathValue(r, "id")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	event, err := getEventByID(db, id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	cal := ics.NewCalendar()
	cal.SetMethod(ics.MethodPublish)
	addEventToCalendar(cal, event)
	w.Header().Set("Content-Type", "text/calendar; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="event-%d.ics"`, id))
	w.Write([]byte(cal.Serialize()))
}

// GET /api/v1/events/tag/{tag}.ics — public iCal feed of future published events for a specific tag
func getEventsByTagICS(w http.ResponseWriter, r *http.Request) {
	tag := r.PathValue("tag")
	now := time.Now().Unix()
	if checkPublicCacheHeaders(w, r,
		"SELECT COUNT(*), MAX(COALESCE(datetime(changed_at,'unixepoch'), created_at)) FROM events WHERE is_published = 1 AND start_time >= ? AND EXISTS (SELECT 1 FROM event_tags et WHERE et.event_id = events.id AND et.tag = ?)",
		now, tag) {
		return
	}
	query := eventListSelect + " WHERE e.is_published = 1 AND e.start_time >= ? AND EXISTS (SELECT 1 FROM event_tags et WHERE et.event_id = e.id AND et.tag = ?) ORDER BY e.start_time ASC"
	events, err := queryEvents(db, query, now, tag)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	cal := ics.NewCalendar()
	cal.SetMethod(ics.MethodPublish)
	for _, event := range events {
		addEventToCalendar(cal, event)
	}

	w.Header().Set("Content-Type", "text/calendar; charset=utf-8")
	w.Header().Set("Content-Disposition", icsDisposition(tag))
	w.Write([]byte(cal.Serialize()))
}

// GET /api/v1/events/town/{town}.ics — public iCal feed of future published events for a specific town
func getEventsByTownICS(w http.ResponseWriter, r *http.Request) {
	town := r.PathValue("town")
	now := time.Now().Unix()
	escapedTown := "%" + escapeLike(town) + "%"
	if checkPublicCacheHeaders(w, r,
		`SELECT COUNT(*), MAX(COALESCE(datetime(e.changed_at,'unixepoch'), e.created_at)) FROM events e `+eventLocationJoins+` WHERE e.is_published = 1 AND e.start_time >= ? AND `+evTownSQL+` LIKE ? ESCAPE '\'`,
		now, escapedTown) {
		return
	}
	// #2175: a room's events count for the building's town.
	query := eventListSelect + ` WHERE e.is_published = 1 AND e.start_time >= ? AND ` + evTownSQL + ` LIKE ? ESCAPE '\' ORDER BY e.start_time ASC`
	events, err := queryEvents(db, query, now, escapedTown)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	cal := ics.NewCalendar()
	cal.SetMethod(ics.MethodPublish)
	for _, event := range events {
		addEventToCalendar(cal, event)
	}

	w.Header().Set("Content-Type", "text/calendar; charset=utf-8")
	w.Header().Set("Content-Disposition", icsDisposition(town))
	w.Write([]byte(cal.Serialize()))
}

// icsRoutes are the paths icsRouter serves outside the mux, spelled as in
// openapi.yaml; the OpenAPI drift test adds them to the mux's patterns
// (#1970). Keep in step with the switch below.
var icsRoutes = []string{
	"GET /api/v1/events.ics",
	"GET /api/v1/events/tag/{tag}.ics",
	"GET /api/v1/events/town/{town}.ics",
	"GET /api/v1/events/{id}.ics",
}

// icsRouter wraps a handler to intercept GET requests whose path ends with ".ics".
// Go's net/http ServeMux requires wildcard segments to span the whole path segment,
// so patterns like {id}.ics are rejected at startup. This wrapper dispatches those
// paths manually before they reach the mux.
func icsRouter(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// HEAD too (#1383): the mux has no pattern for these paths, so a HEAD
		// falling through 404'd while the GET worked.
		if (r.Method != http.MethodGet && r.Method != http.MethodHead) || !strings.HasSuffix(r.URL.Path, ".ics") {
			next.ServeHTTP(w, r)
			return
		}
		p := r.URL.Path
		switch {
		case p == "/api/v1/events.ics":
			getEventsICS(w, r)
		case strings.HasPrefix(p, "/api/v1/events/tag/"):
			r.SetPathValue("tag", strings.TrimSuffix(strings.TrimPrefix(p, "/api/v1/events/tag/"), ".ics"))
			getEventsByTagICS(w, r)
		case strings.HasPrefix(p, "/api/v1/events/town/"):
			r.SetPathValue("town", strings.TrimSuffix(strings.TrimPrefix(p, "/api/v1/events/town/"), ".ics"))
			getEventsByTownICS(w, r)
		case strings.HasPrefix(p, "/api/v1/events/"):
			r.SetPathValue("id", strings.TrimSuffix(strings.TrimPrefix(p, "/api/v1/events/"), ".ics"))
			getEventICS(w, r)
		default:
			next.ServeHTTP(w, r)
		}
	})
}

// checkPublicCacheHeaders runs cntQuery (must SELECT COUNT(*), MAX(last_modified))
// and emits ETag/Last-Modified/Cache-Control headers. Returns true and writes
// 304 when the client's cached copy is still fresh; caller must return immediately.
func checkPublicCacheHeaders(w http.ResponseWriter, r *http.Request, cntQuery string, args ...any) bool {
	var n int
	var modStr sql.NullString
	if err := db.QueryRow(cntQuery, args...).Scan(&n, &modStr); err != nil {
		return false
	}
	var lastMod time.Time
	if modStr.Valid && modStr.String != "" {
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05"} {
			if t, err := time.Parse(layout, modStr.String); err == nil {
				lastMod = t
				break
			}
		}
	}
	etag := fmt.Sprintf(`"%d-%d"`, n, lastMod.Unix())
	w.Header().Set("ETag", etag)
	w.Header().Set("Last-Modified", lastMod.UTC().Format(http.TimeFormat))
	w.Header().Set("Cache-Control", "public, max-age=60")
	if httpcond.ETagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return true
	}
	if ims := r.Header.Get("If-Modified-Since"); ims != "" {
		if t, err := http.ParseTime(ims); err == nil && !lastMod.After(t) {
			w.WriteHeader(http.StatusNotModified)
			return true
		}
	}
	return false
}

type Tag struct {
	Slug       string `json:"slug"`
	Name       string `json:"name"`
	Category   string `json:"category"`
	Emoji      string `json:"emoji,omitempty"`
	HomeGroup  string `json:"home_group,omitempty"`
	Color      string `json:"color,omitempty"`
	SortOrder  int    `json:"sort_order"`
	EventCount int    `json:"event_count,omitempty"`
	// Synonyms/Hashtags (#1942, #1943): from tags.yaml, see tagSeedEntry.
	Synonyms map[string][]string `json:"synonyms,omitempty"`
	Hashtags []string            `json:"hashtags,omitempty"`
}

func knownTagSlugs() (map[string]bool, error) {
	rows, err := db.Query("SELECT slug FROM tags")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	slugs := make(map[string]bool)
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		slugs[s] = true
	}
	return slugs, nil
}

// filterKnownTags drops any tag not present in the tags vocabulary table.
// Feed sources (RSS/Atom categories, iCal VCATEGORY, JSON category/style
// fields) commonly use their own taxonomy unrelated to dansal's; those terms
// are silently discarded here rather than rejected as invalid (see #923).
func filterKnownTags(tags []string) []string {
	if len(tags) == 0 {
		return tags
	}
	known, err := knownTagSlugs()
	if err != nil {
		return tags
	}
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		if known[t] {
			out = append(out, t)
		}
	}
	return out
}

// categoryAliasMap returns the admin-configured mapping of raw feed category
// strings (e.g. "Bal Folk Termine") to known tag slugs (e.g. "bal-folk"),
// set up via the import preview UI or the /admin/category-mappings page (#1093).
func categoryAliasMap() (map[string]string, error) {
	rows, err := db.Query("SELECT category, tag_slug FROM category_aliases")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := make(map[string]string)
	for rows.Next() {
		var category, slug string
		if err := rows.Scan(&category, &slug); err != nil {
			return nil, err
		}
		m[category] = slug
	}
	return m, rows.Err()
}

// resolveFeedTags maps raw feed category strings through category_aliases to
// known tag slugs, then applies the same known-slug filter as filterKnownTags.
// This lets an admin map a feed's own taxonomy onto dansal's tags once (#1093)
// instead of every future fetch of that source importing untagged.
func resolveFeedTags(tags []string) []string {
	if len(tags) == 0 {
		return tags
	}
	known, err := knownTagSlugs()
	if err != nil {
		return filterKnownTags(tags)
	}
	aliases, err := categoryAliasMap()
	if err != nil {
		aliases = nil
	}
	seen := make(map[string]bool, len(tags))
	out := make([]string, 0, len(tags))
	add := func(t string) {
		if t != "" && known[t] && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	for _, t := range tags {
		if known[t] {
			add(t)
			continue
		}
		if slug, ok := aliases[t]; ok {
			add(slug)
		}
	}
	return out
}

// CategoryAlias maps a raw feed category string to a known tag slug (#1093).
type CategoryAlias struct {
	Category string `json:"category"`
	TagSlug  string `json:"tag_slug"`
}

// GET /api/v1/category-aliases
func getCategoryAliases(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	rows, err := db.Query("SELECT category, tag_slug FROM category_aliases ORDER BY category")
	if err != nil {
		writeInternalError(w, err)
		return
	}
	defer rows.Close()
	aliases := []CategoryAlias{}
	for rows.Next() {
		var a CategoryAlias
		if err := rows.Scan(&a.Category, &a.TagSlug); err != nil {
			writeInternalError(w, err)
			return
		}
		aliases = append(aliases, a)
	}
	json.NewEncoder(w).Encode(aliases)
}

// categoryAliasWriteAllowed matches the fetchURL() create-source policy:
// admins and regular users may manage category mappings, publishers may not.
func categoryAliasWriteAllowed(w http.ResponseWriter, callerRole string) bool {
	if callerRole == RolePublisher {
		writeError(w, "Forbidden: publishers may not manage category mappings", http.StatusForbidden)
		return false
	}
	if callerRole != RoleAdmin && callerRole != RoleUser {
		writeError(w, "Forbidden", http.StatusForbidden)
		return false
	}
	return true
}

// POST /api/v1/category-aliases
func createCategoryAlias(w http.ResponseWriter, r *http.Request) {
	_, callerRole := callerFromRequest(r)
	if !categoryAliasWriteAllowed(w, callerRole) {
		return
	}
	var req CategoryAlias
	if !decodeJSONBody(w, r, &req) {
		return
	}
	req.Category = strings.TrimSpace(req.Category)
	req.TagSlug = strings.TrimSpace(req.TagSlug)
	if req.Category == "" || req.TagSlug == "" {
		writeError(w, "category and tag_slug are required", http.StatusBadRequest)
		return
	}
	known, err := knownTagSlugs()
	if err != nil {
		writeInternalError(w, err)
		return
	}
	if !known[req.TagSlug] {
		writeError(w, fmt.Sprintf("unknown tag %q", req.TagSlug), http.StatusBadRequest)
		return
	}
	if _, err := db.Exec(
		"INSERT INTO category_aliases (category, tag_slug) VALUES (?, ?) ON CONFLICT(category) DO UPDATE SET tag_slug=excluded.tag_slug",
		req.Category, req.TagSlug,
	); err != nil {
		writeInternalError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// DELETE /api/v1/category-aliases?category=...
func deleteCategoryAlias(w http.ResponseWriter, r *http.Request) {
	_, callerRole := callerFromRequest(r)
	if !categoryAliasWriteAllowed(w, callerRole) {
		return
	}
	category := r.URL.Query().Get("category")
	if category == "" {
		writeError(w, "category is required", http.StatusBadRequest)
		return
	}
	if _, err := db.Exec("DELETE FROM category_aliases WHERE category = ?", category); err != nil {
		writeInternalError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func validateTags(tags []string) error {
	if len(tags) == 0 {
		return nil
	}
	known, err := knownTagSlugs()
	if err != nil {
		return err
	}
	for _, t := range tags {
		if !known[t] {
			return fmt.Errorf("unknown tag %q", t)
		}
	}
	return nil
}

// GET /api/v1/tags
func getTags(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if checkListETag(w, r, []string{"tags", "event_tags"}, false) { // #2145
		return
	}
	rows, err := db.Query(`
		SELECT t.slug, t.name, t.category, t.emoji, t.home_group, t.color, t.sort_order, t.synonyms, t.hashtags, COUNT(et.event_id) AS event_count
		FROM tags t
		LEFT JOIN event_tags et ON et.tag = t.slug
		GROUP BY t.slug, t.name, t.category, t.emoji, t.home_group, t.color, t.sort_order, t.synonyms, t.hashtags
		ORDER BY t.category, t.name`)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	defer rows.Close()
	tags := []Tag{}
	for rows.Next() {
		var t Tag
		var synonyms, hashtags string
		if err := rows.Scan(&t.Slug, &t.Name, &t.Category, &t.Emoji, &t.HomeGroup, &t.Color, &t.SortOrder, &synonyms, &hashtags, &t.EventCount); err != nil {
			writeInternalError(w, err)
			return
		}
		json.Unmarshal([]byte(synonyms), &t.Synonyms)
		json.Unmarshal([]byte(hashtags), &t.Hashtags)
		tags = append(tags, t)
	}
	json.NewEncoder(w).Encode(tags)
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
		d := time.Unix(startEpoch, 0).In(instanceTimezone)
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

// ── Sub-resource endpoints (#727) ───────────────────────────────────────────
//
// Additive, REST-idiomatic alternatives to embedding location_id/organization_id/
// musicians[]/instructors[]/dances[] in the event write body. In particular,
// PUT/DELETE .../location and .../organization give clients a way to set or
// clear those two nullable references directly — something PATCH's merge-patch
// semantics can't express (see #721's accepted omit-vs-null limitation).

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
