package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/ademant/dansal/internal/logging"
	"html"
	"net/http"
	"strconv"
	"time"
)

func startDelivery(cfg *Config, db *sql.DB, client *DansalClient, relayActor *ActorRecord) {
	ticker := time.NewTicker(time.Duration(cfg.PollSecs) * time.Second)
	lastPoll := time.Now().Add(-time.Duration(cfg.PollSecs) * time.Second)
	// #2032: changes, unpublishing and deletions, whatever path made them.
	go func() {
		t := time.NewTicker(apReconcileInterval)
		defer t.Stop()
		for range t.C {
			reconcileDeliveries(cfg, db, client, relayActor)
		}
	}()

	for range ticker.C {
		pollAndDeliver(cfg, db, client, relayActor, lastPoll)
		lastPoll = time.Now()
	}
}

const maxDeliveryAttempts = 8

// #1363: reserved org_id sentinels in the `delivered` table for the
// poll-driven IndexNow pings above — distinct from #956's tag-delivery
// sentinel (org_id=-1) and the relay sentinel (org_id=0).
const (
	indexNowPublishedSentinel = -4
	indexNowCancelledSentinel = -5
)

// deliveredOrgIsReal reports whether a delivered row names a real org rather
// than a reserved sentinel: 0 (relay), -1 (tag followers), -4/-5 (IndexNow).
// Sentinel rows are never the event's original org, so they must not be read
// as a transfer (#1677).
func deliveredOrgIsReal(orgID int) bool {
	return orgID > 0
}

// findTransferOrigin returns the org that first received the event when that
// org differs from currentOrgID, i.e. the event was transferred. Sentinel rows
// are skipped.
func findTransferOrigin(history []deliveredRow, currentOrgID int) (int, bool) {
	for _, h := range history {
		if h.TransferredTo != nil || h.IsUpdate || !deliveredOrgIsReal(h.OrgID) {
			continue
		}
		if h.OrgID != currentOrgID {
			return h.OrgID, true
		}
	}
	return 0, false
}

// deliveryBackoff returns the number of seconds to wait before the next retry.
func deliveryBackoff(attempts int) int64 {
	switch {
	case attempts <= 1:
		return 5 * 60
	case attempts == 2:
		return 15 * 60
	case attempts == 3:
		return 60 * 60
	case attempts == 4:
		return 4 * 60 * 60
	default:
		return 24 * 60 * 60
	}
}

// retryFailedDeliveries retries pending per-follower delivery failures with backoff.
func retryFailedDeliveries(cfg *Config, db *sql.DB) {
	failures, err := pendingDeliveryFailures(db, time.Now().Unix())
	if err != nil {
		logging.Errorf("delivery retry: list pending: %v", err)
		return
	}
	for _, f := range failures {
		actor, actorErr := getActorByOrgID(db, f.OrgID)
		var postErr error
		if actorErr != nil {
			// #1440 (G3): an org whose actor row is gone (e.g. the org itself
			// was deleted — delivery_failures has no FK/cascade to actors)
			// must still count toward give-up like any other failure;
			// `continue`ing here left such a row's attempts/next_attempt_at
			// frozen forever, so it was never swept.
			logging.Errorf("delivery retry: get actor org %d: %v", f.OrgID, actorErr)
			postErr = actorErr
		} else {
			keyID := actorKeyID(cfg, actor.OrgSlug)
			postErr = postToInbox(context.Background(), f.InboxURL, keyID, actor.PrivateKeyPEM, []byte(f.ActivityJSON))
		}
		if errors.Is(postErr, errHostBlocked) {
			deleteDeliveryFailure(db, f.ActivityID, f.OrgID, f.InboxURL) // #2031
			continue
		}
		if postErr != nil {
			newAttempts := f.Attempts + 1
			if newAttempts > maxDeliveryAttempts {
				logging.Warnf("delivery retry: giving up on %s after %d attempts: %v", f.InboxURL, f.Attempts, postErr)
				deliveryStats.add(f.InboxURL, activityTypeOf([]byte(f.ActivityJSON)), outcomeGaveUp)
				deleteDeliveryFailure(db, f.ActivityID, f.OrgID, f.InboxURL)
				// #1490 (G12): a give-up here means this inbox has failed
				// maxDeliveryAttempts times in a row; count it toward
				// removing the follower rather than retaining a dead
				// actor_uri/inbox_url indefinitely.
				removed, bumpErr := bumpFollowerFailCount(db, f.OrgID, f.InboxURL, cfg.FollowerMaxFailures)
				if bumpErr != nil {
					logging.Errorf("delivery retry: bump follower fail count for %s: %v", f.InboxURL, bumpErr)
				} else if removed {
					logging.Warnf("delivery retry: removed follower %s after %d give-ups", f.InboxURL, cfg.FollowerMaxFailures)
				}
			} else {
				nextAttempt := time.Now().Unix() + deliveryBackoff(newAttempts)
				if dbErr := updateDeliveryFailure(db, f.ActivityID, f.OrgID, f.InboxURL, postErr.Error(), newAttempts, nextAttempt); dbErr != nil {
					logging.Errorf("delivery retry: update record: %v", dbErr)
				}
			}
		} else {
			logging.Debugf("delivery retry: succeeded to %s (activity %s)", f.InboxURL, f.ActivityID)
			deleteDeliveryFailure(db, f.ActivityID, f.OrgID, f.InboxURL)
			// #1490 (G12): a successful retry means this inbox is alive
			// again — don't let fail_count accumulate across unrelated
			// outages toward removal.
			if err := resetFollowerFailCount(db, f.OrgID, f.InboxURL); err != nil {
				logging.Errorf("delivery retry: reset follower fail count for %s: %v", f.InboxURL, err)
			}
		}
	}
}

