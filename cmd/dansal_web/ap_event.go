package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ademant/dansal/internal/logging"
	"github.com/yuin/goldmark"
	"golang.org/x/sync/singleflight"
)

// Event objects for event platforms (#2022). Pushes go out as a Note by
// default; recipients whose server software is in ap_event_software
// (NodeInfo software.name) or whose inbox host is in ap_event_hosts get the
// same push as an Event object instead. Each delivery builds both
// activities and posts one or the other per recipient (deliverPair), so
// delivery_failures keeps the body actually sent and retries keep the type.
//
// The Event has its own id, /events/{id}/ap-event, served by
// apEventObjectHandler: Updates and Deletes of the Note (/events/{id})
// Mastodon already holds keep working, and receivers can dereference the
// Event. The outbox and /events/{id} stay Notes.

// apEventObjectID is the Event object's id.
func apEventObjectID(cfg *Config, eventID int) string {
	return fmt.Sprintf("https://%s/events/%d/ap-event", cfg.Domain, eventID)
}

// apEventContext is APContext plus the schema.org, Mobilizon (mz:),
// PeerTube (pt:) and iCal terms the Event object uses, so JSON-LD
// processors don't drop them.
var apEventContext = func() []any {
	terms := maps.Clone(APContext[2].(map[string]any))
	maps.Copy(terms, map[string]any{
		"mz":                  "https://joinmobilizon.org/ns#",
		"pt":                  "https://joinpeertube.org/ns#",
		"ical":                "http://www.w3.org/2002/12/cal/ical#",
		"offers":              "sc:offers",
		"Offer":               "sc:Offer",
		"AggregateOffer":      "sc:AggregateOffer",
		"price":               "sc:price",
		"lowPrice":            "sc:lowPrice",
		"highPrice":           "sc:highPrice",
		"offerCount":          "sc:offerCount",
		"priceCurrency":       "sc:priceCurrency",
		"availability":        "sc:availability",
		"isAccessibleForFree": "sc:isAccessibleForFree",
		"eventAttendanceMode": "sc:eventAttendanceMode",
		"VirtualLocation":     "sc:VirtualLocation",
		"PropertyValue":       "sc:PropertyValue",
		"value":               "sc:value",
		"category":            "sc:category",
		"timezone":            map[string]any{"@id": "mz:timezone", "@type": "sc:Text"},
		"joinMode":            map[string]any{"@id": "mz:joinMode", "@type": "mz:joinModeType"},
		"externalParticipationUrl": map[string]any{
			"@id": "mz:externalParticipationUrl", "@type": "sc:URL"},
		"isOnline":        map[string]any{"@id": "mz:isOnline", "@type": "sc:Boolean"},
		"draft":           map[string]any{"@id": "mz:draft", "@type": "sc:Boolean"},
		"commentsEnabled": map[string]any{"@id": "pt:commentsEnabled", "@type": "sc:Boolean"},
		"repliesModerationOption": map[string]any{
			"@id": "mz:repliesModerationOption", "@type": "mz:repliesModerationOptionType"},
	})
	return []any{APContext[0], APContext[1], terms}
}()

// ── Time zone ────────────────────────────────────────────────────────────

// apZone is the instance time zone for Event objects; set from the API's
// /api/v1/info wherever a client is at hand (delivery poll, the ap-event
// endpoint). Unset → times as the API formats them, no timezone property.
var apZone atomic.Pointer[time.Location]

func setAPZone(loc *time.Location) {
	if loc != nil && loc != time.Local {
		apZone.Store(loc)
	}
}

// apTimezoneName is the IANA zone for FEP-8a8e's timezone, "" when unknown.
func apTimezoneName() string {
	if loc := apZone.Load(); loc != nil && strings.Contains(loc.String(), "/") {
		return loc.String()
	}
	return ""
}

// apEventTime renders an event time with the instance zone's offset (CET
// in winter, CEST in summer), unchanged when it doesn't parse or the zone
// is unknown.
func apEventTime(s string) string {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return s
	}
	if loc := apZone.Load(); loc != nil {
		t = t.In(loc)
	}
	return t.Format(time.RFC3339)
}

