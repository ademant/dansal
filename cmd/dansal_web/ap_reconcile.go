package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

// Fediverse reconciliation (#2032). Every event delivered to an audience
// (org followers, relay followers = org_id 0, tag followers = org_id -1)
// keeps a row in `delivered` with a hash of what was sent. A periodic run
// compares that with the event as it is now, however it was changed (admin
// form, API, feed import, cancel action, …):
//   - changed content → Update to the same audience;
//   - unpublished, deleted or gone → Delete;
//   - moved to another org → Move (the existing transfer handling);
//   - over → stop watching.
// Like Telegram's planTelegram, the decisions are a pure function
// (planAPReconcile, planMissingEvent) with table tests; the run only
// executes them, at most apReconcileMaxActions per run.

const (
	apReconcileInterval   = 5 * time.Minute
	apReconcileMaxActions = 50
)

// apContentHash covers everything a remote server shows of an event: the
// Note text, its image and the Event object (without its timestamps, which
// change on any edit). Actor-independent, so one hash serves every audience.
func apContentHash(cfg *Config, e Event) string {
	ev := buildAPEvent(cfg, "-", e)
	// Timestamps change on any edit; the zone only changes how the same
	// instants are written.
	ev.Published, ev.Updated = "", ""
	ev.StartTime, ev.EndTime, ev.Timezone = e.StartTime, e.EndTime, ""
	evJSON, _ := json.Marshal(ev)
	h := sha256.New()
	io.WriteString(h, buildNoteContent(cfg, e))
	h.Write([]byte{0})
	if doc, ok := apEventImage(cfg, e); ok {
		io.WriteString(h, doc.URL+"\x00"+doc.Name)
	}
	h.Write([]byte{0})
	h.Write(evJSON)
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// apReconcileAction is one planned step.
type apReconcileAction struct {
	// Kind: "adopt" (record the hash, send nothing — rows from before
	// #2032), "update", "move" (real org row, the event now belongs to
	// another org), "delete" (the event left its org), "lookup" (the event
	// is not among the upcoming published ones: ask the API why), "close"
	// (stop watching without sending).
	Kind  string
	Row   apTrackRow
	Hash  string
	Event Event
}

// planAPReconcile decides what to do for each watched row. current holds
// the upcoming (not yet ended) published events by ID. Rows without a
// recorded hash are adopted (in current) or closed (not in current), so a
// deploy sends nothing for what was delivered before. Updates, moves,
// deletes and lookups count towards max; adopt and close are free.
func planAPReconcile(rows []apTrackRow, current map[int]Event, hashOf func(Event) string, max int) []apReconcileAction {
	hashes := map[int]string{}
	hash := func(e Event) string {
		h, ok := hashes[e.ID]
		if !ok {
			h = hashOf(e)
			hashes[e.ID] = h
		}
		return h
	}
	var out []apReconcileAction
	budget := max
	for _, r := range rows {
		e, ok := current[r.EventID]
		if r.Hash == "" {
			if ok {
				out = append(out, apReconcileAction{Kind: "adopt", Row: r, Hash: hash(e), Event: e})
			} else {
				out = append(out, apReconcileAction{Kind: "close", Row: r})
			}
			continue
		}
		var kind string
		switch {
		case !ok:
			kind = "lookup"
		case r.OrgID > 0 && e.OrganizationID == nil:
			kind = "delete"
		case r.OrgID > 0 && *e.OrganizationID != r.OrgID:
			kind = "move"
		case hash(e) != r.Hash:
			kind = "update"
		default:
			continue
		}
		if budget == 0 {
			continue // leftovers: next run
		}
		budget--
		a := apReconcileAction{Kind: kind, Row: r}
		if ok {
			a.Event, a.Hash = e, hash(e)
		}
		out = append(out, a)
	}
	return out
}

// planMissingEvent decides about a watched event that is not among the
// upcoming published ones, from the API's answer for it: gone or not
// public → "delete"; over → "close"; anything else (a transient error, or
// an upcoming event the list didn't return) → "skip" until the next run.
func planMissingEvent(e Event, err error, now time.Time) string {
	if err != nil {
		if errors.Is(err, errNotFound) || errors.Is(err, errExpired) || errors.Is(err, errForbidden) {
			return "delete"
		}
		return "skip"
	}
	if !e.IsPublished {
		return "delete"
	}
	end := e.EndTime
	if end == "" {
		end = e.StartTime
	}
	if t, err := time.Parse(time.RFC3339, end); err == nil && t.Before(now) {
		return "close"
	}
	return "skip"
}

// reconcileDeliveries runs one reconciliation pass.
func reconcileDeliveries(cfg *Config, db *sql.DB, client *DansalClient, relayActor *ActorRecord) {
	rows, err := listTrackedDeliveries(db)
	if err != nil {
		logging.Errorf("ap reconcile: list: %v", err)
		return
	}
	if len(rows) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	setAPZone(client.InstanceLocation(ctx))
	upcoming, err := client.GetUpcomingPublishedEvents(ctx)
	if err != nil {
		logging.Errorf("ap reconcile: load events: %v", err)
		return // without the full list, "missing" would mean nothing
	}
	current := make(map[int]Event, len(upcoming))
	for _, e := range upcoming {
		current[e.ID] = e
	}
	hashOf := func(e Event) string { return apContentHash(cfg, e) }
	for _, a := range planAPReconcile(rows, current, hashOf, apReconcileMaxActions) {
		r := a.Row
		switch a.Kind {
		case "adopt":
			setDeliveredHash(db, r.EventID, r.OrgID, a.Hash)
		case "close":
			closeDelivered(db, r.EventID, r.OrgID)
		case "update":
			if apSendUpdate(cfg, db, relayActor, r, a.Event) {
				setDeliveredHash(db, r.EventID, r.OrgID, a.Hash)
			}
		case "move":
			apMoveEvent(cfg, db, a.Event, r.OrgID, *a.Event.OrganizationID)
		case "delete":
			apSendDelete(cfg, db, relayActor, r)
		case "lookup":
			e, err := client.GetEvent(ctx, r.EventID)
			switch planMissingEvent(e, err, time.Now()) {
			case "delete":
				apSendDelete(cfg, db, relayActor, r)
			case "close":
				closeDelivered(db, r.EventID, r.OrgID)
			}
		}
	}
}

// apSendUpdate sends the current event to the row's audience. Reports
// whether the row's hash may be recorded (also when there's nobody to send
// to, so the row doesn't come up again every run).
func apSendUpdate(cfg *Config, db *sql.DB, relayActor *ActorRecord, r apTrackRow, e Event) bool {
	switch {
	case r.OrgID > 0:
		actor, err := getActorByOrgID(db, r.OrgID)
		if err != nil {
			return true
		}
		deliverOrgUpdate(cfg, db, actor, e)
	case r.OrgID == 0:
		// Relay followers got the org's Note through the relay's Announce;
		// an Update must come from the Note's author, the org.
		if relayActor == nil || e.OrganizationID == nil {
			return true
		}
		orgActor, err := getActorByOrgID(db, *e.OrganizationID)
		if err != nil {
			return true
		}
		followers, err := listFollowers(db, relayActor.OrgID)
		if err != nil {
			return false
		}
		if err := deliverPair(cfg, db, orgActor, buildUpdateActivity(cfg, orgActor.OrgSlug, e), buildUpdateEventActivity(cfg, orgActor.OrgSlug, e), followers); err != nil {
			logging.Errorf("ap reconcile: relay update event %d: %v", e.ID, err)
			return false
		}
	case r.OrgID == -1:
		// Tag followers got a Note attributed to the relay actor.
		if relayActor == nil {
			return true
		}
		if err := deliverPair(cfg, db, relayActor, buildUpdateActivity(cfg, relayActor.OrgSlug, e), buildUpdateEventActivity(cfg, relayActor.OrgSlug, e), tagFollowerTargets(db, e.Tags)); err != nil {
			logging.Errorf("ap reconcile: tag update event %d: %v", e.ID, err)
			return false
		}
	}
	return true
}

// apSendDelete sends a Delete for the event to the row's audience and stops
// watching the row.
func apSendDelete(cfg *Config, db *sql.DB, relayActor *ActorRecord, r apTrackRow) {
	switch {
	case r.OrgID > 0:
		deliverDeleteToFollowers(cfg, db, r.EventID, r.OrgID)
	case r.OrgID == 0 && relayActor != nil:
		// Signed by the org that authored the Note, when it is known.
		signer := relayActor
		if orgID, ok := deliveredOrgOf(db, r.EventID); ok {
			if a, err := getActorByOrgID(db, orgID); err == nil {
				signer = a
			}
		}
		if followers, err := listFollowers(db, relayActor.OrgID); err == nil {
			deliverPair(cfg, db, signer, buildDeleteActivity(cfg, signer.OrgSlug, r.EventID), buildDeleteEventActivity(cfg, signer.OrgSlug, r.EventID), followers)
		}
	case r.OrgID == -1 && relayActor != nil:
		// The event's tags may be gone with it: every tag follower gets the
		// Delete; servers that never saw the Note ignore it.
		if followers, err := listAllTagFollowers(db); err == nil {
			deliverPair(cfg, db, relayActor, buildDeleteActivity(cfg, relayActor.OrgSlug, r.EventID), buildDeleteEventActivity(cfg, relayActor.OrgSlug, r.EventID), followers)
		}
	}
	closeDelivered(db, r.EventID, r.OrgID)
}

// apMoveEvent handles an event that moved from oldOrgID to newOrgID outside
// the admin form: Move to the old org's followers, Create to the new org's.
func apMoveEvent(cfg *Config, db *sql.DB, e Event, oldOrgID, newOrgID int) {
	logging.Infof("ap reconcile: event %d moved from org %d to org %d", e.ID, oldOrgID, newOrgID)
	deliverTransferNotification(cfg, db, e, oldOrgID, newOrgID)
	markEventTransferred(db, e.ID, oldOrgID, newOrgID)
	if !isDelivered(db, e.ID, newOrgID) {
		deliverToNewOrganization(cfg, db, e, newOrgID)
		markDelivered(db, e.ID, newOrgID, false)
		setDeliveredHash(db, e.ID, newOrgID, apContentHash(cfg, e))
	}
}

// deliveredOrgOf returns the real org an event was last delivered for.
func deliveredOrgOf(db *sql.DB, eventID int) (int, bool) {
	var orgID int
	err := db.QueryRow(`SELECT org_id FROM delivered WHERE event_id = ? AND org_id > 0
		ORDER BY transferred_to IS NOT NULL, delivered_at DESC LIMIT 1`, eventID).Scan(&orgID)
	return orgID, err == nil
}

// tagFollowerTargets collects the followers of any of tags, once per inbox.
func tagFollowerTargets(db *sql.DB, tags []string) []struct{ ActorURI, InboxURL string } {
	seen := map[string]bool{}
	var targets []struct{ ActorURI, InboxURL string }
	for _, tag := range tags {
		fs, err := listTagFollowers(db, tag)
		if err != nil {
			logging.Errorf("tag followers %s: %v", tag, err)
			continue
		}
		for _, f := range fs {
			if !seen[f.InboxURL] {
				seen[f.InboxURL] = true
				targets = append(targets, f)
			}
		}
	}
	return targets
}
