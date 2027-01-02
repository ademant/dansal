package main

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

// Fediverse accounts as event sources (#2024). A fetch source of type
// "activitypub" is a followed remote account (its URL is the actor URL).
// Nothing is fetched on a schedule: dansal-web receives the account's
// activities in its inbox, maps the Event objects and hands them to the API
// over the admin socket ("ap-ingest"). From there they take the normal
// import path: insertEvent with fetch_source_id, the five dedup tiers,
// ensureLocation, the source's tags, template, category filter, window,
// licence/attribution and publish mode.

const fetchTypeActivityPub = "activitypub"

// errActivityPubPushOnly: an activitypub source has nothing to fetch.
var errActivityPubPushOnly = errors.New("activitypub sources receive events by push; there is nothing to fetch")

// apIngestPayload is the "ap-ingest" admin-socket body.
type apIngestPayload struct {
	// Action: "upsert" (Create/Update/Announce) or "unpublish" (Delete, or
	// an Update turning the event into a draft).
	Action string `json:"action"`
	// UID is the AP object id; required for both actions.
	UID string `json:"uid"`
	// Event is the mapped event for "upsert".
	Event *EventCreateRequest `json:"event,omitempty"`
	// ImageURL is fetched after the import when the event has no image.
	ImageURL string `json:"image_url,omitempty"`
	// Categories are matched against the source's category filter
	// (hashtags and the sender's category).
	Categories []string `json:"categories,omitempty"`
}

// apSourceInfo is one activitypub source as "ap-sources" lists it.
type apSourceInfo struct {
	ID             int    `json:"id"`
	URL            string `json:"url"`
	OrganizationID *int   `json:"organization_id,omitempty"`
	LastFetchedAt  string `json:"last_fetched_at,omitempty"`
	LastResult     string `json:"last_result,omitempty"`
}

// adminAPSources lists the activitypub sources for dansal-web's inbox
// routing and source list.
func adminAPSources() adminResponse {
	rows, err := db.Query("SELECT "+fetchSourceCols+" FROM fetch_sources WHERE type = ? ORDER BY id", fetchTypeActivityPub)
	if err != nil {
		return adminResponse{OK: false, Error: err.Error()}
	}
	defer rows.Close()
	out := []apSourceInfo{}
	for rows.Next() {
		src, err := scanFetchSource(rows)
		if err != nil {
			continue
		}
		out = append(out, apSourceInfo{ID: src.ID, URL: src.URL, OrganizationID: src.OrganizationID, LastFetchedAt: src.LastFetchedAt, LastResult: src.LastResult})
	}
	return adminResponse{OK: true, Data: out}
}

// adminAPSourceEnsure creates an activitypub source for url and org unless
// one with that URL exists (the migration of existing follows). Returns the
// source id.
func adminAPSourceEnsure(req adminRequest) adminResponse {
	u, err := url.Parse(req.URL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return adminResponse{OK: false, Error: "url must be an https actor URL"}
	}
	if req.OrgID <= 0 {
		return adminResponse{OK: false, Error: "org_id required"}
	}
	var id int64
	switch err := db.QueryRow("SELECT id FROM fetch_sources WHERE url = ?", req.URL).Scan(&id); {
	case err == nil:
		return adminResponse{OK: true, Data: map[string]any{"id": id, "created": false}}
	case !errors.Is(err, sql.ErrNoRows):
		return adminResponse{OK: false, Error: err.Error()}
	}
	res, err := db.Exec("INSERT INTO fetch_sources (url, type, tags, organization_id, updated_by) VALUES (?, ?, '[]', ?, 'migration')",
		req.URL, fetchTypeActivityPub, req.OrgID)
	if err != nil {
		return adminResponse{OK: false, Error: err.Error()}
	}
	id, _ = res.LastInsertId()
	return adminResponse{OK: true, Data: map[string]any{"id": id, "created": true}}
}

// adminAPIngest runs one inbound activity of an activitypub source through
// the import pipeline.
func adminAPIngest(req adminRequest) adminResponse {
	p := req.APIngest
	if p == nil || p.UID == "" {
		return adminResponse{OK: false, Error: "ap_ingest with uid required"}
	}
	src, err := scanFetchSource(db.QueryRow("SELECT "+fetchSourceCols+" FROM fetch_sources WHERE id = ? AND type = ?", req.FetchSourceID, fetchTypeActivityPub))
	if err != nil {
		return adminResponse{OK: false, Error: "activitypub source not found"}
	}
	res, err := apIngest(context.Background(), src, *p)
	if err != nil {
		return adminResponse{OK: false, Error: err.Error()}
	}
	return adminResponse{OK: true, Data: res}
}