// ── Content ──────────────────────────────────────────────────────────────

// markdownToAPHTML renders an event description (Markdown) as sanitized
// HTML, as both the Note and the Event carry it.
func markdownToAPHTML(desc string) string {
	if desc == "" {
		return ""
	}
	var md bytes.Buffer
	if err := goldmark.Convert([]byte(desc), &md); err != nil {
		return html.EscapeString(desc)
	}
	return sanitizeMarkdownHTML(md.String())
}

func apEventContent(desc string) string { return markdownToAPHTML(desc) }

// eventBookingLink is where to get tickets: the booking URL, or the event
// page when dansal's own registration is open; "" otherwise.
func eventBookingLink(cfg *Config, e Event) string {
	if e.BookingURL != "" {
		return e.BookingURL
	}
	if e.BookingEnabled {
		return fmt.Sprintf("https://%s/events/%d", cfg.Domain, e.ID)
	}
	return ""
}

// apEventOffers maps Pricing to a schema.org Offer the way the event
// page's JSON-LD does (templates/event.html): free → price 0 and
// isAccessibleForFree; donation → an Offer only with a suggested amount;
// single → price; multiple → AggregateOffer; no pricing but a ticket link
// → an Offer with just the link.
func apEventOffers(e Event, offerURL string) (offers any, free *bool) {
	avail := "https://schema.org/InStock"
	switch e.Availability {
	case "sold_out":
		avail = "https://schema.org/SoldOut"
	case "limited":
		avail = "https://schema.org/LimitedAvailability"
	}
	p := e.Pricing
	if p == nil {
		if e.BookingURL == "" {
			return nil, nil
		}
		return map[string]any{"type": "Offer", "url": e.BookingURL, "availability": avail}, nil
	}
	curr := p.Currency
	if curr == "" {
		curr = "EUR"
	}
	offer := func(price float64) map[string]any {
		return map[string]any{"type": "Offer", "price": price, "priceCurrency": curr, "availability": avail, "url": offerURL}
	}
	switch p.Type {
	case "free":
		t := true
		return offer(0), &t
	case "donation":
		if p.Amount > 0 {
			return offer(p.Amount), nil
		}
	case "single":
		return offer(p.Amount), nil
	case "multiple":
		if len(p.Prices) == 0 {
			return nil, nil
		}
		lo, hi := p.Prices[0].Amount, p.Prices[0].Amount
		for _, pr := range p.Prices[1:] {
			lo, hi = min(lo, pr.Amount), max(hi, pr.Amount)
		}
		return map[string]any{"type": "AggregateOffer", "lowPrice": lo, "highPrice": hi, "priceCurrency": curr,
			"offerCount": len(p.Prices), "availability": avail, "url": offerURL}, nil
	}
	return nil, nil
}

// mobilizonCategory maps the format tags to Mobilizon's coarse category;
// "" when none applies.
func mobilizonCategory(tags []string) string {
	has := func(ts ...string) bool {
		for _, t := range ts {
			if slices.Contains(tags, t) {
				return true
			}
		}
		return false
	}
	switch {
	case has("bal-folk", "fest-noz"):
		return "PARTY"
	case has("concert", "session", "festival"):
		return "MUSIC"
	case has("workshop", "dance-workshop", "musician-workshop", "music-course"):
		return "WORKSHOPS_SKILL_SHARING"
	}
	return ""
}

// eventAttributes merges the venue's attributes with the event's own,
// which take precedence.
func eventAttributes(e Event) map[string]bool {
	out := map[string]bool{}
	if e.Location != nil {
		maps.Copy(out, e.Location.Attributes)
	}
	maps.Copy(out, e.Attributes)
	return out
}

