package main

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

// templateImportData mirrors the JSON stored in event_templates.data.
// Timetable uses the same TimetableEntryRequest as the direct API and event
// series (#890), so location_id/musician_id/entry_type survive template
// application instead of being silently dropped by a narrower one-off type.
type templateImportData struct {
	URL             string                  `json:"url"`
	BookingURL      string                  `json:"booking_url"`
	HasBall         bool                    `json:"has_ball"`
	HasWorkshop     bool                    `json:"has_workshop"`
	HasFestival     bool                    `json:"has_festival"`
	WorkshopDiff    string                  `json:"workshop_difficulty"`
	OrgID           int                     `json:"org_id"`
	LocID           int                     `json:"loc_id"`
	LocName         string                  `json:"-"` // populated at load time, not stored in JSON
	PricingType     string                  `json:"pricing_type"`
	PricingAmount   float64                 `json:"pricing_amount"`
	PricingCurrency string                  `json:"pricing_currency"`
	PricingLines    []Price                 `json:"pricing_lines"`
	Tags            []string                `json:"tags"`
	DanceIDs        []int                   `json:"dance_ids"`
	Food            string                  `json:"food"`
	Drink           string                  `json:"drink"`
	TicketsTotal    int                     `json:"tickets_total"`
	BookingEnabled  bool                    `json:"booking_enabled"`
	Timetable       []TimetableEntryRequest `json:"timetable,omitempty"`
}

// importFromJSONSource auto-detects the JSON feed format from the URL and dispatches
// to the appropriate internal importer.
func importFromJSONSource(ctx context.Context, src FetchSource) ([]Event, ImportCounts, error) {
	if gancioJSONProbe(src.URL) {
		return importFromGancioJSON(ctx, src)
	}
	if tecJSONProbe(src.URL) {
		return importFromTECJSON(ctx, src)
	}
	return importFromFolkdanceJSON(ctx, src)
}

// parseTemplateData parses template JSON stored in fetch_sources.template_data.
// Returns nil when the JSON is empty or invalid. This replaces the old
// loadTemplateForSource which incorrectly queried event_templates from
// calendar.db — that table only exists in the web process's web.db.
func parseTemplateData(jsonStr string) *templateImportData {
	if jsonStr == "" {
		return nil
	}
	var td templateImportData
	if err := json.Unmarshal([]byte(jsonStr), &td); err != nil {
		return nil
	}
	if td.LocID != 0 {
		db.QueryRow("SELECT COALESCE(location,'') FROM locations WHERE id = ?", td.LocID).Scan(&td.LocName)
	}
	return &td
}

// applyTemplateTimetable inserts template timetable entries for eventID.
// fetch_master: only when the event has no existing entries.
// template_master: always replaces.
func applyTemplateTimetable(q querier, eventID int, entries []TimetableEntryRequest, mode string) {
	if len(entries) == 0 {
		return
	}
	if mode == "template_master" {
		q.Exec("DELETE FROM timetable_entries WHERE event_id = ?", eventID)
	} else {
		var count int
		q.QueryRow("SELECT COUNT(*) FROM timetable_entries WHERE event_id = ?", eventID).Scan(&count)
		if count > 0 {
			return
		}
	}
	for _, e := range entries {
		insertEntry(q, eventID, e)
	}
}

// importSingleEvent applies template overrides, resolves the location, persists
// the event, and applies the timetable. It appends created events to *allEvents
// and tallies the outcome into *counts. The returned slice lets callers do
// per-event post-processing (e.g. image attachment in the iCal importer).
func importSingleEvent(tx querier, req EventCreateRequest, td *templateImportData, mode string, counts *ImportCounts, allEvents *[]Event) ([]Event, error) {
	if td != nil {
		applyTemplateToRequest(&req, *td, mode)
	}
	req.Tags = resolveFeedTags(req.Tags)
	locationID, locCreated, err := resolveTemplateLocation(tx, req.Location, td)
	if err != nil {
		return nil, err
	}
	evs, evCounts, err := createEventFromRequest(tx, req, locationID, sourcePublishesAtOnce(tx, req.FetchSourceID), nil)
	if err != nil {
		return nil, err
	}
	flagImportedVenue(tx, locationID, locCreated, evs)
	counts.Merge(evCounts)
	if td != nil {
		for _, ev := range evs {
			applyTemplateTimetable(tx, ev.ID, td.Timetable, mode)
		}
	}
	*allEvents = append(*allEvents, evs...)
	return evs, nil
}

// withEntrySavepoint runs fn inside a SQLite SAVEPOINT so a single failing
// import entry rolls back only its own writes, letting the rest of the
// feed's shared transaction commit normally instead of the whole fetch
// producing zero events (see #923). Savepoints are scoped to the connection
// the transaction runs on, so reusing the same name across entries (each
// pair fully completes before the next begins) and across concurrently
// fetched sources (each on its own connection) is safe.
func withEntrySavepoint(tx querier, fn func() error) error {
	if _, err := tx.Exec("SAVEPOINT import_entry"); err != nil {
		return fn()
	}
	if err := fn(); err != nil {
		tx.Exec("ROLLBACK TO SAVEPOINT import_entry")
		tx.Exec("RELEASE SAVEPOINT import_entry")
		return err
	}
	_, err := tx.Exec("RELEASE SAVEPOINT import_entry")
	return err
}