func pollAndDeliver(cfg *Config, db *sql.DB, client *DansalClient, relayActor *ActorRecord, since time.Time) {
	// #1950: also flushes what deliveries outside the poll (Accepts,
	// board-open notes, updates) counted since the last cycle.
	defer flushDeliveryStats(db, time.Now())
	retryFailedDeliveries(cfg, db)

	after := since.UTC().Format(time.RFC3339)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	setAPZone(client.InstanceLocation(ctx)) // #2022: Event times and timezone

	events, err := client.GetEvents(ctx, after)
	if err != nil {
		logging.Errorf("delivery poll: %v", err)
		return
	}

	for _, e := range events {
		// #1363: ping IndexNow for a publish/cancel regardless of which
		// client made the change. The admin UI already does this
		// synchronously at save time (admin_events.go), but a write coming
		// straight through the API (e.g. wp-dansal flipping is_published/
		// is_cancelled via PATCH) never touches dansal_web at all, so
		// nothing pings IndexNow for it. This poll already re-fetches every
		// upcoming published event each cycle, so it doubles as the catch:
		// reuse the `delivered` table's org_id-sentinel convention (see
		// #956's tag delivery, org_id=-1) to ping each transition once.
		if !isDelivered(db, e.ID, indexNowPublishedSentinel) {
			go notifyIndexNow(cfg.publicBaseURL(), siteCfg.IndexNowKey(), []int{e.ID})
			markDelivered(db, e.ID, indexNowPublishedSentinel, false)
		}
		if e.IsCancelled && !isDelivered(db, e.ID, indexNowCancelledSentinel) {
			go notifyIndexNow(cfg.publicBaseURL(), siteCfg.IndexNowKey(), []int{e.ID})
			markDelivered(db, e.ID, indexNowCancelledSentinel, false)
		}

		if e.OrganizationID == nil {
			continue
		}
		orgID := *e.OrganizationID
		actor, actorErr := getActorByOrgID(db, orgID)

		// Deliver to org followers
		if actorErr == nil && !isDelivered(db, e.ID, orgID) {
			if err := deliverPairToFollowers(cfg, db, actor, buildCreateActivity(cfg, actor.OrgSlug, e), buildCreateEventActivity(cfg, actor.OrgSlug, e)); err != nil {
				logging.Errorf("delivery event %d org %d: %v", e.ID, orgID, err)
			} else {
				if err := markDelivered(db, e.ID, orgID, false); err != nil {
					logging.Errorf("mark delivered event %d org %d: %v", e.ID, orgID, err)
				}
				setDeliveredHash(db, e.ID, orgID, apContentHash(cfg, e)) // #2032
			}
		}

		// #2010: an org that opted out is neither boosted by the relay nor
		// sent to tag followers. Nothing is marked delivered for it, so
		// opting back in shares its upcoming events on the next poll.
		share := false
		if relayActor != nil && (!isDelivered(db, e.ID, 0) || len(e.Tags) > 0 && !isDelivered(db, e.ID, -1)) {
			share, _ = orgRelaySharing(ctx, client, orgID)
		}

		// Relay Announce{Note}: the relay actor signs the boost; the Note
		// stays attributed to the org.
		if share && relayActor != nil && actorErr == nil && !isDelivered(db, e.ID, 0) {
			if err := deliverPairToFollowers(cfg, db, relayActor, buildAnnounceActivity(cfg, relayActor.OrgSlug, actor.OrgSlug, e), buildAnnounceEventActivity(cfg, relayActor.OrgSlug, e)); err != nil {
				logging.Errorf("relay delivery event %d: %v", e.ID, err)
			} else {
				if err := markDelivered(db, e.ID, 0, false); err != nil {
					logging.Errorf("mark relay delivered event %d: %v", e.ID, err)
				}
				setDeliveredHash(db, e.ID, 0, apContentHash(cfg, e))
			}
		}

		// Tag follower delivery (#956): deliver Create{Note} to remote actors
		// that follow any of the event's tags. Uses org_id = -1 as a sentinel
		// in the delivered table so each event is delivered at most once.
		if share && relayActor != nil && len(e.Tags) > 0 && !isDelivered(db, e.ID, -1) {
			if err := deliverEventToTagFollowers(cfg, db, relayActor, e); err != nil {
				logging.Errorf("tag delivery event %d: %v", e.ID, err)
			} else {
				if err := markDelivered(db, e.ID, -1, false); err != nil {
					logging.Errorf("mark tag delivered event %d: %v", e.ID, err)
				}
				setDeliveredHash(db, e.ID, -1, apContentHash(cfg, e))
			}
		}
	}
}

