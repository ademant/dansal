package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/ademant/dansal/internal/bg"
	"github.com/ademant/dansal/internal/logging"
	"github.com/ademant/dansal/internal/sqlitedb"

	_ "github.com/mattn/go-sqlite3"

	"github.com/ademant/dansal/internal/places"
)

func migrationApplied(db *sql.DB, version int) bool {
	var n int
	db.QueryRow("SELECT COUNT(*) FROM schema_migrations WHERE version=?", version).Scan(&n)
	return n > 0
}

func initDB(path string) *sql.DB {
	// #2429: shared settings; adds _txlock=immediate (read-then-write
	// transactions wait instead of failing with "database is locked").
	db, err := sqlitedb.Open(path, sqlitedb.Options{MaxOpen: 4, MaxIdle: 2})
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	// #737: actors.org_id, followers.org_id, delivered.event_id/org_id, and
	// event_templates.org_id all reference IDs in calendar.db (the dansal API DB).
	// SQLite cannot enforce cross-database foreign keys, so referential integrity
	// here is application-enforced: dansal_web deletes/updates these rows via
	// API-triggered hooks (org delete, event delete) rather than ON DELETE CASCADE.
	// This is intentional — coupling both DBs into one file would prevent
	// independent scaling and per-instance isolation. The blast radius of an orphaned
	// row is bounded: a missing org_id causes a missed ActivityPub delivery, not
	// data corruption. No known incidents have occurred from this pattern.
	if _, err := db.Exec(`
CREATE TABLE IF NOT EXISTS actors (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    org_id INTEGER UNIQUE NOT NULL,
    org_slug TEXT UNIQUE NOT NULL,
    public_key_pem TEXT NOT NULL,
    private_key_pem TEXT NOT NULL,
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE IF NOT EXISTS followers (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    org_id INTEGER NOT NULL,
    actor_uri TEXT NOT NULL,
    inbox_url TEXT NOT NULL,
    fail_count INTEGER NOT NULL DEFAULT 0,
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(org_id, actor_uri)
);
CREATE TABLE IF NOT EXISTS delivered (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    event_id INTEGER NOT NULL,
    org_id INTEGER NOT NULL,
    delivered_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    transferred_to INTEGER,
    transferred_at DATETIME,
    is_update INTEGER DEFAULT 0,
    UNIQUE(event_id, org_id)
);
CREATE TABLE IF NOT EXISTS follows (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    actor_id INTEGER NOT NULL,
    followee_ap_id TEXT NOT NULL,
    followee_inbox TEXT NOT NULL,
    follow_activity_id TEXT NOT NULL,
    state TEXT NOT NULL DEFAULT 'pending',
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(actor_id, followee_ap_id)
);
CREATE TABLE IF NOT EXISTS federated_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    ap_id TEXT UNIQUE NOT NULL,
    actor_id TEXT NOT NULL,
    name TEXT,
    start_time TEXT,
    end_time TEXT,
    url TEXT,
    location_name TEXT,
    description TEXT,
    image_url TEXT,
    tags TEXT,
    raw_json TEXT,
    received_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS site_settings (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS event_templates (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id INTEGER NOT NULL,
    org_id INTEGER,
    musician_id INTEGER,
    instructor_id INTEGER,
    name TEXT NOT NULL,
    data TEXT NOT NULL DEFAULT '{}',
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_event_templates_name ON event_templates(user_id, name);
CREATE TABLE IF NOT EXISTS template_pins (
    user_id INTEGER NOT NULL,
    template_id INTEGER NOT NULL,
    PRIMARY KEY (user_id, template_id)
);
CREATE TABLE IF NOT EXISTS delivery_failures (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    activity_id TEXT NOT NULL,
    org_id INTEGER NOT NULL,
    inbox_url TEXT NOT NULL,
    activity_json TEXT NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 1,
    last_error TEXT,
    next_attempt_at INTEGER NOT NULL,
    UNIQUE(activity_id, org_id, inbox_url)
);
CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY);
-- #1462: text-keyed forwarding table for org public URLs (/org/{slug}).
-- entity_redirects (dansal API DB) is integer-ID-only and doesn't fit --
-- slugs are a web-layer-only concept (effectiveSlug(), computed from this
-- DB's own actors.org_slug), so this lives here instead of as a round-trip
-- to the API. new_slug='' is the tombstone sentinel (410); non-empty is a
-- 301 target, chain-walked by resolveOrgSlugRedirect.
CREATE TABLE IF NOT EXISTS org_slug_redirects (
    old_slug TEXT PRIMARY KEY,
    new_slug TEXT NOT NULL DEFAULT '',
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP
);
`); err != nil {
		log.Fatalf("init db schema: %v", err)
	}

	// Migration v1: add description/image_url/tags to federated_events and
	// transfer/update tracking columns to delivered.
	if !migrationApplied(db, 1) {
		db.Exec("ALTER TABLE federated_events ADD COLUMN description TEXT")
		db.Exec("ALTER TABLE federated_events ADD COLUMN image_url TEXT")
		db.Exec("ALTER TABLE federated_events ADD COLUMN tags TEXT")
		db.Exec("ALTER TABLE delivered ADD COLUMN transferred_to INTEGER")
		db.Exec("ALTER TABLE delivered ADD COLUMN transferred_at DATETIME")
		db.Exec("ALTER TABLE delivered ADD COLUMN is_update INTEGER DEFAULT 0")
		db.Exec("INSERT OR IGNORE INTO schema_migrations VALUES (1)")
	}
	// Safety net: ensure the v1 columns exist even if the migration was
	// pre-marked or only partially applied.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('federated_events') WHERE name='description'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE federated_events ADD COLUMN description TEXT")
		}
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('federated_events') WHERE name='image_url'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE federated_events ADD COLUMN image_url TEXT")
		}
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('federated_events') WHERE name='tags'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE federated_events ADD COLUMN tags TEXT")
		}
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('delivered') WHERE name='transferred_to'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE delivered ADD COLUMN transferred_to INTEGER")
		}
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('delivered') WHERE name='transferred_at'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE delivered ADD COLUMN transferred_at DATETIME")
		}
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('delivered') WHERE name='is_update'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE delivered ADD COLUMN is_update INTEGER DEFAULT 0")
		}
	}

	// Migration v2: city alias table for folkdance.page enrichment
	if !migrationApplied(db, 2) {
		db.Exec(`CREATE TABLE IF NOT EXISTS city_aliases (
			id        INTEGER PRIMARY KEY AUTOINCREMENT,
			alias     TEXT    NOT NULL COLLATE NOCASE,
			canonical TEXT    NOT NULL,
			UNIQUE(alias)
		)`)
		// Pre-seed common English↔German (and a few other European) pairs.
		seeds := [][2]string{
			{"Cologne", "Köln"},
			{"Munich", "München"},
			{"Nuremberg", "Nürnberg"},
			{"Vienna", "Wien"},
			{"Ghent", "Gent"},
			{"Bruges", "Brugge"},
			{"Brussels", "Bruxelles"},
			{"Antwerp", "Antwerpen"},
			{"The Hague", "Den Haag"},
			{"Gothenburg", "Göteborg"},
			{"Zurich", "Zürich"},
			{"Berne", "Bern"},
			{"Basle", "Basel"},
			{"Freiburg", "Freiburg im Breisgau"},
		}
		for _, s := range seeds {
			db.Exec("INSERT OR IGNORE INTO city_aliases(alias, canonical) VALUES(?,?)", s[0], s[1])
		}
		db.Exec("INSERT OR IGNORE INTO schema_migrations VALUES (2)")
	}
	// Safety net: ensure the table exists even if v2 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='city_aliases'").Scan(&n)
		if n == 0 {
			db.Exec(`CREATE TABLE IF NOT EXISTS city_aliases (
				id        INTEGER PRIMARY KEY AUTOINCREMENT,
				alias     TEXT    NOT NULL COLLATE NOCASE,
				canonical TEXT    NOT NULL,
				UNIQUE(alias)
			)`)
		}
	}

	// Migration v3: event_templates.musician_id/instructor_id — let a preset
	// be owned directly by a musician or instructor instead of only an org,
	// mirroring event_series.musician_id/instructor_id in calendar.db.
	if !migrationApplied(db, 3) {
		db.Exec("ALTER TABLE event_templates ADD COLUMN musician_id INTEGER")
		db.Exec("ALTER TABLE event_templates ADD COLUMN instructor_id INTEGER")
		db.Exec("INSERT OR IGNORE INTO schema_migrations VALUES (3)")
	}
	// Safety net: ensure the columns exist even if v3 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('event_templates') WHERE name='musician_id'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE event_templates ADD COLUMN musician_id INTEGER")
		}
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('event_templates') WHERE name='instructor_id'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE event_templates ADD COLUMN instructor_id INTEGER")
		}
	}

	// Migration v4: tag_followers — tracks remote actors that follow a tag
	// collection via ActivityPub Follow. Accepts are signed by the relay actor.
	if !migrationApplied(db, 4) {
		db.Exec(`CREATE TABLE IF NOT EXISTS tag_followers (
			id                 INTEGER PRIMARY KEY AUTOINCREMENT,
			tag_slug           TEXT    NOT NULL,
			actor_uri          TEXT    NOT NULL,
			inbox_url          TEXT    NOT NULL,
			follow_activity_id TEXT    NOT NULL DEFAULT '',
			created_at         DATETIME DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(tag_slug, actor_uri)
		)`)
		db.Exec("INSERT OR IGNORE INTO schema_migrations VALUES (4)")
	}
	// Safety net: ensure the table exists even if v4 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='tag_followers'").Scan(&n)
		if n == 0 {
			db.Exec(`CREATE TABLE IF NOT EXISTS tag_followers (
				id                 INTEGER PRIMARY KEY AUTOINCREMENT,
				tag_slug           TEXT    NOT NULL,
				actor_uri          TEXT    NOT NULL,
				inbox_url          TEXT    NOT NULL,
				follow_activity_id TEXT    NOT NULL DEFAULT '',
				created_at         DATETIME DEFAULT CURRENT_TIMESTAMP,
				UNIQUE(tag_slug, actor_uri)
			)`)
		}
	}

	// Migration v5: geocode_cache — caches Nominatim city lookups for the
	// /search page's online city fallback (#977), so repeated/popular queries
	// don't re-hit Nominatim and every visitor benefits from earlier lookups.
	if !migrationApplied(db, 5) {
		db.Exec(`CREATE TABLE IF NOT EXISTS geocode_cache (
			query        TEXT    PRIMARY KEY COLLATE NOCASE,
			results_json TEXT    NOT NULL,
			fetched_at   INTEGER NOT NULL
		)`)
		db.Exec("INSERT OR IGNORE INTO schema_migrations VALUES (5)")
	}
	// Safety net: ensure the table exists even if v5 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='geocode_cache'").Scan(&n)
		if n == 0 {
			db.Exec(`CREATE TABLE IF NOT EXISTS geocode_cache (
				query        TEXT    PRIMARY KEY COLLATE NOCASE,
				results_json TEXT    NOT NULL,
				fetched_at   INTEGER NOT NULL
			)`)
		}
	}

	// Migration v6: country_aliases/region_aliases — normalize free-text
	// country/region name variants ("Germany"/"Deutschland"/"de") to one
	// canonical display string, extending the city_aliases concept (#1284,
	// follow-up to #1282). Seeded from the #214 migration's hardcoded
	// country/country_code variant list (cmd/dansal/main.go), since that's
	// the only prior evidence of which spellings actually occur in the wild.
	// region_aliases starts empty — #214 never covered regions.
	if !migrationApplied(db, 6) {
		db.Exec(`CREATE TABLE IF NOT EXISTS country_aliases (
			id        INTEGER PRIMARY KEY AUTOINCREMENT,
			alias     TEXT    NOT NULL COLLATE NOCASE,
			canonical TEXT    NOT NULL,
			UNIQUE(alias)
		)`)
		db.Exec(`CREATE TABLE IF NOT EXISTS region_aliases (
			id           INTEGER PRIMARY KEY AUTOINCREMENT,
			country_code TEXT    NOT NULL,
			alias        TEXT    NOT NULL COLLATE NOCASE,
			canonical    TEXT    NOT NULL,
			UNIQUE(country_code, alias)
		)`)
		for _, s := range countryAliasSeeds {
			db.Exec("INSERT OR IGNORE INTO country_aliases(alias, canonical) VALUES(?,?)", s[0], s[1])
		}
		db.Exec("INSERT OR IGNORE INTO schema_migrations VALUES (6)")
	}
	// Safety net: ensure both tables exist even if v6 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='country_aliases'").Scan(&n)
		if n == 0 {
			db.Exec(`CREATE TABLE IF NOT EXISTS country_aliases (
				id        INTEGER PRIMARY KEY AUTOINCREMENT,
				alias     TEXT    NOT NULL COLLATE NOCASE,
				canonical TEXT    NOT NULL,
				UNIQUE(alias)
			)`)
		}
		db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='region_aliases'").Scan(&n)
		if n == 0 {
			db.Exec(`CREATE TABLE IF NOT EXISTS region_aliases (
				id           INTEGER PRIMARY KEY AUTOINCREMENT,
				country_code TEXT    NOT NULL,
				alias        TEXT    NOT NULL COLLATE NOCASE,
				canonical    TEXT    NOT NULL,
				UNIQUE(country_code, alias)
			)`)
		}
	}

	// Migration v7: places/places_import — GeoNames place names for the
	// /search city type-ahead (#1429), imported by dansal-webmin.
	if !migrationApplied(db, 7) {
		db.Exec(places.Schema)
		db.Exec("INSERT OR IGNORE INTO schema_migrations VALUES (7)")
	}
	// Safety net (#1476): places.EnsureSchema is idempotent, and — unlike the
	// plain CREATE TABLE IF NOT EXISTS above — also adds the postcode_count
	// column (#1459) on a web.db where the places_import table already
	// existed before that column joined the schema. dansal-web previously
	// never called this on its own (only dansal-webmin did, from the
	// site-config page or an import), so a fresh deploy's web.db had no
	// postcodes table/column until an admin happened to open or save that
	// page — postcode search failed with "no such table: postcodes" until
	// then. Runs on every startup, independent of webmin.
	if err := places.EnsureSchema(db); err != nil {
		logging.Errorf("places: ensure schema: %v", err)
	}

	// Migration v8 (#1490, compliance G12): followers.fail_count — counts
	// consecutive times a follower's inbox exhausted all delivery retries
	// (maxDeliveryAttempts in delivery.go), so retryFailedDeliveries can
	// remove followers whose inbox has been dead for cfg.FollowerMaxFailures
	// give-up cycles instead of retaining their actor_uri/inbox_url forever.
	if !migrationApplied(db, 8) {
		db.Exec("ALTER TABLE followers ADD COLUMN fail_count INTEGER NOT NULL DEFAULT 0")
		db.Exec("INSERT OR IGNORE INTO schema_migrations VALUES (8)")
	}
	// Safety net: ensure the column exists even if v8 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('followers') WHERE name='fail_count'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE followers ADD COLUMN fail_count INTEGER NOT NULL DEFAULT 0")
		}
	}

	// Migration v9 (#1549): geocode_reverse_cache — caches successful Nominatim
	// reverse-geocoding responses keyed by coordinates rounded to 4 decimals
	// (~11 m) and the accept-language value, since that changes display_name.
	// Expired rows are simply re-fetched on demand; no sweeper.
	if !migrationApplied(db, 9) {
		db.Exec(`CREATE TABLE IF NOT EXISTS geocode_reverse_cache (
			lat_key    TEXT    NOT NULL,
			lon_key    TEXT    NOT NULL,
			lang       TEXT    NOT NULL,
			body       BLOB    NOT NULL,
			fetched_at INTEGER NOT NULL,
			PRIMARY KEY (lat_key, lon_key, lang)
		)`)
		db.Exec("INSERT OR IGNORE INTO schema_migrations VALUES (9)")
	}
	// Safety net: ensure the table exists even if v9 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='geocode_reverse_cache'").Scan(&n)
		if n == 0 {
			db.Exec(`CREATE TABLE IF NOT EXISTS geocode_reverse_cache (
				lat_key    TEXT    NOT NULL,
				lon_key    TEXT    NOT NULL,
				lang       TEXT    NOT NULL,
				body       BLOB    NOT NULL,
				fetched_at INTEGER NOT NULL,
				PRIMARY KEY (lat_key, lon_key, lang)
			)`)
		}
	}

	// Migration v10 (#1554): watchlists — a server copy of a visitor's watchlist,
	// identified by a random key the browser holds. Only hashes are stored: the
	// browser UUID (uuid_hash) and the key (key_hash). Rows expire after the
	// webmin-configured retention (see sweepWatchlists).
	if !migrationApplied(db, 10) {
		db.Exec(`CREATE TABLE IF NOT EXISTS watchlists (
			uuid_hash  TEXT    PRIMARY KEY,
			key_hash   TEXT    NOT NULL UNIQUE,
			ids_json   TEXT    NOT NULL,
			updated_at INTEGER NOT NULL
		)`)
		db.Exec("INSERT OR IGNORE INTO schema_migrations VALUES (10)")
	}
	// Safety net: ensure the table exists even if v10 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='watchlists'").Scan(&n)
		if n == 0 {
			db.Exec(`CREATE TABLE IF NOT EXISTS watchlists (
				uuid_hash  TEXT    PRIMARY KEY,
				key_hash   TEXT    NOT NULL UNIQUE,
				ids_json   TEXT    NOT NULL,
				updated_at INTEGER NOT NULL
			)`)
		}
	}

	// Migration v11 (#1950): delivery_stats — outbound AP delivery counts per
	// UTC day, target host, activity type and outcome (2xx/3xx/4xx/5xx/
	// timeout/error/gave-up). Pruned after 30 days by flushDeliveryStats;
	// read by webmin's Fediverse section.
	if !migrationApplied(db, 11) {
		db.Exec(`CREATE TABLE IF NOT EXISTS delivery_stats (
			day           TEXT    NOT NULL,
			host          TEXT    NOT NULL,
			activity_type TEXT    NOT NULL,
			outcome       TEXT    NOT NULL,
			count         INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (day, host, activity_type, outcome)
		)`)
		db.Exec("INSERT OR IGNORE INTO schema_migrations VALUES (11)")
	}
	// Migration v12 (#2032): delivered.content_hash — the hash of what a
	// delivered event looked like when last sent (NULL = not yet recorded,
	// adopted without sending) — and delivered.closed — the row is no
	// longer reconciled (Delete sent, or the event is over).
	if !migrationApplied(db, 12) {
		db.Exec("ALTER TABLE delivered ADD COLUMN content_hash TEXT")
		db.Exec("ALTER TABLE delivered ADD COLUMN closed INTEGER NOT NULL DEFAULT 0")
		db.Exec("INSERT OR IGNORE INTO schema_migrations VALUES (12)")
	}
	// Safety net: ensure both columns exist even if v12 was pre-marked.
	for col, ddl := range map[string]string{
		"content_hash": "ALTER TABLE delivered ADD COLUMN content_hash TEXT",
		"closed":       "ALTER TABLE delivered ADD COLUMN closed INTEGER NOT NULL DEFAULT 0",
	} {
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('delivered') WHERE name=?", col).Scan(&n)
		if n == 0 {
			db.Exec(ddl)
		}
	}

	// Safety net: ensure the table exists even if v11 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='delivery_stats'").Scan(&n)
		if n == 0 {
			db.Exec(`CREATE TABLE IF NOT EXISTS delivery_stats (
			day           TEXT    NOT NULL,
			host          TEXT    NOT NULL,
			activity_type TEXT    NOT NULL,
			outcome       TEXT    NOT NULL,
			count         INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (day, host, activity_type, outcome)
		)`)
		}
	}

	// Migration v13 (#2022): remote_instances — one row per fediverse
	// host, with the server software NodeInfo reported (cached 24 h, a
	// failed lookup 1 h). Decides Event vs Note per recipient; #2031 adds
	// the directory columns.
	if !migrationApplied(db, 13) {
		db.Exec(`CREATE TABLE IF NOT EXISTS remote_instances (
			host                TEXT PRIMARY KEY,
			software            TEXT    NOT NULL DEFAULT '',
			version             TEXT    NOT NULL DEFAULT '',
			nodeinfo_fetched_at INTEGER NOT NULL DEFAULT 0,
			nodeinfo_error      TEXT    NOT NULL DEFAULT ''
		)`)
		db.Exec("INSERT OR IGNORE INTO schema_migrations VALUES (13)")
	}
	// Safety net: ensure the table exists even if v13 was pre-marked.
	db.Exec(`CREATE TABLE IF NOT EXISTS remote_instances (
			host                TEXT PRIMARY KEY,
			software            TEXT    NOT NULL DEFAULT '',
			version             TEXT    NOT NULL DEFAULT '',
			nodeinfo_fetched_at INTEGER NOT NULL DEFAULT 0,
			nodeinfo_error      TEXT    NOT NULL DEFAULT ''
		)`)

	// v14 (#2024): inbox activities already handed to the import pipeline,
	// so a redelivery (same activity id) is not ingested twice.
	if !migrationApplied(db, 14) {
		db.Exec(processedInboxDDL)
		db.Exec("INSERT OR IGNORE INTO schema_migrations VALUES (14)")
	}
	db.Exec(processedInboxDDL) // safety net

	// v15 (#2031): remote_instances becomes the directory of known servers.
	if !migrationApplied(db, 15) {
		for _, c := range remoteInstanceColumns {
			db.Exec("ALTER TABLE remote_instances ADD COLUMN " + c[0] + " " + c[1])
		}
		db.Exec("INSERT OR IGNORE INTO schema_migrations VALUES (15)")
	}
	for _, c := range remoteInstanceColumns { // safety net
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('remote_instances') WHERE name = ?", c[0]).Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE remote_instances ADD COLUMN " + c[0] + " " + c[1])
		}
	}

	// v16 (#2041): fediverse boosts and favourites of our event objects.
	if !migrationApplied(db, 16) {
		db.Exec(eventReactionsDDL)
		db.Exec("INSERT OR IGNORE INTO schema_migrations VALUES (16)")
	}
	db.Exec(eventReactionsDDL) // safety net (IF NOT EXISTS)

	// v17 (#2029): watchlist calendar feed — a separate, revocable feed token
	// (hash only) and the ids removed in the last 30 days, so past events
	// stay in the subscribed calendar for a while.
	if !migrationApplied(db, 17) {
		db.Exec("ALTER TABLE watchlists ADD COLUMN feed_hash TEXT")
		db.Exec("ALTER TABLE watchlists ADD COLUMN recent_json TEXT NOT NULL DEFAULT '[]'")
		db.Exec("INSERT OR IGNORE INTO schema_migrations VALUES (17)")
	}
	for col, ddl := range map[string]string{ // safety net
		"feed_hash":   "ALTER TABLE watchlists ADD COLUMN feed_hash TEXT",
		"recent_json": "ALTER TABLE watchlists ADD COLUMN recent_json TEXT NOT NULL DEFAULT '[]'",
	} {
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('watchlists') WHERE name = ?", col).Scan(&n)
		if n == 0 {
			db.Exec(ddl)
		}
	}
	db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_watchlists_feed ON watchlists(feed_hash) WHERE feed_hash IS NOT NULL")

	// v18 (#2231): city_aliases.display — 1 = a real name of the town in
	// another language (shown on /city/{slug} and in its JSON-LD), 0 = a
	// spelling variant only used for matching (e.g. "Koeln").
	if !migrationApplied(db, 18) {
		db.Exec("ALTER TABLE city_aliases ADD COLUMN display INTEGER NOT NULL DEFAULT 1")
		db.Exec("INSERT OR IGNORE INTO schema_migrations VALUES (18)")
	}
	{ // safety net
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('city_aliases') WHERE name = 'display'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE city_aliases ADD COLUMN display INTEGER NOT NULL DEFAULT 1")
		}
	}

	return db
}