// logFailedImportEntry logs a per-entry fetch import failure so admins can
// see what happened via journalctl without needing to re-fetch the source.
// The always-on line stays short; config.Server.Debug additionally dumps the
// full event request that failed to import (see #923).
func logFailedImportEntry(src FetchSource, req EventCreateRequest, err error) {
	logging.Warnf("fetch import: skipping entry from %s (title=%q, uid=%s): %v", src.URL, req.Title, req.UID, err)
	if conf() != nil && conf().Server.Debug {
		if b, mErr := json.Marshal(req); mErr == nil {
			logging.Warnf("fetch import: failed entry detail: %s", b)
		}
	}
}

// importEntries runs the shared import skeleton for a batch of pre-built
// entries: it updates last_fetched_at, opens a transaction, imports every
// entry through importSingleEvent inside a per-entry savepoint, and commits.
// The finalize callback runs inside each savepoint so formats can do
// per-entry database work (e.g. iCal image attachment or folkdance musician
// resolution) around the importSingleEvent call. reqOf extracts the event
// request from an entry for failure logging.
// importWriteMu serializes the database work of every feed import (#1561).
// Each import holds SQLite's write lock for its whole transaction (the DSN
// uses _txlock=immediate), so parallel imports from fetch-all just queue on
// _busy_timeout and fail with "database is locked". HTTP fetches stay
// parallel: only the write step goes through this mutex.
var importWriteMu sync.Mutex

// importBusyRetries bounds how many times an import that hit lock contention
// is retried before its error is reported (#1561). A busy error is transient,
// so retrying keeps it out of consecutive_failures and the admin alert.
const importBusyRetries = 3

// isDBBusy reports whether err is SQLite's lock-contention error. SQLite says
// "database is locked" for the write lock (SQLITE_BUSY) and "database table is
// locked" for a shared-cache table lock (SQLITE_LOCKED); both are transient.
func isDBBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "database is locked") || strings.Contains(msg, "database table is locked")
}

func importEntries[T any](ctx context.Context, src FetchSource, entries []T, reqOf func(T) EventCreateRequest, finalize func(tx querier, entry T, td *templateImportData, counts *ImportCounts, allEvents *[]Event) error) ([]Event, ImportCounts, error) {
	return importEntriesAfterCommit(ctx, src, entries, reqOf, finalize, nil)
}

// importEntriesAfterCommit is importEntries with a hook for work that must not
// run inside the import transaction (#1708): afterCommit runs once per entry
// that committed, after the transaction is committed, with the events that
// entry created. Network I/O such as feed images belongs there, so it never
// holds SQLite's write lock.
func importEntriesAfterCommit[T any](ctx context.Context, src FetchSource, entries []T, reqOf func(T) EventCreateRequest, finalize func(tx querier, entry T, td *templateImportData, counts *ImportCounts, allEvents *[]Event) error, afterCommit func(entry T, evs []Event)) ([]Event, ImportCounts, error) {
	entries = filterEntriesToWindow(src, entries, reqOf, time.Now())
	importWriteMu.Lock()
	db.Exec("UPDATE fetch_sources SET last_fetched_at = ? WHERE id = ?", time.Now().UTC().Unix(), src.ID)
	importWriteMu.Unlock()

	td := parseTemplateData(src.TemplateData)
	importStart := time.Now().Unix()

	for attempt := 0; ; attempt++ {
		allEvents, counts, committed, err := importEntriesTx(ctx, src, entries, reqOf, finalize, td)
		if err == nil {
			if afterCommit != nil {
				for _, c := range committed {
					afterCommit(c.entry, c.events)
				}
			}
			go emitImportedEventWebhooks(allEvents, importStart)
			return allEvents, counts, nil
		}
		if !isDBBusy(err) || attempt >= importBusyRetries {
			return nil, ImportCounts{}, err
		}
		select {
		case <-ctx.Done():
			return nil, ImportCounts{}, ctx.Err()
		case <-time.After(time.Duration(attempt+1) * 500 * time.Millisecond):
		}
	}
}

// committedEntry is one import entry that committed, with the events it created.
type committedEntry[T any] struct {
	entry  T
	events []Event
}

