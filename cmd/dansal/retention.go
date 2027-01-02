package main

import (
	"context"
	"time"

	"github.com/ademant/dansal/internal/bg"
	"github.com/ademant/dansal/internal/logging"
)

// sweepRetentionData deletes rows past their data_retention_days horizon
// from stores the hourly sweep never touched before (#1440, compliance gap
// G3): confirmed/approved/checked_in/cancelled bookings, pending_fetch_suggestions,
// expired-unclaimed contact_requests, and timetable_history. Factored out of
// startTokenCleanup's ticker loop so it's directly callable from tests.
func sweepRetentionData(now int64) {
	// #1440 (G3): confirmed/approved/checked_in/cancelled bookings keep
	// name/email/message until bookingLongExpiry's horizon (event end +
	// data_retention_days, set once at verify time) — unlike the pending
	// row swept above, nothing ever deleted these once that passed.
	db.Exec("DELETE FROM bookings WHERE status != 'pending' AND expires_at < ?", now)

	retentionDays := 90
	if conf() != nil && conf().Server.DataRetentionDays > 0 {
		retentionDays = conf().Server.DataRetentionDays
	}
	if conf() != nil && conf().Server.IcalMaxOccurrences > 0 {
		icalMaxOccurrences = conf().Server.IcalMaxOccurrences
	}
	retentionCutoff := now - int64(retentionDays)*24*60*60
	// #1440 (G3): a pending_fetch_suggestion (email) never expired at all
	// before — approve/reject only flip status, the row and its email live
	// on regardless of outcome.
	db.Exec("DELETE FROM pending_fetch_suggestions WHERE created_at < datetime(?, 'unixepoch')", retentionCutoff)
	// #1440 (G3): an unclaimed contact_requests reply (sender_email,
	// sender_telegram) whose verify link expired was never swept — only a
	// *verified* one is deleted, by the verify handler itself once it's
	// forwarded (contact_posts.go).
	db.Exec("DELETE FROM contact_requests WHERE verify_token IS NOT NULL AND expires_at < ?", now)
	// #1440 (G3): timetable_history (changed_by + full snapshot) was only
	// ever cleared via events' ON DELETE CASCADE — a long-lived recurring
	// event's history grew unbounded.
	db.Exec("DELETE FROM timetable_history WHERE changed_at < ?", retentionCutoff)
	// #2438: venue/musician change log (editor names).
	// #2439: not while a report on the change is open; closed reports go
	// after the same horizon.
	db.Exec("DELETE FROM change_disputes WHERE closed_at < ?", retentionCutoff)
	db.Exec(`DELETE FROM entity_changes WHERE changed_at < ?
		AND id NOT IN (SELECT change_id FROM change_disputes WHERE closed_at IS NULL)`, retentionCutoff)
}

func startTokenCleanup() {
	bg.Loop("token cleanup", time.Hour, false, func(context.Context) {
		now := time.Now().UTC().Unix()
		res, err := db.Exec("DELETE FROM tokens WHERE expires_at < ?", now)
		if err != nil {
			logging.Errorf("token cleanup: %v", err)
		} else if n, _ := res.RowsAffected(); n > 0 {
			logging.Debugf("token cleanup: removed %d expired token(s)", n)
		}
		db.Exec("DELETE FROM verification_tokens WHERE expires_at < ?", now)
		db.Exec("DELETE FROM magic_login_tokens WHERE expires_at < ?", now)
		db.Exec("DELETE FROM contact_posts WHERE expires_at < ?", now)
		cleanExpiredBoardSessions(now)
		if conf() != nil && conf().Server.SessionIdleTimeoutMins > 0 {
			idleCutoff := now - int64(conf().Server.SessionIdleTimeoutMins*60)
			db.Exec("DELETE FROM tokens WHERE last_seen_at IS NOT NULL AND last_seen_at < ?", idleCutoff)
		}
		db.Exec("DELETE FROM bookings WHERE status='pending' AND expires_at < ?", now)
		sweepRetentionData(now)
		// Clean up users pre-created by webauthnInviteBegin that were never
		// completed: their invite session expired, they have no credentials,
		// and they have no org membership.
		db.Exec(`DELETE FROM users WHERE id IN (
			SELECT CAST(json_extract(data,'$.user_id') AS INTEGER)
			FROM webauthn_sessions
			WHERE json_extract(data,'$.invite_id') IS NOT NULL
			  AND expires_at < ?
		) AND id NOT IN (SELECT user_id FROM webauthn_credentials)
		  AND id NOT IN (SELECT user_id FROM organization_members)`, now)
		db.Exec("DELETE FROM webauthn_sessions WHERE expires_at < ?", now)
		db.Exec("DELETE FROM oidc_flows WHERE expires_at < ?", now)
		// Sweep lastSeenCache: remove entries older than the maximum token lifetime.
		expirationHours := 24
		if conf() != nil && conf().Server.TokenExpirationHours > 0 {
			expirationHours = conf().Server.TokenExpirationHours
		}
		cutoff := time.Now().Add(-time.Duration(expirationHours+1) * time.Hour)
		lastSeenMu.Lock()
		for k, t := range lastSeenCache {
			if t.Before(cutoff) {
				delete(lastSeenCache, k)
			}
		}
		lastSeenMu.Unlock()

		// #1316: SQLite's query planner relies on ANALYZE-collected
		// statistics (sqlite_stat1) to pick good plans for anything
		// beyond a simple indexed lookup; this was never run at all
		// before. PRAGMA optimize is the lightweight, self-tuning
		// alternative SQLite's own docs recommend calling periodically
		// for a long-running application like this one — piggybacking
		// on this existing hourly ticker rather than adding a second
		// one, and running after the DELETEs above so it sees the
		// table shapes those just changed.
		if _, err := db.Exec("PRAGMA optimize"); err != nil {
			logging.Errorf("PRAGMA optimize: %v", err)
		}
	})
}
