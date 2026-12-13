package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

// Fediverse accounts as event sources (#2024).
//
// A fetch source of type "activitypub" is a remote account an organization's
// actor follows. Its Create/Update/Announce/Delete activities don't go to
// federated_events: they are mapped here (FEP-8a8e plus Mobilizon's
// extensions) and handed to the API's import pipeline over the admin socket
// ("ap-ingest"), so they get the five dedup tiers, location matching, the
// source's tags/template/window and its publish mode like any feed.

// ── admin socket client ──────────────────────────────────────────────────

const apSocketTimeout = 30 * time.Second

type apSocketRequest struct {
	Cmd           string              `json:"cmd"`
	URL           string              `json:"url,omitempty"`
	OrgID         int                 `json:"org_id,omitempty"`
	FetchSourceID int                 `json:"fetch_source_id,omitempty"`
	APIngest      *apIngestFrame      `json:"ap_ingest,omitempty"`
	APResult      *apOutboxResult     `json:"ap_result,omitempty"`
	RemoteImage   *apRemoteImageFrame `json:"remote_image,omitempty"` // #2034
	EventID       int                 `json:"event_id,omitempty"`     // #2159 matrix-room
}

type apSocketResponse struct {
	OK    bool            `json:"ok"`
	Error string          `json:"error,omitempty"`
	Data  json.RawMessage `json:"data,omitempty"`
}

// apSocketCall is a var so tests can stand in for the API.
var apSocketCall = func(socketPath string, req apSocketRequest, out any) error {
	conn, err := net.DialTimeout("unix", socketPath, apSocketTimeout)
	if err != nil {
		return fmt.Errorf("connect to %s: %w", socketPath, err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(apSocketTimeout))
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return fmt.Errorf("send: %w", err)
	}
	var resp apSocketResponse
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		return fmt.Errorf("recv: %w", err)
	}
	if !resp.OK {
		return errors.New(resp.Error)
	}
	if out != nil && len(resp.Data) > 0 {
		return json.Unmarshal(resp.Data, out)
	}
	return nil
}

// ── source list cache ────────────────────────────────────────────────────

type apSource struct {
	ID             int    `json:"id"`
	URL            string `json:"url"`
	OrganizationID *int   `json:"organization_id,omitempty"`
	LastFetchedAt  string `json:"last_fetched_at,omitempty"`
	LastResult     string `json:"last_result,omitempty"`
}

const apSourcesTTL = time.Minute

var apSources struct {
	mu      sync.Mutex
	fetched time.Time
	byActor map[string]apSource
}

// apSourceFor returns the activitypub source whose actor URL is actorURI.
// The list comes from the API (cached for a minute); when the socket is
// unreachable the last known list is used.
func apSourceFor(cfg *Config, actorURI string) (apSource, bool) {
	apSources.mu.Lock()
	defer apSources.mu.Unlock()
	if time.Since(apSources.fetched) > apSourcesTTL {
		var list []apSource
		if err := apSocketCall(cfg.AdminSocket, apSocketRequest{Cmd: "ap-sources"}, &list); err != nil {
			logging.Warnf("ap-sources: %v", err)
		} else {
			m := make(map[string]apSource, len(list))
			for _, s := range list {
				m[s.URL] = s
			}
			apSources.byActor = m
		}
		apSources.fetched = time.Now() // also on error: retry in a minute, not per activity
	}
	s, ok := apSources.byActor[actorURI]
	return s, ok
}

// invalidateAPSources makes the next lookup reload the list (after an admin
// added or removed a source).
func invalidateAPSources() {
	apSources.mu.Lock()
	apSources.fetched = time.Time{}
	apSources.mu.Unlock()
}

// ── ingest payload (mirrors the API's EventCreateRequest JSON) ───────────

type apIngestLocation struct {
	Location  string   `json:"location"`
	Address   string   `json:"address"`
	Zipcode   string   `json:"zipcode"`
	Town      string   `json:"town"`
	Country   string   `json:"country"`
	Latitude  *float64 `json:"latitude,omitempty"`
	Longitude *float64 `json:"longitude,omitempty"`
}

