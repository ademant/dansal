package main

import (
	"database/sql"
	"errors"
	"time"
)

// DuplicateTier identifies which tier of the dedup hierarchy matched an
// existing event (or that none did). See findExistingEvent.
type DuplicateTier int

const (
	TierNone DuplicateTier = iota
	TierUID
	TierURL
	TierLocation
	TierTitle
	// TierFuzzyReview is not an auto-merge match — it flags a low-confidence
	// candidate for admin review. ExistingEvent.ID/Title are the *candidate*
	// row in this case, not a confirmed duplicate.
	TierFuzzyReview
	// TierLocationReview (#1424) is a tier-3 hit (same venue, ±3h) that is not
	// clearly the same event — a manual creation, or another feed with an
	// unrelated title. Like TierFuzzyReview it is a review hint, not a match:
	// the caller inserts the new event and flags both for the admin
	// (comparison page, #1427), since venues with several rooms/halls can
	// legitimately host different events at the same time.
	TierLocationReview
)

// IsReview reports whether t is a review hint (flag both rows) rather than a
// match (merge into the existing row).
func (t DuplicateTier) IsReview() bool { return t == TierFuzzyReview || t == TierLocationReview }

// ExistingEvent holds the event columns needed by both insertEvent (to
// decide update-vs-insert and which fields to preserve) and
// previewDuplicateStatus (to decide the UI's new/exists/updated label).
type ExistingEvent struct {
	ID                 int
	ShortCode          string
	Title              string
	StartTime          int64
	IsPublished        bool
	IsCancelled        bool
	SourceLastModified int64
	ChangedAt          int64
	EndTime            int64
	// PersonEdited (#2394): the last change was made by a person, not by
	// the import or another automatic writer (personEditedSQL).
	PersonEdited bool
	// SourceHash (#2394): what the feed delivered last time (sourceHash).
	SourceHash string
	// ReusedUIDOf (#2389): a past event that holds this feed UID, which
	// the feed now uses for a new date. Set on any result, TierNone
	// included; the inserting caller releases the UID from that row.
	ReusedUIDOf int
}

// personEditedSQL is 1 when an event's last change was made by a person
// (#2394). The import stamps "fetch", automatic writers "system" ("0" on
// rows from before #2394); a person's edit carries their name, "admin",
// "anonymous" (the suggester), "series-token", and usually changed_by_id.
const personEditedSQL = `(CASE WHEN changed_by_id IS NULL AND COALESCE(changed_by,'') IN ('', 'fetch', 'system', '0') THEN 0 ELSE 1 END)`

const existingEventCols = "id, COALESCE(short_code,''), title, start_time, is_published, is_cancelled, COALESCE(source_last_modified,0), COALESCE(changed_at,0), COALESCE(end_time,0), " + personEditedSQL + ", COALESCE(source_hash,'')"

// existingEventDest lists the scan targets of existingEventCols.
func existingEventDest(e *ExistingEvent) []any {
	return []any{&e.ID, &e.ShortCode, &e.Title, &e.StartTime, &e.IsPublished, &e.IsCancelled, &e.SourceLastModified, &e.ChangedAt, &e.EndTime, &e.PersonEdited, &e.SourceHash}
}

func scanExistingEvent(row *sql.Row) (ExistingEvent, error) {
	var e ExistingEvent
	err := row.Scan(existingEventDest(&e)...)
	return e, err
}

// reusedUID reports whether a UID match is a feed re-using the ID of a past
// event for a new date (#2389): the stored event is over, the new start is
// in the future and more than 3 h from the stored one. An upcoming event
// that moves stays a reschedule.
func reusedUID(stored ExistingEvent, newStart int64, fetchSourceID int, now int64) bool {
	const threeHours = int64(3 * 60 * 60)
	end := stored.EndTime
	if end < stored.StartTime {
		end = stored.StartTime
	}
	gap := newStart - stored.StartTime
	if gap < 0 {
		gap = -gap
	}
	return fetchSourceID > 0 && end < now && newStart > now && gap > threeHours
}

// findExistingEvent runs the 5-tier dedup hierarchy (documented in
// AGENTS.md/CLAUDE.md) that both insertEvent and previewDuplicateStatus must
// agree on — previously each ran its own hand-copied version of tiers 1-4
// and only insertEvent implemented tier 5, so the two paths had already
// drifted (#1005). Do not change the tier semantics here without updating
// both callers' expectations.
//
//  1. UID exact match
//  2. URL exact match, ±3h window around startTime
//  3. locationID + time, ±3h (no title check — titles get rewritten over an
//     event's lifetime). Auto-merges only when it is clearly the same event:
//     the same feed source re-sending it, or another feed with an identical /
//     fuzzy-overlapping title. Otherwise — and always for a manual creation
//     (fetchSourceID == 0) — TierLocationReview: insert + flag (#1424).
//  4. title + time, ±3h (used when locationID is unknown or tier 3 missed)
//  5. fuzzy review candidate: same fetchSourceID + time window + fuzzy title
//     overlap — too low-confidence to auto-merge, so this is a hint for the
//     caller to flag for admin review, not a real match (TierFuzzyReview).
//
// startTime is a pointer because previewDuplicateStatus may be asked to
// preview a request whose date string failed to parse; when nil, only the
// UID tier (which needs no time comparison) is attempted. insertEvent always
// has an already-parsed startTime and passes a non-nil pointer.
func findExistingEvent(q querier, title, url string, startTime *int64, locationID int64, uid string, fetchSourceID int) (ExistingEvent, DuplicateTier, error) {
	e, tier, reused, err := findExistingEventTiers(q, title, url, startTime, locationID, uid, fetchSourceID)
	e.ReusedUIDOf = reused
	return e, tier, err
}

