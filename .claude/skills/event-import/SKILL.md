---
name: event-import
description: Change the dansal event import pipeline: feed fetch/detection/parsing (fetchurl*.go, preview.go parseBodyToRequests, importFromSource), new feed type, dedup (findExistingEvent tiers, insertEvent, previewDuplicate), location resolution (ensureLocation, location_aliases), suggest-preview/JSON-LD, update paths (merge vs normal), title-only cancellation notices. Use for any import/dedup/location-matching bug or feature.
---

# Import & dedup (cmd/dansal)

FILES
- `dedup.go` `findExistingEvent` — ONLY implementation of tier logic (#1005). `dedup_test.go` asserts preview+insert agree per tier; extend it for any tier change.
- `preview.go` `previewDuplicate` (read-only), `parseBodyToRequests` (preview/suggest dispatcher).
- `events_insert.go` `insertEvent(q, EventInput{…})` / `insertEventCore` (write path; build named EventInput literals).
- `fetchurl.go` `importFromSource` (scheduled fetch dispatcher), `safeClient` (SSRF-blocks private IPs), `fetchTypeHeaders`, `fetchFeedBody`; `fetchurl_folkdance.go` `detectFetchType`; `import_location.go` `ensureLocation`; `import_ical.go` `extractVCalendarBody`, `importICalBody`; `import_entries.go` `importSingleEvent`, `importEntries`; `fetch_sources.go` source CRUD, `recordFetchResult` (#2417 split).
- `fetchurl_folkdance.go` `validFetchType`; `fetchurl_rss.go` `rssMismatchHint`; `duplicates.go` `pairCollision` (resolve flagged pairs).

TIERS (first match wins; constant `threeHours`; details also in CLAUDE.md)
1 UID exact (works with nil startTime). 2 URL exact AND |Δstart|<3h (window is deliberate, #702: feeds reuse one homepage URL). 3 location_id + 3h: auto-merge only same feed source or fuzzy/identical title from another feed; manual create / unrelated title → `TierLocationReview` (#1424). 4 title + 3h (when locationID==0). 5 same fetch_source_id + 3h + `titlesFuzzyOverlap` → `TierFuzzyReview`.
- Review tiers (`IsReview()`): insert as new, flag both (`needs_duplicate_review`, `duplicate_of_id`); preview reports "new" + `duplicate_hint_id`.
- Dedup runs on EVERY create incl. admin form/API — affects tests/fixtures.

UPDATE PATHS (`insertEventCore`, matched row)
- Skip (unchanged): same `ical_sequence` + no newer LAST-MODIFIED.
- Feed (`source!=""`): `decideFeedUpdate` (feed_update.go, shared with preview) → skip / store hash / keep person edit (logged) / merge update. Merge = only non-empty feed fields overwrite; is_published, tags-by-hand untouched; sets `source_hash`. Import never stamps changed_at (#2394).
- Person-edited = `personEditedSQL` (changed_by not fetch/system/0 or changed_by_id set). Tests: edit via `UPDATE … changed_by='Anna'` (no FK user needed).
- No-source path (admin upload without Source): full UPDATE. Every path writes `title` (#1840). New written column → merge UPDATE + no-source UPDATE + INSERT, and into `feedFields`/`feedDiffers` if the feed delivers it.
- Reused UID (#2389): past event + future start >3h away + feed → `ExistingEvent.ReusedUIDOf`, UID released before insert.
- `is_cancelled` is overwritten from the feed on update → a manual cancel is lost on the next newer feed revision (known, unfixed).
- Fixing data after a missed field: stored `source_last_modified`/`source_hash` already match → re-run skips; clear them on those rows first.
- JSON feeds: decode through `stripBOM` (#2389).

TITLE-ONLY CANCELLATION (#1841, `title_cancel.go`)
- `titleCancellationSignal(title)` → none/cancelled/postponed; single keyword list `titleCancelKeywords` (12 langs). Whole word at start/end of title or of a part split by `titleSegmentSeparators` / " - " (hyphenated words stay intact).
- `checkTitleCancellation` after every insert/update return in insertEventCore: fetch sources only, `!isCancelled`, old title lacks the same signal → `go notifyTitleCancellation` (var, stubbed in tests) → admins, link `/admin/events/{id}/edit`. NEVER auto-cancels.
- Tests: `title_cancel_test.go` (matcher table, title-on-reimport, notify-once).

PREVIEW vs INSERT INVARIANTS
- Preview never writes: location lookup is plain SELECT; insert path uses `ensureLocation` (may create).
- Preview "updated" also when feed coords differ >0.0001° from stored (`previewLocationUpdated`).

FETCHING (#2395, `feed_http.go`): `getWithRetry` = 429 backoff + ONE retry for timeout/conn refused/reset/502-504 (`transientRetryPause`, 0 in tests); `fetchFeedBody` also retries a cut-off body once and, for stored sources (ID>0), sends stored ETag/Last-Modified → `errNotModified` → `importFromSource` returns ok, no reconcile, last_result "not modified (HTTP 304)". Validators are committed only after a successful run. fetch-all: `fetchIntervalDue` (fetch_interval_hours vs last_fetched_at, 10 min slack), one goroutine per host (sequential within), `noteRobotsSkip`. Importers reading bodies themselves (TEC, sitemap) must check the status.

FEED TYPES: `ical json folkdance-json gancio-json rss kufer jcal jsonld activitypub sitemap-ical`.
- sitemap-ical (#2391, `fetchurl_sitemap.go`): sitemap (+index, 1 level) → pages under `sitemap_path`, same host → `icalPageExtractors` (EventPrime: `data-event_id`, `?event=ID&download=ical`, `#ep_single_event_event_type` label) → `parseICalBody` + `importICalEntries`. Label = feed tag via category_aliases; unmapped/missing → `addRunNote`. In-memory `sitemapCache` by page+lastmod; cached pages still delivered. Page failure/cap → `ImportCounts.Incomplete` → missing check skipped. Preview crawls in `previewEventsHandler` (not `parseBodyToRequests`). Tests: fake site in `fetchurl_sitemap_test.go`.
- New type MUST be added to `validFetchType` + `importFromSource` switch + `parseBodyToRequests` switch (#1377). parseBodyToRequests has no rss/kufer case: default = iCal parse (ok for kufer pages, wrong for real RSS).
- jcal: converted with `jcalToICalText` then the iCal path (`importICalBody`); needs `Accept: application/calendar+json` from `fetchTypeHeaders` (static per-type map — never store credentials there).
- golang-ical v0.4.0 (#2123): calendar-level properties after VTIMEZONE (REFRESH-INTERVAL, X-PUBLISHED-TTL, X-MS-OLK-*) parse natively (the #1926 strip is gone, `TestGolangICalAcceptsCalendarLevelProps` guards it). Text lists (CATEGORIES/RESOURCES) arrive still escaped → `parseICalCategories` unescapes first, then splits on EVERY comma: older dansal feeds escape the separators (`bal-folk\,festival`). Library upgrade → parse a real feed with main and the branch and diff the entries.
- Content type lies (#1387): generic xml → check URL for ics/ical, then `bodyLooksLikeICal`, else rss; rss+xml/atom+xml → rss. `extractVCalendarBody` cuts the VCALENDAR out of HTML wrappers before `ics.ParseCalendar`. Misrouted body → `rssMismatchHint` names what it really is.
- Suggest: `POST /api/v1/events/suggest-preview` (anonymous, own rate limit) parses an untyped HTML body as JSON-LD (`looksLikeHTML`, #1417). `GET /events/suggest/url-dates?url=` (dansal-web) returns distinct start dates for the wizard's advisory date warning.

LOCATION RESOLUTION (`ensureLocation`, in order)
1 OSM type+id (backfilled onto name matches) 2 exact name 3 `"name - address"` (Gancio LOCATION) 4 alias in `location_aliases` table (the `locations.aliases` JSON column was migrated away, #740).
- Manual mapping in import confirm appends the feed name as alias (`syncLocationAliases`). Location merge keeps dropped names as aliases.
- On match: coords overwrite when the feed supplies them; text fields (short_name,address,town,zipcode,country,region) backfill-only `COALESCE(NULLIF(col,''),?)`; OSM id backfill only when NULL.

GEOJSON IMPORT of locations: one transaction; links only organizations that exist (#2413, `location_write_test.go`).

TESTING
- Setting the time zone: `setInstanceLoc(mustLocation("Europe/Berlin"))`; config: `setConf(&cfg)` with a new Config.
- Offline import: admin import file upload (`#file`) or suggest import tab with an HTML file containing `application/ld+json` — same parse path, no network (fetch path can't reach localhost by design).
- `go build ./... && go vet ./... && go test ./...`; prefer a regression test over manual checks (silent data corruption risk).