// eventReactionsDDL is migration 16's table (#2041): one row per actor and
// kind, so repeats are idempotent; activity_id matches the Undo.
const eventReactionsDDL = `CREATE TABLE IF NOT EXISTS event_reactions (
    event_id    INTEGER NOT NULL,
    actor       TEXT    NOT NULL,
    kind        TEXT    NOT NULL CHECK(kind IN ('like','boost')),
    activity_id TEXT    NOT NULL DEFAULT '',
    created_at  INTEGER NOT NULL,
    PRIMARY KEY (event_id, actor, kind)
);
CREATE INDEX IF NOT EXISTS idx_event_reactions_activity ON event_reactions(activity_id)`

// remoteInstanceColumns are migration 15's columns (#2031).
var remoteInstanceColumns = [][2]string{
	{"title", "TEXT NOT NULL DEFAULT ''"},
	{"description", "TEXT NOT NULL DEFAULT ''"},
	{"users_total", "INTEGER NOT NULL DEFAULT 0"},
	{"users_active_month", "INTEGER NOT NULL DEFAULT 0"},
	{"first_seen_at", "INTEGER NOT NULL DEFAULT 0"},
	{"last_seen_at", "INTEGER NOT NULL DEFAULT 0"},
	{"last_delivery_ok_at", "INTEGER NOT NULL DEFAULT 0"},
	{"last_delivery_error_at", "INTEGER NOT NULL DEFAULT 0"},
	{"last_delivery_error", "TEXT NOT NULL DEFAULT ''"},
	{"blocked", "INTEGER NOT NULL DEFAULT 0"},
	{"blocked_reason", "TEXT NOT NULL DEFAULT ''"},
}