// importEntriesTx runs one import attempt in a single transaction, under
// importWriteMu. It returns a fresh result each call, so a retry after a busy
// error starts from nothing (the transaction was rolled back). It logs the
// time spent waiting for the write lock and the transaction time separately
// (debug), so a slow import can be told apart from a contended one.
func importEntriesTx[T any](ctx context.Context, src FetchSource, entries []T, reqOf func(T) EventCreateRequest, finalize func(tx querier, entry T, td *templateImportData, counts *ImportCounts, allEvents *[]Event) error, td *templateImportData) ([]Event, ImportCounts, []committedEntry[T], error) {
	waitStart := time.Now()
	importWriteMu.Lock()
	defer importWriteMu.Unlock()
	lockWait := time.Since(waitStart)
	txStart := time.Now()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, ImportCounts{}, nil, err
	}
	defer tx.Rollback()

	var allEvents []Event
	var counts ImportCounts
	var committed []committedEntry[T]

	for _, entry := range entries {
		before := len(allEvents)
		if err := withEntrySavepoint(tx, func() error {
			return finalize(tx, entry, td, &counts, &allEvents)
		}); err != nil {
			counts.Failed++
			logFailedImportEntry(src, reqOf(entry), err)
			continue
		}
		if len(allEvents) > before {
			committed = append(committed, committedEntry[T]{entry: entry, events: append([]Event(nil), allEvents[before:]...)})
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, ImportCounts{}, nil, err
	}
	logging.Debugf("import tx: source=%d entries=%d lock_wait_ms=%d tx_ms=%d", src.ID, len(entries), lockWait.Milliseconds(), time.Since(txStart).Milliseconds())
	return allEvents, counts, committed, nil
}

// importParsedFeed fetches src.URL, converts the body into event requests via
// parse, then imports them through the shared transaction skeleton.
func importParsedFeed(ctx context.Context, src FetchSource, parse func([]byte) ([]EventCreateRequest, error)) ([]Event, ImportCounts, error) {
	body, err := fetchFeedBody(ctx, src)
	if err != nil {
		return nil, ImportCounts{}, err
	}
	reqs, err := parse(body)
	if err != nil {
		return nil, ImportCounts{}, err
	}
	return importEntries(ctx, src, reqs,
		func(r EventCreateRequest) EventCreateRequest { return r },
		func(tx querier, req EventCreateRequest, td *templateImportData, counts *ImportCounts, allEvents *[]Event) error {
			_, err := importSingleEvent(tx, req, td, src.TemplateMode, counts, allEvents)
			return err
		})
}

// mergeTags merges per-feed tags with source-level tags, deduplicating while
// preserving order (feed tags first, source tags after). Shared by the RSS,
// Atom, iCal, gancio and folkdance importers.
func mergeTags(feedTags, srcTags []string) []string {
	seen := make(map[string]bool)
	tags := make([]string, 0, len(feedTags)+len(srcTags))
	for _, t := range feedTags {
		t = strings.TrimSpace(t)
		if t != "" && !seen[t] {
			seen[t] = true
			tags = append(tags, t)
		}
	}
	for _, t := range srcTags {
		t = strings.TrimSpace(t)
		if t != "" && !seen[t] {
			seen[t] = true
			tags = append(tags, t)
		}
	}
	return tags
}

// applyTemplateToRequest applies template data to an EventCreateRequest.
// mode "fetch_master": template fills in only zero/empty fields.
// mode "template_master": template overrides all fields.
func applyTemplateToRequest(req *EventCreateRequest, td templateImportData, mode string) {
	override := mode == "template_master"

	if td.OrgID != 0 && (override || req.OrganizationID == nil) {
		id := td.OrgID
		req.OrganizationID = &id
	}
	if td.LocID != 0 && (override || req.Location.Location == "") {
		if loc, ok := locationRequestByID(td.LocID); ok {
			req.Location = loc
		}
	}
	if td.URL != "" && (override || req.URL == "") {
		req.URL = td.URL
	}
	if td.BookingURL != "" && (override || req.BookingURL == "") {
		req.BookingURL = td.BookingURL
	}
	if override || (!req.HasBall && !req.HasWorkshop && !req.HasFestival) {
		req.HasBall = td.HasBall
		req.HasWorkshop = td.HasWorkshop
		req.HasFestival = td.HasFestival
	}
	if td.WorkshopDiff != "" && (override || req.WorkshopDifficulty == "") {
		req.WorkshopDifficulty = td.WorkshopDiff
	}
	if td.Food != "" && (override || req.Food == "") {
		req.Food = td.Food
	}
	if td.Drink != "" && (override || req.Drink == "") {
		req.Drink = td.Drink
	}
	if len(td.Tags) > 0 && (override || len(req.Tags) == 0) {
		if override {
			req.Tags = td.Tags
		} else {
			req.Tags = mergeTags(req.Tags, td.Tags)
		}
	}
	if len(td.DanceIDs) > 0 && (override || len(req.Dances) == 0) {
		req.Dances = td.DanceIDs
	}
	if td.PricingType != "" && (override || req.Pricing == nil) {
		req.Pricing = &Pricing{
			Type:     td.PricingType,
			Amount:   td.PricingAmount,
			Currency: td.PricingCurrency,
			Prices:   td.PricingLines,
		}
	}
}