// deliverActivityToFollowers signs and POSTs activity to every org follower,
// recording per-follower failures in delivery_failures so the retry loop can
// pick them up later.
func deliverActivityToFollowers(cfg *Config, db *sql.DB, actor *ActorRecord, activity Activity) error {
	followers, err := listFollowers(db, actor.OrgID)
	if err != nil {
		return err
	}
	return deliverActivityToInboxes(cfg, db, actor, activity, followers)
}

// deliverActivityToInboxes is deliverActivityToFollowers for a given subset
// of the actor's followers.
func deliverActivityToInboxes(cfg *Config, db *sql.DB, actor *ActorRecord, activity Activity, followers []struct{ ActorURI, InboxURL string }) error {
	if activity.Context == nil {
		activity.Context = APContext // Event-form activities bring their own (#2022)
	}
	if len(followers) == 0 {
		return nil
	}

	body, err := json.Marshal(activity)
	if err != nil {
		return err
	}

	keyID := actorKeyID(cfg, actor.OrgSlug)
	now := time.Now().Unix()

	for _, f := range followers {
		if isURLBlocked(f.InboxURL) {
			continue // #2031: kept as a follower, not delivered to
		}
		if err := postToInbox(context.Background(), f.InboxURL, keyID, actor.PrivateKeyPEM, body); err != nil {
			logging.Errorf("deliver to %s: %v", f.InboxURL, err)
			nextAttempt := now + deliveryBackoff(1)
			if dbErr := insertDeliveryFailure(db, activity.ID, actor.OrgID, f.InboxURL, string(body), err.Error(), nextAttempt); dbErr != nil {
				logging.Errorf("delivery: record failure for %s: %v", f.InboxURL, dbErr)
			}
		} else {
			deleteDeliveryFailure(db, activity.ID, actor.OrgID, f.InboxURL)
			if dbErr := resetFollowerFailCount(db, actor.OrgID, f.InboxURL); dbErr != nil {
				logging.Errorf("delivery: reset follower fail count for %s: %v", f.InboxURL, dbErr)
			}
		}
	}
	return nil
}

// deliverEventToTagFollowers sends Create to all remote actors that follow
// any of the event's tags, once per inbox, signed by the relay actor — a
// Note, or an Event for event platforms (#2022). Failures are recorded for
// the retry loop. The delivered table entry (org_id = -1) is set by the
// caller.
func deliverEventToTagFollowers(cfg *Config, db *sql.DB, relayActor *ActorRecord, event Event) error {
	targets := tagFollowerTargets(db, event.Tags)
	return deliverPair(cfg, db, relayActor, buildCreateActivity(cfg, relayActor.OrgSlug, event), buildCreateEventActivity(cfg, relayActor.OrgSlug, event), targets)
}

