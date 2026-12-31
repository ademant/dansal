package main

import (
	"database/sql"
	"sort"
	"strconv"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

// Announcing new events to the fediverse (#2387). pollAndDeliver used to
// load one API page — the next 100 upcoming events — so how early an event
// was announced depended on how many others came before it (on prod about
// six weeks), and when places freed up several events of one org went out
// in one run. Now every upcoming published event is considered, and
// planAPAnnounce decides, as a pure function, what to send:
//
//   - the org's own followers get Create as soon as the event is published,
//     whatever its start date — they follow that org on purpose;
//   - the relay boost and the tag followers only get events starting within
//     ap_announce_days (default 60, 0 = no limit), so the notice period is
//     the same for every event;
//   - at most apAnnounceCapPerRun new events per audience (relay, tag
//     followers, each org) per run, earliest start first; the rest stay
//     queued — not marked delivered — for the next poll;
//   - no flood at rollout: events created before the first run of this
//     version (site setting ap_announce_since) reach their org's followers
//     under the same notice period as the relay, so the backlog drains
//     gradually instead of in one go, and nothing is seeded as delivered
//     (seeded rows would make the reconciler send Update/Delete for posts
//     nobody received).
//
// Events that have already started, and cancelled events not yet delivered,
// are not announced.

// apAnnounceCapPerRun is the most new events one audience gets per poll.
const apAnnounceCapPerRun = 3

// apAnnounceSinceKey is the site_settings key holding the rollout marker.
const apAnnounceSinceKey = "ap_announce_since"

// delivered-table audiences besides real org IDs.
const (
	apAudienceRelay = 0
	apAudienceTags  = -1
)

// apAnnounceAction is one planned delivery: Audience is an org ID (org
// followers), apAudienceRelay or apAudienceTags.
type apAnnounceAction struct {
	Audience int
	Event    Event
}

// apAnnounceState is what the planner needs to know besides the events.
type apAnnounceState struct {
	Now   time.Time
	Since time.Time // rollout marker: events created before it are "old"
	Days  int       // ap_announce_days; 0 = no limit
	Cap   int       // per audience and run; 0 = no limit
	Relay bool      // a relay actor exists
	// Delivered reports whether the event already went to the audience.
	Delivered func(eventID, audience int) bool
	// HasActor reports whether the org has an ActivityPub actor.
	HasActor func(orgID int) bool
	// Shares reports whether the org allows relay/tag sharing (#2010).
	Shares func(orgID int) bool
}

// apParseTime parses an API timestamp: RFC 3339, or SQLite's
// "YYYY-MM-DD HH:MM:SS" (UTC).
func apParseTime(s string) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339, "2006-01-02 15:04:05", "2006-01-02T15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// planAPAnnounce returns the deliveries for this run, earliest start first.
func planAPAnnounce(events []Event, st apAnnounceState) []apAnnounceAction {
	type item struct {
		e     Event
		start time.Time
	}
	var items []item
	for _, e := range events {
		start, ok := apParseTime(e.StartTime)
		if !ok || !start.After(st.Now) || e.OrganizationID == nil {
			continue // unparseable, already started, or no org to speak for it
		}
		items = append(items, item{e, start})
	}
	sort.SliceStable(items, func(i, j int) bool {
		if !items[i].start.Equal(items[j].start) {
			return items[i].start.Before(items[j].start)
		}
		return items[i].e.ID < items[j].e.ID
	})

	horizon := st.Now.Add(time.Duration(st.Days) * 24 * time.Hour)
	count := map[int]int{}
	var out []apAnnounceAction
	take := func(audience int, e Event) {
		if st.Cap > 0 && count[audience] >= st.Cap {
			return // queued for the next run
		}
		count[audience]++
		out = append(out, apAnnounceAction{Audience: audience, Event: e})
	}
	for _, it := range items {
		e, orgID := it.e, *it.e.OrganizationID
		// A cancelled event that nobody received yet is not news.
		if e.IsCancelled {
			continue
		}
		inWindow := st.Days <= 0 || it.start.Before(horizon)
		fresh := false
		if created, ok := apParseTime(e.CreatedAt); ok && !st.Since.IsZero() {
			fresh = !created.Before(st.Since)
		}
		hasActor := st.HasActor(orgID)
		if hasActor && (inWindow || fresh) && !st.Delivered(e.ID, orgID) {
			take(orgID, e)
		}
		if !st.Relay || !inWindow {
			continue
		}
		relayDue := hasActor && !st.Delivered(e.ID, apAudienceRelay)
		tagsDue := len(e.Tags) > 0 && !st.Delivered(e.ID, apAudienceTags)
		if (relayDue || tagsDue) && !st.Shares(orgID) {
			continue // #2010: opted out; nothing marked, opting in catches up
		}
		if relayDue {
			take(apAudienceRelay, e)
		}
		if tagsDue {
			take(apAudienceTags, e)
		}
	}
	return out
}

// planIndexNow returns the event IDs to ping IndexNow for (#1363), once per
// publish and once per cancellation, and the sentinel rows to mark. All in
// one batch (#2387): one goroutine per event would start hundreds on the
// first run of this version.
func planIndexNow(events []Event, now time.Time, delivered func(eventID, sentinel int) bool) (ids []int, marks [][2]int) {
	seen := map[int]bool{}
	add := func(id, sentinel int) {
		marks = append(marks, [2]int{id, sentinel})
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for _, e := range events {
		if start, ok := apParseTime(e.StartTime); !ok || !start.After(now) {
			continue
		}
		if !delivered(e.ID, indexNowPublishedSentinel) {
			add(e.ID, indexNowPublishedSentinel)
		}
		if e.IsCancelled && !delivered(e.ID, indexNowCancelledSentinel) {
			add(e.ID, indexNowCancelledSentinel)
		}
	}
	return ids, marks
}

// indexNowPing sends the poll's batched IndexNow ping; a variable so tests
// can count the calls.
var indexNowPing = notifyIndexNow

// apAnnounceSince returns the rollout marker, storing now on the first call.
func apAnnounceSince(db *sql.DB, now time.Time) time.Time {
	db.Exec("INSERT OR IGNORE INTO site_settings (key, value) VALUES (?, ?)", apAnnounceSinceKey, strconv.FormatInt(now.Unix(), 10))
	v, err := strconv.ParseInt(getSiteSetting(db, apAnnounceSinceKey), 10, 64)
	if err != nil {
		logging.Errorf("delivery: bad %s: %v", apAnnounceSinceKey, err)
		return now
	}
	return time.Unix(v, 0)
}

// deliveredSet loads the delivered (event, audience) pairs for events. On
// an error the caller must skip the run: an empty set would resend
// everything.
func deliveredSet(db *sql.DB, events []Event) (map[[2]int]bool, error) {
	set := map[[2]int]bool{}
	if len(events) == 0 {
		return set, nil
	}
	minID := events[0].ID
	for _, e := range events {
		minID = min(minID, e.ID)
	}
	rows, err := db.Query("SELECT event_id, org_id FROM delivered WHERE event_id >= ?", minID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var ev, org int
		if err := rows.Scan(&ev, &org); err != nil {
			return nil, err
		}
		set[[2]int{ev, org}] = true
	}
	return set, rows.Err()
}
