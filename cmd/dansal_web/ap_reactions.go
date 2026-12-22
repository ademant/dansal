package main

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

// Fediverse boosts and favourites of our events (#2041). A Like or Announce
// whose object is one of our event objects (the Note /events/{id} or the
// Event /events/{id}/ap-event) is stored per actor and kind; Undo removes
// it. Only counts are ever shown — no list of who reacted — and nothing is
// federated back. Signature, key binding and host blocks are enforced by
// readInboxActivity before this runs.

const (
	reactionLike  = "like"
	reactionBoost = "boost"
)

// reactionEventID returns the event id of one of our event object ids, 0
// for anything else.
func reactionEventID(cfg *Config, objectID string) int {
	rest, ok := strings.CutPrefix(objectID, "https://"+cfg.Domain+"/events/")
	if !ok {
		return 0
	}
	rest = strings.TrimSuffix(rest, "/ap-event")
	id, err := strconv.Atoi(rest)
	if err != nil || id <= 0 {
		return 0
	}
	return id
}

// reactionEventExists is a var so tests needn't run the API: only
// published, existing events collect reactions.
var reactionEventExists = func(ctx context.Context, client *DansalClient, id int) bool {
	if client == nil {
		return false
	}
	_, err := client.GetEvent(ctx, id)
	return err == nil
}

// handleReactionActivity handles Like, Announce and their Undo when they
// concern one of our events; false lets the inbox go on as before.
func handleReactionActivity(ctx context.Context, cfg *Config, db *sql.DB, client *DansalClient, actor string, raw map[string]any) bool {
	activityType, _ := raw["type"].(string)
	activityID, _ := raw["id"].(string)
	switch activityType {
	case "Like", "Announce":
		kind := reactionLike
		if activityType == "Announce" {
			kind = reactionBoost
		}
		if hostOf(actor) == strings.ToLower(cfg.Domain) {
			return false // our own relay's boosts
		}
		eventID := reactionEventID(cfg, apObjectID(raw["object"]))
		if eventID == 0 {
			return false
		}
		if !reactionEventExists(ctx, client, eventID) {
			return true // ours, but unknown or unpublished: acknowledged, not stored
		}
		if _, err := db.Exec(`INSERT INTO event_reactions (event_id, actor, kind, activity_id, created_at) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(event_id, actor, kind) DO UPDATE SET activity_id = excluded.activity_id`,
			eventID, actor, kind, activityID, time.Now().Unix()); err != nil {
			logging.Errorf("reactions: store %s of event %d: %v", kind, eventID, err)
		} else {
			noteActorKnown(actor) // #2296
		}
		return true

	case "Undo":
		inner := raw["object"]
		innerType := ""
		if m, ok := inner.(map[string]any); ok {
			innerType, _ = m["type"].(string)
			if innerType != "Like" && innerType != "Announce" {
				return false
			}
		}
		innerID := apObjectID(inner)
		// By the reaction's own id first; an Undo with the embedded object
		// but without its id falls back to event + kind.
		var n int64
		if innerID != "" {
			res, err := db.Exec("DELETE FROM event_reactions WHERE activity_id = ? AND actor = ?", innerID, actor)
			if err == nil {
				n, _ = res.RowsAffected()
			}
		}
		if n == 0 && innerType != "" {
			m := inner.(map[string]any)
			if eventID := reactionEventID(cfg, apObjectID(m["object"])); eventID > 0 {
				kind := reactionLike
				if innerType == "Announce" {
					kind = reactionBoost
				}
				res, err := db.Exec("DELETE FROM event_reactions WHERE event_id = ? AND actor = ? AND kind = ?", eventID, actor, kind)
				if err == nil {
					n, _ = res.RowsAffected()
				}
			}
		}
		// An Undo{Like/Announce} of something else is ours to ignore too.
		return n > 0 || innerType != ""
	}
	return false
}

// eventReactionCounts returns the boosts and favourites of an event.
func eventReactionCounts(db *sql.DB, eventID int) (boosts, likes int) {
	if db == nil {
		return 0, 0
	}
	rows, err := db.Query("SELECT kind, COUNT(*) FROM event_reactions WHERE event_id = ? GROUP BY kind", eventID)
	if err != nil {
		return 0, 0
	}
	defer rows.Close()
	for rows.Next() {
		var kind string
		var n int
		if rows.Scan(&kind, &n) == nil {
			switch kind {
			case reactionBoost:
				boosts = n
			case reactionLike:
				likes = n
			}
		}
	}
	return boosts, likes
}
