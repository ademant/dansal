package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	neturl "net/url"
	"strings"
	"time"

	ics "github.com/arran4/golang-ical"

	"github.com/ademant/dansal/internal/strutil"
)

// querier is satisfied by both *sql.DB and *sql.Tx, allowing helpers to
// participate in a caller-managed transaction without changing their signature.
// querier is *sql.DB or *sql.Tx. #2420: the *Context methods let a read
// stop with its request; writes that must finish and background work use
// a context that outlives it (bg.Context, context.WithoutCancel).
type querier interface {
	QueryRow(query string, args ...any) *sql.Row
	Query(query string, args ...any) (*sql.Rows, error)
	Exec(query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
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

func epochToLocal(epoch int64) string {
	return time.Unix(epoch, 0).In(instanceLoc()).Format(time.RFC3339)
}

// parseTimeToUnix converts a time string to a Unix epoch. RFC3339 strings
// carry their own offset; naive layouts have no zone and are treated as the
// configured instance zone (server.timezone, #1394; instanceLoc despite the
// name) to match how events are displayed. The layouts come from
// strutil.TimeLayouts (shared with the web frontend, #1035).
func parseTimeToUnix(s string) (int64, error) {
	for _, layout := range strutil.TimeLayouts {
		if layout == time.RFC3339 {
			if t, err := time.Parse(layout, s); err == nil {
				return t.Unix(), nil
			}
		} else {
			if t, err := time.ParseInLocation(layout, s, instanceLoc()); err == nil {
				return t.Unix(), nil
			}
		}
	}
	return 0, fmt.Errorf("unrecognised time format: %q", s)
}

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

// ── query-building helpers ─────────────────────────────────────────────────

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

// parseEndTime reads an event's end_time: empty means it ends at its start,
// anything unreadable is refused like a bad start_time (#2412).
func parseEndTime(value string, start int64) (int64, *fieldError) {
	if strings.TrimSpace(value) == "" {
		return start, nil
	}
	end, err := parseTimeToUnix(value)
	if err != nil {
		fe := timeFieldError("end_time", value, err)
		fe.Msg = "invalid end_time: " + fe.Msg
		return 0, fe
	}
	return end, nil
}

// ── HTTP handlers ──────────────────────────────────────────────────────────

// ── Sub-resource endpoints (#727) ───────────────────────────────────────────
//
// Additive, REST-idiomatic alternatives to embedding location_id/organization_id/
// musicians[]/instructors[]/dances[] in the event write body. In particular,
// PUT/DELETE .../location and .../organization give clients a way to set or
// clear those two nullable references directly — something PATCH's merge-patch
// semantics can't express (see #721's accepted omit-vs-null limitation).