// deliverRelayProfileUpdate tells existing relay followers to refresh the
// synthetic actor after its avatar or banner changes.
func deliverRelayProfileUpdate(cfg *Config, db *sql.DB) {
	actor, err := ensureRelayActor(db, cfg.RelayActorName)
	if err != nil {
		logging.Errorf("relay profile update: load actor: %v", err)
		return
	}
	base := actorURL(cfg, actor.OrgSlug)
	activity := Activity{
		Type:   "Update",
		ID:     base + "/activities/profile-" + strconv.FormatInt(time.Now().UnixNano(), 36),
		Actor:  base,
		Object: relayActorFromRecord(cfg, actor),
		To:     []string{"https://www.w3.org/ns/activitystreams#Public"},
		CC:     []string{base + "/followers"},
	}
	if err := deliverActivityToFollowers(cfg, db, actor, activity); err != nil {
		logging.Errorf("relay profile update: %v", err)
	}
}

// deliverOrgProfileUpdate sends an Update of an org's actor to its
// followers when the saved org changed the actor document (#2258). before is
// the org as it was loaded ahead of the save.
func deliverOrgProfileUpdate(cfg *Config, db *sql.DB, client *DansalClient, before Organization) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	actor, err := getActorByOrgID(db, before.ID)
	if err != nil {
		return // no actor yet: nobody follows it
	}
	after, err := client.GetOrganization(ctx, before.ID)
	if err != nil {
		logging.Errorf("org %d profile update: load org: %v", before.ID, err)
		return
	}
	newDoc := actorFromOrg(cfg, after, actor)
	oldJSON, _ := json.Marshal(actorFromOrg(cfg, before, actor))
	newJSON, _ := json.Marshal(newDoc)
	if bytes.Equal(oldJSON, newJSON) {
		return
	}
	base := actorURL(cfg, actor.OrgSlug)
	activity := Activity{
		Type:   "Update",
		ID:     base + "/activities/profile-" + strconv.FormatInt(time.Now().UnixNano(), 36),
		Actor:  base,
		Object: newDoc,
		To:     []string{"https://www.w3.org/ns/activitystreams#Public"},
		CC:     []string{base + "/followers"},
	}
	if err := deliverActivityToFollowers(cfg, db, actor, activity); err != nil {
		logging.Errorf("org %d profile update: %v", before.ID, err)
	}
}

// buildAnnounceActivity boosts the org's event Note from the relay actor.
// The object is the Note itself (attributed to orgSlug), not the org's
// Create: Mastodon only accepts an Announce of a status object and drops one
// whose embedded activity it would have to resolve by an id that 404s (#1947).
// The embedded Note's id (/events/N) is served as activity+json, so a
// receiver that re-fetches it gets the same object.
func buildAnnounceActivity(cfg *Config, relaySlug, orgSlug string, e Event) Activity {
	base := actorURL(cfg, relaySlug)
	return Activity{
		Type:   "Announce",
		ID:     base + "/activities/announce-" + strconv.FormatInt(time.Now().UnixNano(), 36),
		Actor:  base,
		Object: buildNoteFromEvent(cfg, orgSlug, e),
		To:     []string{"https://www.w3.org/ns/activitystreams#Public"},
		CC:     []string{base + "/followers"},
	}
}

func deliverUpdateToFollowers(cfg *Config, db *sql.DB, client *DansalClient, eventID int) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	event, err := client.GetEvent(ctx, eventID)
	if err != nil || event.OrganizationID == nil {
		return
	}

	// Check if organization changed by looking at delivery history
	history, err := getEventDeliveryHistory(db, eventID)
	if err != nil {
		logging.Errorf("check event history for transfer: %v", err)
	}

	// Organization changed - handle transfer
	if oldOrgID, ok := findTransferOrigin(history, *event.OrganizationID); ok {
		handleEventTransfer(cfg, db, client, eventID, oldOrgID, *event.OrganizationID)
		return
	}

	// Normal update delivery
	actor, err := getActorByOrgID(db, *event.OrganizationID)
	if err != nil {
		return
	}
	deliverOrgUpdate(cfg, db, actor, event)
	setDeliveredHash(db, eventID, actor.OrgID, apContentHash(cfg, event)) // #2032: reconciliation won't resend
}

