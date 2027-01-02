# dansal — Claude Code project instructions

This is the single source of the coding-agent instructions: `AGENTS.md` and
`.github/copilot-instructions.md` only point here. Add or change rules in this file.

## Workflow

Before implementing any non-trivial change:
1. **Discuss** the approach — explain the plan and tradeoffs, wait for confirmation
2. **Create a GitHub issue** with `gh issue create` describing the problem and solution, once the user gives the ok
3. **Implement** the fix
4. **Commit** with `Closes #<issue>` in the message so the issue is closed automatically on push

```bash
gh issue create --title "short description" --body "problem, solution, impact"
# then implement, then:
git commit -m "fix: description\n\nCloses #NNN\n\nCo-Authored-By: ..."
```

**Multiple issues in one commit need one `Closes #NNN` line each** — `Closes #1040, #1041` on a single line only closes #1040 on GitHub; the keyword doesn't carry across a comma-separated list, and the second issue silently stays open (no error, no warning). Always write:
```
Closes #1040
Closes #1041
```
When in doubt after pushing a multi-issue commit, spot-check the non-first issues with `gh issue view <N> --json state`.

Discussion and issue creation (steps 1–2) do not have to be immediately followed by implementation (steps 3–4). The user may want to discuss and open issues for several features in a row, then come back and implement each one later, in any order. Only create an issue after the user has explicitly said ok to that specific proposal — don't create it as part of a general discussion. Each issue is still closed via its own `Closes #NNN` commit whenever it's eventually implemented.

Skip the discussion step only for obvious typos or single-line fixes, which may be implemented directly without an issue. Always create the issue before writing code for anything else.

**Batches of related issues**: when the user asks to analyse a range of issues and group them into an implementation order, encode that as GitHub labels (`phase-31`, `phase-32`, …) in dependency order rather than a scratch file — labels stay attached to the issues and survive across sessions. "Implement phase-N" then means: implement every issue with that label, one commit closing all of them together (multiple `Closes #NNN` lines). Build/deploy only when separately asked (see Build & deploy). Don't jump ahead to a later phase's issues even if related — phases are ordered because later ones assume earlier refactors landed.

**gofmt and doc comments**: `gofmt -w` converts straight quotes to curly quotes inside doc comments (comments immediately preceding a top-level declaration) — this is canonical Go 1.19+ formatting, not a mistake to undo. Run `gofmt -l <touched files>` after any refactor and `gofmt -w` to fix, same as `go vet`/`go test`.