// addAPEventPlatformFields sets the fields event platforms read: time
// zone, offers and payment link (FEP-0ea0), and Mobilizon's join mode,
// status, category and metadata.
func addAPEventPlatformFields(cfg *Config, ev *APEvent, e Event, pageURL string) {
	booking := eventBookingLink(cfg, e)
	offerURL := booking
	if offerURL == "" {
		offerURL = pageURL
	}
	ev.Offers, ev.IsAccessibleForFree = apEventOffers(e, offerURL)
	if booking != "" {
		ev.Attachment = append(ev.Attachment,
			APLink{Type: "Link", Rel: "payment", Href: booking, MediaType: "text/html", Name: "Tickets"},
			APPropertyValue{Type: "PropertyValue", Name: "mz:ticket:external_url", Value: booking})
	}
	attrs := eventAttributes(e)
	if v, ok := attrs["wheelchair"]; ok {
		val := "no"
		if v {
			val = "fully"
		}
		ev.Attachment = append(ev.Attachment, APPropertyValue{Type: "PropertyValue", Name: "mz:accessibility:wheelchairAccessible", Value: val})
	}
	if v, ok := attrs["smoke_free"]; ok {
		ev.Attachment = append(ev.Attachment, APPropertyValue{Type: "PropertyValue", Name: "mz:accessibility:smokeFree", Value: strconv.FormatBool(v)})
	}
	ev.JoinMode = "external"
	ev.ExternalParticipationURL = offerURL
	ev.ICalStatus = "CONFIRMED"
	if e.IsCancelled {
		ev.ICalStatus = "CANCELLED"
	}
	ev.Category = mobilizonCategory(e.Tags)
	ev.IsOnline = e.AttendanceMode == "online"
	ev.Draft = false
	ev.CommentsEnabled = false
	ev.RepliesModerationOption = "closed"
}

// ── Activities in Event form ─────────────────────────────────────────────

func buildCreateEventActivity(cfg *Config, slug string, e Event) Activity {
	base := actorURL(cfg, slug)
	return Activity{
		Context: apEventContext,
		Type:    "Create",
		ID:      apEventObjectID(cfg, e.ID) + "/create",
		Actor:   base,
		Object:  buildAPEvent(cfg, slug, e),
		To:      []string{"https://www.w3.org/ns/activitystreams#Public"},
		CC:      []string{base + "/followers"},
	}
}

func buildUpdateEventActivity(cfg *Config, slug string, e Event) Activity {
	base := actorURL(cfg, slug)
	ev := buildAPEvent(cfg, slug, e)
	ev.Updated = time.Now().UTC().Format(time.RFC3339)
	return Activity{
		Context: apEventContext,
		Type:    "Update",
		ID:      fmt.Sprintf("%s/activities/update-%d", apEventObjectID(cfg, e.ID), time.Now().UnixNano()),
		Actor:   base,
		Object:  ev,
		To:      []string{"https://www.w3.org/ns/activitystreams#Public"},
		CC:      []string{base + "/followers"},
	}
}

func buildDeleteEventActivity(cfg *Config, slug string, eventID int) Activity {
	base := actorURL(cfg, slug)
	objID := apEventObjectID(cfg, eventID)
	return Activity{
		Context: apEventContext,
		Type:    "Delete",
		ID:      objID + "/activities/delete",
		Actor:   base,
		Object:  APTombstone{Type: "Tombstone", ID: objID},
		To:      []string{"https://www.w3.org/ns/activitystreams#Public"},
		CC:      []string{base + "/followers"},
	}
}

// buildAnnounceEventActivity is the relay's boost for Event recipients:
// the object is the Event's IRI only, never an embedded Event (FEP-8a8e,
// as Pavillion does it — event platforms treat an Announce as a repost
// and dereference the object).
func buildAnnounceEventActivity(cfg *Config, relaySlug string, e Event) Activity {
	base := actorURL(cfg, relaySlug)
	return Activity{
		Context: apEventContext,
		Type:    "Announce",
		ID:      base + "/activities/announce-ev-" + strconv.FormatInt(time.Now().UnixNano(), 36),
		Actor:   base,
		Object:  apEventObjectID(cfg, e.ID),
		To:      []string{"https://www.w3.org/ns/activitystreams#Public"},
		CC:      []string{base + "/followers"},
	}
}