// apIngestResult reports what an ingest did.
type apIngestResult struct {
	Outcome string `json:"outcome"` // new, updated, unchanged, unpublished, skipped
	EventID int    `json:"event_id,omitempty"`
}

func apIngest(ctx context.Context, src FetchSource, p apIngestPayload) (apIngestResult, error) {
	switch p.Action {
	case "unpublish":
		// A Delete unpublishes; it never deletes (the event may have been
		// edited here, and a later re-publish keeps its id).
		importWriteMu.Lock()
		res, err := db.Exec("UPDATE events SET is_published = 0 WHERE uid = ? AND fetch_source_id = ?", p.UID, src.ID)
		importWriteMu.Unlock()
		if err != nil {
			return apIngestResult{}, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return apIngestResult{Outcome: "skipped"}, nil
		}
		return apIngestResult{Outcome: "unpublished"}, nil
	case "upsert":
	default:
		return apIngestResult{}, errors.New("action must be upsert or unpublish")
	}
	if p.Event == nil {
		return apIngestResult{}, errors.New("event required for upsert")
	}
	if len(src.CategoryFilter) > 0 && !eventCategoriesMatchFilter(p.Categories, src.CategoryFilter) {
		return apIngestResult{Outcome: "skipped"}, nil
	}
	r := *p.Event
	r.UID = p.UID
	r.FetchSourceID = src.ID
	r.Source = src.URL
	r.Tags = mergeTags(r.Tags, src.Tags)
	if r.OrganizationID == nil {
		r.OrganizationID = src.OrganizationID
	}
	events, counts, err := importEntriesAfterCommit(ctx, src, []EventCreateRequest{r},
		func(e EventCreateRequest) EventCreateRequest { return e },
		func(tx querier, e EventCreateRequest, td *templateImportData, counts *ImportCounts, all *[]Event) error {
			_, err := importSingleEvent(tx, e, td, src.TemplateMode, counts, all)
			return err
		},
		func(_ EventCreateRequest, evs []Event) {
			if p.ImageURL == "" {
				return
			}
			for _, ev := range evs {
				if !hasImage(ev.ID) {
					ictx, cancel := context.WithTimeout(context.Background(), icalImageAttachTimeout)
					tryAttachImageURL(ictx, ev.ID, p.ImageURL)
					cancel()
				}
			}
		})
	recordFetchResult(src, len(events), err)
	if err != nil {
		logging.Errorf("ap-ingest: source_id=%d uid=%q err=%v", src.ID, p.UID, err)
		return apIngestResult{}, err
	}
	noteReviewRun(src, counts)
	out := apIngestResult{Outcome: "unchanged"}
	switch {
	case counts.New > 0:
		out.Outcome = "new"
	case counts.Updated > 0:
		out.Outcome = "updated"
	case len(events) == 0:
		out.Outcome = "skipped" // outside the source's window
	}
	if len(events) > 0 {
		out.EventID = events[0].ID
	}
	logging.Infof("ap-ingest: source_id=%d uid=%q outcome=%s event_id=%d", src.ID, p.UID, out.Outcome, out.EventID)
	return out, nil
}

// skipScheduledFetch reports whether fetch-all and bulk fetches leave the
// source out: push-only activitypub sources.
func skipScheduledFetch(src FetchSource) bool {
	return strings.EqualFold(src.Type, fetchTypeActivityPub)
}

// apSourceResult is an outbox read's outcome (#2025): the number of items
// handed to ap-ingest, or the error that stopped the read.
type apSourceResult struct {
	Items int    `json:"items"`
	Error string `json:"error,omitempty"`
}

// adminAPSourceResult records an outbox read like a fetch run: last_result,
// last_fetched_at and consecutive_failures (with the usual alert).
func adminAPSourceResult(req adminRequest) adminResponse {
	if req.APResult == nil {
		return adminResponse{OK: false, Error: "ap_result required"}
	}
	src, err := scanFetchSource(db.QueryRow("SELECT "+fetchSourceCols+" FROM fetch_sources WHERE id = ? AND type = ?", req.FetchSourceID, fetchTypeActivityPub))
	if err != nil {
		return adminResponse{OK: false, Error: "activitypub source not found"}
	}
	importWriteMu.Lock()
	db.Exec("UPDATE fetch_sources SET last_fetched_at = ? WHERE id = ?", time.Now().UTC().Unix(), src.ID)
	importWriteMu.Unlock()
	var readErr error
	if req.APResult.Error != "" {
		readErr = errors.New("outbox: " + req.APResult.Error)
	}
	recordFetchResult(src, req.APResult.Items, readErr)
	return adminResponse{OK: true}
}
