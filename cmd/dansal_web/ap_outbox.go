package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

// Outbox backfill and catch-up for activitypub sources (#2025).
//
// A Follow only brings what the account publishes afterwards, and a long
// inbox outage loses activities. So the account's outbox is read once when
// the source is created or its follow is accepted, and again every
// ap_outbox_catchup_hours. Every item takes the inbox path's mapping and
// ingest (UID dedup makes repeated reads idempotent). Events missing from
// the outbox are left alone: it is paged and capped, so absence proves
// nothing; only a Delete removes.

const (
	apOutboxMaxPages = 5
	apOutboxMaxItems = 200
)

// apOutboxRunning keeps one read per source at a time.
var apOutboxRunning sync.Map // source id → struct{}

// readAPOutbox reads src's outbox and ingests its upcoming events. It
// returns the number of items handed to the API.
func readAPOutbox(ctx context.Context, cfg *Config, db *sql.DB, httpClient *http.Client, src apSource) (int, error) {
	actorDoc, err := apDeref(ctx, httpClient, src.URL)
	if err != nil {
		return 0, fmt.Errorf("actor: %w", err)
	}
	outboxURL := apLinkHref(actorDoc["outbox"])
	if outboxURL == "" {
		return 0, errors.New("actor has no outbox")
	}
	col, err := apDeref(ctx, httpClient, outboxURL)
	if err != nil {
		return 0, err
	}
	// The items are either on the collection itself or on its pages.
	page := col
	if _, inline := col["orderedItems"]; !inline {
		if _, inline = col["items"]; !inline {
			page, err = apOutboxPage(ctx, httpClient, col["first"])
			if err != nil {
				return 0, err
			}
		}
	}
	now := time.Now()
	sent, seen := 0, 0
	for pages := 0; page != nil && pages < apOutboxMaxPages && seen < apOutboxMaxItems; pages++ {
		items := apList(page["orderedItems"])
		if items == nil {
			items = apList(page["items"])
		}
		for _, it := range items {
			if seen >= apOutboxMaxItems {
				break
			}
			seen++
			if apOutboxItem(ctx, cfg, db, httpClient, src, it, now) {
				sent++
			}
		}
		if seen >= apOutboxMaxItems || page["next"] == nil {
			break
		}
		if page, err = apOutboxPage(ctx, httpClient, page["next"]); err != nil {
			return sent, err
		}
	}
	return sent, nil
}

// apOutboxPage dereferences a page given as an IRI or embedded object.
func apOutboxPage(ctx context.Context, httpClient *http.Client, v any) (map[string]any, error) {
	switch p := v.(type) {
	case nil:
		return nil, nil
	case map[string]any:
		if _, ok := p["orderedItems"]; ok {
			return p, nil
		}
		if _, ok := p["items"]; ok {
			return p, nil
		}
		return apDeref(ctx, httpClient, apObjectID(p))
	case string:
		return apDeref(ctx, httpClient, p)
	}
	return nil, nil
}