**staticcheck (#2416)**: CI runs a pinned staticcheck (`release.yml`, version also named in `staticcheck.conf`) and `go test -race`. Run `staticcheck ./...` before committing. To silence a finding on purpose use staticcheck's own `//lint:ignore <check> <reason>` on the line above (or `//lint:file-ignore`) — `//nolint` is golangci-lint syntax and does nothing here.

## Go version

This project requires **Go 1.27+** (`go.mod` currently declares `go 1.27.5`; check it rather than trusting this line). Before running `make build`, verify:

```bash
go version  # must print go1.27 or higher
```

Do not downgrade `go.mod`. If a new language or stdlib feature from 1.24+ is available and fits the problem, prefer it over a manual workaround.

## Build & deploy

**`make build` and `sudo make deploy` are not run automatically after every change.** Implement, commit (`go build ./...`/`go vet ./...`/`gofmt -l`/`go test ./...` are still run every time to verify the change compiles and passes), and stop there — only run `make build` / `sudo make deploy INSTANCE=<name>` when the user explicitly asks for a build or deploy in that message. Several changes/commits commonly stack up before the user asks for a deploy; don't build+deploy after each one on your own initiative.

Always rebuild and redeploy **all** binaries together, regardless of which files changed. A selective deploy risks shipping stale binaries (see issue #147).

```bash
# Build all 5 binaries in one shared `go build` invocation (as regular user)
make build

# Install binaries and restart a specific instance (requires sudo, no build step)
sudo make deploy INSTANCE=dev
sudo make deploy INSTANCE=prod
```

`make deploy INSTANCE=<name>` installs binaries to `/usr/lib/dansal/<name>/`, updates systemd template units, and restarts the named instance (`dansal@<name>`, `dansal-web@<name>`, `dansal-webmin@<name>`). Each instance has its own binary directory so dev/test/prod can run different versions independently. It does **not** build — run `make build` first as the regular user (sudo doesn't have `go` in PATH).

`dev` is the default deploy target after implementing a change. Only deploy to `test` or `prod` when the user explicitly asks for that instance by name — never assume a change destined for dev should also go to test/prod.

**Setting up a new instance** (first time only):
```bash
sudo scripts/install-instance
```
The script asks for ports, domain, SMTP, and optionally generates a webmin mTLS client certificate. It calls `make setup-instance` internally, patches the config files, and installs binaries.

Manual alternative (if you prefer not to use the script):
```bash
# 1. Create dirs, install template configs, enable units
sudo make setup-instance INSTANCE=prod

# 2. Edit the three config files
sudo nano /etc/dansal/prod/config.yaml   # port, base_url, smtp
sudo nano /etc/dansal/prod/web.yaml      # listen, domain, dansal_url
sudo nano /etc/dansal/prod/webmin.yaml   # listen, session_secret

# 3. Install binaries and start services
make build
sudo make deploy INSTANCE=prod
```

**Updating an existing instance:**
```bash
make build
sudo make deploy INSTANCE=prod
```

Do **not** run `go build ./cmd/...` and install manually — always use `make build && sudo make deploy INSTANCE=<name>` to ensure all binaries are updated together.

## Project layout

| Path | Purpose |
|---|---|
| `cmd/dansal/` | REST API server (`/usr/lib/dansal/<instance>/dansal`) |
| `cmd/dansal_web/` | Web frontend + ActivityPub (`/usr/lib/dansal/<instance>/dansal-web`) |
| `cmd/dansal_admin/` | Admin CLI (`/usr/lib/dansal/<instance>/dansal_admin`) |
| `cmd/dansal_webmin/` | Web admin UI (`/usr/lib/dansal/<instance>/dansal-webmin`) |
| `cmd/dansal_web/templates/` | Go HTML templates |
| `cmd/dansal_web/i18n.yaml` | Translations (12 languages: `br`, `ca`, `cs`, `de`, `en`, `es`, `fr`, `it`, `nl`, `pl`, `pt`, `uk`) |
| `docs/` | Guides (`guides/`), API/web/CLI reference (`reference/`), audits (`audits/`); index `docs/README.md`. `FEDERATION.md` stays at the root (FEP-67ff) |
| `deploy/` | systemd units, nginx, fail2ban, journald, logrotate, traefik |
| `packaging/` | .deb control files and config templates |
| `wiki/` | dansal-doc pages (visitor/user help) |

## Key facts

- **DB**: SQLite at `/var/lib/dansal/<instance>/calendar.db`; config at `/etc/dansal/<instance>/config.yaml` (API), `/etc/dansal/<instance>/web.yaml` (web), `/etc/dansal/<instance>/webmin.yaml` (webmin)
- **Services**: `dansal` (API, port 8000), `dansal-web` (frontend, port 8080 behind nginx), `dansal-webmin` (admin UI)
- **API config**: read `conf()` (once, if several values must match), change only through `updateConf`; never modify a published `*Config`. Time zone: `instanceLoc()`. Limiters that a reload replaces: `liveLimiter` / `initLimiters` (#2414, `runtime_config.go`)
- **Names of people** (`changed_by`, `updated_by`, suggester) only with a login: a handler answering anonymous requests passes its result through `hidePeople` (`personal_fields.go`, #2437)
- **dansal-web routes/pages** (#2419, #2425): `buildHandler` (`routes.go`) registers area by area on `server` (cfg, tmpls, db, client, i18n; rebuilt on SIGHUP). New handlers: `func (s *server) xHandler() http.HandlerFunc`. Independent API calls of a page: `fetchParallel`; per-item loops: `fetchEach` (≤ `perItemParallel`); an optional list logs through `optionalList`, never `x, _ :=`
- **SQLite access** (#2420, #2429): open every database with `sqlitedb.Open` (`internal/sqlitedb`: one DSN, WAL/NORMAL/txlock immediate/busy 5 s, `journal_size_limit` via connect hook; backup snapshot connections excepted). Lists: `sqlitedb.QueryAll` / `queryInts`, never a `rows.Next` loop without `rows.Err()`; `errors.Is(err, sql.ErrNoRows)`; `sqlitedb.IsUnique`/`IsForeignKey`/`IsNoSuchTable`, no message matching. Request reads pass `r.Context()` (`queryEventsContext`, `*Context` on `querier`)
- **Background work** (#2420): `bg.Go(name, fn)` / `bg.Loop(name, every, immediate, fn)` (`internal/bg`): a panic is logged, not fatal; shutdown waits for them (`bg.Shutdown`) before the DB closes. New loops use it; a plain `go func` only for one-off sends
- **Change log of venues and musicians** (#2438, `entity_changes.go`): every write to a location (rooms too) or musician goes through `trackEntityChange` / `trackedWrite` (snapshot before/after in the same tx; a no-op save writes nothing), `recordEntityCreated`, or `noteEntityImage`; automatic writers use `systemActor`. Merge → `moveEntityChanges`, delete → `deleteEntityChanges` (no FK: two entity types). Editor IDs: `personActor(...).idArg()` into `updated_by_id`
- **Disputed changes** (#2439, `change_disputes.go`): a change-log entry reported as wrong notifies only the person who made it (`disputeNotice`, in `users.lang`, which dansal-web keeps current via `X-Dansal-Lang`); never admins. One open report per change (partial unique index); closing needs a person (button or the ticked "this save fixes…" box, `resolveDisputesOnSave`) — never closed silently. Retention keeps changes with an open report
- **Write routes** need an org check; `TestWriteRoutesKeepForeignData` calls each as a stranger (#2435). Transactions: `inTx`; inside, every read through `tx`
- **DB migrations**: append a versioned `migrate(N, func(tx) error {…})` block plus safety net at the end of `migrateDB()` in `cmd/dansal/migrate.go`; also update `createTables()` for fresh installs (see the `db-migration` skill)
- **Maps**: always use `attachTileLayer(map)` from `static/base.js` — never call `L.tileLayer` directly
- **Email, Telegram, Matrix**: always send in a goroutine — never block the HTTP handler
- **New/changed API routes**: add or update the operation in `cmd/dansal/openapi.yaml` (OpenAPI 3.1, hand-maintained, served at `GET /api/v1/openapi.yaml`). Routes are registered in `registerAPIRoutes` (`cmd/dansal/routes.go`); `TestOpenAPICoversEveryRoute` fails when spec and registrations differ, and `TestOpenAPIDeprecatedMatchesAliases` when a `deprecatedAlias` route isn't `deprecated: true` (#1970)
- **New i18n strings**: add to all 12 language sections in `i18n.yaml` (`br`, `ca`, `cs`, `de`, `en`, `es`, `fr`, `it`, `nl`, `pl`, `pt`, `uk`)

## SQLite rules (tables, indexes, queries)

Full checklist: "Design rules" in the `db-migration` skill — read it before any new table, column, index or SQLite setting, in calendar.db **and** web.db. The essentials:

- New tables: `STRICT`, times as INTEGER unix seconds, foreign keys with an explicit `ON DELETE`, `AUTOINCREMENT` only where IDs are public or stored elsewhere.
- Bearer tokens are stored as `sha256Hex`, never raw (#2432); add a new column to `hashedTokenColumns` (`token_hash.go`, which also lists the exceptions). Personal data needs the user export/erasure paths; growing tables need a retention rule.
- A table that feeds a list response goes into `versionedTables` (`list_etag.go`), else clients keep a stale 304 (#2421).
- Index what WHERE/JOIN/ORDER BY needs; never the leading column of an existing primary key or index.
- Never join a whole-table `GROUP BY` subquery into `eventListSelect` or other per-row reads; use a correlated subquery or a batch query (#2430). Check hot queries with `EXPLAIN QUERY PLAN` on seeded data.
- go-sqlite3 ignores unknown DSN parameters without an error: read the pragma back in a test (#2429).

## DB migration safety-net pattern

`createTables()` is designed for fresh installs — it creates all tables including `schema_migrations` and marks **all** versions applied via `INSERT OR IGNORE`. On existing DBs that lacked `schema_migrations`, this incorrectly skips migrations. After each migration block in `migrateDB()`, add an unconditional structural check that self-heals at zero cost once correct:

```go
migrate(N, func(tx *sql.Tx) error { // one transaction; marked only on success, else retried (#2415)
    return addColumn(tx, "table", "column TYPE DEFAULT value")
})
// Safety net: ensure column exists even if migration was pre-marked
if err := addColumn(db, "table", "column TYPE DEFAULT value"); err != nil {
    logging.Errorf("migration N: %v", err)
}
```

For table population (e.g. seed data), use a COUNT-based check:
```go
{
    var n int
    db.QueryRow("SELECT COUNT(*) FROM tags").Scan(&n)
    if n == 0 {
        db.Exec("INSERT OR IGNORE INTO tags ...")
    }
}
```

## Event deduplication (5 tiers)

`previewDuplicateStatus()` in `cmd/dansal/preview.go` and `insertEvent()` in `cmd/dansal/events_insert.go` both delegate to a single shared finder, `findExistingEvent(q querier, title, url string, startTime *int64, locationID int64, uid string, fetchSourceID int) (ExistingEvent, DuplicateTier, error)` in `cmd/dansal/dedup.go`. Before this existed, the two callers hand-copied the SQL and had already drifted — don't reintroduce a second copy of the tier logic in either caller; add new tiers to `findExistingEvent` only. `startTime` is a pointer because `previewDuplicateStatus` may have an unparseable date string (nil skips all tiers but UID); `insertEvent` always passes a non-nil pointer. `dedup_test.go` asserts both callers agree tier-by-tier — extend it when adding a tier.

The hierarchy (`DuplicateTier` enum: `TierNone`, `TierUID`, `TierURL`, `TierLocation`, `TierTitle`, `TierFuzzyReview`):

1. **UID** — exact match on feed UID. Exception (#2389): a feed import whose UID belongs to an event that is already over, for a future start > 3h away, is a *reused* ID — the tiers below decide, and `insertEventCore` releases the old row's UID (`releaseReusedUID`: `uid#start_time`; uid is UNIQUE). An upcoming event re-dated stays a reschedule.
2. **URL** — exact match on event URL **and** start_time ±3h (#702: feeds reusing one generic URL, e.g. their homepage, must not absorb unrelated later events)
3. **location_id + start_time ±3h** — when `locationID > 0`, no title check. Titles get rewritten over an event's lifetime (placeholder → confirmed lineup → cancellation notice → backup act), so a feed re-sending its own event still matches. Since #1424 it only **auto-merges** (`TierLocation`) when that's clearly the same event: the **same feed source** (`fetch_source_id` equal, > 0 — the candidate query prefers such a row), or **another feed** with an identical / fuzzy-overlapping title. A **manual creation** (`fetchSourceID == 0`) or another feed with an unrelated title returns `TierLocationReview`: inserted as new, both flagged for review like tier 5 — venues with several rooms/halls host different events at the same time, and silently overwriting one with the other was the bug. `DuplicateTier.IsReview()` covers both review tiers; `previewDuplicate` reports such rows as "new" plus `duplicate_hint_id`, shown in the admin import preview as "possible duplicate of #N".
4. **title + start_time ±3h** (no location) — when `locationID == 0` (feed location name didn't resolve to a DB location). Title is still required here since, without a location signal, time-only matching would be far too promiscuous.
5. **(insertEvent only) fetch_source_id + start_time ±3h + fuzzy title overlap** — when tiers 1–4 all miss (e.g. the venue *also* changed and the feed regenerated the UID). Too low-confidence to auto-merge, so instead of guessing it inserts as new and flags both rows via `needs_duplicate_review`/`duplicate_of_id`, notifying admins to resolve on the comparison page `/admin/duplicates/{id}` (#1427: merge with a chosen survivor, accept both, fix date/room/venue, delete). `previewDuplicateStatus` treats this tier as a hint only, not a match — it still reports "new".

**Resolving flagged pairs (#1427)**: whether a flagged pair still collides is decided only by `pairCollision` (`cmd/dansal/duplicates.go`: starts < 3h apart **and** same `location_id`, same title, or same feed + fuzzy title — the tier 3–5 rule). The comparison page's Save, the edit form's "check duplicate status" / "Cleaned", and `recheckDuplicatePair` (runs after every `updateEvent`/`patchEvent`, so a by-hand fix clears the flag) all go through it — don't add a second collision rule. Only `duplicate-resolve` with `mode: "accept"` clears a still-colliding pair.

Tier 4 fires as a fallback when tiers 1–3 all miss. This catches: (a) feeds using city-level location names vs. DB venue names, (b) location name mismatches caused by HTML-entity decoding or venue renames that make `ensureLocation` create a new location row (giving a new `locationID` that tier 3 can't match against the event's old `location_id`).

**Feed re-imports (#2394)**: whether a matched event is updated is decided only by `decideFeedUpdate` (`feed_update.go`), used by `insertEventCore` and `previewDuplicate`. With a change date: newer → update, unless a person edited after it. Without: `events.source_hash` (hash of the delivered fields) equal → no write; changed → merge update unless a person edited the event (`personEditedSQL`: `changed_by` not `fetch`/`system`/`0`, or `changed_by_id` set). The import no longer stamps `changed_at`; automatic writers stamp `system` (`stampEvent` with callerID 0). A new person-facing writer must stamp a name, a new automatic one `system`.

`insertEvent(q querier, in EventInput) (id int, shortCode, outcome string, err error)` takes an `EventInput` struct (not positional params — it grew past 28 of those). Both call sites (`createEventFromRequest`, the clone-event handler) build a named `EventInput{...}` literal; do the same for any new call site rather than adding another positional wrapper.

## Login hardening (#2384)

- **Refusals look alike**: password login answers one generic 401 (`refuse` in `login`, dummy hash for the timing); passkey `login/begin` answers every identifier with options (`placeholderWAUser` when there is no passkey); magic link 204. The reason goes to the log only. Account-specific messages only after a valid assertion (`error_code` `account_disabled`, `passkey_uv_required`), worded by the login page.
- **Admins need user verification** (PIN/biometrics) on every passkey login, checked on the assertion's own flag in `webauthnLoginFinish`, not on the stored credential's.
- **One-time rows** (`webauthn_sessions`, `oidc_flows`, `magic_login_tokens`): `DELETE … RETURNING`, never SELECT then DELETE. Invites: `consumeInviteOrError` in the redeeming transaction.
- **Lock vs. suspension**: failed passwords set `users.locked_until` (temporary); `users.disabled` is only set by an admin or on accounts not finished/approved yet.
- **Changing or removing a login method** calls `endOtherSessions`; a role change prunes the credential cache.
- **External identities** carry the provider that verified them; `identityUsableVia` decides which provider may sign in. OIDC/Mastodon requests go through `safeClient` (`oidcHTTPContext`).
- dansal-web calls a per-IP limited API endpoint with `withVisitorIP(ctx, r)`, else all visitors share one bucket.
- Tests: `softKey` / `ceremony` in `login_hardening_helpers_test.go` = software authenticator.

## Event org access-control helpers

`cmd/dansal/events_write.go` has two shared helpers used everywhere an event/timetable/image/registration handler needs to check the caller belongs to the relevant organization — don't reintroduce a hand-rolled `!orgID.Valid || !isOrgMember(...)` check:

- `requireExistingOrgMember(w, callerID int, existingOrgID sql.NullInt64) bool` — single check, writes 403 and returns false on failure. Used in `deleteEvent`, `cancelEvent`, approve-for-publish, `images.go`, `register.go`, `suggest_manage.go`.
- `requireEventOrg(w, role string, callerID int, existingOrgID sql.NullInt64, targetOrgID *int, requireTarget bool) bool` — covers the PUT vs PATCH asymmetry: admin is unrestricted; publisher/user must belong to the event's *existing* org, and (only when `requireTarget` is true) must also belong to the *target* org being moved to. `updateEvent` (PUT) passes `requireTarget = userRole != RolePublisher`; `patchEvent` always passes `true` since it resolves the target org from the existing one when the request omits `organization_id`. `timetableAuthCheck` calls it with `targetOrgID = nil, requireTarget = false` (no target org concept for timetable edits).

`isOrgMember(userID, orgID int) bool` is the single-org-column membership check these build on. It's distinct from `locationHasOrgMember` (`locations.go`), which checks the many-to-many `location_organizations` join table — don't try to merge the two, they answer different questions.

## Event series cadence (disclosure-only, #1185)

`event_series.cadence` (`TEXT NOT NULL DEFAULT ''`) is a single free-text, human-readable description of how often a series recurs (e.g. "every 2nd + 4th Thursday, except holidays"), shown to visitors. **It's disclosure-only — there is no RRULE engine and it never generates occurrences.** Instance create/edit/cancel via the existing `addSeriesDate`/`assignSeriesEvents`/event-delete flow remains the actual mechanism; this is exactly what makes an exception like "except holidays" correct by construction — the org simply doesn't create (or cancels) that one instance, rather than the system needing to know about holiday calendars.

`Event.SeriesCadence` (`cmd/dansal`, mirrored in `cmd/dansal_web/client_events.go`) denormalizes `event_series.cadence` onto every event of that series via a scalar subquery in `eventListSelect`, the same pattern `SeriesImageURL`/`SeriesImageAIGenerated` already use — so `event.html` and the org page can show it without a separate series lookup. The org page's recurring-events section (`OrgData.RecurringSeries`, built by `recurringSeriesFromEvents` in `page_org.go`) derives its list from the org's already-loaded *upcoming* events rather than a dedicated API call: since `GetAllEventsByOrg` only returns published events and `upcoming` is by definition still in the future, "cadence set AND at least one published event" holds by construction rather than needing to be checked separately. That function also relies on `upcoming` being chronologically ordered (`e.start_time ASC`, guaranteed server-side) to pick each series' *soonest* occurrence as the link target.

## Telegram group announcements (#1944, #1945)

`cmd/dansal/telegram_channel.go` runs one loop in the **API** (`runTelegramChannels`, every minute) that reconciles the published, not-yet-started events against `telegram_channel_posts` for every enabled chat: the instance group (`server.telegram_channel_*` in config.yaml) and each org's own group (`organizations.telegram_{chat_id,enabled,lang}`, edited via `GET/PUT /api/v1/organizations/{id}/telegram`, kept out of the public org JSON). It lives in the API, not in dansal_web's `pollAndDeliver`, because only the DB shows deletions/unpublishing and every write path (UI, API clients, imports) at once. `planTelegram` is pure — extend its tests when changing behaviour:

- new event → post; changed → `editMessageText` (keyed on a hash of the text); cancelled → edit + one short reply notice; deleted/unpublished → edit to a "removed" note; moved to another org → "moved" note in the old org's group, a new post in the new one. Messages are never deleted. A message a group admin deleted becomes `gone` and is never reposted.
- **No backfill**: a target seen for the first time (or whose chat changed, or re-enabled after being off) gets `skipped` rows for every event already published (`telegram_channel_targets` records when). No `published_at` column needed.
- Rate: ≤ 15 actions per chat per run, 3 s apart; a 429 (`retry_after`) or other error pauses that chat; the table is the queue, leftovers are found next run.
- Enabling a chat checks with Telegram first (`verifyTelegramChat`: getChat + getChatMember) — a synchronous call in the handler/socket command by necessity, since the answer decides whether the setting is saved; the "connected" greeting goes in a goroutine.
- Texts: `tg_*` keys in `cmd/dansal/email_i18n.yaml` (12 languages). Hashtags come from `internal/hashtags`, shared with the fediverse posts (#1942) — don't add a third hashtag rule.

## Matrix board rooms (#2136)

`cmd/dansal/matrix_rooms.go`: one API loop (`runMatrixRooms`, every minute) reconciles live board posts (verified, not expired, event published) against `matrix_board_messages`; rooms in `event_matrix_rooms` (`open`/`locked`/`removed`). Same model as the Telegram groups — the tables are the queue, so every board write path is covered; don't add per-handler hooks. `planMatrixRooms` is pure (extend `TestPlanMatrixRooms`); `TestMatrixRoomsLifecycle` drives a fake homeserver.

- Room on the first live post or on a visitor's click (#2159), not after the lock date: `public_chat`, `world_readable`, no encryption, bot 100, org members' verified Matrix IDs 50. Post changed → `m.replace` edit; gone/expired/unverified → redaction.
- Click path: board button `POST /events/{id}/matrix` (dansal-web, per-IP limit) → socket `matrix-room` → `ensureMatrixRoom`, a synchronous createRoom by necessity (the redirect needs the room) — the one exception to "Matrix in a goroutine". Every room creation goes through `createMatrixRoom` under `mxCreateMu` (re-checks the table), so loop and click never make two rooms. `Event.MatrixChat` (single GET) = offer the button.
- Messages come from `mxPost`, which has no contact fields (email, Telegram, nickname) — keep it that way.
- At event end + `matrix_room_lock_days`: someone other than the bot ever joined → final message, `events_default` 50, join rule `invite`, out of the directory; else out of the directory, leave, forget (`removed`).
- Settings `matrix_event_rooms` / `matrix_room_lock_days` / `matrix_room_lang` live in config.yaml, set at runtime via the admin socket `matrix-set` (webmin notifications page) — not `site_settings`, which the API can't read. Texts: `mx_*` in `email_i18n.yaml`. `Event.MatrixRoomURL` only on the single-event GET, only for open rooms.

## FEDERATION.md (#2040)

`FEDERATION.md` (FEP-67ff) documents dansal's ActivityPub behaviour for external implementers. Any change to federation behaviour (actors, activities sent or handled, object shapes, signatures, limits, FEPs) must update it in the same commit. Regenerate its example JSON with the real builders (`buildCreateActivity`, `buildCreateEventActivity`, `buildNodeInfo` in a throwaway test) rather than editing it by hand.

## ActivityPub relay policy (#2010)

Outgoing: an org's events always go to its own followers; the relay `Announce` and the tag-follower `Create` are skipped when `organizations.relay_opt_out` is set (checked via `orgRelaySharing` in `cmd/dansal_web/relay_policy.go` — nothing is marked delivered, so opting back in catches up). Incoming event `Create`/`Announce`/`Update` go through `acceptsInboundEventsFrom`: dropped in `relay_mode: broadcast`, and in `bidirectional` only stored from accounts a local actor follows. Any new path that boosts or stores events must use these two helpers. Admin-facing description: docs/guides/ADMIN_GUIDE.md "ActivityPub relay".

## AP transport helpers (#2248–#2259)

`cmd/dansal_web/actor.go` / `httpsig.go` — use these, don't hand-set the headers:
- `negotiateAP(w, r)` instead of `isAPRequest(r)` on any URL serving both AP JSON and HTML: adds `Vary: Accept`.
- `discoveryHeaders(w, maxAge)` first thing in WebFinger/NodeInfo handlers: CORS `*` (errors too), optional Cache-Control.
- `writeAuthorizedFetchRequired(w, r, cfg, err)` for every authorized-fetch 401: adds `WWW-Authenticate`, keeps the greppable text.
- A new inbox route gets a `GET` twin → `inboxMethodNotAllowed` (405, `Allow: POST`), else `GET /` answers 404.
- Org actor images: `orgBannerForAP` (banner as `?format=jpeg`, `image/jpeg`); never declare a mediaType that isn't what the URL serves.
- `isAPRequest` parses Accept with q-values (#2252); don't add another Accept check. `foldActorSlug` = the one case-insensitive actor lookup (#2253).
- Venue names in public/AP texts: `Location.PublicName()` / `PublicLabel()` (short name, "Room — Building", town once; #2256); AP `Place` only via `apPlace`.
- Language of Notes/Event objects: `langMap` (`contentMap`/`nameMap`, instance language, #2257).

## Fediverse server directory and blocks (#2031)

`remote_instances` (web.db) is the directory of known servers (`instances.go`). `postToInbox` and `readInboxActivity` have no DB handle for this, so outcomes go through the in-memory `noteDelivery`/`noteHostSeen`/`noteHostKnown` and are flushed by `flushDeliveryStats`. `isHostBlocked`/`isURLBlocked` (cached, 30 s) is the single block check — inbox (403 after verification), `postToInbox` (`errHostBlocked`), the follower loop, the retry queue, outbox reads and the federated-event list/redirect all use it; a new inbound or outbound path must too. Webmin's `/fediverse` page only writes `blocked`/`blocked_reason` and `nodeinfo_fetched_at = 0`.

## Event hashtags and remote photos (#2034)

Every Note/Event carries `#<event_hashtag_prefix>_<short_code>` (`event_hashtag.go`, outside the topic-hashtag cap). `ap_remote_image.go` hands a followed actor's photo post with such a hashtag to the API (`remote-image` socket command → `event_remote_images`, pending until an admin approves). `Event.RemoteImageURL/Alt/Source` come from the newest approved row; they're absolute and remote — use `apEventImage` for AP attachments and never append `?w=`/`?format=`/`?thumb=` or prefix the domain. A local `image_url` always wins. Nothing is downloaded.

## ActivityPub reconciliation and Event objects (#2032, #2022)

- **Reconciliation** (`cmd/dansal_web/ap_reconcile.go`): every 5 min, the open `delivered` rows (org, relay 0, tags -1) are compared with the current events by `apContentHash` (Note text + image + Event object, timestamps excluded); changed → Update, gone/unpublished → Delete, other org → Move, over → closed. The decisions are pure (`planAPReconcile`, `planMissingEvent`) and table-tested. Any path that sends an event must also call `setDeliveredHash`, or the next run sends a duplicate Update.
- **Event vs Note per recipient** (`ap_event.go`): every push builds both forms and calls `deliverPair` / `deliverPairToFollowers`. `hostWantsEvent` checks `ap_event_hosts`, then `ap_event_software` against the cached NodeInfo (`remote_instances`). Never call `deliverActivityToInboxes` directly with an event Note. The Event object id is `/events/{id}/ap-event`; the Note keeps `/events/{id}`; the outbox stays Notes.

## Feed review mode and fediverse sources (#2026, #2024)

- `fetch_sources.publish_mode` (`auto`/`review`): `importSingleEvent` asks `sourcePublishesAtOnce`; `events.import_rejected` is sticky — the normal-path feed UPDATEs never touch `is_published` for `fetch_source_id > 0`, so neither a reject nor a manual unpublish is undone by a re-import. Only `publishEvent` clears `import_rejected`.
- Type `activitypub` is push-only: `skipScheduledFetch` keeps it out of fetch-all/bulk/run, `importFromSourceDispatch` returns `errActivityPubPushOnly`. dansal-web's inbox (`ap_source.go`) routes an activitypub source's activities to the API via the admin socket (`ap-sources`, `ap-ingest`, `ap-source-ensure`) instead of `federated_events`; the ingest goes through `importEntriesAfterCommit` + `importSingleEvent` like every feed — don't add a separate insert path. FEP-8a8e/Mobilizon mapping lives only in `apEventToIngest`. Redeliveries are deduplicated in the web DB's `processed_inbox_activities`. The outbox backfill/catch-up (#2025, `ap_outbox.go`) goes through the same `resolveAPSourceFrame`; outbox absence never unpublishes.
- Vanished events (#2028, `fetch_missing.go`): `importFromSource` calls `reconcileMissing` after a successful run; "delivered" = the IDs of the events the run returned (unchanged ones included), so any dedup tier counts. Decisions live in the pure `planMissing`; guards in `missingGuard`. A skipped check's reason reaches `last_result` through `missingNotes` in `recordFetchResult`.

## Location aliases

The `location_aliases` table (`location_id`, `alias`; replaced the old `locations.aliases` JSON column in #740) stores alternate names a location is known by in external feeds. Used in:
- **Auto-matching** during import (`adminImportEventsHandler` in `admin_import.go`): feed location name is looked up against DB location names and all their aliases
- **Persisting manual overrides** (`adminImportConfirmHandler`): when admin manually maps a feed location to a DB location, the feed name is automatically appended as a new alias so future imports auto-match
- **Merge** (`admin_locations.go`): dropped location names are preserved as aliases on the surviving location

## Index page data flow

`indexHandler` (`cmd/dansal_web/page_home.go`) fetches events **once** via `client.GetEvents` (up to 100 future published events) and passes the same slice to the template. The template renders three views from that single dataset:

- **Map**: `eventsGeoJSON` projects events to a compact JSON blob (only fields needed for map popups, short key names). Events without coordinates are excluded.
- **Weekly table** and **future list**: server-rendered `<li>` elements with `data-*` attributes; JS filters/arranges client-side.

The full `Event` struct (with all API fields) is never sent to the browser — `eventsGeoJSON` deliberately strips fields like `geohash`, `osm_id`, `notes_md`, `aliases`, `contact_*`, `series_id`, etc.

## SEO: canonical, titles, descriptions (#2226, #2227, #2230)

- Canonical = bare path (`tmplData`), never `?lang=` or a filter query; no `hreflang` alternates. Only `guideHandler` sets another canonical (a guide text in a non-default language). Don't reintroduce per-language canonicals: only the frame is translated.
- `<title>` comes from `TemplateData.DocTitle()` (drops ` — <site name>` past `titleSiteMaxLen`); event titles go through `eventPageTitle`/`shortEventTitle`.
- Page descriptions: build from page facts, then `padDescription(desc, facts…, strs.T("seo_tail_<type>"))` (`entity_seo.go`) so short ones reach `metaDescMinLen`; never print a zero count. Dance styles of a town/venue: `danceStyles` (upcoming first, past fallback); display names only via `danceDisplayName` (`dance_style_<slug>` i18n for shipped styles).
- Dance-style pages use `dances.slug` (API, set on create, kept on rename) and `event_count`/`upcoming_count` from `GET /api/v1/dances`.

## DansalClient (cmd/dansal_web/client*.go)

`DansalClient` proxies the REST API for the web frontend.

- Use `c.do(ctx, method, path, token, body, out, okStatus...)` for request + auth + status check + JSON decode in one call. Do **not** hand-roll `c.authed(...)` + status switch + `json.NewDecoder` blocks — the ~90 identical blocks were consolidated into `do`.
- GET helpers: `c.get` (public), `c.getWithTotal` (captures `X-Total-Count`), `c.getWithTotalAuthed` (Bearer + `X-Total-Count`). Don't build per-endpoint GET helpers.
- List caches (`cached`/`cachedSlice`/`cachedList`, #2426): one refresh per entry, stale served meanwhile; the fetch gets a detached ctx. Invalidate only with `entry.invalidate()` (bumps the version so a running refresh isn't stored), never by zeroing `fetchedAt`
- `do` maps `404`→`errNotFound`, `403`→`errForbidden`, `410`→`errExpired`; compare with `errors.Is`.
- Whole-table lists use `limit=1000` (the `apiListLimit` const). Raise the const rather than special-casing.
- Keep `CreateLocation` as its manual block — it maps `409` to `LocationConflictError` (checked via `errors.As`). Keep `c.authed` only for endpoints needing custom status handling.

## Images

- Stored as AVIF (default) or JPEG in `config.Server.ImagesDir`, one file per event: `{event_id}.avif`
- Resized at upload time to fit within `ImageXMax` × `ImageYMax` (default 1024×1024)
- Served directly via `http.ServeFile` in `getEventImage` — no per-request resizing or device adaptation
- `imgCache` is an in-memory set of event IDs with images, populated at startup from disk scan; avoids `os.Stat` per event in list responses
- For mobile-optimised serving, the right approach is `srcset` in templates + a `?w=` query param generating cached smaller variants — **not** User-Agent detection (breaks HTTP caching)

## Theme and language persistence

- **Theme**: stored in browser `localStorage` key `colorScheme` (`auto`/`dark`/`light`). Pure client-side — server never reads it. Instance-wide default can be set in `web.yaml` (`dark_mode: auto|light|dark`), which sets the initial `<html>` class server-side to avoid flash on load.
- **Language**: stored in cookie `dsw_lang` (1-year expiry, set server-side). Server reads it in `detectLang()` before rendering. Cannot use `localStorage` alone because Go templates are rendered server-side and need the language before the page is built. `Accept-Language` header could be used as a fallback default for new visitors.

## Responsive design

All mobile adaptation is CSS (`@media` queries) and JS — the server sends identical HTML to all clients. Never use User-Agent detection for layout decisions: it's unreliable and fragments the HTTP cache (`Vary: User-Agent` is very cache-unfriendly).

## style-src CSP migration (inline `style=` attributes — legacy, chip away over time)

`script-src` dropped `'unsafe-inline'` in #1141/#1147/#1149 (nonce + `'strict-dynamic'`), but `style-src` still carries `'unsafe-inline'` — Mozilla Observatory's only remaining ding on an otherwise A+/115 score. It's deliberately left as-is rather than tackled in one refactor: there are ~800 `style="..."` attribute occurrences across ~60 templates (vs. ~24 external `<script src>` tags + a handful of inline blocks for the script migration), and unlike `<script>`/`<style>` *elements*, a nonce cannot cover the `style=""` *attribute* at all — the only real fix is moving each one to a CSS class.

**Whenever a template edit touches an element's `style="..."` attribute anyway** (not as a dedicated cleanup pass, just opportunistically since you're already there), prefer converting it to a class in that template's `<style>` block (or a shared one in `base.html` if the rule is reusable) over leaving or extending the inline attribute. Don't go out of your way to grep for and batch-convert unrelated `style=` attributes elsewhere in the file — this is meant to shrink the count incrementally, not turn an unrelated change into a big diff. `<style>` blocks themselves already carry `nonce="{{$.Nonce}}"` (or should, if a template's `<style>` block predates that) — only the attribute form is the unresolved case.

Once the count is low enough to matter, dropping `'unsafe-inline'` from `style-src` becomes a normal discuss → issue → implement change per the Workflow above — no need to revisit this file for that; the section can be deleted once it's done.

## Navigation deep-links

Event and venue pages offer a "🧭 Navigate with…" `<details>` choice (#2033): the shared `nav-links` partial in `base.html`, fed by `navLinks(lat, lon, name)` (`templatefuncs_location.go`), which builds and escapes all four URLs — OpenStreetMap directions, Apple Maps, Google Maps (route) and `geo:lat,lon?q=lat,lon(name)` for Android apps (OsmAnd, Organic Maps). iOS doesn't handle `geo:`, hence the others. Plain links, nothing loaded from Apple/Google until clicked. No `target="_blank"` on `geo:` links — they open native apps, not browser tabs. `base.js` only reorders the list (Apple first on iOS/macOS, `geo:` first on Android); never decide server-side by User-Agent. Use the partial for any new navigate link rather than hand-writing URLs.

## Unsaved-changes guard pattern

Every Save button that edits stored data goes through the save gate in `static/base.js` (#2102): Save is enabled only while the state differs from the loaded/last-saved one **and** all `[required]` fields are filled; undoing a change disables it again.

- Plain forms: `<form data-save-gate>` (or `="create"` for a new record: required fields only). The gated button is `[data-save-btn]` (may sit outside the form via `form=""`), else the first submit button without `name`/`formaction`.
- Scripted: `dansalSaveGate(form, btn, {create, extraCheck, state})` — `state()` for JS editors without named fields (timetable, description); `gate.commit(sent)` after an in-page save. The event form uses it for clone mode's `extraCheck`.
- `_formDirty`, `_markDirty()` and the `beforeunload` guard are defined **only** in base.js — never redeclare them in a template. `_markDirty()` re-checks all gates; call it after a programmatic value change that fires no `input`/`change` event (chips adding/removing inputs and non-bubbling `change` events are already caught). `dansalSetValue(el, v)` = set + `_markDirty()`.
- Script writes (#2164): base.js re-checks every gate right after each `click`/`pointerup` (map clicks, marker drags, picker buttons), but a write that lands later — in a fetch/geocoder callback — needs its own `_markDirty()`/`dansalSetValue`. Don't call it from code that also runs on page load (it would flag an untouched page) — put it in the user-triggered path — unless the load-time fill is itself a change to save (the musician/org Wikidata ID lookup uses `dansalSetValue` on purpose).
- A page re-rendered with a visible `.form-error[role=alert]` counts as unsaved.
- `safeGoBack()` stays per page (page-specific fallback URL) and reads `_formDirty`. Room edit links check `_formDirty` too.
- Webmin has its own compact copy for `<form data-save-gate>` in its `base.html`.

## Required fields and refused fields (#2215, #2216, #2217)

- **Required marker**: every field that blocks Save/Send has `required` (or gets it from a script), and its label gets `*` + "required" for screen readers from `dansalRequiredMarks` in base.js (webmin: its own copy in `base.html`). Never write the asterisk in a template. The label must be findable: `label[for=id]` or a wrapping `<label>`; a single-field add row with no label gets an `aria-label` instead. Conditionally required fields: toggle `required`/`disabled` (or put them in a `data-disable-hidden` block) — the marker follows.
- **API refusals naming a field**: answer with `writeFieldError(w, field, code, msg, status)` (`cmd/dansal/errors.go`; codes `required`, `invalid`, `duplicate`, `reserved`; `field` = API property name), or return a `*fieldError` from shared code and map it with `writeFieldErr`. dansal-web carries it as `apiHTTPError.Field` → `SaveError.Field`; the `save-error-extra` partial (pass `"F" .ErrorField "C" .ErrorCode`) or a `<span hidden data-server-field="…" data-server-msg="…">` inside a public form makes base.js mark that input until it is edited. Inputs named differently from the API field: `data-field-map` on the form.

## Blocked-form reports and the fill indicator (#2220, #2221)

- A Send/Save press the shared checks refuse is reported by `dansalReportBlocked` (base.js) to `POST /api-internal/form-blocked`, which only logs (`form_blocked.go`). A new gated form (`data-save-gate`, `data-form-check`, a scripted `dansalSaveGate`) needs a name the endpoint accepts: `data-form-name` (or an id) listed in `blockedFormNames` — `TestBlockedFormNamesCoverTemplates` fails otherwise. A form editing a record behind a token sets `data-form-ref` to the record id. Never put field values in the report.
- The suggestion fill indicator's item list exists twice: `fillItems` (`fill_indicator.go`, admin side, plus organizer) and `SG_FILL_ITEMS` (`events_suggest.html`). Change both together; show it through the `fill-meter` partial.

## Form tokens on public pages (#2380)

Every page showing a guarded public form (`guardFormSubmit`) must have valid tokens. Either its data type implements `guardedFormData` (`formguard.go`): `tmplData` then fills `FormToken`/`GeoToken` on every render, error variants included, so handlers don't set them by hand; or, on high-traffic pages (event, board), the input is `value="" data-token-lazy` and base.js fetches the token on first use (`dansalFillFormToken`). `TestPublicFormPagesHaveTokens` renders each page: add a new one there.

## Parent-child locations (rooms / buildings)

Locations can have a parent via `parent_id`. A child (room) inherits empty address, coordinates, and parking from its parent at read time via `inheritLocationFields()` in `cmd/dansal/locations.go`. Rules:

- `locationsJSON` template func flattens top-level locations and their children using `"RoomName — BuildingName"` labels for disambiguation in dropdowns.
- The room picker on the event edit form is click-to-open (`onfocus="searchRooms('')"`).
- `adminLocationDashboardHandler` inherits parent org IDs for the "create event" button when a room has no direct org associations.
- On the location edit form, address/coordinates/parking fields are disabled for child locations (they inherit from parent).

## IndexNow / site_settings

Runtime config that must not require a service restart lives in the `site_settings` table in the web DB, read via `siteSettingsCache` (10 s TTL) in `cmd/dansal_web/sitecache.go`. The webmin UI (`cmd/dansal_webmin/`) writes to this table. Example: the IndexNow API key is stored here and served dynamically at `GET /{key}.txt` without a restart.

## Tags vocabulary

`tags` table: `slug TEXT PRIMARY KEY, name TEXT, category TEXT CHECK(category IN ('format','level','type')), emoji TEXT, home_group TEXT, color TEXT, sort_order INTEGER, synonyms TEXT (JSON), hashtags TEXT (JSON)`. `validateTags()` rejects unknown slugs.

The vocabulary itself is seed-derived (#1173), not hardcoded Go `INSERT` statements — `seedDefaultTags()` in `cmd/dansal/tags_seed.go` upserts it from `cmd/dansal/tags.yaml` (the embedded default: the balfolk vocabulary below) or, when `server.tags_file` is set in `config.yaml`, that file instead, on every startup. There's still no admin UI to create/edit a tag; a custom instance serving a different dance/event community ships its own `tags.yaml` at install time. Declaration order in the YAML becomes `sort_order`, which drives the home-page format-selector button order and (client-side) map-marker type priority — see `homeGroups()` in `cmd/dansal_web/templatefuncs_tags.go`. `emoji`/`home_group`/`color` are optional per tag: a non-empty `emoji` gives a tag a home-page button, grouped with other tags sharing the same `home_group` (defaults to the tag's own slug when unset) into one button — e.g. `bal-folk`+`fest-noz` collapse into one "Ball" button. A tag with no `emoji` (e.g. `open-air`, or any `level` tag) gets no home-page presence at all.

Two more optional per-tag fields (#1942, #1943), stored as JSON in `tags.synonyms` / `tags.hashtags` and served on `GET /api/v1/tags`: `synonyms: {lang: [...]}` (other spellings per i18n language, `en` is the fallback) and `hashtags: [...]` (extra fediverse hashtags, letters/digits/underscore only). On the web side read them only through `cmd/dansal_web/tag_vocab.go`: `GetTags` publishes the vocabulary to the `tagVocab` atomic so the ActivityPub builders (no client) can use it. `eventHashtags` derives `#BalFolk` from `bal-folk` (Mastodon rejects hyphens) plus the extra hashtags, deduplicated case-insensitively and capped. `siteKeywords(lang)` = synonyms of the first tag (vocabulary order) that has any — the "also known as" line on home/city pages, the `/cities` title, the WebSite `alternateName`; a custom vocabulary without synonyms gets none of these. Every tag's synonyms go into its events' JSON-LD `keywords`, and an OpenSearch term (`/?town=`) matching a tag spelling redirects to `/tags/{slug}` unless a real town has that name.

The shipped default (balfolk) vocabulary:
- `format`: `bal-folk`, `fest-noz`, `session`, `concert`, `festival`, `open-air`, `workshop`, `music-course`
- `type`: `dance-workshop`, `musician-workshop`
- `level`: `beginners`, `intermediate`, `advanced`

For this default vocabulary specifically, a tag's public display name goes through `tagI18nKeys` (`cmd/dansal_web/templatefuncs_tags.go`) first — translated across all 12 languages — before falling back to the DB `name` column; a custom instance's own tags have no `tagI18nKeys` entry and always use their `name` column as-is.

## has_* boolean fields (legacy — prefer tags)

`has_ball`, `has_workshop`, `has_festival` are legacy boolean columns on the `events` table that predate the tag system. The tag system is the authoritative source of truth. **Whenever a change touches any `has_*` field, switch that code path to use tags instead:**

- `has_ball` → `sliceContains(e.Tags, "bal-folk") || sliceContains(e.Tags, "fest-noz")`
- `has_workshop` → `sliceContains(e.Tags, "workshop") || sliceContains(e.Tags, "dance-workshop") || sliceContains(e.Tags, "musician-workshop") || sliceContains(e.Tags, "music-course")`
- `has_festival` → `sliceContains(e.Tags, "festival")`

Full removal of `has_*` from the API and DB is tracked in issue #871 (Layer 1: `dansal_web` display) and a future Layer 2 issue (API + DB + wp-dansal).

## ActivityPub HTTP signatures (httpsig.go)

`cmd/dansal_web/httpsig.go` implements two signature schemes side-by-side:

- **draft-cavage** (current, widely deployed): `Signature:` header, `keyId` param, pseudo-headers `(request-target)` / `host` / `date` / `digest`
- **RFC 9421** (#1115, implemented in #1432 — `httpsig_rfc9421.go`): `Signature-Input:` + `Signature:` headers, derived components `@method` / `@target-uri` / `@authority` / `@path` / `@request-target` / `@query`, body digest via `Content-Digest: sha-256=:<base64>:` (or sha-512), `created`/`expires` in the signature params; `rsa-v1_5-sha256` (what Mastodon uses; also the default when `alg` is absent) and `rsa-pss-sha512`. Inbox POSTs must cover `@method`, the target (`@target-uri`, or `@authority` + `@path`/`@request-target`) and `content-digest`; GETs the first two. Verification failures are returned as `rfc9421 (label=… alg=… components=[…]): …` so the log shows what a sender covered

**Rules for any future change to httpsig.go:**

1. **Detect scheme by header, not content.** RFC 9421 requests carry a `Signature-Input` header; draft-cavage requests do not. Route to the correct verification path on that basis — never try to parse both formats with the same code.

2. **Keep `verifyInboxRequest` and `verifyGETRequest` as the single entry points.** When RFC 9421 is added, add the detection + dispatch inside those two functions. Do not add a third top-level verify function — callers (`readInboxActivity`, `requireAPSignature`, `requireAPSignatureErr`) must not need to change.

3. **`fetchActorPublicKey` is scheme-agnostic.** Both schemes use the same `keyId`/key-URL lookup and the same `pubKeyCache`. Do not fork key fetching per scheme.

4. **Negative caches apply to both schemes:** 404/410 (`errActorGone`, `negCacheTTL`) and, since #1432, 401/403 to our signed key fetch (`denied`, `deniedCacheTTL` = 1 h). A gone or refusing actor is so regardless of which signature scheme the remote used. Key fetches are capped at `keyFetchTimeout` (5 s) because the sender is waiting on our inbox answer. Failures are typed: `errActorGone` (410) → `readInboxActivity` processes a self-`Delete`; `errKeyRefused` (401/403/404, incl. the denied cache) → a self-`Delete` is acked 202 but **not** processed (#1662, unverified). Keep both error messages unchanged — log analysis greps them.

5. **`VerifyRequest` is draft-cavage only;** RFC 9421 goes through the separate `VerifyRequestRFC9421(r, pubKeyPEM, sigInput, sigBytes string) error`. The signing-base construction is fundamentally different (`\n`-joined `"name": value` lines ending in `"@signature-params"`, not a joining of header values). The structured-field parser (`parseSFDictionary`) keeps each member's raw text, because the `@signature-params` line must reproduce the sender's serialization byte for byte.

6. **`Content-Digest` vs `Digest`.** RFC 9421 uses `Content-Digest: sha-256=:<base64>:` (note the colons around the base64, and a different header name). Draft-cavage uses `Digest: SHA-256=<base64>`. Do not conflate them — check each only on its own path.

7. **Key ↔ actor binding (#2008), both schemes:** an inbox signature authenticates the activity's `actor` only when the `keyId` is on the actor's origin (`checkKeyOnActorOrigin`, checked before the key fetch) *and* the key document's `owner` is the actor. The owner field alone proves nothing — any server can publish a key claiming any owner. The 410 gone-actor self-Delete shortcut additionally requires `isActorOwnKey` (keyId = actor URL + `#frag` or `/sub-path`). Linked Data Signatures and FEP-8b32 integrity proofs are not verified and never count as authentication (#2009: nothing is forwarded, so proofs only survive verbatim inside a stored Event object's `raw_json`); the auth model is documented above `checkKeyOnActorOrigin` in `httpsig.go`.

8. **Authorized fetch (`requireAPSignature`) covers both schemes** — `verifyGETRequest` dispatches like `verifyInboxRequest`, so the call sites didn't change.

Not every Mastodon sends both schemes: newer versions (actor URLs like `/ap/users/…`) delivered RFC 9421 only, which showed up as ~100 `missing keyId in Signature header` rejects a day until #1432. Outgoing requests (deliveries in `SignRequest`, sender-key fetches in `SignGETRequest`, signed with the relay actor key) still use draft-cavage, which every major implementation accepts.
