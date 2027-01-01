package main

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

// Upcoming events that vanished from their source (#2028).
//
// After a successful fetch run, the source's upcoming published events are
// compared with the events the run delivered (every event the import
// matched, whatever dedup tier matched it, unchanged ones included). An
// event missing once is marked (source_missing_since); missing on the next
// successful run too, the source's missing_action applies: "flag" notifies
// admins and shows a badge, "cancel" cancels it the normal way. Never
// deleted. Absence caused by the run's own limits doesn't count.

const (
	missingActionFlag   = "flag"
	missingActionCancel = "cancel"
)

const errMissingAction = "missing_action must be 'flag' or 'cancel'"

func validMissingAction(s string) bool {
	return s == missingActionFlag || s == missingActionCancel
}

// missingDropRatio: a run delivering less than this share of the previous
// run's events is treated as a broken feed, not mass deletion.
const missingDropRatio = 0.5

// missingCandidate is one upcoming event of the source.
type missingCandidate struct {
	ID           int
	UID          string
	Title        string
	StartTime    int64
	MissingSince int64 // 0 = not marked
	Handled      bool  // second miss already acted on
	ManualEdit   bool  // edited by a person after import: never cancelled
}

type missingStepKind int

const (
	missingClear  missingStepKind = iota // delivered again, or out of the run's reach
	missingMark                          // first miss
	missingFlag                          // second miss, flag
	missingCancel                        // second miss, cancel
)

type missingStep struct {
	ID   int
	Kind missingStepKind
}

// missingRun is what one successful run covered.
type missingRun struct {
	Delivered map[int]bool
	MaxStart  int64    // latest start the run delivered; later events are out of reach
	Filtered  []string // UIDs the category filter dropped this run
	Now       int64
	Action    string
}

// planMissing decides, per candidate, what the run means for it. Pure.
func planMissing(cands []missingCandidate, run missingRun) []missingStep {
	var steps []missingStep
	for _, c := range cands {
		absenceCounts := !run.Delivered[c.ID] && c.StartTime > run.Now && c.StartTime <= run.MaxStart && !uidFiltered(c.UID, run.Filtered)
		switch {
		case !absenceCounts:
			if c.MissingSince > 0 || c.Handled {
				steps = append(steps, missingStep{c.ID, missingClear})
			}
		case c.MissingSince == 0:
			steps = append(steps, missingStep{c.ID, missingMark})
		case c.Handled:
			// already acted on
		case run.Action == missingActionCancel && !c.ManualEdit:
			steps = append(steps, missingStep{c.ID, missingCancel})
		default:
			steps = append(steps, missingStep{c.ID, missingFlag})
		}
	}
	return steps
}

// uidFiltered: uid is one the category filter dropped (an RRULE occurrence's
// UID starts with its series UID).
func uidFiltered(uid string, filtered []string) bool {
	if uid == "" {
		return false
	}
	for _, f := range filtered {
		if f != "" && strings.HasPrefix(uid, f) {
			return true
		}
	}
	return false
}

// missingGuard returns why this run must not be reconciled ("" = go ahead).
func missingGuard(src FetchSource, delivered int, counts ImportCounts, prevCount int) string {
	switch {
	case skipScheduledFetch(src):
		return "activitypub"
	case counts.Incomplete != "":
		return "incomplete run: " + counts.Incomplete
	case delivered == 0:
		return "the run delivered no events"
	case counts.Failed > 0:
		return fmt.Sprintf("%d events failed to import", counts.Failed)
	case prevCount > 0 && float64(delivered) < float64(prevCount)*missingDropRatio:
		return fmt.Sprintf("sharp drop (%d events, previous run %d)", delivered, prevCount)
	}
	return ""
}

// missingNotes carries a skipped reconciliation's reason, and other notes
// of a run (#2391), to recordFetchResult, which appends them to last_result.
var missingNotes sync.Map // source id → string

// addRunNote adds a note for the source's last_result (one run per source
// at a time, so Load+Store doesn't race in practice).
func addRunNote(srcID int, note string) {
	if v, ok := missingNotes.Load(srcID); ok {
		note = v.(string) + "; " + note
	}
	missingNotes.Store(srcID, note)
}