// apOutboxItem maps and ingests one outbox item; true when it was handed to
// the API. Errors are logged per item, never fatal for the read.
func apOutboxItem(ctx context.Context, cfg *Config, db *sql.DB, httpClient *http.Client, src apSource, it any, now time.Time) bool {
	raw, _ := it.(map[string]any)
	if raw == nil { // a bare IRI: an activity or the object itself
		id := apObjectID(it)
		if id == "" {
			return false
		}
		var err error
		if raw, err = apDeref(ctx, httpClient, id); err != nil {
			logging.Debugf("ap-outbox: source_id=%d item %s: %v", src.ID, id, err)
			return false
		}
	}
	if apString(raw["type"]) == "Event" { // an object, not an activity
		raw = map[string]any{"type": "Create", "actor": src.URL, "object": raw}
	}
	if apString(raw["actor"]) == "" {
		raw["actor"] = src.URL
	}
	activityID := apObjectID(raw)
	if activityID != "" && apActivityDone(db, activityID) {
		return false // already handled through the inbox or an earlier read
	}
	frame, err := resolveAPSourceFrame(ctx, cfg, httpClient, raw)
	if err != nil {
		logging.Debugf("ap-outbox: source_id=%d item %s: %v", src.ID, activityID, err)
		return false
	}
	if frame == nil {
		return false
	}
	if frame.Action == "upsert" && frame.Event != nil {
		if end, err := time.Parse(time.RFC3339, frame.Event.EndTime); err == nil && end.Before(now) {
			return false // over; the ingest's window decides the rest (max_past_days)
		}
	}
	if err := apSendIngest(cfg, src, *frame); err != nil {
		logging.Warnf("ap-outbox: source_id=%d uid=%s: %v", src.ID, frame.UID, err)
		return false
	}
	if activityID != "" {
		db.Exec(`INSERT INTO processed_inbox_activities (activity_id, actor, received_at, status) VALUES (?, ?, ?, 'ok')
			ON CONFLICT(activity_id) DO UPDATE SET status = 'ok'`, activityID, src.URL, now.Unix())
	}
	return true
}

// apActivityDone: the activity was already ingested successfully.
func apActivityDone(db *sql.DB, activityID string) bool {
	var status string
	db.QueryRow("SELECT status FROM processed_inbox_activities WHERE activity_id = ?", activityID).Scan(&status)
	return status == "ok"
}

// backfillAPSource reads the outbox in the background and reports the
// result to the API (last_result, consecutive_failures).
func backfillAPSource(cfg *Config, db *sql.DB, httpClient *http.Client, src apSource, why string) {
	if _, busy := apOutboxRunning.LoadOrStore(src.ID, struct{}{}); busy {
		return
	}
	go func() {
		defer apOutboxRunning.Delete(src.ID)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		n, err := readAPOutbox(ctx, cfg, db, httpClient, src)
		res := apOutboxResult{Items: n}
		if err != nil {
			res.Error = err.Error()
			logging.Warnf("ap-outbox: source_id=%d (%s): %v", src.ID, why, err)
		} else {
			logging.Infof("ap-outbox: source_id=%d (%s): %d items ingested", src.ID, why, n)
		}
		if err := apSocketCall(cfg.AdminSocket, apSocketRequest{Cmd: "ap-source-result", FetchSourceID: src.ID, APResult: &res}, nil); err != nil {
			logging.Warnf("ap-outbox: source_id=%d: report result: %v", src.ID, err)
		}
	}()
}

type apOutboxResult struct {
	Items int    `json:"items"`
	Error string `json:"error,omitempty"`
}

// backfillAfterAccept starts a backfill when an accepted follow belongs to
// an activitypub source.
func backfillAfterAccept(cfg *Config, db *sql.DB, httpClient *http.Client, followActivityID string) {
	var followee string
	if db.QueryRow("SELECT followee_ap_id FROM follows WHERE follow_activity_id = ?", followActivityID).Scan(&followee) != nil {
		return
	}
	if src, ok := apSourceFor(cfg, followee); ok {
		backfillAPSource(cfg, db, httpClient, src, "follow accepted")
	}
}

// startAPOutboxCatchup re-reads every activitypub source's outbox each
// cfg.APOutboxCatchupHours (0 = off).
func startAPOutboxCatchup(cfg *Config, db *sql.DB, httpClient *http.Client) {
	if cfg.APOutboxCatchupHours <= 0 {
		return
	}
	go func() {
		time.Sleep(10 * time.Minute) // not during startup
		for {
			invalidateAPSources()
			apSourceFor(cfg, "") // refresh the list
			apSources.mu.Lock()
			var all []apSource
			for _, s := range apSources.byActor {
				all = append(all, s)
			}
			apSources.mu.Unlock()
			for _, s := range all {
				backfillAPSource(cfg, db, httpClient, s, "catch-up")
				time.Sleep(30 * time.Second) // spread the reads
			}
			time.Sleep(time.Duration(cfg.APOutboxCatchupHours) * time.Hour)
		}
	}()
}