type apIngestEvent struct {
	Title              string           `json:"title"`
	Description        string           `json:"description"`
	StartTime          string           `json:"start_time"`
	EndTime            string           `json:"end_time"`
	IsCancelled        bool             `json:"is_cancelled"`
	Tags               []string         `json:"tags"`
	URL                string           `json:"url"`
	Location           apIngestLocation `json:"location"`
	BookingURL         string           `json:"booking_url,omitempty"`
	Availability       string           `json:"availability,omitempty"`
	Attributes         map[string]bool  `json:"attributes,omitempty"`
	AttendanceMode     string           `json:"attendance_mode,omitempty"`
	OnlineURL          string           `json:"online_url,omitempty"`
	SourceLastModified int64            `json:"source_last_modified,omitempty"`
}

type apIngestFrame struct {
	Action     string         `json:"action"`
	UID        string         `json:"uid"`
	Event      *apIngestEvent `json:"event,omitempty"`
	ImageURL   string         `json:"image_url,omitempty"`
	Categories []string       `json:"categories,omitempty"`
}

// ── FEP-8a8e / Mobilizon mapping ─────────────────────────────────────────

// apEventToIngest maps an AP Event object. It returns an "unpublish" frame
// for a draft, and an error when the object can't be an event (no id, no
// name or no parseable start). Everything else is lenient: unknown or
// malformed optional fields are dropped, never fatal.
func apEventToIngest(obj map[string]any) (apIngestFrame, error) {
	id := apObjectID(obj)
	if id == "" {
		return apIngestFrame{}, errors.New("event without id")
	}
	if b, _ := firstOf(obj, "mz:draft", "draft").(bool); b {
		return apIngestFrame{Action: "unpublish", UID: id}, nil
	}
	name := strings.TrimSpace(apString(obj["name"]))
	if name == "" {
		return apIngestFrame{}, errors.New("event without name")
	}
	tz := apString(obj["timezone"])
	start, ok := apTime(apString(obj["startTime"]), tz)
	if !ok {
		return apIngestFrame{}, fmt.Errorf("event %s: unparseable startTime %q", id, apString(obj["startTime"]))
	}
	end, ok := apTime(apString(obj["endTime"]), tz)
	if !ok || end.Before(start) {
		end = start
	}

	ev := &apIngestEvent{
		Title:     name,
		StartTime: start.Format(time.RFC3339),
		EndTime:   end.Format(time.RFC3339),
	}
	ev.Description = apString(obj["content"])
	if ev.Description == "" {
		ev.Description = apString(obj["summary"])
	}
	if u := apLinkHref(obj["url"]); u != "" && validateAPURL(u) == nil {
		ev.URL = u
	} else if validateAPURL(id) == nil {
		ev.URL = id
	}
	switch strings.ToUpper(apString(firstOf(obj, "ical:status", "status"))) {
	case "CANCELLED", "CANCELED":
		ev.IsCancelled = true
	}
	for _, k := range []string{"updated", "published"} {
		if t, ok := apTime(apString(obj[k]), ""); ok {
			ev.SourceLastModified = t.Unix()
			break
		}
	}

	// Location: a Place (or the first Place of a list).
	hasVenue := false
	for _, l := range apList(obj["location"]) {
		place, ok := l.(map[string]any)
		if !ok {
			continue
		}
		ev.Location.Location = strings.TrimSpace(apString(place["name"]))
		switch a := place["address"].(type) {
		case string:
			ev.Location.Address = strings.TrimSpace(a)
		case map[string]any:
			ev.Location.Address = strings.TrimSpace(apString(a["streetAddress"]))
			ev.Location.Zipcode = strings.TrimSpace(apString(a["postalCode"]))
			ev.Location.Town = strings.TrimSpace(apString(a["addressLocality"]))
			ev.Location.Country = strings.TrimSpace(apString(a["addressCountry"]))
		}
		ev.Location.Latitude = apFloat(place["latitude"])
		ev.Location.Longitude = apFloat(place["longitude"])
		hasVenue = ev.Location.Location != "" || ev.Location.Latitude != nil
		break
	}

	// Attachments: online link, image, accessibility properties.
	var imageURL string
	for _, a := range apList(obj["attachment"]) {
		att, ok := a.(map[string]any)
		if !ok {
			continue
		}
		typ := apString(att["type"])
		attName := strings.ToLower(apString(att["name"]))
		switch {
		case typ == "PropertyValue":
			val := strings.ToLower(apString(att["value"]))
			if strings.Contains(attName, "wheelchair") {
				if ev.Attributes == nil {
					ev.Attributes = map[string]bool{}
				}
				ev.Attributes["wheelchair"] = val == "fully" || val == "true" || val == "yes"
			}
		case strings.HasPrefix(apString(att["mediaType"]), "image/") || typ == "Image":
			if imageURL == "" {
				imageURL = apLinkHref(firstOf(att, "url", "href"))
			}
		case typ == "Link":
			if ev.OnlineURL == "" {
				if h := apLinkHref(att["href"]); strings.HasPrefix(h, "https://") {
					ev.OnlineURL = h
				}
			}
		}
	}
	if imageURL == "" {
		if img, ok := obj["image"].(map[string]any); ok {
			imageURL = apLinkHref(firstOf(img, "url", "href"))
		}
	}
	if online, _ := obj["isOnline"].(bool); online {
		ev.AttendanceMode = "online"
		if hasVenue {
			ev.AttendanceMode = "mixed"
		}
	} else {
		ev.OnlineURL = "" // a plain link attachment isn't an online event
	}

	if u := apLinkHref(firstOf(obj, "externalParticipationUrl", "mz:externalParticipationUrl")); strings.HasPrefix(u, "https://") {
		ev.BookingURL = u
	}
	if n := apFloat(obj["remainingAttendeeCapacity"]); n != nil && *n == 0 {
		ev.Availability = "sold_out"
	}

	// Hashtags and the sender's category: tags via the vocabulary, and all
	// of them as categories for the source's category filter.
	var cats []string
	for _, t := range apList(obj["tag"]) {
		tag, ok := t.(map[string]any)
		if !ok || apString(tag["type"]) != "Hashtag" {
			continue
		}
		n := strings.TrimPrefix(apString(tag["name"]), "#")
		if n == "" {
			continue
		}
		cats = append(cats, n)
		if slug, ok := tagForSearchTerm(n); ok && !slices.Contains(ev.Tags, slug) {
			ev.Tags = append(ev.Tags, slug)
		}
	}
	if c := apString(firstOf(obj, "category", "mz:category")); c != "" {
		cats = append(cats, c)
	}
	return apIngestFrame{Action: "upsert", UID: id, Event: ev, ImageURL: imageURL, Categories: cats}, nil
}