const processedInboxDDL = `CREATE TABLE IF NOT EXISTS processed_inbox_activities (
	activity_id TEXT PRIMARY KEY,
	actor       TEXT    NOT NULL DEFAULT '',
	received_at INTEGER NOT NULL,
	status      TEXT    NOT NULL DEFAULT ''
)`

// countryAliasSeeds are {alias, canonical} pairs carried over from the #214
// migration's hardcoded country-name-variant list (cmd/dansal/main.go) — the
// only variants with actual prior evidence of occurring in production data.
// Case-only variants ("germany" vs "Germany") are omitted here since
// country_aliases.alias is COLLATE NOCASE: one row already matches every
// casing of a given spelling.
var countryAliasSeeds = [][2]string{
	{"Österreich", "Austria"}, {"Oesterreich", "Austria"},
	{"Belgique", "Belgium"}, {"België", "Belgium"},
	{"Schweiz", "Switzerland"}, {"Suisse", "Switzerland"}, {"Svizzera", "Switzerland"},
	{"Czechia", "Czech Republic"}, {"Tschechien", "Czech Republic"},
	{"Deutschland", "Germany"}, {"germany", "Germany"}, {"de", "Germany"},
	{"Dänemark", "Denmark"}, {"Danmark", "Denmark"},
	{"España", "Spain"}, {"Spanien", "Spain"},
	{"Finnland", "Finland"},
	{"france", "France"}, {"fr", "France"},
	{"UK", "United Kingdom"}, {"Great Britain", "United Kingdom"},
	{"Kroatien", "Croatia"},
	{"Ungarn", "Hungary"}, {"Magyarország", "Hungary"},
	{"Irland", "Ireland"},
	{"Italien", "Italy"}, {"Italia", "Italy"},
	{"Luxemburg", "Luxembourg"},
	{"Niederlande", "Netherlands"}, {"Nederland", "Netherlands"},
	{"Norwegen", "Norway"}, {"Norge", "Norway"},
	{"Polen", "Poland"},
	{"Rumänien", "Romania"},
	{"Schweden", "Sweden"}, {"Sverige", "Sweden"},
	{"Slowenien", "Slovenia"},
	{"Slowakei", "Slovakia"},
	{"USA", "United States"},
}