// deliverOrgUpdate sends an Update for event to the org's followers; late
// followers get the Create first.
func deliverOrgUpdate(cfg *Config, db *sql.DB, actor *ActorRecord, event Event) {
	eventID := event.ID
	// #2011: a follower who joined after the event's first delivery never
	// got its Create; Mastodon and Pixelfed drop an Update for an unknown
	// object. Late followers get the Create first and then the Update: the
	// Create ID is fixed, so on a later edit their server already has the
	// post, ignores the repeated Create and applies the Update. Both carry
	// the current content, so the processing order doesn't matter.
	known, late, err := splitFollowersByFirstDelivery(db, actor.OrgID, eventID)
	if err != nil {
		logging.Errorf("deliver update event %d: %v", eventID, err)
		return
	}
	if len(late) > 0 {
		if err := deliverPair(cfg, db, actor, buildCreateActivity(cfg, actor.OrgSlug, event), buildCreateEventActivity(cfg, actor.OrgSlug, event), late); err != nil {
			logging.Errorf("deliver create to late followers, event %d: %v", eventID, err)
		}
	}
	if err := deliverPair(cfg, db, actor, buildUpdateActivity(cfg, actor.OrgSlug, event), buildUpdateEventActivity(cfg, actor.OrgSlug, event), append(known, late...)); err != nil {
		logging.Errorf("deliver update event %d: %v", eventID, err)
	}
}

// deliverBoardOpenNote sends a single Note to the org's followers when the first
// contact board post for an event goes live. Called in a goroutine.
func deliverBoardOpenNote(cfg *Config, db *sql.DB, i18n *I18n, orgID, eventID int, eventTitle string) {
	actor, err := getActorByOrgID(db, orgID)
	if err != nil {
		return // org has no AP actor — nothing to do
	}
	activity := buildBoardOpenActivity(cfg, i18n.Strings(i18n.InstanceLang()), actor.OrgSlug, eventID, eventTitle)
	if err := deliverActivityToFollowers(cfg, db, actor, activity); err != nil {
		logging.Errorf("board open note delivery event %d org %d: %v", eventID, orgID, err)
	}
}

// buildBoardOpenActivity builds the board-open Note in the given language;
// the title is escaped and the event URL linked, like buildNoteContent (#1948).
func buildBoardOpenActivity(cfg *Config, str I18nStrings, slug string, eventID int, eventTitle string) Activity {
	base := actorURL(cfg, slug)
	eventURL := fmt.Sprintf("https://%s/events/%d", cfg.Domain, eventID)
	noteID := fmt.Sprintf("%s/activities/board-open-%d", eventURL, time.Now().UnixNano())
	note := APNote{
		Type:         "Note",
		ID:           noteID,
		AttributedTo: base,
		Content: "<p>" + str.TF("ap_board_open_note",
			"<strong>"+html.EscapeString(eventTitle)+"</strong>",
			fmt.Sprintf(`<a href="%[1]s">%[1]s</a>`, html.EscapeString(eventURL))) + "</p>",
		Published: time.Now().UTC().Format(time.RFC3339),
		To:        []string{"https://www.w3.org/ns/activitystreams#Public"},
		CC:        []string{base + "/followers"},
		URL:       eventURL,
	}
	return Activity{
		Type:   "Create",
		ID:     noteID + "/activity",
		Actor:  base,
		Object: note,
		To:     []string{"https://www.w3.org/ns/activitystreams#Public"},
		CC:     []string{base + "/followers"},
	}
}

// deliverDeleteToFollowers sends a Delete for the event to the org's
// followers and stops reconciling the org's row (#2032); the relay and tag
// rows are left to the reconciliation, which sends their Delete.
func deliverDeleteToFollowers(cfg *Config, db *sql.DB, eventID, orgID int) {
	closeDelivered(db, eventID, orgID)
	actor, err := getActorByOrgID(db, orgID)
	if err != nil {
		return
	}
	if err := deliverPairToFollowers(cfg, db, actor, buildDeleteActivity(cfg, actor.OrgSlug, eventID), buildDeleteEventActivity(cfg, actor.OrgSlug, eventID)); err != nil {
		logging.Errorf("deliver delete event %d: %v", eventID, err)
	}
}