// ── Pair delivery ────────────────────────────────────────────────────────

type apRecipients = []struct{ ActorURI, InboxURL string }

// deliverPair posts noteAct to recipients that get Notes and eventAct to
// those that get Events.
func deliverPair(cfg *Config, db *sql.DB, actor *ActorRecord, noteAct, eventAct Activity, recipients apRecipients) error {
	notes, events := splitRecipients(cfg, db, recipients)
	return errors.Join(
		deliverActivityToInboxes(cfg, db, actor, noteAct, notes),
		deliverActivityToInboxes(cfg, db, actor, eventAct, events),
	)
}

// deliverPairToFollowers is deliverPair to all of actor's followers.
func deliverPairToFollowers(cfg *Config, db *sql.DB, actor *ActorRecord, noteAct, eventAct Activity) error {
	followers, err := listFollowers(db, actor.OrgID)
	if err != nil {
		return err
	}
	return deliverPair(cfg, db, actor, noteAct, eventAct, followers)
}

// splitRecipients sorts recipients into Note and Event recipients.
func splitRecipients(cfg *Config, db *sql.DB, recipients apRecipients) (notes, events apRecipients) {
	if len(cfg.APEventHosts) == 0 && len(cfg.APEventSoftware) == 0 {
		return recipients, nil
	}
	decided := map[string]bool{}
	for _, r := range recipients {
		host := inboxHost(r.InboxURL)
		want, ok := decided[host]
		if !ok {
			want = hostWantsEvent(cfg, db, host)
			decided[host] = want
		}
		if want {
			events = append(events, r)
		} else {
			notes = append(notes, r)
		}
	}
	return notes, events
}

func inboxHost(inbox string) string { return hostOf(inbox) }

// hostWantsEvent: listed hosts first (no NodeInfo needed — Pavillion has
// none), then the software list against the cached NodeInfo. Any lookup
// failure means Note.
func hostWantsEvent(cfg *Config, db *sql.DB, host string) bool {
	if host == "" {
		return false
	}
	for _, h := range cfg.APEventHosts {
		if strings.EqualFold(strings.TrimSpace(h), host) {
			return true
		}
	}
	if len(cfg.APEventSoftware) == 0 {
		return false
	}
	sw := remoteSoftware(db, host)
	if sw == "" {
		return false
	}
	for _, s := range cfg.APEventSoftware {
		if strings.EqualFold(strings.TrimSpace(s), sw) {
			return true
		}
	}
	return false
}

// ── NodeInfo cache (remote_instances) ────────────────────────────────────

const (
	nodeInfoTTL        = 24 * time.Hour
	nodeInfoFailureTTL = time.Hour
	nodeInfoTimeout    = 5 * time.Second
)

// nodeInfoLookup fetches a host's software name and version; a var so
// tests can stub the network.
var nodeInfoLookup = fetchNodeInfo

var nodeInfoGroup singleflight.Group

// remoteSoftware returns the host's NodeInfo software name (lowercase),
// from remote_instances while fresh, else looked up and stored. "" when
// unknown or the lookup failed.
func remoteSoftware(db *sql.DB, host string) string {
	var sw, lookupErr string
	var fetchedAt int64
	err := db.QueryRow("SELECT software, nodeinfo_fetched_at, nodeinfo_error FROM remote_instances WHERE host = ?", host).
		Scan(&sw, &fetchedAt, &lookupErr)
	if err == nil {
		ttl := nodeInfoTTL
		if lookupErr != "" {
			ttl = nodeInfoFailureTTL
		}
		if time.Since(time.Unix(fetchedAt, 0)) < ttl {
			return sw
		}
	}
	v, _, _ := nodeInfoGroup.Do(host, func() (any, error) {
		ctx, cancel := context.WithTimeout(context.Background(), nodeInfoTimeout)
		defer cancel()
		ni, err := nodeInfoLookup(ctx, host)
		if err != nil {
			logging.Infof("nodeinfo %s: %v (sending Notes)", host, err)
			storeNodeInfo(db, host, ni, err, time.Now())
			// A failed lookup means Note, whatever an older lookup said.
			return "", nil
		}
		storeNodeInfo(db, host, ni, nil, time.Now())
		return strings.ToLower(ni.Software), nil
	})
	return v.(string)
}