func addTagFollower(db *sql.DB, slug, actorURI, inboxURL, followActivityID string) error {
	noteHostKnown(actorURI) // #2031
	_, err := db.Exec(
		"INSERT OR IGNORE INTO tag_followers (tag_slug, actor_uri, inbox_url, follow_activity_id) VALUES (?, ?, ?, ?)",
		slug, actorURI, inboxURL, followActivityID,
	)
	if err == nil {
		noteActorKnown(actorURI) // #2296
	}
	return err
}

func removeTagFollower(db *sql.DB, slug, actorURI string) error {
	_, err := db.Exec(
		"DELETE FROM tag_followers WHERE tag_slug = ? AND actor_uri = ?",
		slug, actorURI,
	)
	return err
}

// listFollowerRows runs a query selecting actor_uri, inbox_url and scans the
// rows into the (ActorURI, InboxURL) shape shared by org and tag followers.
func listFollowerRows(db *sql.DB, query string, args ...any) ([]struct{ ActorURI, InboxURL string }, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var fs []struct{ ActorURI, InboxURL string }
	for rows.Next() {
		var f struct{ ActorURI, InboxURL string }
		if err := rows.Scan(&f.ActorURI, &f.InboxURL); err != nil {
			return nil, err
		}
		fs = append(fs, f)
	}
	return fs, rows.Err()
}

func listTagFollowers(db *sql.DB, slug string) ([]struct{ ActorURI, InboxURL string }, error) {
	return listFollowerRows(db,
		"SELECT actor_uri, inbox_url FROM tag_followers WHERE tag_slug = ? ORDER BY created_at",
		slug,
	)
}

type ActorRecord struct {
	ID            int
	OrgID         int
	OrgSlug       string
	PublicKeyPEM  string
	PrivateKeyPEM string
}

// getActorBy loads the actor whose column matches value (org_slug or org_id),
// decrypting the stored private key. column is an internal constant, never
// user input.
func getActorBy(db *sql.DB, column string, value any) (*ActorRecord, error) {
	var a ActorRecord
	var storedKey string
	err := db.QueryRow(
		"SELECT id, org_id, org_slug, public_key_pem, private_key_pem FROM actors WHERE "+column+" = ?",
		value,
	).Scan(&a.ID, &a.OrgID, &a.OrgSlug, &a.PublicKeyPEM, &storedKey)
	if err != nil {
		return nil, err
	}
	a.PrivateKeyPEM, err = actorKeyDecrypt(storedKey)
	if err != nil {
		return nil, err
	}
	return &a, nil
}

func getActorBySlug(db *sql.DB, slug string) (*ActorRecord, error) {
	return getActorBy(db, "org_slug", slug)
}

func getActorByOrgID(db *sql.DB, orgID int) (*ActorRecord, error) {
	return getActorBy(db, "org_id", orgID)
}

// ensureRelayActor creates (or fetches) the special relay actor with org_id=0.
func ensureRelayActor(db *sql.DB, relayName string) (*ActorRecord, error) {
	return ensureActor(db, 0, relayName)
}