// notifyMissingEvents is a var so tests can stub it.
var notifyMissingEvents = func(src FetchSource, cancelled bool, events []missingCandidate) {
	what := "no longer in"
	if cancelled {
		what = "cancelled: no longer in"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d upcoming events are %s fetch source #%d (%s):", len(events), what, src.ID, src.URL)
	for _, e := range events {
		fmt.Fprintf(&b, "\n- %s (%s): %s/admin/events/%d/edit", e.Title, time.Unix(e.StartTime, 0).UTC().Format("2006-01-02"), publicBaseURL(), e.ID)
	}
	msg := b.String()
	forEachAdmin(func(id int, email, chatID, matrixID string, matrixVerified bool) {
		notifyUser(chatID, matrixID, matrixVerified, email, "Events no longer in their source",
			msg+"\n\nAll of them: "+adminReviewLink(id, "/admin/events?source_missing=1"))
	})
}

// reconcileMissing runs after a successful fetch of src.
func reconcileMissing(src FetchSource, events []Event, counts ImportCounts) {
	now := time.Now().Unix()
	var prev int
	db.QueryRow("SELECT COALESCE(last_event_count,0) FROM fetch_sources WHERE id = ?", src.ID).Scan(&prev)
	if reason := missingGuard(src, len(events), counts, prev); reason != "" {
		if reason != "activitypub" {
			addRunNote(src.ID, "missing check skipped: "+reason)
			logging.Infof("missing-check: source_id=%d skipped: %s", src.ID, reason)
		}
		// After a drop the new level is accepted for the next run, so a
		// real mass deletion still takes effect, two runs later.
		if len(events) > 0 {
			db.Exec("UPDATE fetch_sources SET last_event_count = ? WHERE id = ?", len(events), src.ID)
		}
		return
	}
	run := missingRun{Delivered: map[int]bool{}, Filtered: counts.Filtered, Now: now, Action: src.MissingAction}
	for _, e := range events {
		run.Delivered[e.ID] = true
		if t, err := time.Parse(time.RFC3339, e.StartTime); err == nil && t.Unix() > run.MaxStart {
			run.MaxStart = t.Unix()
		}
	}

	importWriteMu.Lock()
	defer importWriteMu.Unlock()
	db.Exec("UPDATE fetch_sources SET last_event_count = ? WHERE id = ?", len(events), src.ID)
	// Past events drop out silently.
	db.Exec("UPDATE events SET source_missing_since = NULL, source_missing_handled = 0 WHERE fetch_source_id = ? AND start_time <= ? AND (source_missing_since IS NOT NULL OR source_missing_handled = 1)", src.ID, now)

	rows, err := db.Query(`SELECT id, COALESCE(uid,''), title, start_time, COALESCE(source_missing_since,0), source_missing_handled, changed_by_id IS NOT NULL
		FROM events WHERE fetch_source_id = ? AND is_published = 1 AND is_cancelled = 0 AND start_time > ?
		AND (COALESCE(uid,'') != '' OR COALESCE(url,'') != '')`, src.ID, now)
	if err != nil {
		logging.Errorf("missing-check: source_id=%d: %v", src.ID, err)
		return
	}
	byID := map[int]missingCandidate{}
	var cands []missingCandidate
	for rows.Next() {
		var c missingCandidate
		if rows.Scan(&c.ID, &c.UID, &c.Title, &c.StartTime, &c.MissingSince, &c.Handled, &c.ManualEdit) == nil {
			cands = append(cands, c)
			byID[c.ID] = c
		}
	}
	rows.Close()

	var flagged, cancelled []missingCandidate
	var marked int
	for _, s := range planMissing(cands, run) {
		switch s.Kind {
		case missingClear:
			db.Exec("UPDATE events SET source_missing_since = NULL, source_missing_handled = 0 WHERE id = ?", s.ID)
		case missingMark:
			db.Exec("UPDATE events SET source_missing_since = ? WHERE id = ?", now, s.ID)
			marked++
		case missingFlag:
			db.Exec("UPDATE events SET source_missing_handled = 1 WHERE id = ?", s.ID)
			flagged = append(flagged, byID[s.ID])
		case missingCancel:
			// The normal cancellation: Telegram, the fediverse and the feeds
			// pick it up from is_cancelled; webhooks get "cancel".
			db.Exec("UPDATE events SET is_cancelled = 1, source_missing_handled = 1, changed_at = ?, changed_by = 'fetch' WHERE id = ?", now, s.ID)
			cancelled = append(cancelled, byID[s.ID])
			go emitEventWebhook(s.ID, "cancel", 0)
		}
	}
	if marked+len(flagged)+len(cancelled) > 0 {
		logging.Infof("missing-check: source_id=%d marked=%d flagged=%d cancelled=%d", src.ID, marked, len(flagged), len(cancelled))
	}
	if len(flagged) > 0 {
		go notifyMissingEvents(src, false, flagged)
	}
	if len(cancelled) > 0 {
		go notifyMissingEvents(src, true, cancelled)
	}
}

// sourceMissingFilter is the admin list filter: events flagged as gone from
// their source.
func sourceMissingFilter(v string) string {
	if v == "1" {
		return " AND COALESCE(e.source_missing_handled,0) = 1"
	}
	return ""
}