func postToInbox(ctx context.Context, inboxURL, keyID, privateKeyPEM string, body []byte) error {
	if isURLBlocked(inboxURL) { // #2031
		return errHostBlocked
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, inboxURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/activity+json")
	if err := SignRequest(req, keyID, privateKeyPEM, body); err != nil {
		return fmt.Errorf("sign: %w", err)
	}
	resp, err := fedHTTPClient.Do(req)
	if err != nil {
		deliveryStats.add(inboxURL, activityTypeOf(body), classifyDeliveryOutcome(0, err))
		noteDelivery(inboxURL, err)
		return err
	}
	resp.Body.Close()
	deliveryStats.add(inboxURL, activityTypeOf(body), classifyDeliveryOutcome(resp.StatusCode, nil))
	if resp.StatusCode >= 300 {
		err := fmt.Errorf("remote returned %d", resp.StatusCode)
		noteDelivery(inboxURL, err)
		return err
	}
	noteDelivery(inboxURL, nil)
	return nil
}

// handleEventTransfer manages the complete process of transferring an event between organizations
func handleEventTransfer(cfg *Config, db *sql.DB, client *DansalClient, eventID, oldOrgID, newOrgID int) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// Get current event data
	event, err := client.GetEvent(ctx, eventID)
	if err != nil {
		logging.Errorf("event transfer: failed to get event %d: %v", eventID, err)
		return
	}

	logging.Infof("transferring event %d from org %d to org %d", eventID, oldOrgID, newOrgID)

	// 1. Notify old organization's followers about the transfer
	deliverTransferNotification(cfg, db, event, oldOrgID, newOrgID)

	// 2. Deliver to new organization's followers
	deliverToNewOrganization(cfg, db, event, newOrgID)

	// 3. Update delivery tracking
	markEventTransferred(db, eventID, oldOrgID, newOrgID)
	markDelivered(db, eventID, newOrgID, false) // Mark as delivered to new org
	setDeliveredHash(db, eventID, newOrgID, apContentHash(cfg, event))
}

// deliverTransferNotification sends Move activities to old organization's followers
func deliverTransferNotification(cfg *Config, db *sql.DB, event Event, oldOrgID, newOrgID int) {
	oldActor, err := getActorByOrgID(db, oldOrgID)
	if err != nil {
		logging.Errorf("transfer notification: failed to get old actor for org %d: %v", oldOrgID, err)
		return
	}

	newActor, err := getActorByOrgID(db, newOrgID)
	if err != nil {
		logging.Errorf("transfer notification: failed to get new actor for org %d: %v", newOrgID, err)
		return
	}

	oldEventURL := fmt.Sprintf("https://%s/events/%d", cfg.Domain, event.ID)
	newEventURL := actorURL(cfg, newActor.OrgSlug) // Use new actor's URL

	// Create Move activity
	moveActivity := Activity{
		Context: APContext,
		Type:    "Move",
		ID:      oldEventURL + "/activities/move-" + strconv.FormatInt(time.Now().UnixNano(), 36),
		Actor:   actorURL(cfg, oldActor.OrgSlug),
		Object:  oldEventURL,
		Target:  newEventURL,
		To:      []string{"https://www.w3.org/ns/activitystreams#Public"},
		CC:      []string{actorURL(cfg, oldActor.OrgSlug) + "/followers"},
	}

	// deliverActivityToFollowers records per-follower failures in
	// delivery_failures so Move posts that fail get retried like any other.
	if err := deliverActivityToFollowers(cfg, db, oldActor, moveActivity); err != nil {
		logging.Errorf("transfer notification: %v", err)
	}
}

// deliverToNewOrganization delivers Create activity to new organization's followers
func deliverToNewOrganization(cfg *Config, db *sql.DB, event Event, newOrgID int) {
	actor, err := getActorByOrgID(db, newOrgID)
	if err != nil {
		logging.Errorf("deliver to new org: failed to get actor for org %d: %v", newOrgID, err)
		return
	}

	// Create from the new organization to its followers, Note or Event
	// per recipient (#2022).
	if err := deliverPairToFollowers(cfg, db, actor, buildCreateActivity(cfg, actor.OrgSlug, event), buildCreateEventActivity(cfg, actor.OrgSlug, event)); err != nil {
		logging.Errorf("deliver transferred event to new org %d: %v", newOrgID, err)
	}
}

// deliverActorMove sends ActivityPub Move activities to inform followers about actor renaming
func deliverActorMove(cfg *Config, db *sql.DB, oldSlug, newSlug string, orgID int) error {
	actor, err := getActorByOrgID(db, orgID)
	if err != nil {
		return err
	}

	oldActorURL := "https://" + cfg.Domain + "/org/" + oldSlug
	newActorURL := "https://" + cfg.Domain + "/org/" + newSlug

	moveActivity := Activity{
		Context: APContext,
		Type:    "Move",
		ID:      newActorURL + "/activities/move-" + strconv.FormatInt(time.Now().UnixNano(), 36),
		Actor:   newActorURL,
		Object:  oldActorURL,
		Target:  newActorURL,
		To:      []string{"https://www.w3.org/ns/activitystreams#Public"},
		CC:      []string{newActorURL + "/followers"},
	}

	// deliverActivityToFollowers records per-follower failures in
	// delivery_failures so Move posts that fail get retried like any other.
	return deliverActivityToFollowers(cfg, db, actor, moveActivity)
}