func ensureActor(db *sql.DB, orgID int, orgSlug string) (*ActorRecord, error) {
	a, err := getActorByOrgID(db, orgID)
	if err == nil {
		// Check if slug has changed - this indicates an actor rename
		if a.OrgSlug != orgSlug {
			oldSlug := a.OrgSlug
			// Migrate to new slug while preserving cryptographic keys
			_, err = db.Exec(
				"UPDATE actors SET org_slug = ? WHERE org_id = ?",
				orgSlug, orgID,
			)
			if err != nil {
				return nil, err
			}
			recordOrgSlugRename(db, oldSlug, orgSlug)
			// Return updated actor record
			return getActorByOrgID(db, orgID)
		}
		return a, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	pub, priv, err := generateRSAKeyPair()
	if err != nil {
		return nil, err
	}

	_, err = db.Exec(
		"INSERT INTO actors (org_id, org_slug, public_key_pem, private_key_pem) VALUES (?, ?, ?, ?)",
		orgID, orgSlug, pub, actorKeyEncrypt(priv),
	)
	if err != nil {
		return nil, err
	}
	releaseOrgSlugRedirect(db, orgSlug)
	return getActorByOrgID(db, orgID)
}

// ensureActorWithMove is like ensureActor but also sends ActivityPub Move activities
// when the actor slug changes. Use this when you want followers to be notified.
func ensureActorWithMove(cfg *Config, db *sql.DB, orgID int, orgSlug string) (*ActorRecord, error) {
	a, err := getActorByOrgID(db, orgID)
	if err == nil {
		// Check if slug has changed - this indicates an actor rename
		if a.OrgSlug != orgSlug {
			oldSlug := a.OrgSlug
			// Migrate to new slug while preserving cryptographic keys
			_, err = db.Exec(
				"UPDATE actors SET org_slug = ? WHERE org_id = ?",
				orgSlug, orgID,
			)
			if err != nil {
				return nil, err
			}
			recordOrgSlugRename(db, oldSlug, orgSlug)
			// Send Move activities to inform followers about the rename
			go deliverActorMove(cfg, db, oldSlug, orgSlug, orgID)
			// Return updated actor record
			return getActorByOrgID(db, orgID)
		}
		return a, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	pub, priv, err := generateRSAKeyPair()
	if err != nil {
		return nil, err
	}

	_, err = db.Exec(
		"INSERT INTO actors (org_id, org_slug, public_key_pem, private_key_pem) VALUES (?, ?, ?, ?)",
		orgID, orgSlug, pub, actorKeyEncrypt(priv),
	)
	if err != nil {
		return nil, err
	}
	releaseOrgSlugRedirect(db, orgSlug)
	return getActorByOrgID(db, orgID)
}

// recordOrgSlugRename writes a 301 forwarding record (#1462) when an org's
// public slug changes, called from both ensureActor's and
// ensureActorWithMove's rename branch so it's recorded regardless of which
// path detected the change (an explicit admin ActorName edit via the latter,
// or a lazy same-Name-slug catch-up via the former — see the orgFromForm
// caller in admin_orgs.go, which only invokes ensureActorWithMove when
// ActorName itself changed). ON CONFLICT so a slug renamed more than once
// keeps only its latest mapping — resolveOrgSlugRedirect chain-walks through
// any earlier hops.
func recordOrgSlugRename(db *sql.DB, oldSlug, newSlug string) {
	db.Exec(`INSERT INTO org_slug_redirects(old_slug, new_slug, created_at) VALUES(?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(old_slug) DO UPDATE SET new_slug=excluded.new_slug, created_at=excluded.created_at`,
		oldSlug, newSlug)
	releaseOrgSlugRedirect(db, newSlug)
}

// tombstoneOrgSlug records a 410 for a deleted org's slug (#1462).
func tombstoneOrgSlug(db *sql.DB, slug string) {
	db.Exec(`INSERT INTO org_slug_redirects(old_slug, new_slug, created_at) VALUES(?, '', CURRENT_TIMESTAMP)
		ON CONFLICT(old_slug) DO UPDATE SET new_slug='', created_at=excluded.created_at`, slug)
}

// releaseOrgSlugRedirect drops any stale redirect/tombstone keyed by slug.
// Called whenever an actor row newly claims slug (a brand new org, or an
// existing org renaming into a slug a deleted/renamed-away org used to
// hold) so the forwarding record doesn't linger pointing away from a slug
// that's live again — matching #1462's "a tombstoned slug must be released
// if a new org later takes the same slug". Not strictly required for
// correctness (the direct actors-table lookup in orgFrontendHandler always
// wins over org_slug_redirects, so a stale row would be unreachable anyway),
// just hygiene against unbounded growth.
func releaseOrgSlugRedirect(db *sql.DB, slug string) {
	db.Exec("DELETE FROM org_slug_redirects WHERE old_slug = ?", slug)
}

// resolveOrgSlugRedirect walks the org_slug_redirects chain starting at
// slug (#1462), for a visitor who hit a slug no live org currently answers
// to. Returns the current live slug to 301 to, or gone=true for a chain
// that ends in a tombstone (410). An empty target with gone=false means no
// redirect record exists at all — caller falls back to a plain 404.
func resolveOrgSlugRedirect(db *sql.DB, slug string) (target string, gone bool) {
	seen := map[string]bool{slug: true}
	current := slug
	hadRecord := false
	for range 16 {
		var next string
		err := db.QueryRow("SELECT new_slug FROM org_slug_redirects WHERE old_slug = ?", current).Scan(&next)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return "", false
		}
		hadRecord = true
		if next == "" {
			return "", true
		}
		if seen[next] {
			return "", true // cycle guard — shouldn't happen, treat as gone
		}
		seen[next] = true
		current = next
	}
	if !hadRecord {
		return "", false
	}
	return current, false
}

func addFollower(db *sql.DB, orgID int, actorURI, inboxURL string) error {
	noteHostKnown(actorURI) // #2031
	_, err := db.Exec(
		"INSERT OR IGNORE INTO followers (org_id, actor_uri, inbox_url) VALUES (?, ?, ?)",
		orgID, actorURI, inboxURL,
	)
	if err == nil {
		noteActorKnown(actorURI) // #2296
	}
	return err
}

func removeFollower(db *sql.DB, orgID int, actorURI string) error {
	_, err := db.Exec(
		"DELETE FROM followers WHERE org_id = ? AND actor_uri = ?",
		orgID, actorURI,
	)
	return err
}

func countFollowers(db *sql.DB, orgID int) (int, error) {
	var n int
	err := db.QueryRow("SELECT COUNT(*) FROM followers WHERE org_id = ?", orgID).Scan(&n)
	return n, err
}

// bumpFollowerFailCount (#1490, compliance G12) records one more give-up
// cycle (retryFailedDeliveries exhausting maxDeliveryAttempts) for a
// follower's inbox, and removes the follower once fail_count reaches
// maxFailures — a remote actor whose inbox has been dead for that many
// give-up cycles stops being retained. Returns whether the follower was
// removed.
func bumpFollowerFailCount(db *sql.DB, orgID int, inboxURL string, maxFailures int) (removed bool, err error) {
	res, err := db.Exec(
		"UPDATE followers SET fail_count = fail_count + 1 WHERE org_id = ? AND inbox_url = ? AND fail_count + 1 < ?",
		orgID, inboxURL, maxFailures,
	)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return false, nil
	}
	// Either already at/past the threshold, or no matching row at all —
	// the DELETE is a no-op in the latter case.
	res, err = db.Exec("DELETE FROM followers WHERE org_id = ? AND inbox_url = ?", orgID, inboxURL)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// resetFollowerFailCount clears fail_count after a successful delivery —
// a transient outage shouldn't accumulate toward removal across unrelated
// incidents.
func resetFollowerFailCount(db *sql.DB, orgID int, inboxURL string) error {
	_, err := db.Exec("UPDATE followers SET fail_count = 0 WHERE org_id = ? AND inbox_url = ? AND fail_count != 0", orgID, inboxURL)
	return err
}

func listFollowers(db *sql.DB, orgID int) ([]struct{ ActorURI, InboxURL string }, error) {
	return listFollowerRows(db,
		"SELECT actor_uri, inbox_url FROM followers WHERE org_id = ? ORDER BY created_at",
		orgID,
	)
}

// splitFollowersByFirstDelivery splits orgID's followers into those that
// existed when eventID was first delivered to the org (known) and those that
// followed later or at the same second (late, #2011). Without a delivered
// row the event hasn't gone out yet — the poll will send the Create — so all
// followers count as known.
func splitFollowersByFirstDelivery(db *sql.DB, orgID, eventID int) (known, late []struct{ ActorURI, InboxURL string }, err error) {
	known, err = listFollowerRows(db,
		`SELECT f.actor_uri, f.inbox_url FROM followers f
		 WHERE f.org_id = ? AND NOT EXISTS (SELECT 1 FROM delivered d
		   WHERE d.event_id = ? AND d.org_id = f.org_id AND f.created_at >= d.delivered_at)
		 ORDER BY f.created_at`,
		orgID, eventID)
	if err != nil {
		return nil, nil, err
	}
	late, err = listFollowerRows(db,
		`SELECT f.actor_uri, f.inbox_url FROM followers f
		 JOIN delivered d ON d.event_id = ? AND d.org_id = f.org_id
		 WHERE f.org_id = ? AND f.created_at >= d.delivered_at
		 ORDER BY f.created_at`,
		eventID, orgID)
	return known, late, err
}

// markDelivered records that eventID's ActivityPub delivery to orgID succeeded.
// isUpdate marks the delivery as an update/transfer-type payload.
func markDelivered(db *sql.DB, eventID, orgID int, isUpdate bool) error {
	_, err := db.Exec(
		"INSERT OR IGNORE INTO delivered (event_id, org_id, is_update) VALUES (?, ?, ?)",
		eventID, orgID, isUpdate,
	)
	return err
}

// markEventTransferred updates delivery record to indicate transfer
func markEventTransferred(db *sql.DB, eventID, oldOrgID, newOrgID int) error {
	_, err := db.Exec(
		`UPDATE delivered SET transferred_to = ?, transferred_at = CURRENT_TIMESTAMP 
		 WHERE event_id = ? AND org_id = ?`,
		newOrgID, eventID, oldOrgID,
	)
	return err
}

// deliveredRow is one `delivered` record for an event. OrgID may be a
// sentinel (see deliveredOrgIsReal).
type deliveredRow struct {
	OrgID         int
	DeliveredAt   string
	TransferredTo *int
	TransferredAt *string
	IsUpdate      bool
}

// getEventDeliveryHistory gets delivery records for an event
func getEventDeliveryHistory(db *sql.DB, eventID int) ([]deliveredRow, error) {
	rows, err := db.Query(
		`SELECT org_id, delivered_at, transferred_to, transferred_at, is_update 
		 FROM delivered WHERE event_id = ? ORDER BY delivered_at`,
		eventID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var history []deliveredRow

	for rows.Next() {
		var h deliveredRow
		var transferredTo sql.NullInt64
		var transferredAt sql.NullString

		if err := rows.Scan(&h.OrgID, &h.DeliveredAt, &transferredTo, &transferredAt, &h.IsUpdate); err != nil {
			return nil, err
		}

		if transferredTo.Valid {
			val := int(transferredTo.Int64)
			h.TransferredTo = &val
		}
		if transferredAt.Valid {
			h.TransferredAt = &transferredAt.String
		}

		history = append(history, h)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return history, nil
}

// setDeliveredHash records the content hash of what was last sent for
// eventID to orgID's audience (#2032).
func setDeliveredHash(db *sql.DB, eventID, orgID int, hash string) error {
	_, err := db.Exec("UPDATE delivered SET content_hash = ? WHERE event_id = ? AND org_id = ?", hash, eventID, orgID)
	return err
}

// closeDelivered stops reconciling eventID's row for orgID (#2032).
func closeDelivered(db *sql.DB, eventID, orgID int) error {
	_, err := db.Exec("UPDATE delivered SET closed = 1 WHERE event_id = ? AND org_id = ?", eventID, orgID)
	return err
}

// apTrackRow is one delivered row the reconciliation watches (#2032).
type apTrackRow struct {
	EventID, OrgID int
	Hash           string // "" = not recorded yet
}

// listTrackedDeliveries returns the open delivered rows of real orgs, the
// relay (0) and tag followers (-1); IndexNow sentinels and transferred
// rows are not reconciled.
func listTrackedDeliveries(db *sql.DB) ([]apTrackRow, error) {
	rows, err := db.Query(`SELECT event_id, org_id, COALESCE(content_hash,'') FROM delivered
		WHERE closed = 0 AND transferred_to IS NULL AND org_id >= -1 ORDER BY event_id, org_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []apTrackRow
	for rows.Next() {
		var r apTrackRow
		if err := rows.Scan(&r.EventID, &r.OrgID, &r.Hash); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// listAllTagFollowers returns every tag follower once per inbox — the
// audience of a Delete for an event whose tags are no longer known.
func listAllTagFollowers(db *sql.DB) ([]struct{ ActorURI, InboxURL string }, error) {
	return listFollowerRows(db, "SELECT MIN(actor_uri), inbox_url FROM tag_followers GROUP BY inbox_url")
}

func isDelivered(db *sql.DB, eventID, orgID int) bool {
	var n int
	db.QueryRow(
		"SELECT COUNT(*) FROM delivered WHERE event_id = ? AND org_id = ?",
		eventID, orgID,
	).Scan(&n)
	return n > 0
}

type FollowRecord struct {
	ID               int
	ActorID          int
	FolloweeAPID     string
	FolloweeInbox    string
	FollowActivityID string
	State            string
	CreatedAt        string
}

func addFollow(db *sql.DB, actorID int, followeeAPID, followeeInbox, followActivityID string) error {
	noteHostKnown(followeeAPID) // #2031
	_, err := db.Exec(
		"INSERT OR IGNORE INTO follows (actor_id, followee_ap_id, followee_inbox, follow_activity_id) VALUES (?, ?, ?, ?)",
		actorID, followeeAPID, followeeInbox, followActivityID,
	)
	if err == nil {
		noteActorKnown(followeeAPID) // #2296
	}
	return err
}

func getFollow(db *sql.DB, actorID int, followeeAPID string) (*FollowRecord, error) {
	var f FollowRecord
	err := db.QueryRow(
		"SELECT id, actor_id, followee_ap_id, followee_inbox, follow_activity_id, state, created_at FROM follows WHERE actor_id=? AND followee_ap_id=?",
		actorID, followeeAPID,
	).Scan(&f.ID, &f.ActorID, &f.FolloweeAPID, &f.FolloweeInbox, &f.FollowActivityID, &f.State, &f.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &f, nil
}

func listFollows(db *sql.DB, actorID int) ([]FollowRecord, error) {
	rows, err := db.Query(
		"SELECT id, actor_id, followee_ap_id, followee_inbox, follow_activity_id, state, created_at FROM follows WHERE actor_id=? ORDER BY created_at",
		actorID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var fs []FollowRecord
	for rows.Next() {
		var f FollowRecord
		if err := rows.Scan(&f.ID, &f.ActorID, &f.FolloweeAPID, &f.FolloweeInbox, &f.FollowActivityID, &f.State, &f.CreatedAt); err != nil {
			return nil, err
		}
		fs = append(fs, f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return fs, nil
}

func removeFollow(db *sql.DB, actorID int, followeeAPID string) error {
	_, err := db.Exec(
		"DELETE FROM follows WHERE actor_id=? AND followee_ap_id=?",
		actorID, followeeAPID,
	)
	return err
}

func updateFollowStateByActivityID(db *sql.DB, followActivityID, state string) error {
	_, err := db.Exec(
		"UPDATE follows SET state=? WHERE follow_activity_id=?",
		state, followActivityID,
	)
	return err
}

func listOrgActorSlugs(db *sql.DB) (map[int]string, error) {
	rows, err := db.Query("SELECT org_id, org_slug FROM actors WHERE org_id > 0")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := make(map[int]string)
	for rows.Next() {
		var orgID int
		var slug string
		if err := rows.Scan(&orgID, &slug); err != nil {
			return nil, err
		}
		m[orgID] = slug
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return m, nil
}

// getGeocodeCache returns the cached Nominatim results JSON for query if a
// row exists and is younger than maxAge, otherwise ("", false). maxAge is
// measured from fetched_at (first insert) — deliberately not refreshed on
// reads, so cache hits stay plain SELECTs with no write amplification on a
// sqlite file shared with ActivityPub delivery bookkeeping (#977).
func getGeocodeCache(db *sql.DB, query string, maxAge time.Duration) (string, bool) {
	var resultsJSON string
	var fetchedAt int64
	err := db.QueryRow("SELECT results_json, fetched_at FROM geocode_cache WHERE query = ?", query).Scan(&resultsJSON, &fetchedAt)
	if err != nil {
		return "", false
	}
	if time.Now().Unix()-fetchedAt > int64(maxAge.Seconds()) {
		return "", false
	}
	return resultsJSON, true
}

// startDataRetentionSweep (#1440, compliance gap G3) deletes geocode_cache
// rows (visitor search query text) once they're older than
// cfg.dataRetentionDuration() — previously that duration only gated reads
// (getGeocodeCache), so a row that was never looked up again stayed in the
// table forever. Hourly, mirroring cmd/dansal's own startTokenCleanup.
func startDataRetentionSweep(cfg *Config, db *sql.DB) {
	bg.Loop("data retention sweep", time.Hour, false, func(context.Context) {
		sweepGeocodeCache(cfg, db)
		sweepWatchlists(db)
		sweepReverseGeocodeCache(db, time.Now())
		sweepFederatedEvents(db, time.Now())
		maintainWebDB(db, time.Now())
	})
}

// federatedEventKeep is how long a federated event stays after it ended
// (#2431): the list and the /federated-events/{id} redirect only show
// upcoming ones, so nothing links to a row this old.
const federatedEventKeep = 90 * 24 * time.Hour

// sweepFederatedEvents deletes federated events that ended (or, without an
// end, started) more than federatedEventKeep ago. A row whose times don't
// parse stays.
func sweepFederatedEvents(db *sql.DB, now time.Time) {
	cutoff := now.Add(-federatedEventKeep).UTC().Format("2006-01-02 15:04:05")
	res, err := db.Exec(`DELETE FROM federated_events
		WHERE julianday(COALESCE(NULLIF(end_time, ''), start_time)) < julianday(?)`, cutoff)
	if err != nil {
		logging.Errorf("data retention sweep: federated_events: %v", err)
	} else if n, _ := res.RowsAffected(); n > 0 {
		logging.Debugf("data retention sweep: removed %d past federated event(s)", n)
	}
}

// sweepReverseGeocodeCache deletes reverse lookups past the TTL they are
// served for (#2431); before, a row never looked up again stayed forever.
func sweepReverseGeocodeCache(db *sql.DB, now time.Time) {
	cutoff := now.Add(-geocodeReverseCacheTTL).Unix()
	res, err := db.Exec("DELETE FROM geocode_reverse_cache WHERE fetched_at < ?", cutoff)
	if err != nil {
		logging.Errorf("data retention sweep: geocode_reverse_cache: %v", err)
	} else if n, _ := res.RowsAffected(); n > 0 {
		logging.Debugf("data retention sweep: removed %d expired reverse geocode row(s)", n)
	}
}

// webDBVacuumKey (site_settings) holds the unix time of the last VACUUM,
// so the monthly one survives restarts.
const (
	webDBVacuumKey   = "webdb_vacuumed_at"
	webDBVacuumEvery = 30 * 24 * time.Hour
)

// maintainWebDB runs the hourly PRAGMA optimize and, once a month, VACUUM
// of web.db (#2429) — the API does both for calendar.db already.
func maintainWebDB(db *sql.DB, now time.Time) {
	if _, err := db.Exec("PRAGMA optimize"); err != nil {
		logging.Errorf("web.db: PRAGMA optimize: %v", err)
	}
	last, _ := strconv.ParseInt(getSiteSetting(db, webDBVacuumKey), 10, 64)
	if now.Sub(time.Unix(last, 0)) < webDBVacuumEvery {
		return
	}
	start := time.Now()
	if _, err := db.Exec("VACUUM"); err != nil {
		logging.Errorf("web.db: VACUUM: %v", err)
		return
	}
	if err := setSiteSetting(db, webDBVacuumKey, strconv.FormatInt(now.Unix(), 10)); err != nil {
		logging.Errorf("web.db: record VACUUM: %v", err)
	}
	logging.Infof("web.db: VACUUM done in %s", time.Since(start).Round(time.Millisecond))
}

// sweepGeocodeCache deletes geocode_cache rows older than
// cfg.dataRetentionDuration(), factored out of startDataRetentionSweep's
// ticker loop so it can be called directly in tests.
func sweepGeocodeCache(cfg *Config, db *sql.DB) {
	cutoff := time.Now().Add(-cfg.dataRetentionDuration()).Unix()
	if res, err := db.Exec("DELETE FROM geocode_cache WHERE fetched_at < ?", cutoff); err != nil {
		logging.Errorf("data retention sweep: geocode_cache: %v", err)
	} else if n, _ := res.RowsAffected(); n > 0 {
		logging.Debugf("data retention sweep: removed %d expired geocode_cache row(s)", n)
	}
}

// setGeocodeCache stores (or refreshes) a Nominatim lookup result, resetting
// fetched_at so the retention-day TTL restarts from this fetch.
func setGeocodeCache(db *sql.DB, query, resultsJSON string) error {
	_, err := db.Exec(
		"INSERT INTO geocode_cache(query, results_json, fetched_at) VALUES(?,?,?) ON CONFLICT(query) DO UPDATE SET results_json=excluded.results_json, fetched_at=excluded.fetched_at",
		query, resultsJSON, time.Now().Unix(),
	)
	return err
}

// getReverseGeocodeCache returns the cached Nominatim reverse response for the
// given rounded-coordinate key and language if one exists and is younger than
// maxAge, otherwise (nil, false). Like getGeocodeCache, maxAge is measured from
// fetched_at and not refreshed on reads.
func getReverseGeocodeCache(db *sql.DB, latKey, lonKey, lang string, maxAge time.Duration) ([]byte, bool) {
	var body []byte
	var fetchedAt int64
	err := db.QueryRow("SELECT body, fetched_at FROM geocode_reverse_cache WHERE lat_key = ? AND lon_key = ? AND lang = ?", latKey, lonKey, lang).Scan(&body, &fetchedAt)
	if err != nil {
		return nil, false
	}
	if time.Now().Unix()-fetchedAt > int64(maxAge.Seconds()) {
		return nil, false
	}
	return body, true
}

// setReverseGeocodeCache stores (or refreshes) a successful Nominatim reverse
// response, resetting fetched_at so the TTL restarts from this fetch.
func setReverseGeocodeCache(db *sql.DB, latKey, lonKey, lang string, body []byte) error {
	_, err := db.Exec(
		"INSERT INTO geocode_reverse_cache(lat_key, lon_key, lang, body, fetched_at) VALUES(?,?,?,?,?) ON CONFLICT(lat_key, lon_key, lang) DO UPDATE SET body=excluded.body, fetched_at=excluded.fetched_at",
		latKey, lonKey, lang, body, time.Now().Unix(),
	)
	return err
}

// getSiteSetting returns the raw value for a site_settings key, or "" when
// the key is missing or the query fails. Used for low-frequency reads such as
// the siteSettingsCache load; a real DB error is logged rather than silently
// swallowed so a broken settings store is visible in the logs.
func getSiteSetting(db *sql.DB, key string) string {
	var v string
	err := db.QueryRow("SELECT value FROM site_settings WHERE key = ?", key).Scan(&v)
	if err != nil {
		// Missing key is expected; missing table happens on a brand-new DB
		// before createTables has run. Anything else is worth logging.
		if !errors.Is(err, sql.ErrNoRows) && !sqlitedb.IsNoSuchTable(err) {
			logging.Errorf("get site setting %s: %v", key, err)
		}
		return ""
	}
	return v
}

func setSiteSetting(db *sql.DB, key, value string) error {
	_, err := db.Exec(
		"INSERT INTO site_settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value",
		key, value,
	)
	return err
}

type FederatedEvent struct {
	ID           int64
	APID         string
	ActorID      string
	Name         string
	StartTime    string
	EndTime      string
	URL          string
	LocationName string
	Description  string
	ImageURL     string
	Tags         []string
	RawJSON      string
	ReceivedAt   int64
}

func upsertFederatedEvent(db *sql.DB, fe FederatedEvent) error {
	tagsStr := strings.Join(fe.Tags, ",")
	_, err := db.Exec(
		`INSERT INTO federated_events (ap_id, actor_id, name, start_time, end_time, url, location_name, description, image_url, tags, raw_json, received_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(ap_id) DO UPDATE SET
		   actor_id=excluded.actor_id, name=excluded.name, start_time=excluded.start_time,
		   end_time=excluded.end_time, url=excluded.url, location_name=excluded.location_name,
		   description=excluded.description, image_url=excluded.image_url, tags=excluded.tags,
		   raw_json=excluded.raw_json, received_at=excluded.received_at`,
		fe.APID, fe.ActorID, fe.Name, fe.StartTime, fe.EndTime, fe.URL, fe.LocationName,
		fe.Description, fe.ImageURL, tagsStr, fe.RawJSON, fe.ReceivedAt,
	)
	if err == nil {
		noteActorKnown(fe.ActorID) // #2296
	}
	return err
}

func deleteFederatedEvent(db *sql.DB, apID string) error {
	_, err := db.Exec("DELETE FROM federated_events WHERE ap_id = ?", apID)
	return err
}

// removeRemoteActor forgets a remote actor that deleted itself (#1949): its
// follows of org/relay actors and of tags, our outbound follows of it, and
// the federated events it sent. Delivery would otherwise keep posting to a
// dead inbox until enough give-ups pile up. Returns the rows removed.
func removeRemoteActor(db *sql.DB, actorURI string) (int64, error) {
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var total int64
	for _, q := range []string{
		"DELETE FROM followers WHERE actor_uri = ?",
		"DELETE FROM tag_followers WHERE actor_uri = ?",
		"DELETE FROM follows WHERE followee_ap_id = ?",
		"DELETE FROM federated_events WHERE actor_id = ?",
		"DELETE FROM event_reactions WHERE actor = ?", // #2041
	} {
		res, err := tx.Exec(q, actorURI)
		if err != nil {
			return 0, err
		}
		n, _ := res.RowsAffected()
		total += n
	}
	return total, tx.Commit()
}

// getFederatedEventActor returns the actor_id stored for the given AP object ID,
// or sql.ErrNoRows when the event is not in the database.
func getFederatedEventActor(db *sql.DB, apID string) (string, error) {
	var actorID string
	err := db.QueryRow("SELECT actor_id FROM federated_events WHERE ap_id=?", apID).Scan(&actorID)
	return actorID, err
}

func listFederatedEvents(db *sql.DB) ([]FederatedEvent, error) {
	rows, err := db.Query(
		"SELECT id, ap_id, actor_id, name, start_time, end_time, url, location_name, COALESCE(description,''), COALESCE(image_url,''), COALESCE(tags,''), raw_json, received_at FROM federated_events ORDER BY start_time ASC",
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var fes []FederatedEvent
	for rows.Next() {
		var fe FederatedEvent
		var tagsStr string
		if err := rows.Scan(&fe.ID, &fe.APID, &fe.ActorID, &fe.Name, &fe.StartTime, &fe.EndTime, &fe.URL, &fe.LocationName, &fe.Description, &fe.ImageURL, &tagsStr, &fe.RawJSON, &fe.ReceivedAt); err != nil {
			return nil, err
		}
		if tagsStr != "" {
			fe.Tags = strings.Split(tagsStr, ",")
		}
		if isURLBlocked(fe.ActorID) { // #2031: hidden while the host is blocked
			continue
		}
		fes = append(fes, fe)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return fes, nil
}

type EventTemplate struct {
	ID           int
	UserID       int
	OrgID        *int
	MusicianID   *int
	InstructorID *int
	Name         string
	Data         string
	CreatedAt    string
}

const eventTemplateCols = "id, user_id, org_id, musician_id, instructor_id, name, data, created_at"

func scanEventTemplate(row interface{ Scan(...any) error }) (EventTemplate, error) {
	var t EventTemplate
	err := row.Scan(&t.ID, &t.UserID, &t.OrgID, &t.MusicianID, &t.InstructorID, &t.Name, &t.Data, &t.CreatedAt)
	return t, err
}

func listTemplates(db *sql.DB, userID int, orgIDs []int) ([]EventTemplate, error) {
	query := "SELECT " + eventTemplateCols + " FROM event_templates WHERE user_id = ?"
	args := []any{userID}
	for _, oid := range orgIDs {
		query += " OR org_id = ?"
		args = append(args, oid)
	}
	query += " ORDER BY name"
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ts []EventTemplate
	for rows.Next() {
		t, err := scanEventTemplate(rows)
		if err != nil {
			return nil, err
		}
		ts = append(ts, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return ts, nil
}

// listTemplatesBy returns every preset matching the given WHERE clause,
// regardless of who created it — used for org/musician/instructor-scoped
// template lists on the admin dashboards.
func listTemplatesBy(db *sql.DB, whereClause string, arg any) ([]EventTemplate, error) {
	rows, err := db.Query(
		"SELECT "+eventTemplateCols+" FROM event_templates WHERE "+whereClause+" ORDER BY name",
		arg,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ts []EventTemplate
	for rows.Next() {
		t, err := scanEventTemplate(rows)
		if err != nil {
			return nil, err
		}
		ts = append(ts, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return ts, nil
}

// listTemplatesForOrg returns every preset scoped to orgID, regardless of who
// created it — unlike listTemplates' owner-or-member rule, any member
// browsing /admin/organization/{slug} should see all of the org's presets.
func listTemplatesForOrg(db *sql.DB, orgID int) ([]EventTemplate, error) {
	return listTemplatesBy(db, "org_id = ?", orgID)
}

// listTemplatesForMusician / listTemplatesForInstructor are the musician/
// instructor equivalents of listTemplatesForOrg, for the admin musician/
// instructor dashboards.
func listTemplatesForMusician(db *sql.DB, musicianID int) ([]EventTemplate, error) {
	return listTemplatesBy(db, "musician_id = ?", musicianID)
}

func listTemplatesForInstructor(db *sql.DB, instructorID int) ([]EventTemplate, error) {
	return listTemplatesBy(db, "instructor_id = ?", instructorID)
}

func getTemplate(db *sql.DB, id int) (EventTemplate, error) {
	return scanEventTemplate(db.QueryRow("SELECT "+eventTemplateCols+" FROM event_templates WHERE id = ?", id))
}

// saveTemplate persists a preset owned by at most one of org/musician/instructor
// (mirroring event_series' ownership model). Existing callers pass nil for
// musicianID/instructorID, preserving today's org-or-nothing behavior.
func saveTemplate(db *sql.DB, userID int, orgID, musicianID, instructorID *int, name, data string) (int64, error) {
	res, err := db.Exec(
		"INSERT INTO event_templates (user_id, org_id, musician_id, instructor_id, name, data) VALUES (?, ?, ?, ?, ?, ?)",
		userID, orgID, musicianID, instructorID, name, data,
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// updateTemplate saves an already-existing template's org/name/data over the
// same row (#1086), mirroring deleteTemplate's owner-or-admin scoping: a
// non-admin update is scoped to user_id in the WHERE clause, so it silently
// affects zero rows (reported as sql.ErrNoRows) rather than editing a
// template owned by someone else.
func updateTemplate(db *sql.DB, id, userID int, isAdmin bool, orgID *int, name, data string) error {
	var res sql.Result
	var err error
	if isAdmin {
		res, err = db.Exec("UPDATE event_templates SET org_id = ?, name = ?, data = ? WHERE id = ?", orgID, name, data, id)
	} else {
		res, err = db.Exec("UPDATE event_templates SET org_id = ?, name = ?, data = ? WHERE id = ? AND user_id = ?", orgID, name, data, id, userID)
	}
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func deleteTemplate(db *sql.DB, id, userID int, isAdmin bool) error {
	var err error
	if isAdmin {
		_, err = db.Exec("DELETE FROM event_templates WHERE id = ?", id)
	} else {
		_, err = db.Exec("DELETE FROM event_templates WHERE id = ? AND user_id = ?", id, userID)
	}
	return err
}

// pinTemplate/unpinTemplate/listPinnedTemplateIDs implement per-user dashboard
// pins — strictly scoped to userID, independent of who owns or can edit the
// template itself. Pinning a template you can only read (org-scoped, not
// yours) is fine; the pin is just a personal bookmark.
func pinTemplate(db *sql.DB, userID, templateID int) error {
	_, err := db.Exec("INSERT OR IGNORE INTO template_pins (user_id, template_id) VALUES (?, ?)", userID, templateID)
	return err
}

func unpinTemplate(db *sql.DB, userID, templateID int) error {
	_, err := db.Exec("DELETE FROM template_pins WHERE user_id = ? AND template_id = ?", userID, templateID)
	return err
}

func listPinnedTemplateIDs(db *sql.DB, userID int) (map[int]bool, error) {
	rows, err := db.Query("SELECT template_id FROM template_pins WHERE user_id = ?", userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := make(map[int]bool)
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return ids, nil
}

// DeliveryFailure holds a record of a failed ActivityPub inbox POST for retry.
type DeliveryFailure struct {
	ActivityID   string
	OrgID        int
	InboxURL     string
	ActivityJSON string
	Attempts     int
	LastError    string
	NextAttempt  int64
}

// insertDeliveryFailure records a new per-follower delivery failure.
// Uses INSERT OR IGNORE so repeated calls for the same (activity, org, inbox)
// do not reset the attempt counter set by retries.
func insertDeliveryFailure(db *sql.DB, activityID string, orgID int, inboxURL, activityJSON, lastError string, nextAttempt int64) error {
	_, err := db.Exec(`
		INSERT OR IGNORE INTO delivery_failures
		(activity_id, org_id, inbox_url, activity_json, attempts, last_error, next_attempt_at)
		VALUES (?, ?, ?, ?, 1, ?, ?)`,
		activityID, orgID, inboxURL, activityJSON, lastError, nextAttempt,
	)
	return err
}

// updateDeliveryFailure updates attempt count, error, and next retry time for an existing record.
func updateDeliveryFailure(db *sql.DB, activityID string, orgID int, inboxURL, lastError string, attempts int, nextAttempt int64) error {
	_, err := db.Exec(
		`UPDATE delivery_failures SET attempts=?, last_error=?, next_attempt_at=?
		 WHERE activity_id=? AND org_id=? AND inbox_url=?`,
		attempts, lastError, nextAttempt, activityID, orgID, inboxURL,
	)
	return err
}

// deleteDeliveryFailure removes a failure record after successful delivery.
func deleteDeliveryFailure(db *sql.DB, activityID string, orgID int, inboxURL string) {
	db.Exec(
		"DELETE FROM delivery_failures WHERE activity_id=? AND org_id=? AND inbox_url=?",
		activityID, orgID, inboxURL,
	)
}

// pendingDeliveryFailures returns up to 100 failure records whose retry time has passed.
func pendingDeliveryFailures(db *sql.DB, nowUnix int64) ([]DeliveryFailure, error) {
	rows, err := db.Query(`
		SELECT activity_id, org_id, inbox_url, activity_json, attempts, COALESCE(last_error, '')
		FROM delivery_failures WHERE next_attempt_at <= ?
		ORDER BY next_attempt_at LIMIT 100`,
		nowUnix,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DeliveryFailure
	for rows.Next() {
		var f DeliveryFailure
		if err := rows.Scan(&f.ActivityID, &f.OrgID, &f.InboxURL, &f.ActivityJSON, &f.Attempts, &f.LastError); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}