// fetchNodeInfo reads /.well-known/nodeinfo and the newest 2.x document it
// links (#2022, #2031).
func fetchNodeInfo(ctx context.Context, host string) (nodeInfo, error) {
	var index struct {
		Links []struct {
			Rel  string `json:"rel"`
			Href string `json:"href"`
		} `json:"links"`
	}
	if err := getFedJSON(ctx, "https://"+host+"/.well-known/nodeinfo", &index); err != nil {
		return nodeInfo{}, err
	}
	var href, best string
	for _, l := range index.Links {
		const prefix = "http://nodeinfo.diaspora.software/ns/schema/2."
		if strings.HasPrefix(l.Rel, prefix) && l.Rel > best {
			best, href = l.Rel, l.Href
		}
	}
	if href == "" {
		return nodeInfo{}, errors.New("no NodeInfo 2.x link")
	}
	if err := validateAPURL(href); err != nil {
		return nodeInfo{}, err
	}
	var doc struct {
		Software struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"software"`
		Usage struct {
			Users struct {
				Total       int `json:"total"`
				ActiveMonth int `json:"activeMonth"`
			} `json:"users"`
		} `json:"usage"`
		Metadata map[string]any `json:"metadata"`
	}
	if err := getFedJSON(ctx, href, &doc); err != nil {
		return nodeInfo{}, err
	}
	if doc.Software.Name == "" {
		return nodeInfo{}, errors.New("NodeInfo without software.name")
	}
	ni := nodeInfo{Software: doc.Software.Name, Version: doc.Software.Version,
		UsersTotal: doc.Usage.Users.Total, UsersActiveMonth: doc.Usage.Users.ActiveMonth}
	ni.Title, _ = doc.Metadata["nodeName"].(string)
	ni.Description, _ = doc.Metadata["nodeDescription"].(string)
	if r := []rune(ni.Description); len(r) > 500 {
		ni.Description = string(r[:500])
	}
	return ni, nil
}

// getFedJSON GETs a JSON document through the fediverse client (private
// addresses blocked), at most 1 MiB.
func getFedJSON(ctx context.Context, rawURL string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := fedHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: HTTP %d", rawURL, resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}

// ── GET /events/{id}/ap-event ────────────────────────────────────────────

// apEventObjectHandler serves the Event object, so receivers can
// dereference what they were sent (and what the relay's Announce points
// at). Gone, hidden or unpublished events answer 410 with a Tombstone.
func apEventObjectHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.Atoi(r.PathValue("id"))
		if err != nil || id <= 0 {
			http.NotFound(w, r)
			return
		}
		ctx := r.Context()
		e, err := client.GetEvent(ctx, id)
		w.Header().Set("Content-Type", "application/activity+json")
		if errors.Is(err, errNotFound) || errors.Is(err, errExpired) || errors.Is(err, errForbidden) || (err == nil && !e.IsPublished) {
			w.WriteHeader(http.StatusGone)
			json.NewEncoder(w).Encode(APTombstone{Context: APContext, Type: "Tombstone", ID: apEventObjectID(cfg, id)})
			return
		}
		if err != nil {
			http.Error(w, "upstream error", http.StatusBadGateway)
			return
		}
		slug := cfg.RelayActorName
		if e.OrganizationID != nil {
			if org, oerr := client.GetOrganization(ctx, *e.OrganizationID); oerr == nil {
				slug = effectiveSlug(org)
			}
		}
		setAPZone(client.InstanceLocation(ctx))
		ev := buildAPEvent(cfg, slug, e)
		ev.Context = apEventContext
		w.Header().Set("Cache-Control", "public, max-age=300")
		json.NewEncoder(w).Encode(ev)
	}
}