func findExistingEventTiers(q querier, title, url string, startTime *int64, locationID int64, uid string, fetchSourceID int) (ExistingEvent, DuplicateTier, int, error) {
	const threeHours = int64(3 * 60 * 60)

	// #2389: a feed that re-dates an old post keeps its ID. A UID match on
	// a past event for a future date is not that event: the time-bound
	// tiers below decide, and the caller releases the UID.
	reused := 0
	if uid != "" {
		e, err := scanExistingEvent(q.QueryRow(
			"SELECT "+existingEventCols+" FROM events WHERE uid = ?", uid,
		))
		if err == nil {
			if startTime == nil || !reusedUID(e, *startTime, fetchSourceID, time.Now().Unix()) {
				return e, TierUID, 0, nil
			}
			reused = e.ID
		} else if !errors.Is(err, sql.ErrNoRows) {
			return ExistingEvent{}, TierNone, 0, err
		}
	}

	if startTime == nil {
		return ExistingEvent{}, TierNone, reused, nil
	}
	st := *startTime

	// Tier 2: URL, ±3h window — otherwise a feed that reuses one generic URL
	// (e.g. its homepage) for every event permanently locks this tier onto
	// the first event ever imported with that URL, silently absorbing every
	// later, unrelated event sharing the same URL (#702).
	if url != "" {
		e, err := scanExistingEvent(q.QueryRow(
			"SELECT "+existingEventCols+" FROM events WHERE url = ? AND ABS(start_time - ?) < ?", url, st, threeHours,
		))
		if err == nil {
			return e, TierURL, reused, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return ExistingEvent{}, TierNone, reused, err
		}
	}

	// Tier 3: known location + time, no title check. Prefer a candidate from
	// the same feed (and then the closest start) so a feed's own re-sent
	// event is found even when another event shares the slot.
	if locationID > 0 {
		var e ExistingEvent
		var candSource int
		err := q.QueryRow(
			"SELECT "+existingEventCols+", COALESCE(fetch_source_id,0) FROM events WHERE location_id = ? AND ABS(start_time - ?) < ?"+
				" ORDER BY (COALESCE(fetch_source_id,0) = ?) DESC, ABS(start_time - ?) LIMIT 1",
			locationID, st, threeHours, fetchSourceID, st,
		).Scan(append(existingEventDest(&e), &candSource)...)
		if err == nil {
			sameSource := fetchSourceID > 0 && candSource == fetchSourceID
			otherFeedSameEvent := fetchSourceID > 0 && candSource != fetchSourceID &&
				(title == e.Title || titlesFuzzyOverlap(title, e.Title))
			if sameSource || otherFeedSameEvent {
				return e, TierLocation, reused, nil
			}
			return e, TierLocationReview, reused, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return ExistingEvent{}, TierNone, reused, err
		}
	}

	// Tier 4: title + time only. Fires when locationID is unknown (feed gave
	// no resolvable location name) or tier 3 missed (location name mismatch
	// between feed and stored event, e.g. after entity-decoding or rename).
	{
		e, err := scanExistingEvent(q.QueryRow(
			"SELECT "+existingEventCols+" FROM events WHERE title = ? AND ABS(start_time - ?) < ?", title, st, threeHours,
		))
		if err == nil {
			return e, TierTitle, reused, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return ExistingEvent{}, TierNone, reused, err
		}
	}

	// Tier 5: low-confidence review candidate. Same originating feed + same
	// time window + fuzzy title overlap is too weak a signal to auto-merge
	// on, so the caller inserts as new and flags both rows for an admin to
	// resolve via the existing merge UI.
	if fetchSourceID > 0 && title != "" {
		rows, err := q.Query(
			"SELECT id, title FROM events WHERE fetch_source_id = ? AND ABS(start_time - ?) < ?", fetchSourceID, st, threeHours,
		)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var candID int
				var candTitle string
				if rows.Scan(&candID, &candTitle) == nil && titlesFuzzyOverlap(title, candTitle) {
					return ExistingEvent{ID: candID, Title: candTitle}, TierFuzzyReview, reused, nil
				}
			}
		}
	}

	return ExistingEvent{}, TierNone, reused, nil
}
