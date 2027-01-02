---
name: db-migration
description: Change a dansal SQLite schema or its queries — API calendar.db (cmd/dansal/migrate.go migrateDB, schema_tables.go createTables) and dansal-web's web.db (bottom section): new column, table, index, widening a CHECK(col IN (...)) enum via table rebuild, data backfill, plus table/index/query design rules and DSN settings. Use for any CREATE/ALTER TABLE, index, connection setting, slow query, or anything that must run on existing prod DBs.
---

# Schema changes (calendar.db)

FILES: `cmd/dansal/migrate.go` — `migrateDB()` (upgrades existing DBs; CLAUDE.md calls it runMigrations — wrong name) and `createTables()` in `schema_tables.go` (fresh installs; ends with a catch-all that pre-marks every version). Tests: `smoke_migration_test.go`, `smoke_migration_orphan_chk_test.go`. Package var `db *sql.DB` is swapped in tests.

## Design rules (new tables, columns, indexes, queries; measured #2430, #2431)
TABLE
- `id INTEGER PRIMARY KEY AUTOINCREMENT` when the ID is public, federated or stored elsewhere (never reused); join table: `PRIMARY KEY (a_id, b_id)`, no id, `WITHOUT ROWID` ok.
- New tables: `STRICT` (types only INTEGER/REAL/TEXT/BLOB/ANY, so no DATETIME/BOOLEAN). Don't rebuild old tables for it.
- Times: INTEGER unix seconds (`*_at`); no new `DATETIME`/`CURRENT_TIMESTAMP` columns (legacy `created_at` is text; don't mix in comparisons). Flags: `INTEGER NOT NULL DEFAULT 0`. Text: `NOT NULL DEFAULT ''` unless NULL means something. Small fixed enum: CHECK (widening = Shape C); open vocabulary: validate in Go.
- Every `*_id`: `REFERENCES … ON DELETE CASCADE|SET NULL`. If impossible (other DB, polymorphic, row must outlive the parent), say why in a DDL comment and delete explicitly.
- `events` has 66 columns: a group of optional fields → own table keyed by event_id, not more columns.
- Bearer tokens (link/session/API): store `sha256Hex(token)`, UNIQUE, look up by hash, never raw; add the column to `hashedTokenColumns` (`token_hash.go`) (#2432).
- Who edited/sent a row (`updated_by`, `changed_by`, e-mail): only for signed-in callers, via `hidePeople` (#2437).
- Personal data: cover `dansal_admin` export-user / export-user-by-email + erasure; secrets also in the stripped backup (#2428).
- Growing table (logs, caches, inbox, tokens): retention from day one — API `startTokenCleanup`/`sweepRetentionData`, web.db `startDataRetentionSweep` (`db.go`).
- Table feeds a list payload → add to `versionedTables` (`list_etag.go`) and to that list's `checkListETag` tables, else clients keep stale 304s (#2421).
INDEX
- One per WHERE/JOIN/ORDER BY that needs it; equality columns first, then range/sort. Needed too: child column of an FK whose parent is deleted often (else every parent delete scans the child).
- None on the leading column(s) of a PK, UNIQUE or longer index (redundant).
- Mostly NULL/0 column → partial index; used only if the query's WHERE implies its condition.
- Case-insensitive lookup: `COLLATE NOCASE` in index AND query; `LOWER(x)=LOWER(?)` never uses a plain index.
QUERY
- No joined `(SELECT … GROUP BY …)` over a whole table in `eventListSelect` or other per-row reads: it is materialized for all rows even for one event (12 ms vs 0.3 ms). Use a correlated scalar subquery on an indexed key, or a second batch query by IDs (`attachMusiciansToEvents`).
- Column bare on one side: `start_time > ?-w AND start_time < ?+w`, not `ABS(start_time-?) < w`.
- No query per row in a loop (N+1); no query while a `rows` of the same pool is open (#2295).
- Several writes, or a read a write depends on: `inTx` (`dbhelpers.go`), every read inside through `tx` (the API's `db.Begin` takes the write lock; a read through `db` sees the old state). FK error → `isForeignKeyErr` → 400.
- Transactions: short, no network/mail inside; web.db read-then-write needs BEGIN IMMEDIATE (#2429).
- Check new/changed hot queries on seeded data (20k events incl. join tables) after `ANALYZE`: `EXPLAIN QUERY PLAN` without unexpected `SCAN <big table>`, `MATERIALIZE`; benchmark in `bench_test.go`.
DSN
- go-sqlite3 silently ignores unknown `_params` (`_mmap_size`, `_temp_store` do nothing): read the PRAGMA back in a test. Keep settings equal in all binaries (#2429).

## Shape A — new column (versioned block + safety net)
```go
// vN: <what/why> (#issue)
migrate(N, func(tx *sql.Tx) error {
    if err := addColumn(tx, "t", "c TYPE NOT NULL DEFAULT v"); err != nil { return err }
    return execAll(tx, "UPDATE t SET c=… WHERE …") // backfill, if any
})
// safety net: createTables may have pre-marked N on an old DB
if err := addColumn(db, "t", "c TYPE NOT NULL DEFAULT v"); err != nil { logging.Errorf("migration N: %v", err) }
db.Exec("CREATE INDEX IF NOT EXISTS idx_t_c ON t(c)") // indexes HERE, never in the version block
```
`migrate` (#2415): one tx, marks N only on success, else logs and retries at the next start → steps idempotent, everything through `tx`. `addColumn`/`hasColumn`/`execAll`: `dbhelpers.go`. Table rebuilds (Shape C) can't run in it.
+ add column to `createTables()` CREATE TABLE + `INSERT OR IGNORE INTO schema_migrations(version) VALUES(N)` in its catch-all.

RULES
- Next N = highest number in any `applied(N)` / `migrate(N, …)` + 1. NEVER edit an existing block (already applied on prod → never reruns).
- New code never uses `if !applied(N) {…; mark(N)}` (marks after errors too); the old blocks that do only add columns/tables.
- A backfill over user data must not fail on one bad row (`json_valid`, existing parent), else it is retried forever.
- Duplicate CREATE INDEX errors → always `IF NOT EXISTS`.
- Index on an existing column only: own version block with `CREATE INDEX IF NOT EXISTS`, no pragma check; also in createTables.

## Shape B — new table
`migrate(N, …execAll(tx, xSchema))` + safety net checking `sqlite_master WHERE type='table' AND name='x'` → `db.Exec(xSchema)`, indexes in the safety net. Keep DDL in one const (`ownerMediaSchema` pattern); createTables carries its own copy — change both. Keep a permanent test modelled on `TestSmokeMigrationOwnerMedia` (fresh → drop table+version row → remigrate → drop table, version kept → remigrate → idempotent).
- Polymorphic owner tables (`owner_type`,`owner_id`, e.g. owner_media) have NO FK: every owner delete path must delete rows explicitly (collect child ids, e.g. rooms, BEFORE deleting), every merge path must fold/drop them; test each.

## Shape C — widen CHECK(col IN (...)) (table rebuild, no version number)
Copy the NEWEST reference (`migrateFetchSourcesJcalType`), not older ones.
```go
func migrateXNewValue() {
    var schema string
    db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='x'").Scan(&schema)
    if strings.Contains(schema, "'newval'") { return }
    if err := rebuildTable("x_chk", []string{
        `CREATE TABLE x_chk (... CHECK(col IN (..., 'newval')) ...)`,
        `INSERT INTO x_chk (<every current column>) SELECT <same> FROM x`,
        `DROP TABLE x`,
        `ALTER TABLE x_chk RENAME TO x`,
    }); err != nil { log.Printf("migrateXNewValue: %v", err); return }
    // recreate indexes (DROP TABLE loses them)
}
```
- MUST use `rebuildTable` (#1419): drops leftover shadow, one tx on a dedicated conn, foreign_keys toggled outside the tx. Loose statements → leftover `x_chk` → every startup fails "x_chk already exists".
- Call unconditionally from migrateDB; widen the CHECK in createTables too (fresh install then returns early).
- INSERT…SELECT must list every column existing at that point (incl. ones added by earlier widenings/ALTERs) or data is silently dropped.
- If the rebuild adds a column: add a pragma safety net after the call; carry existing values (`COALESCE(col,0)`).
- Test: hand-create the table with the OLD check and ALL real columns; assert new value rejected before, accepted after `migrateDB()` (`TestSmokeMigrationFetchSourcesJcalType`). Orphan/rollback refs: `TestSmokeMigrationOrphanedChkTable`, `TestRebuildTableRollsBack`.
- Don't hard-code the column list of a table that later migrations keep changing: `migrateLocationsEnumChecks` (#2378) derives the shadow from the live CREATE TABLE via `rewriteColumnDefs` + `tableColumnNames` and recreates the table's indexes/triggers in the same tx. Dropping a plain column: `ALTER TABLE … DROP COLUMN`, not a rebuild.
- An obsolete column must also lose its safety net, or every start re-adds it (#2378: `locations.aliases`).

## Verify (always before commit)
Throwaway `cmd/dansal/zz_smoke_test.go` (delete after unless risky):
```go
func TestSmokeMigration(t *testing.T) {
    conn, err := sql.Open("sqlite3", ":memory:"); if err != nil { t.Fatal(err) }
    old := db; db = conn; t.Cleanup(func() { db = old })
    if err := createTables(); err != nil { t.Fatal(err) }
    migrateDB(); migrateDB() // twice = idempotent
    var n int
    conn.QueryRow("SELECT COUNT(*) FROM pragma_table_info('t') WHERE name='c'").Scan(&n)
    if n == 0 { t.Fatal("missing") }
}
```
Real data: copy `/var/lib/dansal/<i>/calendar.db` (sudo cp) to scratchpad, point the test at the copy. Never write the live file.

## has_* columns
Never add `has_*`; touching existing ones → switch that path to tags (mapping in CLAUDE.md). Backfill pattern: `INSERT OR IGNORE INTO event_tags (event_id, tag) SELECT id,'bal-folk' FROM events WHERE has_ball=1`.

## web.db (dansal_web, /var/lib/dansal-web/<i>/web.db; `db_path` in web.yaml)
- Schema + migrations: `initDB` in `cmd/dansal_web/db.go` — base CREATE TABLEs, then `if !migrationApplied(db, N) {…; INSERT OR IGNORE INTO schema_migrations VALUES (N)}`; next N = highest there + 1, own numbering. Design rules above apply.
- Packages with their own schema (e.g. `places.EnsureSchema`) must be called at dansal-web startup, not only from webmin/admin paths — else the table is missing after deploy (#1476: `no such table: postcodes`).
- webmin writes web.db too (`openWebDB`): a table it needs must exist before webmin's first use.
- No FKs across databases (#737): event/org IDs from calendar.db are cleaned up by the app.