func firstOf(m map[string]any, keys ...string) any {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			return v
		}
	}
	return nil
}

func apString(v any) string {
	switch s := v.(type) {
	case string:
		return s
	case map[string]any: // contentMap / nameMap style: take any value
		for _, x := range s {
			if str, ok := x.(string); ok {
				return str
			}
		}
	}
	return ""
}

func apList(v any) []any {
	switch x := v.(type) {
	case []any:
		return x
	case nil:
		return nil
	}
	return []any{v}
}

// apLinkHref reads a URL given as a string, a Link object or a list of them.
func apLinkHref(v any) string {
	for _, x := range apList(v) {
		switch l := x.(type) {
		case string:
			return l
		case map[string]any:
			if h := apString(firstOf(l, "href", "url")); h != "" {
				return h
			}
		}
	}
	return ""
}

func apFloat(v any) *float64 {
	switch n := v.(type) {
	case float64:
		return &n
	case string:
		var f float64
		if _, err := fmt.Sscan(n, &f); err == nil {
			return &f
		}
	}
	return nil
}

// apTime parses an xsd:dateTime. Without an offset it is read in tz (the
// event's IANA timezone) when valid, else UTC.
func apTime(s, tz string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, true
	}
	loc := time.UTC
	if tz != "" {
		if l, err := time.LoadLocation(tz); err == nil {
			loc = l
		}
	}
	for _, layout := range []string{"2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// ── inbox ────────────────────────────────────────────────────────────────

// handleAPSourceActivity takes over Create/Update/Announce/Delete from an
// activitypub source. It answers 202 at once; dereferencing and the import
// run in the background, so a slow import never holds up the sender.
func handleAPSourceActivity(w http.ResponseWriter, cfg *Config, db *sql.DB, client *DansalClient, src apSource, raw map[string]any) {
	w.WriteHeader(http.StatusAccepted)
	activityID := apObjectID(raw)
	actor := apString(raw["actor"])
	if activityID != "" && !claimInboxActivity(db, activityID, actor) {
		logging.Debugf("ap-source: activity %s already processed", activityID)
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		status := "ok"
		if err := processAPSourceActivity(ctx, cfg, fedHTTPClient, src, raw); err != nil {
			status = "failed"
			logging.Warnf("ap-source: source_id=%d activity=%s: %v", src.ID, activityID, err)
		}
		if activityID != "" {
			db.Exec("UPDATE processed_inbox_activities SET status = ? WHERE activity_id = ?", status, activityID)
		}
	}()
}

// claimInboxActivity records an activity id; false when it was already
// handled (a redelivery). A failed one may be retried.
func claimInboxActivity(db *sql.DB, activityID, actor string) bool {
	res, err := db.Exec(`INSERT INTO processed_inbox_activities (activity_id, actor, received_at, status) VALUES (?, ?, ?, 'pending')
		ON CONFLICT(activity_id) DO UPDATE SET received_at = excluded.received_at, status = 'pending' WHERE status = 'failed'`,
		activityID, actor, time.Now().Unix())
	if err != nil {
		logging.Errorf("ap-source: claim %s: %v", activityID, err)
		return true // better a duplicate ingest (dedup catches it) than a lost one
	}
	n, _ := res.RowsAffected()
	return n > 0
}

// cleanupProcessedInbox drops dedup rows: handled ones after 30 days,
// failed ones after 90.
func cleanupProcessedInbox(db *sql.DB, now time.Time) {
	db.Exec("DELETE FROM processed_inbox_activities WHERE status != 'failed' AND received_at < ?", now.AddDate(0, 0, -30).Unix())
	db.Exec("DELETE FROM processed_inbox_activities WHERE status = 'failed' AND received_at < ?", now.AddDate(0, 0, -90).Unix())
}

func startProcessedInboxCleanup(db *sql.DB) {
	go func() {
		for {
			cleanupProcessedInbox(db, time.Now())
			time.Sleep(6 * time.Hour)
		}
	}()
}

// apDeref fetches an AP object by id (signed with the relay key, for
// servers with authorized fetch). A var so tests can serve objects.
var apDeref = func(ctx context.Context, httpClient *http.Client, id string) (map[string]any, error) {
	if err := validateAPURL(id); err != nil {
		return nil, err
	}
	if isURLBlocked(id) { // #2031
		return nil, errHostBlocked
	}
	resp, err := doKeyFetchRequest(ctx, httpClient, id, true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusGone || resp.StatusCode == http.StatusNotFound {
		return nil, errAPObjectGone
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: HTTP %d", id, resp.StatusCode)
	}
	var obj map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&obj); err != nil {
		return nil, err
	}
	if apObjectID(obj) != id {
		return nil, fmt.Errorf("GET %s returned object %q", id, apObjectID(obj))
	}
	return obj, nil
}

var errAPObjectGone = errors.New("object gone")

func apHost(u string) string {
	p, err := url.Parse(u)
	if err != nil {
		return ""
	}
	return strings.ToLower(p.Host)
}

// processAPSourceActivity maps one activity and sends it to the API.
func processAPSourceActivity(ctx context.Context, cfg *Config, httpClient *http.Client, src apSource, raw map[string]any) error {
	frame, err := resolveAPSourceFrame(ctx, cfg, httpClient, raw)
	if err != nil || frame == nil {
		return err
	}
	return apSendIngest(cfg, src, *frame)
}

// resolveAPSourceFrame turns one activity of a source into an ingest frame,
// dereferencing what it names. nil, nil: nothing to import (not an event,
// someone else's object, our own event coming back). Shared by the inbox
// and the outbox reader (#2025).
func resolveAPSourceFrame(ctx context.Context, cfg *Config, httpClient *http.Client, raw map[string]any) (*apIngestFrame, error) {
	actor := apString(raw["actor"])
	ownDomain := strings.ToLower(cfg.Domain)
	var obj map[string]any
	switch apString(raw["type"]) {
	case "Delete":
		id := apObjectID(raw["object"])
		if id == "" || apHost(id) != apHost(actor) {
			return nil, nil // only the account's own objects
		}
		return &apIngestFrame{Action: "unpublish", UID: id}, nil
	case "Create", "Update":
		obj, _ = raw["object"].(map[string]any)
		if obj == nil {
			id := apObjectID(raw["object"])
			if id == "" || apHost(id) != apHost(actor) {
				return nil, nil
			}
			var err error
			if obj, err = apDeref(ctx, httpClient, id); err != nil {
				if errors.Is(err, errAPObjectGone) {
					return nil, nil
				}
				return nil, err
			}
		}
		if apHost(apObjectID(obj)) != apHost(actor) {
			return nil, nil // a Create/Update may only carry the sender's own object
		}
	case "Announce":
		// A boost names someone else's object: always fetch it from its
		// origin rather than trusting an embedded copy.
		id := apObjectID(raw["object"])
		if inner, ok := raw["object"].(map[string]any); ok && apString(inner["type"]) == "Create" {
			id = apObjectID(inner["object"])
		}
		if id == "" || apHost(id) == ownDomain {
			return nil, nil
		}
		var err error
		if obj, err = apDeref(ctx, httpClient, id); err != nil {
			if errors.Is(err, errAPObjectGone) {
				return nil, nil
			}
			return nil, err
		}
	default:
		return nil, nil
	}
	if apString(obj["type"]) != "Event" {
		return nil, nil // Notes and other objects aren't events
	}
	if apHost(apObjectID(obj)) == ownDomain {
		return nil, nil // loop protection: our own events coming back
	}
	frame, err := apEventToIngest(obj)
	if err != nil {
		return nil, err
	}
	return &frame, nil
}

func apSendIngest(cfg *Config, src apSource, frame apIngestFrame) error {
	var res struct {
		Outcome string `json:"outcome"`
		EventID int    `json:"event_id"`
	}
	if err := apSocketCall(cfg.AdminSocket, apSocketRequest{Cmd: "ap-ingest", FetchSourceID: src.ID, APIngest: &frame}, &res); err != nil {
		return err
	}
	logging.Infof("ap-source: source_id=%d uid=%s action=%s outcome=%s event_id=%d", src.ID, frame.UID, frame.Action, res.Outcome, res.EventID)
	return nil
}

// ── follow management ────────────────────────────────────────────────────

// orgActor returns the organization's actor, creating it when missing.
func orgActor(ctx context.Context, db *sql.DB, client *DansalClient, orgID int) (*ActorRecord, error) {
	if a, err := getActorByOrgID(db, orgID); err == nil {
		return a, nil
	}
	org, err := client.GetOrganization(ctx, orgID)
	if err != nil {
		return nil, err
	}
	return ensureActor(db, orgID, effectiveSlug(org))
}

// followAPSource makes orgID's actor follow apID (Follow + follows row).
func followAPSource(ctx context.Context, cfg *Config, db *sql.DB, client *DansalClient, orgID int, apID, inboxURL string) error {
	actor, err := orgActor(ctx, db, client, orgID)
	if err != nil {
		return fmt.Errorf("organization actor: %w", err)
	}
	if f, err := getFollow(db, actor.ID, apID); err == nil && f.State != "rejected" {
		return nil // already following (or pending)
	}
	removeFollow(db, actor.ID, apID)
	activityID, err := sendFollowActivity(cfg, actor, apID, inboxURL)
	if err != nil {
		return err
	}
	return addFollow(db, actor.ID, apID, inboxURL, activityID)
}

// unfollowAPSource sends Undo{Follow} from orgID's actor and drops the row.
func unfollowAPSource(cfg *Config, db *sql.DB, orgID int, apID string) {
	actor, err := getActorByOrgID(db, orgID)
	if err != nil {
		return
	}
	if f, err := getFollow(db, actor.ID, apID); err == nil {
		if err := sendUndoFollow(cfg, actor, apID, f.FolloweeInbox, f.FollowActivityID); err != nil {
			logging.Errorf("ap-source: undo follow %s: %v", apID, err)
		}
	}
	removeFollow(db, actor.ID, apID)
}

// apFollowState returns the follow state of orgID's actor towards apID
// ("" when there is no follow).
func apFollowState(db *sql.DB, orgID *int, apID string) string {
	if orgID == nil {
		return ""
	}
	actor, err := getActorByOrgID(db, *orgID)
	if err != nil {
		return ""
	}
	f, err := getFollow(db, actor.ID, apID)
	if err != nil {
		return ""
	}
	return f.State
}

// migrateFollowsToSources turns the follows of the old per-organization
// follow form into activitypub sources, once (no new Follow is sent; the
// follow stays as it is). Retried at the next start while the API is down.
func migrateFollowsToSources(cfg *Config, db *sql.DB) {
	if getSiteSetting(db, "ap_follows_migrated") == "1" {
		return
	}
	rows, err := db.Query(`SELECT a.org_id, f.followee_ap_id FROM follows f JOIN actors a ON a.id = f.actor_id WHERE a.org_id > 0`)
	if err != nil {
		logging.Errorf("follows migration: %v", err)
		return
	}
	type pair struct {
		org int
		url string
	}
	var all []pair
	for rows.Next() {
		var p pair
		if rows.Scan(&p.org, &p.url) == nil {
			all = append(all, p)
		}
	}
	rows.Close()
	for _, p := range all {
		if err := apSocketCall(cfg.AdminSocket, apSocketRequest{Cmd: "ap-source-ensure", URL: p.url, OrgID: p.org}, nil); err != nil {
			logging.Warnf("follows migration: %s (org %d): %v — retried at next start", p.url, p.org, err)
			return
		}
	}
	setSiteSetting(db, "ap_follows_migrated", "1")
	if len(all) > 0 {
		logging.Infof("follows migration: %d follows are now activitypub sources", len(all))
	}
}

// APFollowLink is one followed account for display.
type APFollowLink struct {
	URL    string
	Handle string
}

// acceptedFollowLinks lists the accounts actorID follows (accepted only).
func acceptedFollowLinks(db *sql.DB, actorID int) []APFollowLink {
	fs, err := listFollows(db, actorID)
	if err != nil {
		return nil
	}
	var out []APFollowLink
	for _, f := range fs {
		if f.State == "accepted" {
			out = append(out, APFollowLink{URL: f.FolloweeAPID, Handle: apHandleFromURL(f.FolloweeAPID)})
		}
	}
	return out
}

// apHandleFromURL guesses "@name@host" from an actor URL (last path
// segment); the URL itself when that fails.
func apHandleFromURL(u string) string {
	p, err := url.Parse(u)
	if err != nil || p.Host == "" {
		return u
	}
	seg := strings.Trim(p.Path, "/")
	if i := strings.LastIndex(seg, "/"); i >= 0 {
		seg = seg[i+1:]
	}
	seg = strings.TrimPrefix(seg, "@")
	if seg == "" {
		return p.Host
	}
	return "@" + seg + "@" + p.Host
}
