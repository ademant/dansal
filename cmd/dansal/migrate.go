package main

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"github.com/ademant/dansal/internal/logging"
)

func migrateDB() {
	// #2189: an instance with the legacy schema_migrations table (no version
	// column) can't record versions, so every block below ran at every start.
	// Note the versions this run goes through; the table is converted at the
	// end, once they all ran.
	legacyMigrations := schemaMigrationsLegacy()
	var seenVersions []int
	applied := func(v int) bool {
		seenVersions = append(seenVersions, v)
		var c int
		db.QueryRow("SELECT COUNT(*) FROM schema_migrations WHERE version=?", v).Scan(&c)
		return c > 0
	}
	mark := func(v int) {
		db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(?)", v)
	}
	// migrate runs the steps of version v in one transaction and marks it only
	// when they all succeeded (#2415); otherwise the next start tries again.
	// Every new version goes through here. The older blocks below mark
	// themselves whatever happens: they only add columns and tables, where an
	// error means "already there" and the safety nets repair the rest.
	var failed []int
	migrate := func(v int, steps func(tx *sql.Tx) error) {
		if applied(v) {
			return
		}
		if err := inTx(steps); err != nil {
			logging.Errorf("migration %d failed, retried at the next start: %v", v, err)
			failed = append(failed, v)
			return
		}
		mark(v)
	}

	// v1: all legacy migrations. Each ALTER TABLE silently fails when the column
	// already exists, so re-running the block on an existing instance is harmless.
	// createTables() marks v1 applied on fresh installs, so this block is skipped.
	if !applied(1) {
		db.Exec("ALTER TABLE events ADD COLUMN organization_id INTEGER")
		db.Exec("ALTER TABLE events ADD COLUMN source TEXT")
		db.Exec("ALTER TABLE users ADD COLUMN telegram TEXT")
		db.Exec("ALTER TABLE users ADD COLUMN matrix TEXT")
		db.Exec("ALTER TABLE users ADD COLUMN email_verified INTEGER DEFAULT 0")
		db.Exec("ALTER TABLE users ADD COLUMN telegram_verified INTEGER DEFAULT 0")
		db.Exec("ALTER TABLE users ADD COLUMN matrix_verified INTEGER DEFAULT 0")
		db.Exec("ALTER TABLE locations ADD COLUMN organization_id INTEGER")
		db.Exec("ALTER TABLE locations ADD COLUMN short_name TEXT")
		db.Exec("ALTER TABLE musicians ADD COLUMN short_name TEXT")
		db.Exec("ALTER TABLE events ADD COLUMN uid TEXT")
		db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_events_uid ON events(uid) WHERE uid IS NOT NULL")
		db.Exec("ALTER TABLE api_keys ADD COLUMN expires_at DATETIME")
		db.Exec("ALTER TABLE users ADD COLUMN disabled INTEGER DEFAULT 0")
		db.Exec("ALTER TABLE users ADD COLUMN failed_login_count INTEGER DEFAULT 0")
		db.Exec("ALTER TABLE users ADD COLUMN failed_login_since DATETIME")
		db.Exec("ALTER TABLE tokens ADD COLUMN user_agent TEXT")
		db.Exec("ALTER TABLE tokens ADD COLUMN ip TEXT")
		db.Exec("ALTER TABLE tokens ADD COLUMN fingerprint TEXT")
		db.Exec("ALTER TABLE tokens ADD COLUMN last_seen_at DATETIME")
		db.Exec("ALTER TABLE events ADD COLUMN url TEXT")
		db.Exec("CREATE INDEX IF NOT EXISTS idx_events_url ON events(url) WHERE url IS NOT NULL")
		db.Exec("ALTER TABLE events ADD COLUMN source_last_modified INTEGER")
		db.Exec("ALTER TABLE events ADD COLUMN is_cancelled INTEGER DEFAULT 0")
		db.Exec("ALTER TABLE users ADD COLUMN last_magic_sent_at DATETIME")
		db.Exec("ALTER TABLE users ADD COLUMN description TEXT")
		db.Exec("ALTER TABLE users ADD COLUMN mastodon TEXT")
		db.Exec("ALTER TABLE users ADD COLUMN website TEXT")
		db.Exec(`CREATE TABLE IF NOT EXISTS magic_login_tokens (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		token TEXT UNIQUE NOT NULL,
		user_id INTEGER NOT NULL,
		expires_at DATETIME NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
	)`)
		db.Exec("ALTER TABLE events ADD COLUMN pricing TEXT")
		db.Exec("ALTER TABLE events ADD COLUMN has_festival INTEGER DEFAULT 0")
		db.Exec("ALTER TABLE musicians ADD COLUMN description TEXT")
		db.Exec("ALTER TABLE musicians ADD COLUMN mbid TEXT")
		db.Exec("ALTER TABLE musicians ADD COLUMN mastodon TEXT")
		db.Exec("ALTER TABLE musicians ADD COLUMN instagram TEXT")
		db.Exec("ALTER TABLE musicians ADD COLUMN facebook TEXT")
		db.Exec("ALTER TABLE musicians ADD COLUMN soundcloud TEXT")
		db.Exec("ALTER TABLE timetable_entries ADD COLUMN description TEXT")
		db.Exec(`CREATE TABLE IF NOT EXISTS event_locations (
		event_id INTEGER NOT NULL,
		location_id INTEGER NOT NULL,
		PRIMARY KEY (event_id, location_id),
		FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE,
		FOREIGN KEY (location_id) REFERENCES locations(id) ON DELETE CASCADE
	)`)
		db.Exec("ALTER TABLE locations ADD COLUMN country TEXT")
		db.Exec(`CREATE TABLE IF NOT EXISTS event_musicians (
		event_id INTEGER NOT NULL,
		musician_id INTEGER NOT NULL,
		PRIMARY KEY (event_id, musician_id),
		FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE,
		FOREIGN KEY (musician_id) REFERENCES musicians(id) ON DELETE CASCADE
	)`)
		// Remove tables and columns that are no longer part of the schema.
		db.Exec("DROP TABLE IF EXISTS posts")
		db.Exec("DROP TABLE IF EXISTS threads")
		db.Exec("DROP TABLE IF EXISTS bookings")
		db.Exec("ALTER TABLE events DROP COLUMN capacity")                                                                      // no-op if already absent
		db.Exec("ALTER TABLE fetch_sources ADD COLUMN organization_id INTEGER REFERENCES organizations(id) ON DELETE SET NULL") // no-op if already present
		db.Exec("ALTER TABLE fetch_sources ADD COLUMN dance_ids TEXT DEFAULT '[]'")                                             // no-op if already present
		db.Exec("ALTER TABLE organizations ADD COLUMN actor_name TEXT")
		db.Exec("ALTER TABLE organizations ADD COLUMN website TEXT")
		db.Exec("ALTER TABLE organizations ADD COLUMN instagram TEXT")
		db.Exec("ALTER TABLE organizations ADD COLUMN mastodon TEXT")
		db.Exec("ALTER TABLE organizations ADD COLUMN facebook TEXT")
		db.Exec("ALTER TABLE organizations ADD COLUMN contact_email TEXT")
		db.Exec("ALTER TABLE events ADD COLUMN workshop_difficulty TEXT DEFAULT ''")
		db.Exec("ALTER TABLE events ADD COLUMN booking_url TEXT DEFAULT ''")
		migrateUsersRoles()
		db.Exec(`CREATE TABLE IF NOT EXISTS verification_tokens (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		token TEXT UNIQUE NOT NULL,
		user_id INTEGER NOT NULL,
		channel TEXT NOT NULL,
		expires_at DATETIME NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
	)`)
		db.Exec("ALTER TABLE users ADD COLUMN telegram_chat_id TEXT")
		db.Exec(`CREATE TABLE IF NOT EXISTS contact_posts (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		event_id INTEGER NOT NULL,
		type TEXT NOT NULL CHECK(type IN ('ride_offer','ride_request','sleep_offer','sleep_request','ticket_offer','ticket_request')),
		city TEXT NOT NULL,
		persons INTEGER NOT NULL DEFAULT 1,
		message TEXT DEFAULT '',
		nickname TEXT NOT NULL,
		email TEXT NOT NULL DEFAULT '',
		telegram_username TEXT,
		email_verified INTEGER DEFAULT 0,
		verify_token TEXT UNIQUE,
		delete_token TEXT UNIQUE,
		expires_at DATETIME NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE
	)`)
		db.Exec("CREATE INDEX IF NOT EXISTS idx_contact_posts_event_id ON contact_posts(event_id)")
		db.Exec("ALTER TABLE events ADD COLUMN availability TEXT DEFAULT ''")
		db.Exec("ALTER TABLE events ADD COLUMN tickets_total INTEGER DEFAULT 0")
		db.Exec("ALTER TABLE events ADD COLUMN booking_enabled INTEGER DEFAULT 0")
		db.Exec(`CREATE TABLE IF NOT EXISTS bookings (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		event_id INTEGER NOT NULL,
		name TEXT NOT NULL,
		email TEXT NOT NULL,
		persons INTEGER NOT NULL DEFAULT 1,
		message TEXT DEFAULT '',
		status TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','confirmed','approved','checked_in','cancelled')),
		verify_token TEXT UNIQUE,
		qr_token TEXT UNIQUE,
		expires_at DATETIME NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE
	)`)
		db.Exec("CREATE INDEX IF NOT EXISTS idx_bookings_event_id ON bookings(event_id)")
		db.Exec("ALTER TABLE bookings ADD COLUMN lang TEXT NOT NULL DEFAULT ''")
		db.Exec("ALTER TABLE musicians ADD COLUMN wikidata_id TEXT")
		db.Exec("ALTER TABLE musicians ADD COLUMN country TEXT")
		db.Exec("ALTER TABLE musicians ADD COLUMN begin_year INTEGER")
		db.Exec("ALTER TABLE musicians ADD COLUMN biography TEXT")
		db.Exec("ALTER TABLE musicians ADD COLUMN members_json TEXT")
		db.Exec("ALTER TABLE musicians ADD COLUMN albums_json TEXT")
		db.Exec("ALTER TABLE musicians ADD COLUMN discogs_id TEXT")
		db.Exec("ALTER TABLE musicians ADD COLUMN spotify TEXT")
		db.Exec("ALTER TABLE musicians ADD COLUMN deezer TEXT")
		db.Exec("ALTER TABLE musicians ADD COLUMN genre TEXT")
		db.Exec("CREATE INDEX IF NOT EXISTS idx_event_musicians_musician_id ON event_musicians(musician_id)")
		db.Exec("CREATE INDEX IF NOT EXISTS idx_events_organization_id ON events(organization_id) WHERE organization_id IS NOT NULL")
		db.Exec("CREATE INDEX IF NOT EXISTS idx_events_end_time ON events(end_time)")
		db.Exec(`CREATE TABLE IF NOT EXISTS dances (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT UNIQUE NOT NULL
	)`)
		db.Exec(`CREATE TABLE IF NOT EXISTS event_dances (
		event_id INTEGER NOT NULL,
		dance_id INTEGER NOT NULL,
		PRIMARY KEY (event_id, dance_id),
		FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE,
		FOREIGN KEY (dance_id) REFERENCES dances(id) ON DELETE CASCADE
	)`)
		db.Exec(`CREATE TABLE IF NOT EXISTS event_tags (
		event_id INTEGER NOT NULL,
		tag TEXT NOT NULL,
		PRIMARY KEY (event_id, tag),
		FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE
	)`)
		db.Exec("CREATE INDEX IF NOT EXISTS idx_event_tags_tag ON event_tags(tag, event_id)")
		db.Exec(`INSERT OR IGNORE INTO event_tags (event_id, tag)
		SELECT e.id, j.value FROM events e, json_each(e.tags) j WHERE j.value != ''`)
		for _, name := range []string{"balfolk", "bretonic", "swedish", "occitan", "balkan", "israelic", "tango", "forro", "salsa", "social dance"} {
			db.Exec("INSERT OR IGNORE INTO dances (name) VALUES (?)", name)
		}
		db.Exec(`CREATE TABLE IF NOT EXISTS fetch_source_dances (
		fetch_source_id INTEGER NOT NULL,
		dance_id INTEGER NOT NULL,
		PRIMARY KEY (fetch_source_id, dance_id),
		FOREIGN KEY (fetch_source_id) REFERENCES fetch_sources(id) ON DELETE CASCADE,
		FOREIGN KEY (dance_id) REFERENCES dances(id) ON DELETE CASCADE
	)`)
		db.Exec(`INSERT OR IGNORE INTO fetch_source_dances (fetch_source_id, dance_id)
		SELECT fs.id, CAST(j.value AS INTEGER)
		FROM fetch_sources fs, json_each(COALESCE(fs.dance_ids,'[]')) j
		JOIN dances d ON d.id = CAST(j.value AS INTEGER)
		WHERE fs.dance_ids IS NOT NULL AND fs.dance_ids != '[]'`)
		migrateLocationsLatLng()
		db.Exec("ALTER TABLE events ADD COLUMN changed_at INTEGER")
		db.Exec("ALTER TABLE events ADD COLUMN changed_by TEXT DEFAULT ''")
		db.Exec("ALTER TABLE events ADD COLUMN fetch_source_id INTEGER REFERENCES fetch_sources(id) ON DELETE SET NULL")
		db.Exec(`CREATE TABLE IF NOT EXISTS location_organizations (
		location_id INTEGER NOT NULL,
		organization_id INTEGER NOT NULL,
		PRIMARY KEY (location_id, organization_id),
		FOREIGN KEY (location_id) REFERENCES locations(id) ON DELETE CASCADE,
		FOREIGN KEY (organization_id) REFERENCES organizations(id) ON DELETE CASCADE
	)`)
		db.Exec(`INSERT OR IGNORE INTO location_organizations (location_id, organization_id)
		SELECT id, organization_id FROM locations WHERE organization_id IS NOT NULL`)
		// Drop stale columns now superseded by join tables. Errors are silently
		// ignored (column already gone, or SQLite < 3.35 — neither is harmful).
		db.Exec("ALTER TABLE locations DROP COLUMN organization_id")
		db.Exec("ALTER TABLE fetch_sources DROP COLUMN dance_ids")
		// Indexes missing from earlier migrations
		db.Exec("CREATE INDEX IF NOT EXISTS idx_org_members_user_id ON organization_members(user_id)")
		db.Exec("CREATE INDEX IF NOT EXISTS idx_location_organizations_org_id ON location_organizations(organization_id)")
		db.Exec("CREATE INDEX IF NOT EXISTS idx_locations_town ON locations(town)")
		db.Exec("ALTER TABLE fetch_sources ADD COLUMN last_result TEXT") // no-op if already present
		db.Exec("ALTER TABLE contact_posts ADD COLUMN telegram_username TEXT")
		db.Exec("ALTER TABLE contact_posts ADD COLUMN poster_telegram_chat_id TEXT")
		db.Exec(`CREATE TABLE IF NOT EXISTS contact_requests (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		post_id INTEGER NOT NULL,
		sender_email TEXT NOT NULL DEFAULT '',
		sender_telegram TEXT NOT NULL DEFAULT '',
		message TEXT NOT NULL,
		verify_token TEXT UNIQUE,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		expires_at INTEGER NOT NULL,
		FOREIGN KEY (post_id) REFERENCES contact_posts(id) ON DELETE CASCADE
	)`)
		migrateContactPostsCheckConstraint()
		db.Exec("ALTER TABLE timetable_entries ADD COLUMN musician_id INTEGER REFERENCES musicians(id) ON DELETE SET NULL")
		db.Exec("CREATE INDEX IF NOT EXISTS idx_events_created_at ON events(created_at)")
		db.Exec("ALTER TABLE events ADD COLUMN suggester_email TEXT DEFAULT ''")
		db.Exec("ALTER TABLE events ADD COLUMN suggestion_token TEXT")
		db.Exec("CREATE INDEX IF NOT EXISTS idx_events_suggestion_token ON events(suggestion_token)")
		db.Exec(`CREATE TABLE IF NOT EXISTS pending_registrations (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		verification_token TEXT UNIQUE NOT NULL,
		approval_token     TEXT UNIQUE NOT NULL,
		username           TEXT NOT NULL,
		email              TEXT NOT NULL,
		password_hash      TEXT NOT NULL,
		reg_type           TEXT NOT NULL CHECK(reg_type IN ('join_org','new_org')),
		org_id             INTEGER,
		org_name           TEXT DEFAULT '',
		org_description    TEXT DEFAULT '',
		org_website        TEXT DEFAULT '',
		org_contact_email  TEXT DEFAULT '',
		org_actor_name     TEXT DEFAULT '',
		verification_channel TEXT NOT NULL CHECK(verification_channel IN ('email','telegram','none')),
		telegram           TEXT DEFAULT '',
		telegram_chat_id   TEXT DEFAULT '',
		verified           INTEGER DEFAULT 0,
		created_at         DATETIME DEFAULT CURRENT_TIMESTAMP,
		expires_at         INTEGER NOT NULL,
		FOREIGN KEY (org_id) REFERENCES organizations(id) ON DELETE CASCADE
	)`)
		// Drop indexes made redundant by UNIQUE constraints or composite-PK leading-column coverage.
		db.Exec("DROP INDEX IF EXISTS idx_verification_tokens_token")
		db.Exec("DROP INDEX IF EXISTS idx_magic_login_tokens_token")
		db.Exec("DROP INDEX IF EXISTS idx_invite_links_token")
		db.Exec("DROP INDEX IF EXISTS idx_contact_posts_verify_token")
		db.Exec("DROP INDEX IF EXISTS idx_contact_requests_verify_token")
		db.Exec("DROP INDEX IF EXISTS idx_bookings_verify_token")
		db.Exec("DROP INDEX IF EXISTS idx_bookings_qr_token")
		db.Exec("DROP INDEX IF EXISTS idx_event_locations_event_id")
		db.Exec("DROP INDEX IF EXISTS idx_event_musicians_event_id")
		db.Exec("DROP INDEX IF EXISTS idx_event_dances_event_id")
		db.Exec("DROP INDEX IF EXISTS idx_fetch_source_dances_source_id")
		db.Exec("DROP INDEX IF EXISTS idx_pending_reg_verification_token")
		db.Exec("DROP INDEX IF EXISTS idx_pending_reg_approval_token")
		// #192: composite index for time-range queries.
		db.Exec("CREATE INDEX IF NOT EXISTS idx_events_time_range ON events(start_time, end_time)")
		// #193: convert expires_at and other timestamp fields from RFC3339 text to unix epoch integer.
		// strftime('%s', ...) understands ISO 8601 / RFC3339 format; typeof()='text' guards are
		// idempotent — rows already stored as integers are left unchanged.
		db.Exec("UPDATE tokens SET expires_at = CAST(strftime('%s', expires_at) AS INTEGER) WHERE typeof(expires_at) = 'text'")
		db.Exec("UPDATE tokens SET last_seen_at = CAST(strftime('%s', last_seen_at) AS INTEGER) WHERE last_seen_at IS NOT NULL AND typeof(last_seen_at) = 'text'")
		db.Exec("UPDATE verification_tokens SET expires_at = CAST(strftime('%s', expires_at) AS INTEGER) WHERE typeof(expires_at) = 'text'")
		db.Exec("UPDATE magic_login_tokens SET expires_at = CAST(strftime('%s', expires_at) AS INTEGER) WHERE typeof(expires_at) = 'text'")
		db.Exec("UPDATE invite_links SET expires_at = CAST(strftime('%s', expires_at) AS INTEGER) WHERE typeof(expires_at) = 'text'")
		db.Exec("UPDATE invite_links SET used_at = CAST(strftime('%s', used_at) AS INTEGER) WHERE used_at IS NOT NULL AND typeof(used_at) = 'text'")
		db.Exec("UPDATE api_keys SET expires_at = CAST(strftime('%s', expires_at) AS INTEGER) WHERE expires_at IS NOT NULL AND typeof(expires_at) = 'text'")
		db.Exec("UPDATE contact_posts SET expires_at = CAST(strftime('%s', expires_at) AS INTEGER) WHERE typeof(expires_at) = 'text'")
		db.Exec("UPDATE contact_requests SET expires_at = CAST(strftime('%s', expires_at) AS INTEGER) WHERE typeof(expires_at) = 'text'")
		db.Exec("UPDATE bookings SET expires_at = CAST(strftime('%s', expires_at) AS INTEGER) WHERE typeof(expires_at) = 'text'")
		db.Exec("UPDATE pending_registrations SET expires_at = CAST(strftime('%s', expires_at) AS INTEGER) WHERE typeof(expires_at) = 'text'")
		db.Exec("UPDATE fetch_sources SET last_fetched_at = CAST(strftime('%s', last_fetched_at) AS INTEGER) WHERE last_fetched_at IS NOT NULL AND typeof(last_fetched_at) = 'text'")
		db.Exec("UPDATE users SET failed_login_since = CAST(strftime('%s', failed_login_since) AS INTEGER) WHERE failed_login_since IS NOT NULL AND typeof(failed_login_since) = 'text'")
		db.Exec("UPDATE users SET last_magic_sent_at = CAST(strftime('%s', last_magic_sent_at) AS INTEGER) WHERE last_magic_sent_at IS NOT NULL AND typeof(last_magic_sent_at) = 'text'")
		// #195: drop legacy events.tags column; event_tags join table is the source of truth.
		db.Exec("ALTER TABLE events DROP COLUMN tags")
		// #208: canonical tags vocabulary table.
		db.Exec(`CREATE TABLE IF NOT EXISTS tags (
		slug     TEXT PRIMARY KEY,
		name     TEXT NOT NULL,
		category TEXT NOT NULL CHECK(category IN ('format','level','type'))
	)`)
		// Seeding moved to seedDefaultTags() (#1173, called unconditionally
		// near the end of this function) — it upserts from tags.yaml, so an
		// old DB applying v1 for the first time here still ends up with the
		// current vocabulary (plus emoji/home_group/color/sort_order, which
		// this table didn't have columns for yet at the time v1 was written).
		// #209: remap free-text event_tags rows to canonical slugs; delete the rest.
		// OR IGNORE skips rows where the rename would duplicate an existing (event_id, slug) pair.
		db.Exec("UPDATE OR IGNORE event_tags SET tag = 'bal-folk'     WHERE lower(tag) IN ('balfolk','bal folk','bal-folk','bal folk festival')")
		db.Exec("UPDATE OR IGNORE event_tags SET tag = 'fest-noz'     WHERE lower(tag) IN ('fest noz','fest-noz','festnoz','dañserlà')")
		db.Exec("UPDATE OR IGNORE event_tags SET tag = 'session'      WHERE lower(tag) = 'session'")
		db.Exec("UPDATE OR IGNORE event_tags SET tag = 'concert'      WHERE lower(tag) IN ('konzert','concert')")
		db.Exec("UPDATE OR IGNORE event_tags SET tag = 'festival'     WHERE lower(tag) = 'festival'")
		db.Exec("UPDATE OR IGNORE event_tags SET tag = 'open-air'     WHERE lower(tag) IN ('open air','open-air','open air bal folk')")
		db.Exec("UPDATE OR IGNORE event_tags SET tag = 'ball'         WHERE lower(tag) = 'ball'")
		db.Exec("UPDATE OR IGNORE event_tags SET tag = 'workshop'     WHERE lower(tag) IN ('workshop','tanzworkshops','workshops','lernabend/-nachmittag')")
		db.Exec("UPDATE OR IGNORE event_tags SET tag = 'music-course' WHERE lower(tag) IN ('musikkurs','musikerkurs','instrumenten-workshops','music course')")
		db.Exec("DELETE FROM event_tags WHERE tag NOT IN (SELECT slug FROM tags)")
		// #196: add FK constraints on events.organization_id and fetch_source_id.
		migrateEventsFK()
		// #197: add CHECK constraint on invite_links.role.
		migrateInviteLinksRole()
		// #213: add country_code and region to locations.
		db.Exec("ALTER TABLE locations ADD COLUMN country_code TEXT")
		db.Exec("ALTER TABLE locations ADD COLUMN region TEXT")
		// #215: add osm_id and osm_type to locations.
		db.Exec("ALTER TABLE locations ADD COLUMN osm_id INTEGER")
		db.Exec("ALTER TABLE locations ADD COLUMN osm_type TEXT")
		db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_locations_osm ON locations(osm_type, osm_id) WHERE osm_id IS NOT NULL")
		// #221: move music-course and workshop from type→format; remove ball tag.
		db.Exec("UPDATE tags SET category = 'format' WHERE slug IN ('music-course', 'workshop')")
		db.Exec("DELETE FROM event_tags WHERE tag = 'ball'")
		db.Exec("DELETE FROM tags WHERE slug = 'ball'")
		// #214: normalize free-text country to ISO 3166-1 alpha-2.
		for _, row := range []struct{ code, country string }{
			{"AD", "Andorra"},
			{"AT", "Austria"}, {"AT", "Österreich"}, {"AT", "Oesterreich"},
			{"BE", "Belgium"}, {"BE", "Belgique"}, {"BE", "België"},
			{"CH", "Switzerland"}, {"CH", "Schweiz"}, {"CH", "Suisse"}, {"CH", "Svizzera"},
			{"CZ", "Czech Republic"}, {"CZ", "Czechia"}, {"CZ", "Tschechien"},
			{"DE", "Germany"}, {"DE", "Deutschland"}, {"DE", "germany"}, {"DE", "de"},
			{"DK", "Denmark"}, {"DK", "Dänemark"}, {"DK", "Danmark"},
			{"ES", "Spain"}, {"ES", "España"}, {"ES", "Spanien"},
			{"FI", "Finland"}, {"FI", "Finnland"},
			{"FR", "France"}, {"FR", "france"}, {"FR", "fr"},
			{"GB", "United Kingdom"}, {"GB", "UK"}, {"GB", "Great Britain"},
			{"HR", "Croatia"}, {"HR", "Kroatien"},
			{"HU", "Hungary"}, {"HU", "Ungarn"}, {"HU", "Magyarország"},
			{"IE", "Ireland"}, {"IE", "Irland"},
			{"IT", "Italy"}, {"IT", "Italien"}, {"IT", "Italia"},
			{"LU", "Luxembourg"}, {"LU", "Luxemburg"},
			{"NL", "Netherlands"}, {"NL", "Niederlande"}, {"NL", "Nederland"},
			{"NO", "Norway"}, {"NO", "Norwegen"}, {"NO", "Norge"},
			{"PL", "Poland"}, {"PL", "Polen"},
			{"PT", "Portugal"},
			{"RO", "Romania"}, {"RO", "Rumänien"},
			{"SE", "Sweden"}, {"SE", "Schweden"}, {"SE", "Sverige"},
			{"SI", "Slovenia"}, {"SI", "Slowenien"},
			{"SK", "Slovakia"}, {"SK", "Slowakei"},
			{"US", "United States"}, {"US", "USA"},
		} {
			db.Exec("UPDATE locations SET country_code = ? WHERE country_code IS NULL AND country = ?", row.code, row.country)
		}
		// #229: food and drink availability fields.
		db.Exec("ALTER TABLE events ADD COLUMN food TEXT DEFAULT ''")
		db.Exec("ALTER TABLE events ADD COLUMN drink TEXT DEFAULT ''")
		// #248: backfill bal-folk tag for events with has_ball=1 that lost it when ball tag was deleted.
		db.Exec("INSERT OR IGNORE INTO event_tags (event_id, tag) SELECT id, 'bal-folk' FROM events WHERE has_ball = 1")
		// #342: template integration for fetch sources.
		db.Exec("ALTER TABLE fetch_sources ADD COLUMN template_id INTEGER REFERENCES event_templates(id) ON DELETE SET NULL")
		db.Exec("ALTER TABLE fetch_sources ADD COLUMN template_mode TEXT NOT NULL DEFAULT ''")
		// #366: per-org and per-location markdown notes.
		db.Exec("ALTER TABLE organizations ADD COLUMN notes_md TEXT")
		db.Exec("ALTER TABLE locations ADD COLUMN notes_md TEXT")
		// #367-370: location accessibility flags (replaced by attributes JSON in next migration).
		db.Exec("ALTER TABLE locations ADD COLUMN wheelchair_accessible INTEGER NOT NULL DEFAULT 0")
		db.Exec("ALTER TABLE locations ADD COLUMN hearing_loop INTEGER NOT NULL DEFAULT 0")
		db.Exec("ALTER TABLE locations ADD COLUMN visual_support INTEGER NOT NULL DEFAULT 0")
		// attributes JSON replaces individual boolean columns on locations; events get overrides.
		db.Exec("ALTER TABLE locations ADD COLUMN attributes TEXT")
		db.Exec("ALTER TABLE events ADD COLUMN attributes TEXT")
		db.Exec("ALTER TABLE locations DROP COLUMN wheelchair_accessible")
		db.Exec("ALTER TABLE locations DROP COLUMN hearing_loop")
		db.Exec("ALTER TABLE locations DROP COLUMN visual_support")
		db.Exec("ALTER TABLE organizations ADD COLUMN contact_name TEXT")
		db.Exec("ALTER TABLE events ADD COLUMN contact_name TEXT")
		db.Exec("ALTER TABLE events ADD COLUMN contact_email TEXT")
		// #377: parking space tag for locations.
		db.Exec("ALTER TABLE locations ADD COLUMN parking TEXT")
		// #378: floor/ground condition for locations and events.
		db.Exec("ALTER TABLE locations ADD COLUMN floor_condition TEXT")
		db.Exec("ALTER TABLE events ADD COLUMN floor_condition TEXT")
		// Add no_street_shoes boolean field to locations
		db.Exec("ALTER TABLE locations ADD COLUMN no_street_shoes INTEGER DEFAULT 0")
		// #380: WebAuthn passkey credentials and challenge sessions.
		db.Exec(`CREATE TABLE IF NOT EXISTS webauthn_credentials (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		credential_id BLOB NOT NULL UNIQUE,
		public_key BLOB NOT NULL,
		sign_count INTEGER NOT NULL DEFAULT 0,
		aaguid BLOB,
		name TEXT NOT NULL DEFAULT 'Passkey',
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	)`)
		db.Exec(`CREATE TABLE IF NOT EXISTS webauthn_sessions (
		id TEXT PRIMARY KEY,
		data TEXT NOT NULL,
		expires_at INTEGER NOT NULL
	)`)
		// #385: user_id on contact_posts for logged-in poster association.
		db.Exec("ALTER TABLE contact_posts ADD COLUMN user_id INTEGER REFERENCES users(id)")
		// #386: replace verify_token + delete_token with a single manage_token.
		db.Exec("ALTER TABLE contact_posts ADD COLUMN manage_token TEXT")
		db.Exec("UPDATE contact_posts SET manage_token = COALESCE(delete_token, lower(hex(randomblob(16)))) WHERE manage_token IS NULL")
		db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_contact_posts_manage_token ON contact_posts(manage_token)")
		db.Exec("ALTER TABLE contact_posts DROP COLUMN verify_token")
		db.Exec("ALTER TABLE contact_posts DROP COLUMN delete_token")
		// #391: add lost_item / found_item post types; rebuild CHECK constraint if needed.
		migrateContactPostsLostFound()
		// #392: preset username/email on invite_links for registration-via-invite flow.
		db.Exec("ALTER TABLE invite_links ADD COLUMN preset_username TEXT")
		db.Exec("ALTER TABLE invite_links ADD COLUMN preset_email TEXT")
		// pending_registrations.description — motivation text shown to admin during approval.
		db.Exec("ALTER TABLE pending_registrations ADD COLUMN description TEXT DEFAULT ''")
		// Drop password_hash — no longer stored at registration time; credential setup
		// happens via the invite link after admin approval.
		db.Exec("ALTER TABLE pending_registrations DROP COLUMN password_hash")
		// #393: replace username with email identity + display_name.
		migrateUsersDropUsername()
		db.Exec("ALTER TABLE invite_links DROP COLUMN preset_username")
		db.Exec("ALTER TABLE pending_registrations DROP COLUMN username")
		// #394: changed_by_id FK on events.
		db.Exec("ALTER TABLE events ADD COLUMN changed_by_id INTEGER REFERENCES users(id)")
		db.Exec("UPDATE events SET changed_by_id = (SELECT id FROM users WHERE username = events.changed_by) WHERE changed_by IS NOT NULL AND changed_by != '' AND changed_by != 'fetch'")
		// Store authenticator flags (BackupEligible/BackupState) so FinishLogin can verify flag consistency.
		db.Exec("ALTER TABLE webauthn_credentials ADD COLUMN flags INTEGER NOT NULL DEFAULT 0")
		// #395: email Message-ID for bounce correlation; delivery_failed flag on verification tokens.
		db.Exec("ALTER TABLE verification_tokens ADD COLUMN message_id TEXT NOT NULL DEFAULT ''")
		db.Exec("ALTER TABLE verification_tokens ADD COLUMN delivery_failed INTEGER NOT NULL DEFAULT 0")
		db.Exec("ALTER TABLE pending_registrations ADD COLUMN message_id TEXT NOT NULL DEFAULT ''")
		// #398: created_by_id tracks which user created an event or musician.
		db.Exec("ALTER TABLE events ADD COLUMN created_by_id INTEGER REFERENCES users(id)")
		db.Exec("ALTER TABLE musicians ADD COLUMN created_by_id INTEGER REFERENCES users(id)")
		// #342 fix: remove the FK on fetch_sources.template_id that pointed to
		// event_templates — that table lives in web.db, not calendar.db, so the FK
		// breaks every INSERT into fetch_sources when foreign_keys=ON.
		migrateFetchSourcesDropTemplatesFK()
		// #419: store template JSON directly in fetch_sources so the importer can
		// apply it without querying event_templates (which is in web.db, not calendar.db).
		db.Exec("ALTER TABLE fetch_sources ADD COLUMN template_data TEXT")
		mark(1)
	} // end v1

	// Safety net: ensure musicians.created_by_id exists even if v1 was pre-marked
	// before this ALTER TABLE was added to the v1 block.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('musicians') WHERE name='created_by_id'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE musicians ADD COLUMN created_by_id INTEGER REFERENCES users(id)")
		}
	}
	// Safety net: ensure instructors.created_by_id exists even if v8 was
	// pre-marked before this ALTER TABLE was added to the v8 block.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('instructors') WHERE name='created_by_id'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE instructors ADD COLUMN created_by_id INTEGER REFERENCES users(id)")
		}
	}

	db.Exec("ALTER TABLE invite_links ADD COLUMN invite_type TEXT NOT NULL DEFAULT 'link'")
	db.Exec("ALTER TABLE pending_registrations ADD COLUMN org_actor_name TEXT DEFAULT ''")
	db.Exec("ALTER TABLE pending_registrations ADD COLUMN approved INTEGER DEFAULT 0")
	db.Exec("ALTER TABLE pending_registrations ADD COLUMN approved_invite_url TEXT DEFAULT ''")

	// v2: #425 email optional, discoverable passkey login.
	if !applied(2) {
		migrateUsersEmailOptional() // rebuilds the table in its own transaction
	}
	migrate(2, func(tx *sql.Tx) error {
		// Clean up placeholder users from interrupted passkey registrations (begin without finish).
		return execAll(tx, `DELETE FROM users WHERE password_hash='' AND role != 'admin'
		         AND id NOT IN (SELECT user_id FROM webauthn_credentials)
		         AND id NOT IN (SELECT user_id FROM tokens)
		         AND created_at < datetime('now','-1 day')`)
	})

	if !applied(3) {
		db.Exec("ALTER TABLE pending_registrations ADD COLUMN user_id INTEGER REFERENCES users(id)")
		mark(3)
	}
	// v4: #463 geohash on locations, #464 location_geohash on events,
	//     #469 wikidata/MB place ID on locations, #471 wikidata on orgs,
	//     #477 updated_at on musicians/locations/organizations.
	migrate(4, func(tx *sql.Tx) error {
		for _, c := range [][2]string{
			{"locations", "geohash TEXT"}, {"locations", "wikidata_id TEXT"}, {"locations", "mb_place_id TEXT"},
			{"events", "location_geohash TEXT"}, {"organizations", "wikidata_id TEXT"},
			{"musicians", "updated_at INTEGER"}, {"locations", "updated_at INTEGER"}, {"organizations", "updated_at INTEGER"},
		} {
			if err := addColumn(tx, c[0], c[1]); err != nil {
				return err
			}
		}
		return execAll(tx,
			"CREATE INDEX IF NOT EXISTS idx_events_location_geohash ON events(location_geohash)",
			"UPDATE musicians SET updated_at = strftime('%s', created_at) WHERE updated_at IS NULL",
			"UPDATE locations SET updated_at = strftime('%s', created_at) WHERE updated_at IS NULL",
			"UPDATE organizations SET updated_at = strftime('%s', created_at) WHERE updated_at IS NULL")
	})

	// v5: event_series table and series_id FK on events.
	if !applied(5) {
		db.Exec(`CREATE TABLE IF NOT EXISTS event_series (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			slug TEXT UNIQUE NOT NULL,
			title TEXT NOT NULL,
			description TEXT DEFAULT '',
			organization_id INTEGER REFERENCES organizations(id) ON DELETE SET NULL,
			default_location_id INTEGER REFERENCES locations(id) ON DELETE SET NULL,
			default_start_time TEXT DEFAULT '',
			default_end_time TEXT DEFAULT '',
			invite_token TEXT UNIQUE,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at INTEGER DEFAULT 0
		)`)
		db.Exec("ALTER TABLE events ADD COLUMN series_id INTEGER REFERENCES event_series(id) ON DELETE SET NULL")
		mark(5)
	}
	// v6: location aliases for feed deduplication.
	if !applied(6) {
		db.Exec("ALTER TABLE locations ADD COLUMN aliases TEXT NOT NULL DEFAULT '[]'")
		mark(6)
	}
	// v7: TOTP support — totp_secret stores the active secret, totp_pending the unconfirmed one.
	if !applied(7) {
		db.Exec("ALTER TABLE users ADD COLUMN totp_secret TEXT")
		db.Exec("ALTER TABLE users ADD COLUMN totp_pending TEXT")
		mark(7)
	}
	// v8: instructors table and event_instructors join table.
	if !applied(8) {
		db.Exec(`CREATE TABLE IF NOT EXISTS instructors (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL,
			bio TEXT,
			website TEXT,
			email TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`)
		db.Exec(`CREATE TABLE IF NOT EXISTS event_instructors (
			event_id INTEGER NOT NULL,
			instructor_id INTEGER NOT NULL,
			PRIMARY KEY (event_id, instructor_id),
			FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE,
			FOREIGN KEY (instructor_id) REFERENCES instructors(id) ON DELETE CASCADE
		)`)
		db.Exec("ALTER TABLE instructors ADD COLUMN created_by_id INTEGER REFERENCES users(id)")
		mark(8)
	}
	// v9: entry_type column on timetable_entries (bal/workshop).
	if !applied(9) {
		db.Exec("ALTER TABLE timetable_entries ADD COLUMN entry_type TEXT NOT NULL DEFAULT 'bal' CHECK(entry_type IN ('bal', 'workshop'))")
		mark(9)
	}
	// v10: totp_used_codes table for TOTP replay prevention.
	if !applied(10) {
		db.Exec(`CREATE TABLE IF NOT EXISTS totp_used_codes (
			user_id    INTEGER NOT NULL,
			code       TEXT NOT NULL,
			expires_at INTEGER NOT NULL,
			PRIMARY KEY (user_id, code)
		)`)
		mark(10)
	}
	// Safety net: ensure totp_used_codes table exists even if v10 was pre-marked.
	{
		db.Exec(`CREATE TABLE IF NOT EXISTS totp_used_codes (
			user_id    INTEGER NOT NULL,
			code       TEXT NOT NULL,
			expires_at INTEGER NOT NULL,
			PRIMARY KEY (user_id, code)
		)`)
	}

	// v11: rooms table (named sub-locations) and events.room_id FK.
	if !applied(11) {
		db.Exec(`CREATE TABLE IF NOT EXISTS rooms (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			location_id INTEGER NOT NULL REFERENCES locations(id) ON DELETE CASCADE,
			name TEXT NOT NULL
		)`)
		db.Exec(`CREATE INDEX IF NOT EXISTS idx_rooms_location_id ON rooms(location_id)`)
		db.Exec(`ALTER TABLE events ADD COLUMN room_id INTEGER REFERENCES rooms(id) ON DELETE SET NULL`)
		mark(11)
	}
	// Safety net: ensure rooms table and events.room_id exist even if v11 was pre-marked.
	{
		db.Exec(`CREATE TABLE IF NOT EXISTS rooms (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			location_id INTEGER NOT NULL REFERENCES locations(id) ON DELETE CASCADE,
			name TEXT NOT NULL
		)`)
		db.Exec(`CREATE INDEX IF NOT EXISTS idx_rooms_location_id ON rooms(location_id)`)
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='room_id'").Scan(&n)
		if n == 0 {
			db.Exec(`ALTER TABLE events ADD COLUMN room_id INTEGER REFERENCES rooms(id) ON DELETE SET NULL`)
		}
	}
	// v12: event_series.template_data — rich per-series defaults (pricing, tags,
	// dances, food/drink, floor_condition, attributes, contact, booking,
	// timetable) applied to every occurrence created via addSeriesDate/createSeries.
	if !applied(12) {
		db.Exec(`ALTER TABLE event_series ADD COLUMN template_data TEXT NOT NULL DEFAULT '{}'`)
		mark(12)
	}
	// Safety net: ensure event_series.template_data exists even if v12 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('event_series') WHERE name='template_data'").Scan(&n)
		if n == 0 {
			db.Exec(`ALTER TABLE event_series ADD COLUMN template_data TEXT NOT NULL DEFAULT '{}'`)
		}
	}
	// v13: musicians.email — admin-only contact address, mirroring instructors.email.
	if !applied(13) {
		db.Exec(`ALTER TABLE musicians ADD COLUMN email TEXT`)
		mark(13)
	}
	// Safety net: ensure musicians.email exists even if v13 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('musicians') WHERE name='email'").Scan(&n)
		if n == 0 {
			db.Exec(`ALTER TABLE musicians ADD COLUMN email TEXT`)
		}
	}
	// v14: event_series.musician_id/instructor_id — let a series be owned
	// directly by a musician or instructor instead of only an organization
	// (e.g. an instructor's VHS dance course with no org involved).
	if !applied(14) {
		db.Exec(`ALTER TABLE event_series ADD COLUMN musician_id INTEGER REFERENCES musicians(id) ON DELETE SET NULL`)
		db.Exec(`ALTER TABLE event_series ADD COLUMN instructor_id INTEGER REFERENCES instructors(id) ON DELETE SET NULL`)
		mark(14)
	}
	// Safety net: ensure event_series.musician_id/instructor_id exist even if v14 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('event_series') WHERE name='musician_id'").Scan(&n)
		if n == 0 {
			db.Exec(`ALTER TABLE event_series ADD COLUMN musician_id INTEGER REFERENCES musicians(id) ON DELETE SET NULL`)
		}
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('event_series') WHERE name='instructor_id'").Scan(&n)
		if n == 0 {
			db.Exec(`ALTER TABLE event_series ADD COLUMN instructor_id INTEGER REFERENCES instructors(id) ON DELETE SET NULL`)
		}
	}
	// v15: #687 parent-child locations. A room is now a normal locations row
	// with parent_id set, inheriting address/coordinates from its parent at
	// read time (resolvedLocation()) rather than copying them in. Migrates
	// the old rooms table (name-only sub-locations) into locations, repoints
	// events.room_id onto events.location_id, then drops rooms/room_id.
	migrate(15, moveRoomsToLocations)

	// Safety net: ensure locations.parent_id exists even if v15 was
	// pre-marked (legacy schema_migrations gap). The geohash index is v72's.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('locations') WHERE name='parent_id'").Scan(&n)
		if n == 0 {
			db.Exec(`ALTER TABLE locations ADD COLUMN parent_id INTEGER REFERENCES locations(id) ON DELETE CASCADE`)
		}
		db.Exec(`CREATE INDEX IF NOT EXISTS idx_locations_parent_id ON locations(parent_id)`)
	}
	// Safety net: the same move when v15 was pre-marked without it. Does
	// nothing once the old table and column are gone.
	if err := inTx(moveRoomsToLocations); err != nil {
		logging.Errorf("migration 15 (rooms), retried at the next start: %v", err)
	}
	// v16: add informal capacity (max people) and size_sqm (floor area) fields
	// to locations, shown as optional hints on any location or room (#875).
	if !applied(16) {
		db.Exec(`ALTER TABLE locations ADD COLUMN capacity INTEGER`)
		db.Exec(`ALTER TABLE locations ADD COLUMN size_sqm INTEGER`)
		mark(16)
	}
	// Safety net: ensure locations.capacity/size_sqm exist even if v16 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('locations') WHERE name='capacity'").Scan(&n)
		if n == 0 {
			db.Exec(`ALTER TABLE locations ADD COLUMN capacity INTEGER`)
		}
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('locations') WHERE name='size_sqm'").Scan(&n)
		if n == 0 {
			db.Exec(`ALTER TABLE locations ADD COLUMN size_sqm INTEGER`)
		}
	}
	// v17: add plan_x/plan_y — a room's position (0-1 percentage) on its
	// parent building's site-plan image (#877).
	if !applied(17) {
		db.Exec(`ALTER TABLE locations ADD COLUMN plan_x REAL`)
		db.Exec(`ALTER TABLE locations ADD COLUMN plan_y REAL`)
		mark(17)
	}
	// Safety net: ensure locations.plan_x/plan_y exist even if v17 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('locations') WHERE name='plan_x'").Scan(&n)
		if n == 0 {
			db.Exec(`ALTER TABLE locations ADD COLUMN plan_x REAL`)
		}
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('locations') WHERE name='plan_y'").Scan(&n)
		if n == 0 {
			db.Exec(`ALTER TABLE locations ADD COLUMN plan_y REAL`)
		}
	}
	// v18: instructor_id on timetable_entries, so a slot can record who's
	// teaching it (distinct from musician_id, who's playing) (#891).
	if !applied(18) {
		db.Exec("ALTER TABLE timetable_entries ADD COLUMN instructor_id INTEGER REFERENCES instructors(id) ON DELETE SET NULL")
		db.Exec("CREATE INDEX IF NOT EXISTS idx_timetable_entries_instructor_id ON timetable_entries(instructor_id)")
		mark(18)
	}
	// Safety net: ensure timetable_entries.instructor_id (and its index) exist
	// even if v18 was pre-marked by createTables()'s catch-all schema_migrations
	// insert (createTables() itself can't create this index unconditionally: on
	// an existing DB the column doesn't exist yet at that point, which would
	// abort the whole schema script with "no such column").
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('timetable_entries') WHERE name='instructor_id'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE timetable_entries ADD COLUMN instructor_id INTEGER REFERENCES instructors(id) ON DELETE SET NULL")
		}
		db.Exec("CREATE INDEX IF NOT EXISTS idx_timetable_entries_instructor_id ON timetable_entries(instructor_id)")
	}
	// v19: entry_date on timetable_entries, so a row can be pinned to a
	// specific day of a multi-day event (festival/workshop weekend) (#894).
	// NULL/empty means "same as the event's own start date" — the default
	// for all existing single-day events.
	if !applied(19) {
		db.Exec("ALTER TABLE timetable_entries ADD COLUMN entry_date TEXT")
		mark(19)
	}
	// Safety net: ensure timetable_entries.entry_date exists even if v19 was
	// pre-marked by createTables()'s catch-all schema_migrations insert.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('timetable_entries') WHERE name='entry_date'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE timetable_entries ADD COLUMN entry_date TEXT")
		}
	}
	// v20: image_ai_generated flag on events for KI-VO compliance labeling (#933).
	if !applied(20) {
		db.Exec("ALTER TABLE events ADD COLUMN image_ai_generated INTEGER DEFAULT 0")
		mark(20)
	}
	// v21: seed event_locations from events.location_id so all existing events
	// have their primary venue in the junction table. New events populate it in
	// insertEvent; re-assignments via setEventLocationRef also maintain it.
	migrate(21, func(tx *sql.Tx) error {
		return execAll(tx, `INSERT OR IGNORE INTO event_locations (event_id, location_id)
			SELECT id, location_id FROM events WHERE location_id IN (SELECT id FROM locations)`)
	})

	// v22: external_syndication on organizations — JSON blob for per-platform
	// credentials (Eventbrite, social-dance.today, etc.) (#971).
	if !applied(22) {
		db.Exec("ALTER TABLE organizations ADD COLUMN external_syndication TEXT DEFAULT NULL")
		mark(22)
	}
	// Safety net: ensure column exists even if v22 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('organizations') WHERE name='external_syndication'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE organizations ADD COLUMN external_syndication TEXT DEFAULT NULL")
		}
	}
	// v23: external_sync on events — JSON blob tracking per-platform sync
	// status, external IDs and URLs (#971).
	if !applied(23) {
		db.Exec("ALTER TABLE events ADD COLUMN external_sync TEXT DEFAULT NULL")
		mark(23)
	}
	// Safety net: ensure column exists even if v23 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='external_sync'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE events ADD COLUMN external_sync TEXT DEFAULT NULL")
		}
	}
	// v24: store events.pricing/attributes as JSONB instead of text JSON (#978).
	// json_extract/json_each/json()/jsonb() all accept both formats interchangeably,
	// so this is a one-off backfill, not a breaking change — rows written before
	// this migration and rows written after (via the now-jsonb(?)-wrapped INSERT/
	// UPDATE call sites) coexist safely under the same read queries. jsonb() is
	// idempotent and NULL-safe, so this is also safe to re-run.
	migrate(24, func(tx *sql.Tx) error {
		// Only text is converted, so a second run changes nothing; one row with
		// unreadable JSON must not stop the others.
		return execAll(tx,
			"UPDATE events SET pricing = jsonb(pricing) WHERE typeof(pricing) = 'text' AND json_valid(pricing)",
			"UPDATE events SET attributes = jsonb(attributes) WHERE typeof(attributes) = 'text' AND json_valid(attributes)")
	})

	if !applied(25) {
		db.Exec(`CREATE TABLE IF NOT EXISTS contact_post_images (
			id              INTEGER PRIMARY KEY AUTOINCREMENT,
			contact_post_id INTEGER NOT NULL REFERENCES contact_posts(id) ON DELETE CASCADE,
			created_at      INTEGER NOT NULL DEFAULT (unixepoch())
		)`)
		db.Exec(`CREATE INDEX IF NOT EXISTS idx_contact_post_images_post_id ON contact_post_images(contact_post_id)`)
		mark(25)
	}
	// Safety net: ensure contact_post_images table exists even if v25 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='contact_post_images'").Scan(&n)
		if n == 0 {
			db.Exec(`CREATE TABLE IF NOT EXISTS contact_post_images (
				id              INTEGER PRIMARY KEY AUTOINCREMENT,
				contact_post_id INTEGER NOT NULL REFERENCES contact_posts(id) ON DELETE CASCADE,
				created_at      INTEGER NOT NULL DEFAULT (unixepoch())
			)`)
			db.Exec(`CREATE INDEX IF NOT EXISTS idx_contact_post_images_post_id ON contact_post_images(contact_post_id)`)
		}
	}
	if !applied(26) {
		db.Exec(`CREATE TABLE IF NOT EXISTS verified_email_sessions (
			id              INTEGER PRIMARY KEY AUTOINCREMENT,
			token_hash      TEXT    NOT NULL UNIQUE,
			email           TEXT    NOT NULL,
			nickname        TEXT    NOT NULL DEFAULT '',
			created_at      INTEGER NOT NULL DEFAULT (unixepoch()),
			absolute_expiry INTEGER NOT NULL,
			expires_at      INTEGER NOT NULL,
			last_seen_at    INTEGER NOT NULL DEFAULT (unixepoch())
		)`)
		db.Exec(`CREATE TABLE IF NOT EXISTS verified_email_session_renew_tokens (
			token_hash TEXT    PRIMARY KEY,
			email      TEXT    NOT NULL,
			expires_at INTEGER NOT NULL
		)`)
		db.Exec("ALTER TABLE contact_posts ADD COLUMN board_session_id INTEGER")
		mark(26)
	}
	// Safety net: ensure v26 tables exist even if migration was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='verified_email_sessions'").Scan(&n)
		if n == 0 {
			db.Exec(`CREATE TABLE IF NOT EXISTS verified_email_sessions (
				id              INTEGER PRIMARY KEY AUTOINCREMENT,
				token_hash      TEXT    NOT NULL UNIQUE,
				email           TEXT    NOT NULL,
				nickname        TEXT    NOT NULL DEFAULT '',
				created_at      INTEGER NOT NULL DEFAULT (unixepoch()),
				absolute_expiry INTEGER NOT NULL,
				expires_at      INTEGER NOT NULL,
				last_seen_at    INTEGER NOT NULL DEFAULT (unixepoch())
			)`)
			db.Exec(`CREATE TABLE IF NOT EXISTS verified_email_session_renew_tokens (
				token_hash TEXT    PRIMARY KEY,
				email      TEXT    NOT NULL,
				expires_at INTEGER NOT NULL
			)`)
		}
	}
	// Safety net: ensure board_session_id column exists even if v26 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('contact_posts') WHERE name='board_session_id'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE contact_posts ADD COLUMN board_session_id INTEGER")
		}
	}
	// Safety net: backfill any events that slipped through (e.g. imported after
	// v21 ran but before insertEvent was updated). Idempotent via OR IGNORE.
	db.Exec(`INSERT OR IGNORE INTO event_locations (event_id, location_id)
		SELECT id, location_id FROM events WHERE location_id IS NOT NULL`)
	// Safety net: ensure image_ai_generated exists even if v20 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='image_ai_generated'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE events ADD COLUMN image_ai_generated INTEGER DEFAULT 0")
		}
	}
	if !applied(27) {
		db.Exec("ALTER TABLE organizations ADD COLUMN image_ai_generated INTEGER DEFAULT 0")
		db.Exec("ALTER TABLE musicians ADD COLUMN image_ai_generated INTEGER DEFAULT 0")
		mark(27)
	}
	// Safety net: ensure image_ai_generated exists on organizations and musicians
	// even if v27 was pre-marked (createTables pre-marks all versions on fresh
	// installs, so existing DBs without the column would otherwise be skipped).
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('organizations') WHERE name='image_ai_generated'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE organizations ADD COLUMN image_ai_generated INTEGER DEFAULT 0")
		}
	}
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('musicians') WHERE name='image_ai_generated'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE musicians ADD COLUMN image_ai_generated INTEGER DEFAULT 0")
		}
	}
	// v28: image_ai_generated flag for event series banners.
	if !applied(28) {
		db.Exec("ALTER TABLE event_series ADD COLUMN image_ai_generated INTEGER DEFAULT 0")
		mark(28)
	}
	// Safety net: ensure event_series.image_ai_generated exists even if v28 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('event_series') WHERE name='image_ai_generated'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE event_series ADD COLUMN image_ai_generated INTEGER DEFAULT 0")
		}
	}
	// v29: per-event timetable track palette (#1174) — JSON array of
	// {slug,name,color}; NULL/empty means "use the default 8-slug palette".
	if !applied(29) {
		db.Exec("ALTER TABLE events ADD COLUMN timetable_tracks TEXT")
		mark(29)
	}
	// Safety net: ensure events.timetable_tracks exists even if v29 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='timetable_tracks'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE events ADD COLUMN timetable_tracks TEXT")
		}
	}
	// v30: timetable change journal (#1176) — one row per timetable save
	// (addTimetableEntries/replaceTimetable/deleteTimetable), holding a full
	// JSON snapshot of the timetable at that point. Append-only, no draft
	// state, no notifications — see recordTimetableHistory in timetable.go.
	if !applied(30) {
		db.Exec(`CREATE TABLE IF NOT EXISTS timetable_history (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			event_id   INTEGER NOT NULL REFERENCES events(id) ON DELETE CASCADE,
			changed_at INTEGER NOT NULL,
			changed_by TEXT DEFAULT '',
			snapshot   TEXT NOT NULL
		)`)
		db.Exec(`CREATE INDEX IF NOT EXISTS idx_timetable_history_event ON timetable_history(event_id, changed_at DESC)`)
		mark(30)
	}
	// Safety net: ensure timetable_history table exists even if v30 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='timetable_history'").Scan(&n)
		if n == 0 {
			db.Exec(`CREATE TABLE IF NOT EXISTS timetable_history (
				id         INTEGER PRIMARY KEY AUTOINCREMENT,
				event_id   INTEGER NOT NULL REFERENCES events(id) ON DELETE CASCADE,
				changed_at INTEGER NOT NULL,
				changed_by TEXT DEFAULT '',
				snapshot   TEXT NOT NULL
			)`)
			db.Exec(`CREATE INDEX IF NOT EXISTS idx_timetable_history_event ON timetable_history(event_id, changed_at DESC)`)
		}
	}
	// Safety net: backfill events.organization_id from fetch_sources.organization_id
	// for events imported before insertEvent() learned to write organization_id on
	// update. Restricted to changed_by IN ('', 'fetch') so an admin who manually
	// edited the event (and may have intentionally cleared organization_id) is
	// never overwritten on subsequent runs.
	{
		db.Exec(`UPDATE events SET organization_id = (
			SELECT fs.organization_id FROM fetch_sources fs WHERE fs.id = events.fetch_source_id
		) WHERE organization_id IS NULL
		  AND fetch_source_id IS NOT NULL
		  AND COALESCE(changed_by,'') IN ('', 'fetch')
		  AND EXISTS (
			SELECT 1 FROM fetch_sources fs WHERE fs.id = events.fetch_source_id AND fs.organization_id IS NOT NULL
		  )`)
	}
	// Safety net: ensure entry_type column exists even if v9 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('timetable_entries') WHERE name='entry_type'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE timetable_entries ADD COLUMN entry_type TEXT NOT NULL DEFAULT 'bal' CHECK(entry_type IN ('bal', 'workshop'))")
		}
	}
	// Safety net: ensure totp columns exist even if v7 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('users') WHERE name='totp_secret'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE users ADD COLUMN totp_secret TEXT")
			db.Exec("ALTER TABLE users ADD COLUMN totp_pending TEXT")
		}
	}
	// (#2378: the old safety net re-adding locations.aliases is gone — the
	// column is retired by migrateLocationAliasesToJunction, and re-adding it
	// made every start add and drop it again.)
	// Safety net: ensure no_street_shoes column exists even if v1 was pre-marked
	// before this ALTER TABLE was added to the v1 block.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('locations') WHERE name='no_street_shoes'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE locations ADD COLUMN no_street_shoes INTEGER DEFAULT 0")
		}
	}
	// v31: configurable event-format tag vocabulary (#1173) — tags gain
	// optional emoji/home_group/color (home-page format-selector button) and
	// a sort_order (declaration order from the seed file, giving the button
	// row and map-marker type priority a deterministic order).
	if !applied(31) {
		db.Exec("ALTER TABLE tags ADD COLUMN emoji TEXT NOT NULL DEFAULT ''")
		db.Exec("ALTER TABLE tags ADD COLUMN home_group TEXT NOT NULL DEFAULT ''")
		db.Exec("ALTER TABLE tags ADD COLUMN color TEXT NOT NULL DEFAULT ''")
		db.Exec("ALTER TABLE tags ADD COLUMN sort_order INTEGER NOT NULL DEFAULT 0")
		mark(31)
	}
	// Safety net: ensure tags.emoji/home_group/color/sort_order exist even if
	// v31 was pre-marked.
	for _, col := range []struct{ name, ddl string }{
		{"emoji", "ALTER TABLE tags ADD COLUMN emoji TEXT NOT NULL DEFAULT ''"},
		{"home_group", "ALTER TABLE tags ADD COLUMN home_group TEXT NOT NULL DEFAULT ''"},
		{"color", "ALTER TABLE tags ADD COLUMN color TEXT NOT NULL DEFAULT ''"},
		{"sort_order", "ALTER TABLE tags ADD COLUMN sort_order INTEGER NOT NULL DEFAULT 0"},
	} {
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('tags') WHERE name=?", col.name).Scan(&n)
		if n == 0 {
			db.Exec(col.ddl)
		}
	}
	// Reseed the tags vocabulary from tags.yaml (embedded default, or
	// config.Server.TagsFile when set) on every startup rather than as a
	// one-time migration: tags are entirely seed-derived — there's still no
	// admin UI to create/edit one — so this is a plain upsert. It both
	// repopulates an empty table (fresh install, or an existing DB where
	// createTables had pre-marked v1 and skipped its old hardcoded INSERTs)
	// and backfills emoji/home_group/color/sort_order on any row seeded
	// before #1173 added those columns.
	//
	// config can be nil here (e.g. tests that call migrateDB() directly
	// against an in-memory DB without going through main()'s config load).
	tagsFile := ""
	if conf() != nil {
		tagsFile = conf().Server.TagsFile
	}
	ensureTagVocabColumns(db) // seedDefaultTags writes them (#1942, #1943)
	seedDefaultTags(db, tagsFile)
	// Index for location_organizations(location_id), used by syncLocationOrgs
	// deletes and location merge/lookup queries.
	// Index for the display_name fallback lookup in login(), hit on every
	// login attempt whose email doesn't match any user.
	db.Exec("CREATE INDEX IF NOT EXISTS idx_users_display_name_nocase ON users(display_name COLLATE NOCASE)")

	// Extend verification_channel CHECK constraint to allow 'none' for contact-free
	// registrations. SQLite can't ALTER a constraint, so recreate the table when needed.
	{
		var schema string
		db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='pending_registrations'").Scan(&schema)
		if !strings.Contains(schema, "'none'") {
			db.Exec(`CREATE TABLE IF NOT EXISTS pending_registrations_new (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				verification_token TEXT UNIQUE NOT NULL,
				approval_token     TEXT UNIQUE NOT NULL,
				email              TEXT NOT NULL,
				reg_type           TEXT NOT NULL CHECK(reg_type IN ('join_org','new_org')),
				org_id             INTEGER,
				org_name           TEXT DEFAULT '',
				org_description    TEXT DEFAULT '',
				org_website        TEXT DEFAULT '',
				org_contact_email  TEXT DEFAULT '',
				verification_channel TEXT NOT NULL CHECK(verification_channel IN ('email','telegram','none')),
				telegram           TEXT DEFAULT '',
				telegram_chat_id   TEXT DEFAULT '',
				verified           INTEGER DEFAULT 0,
				created_at         DATETIME DEFAULT CURRENT_TIMESTAMP,
				expires_at         DATETIME NOT NULL,
				description        TEXT DEFAULT '',
				message_id         TEXT NOT NULL DEFAULT '',
				org_actor_name     TEXT DEFAULT '',
				approved           INTEGER DEFAULT 0,
				approved_invite_url TEXT DEFAULT '',
				user_id            INTEGER REFERENCES users(id),
				FOREIGN KEY (org_id) REFERENCES organizations(id) ON DELETE CASCADE
			)`)
			db.Exec(`INSERT INTO pending_registrations_new
				SELECT id, verification_token, approval_token, email, reg_type, org_id, org_name,
				       org_description, org_website, org_contact_email, verification_channel,
				       telegram, telegram_chat_id, verified, created_at, expires_at, description,
				       message_id, org_actor_name, approved, approved_invite_url, user_id
				FROM pending_registrations`)
			db.Exec("DROP TABLE pending_registrations")
			db.Exec("ALTER TABLE pending_registrations_new RENAME TO pending_registrations")
			// Fix existing contact-free registrations that got 'email' as a placeholder.
			db.Exec(`UPDATE pending_registrations SET verification_channel='none'
				WHERE (email='' OR email IS NULL) AND (telegram='' OR telegram IS NULL)
				AND verification_channel='email'`)
		}
	}

	// Enforce case-insensitive uniqueness on display_name. Suffix any existing
	// duplicates with #ID (keeping the lowest-id entry unchanged), then create
	// the partial unique index. The CREATE INDEX is idempotent via IF NOT EXISTS.
	{
		rows, err := db.Query(`
			SELECT id, display_name FROM users
			WHERE display_name IS NOT NULL AND display_name != ''
			AND LOWER(display_name) IN (
				SELECT LOWER(display_name) FROM users
				WHERE display_name IS NOT NULL AND display_name != ''
				GROUP BY display_name COLLATE NOCASE
				HAVING COUNT(*) > 1
			)
			ORDER BY LOWER(display_name), id`)
		if err == nil {
			type dupRow struct {
				id   int64
				name string
			}
			var dups []dupRow
			for rows.Next() {
				var d dupRow
				rows.Scan(&d.id, &d.name)
				dups = append(dups, d)
			}
			rows.Close()
			seen := map[string]bool{}
			for _, d := range dups {
				key := strings.ToLower(d.name)
				if seen[key] {
					db.Exec("UPDATE users SET display_name=? WHERE id=?",
						fmt.Sprintf("%s#%d", d.name, d.id), d.id)
				} else {
					seen[key] = true
				}
			}
		}
		db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_users_display_name_unique
			ON users(display_name COLLATE NOCASE)
			WHERE display_name IS NOT NULL AND display_name != ''`)
	}

	// #600: indexes on FK columns missing from original schema.
	db.Exec("CREATE INDEX IF NOT EXISTS idx_tokens_user_id                    ON tokens(user_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_events_series_id                  ON events(series_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_events_created_by_id              ON events(created_by_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_events_changed_by_id              ON events(changed_by_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_contact_posts_user_id             ON contact_posts(user_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_verification_tokens_user_id       ON verification_tokens(user_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_magic_login_tokens_user_id        ON magic_login_tokens(user_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_api_keys_user_id                  ON api_keys(user_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_webauthn_credentials_user_id      ON webauthn_credentials(user_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_invite_links_created_by           ON invite_links(created_by)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_invite_links_org_id               ON invite_links(org_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_timetable_entries_location_id     ON timetable_entries(location_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_timetable_entries_musician_id     ON timetable_entries(musician_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_timetable_entries_instructor_id   ON timetable_entries(instructor_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_event_locations_location_id       ON event_locations(location_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_event_dances_dance_id             ON event_dances(dance_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_event_instructors_instructor_id   ON event_instructors(instructor_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_musicians_created_by_id           ON musicians(created_by_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_instructors_created_by_id         ON instructors(created_by_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_contact_requests_post_id          ON contact_requests(post_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_pending_registrations_org_id      ON pending_registrations(org_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_pending_registrations_user_id     ON pending_registrations(user_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_fetch_sources_organization_id     ON fetch_sources(organization_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_fetch_source_dances_dance_id      ON fetch_source_dances(dance_id)")

	// #603: replace non-selective (is_published, start_time) index with a partial
	// index covering only published events, ordered by the columns the hot public
	// feed query needs: end_time for range filtering, start_time for ORDER BY.
	db.Exec("DROP INDEX IF EXISTS idx_events_published_start")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_events_published_end_start ON events(end_time, start_time) WHERE is_published=1")

	// #742: the public feed/tag/town endpoints (events.go getEventsPublic,
	// getEventsByTag, getEventsByTown) filter is_published=1 AND start_time >= ?
	// ordered by start_time ASC — a different query shape than the general
	// getEvents handler's default end_time-led "exclude past" filter above, which
	// idx_events_published_end_start already serves. EXPLAIN QUERY PLAN confirmed
	// this new index is used as a covering index for the start_time-led queries
	// without displacing the end_time-led one, so both are kept.
	db.Exec("CREATE INDEX IF NOT EXISTS idx_events_published_start_time ON events(start_time, end_time) WHERE is_published=1")

	// #603: index on active (email-verified, non-expired) contact posts for the
	// board listing query and the startup cleanup DELETE.
	db.Exec("CREATE INDEX IF NOT EXISTS idx_contact_posts_active ON contact_posts(expires_at, created_at) WHERE email_verified=1")

	// #639: flag low-confidence dedup matches for admin review instead of
	// silently auto-merging or silently creating duplicates.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='needs_duplicate_review'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE events ADD COLUMN needs_duplicate_review INTEGER NOT NULL DEFAULT 0")
			db.Exec("ALTER TABLE events ADD COLUMN duplicate_of_id INTEGER REFERENCES events(id) ON DELETE SET NULL")
		}
		db.Exec("CREATE INDEX IF NOT EXISTS idx_events_needs_duplicate_review ON events(needs_duplicate_review) WHERE needs_duplicate_review=1")
	}

	// #643: unified "last updated by" tracking across locations, organizations,
	// musicians (which already had updated_at) and instructors (which had neither).
	// Events already track changed_at/changed_by via updateEvent, no change needed.
	for _, t := range []string{"locations", "organizations", "musicians"} {
		var n int
		db.QueryRow(fmt.Sprintf("SELECT COUNT(*) FROM pragma_table_info('%s') WHERE name='updated_by'", t)).Scan(&n)
		if n == 0 {
			db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN updated_by TEXT DEFAULT ''", t))
		}
	}
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('instructors') WHERE name='updated_at'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE instructors ADD COLUMN updated_at INTEGER")
			db.Exec("ALTER TABLE instructors ADD COLUMN updated_by TEXT DEFAULT ''")
			db.Exec("UPDATE instructors SET updated_at = strftime('%s', created_at) WHERE updated_at IS NULL")
		}
	}

	// #691: API keys must not be stored in plaintext. Hash any row that isn't
	// already a 64-char hex SHA-256 digest (idempotent — safe to run every start).
	{
		rows, err := db.Query("SELECT id, api_key FROM api_keys WHERE length(api_key) != 64")
		if err == nil {
			type idKey struct {
				id  int
				key string
			}
			var toHash []idKey
			for rows.Next() {
				var k idKey
				if rows.Scan(&k.id, &k.key) == nil {
					toHash = append(toHash, k)
				}
			}
			rows.Close()
			for _, k := range toHash {
				db.Exec("UPDATE api_keys SET api_key=? WHERE id=?", hashAPIKey(k.key), k.id)
			}
		}
	}

	// #693: IP-pinned short-lived tokens for publisher integrations.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('tokens') WHERE name='ip_pinned'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE tokens ADD COLUMN ip_pinned INTEGER NOT NULL DEFAULT 0")
		}
	}

	// #694: arbitrary JSON metadata per user (client_name, client_url for publishers; extensible for all roles).
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('users') WHERE name='user_metadata'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE users ADD COLUMN user_metadata TEXT")
		}
	}

	// #700: track consecutive fetch failures per source so admins can be
	// alerted once a feed has been broken for a while, instead of never.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('fetch_sources') WHERE name='consecutive_failures'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE fetch_sources ADD COLUMN consecutive_failures INTEGER NOT NULL DEFAULT 0")
		}
	}

	// #741: audit columns (created_by_id, updated_at, updated_by) for dances, tags,
	// fetch_sources, and event_series, matching the pattern established for events/locations/musicians.
	for _, col := range []struct{ table, column, definition string }{
		{"dances", "created_at", "DATETIME DEFAULT CURRENT_TIMESTAMP"},
		{"dances", "created_by_id", "INTEGER REFERENCES users(id)"},
		{"dances", "updated_at", "INTEGER"},
		{"dances", "updated_by", "TEXT DEFAULT ''"},
		{"tags", "created_at", "DATETIME DEFAULT CURRENT_TIMESTAMP"},
		{"tags", "created_by_id", "INTEGER REFERENCES users(id)"},
		{"tags", "updated_at", "INTEGER"},
		{"tags", "updated_by", "TEXT DEFAULT ''"},
		{"fetch_sources", "created_by_id", "INTEGER REFERENCES users(id)"},
		{"fetch_sources", "updated_at", "INTEGER"},
		{"fetch_sources", "updated_by", "TEXT DEFAULT ''"},
		{"event_series", "created_by_id", "INTEGER REFERENCES users(id)"},
		{"event_series", "updated_by", "TEXT DEFAULT ''"},
	} {
		var n int
		db.QueryRow(fmt.Sprintf("SELECT COUNT(*) FROM pragma_table_info('%s') WHERE name='%s'", col.table, col.column)).Scan(&n)
		if n == 0 {
			db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", col.table, col.column, col.definition))
		}
	}

	// #738: event_tags.tag needs a FK to tags.slug so orphaned rows are prevented
	// at the DB level, not just by periodic cleanup migrations.
	migrateEventTagsFK()

	// #739: CHECK constraints on enum-like TEXT columns that were only enforced by
	// Go-side validation. Each is guarded by a schema check and only rebuilds once.
	migrateFetchSourcesTypeCheck()
	migrateEventsEnumChecks()
	// #2378: aliases column first, so the CHECK rebuild below never copies it.
	migrateLocationAliasesToJunction()
	migrateLocationsEnumChecks()

	// #932: widen fetch_sources.type CHECK to allow 'kufer'.
	migrateFetchSourcesKuferType()
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('fetch_sources') WHERE name='kufer_config'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE fetch_sources ADD COLUMN kufer_config TEXT")
		}
	}

	// #1377: widen fetch_sources.type CHECK to allow 'jcal'. Must run after
	// the kufer_config column above exists, since the rebuild carries it over.
	migrateFetchSourcesJcalType()

	// #1376: widen fetch_sources.type CHECK to allow 'jsonld', and add
	// imported_once (a jsonld source is a one-shot import of a single event
	// page, not a subscription — the refresh loop skips it after its first
	// successful import instead of failing forever once the page 404s).
	migrateFetchSourcesJsonldType()
	// #1419 safety net: imported_once only arrives via the rebuild above, so a
	// rebuild that keeps failing (e.g. the orphaned fetch_sources_chk on dev)
	// left every fetchSourceCols query 500ing on the missing column. Add it
	// directly so fetch sources keep working even while the CHECK widening
	// is still pending.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('fetch_sources') WHERE name='imported_once'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE fetch_sources ADD COLUMN imported_once INTEGER NOT NULL DEFAULT 0")
		}
	}

	// #895: widen timetable_entries.entry_type CHECK to allow 'break'
	// (coffee break / lunch slots), alongside the existing bal/workshop.
	migrateTimetableEntriesBreakType()

	// #893: extend timetable_entries.entry_type to allow session, dance-workshop,
	// musician-workshop — needed by the dedicated timetable editor.
	migrateTimetableEntriesExtendedTypes()

	// #1174/#1176: entry_type had a CHECK constraint fixed to the legacy 8
	// slugs (progressively widened by the two migrations just above), which
	// silently blocked the free-text custom tracks introduced by #1174 —
	// insertEntry would coerce any unrecognized slug back to 'bal' rather
	// than let the INSERT violate the constraint. entry_type is meant to be
	// free text now (the palette is per-event, not a closed vocabulary), so
	// drop the constraint entirely. Must run after the two migrations above
	// (which each rebuild the table with their own CHECK) so it has the
	// final word; SQLite can't ALTER a CHECK constraint away, so recreate
	// the table when one is still present (same pattern as those two and
	// the pending_registrations rebuild earlier in this function).
	{
		var schema string
		db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='timetable_entries'").Scan(&schema)
		if strings.Contains(schema, "CHECK(entry_type IN") {
			db.Exec(`CREATE TABLE IF NOT EXISTS timetable_entries_new (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				event_id INTEGER NOT NULL,
				start_time TEXT NOT NULL,
				end_time TEXT NOT NULL,
				title TEXT NOT NULL,
				description TEXT,
				room TEXT,
				location_id INTEGER,
				musician_id INTEGER,
				instructor_id INTEGER,
				entry_type TEXT NOT NULL DEFAULT 'bal',
				entry_date TEXT,
				created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
				FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE,
				FOREIGN KEY (location_id) REFERENCES locations(id),
				FOREIGN KEY (musician_id) REFERENCES musicians(id) ON DELETE SET NULL,
				FOREIGN KEY (instructor_id) REFERENCES instructors(id) ON DELETE SET NULL
			)`)
			db.Exec(`INSERT INTO timetable_entries_new
				SELECT id, event_id, start_time, end_time, title, description, room,
				       location_id, musician_id, instructor_id, entry_type, entry_date, created_at
				FROM timetable_entries`)
			db.Exec("DROP TABLE timetable_entries")
			db.Exec("ALTER TABLE timetable_entries_new RENAME TO timetable_entries")
			db.Exec("CREATE INDEX IF NOT EXISTS idx_timetable_event_id ON timetable_entries(event_id)")
		}
	}

	// #763: drop FK from event_tags.tag → tags.slug so feed-provided tags are preserved.
	migrateEventTagsDropTagFK()

	// #924: instructors gain the same mastodon/instagram/facebook social
	// fields musicians and organizations already have.
	for _, col := range []string{"mastodon", "instagram", "facebook"} {
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('instructors') WHERE name=?", col).Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE instructors ADD COLUMN " + col + " TEXT")
		}
	}

	// #925: organizations gain a generic chat_links JSON column (Telegram/
	// Signal/WhatsApp/Threema/Matrix/mailing-list invite links), distinct
	// from the identity-linking mastodon/instagram/facebook fields.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('organizations') WHERE name='chat_links'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE organizations ADD COLUMN chat_links TEXT")
		}
	}

	// #927: events gain previous_start_time, set whenever an already-published,
	// non-cancelled event's start_time shifts by >= rescheduleThreshold, so
	// eventStatus can report EventRescheduled in JSON-LD.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='previous_start_time'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE events ADD COLUMN previous_start_time INTEGER")
		}
	}

	// #928/#930: magic-link edit access for event suggestions + suggester name.
	for _, col := range []struct{ name, def string }{
		{"email_verified", "INTEGER DEFAULT 0"},
		{"suggestion_token_expires_at", "INTEGER"},
		{"pending_edit_json", "TEXT"},
		{"pending_edit_submitted_at", "INTEGER"},
		{"suggester_name", "TEXT DEFAULT ''"},
	} {
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name=?", col.name).Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE events ADD COLUMN " + col.name + " " + col.def)
		}
	}
	// Admin-created events (no suggester) and pre-existing rows whose suggestion
	// was already accepted under the old one-shot-token scheme are unaffected
	// by public-listing checks going forward.
	db.Exec("UPDATE events SET email_verified = 1 WHERE suggester_email = '' OR suggester_email IS NULL")
	db.Exec("UPDATE events SET email_verified = 1 WHERE suggestion_token IS NULL OR suggestion_token = ''")

	// #1041: contact_posts gain osm_id, populated by the board post form's
	// Nominatim city search (display-only for now — used to disambiguate
	// e.g. "Köln" vs "Köln-Ehrenfeld" in the city text itself).
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('contact_posts') WHERE name='osm_id'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE contact_posts ADD COLUMN osm_id INTEGER")
		}
	}

	// #1077: contact_posts gain lat/lon, captured from the same Nominatim
	// search result that already supplies osm_id, so ride/accommodation posts
	// can be plotted on a map instead of just showing a city name.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('contact_posts') WHERE name='lat'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE contact_posts ADD COLUMN lat REAL")
		}
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('contact_posts') WHERE name='lon'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE contact_posts ADD COLUMN lon REAL")
		}
	}

	// #1087: locations without coordinates used to get geohash='' instead of
	// NULL. Clear the empty-string rows left behind (safe to rerun: no-op once
	// none remain); geo-less venues keep NULL.
	db.Exec("UPDATE locations SET geohash = NULL WHERE geohash = ''")

	// #1092: when a duplicate-pair partner was deleted, the FK ON DELETE SET NULL
	// cleared duplicate_of_id on the surviving event but left needs_duplicate_review=1.
	// One-time clean-up: clear the flag on any event whose partner is gone AND
	// which no other flagged event still references (so three-way duplicate groups
	// are only partially cleared — the surviving pair keeps its flags).
	db.Exec(`UPDATE events SET needs_duplicate_review=0
	          WHERE needs_duplicate_review=1
	            AND (duplicate_of_id IS NULL
	              OR NOT EXISTS (SELECT 1 FROM events p WHERE p.id=events.duplicate_of_id))
	            AND NOT EXISTS (
	              SELECT 1 FROM events z
	              WHERE z.duplicate_of_id = events.id
	                AND z.needs_duplicate_review = 1
	            )`)

	// #1093: category_aliases maps a raw feed category string (e.g. iCal
	// CATEGORIES, RSS/Atom <category>) to a known tag slug, so feeds whose
	// taxonomy doesn't already match dansal's slugs verbatim can still be
	// auto-tagged once an admin maps them once via the import preview UI.
	db.Exec(`CREATE TABLE IF NOT EXISTS category_aliases (
		category   TEXT PRIMARY KEY,
		tag_slug   TEXT NOT NULL REFERENCES tags(slug) ON DELETE CASCADE,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	)`)

	// #1094: the bal-folk tag means "this is a partnered social-dance event"
	// (as opposed to workshop/concert/festival) as much as it means "the
	// Balfolk dance style" — the slug stays bal-folk (URLs, has_ball
	// derivation, event_tags rows, feed subscriptions all depend on it), but
	// the display name moves to the style-agnostic "Ball" ahead of dansal
	// opening to other dance styles.
	db.Exec("UPDATE tags SET name = 'Ball' WHERE slug = 'bal-folk' AND name != 'Ball'")

	// #1095: OIDC/SSO login (client). oidc_providers holds the registry of
	// trusted external identity providers (instance-wide when org_id is
	// NULL, or scoped to a single organization's own IdP, e.g. their
	// WordPress site). user_identities links a local account to an external
	// (issuer, subject) pair — deliberately no email/name columns, since
	// invite-based OIDC redemption is designed to collect neither (see
	// useInvite's existing "email, display_name, and password are all
	// optional" passkey-only precedent). oidc_flows is transient PKCE/state
	// storage for the redirect round-trip, same shape as webauthn_sessions.
	db.Exec(`CREATE TABLE IF NOT EXISTS oidc_providers (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		org_id INTEGER REFERENCES organizations(id) ON DELETE CASCADE,
		kind TEXT NOT NULL DEFAULT 'oidc',
		issuer_url TEXT NOT NULL,
		client_id TEXT NOT NULL,
		client_secret TEXT NOT NULL,
		display_name TEXT NOT NULL,
		enabled INTEGER NOT NULL DEFAULT 1,
		link_enabled INTEGER NOT NULL DEFAULT 1,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	)`)
	db.Exec("CREATE INDEX IF NOT EXISTS idx_oidc_providers_org_id ON oidc_providers(org_id)")
	// Safety net: link_enabled (#1097 follow-up, Mastodon self-service app
	// auto-registration) tracks whether the account-linking redirect URI was
	// successfully registered with the provider — a self-registered provider
	// that only managed to register the login/invite callback (some
	// Mastodon-API-compatible servers reject multiple redirect_uris) must hide
	// its "Link" button rather than send users into a redirect Mastodon will
	// reject.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('oidc_providers') WHERE name='link_enabled'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE oidc_providers ADD COLUMN link_enabled INTEGER NOT NULL DEFAULT 1")
		}
	}
	// Safety net: kind (#1097, Mastodon-style plain-OAuth2 providers alongside
	// real OIDC) was added after oidc_providers first shipped.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('oidc_providers') WHERE name='kind'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE oidc_providers ADD COLUMN kind TEXT NOT NULL DEFAULT 'oidc'")
		}
	}
	db.Exec(`CREATE TABLE IF NOT EXISTS user_identities (
		user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		issuer_url TEXT NOT NULL,
		subject    TEXT NOT NULL,
		linked_at  DATETIME DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (issuer_url, subject)
	)`)
	db.Exec("CREATE INDEX IF NOT EXISTS idx_user_identities_user_id ON user_identities(user_id)")
	db.Exec(`CREATE TABLE IF NOT EXISTS oidc_flows (
		id            TEXT PRIMARY KEY,
		provider_id   INTEGER NOT NULL,
		state         TEXT NOT NULL,
		nonce         TEXT NOT NULL,
		pkce_verifier TEXT NOT NULL,
		redirect_uri  TEXT NOT NULL,
		invite_token  TEXT,
		link_user_id  INTEGER,
		expires_at    INTEGER NOT NULL
	)`)
	// Safety net: link_user_id (#1096, "link OIDC to an existing account")
	// was added after oidc_flows first shipped — ensure it exists even on a
	// DB that already had the table from an earlier oidc_flows CREATE.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('oidc_flows') WHERE name='link_user_id'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE oidc_flows ADD COLUMN link_user_id INTEGER")
		}
	}
	// v32: optional category filter on iCal fetch sources (#1187). When set,
	// only VEVENTs whose CATEGORIES intersect the filter (case-insensitively)
	// are imported; empty/unset keeps today's behavior (import everything).
	// Stored as a JSON array, same shape as fetch_sources.tags.
	if !applied(32) {
		db.Exec("ALTER TABLE fetch_sources ADD COLUMN category_filter TEXT")
		mark(32)
	}
	// Safety net: ensure fetch_sources.category_filter exists even if v32
	// was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('fetch_sources') WHERE name='category_filter'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE fetch_sources ADD COLUMN category_filter TEXT")
		}
	}
	// v33: event_series.cadence (#1185) — a single free-text, human-readable
	// description of how often a series recurs (e.g. "every 2nd + 4th
	// Thursday, except holidays"), shown to visitors. Disclosure-only: it
	// does not generate occurrences — instance create/edit/cancel remains
	// the actual mechanism, which is what makes exceptions like "except
	// holidays" correct by construction (the org just doesn't create /
	// cancels that instance).
	if !applied(33) {
		db.Exec("ALTER TABLE event_series ADD COLUMN cadence TEXT NOT NULL DEFAULT ''")
		mark(33)
	}
	// Safety net: ensure event_series.cadence exists even if v33 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('event_series') WHERE name='cadence'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE event_series ADD COLUMN cadence TEXT NOT NULL DEFAULT ''")
		}
	}
	// v34: invite_links.target_user_id (#1190) — when set, this invite is a
	// publisher *reconnect* link rather than a fresh-account invite:
	// redeemPublisherInvite rotates that existing user's API key instead of
	// creating a new user/org-membership. Lets an admin/org-member hand a
	// client (e.g. wp-dansal) a self-redeemable reconnect link via the same
	// POST /api/v1/invites/{token}/publisher endpoint, instead of hand-copying
	// a raw regenerated key.
	if !applied(34) {
		db.Exec("ALTER TABLE invite_links ADD COLUMN target_user_id INTEGER")
		mark(34)
	}
	// Safety net: ensure invite_links.target_user_id exists even if v34 was
	// pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('invite_links') WHERE name='target_user_id'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE invite_links ADD COLUMN target_user_id INTEGER")
		}
	}
	// v35 (#1232): per-entry difficulty on timetable_entries, reusing the
	// same beginner/advanced/profi enum as events.workshop_difficulty — a
	// single event-wide difficulty was too coarse for multi-workshop
	// timetables. '' means "not set" (the admin editor's 3-slot widget
	// starts all-grey).
	if !applied(35) {
		db.Exec("ALTER TABLE timetable_entries ADD COLUMN difficulty TEXT NOT NULL DEFAULT '' CHECK(difficulty IN ('','beginner','advanced','profi'))")
		mark(35)
	}
	// Safety net: ensure timetable_entries.difficulty exists even if v35 was
	// pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('timetable_entries') WHERE name='difficulty'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE timetable_entries ADD COLUMN difficulty TEXT NOT NULL DEFAULT '' CHECK(difficulty IN ('','beginner','advanced','profi'))")
		}
	}
	// v36 (#1246): index events.fetch_source_id — findExistingEvent's tier-5
	// fuzzy-review fallback (dedup.go) filters on it, and with no index that
	// was a full table scan on every dedup-tier-1-4 miss during import.
	// Retrofitted onto an existing column (not paired with a new one), so no
	// ALTER TABLE / pragma_table_info check is needed here — just the index.
	if !applied(36) {
		db.Exec("CREATE INDEX IF NOT EXISTS idx_events_fetch_source_id ON events(fetch_source_id)")
		mark(36)
	}
	// Safety net: ensure the index exists even if v36 was pre-marked.
	db.Exec("CREATE INDEX IF NOT EXISTS idx_events_fetch_source_id ON events(fetch_source_id)")

	// v37 (#1270): per-entry timetable CRUD + optimistic-concurrency
	// versioning — the server-side foundation for a planned collaborative
	// festival timetable editor (several org members editing the same
	// event's schedule at once). The existing bulk endpoints (add/replace-
	// all/delete-all) can't support that safely: two editors' overlapping
	// PUTs silently clobber each other with no way to detect it. version
	// starts at 1 and increments on every successful per-entry PUT; a
	// request carrying a stale version gets 409 Conflict instead of
	// overwriting. updated_at/updated_by stay at their zero values for rows
	// only ever touched by the bulk endpoints, which don't carry per-row
	// attribution the way a granular edit does.
	if !applied(37) {
		db.Exec("ALTER TABLE timetable_entries ADD COLUMN updated_at INTEGER NOT NULL DEFAULT 0")
		db.Exec("ALTER TABLE timetable_entries ADD COLUMN updated_by TEXT NOT NULL DEFAULT ''")
		db.Exec("ALTER TABLE timetable_entries ADD COLUMN version INTEGER NOT NULL DEFAULT 1")
		mark(37)
	}
	// Safety net: ensure all three columns exist even if v37 was pre-marked.
	for _, col := range []struct{ name, def string }{
		{"updated_at", "INTEGER NOT NULL DEFAULT 0"},
		{"updated_by", "TEXT NOT NULL DEFAULT ''"},
		{"version", "INTEGER NOT NULL DEFAULT 1"},
	} {
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('timetable_entries') WHERE name=?", col.name).Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE timetable_entries ADD COLUMN " + col.name + " " + col.def)
		}
	}

	// v38 (#1278): persist the admin timetable editor's room-column drag
	// order (#1237). JSON array of location IDs in display order; NULL/empty
	// means "derive the default building→room order server-side" (same as
	// timetable_tracks' NULL/empty meaning "use the default palette").
	if !applied(38) {
		db.Exec("ALTER TABLE events ADD COLUMN timetable_room_order TEXT")
		mark(38)
	}
	// Safety net: ensure events.timetable_room_order exists even if v38 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='timetable_room_order'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE events ADD COLUMN timetable_room_order TEXT")
		}
	}

	// v39 (#1290): free-text description of a dance style, admin-editable via
	// /admin/dances, used to build a default event description when the
	// event itself has none.
	if !applied(39) {
		db.Exec("ALTER TABLE dances ADD COLUMN description TEXT NOT NULL DEFAULT ''")
		mark(39)
	}
	// Safety net: ensure dances.description exists even if v39 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('dances') WHERE name='description'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE dances ADD COLUMN description TEXT NOT NULL DEFAULT ''")
		}
	}

	// v40 (#1306): matrix_rooms maps a Matrix user ID to the DM room
	// sendMatrixMessage already created for them, so repeat sends reuse it
	// instead of createRoom-ing a fresh room (and a fresh invite) every time.
	if !applied(40) {
		db.Exec(`CREATE TABLE IF NOT EXISTS matrix_rooms (
			matrix_id  TEXT    PRIMARY KEY,
			room_id    TEXT    NOT NULL,
			created_at INTEGER NOT NULL DEFAULT (unixepoch())
		)`)
		mark(40)
	}
	// Safety net: ensure matrix_rooms table exists even if v40 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='matrix_rooms'").Scan(&n)
		if n == 0 {
			db.Exec(`CREATE TABLE IF NOT EXISTS matrix_rooms (
				matrix_id  TEXT    PRIMARY KEY,
				room_id    TEXT    NOT NULL,
				created_at INTEGER NOT NULL DEFAULT (unixepoch())
			)`)
		}
	}
	// v41 (#1333 phase 1): pending_fetch_suggestions — anonymous suggestions of
	// a new .ics/.json feed to import, awaiting admin/org-member approval.
	if !applied(41) {
		db.Exec(`CREATE TABLE IF NOT EXISTS pending_fetch_suggestions (
			id                INTEGER PRIMARY KEY AUTOINCREMENT,
			token             TEXT NOT NULL UNIQUE,
			email             TEXT NOT NULL,
			feed_url          TEXT NOT NULL,
			feed_type         TEXT NOT NULL,
			event_count       INTEGER NOT NULL DEFAULT 0,
			org_id            INTEGER REFERENCES organizations(id) ON DELETE CASCADE,
			org_name          TEXT NOT NULL DEFAULT '',
			org_actor_name    TEXT NOT NULL DEFAULT '',
			org_description   TEXT NOT NULL DEFAULT '',
			org_website       TEXT NOT NULL DEFAULT '',
			org_contact_email TEXT NOT NULL DEFAULT '',
			location_mappings TEXT NOT NULL DEFAULT '[]',
			status            TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','approved','rejected')),
			created_at        DATETIME DEFAULT CURRENT_TIMESTAMP
		)`)
		mark(41)
	}
	// Safety net: ensure pending_fetch_suggestions exists even if v41 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='pending_fetch_suggestions'").Scan(&n)
		if n == 0 {
			db.Exec(`CREATE TABLE IF NOT EXISTS pending_fetch_suggestions (
				id                INTEGER PRIMARY KEY AUTOINCREMENT,
				token             TEXT NOT NULL UNIQUE,
				email             TEXT NOT NULL,
				feed_url          TEXT NOT NULL,
				feed_type         TEXT NOT NULL,
				event_count       INTEGER NOT NULL DEFAULT 0,
				org_id            INTEGER REFERENCES organizations(id) ON DELETE CASCADE,
				org_name          TEXT NOT NULL DEFAULT '',
				org_actor_name    TEXT NOT NULL DEFAULT '',
				org_description   TEXT NOT NULL DEFAULT '',
				org_website       TEXT NOT NULL DEFAULT '',
				org_contact_email TEXT NOT NULL DEFAULT '',
				location_mappings TEXT NOT NULL DEFAULT '[]',
				status            TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','approved','rejected')),
				created_at        DATETIME DEFAULT CURRENT_TIMESTAMP
			)`)
		}
	}

	if !applied(42) {
		db.Exec("ALTER TABLE events ADD COLUMN reservation_requested INTEGER DEFAULT 0")
		mark(42)
	}
	// Safety net: ensure events.reservation_requested exists even if v42 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='reservation_requested'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE events ADD COLUMN reservation_requested INTEGER DEFAULT 0")
		}
	}

	// v43: owner_media — external media links for musicians/orgs/locations (#1360/#1361).
	const ownerMediaSchema = `CREATE TABLE IF NOT EXISTS owner_media (
		id         INTEGER PRIMARY KEY AUTOINCREMENT,
		owner_type TEXT NOT NULL CHECK(owner_type IN ('musician','organization','location')),
		owner_id   INTEGER NOT NULL,
		kind       TEXT NOT NULL DEFAULT 'other',
		title      TEXT NOT NULL DEFAULT '',
		url        TEXT NOT NULL,
		sort_order INTEGER NOT NULL DEFAULT 0
	)`
	if !applied(43) {
		db.Exec(ownerMediaSchema)
		mark(43)
	}
	// Safety net: ensure owner_media exists even if v43 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='owner_media'").Scan(&n)
		if n == 0 {
			db.Exec(ownerMediaSchema)
		}
		db.Exec("CREATE INDEX IF NOT EXISTS idx_owner_media_owner ON owner_media(owner_type, owner_id, sort_order)")
	}

	// v44 (#1366): per-API-key HMAC request signing. signing_secret_enc holds
	// the secret encrypted at rest (see signing.go); require_signature gates
	// enforcement per key, off by default so existing publishers are
	// unaffected until they opt in.
	if !applied(44) {
		db.Exec("ALTER TABLE api_keys ADD COLUMN signing_secret_enc TEXT")
		db.Exec("ALTER TABLE api_keys ADD COLUMN require_signature INTEGER NOT NULL DEFAULT 0")
		mark(44)
	}
	// Safety net: ensure api_keys.signing_secret_enc/require_signature exist even if v44 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('api_keys') WHERE name='signing_secret_enc'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE api_keys ADD COLUMN signing_secret_enc TEXT")
		}
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('api_keys') WHERE name='require_signature'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE api_keys ADD COLUMN require_signature INTEGER NOT NULL DEFAULT 0")
		}
	}
	// v45 (#1370): publisher webhook subscriptions — push-based reverse sync.
	const publisherWebhooksSchema = `CREATE TABLE IF NOT EXISTS publisher_webhooks (
		id                   INTEGER PRIMARY KEY AUTOINCREMENT,
		publisher_id         INTEGER NOT NULL,
		url                  TEXT NOT NULL,
		event_types          TEXT NOT NULL DEFAULT '*',
		active               INTEGER NOT NULL DEFAULT 1,
		consecutive_failures INTEGER NOT NULL DEFAULT 0,
		last_delivery_at     INTEGER,
		last_error           TEXT NOT NULL DEFAULT '',
		created_at           INTEGER NOT NULL,
		updated_at           INTEGER NOT NULL,
		FOREIGN KEY (publisher_id) REFERENCES users(id) ON DELETE CASCADE
	)`
	if !applied(45) {
		db.Exec(publisherWebhooksSchema)
		mark(45)
	}
	// Safety net: ensure publisher_webhooks exists even if v45 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='publisher_webhooks'").Scan(&n)
		if n == 0 {
			db.Exec(publisherWebhooksSchema)
		}
		db.Exec("CREATE INDEX IF NOT EXISTS idx_publisher_webhooks_publisher ON publisher_webhooks(publisher_id)")
	}

	// v46: owner_gallery — uploaded pictures for musicians (#1362). Polymorphic
	// like owner_media so orgs/venues can follow without a schema change; the
	// files live in <images_dir>/gallery/{id}.<ext>.
	if !applied(46) {
		db.Exec(ownerGallerySchema)
		mark(46)
	}
	// Safety net: ensure owner_gallery exists even if v46 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='owner_gallery'").Scan(&n)
		if n == 0 {
			db.Exec(ownerGallerySchema)
		}
		db.Exec("CREATE INDEX IF NOT EXISTS idx_owner_gallery_owner ON owner_gallery(owner_type, owner_id, sort_order)")
	}

	// v47 (#1433): preserve canonical public URLs when an event or location is
	// merged. Explicit records are required because hard deletes otherwise lose
	// the old ID before the web layer can redirect a visitor or crawler.
	const entityRedirectsSchema = `CREATE TABLE IF NOT EXISTS entity_redirects (
		entity     TEXT NOT NULL CHECK(entity IN ('event','location')),
		old_id     INTEGER NOT NULL,
		new_id     INTEGER NOT NULL,
		created_at INTEGER NOT NULL,
		PRIMARY KEY(entity, old_id)
	)`
	if !applied(47) {
		db.Exec(entityRedirectsSchema)
		mark(47)
	}
	// Safety net: a database may have its migration marker without the table.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='entity_redirects'").Scan(&n)
		if n == 0 {
			db.Exec(entityRedirectsSchema)
		}
	}
	// #1483: per-source licence/attribution/opt-out (compliance G9, phase-65).
	if !applied(48) {
		db.Exec("ALTER TABLE fetch_sources ADD COLUMN licence TEXT NOT NULL DEFAULT ''")
		db.Exec("ALTER TABLE fetch_sources ADD COLUMN attribution TEXT NOT NULL DEFAULT ''")
		db.Exec("ALTER TABLE fetch_sources ADD COLUMN terms_url TEXT NOT NULL DEFAULT ''")
		db.Exec("ALTER TABLE fetch_sources ADD COLUMN opt_out INTEGER NOT NULL DEFAULT 0")
		mark(48)
	}
	// Safety net: ensure each column exists even if migration 48 was pre-marked.
	for _, col := range []string{"licence", "attribution", "terms_url"} {
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('fetch_sources') WHERE name=?", col).Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE fetch_sources ADD COLUMN " + col + " TEXT NOT NULL DEFAULT ''")
		}
	}
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('fetch_sources') WHERE name='opt_out'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE fetch_sources ADD COLUMN opt_out INTEGER NOT NULL DEFAULT 0")
		}
	}
	// #1545: a feed that robots.txt disallows needs an explicit, recorded
	// acknowledgement, and is then fetched on manual action only (never by fetch-all).
	robotsAckCols := []string{"robots_ack_at", "robots_ack_by", "robots_ack_reason", "robots_ack_rule"}
	if !applied(49) {
		for _, col := range robotsAckCols {
			db.Exec("ALTER TABLE fetch_sources ADD COLUMN " + col + " TEXT NOT NULL DEFAULT ''")
		}
		mark(49)
	}
	// Safety net: ensure each robots column exists even if migration 49 was pre-marked.
	for _, col := range robotsAckCols {
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('fetch_sources') WHERE name=?", col).Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE fetch_sources ADD COLUMN " + col + " TEXT NOT NULL DEFAULT ''")
		}
	}

	// Migration v50 (#1578): per-source import window. Existing sources get the
	// defaults (1 day back, 365 days ahead); see fetch_window.go.
	if !applied(50) {
		db.Exec("ALTER TABLE fetch_sources ADD COLUMN max_past_days INTEGER NOT NULL DEFAULT 1")
		db.Exec("ALTER TABLE fetch_sources ADD COLUMN max_future_days INTEGER NOT NULL DEFAULT 365")
		mark(50)
	}
	// Migration v51 (#1578): the feed's VEVENT SEQUENCE on each event, used to
	// skip re-imports whose revision count hasn't changed.
	if !applied(51) {
		db.Exec("ALTER TABLE events ADD COLUMN ical_sequence INTEGER NOT NULL DEFAULT 0")
		mark(51)
	}
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='ical_sequence'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE events ADD COLUMN ical_sequence INTEGER NOT NULL DEFAULT 0")
		}
	}
	// #1612: no_live_music, a per-event flag (tri-state with musicians).
	if !applied(52) {
		db.Exec("ALTER TABLE events ADD COLUMN no_live_music INTEGER NOT NULL DEFAULT 0")
		mark(52)
	}
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='no_live_music'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE events ADD COLUMN no_live_music INTEGER NOT NULL DEFAULT 0")
		}
	}
	// #1809: the applicant's language, so the registration emails are sent
	// in it. Empty for rows from before this column (sent in the site default).
	if !applied(53) {
		db.Exec("ALTER TABLE pending_registrations ADD COLUMN lang TEXT NOT NULL DEFAULT ''")
		mark(53)
	}
	// Safety net: ensure the lang column exists even if migration 53 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('pending_registrations') WHERE name='lang'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE pending_registrations ADD COLUMN lang TEXT NOT NULL DEFAULT ''")
		}
	}
	// #1888: how a session was started (password, magic, passkey, oidc,
	// cert), so a recent non-password login may set a new password without
	// the old one. Empty for sessions from before this column.
	if !applied(54) {
		db.Exec("ALTER TABLE tokens ADD COLUMN login_method TEXT NOT NULL DEFAULT ''")
		mark(54)
	}
	// Safety net: ensure login_method exists even if migration 54 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('tokens') WHERE name='login_method'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE tokens ADD COLUMN login_method TEXT NOT NULL DEFAULT ''")
		}
	}
	// #1942, #1943: per-language tag synonyms and extra fediverse hashtags,
	// both JSON, seeded from tags.yaml. seedDefaultTags already ran above,
	// so ensureTagVocabColumns was called before it; this block records the
	// version, and the call doubles as the safety net.
	if !applied(55) {
		ensureTagVocabColumns(db)
		mark(55)
	}
	ensureTagVocabColumns(db)
	// #1944, #1945: Telegram group announcements — telegram_channel_targets,
	// telegram_channel_posts and organizations.telegram_{chat_id,enabled,lang}.
	// The call is idempotent and doubles as the safety net.
	if !applied(56) {
		ensureTelegramChannelSchema(db)
		mark(56)
	}
	ensureTelegramChannelSchema(db)
	// #1951: website fields are validated on save from now on; normalize what
	// was stored before (scheme-less → https://) and log values that don't
	// parse. Data only, no safety net: render-time weburl.Display in
	// dansal_web already covers any row this misses.
	migrate(57, func(tx *sql.Tx) error {
		fixed, invalid, err := normalizeStoredWebsites(tx)
		if fixed+invalid > 0 {
			logging.Infof("migrate 57: normalized %d website value(s), %d invalid left for a manual fix", fixed, invalid)
		}
		return err
	})

	// #2010: an organization can opt out of being shared through the
	// instance relay and to tag followers (its own followers always get its
	// posts). Stored negated so the default (0) keeps today's behaviour.
	if !applied(58) {
		db.Exec("ALTER TABLE organizations ADD COLUMN relay_opt_out INTEGER NOT NULL DEFAULT 0")
		mark(58)
	}
	// #2017: users.last_active_at (unix seconds) for NodeInfo's active-user
	// counts; seeded from the tokens still on record.
	migrate(59, func(tx *sql.Tx) error {
		if err := addColumn(tx, "users", "last_active_at INTEGER"); err != nil {
			return err
		}
		return execAll(tx, "UPDATE users SET last_active_at=(SELECT MAX(last_seen_at) FROM tokens WHERE tokens.user_id=users.id) WHERE last_active_at IS NULL")
	})

	// Safety net: ensure last_active_at exists even if migration 59 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('users') WHERE name='last_active_at'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE users ADD COLUMN last_active_at INTEGER")
		}
	}
	// #2027: free-text accessibility note per venue/room.
	if !applied(60) {
		db.Exec("ALTER TABLE locations ADD COLUMN accessibility_note TEXT NOT NULL DEFAULT ''")
		mark(60)
	}
	// Safety net: ensure accessibility_note exists even if migration 60 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('locations') WHERE name='accessibility_note'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE locations ADD COLUMN accessibility_note TEXT NOT NULL DEFAULT ''")
		}
	}
	// #2044: online and hybrid events. attendance_mode is offline/online/mixed,
	// validated in Go (validAttendanceMode) like food/drink — a CHECK would need
	// a rebuild of the events table.
	if !applied(61) {
		db.Exec("ALTER TABLE events ADD COLUMN attendance_mode TEXT NOT NULL DEFAULT 'offline'")
		db.Exec("ALTER TABLE events ADD COLUMN online_url TEXT NOT NULL DEFAULT ''")
		mark(61)
	}
	// Safety net: ensure both columns exist even if migration 61 was pre-marked.
	for col, ddl := range map[string]string{
		"attendance_mode": "ALTER TABLE events ADD COLUMN attendance_mode TEXT NOT NULL DEFAULT 'offline'",
		"online_url":      "ALTER TABLE events ADD COLUMN online_url TEXT NOT NULL DEFAULT ''",
	} {
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name=?", col).Scan(&n)
		if n == 0 {
			db.Exec(ddl)
		}
	}
	// v62 (#2026): fetch_sources.publish_mode ('auto' publishes imported
	// events at once, 'review' stores new ones unpublished for an admin to
	// publish or reject) and events.import_rejected (a sticky rejection that
	// later imports of the same event keep).
	if !applied(62) {
		db.Exec("ALTER TABLE fetch_sources ADD COLUMN publish_mode TEXT NOT NULL DEFAULT 'auto'")
		db.Exec("ALTER TABLE events ADD COLUMN import_rejected INTEGER NOT NULL DEFAULT 0")
		mark(62)
	}
	// Safety net: ensure both columns exist even if migration 62 was pre-marked.
	for _, c := range []struct{ table, col, ddl string }{
		{"fetch_sources", "publish_mode", "ALTER TABLE fetch_sources ADD COLUMN publish_mode TEXT NOT NULL DEFAULT 'auto'"},
		{"events", "import_rejected", "ALTER TABLE events ADD COLUMN import_rejected INTEGER NOT NULL DEFAULT 0"},
	} {
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('"+c.table+"') WHERE name=?", c.col).Scan(&n)
		if n == 0 {
			db.Exec(c.ddl)
		}
	}
	// v63 (#2028): upcoming events that vanished from their feed.
	// source_missing_since: first successful run that no longer delivered
	// the event; source_missing_handled: the second miss acted on (flag or
	// cancel). missing_action per source; last_event_count for the
	// sharp-drop guard.
	if !applied(63) {
		for _, ddl := range missingColumnsDDL {
			db.Exec(ddl[2])
		}
		mark(63)
	}
	for _, c := range missingColumnsDDL { // safety net
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('"+c[0]+"') WHERE name=?", c[1]).Scan(&n)
		if n == 0 {
			db.Exec(c[2])
		}
	}
	// v64 (#2034): remote images (Pixelfed photos tagged with an event's
	// hashtag), staged for admin approval. Only the reference is kept.
	if !applied(64) {
		db.Exec(eventRemoteImagesDDL)
		mark(64)
	}
	db.Exec(eventRemoteImagesDDL) // safety net (IF NOT EXISTS)
	// #2043: collections (named event views).
	if !applied(65) {
		db.Exec(collectionsDDL)
		mark(65)
	}
	db.Exec(collectionsDDL) // safety net (IF NOT EXISTS)
	// Safety net: ensure relay_opt_out exists even if migration 58 was pre-marked.
	{
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('organizations') WHERE name='relay_opt_out'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE organizations ADD COLUMN relay_opt_out INTEGER NOT NULL DEFAULT 0")
		}
	}
	// Safety net: ensure the window columns exist even if migration 50 was pre-marked.
	for col, def := range map[string]string{"max_past_days": "1", "max_future_days": "365"} {
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('fetch_sources') WHERE name=?", col).Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE fetch_sources ADD COLUMN " + col + " INTEGER NOT NULL DEFAULT " + def)
		}
	}
	// #2024: fetch_sources.type gains 'activitypub'. Last, so every column
	// the rebuild copies (incl. v62's publish_mode) exists by now.
	migrateFetchSourcesActivityPubType()

	// v66 (#2145): table_versions + triggers for the list ETags.
	if !applied(66) {
		ensureTableVersions()
		mark(66)
	}
	// Safety net, after every table rebuild above (a rebuild drops the
	// rebuilt table's triggers): IF NOT EXISTS makes this free once in place.
	ensureTableVersions()

	// v67 (#2136): per-event Matrix board rooms.
	if !applied(67) {
		db.Exec(matrixEventRoomsDDL)
		mark(67)
	}
	// Safety net: IF NOT EXISTS, free once in place.
	db.Exec(matrixEventRoomsDDL)

	// v68 (#2187): events.location_geohash from the inherited coordinates —
	// events in rooms never got one. Data only; a fresh install has no
	// events, so createTables pre-marking it is harmless.
	migrate(68, func(tx *sql.Tx) error { return backfillEventLocationGeohash(tx) })

	// v69: the venue a suggestion created (#2204), so the approval form can
	// say "new venue" and offer existing ones instead. No FK: the row may be
	// merged away; the check compares it with events.location_id.
	if !applied(69) {
		db.Exec("ALTER TABLE events ADD COLUMN suggested_location_id INTEGER")
		mark(69)
	}
	{ // safety net: createTables may have pre-marked 69 on an old DB
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='suggested_location_id'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE events ADD COLUMN suggested_location_id INTEGER")
		}
	}

	// v70: musician name variants (#2202), like location_aliases (#740).
	if !applied(70) {
		db.Exec(musicianAliasesSchema)
		mark(70)
	}
	{ // safety net: createTables may have pre-marked 70 on an old DB
		var n int
		db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='musician_aliases'").Scan(&n)
		if n == 0 {
			db.Exec(musicianAliasesSchema)
		}
		db.Exec("CREATE INDEX IF NOT EXISTS idx_musician_aliases_alias ON musician_aliases(alias)")
	}

	// v71: dances.slug for the public /dances/{slug} pages (#2230).
	if !applied(71) {
		db.Exec("ALTER TABLE dances ADD COLUMN slug TEXT NOT NULL DEFAULT ''")
		mark(71)
	}
	{ // safety net: createTables may have pre-marked 71 on an old DB
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('dances') WHERE name='slug'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE dances ADD COLUMN slug TEXT NOT NULL DEFAULT ''")
		}
		backfillDanceSlugs()
		db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_dances_slug ON dances(slug) WHERE slug != ''")
	}

	// v72 (#2238): the geohash index on locations is a plain lookup index.
	// The old UNIQUE one (top-level venues, v15) only ever existed on fresh
	// installs -- on older DBs its CREATE failed silently on duplicates --
	// and it made a suggested venue next to an existing one fail with a raw
	// SQL error, where #2204 wants it stored and flagged. Nearby venues are
	// now caught by checkGeohashAvailable (API, 409 unless allow_nearby) and
	// the venue check (suggestions, imports).
	if !applied(72) {
		db.Exec("DROP INDEX IF EXISTS idx_locations_geohash_toplevel")
		db.Exec("CREATE INDEX IF NOT EXISTS idx_locations_geohash ON locations(geohash)")
		mark(72)
	}
	{ // safety net: createTables may have pre-marked 72 on an old DB
		db.Exec("DROP INDEX IF EXISTS idx_locations_geohash_toplevel")
		db.Exec("CREATE INDEX IF NOT EXISTS idx_locations_geohash ON locations(geohash)")
	}

	// v73: how a suggestion's manage token was handed out (#2379): 'email',
	// 'api' or '' (unknown/not handed out).
	if !applied(73) {
		db.Exec("ALTER TABLE events ADD COLUMN suggestion_token_via TEXT NOT NULL DEFAULT ''")
		mark(73)
	}
	{ // safety net: createTables may have pre-marked 73 on an old DB
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='suggestion_token_via'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE events ADD COLUMN suggestion_token_via TEXT NOT NULL DEFAULT ''")
		}
	}

	// v74: login hardening (#2384) — a time-based lock after failed logins and
	// the provider an external identity was verified by.
	addLoginHardeningColumns()
	if !applied(74) {
		mark(74)
	}

	// v75: the published event a suggestion was cloned from (#2381), for
	// the one-clone-per-day rule and the reviewers.
	if !applied(75) {
		db.Exec("ALTER TABLE events ADD COLUMN clone_of_id INTEGER")
		mark(75)
	}
	{ // safety net: createTables may have pre-marked 75 on an old DB
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='clone_of_id'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE events ADD COLUMN clone_of_id INTEGER")
		}
		db.Exec("CREATE INDEX IF NOT EXISTS idx_events_clone_of ON events(clone_of_id) WHERE clone_of_id IS NOT NULL")
	}

	// v76: the events of one suggestion with several dates (#2383): the id
	// of the group's first event, on every event of the group.
	if !applied(76) {
		db.Exec("ALTER TABLE events ADD COLUMN suggestion_group_id INTEGER")
		mark(76)
	}
	{ // safety net: createTables may have pre-marked 76 on an old DB
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='suggestion_group_id'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE events ADD COLUMN suggestion_group_id INTEGER")
		}
		db.Exec("CREATE INDEX IF NOT EXISTS idx_events_suggestion_group ON events(suggestion_group_id) WHERE suggestion_group_id IS NOT NULL")
	}

	// v77: what a feed delivered last time (#2394), to see a change in a
	// feed without a change date.
	if !applied(77) {
		db.Exec("ALTER TABLE events ADD COLUMN source_hash TEXT NOT NULL DEFAULT ''")
		mark(77)
	}
	{ // safety net: createTables may have pre-marked 77 on an old DB
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='source_hash'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE events ADD COLUMN source_hash TEXT NOT NULL DEFAULT ''")
		}
	}

	// v78 (#2391): fetch source type sitemap-ical and its sitemap_path.
	if !applied(78) {
		db.Exec("ALTER TABLE fetch_sources ADD COLUMN sitemap_path TEXT NOT NULL DEFAULT ''")
		mark(78)
	}
	{ // safety net
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('fetch_sources') WHERE name='sitemap_path'").Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE fetch_sources ADD COLUMN sitemap_path TEXT NOT NULL DEFAULT ''")
		}
	}
	// After the column exists, so the rebuild copies it.
	migrateFetchSourcesSitemapICalType()

	// v79 (#2395): per-source fetch interval and the HTTP validators for
	// conditional requests. After the v78 rebuild, which doesn't know them.
	v79Cols := [][2]string{
		{"fetch_interval_hours", "INTEGER NOT NULL DEFAULT 1"},
		{"http_etag", "TEXT NOT NULL DEFAULT ''"},
		{"http_last_modified", "TEXT NOT NULL DEFAULT ''"},
	}
	if !applied(79) {
		for _, c := range v79Cols {
			db.Exec("ALTER TABLE fetch_sources ADD COLUMN " + c[0] + " " + c[1])
		}
		mark(79)
	}
	for _, c := range v79Cols { // safety net
		var n int
		db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('fetch_sources') WHERE name=?", c[0]).Scan(&n)
		if n == 0 {
			db.Exec("ALTER TABLE fetch_sources ADD COLUMN " + c[0] + " " + c[1])
		}
	}

	// v82 (#2439): reports on changes, and the account's language for the
	// notices they send.
	migrate(82, func(tx *sql.Tx) error {
		if err := execAll(tx, changeDisputesDDL); err != nil {
			return err
		}
		return addColumn(tx, "users", userLangColumn)
	})
	{ // safety net
		if err := execAll(db, changeDisputesDDL); err != nil {
			logging.Errorf("migration 82: %v", err)
		}
		if err := addColumn(db, "users", userLangColumn); err != nil {
			logging.Errorf("migration 82: users.lang: %v", err)
		}
	}

	// #2432: raw bearer tokens → hashes. Recognizes hashed values by itself, so
	// it has no version number.
	if err := hashStoredTokens(); err != nil {
		logging.Errorf("migration: hashStoredTokens, retried at the next start: %v", err)
	}

	// v80 (#2431): partial indexes for the suggestion-token lookup and the
	// ON DELETE SET NULL of duplicate_of_id (each event delete scanned
	// events); three indexes a primary key's leading column already covers
	// go. After hashStoredTokens: the index covers the final values.
	migrate(80, func(tx *sql.Tx) error {
		return execAll(tx,
			"UPDATE events SET suggestion_token = NULL WHERE suggestion_token = ''",
			"DROP INDEX IF EXISTS idx_events_suggestion_token",
			"DROP INDEX IF EXISTS idx_location_organizations_location_id",
			"DROP INDEX IF EXISTS idx_fetch_source_dances_source_id",
			"DROP INDEX IF EXISTS idx_event_instructors_event_id",
		)
	})
	ensureEventLookupIndexes(db) // safety net

	// v81 (#2438): change log of venues and musicians, and the editor's
	// user ID next to the name (names change; an ID can be notified).
	migrate(81, func(tx *sql.Tx) error {
		if err := execAll(tx, entityChangesDDL); err != nil {
			return err
		}
		for _, t := range updatedByIDTables {
			if err := addColumn(tx, t, updatedByIDColumn); err != nil {
				return err
			}
		}
		return nil
	})
	{ // safety net: createTables may have pre-marked 81 on an old DB
		if err := execAll(db, entityChangesDDL); err != nil {
			logging.Errorf("migration 81: %v", err)
		}
		for _, t := range updatedByIDTables {
			if err := addColumn(db, t, updatedByIDColumn); err != nil {
				logging.Errorf("migration 81: %s: %v", t, err)
			}
		}
	}

	// #2189: keep this last — every block above has run by now.
	if legacyMigrations {
		convertLegacySchemaMigrations(slices.DeleteFunc(seenVersions, func(v int) bool { return slices.Contains(failed, v) }))
	}
}

// addLoginHardeningColumns adds the v74 columns where they are missing; it
// runs on every start, so it is its own safety net (#2384).
//
// users.locked_until (epoch) is the lock set by too many failed passwords,
// apart from disabled, which only an admin sets. user_identities.provider_id
// names the provider that verified the identity; existing rows get the
// provider of their issuer, an instance-wide one first, and stay NULL when
// several org-scoped ones could be meant.
func addLoginHardeningColumns() {
	missing := func(table, col string) bool {
		var n int
		if err := db.QueryRow("SELECT COUNT(*) FROM pragma_table_info(?) WHERE name=?", table, col).Scan(&n); err != nil {
			logging.Errorf("v74: check %s.%s: %v", table, col, err)
			return false
		}
		return n == 0
	}
	if missing("users", "locked_until") {
		if _, err := db.Exec("ALTER TABLE users ADD COLUMN locked_until INTEGER"); err != nil {
			logging.Errorf("v74: users.locked_until: %v", err)
		}
	}
	if missing("user_identities", "provider_id") {
		if _, err := db.Exec("ALTER TABLE user_identities ADD COLUMN provider_id INTEGER"); err != nil {
			logging.Errorf("v74: user_identities.provider_id: %v", err)
			return
		}
		if _, err := db.Exec(`UPDATE user_identities SET provider_id = COALESCE(
			(SELECT MIN(p.id) FROM oidc_providers p
			 WHERE p.org_id IS NULL AND rtrim(p.issuer_url,'/') = rtrim(user_identities.issuer_url,'/')),
			(SELECT MIN(p.id) FROM oidc_providers p
			 WHERE rtrim(p.issuer_url,'/') = rtrim(user_identities.issuer_url,'/')
			 HAVING COUNT(*) = 1))`); err != nil {
			logging.Errorf("v74: bind identities to providers: %v", err)
		}
	}
}

// moveRoomsToLocations turns the old rooms table into child locations and
// points the events at them (v15, #687), then drops rooms and events.room_id.
func moveRoomsToLocations(tx *sql.Tx) error {
	if err := addColumn(tx, "locations", "parent_id INTEGER REFERENCES locations(id) ON DELETE CASCADE"); err != nil {
		return err
	}
	// #2238: the geohash index is no longer UNIQUE (v72 below).
	if err := execAll(tx, `CREATE INDEX IF NOT EXISTS idx_locations_parent_id ON locations(parent_id)`); err != nil {
		return err
	}
	hasRoomID, err := hasColumn(tx, "events", "room_id")
	if err != nil {
		return err
	}
	if hasRooms, err := hasColumn(tx, "rooms", "id"); err != nil {
		return err
	} else if hasRooms {
		if err := execAll(tx, `INSERT INTO locations (location, parent_id) SELECT name, location_id FROM rooms`); err != nil {
			return err
		}
		if hasRoomID {
			if err := execAll(tx, `UPDATE events SET location_id = (
				SELECT loc.id FROM rooms rm
				JOIN locations loc ON loc.parent_id = rm.location_id AND loc.location = rm.name
				WHERE rm.id = events.room_id
			) WHERE room_id IN (SELECT id FROM rooms)`); err != nil {
				return err
			}
		}
	}
	if hasRoomID { // before the table it refers to
		if err := execAll(tx, `ALTER TABLE events DROP COLUMN room_id`); err != nil {
			return err
		}
	}
	return execAll(tx, `DROP TABLE IF EXISTS rooms`)
}

// schemaMigrationsLegacy reports whether schema_migrations is the legacy
// table (id, migration_name, applied_at) found on dev/test/prod: it predates
// the versioned table, and CREATE TABLE IF NOT EXISTS in createTables left it
// in place (#2189).
func schemaMigrationsLegacy() bool {
	var tbl, col int
	db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='schema_migrations'").Scan(&tbl)
	db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('schema_migrations') WHERE name='version'").Scan(&col)
	return tbl > 0 && col == 0
}

// convertLegacySchemaMigrations renames the legacy table to
// schema_migrations_legacy (rows kept), creates the versioned table and
// records versions, which migrateDB has just run. From the next start on,
// every block runs once, as designed (#2189). One transaction on a dedicated
// connection: a failure leaves the legacy table as it was.
func convertLegacySchemaMigrations(versions []int) {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		logging.Errorf("convertLegacySchemaMigrations: get conn: %v", err)
		return
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		logging.Errorf("convertLegacySchemaMigrations: begin: %v", err)
		return
	}
	stmts := []string{
		`DROP TABLE IF EXISTS schema_migrations_legacy`,
		`ALTER TABLE schema_migrations RENAME TO schema_migrations_legacy`,
		`CREATE TABLE schema_migrations (
			version    INTEGER PRIMARY KEY,
			applied_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			tx.Rollback()
			logging.Errorf("convertLegacySchemaMigrations: %v", err)
			return
		}
	}
	for _, v := range versions {
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO schema_migrations(version) VALUES(?)", v); err != nil {
			tx.Rollback()
			logging.Errorf("convertLegacySchemaMigrations: version %d: %v", v, err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		logging.Errorf("convertLegacySchemaMigrations: commit: %v", err)
		return
	}
	logging.Infof("schema_migrations: converted the legacy table, %d versions recorded; the old one is kept as schema_migrations_legacy", len(versions))
}

// eventRemoteImagesDDL is migration 64's table (#2034).
const eventRemoteImagesDDL = `CREATE TABLE IF NOT EXISTS event_remote_images (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	event_id   INTEGER NOT NULL REFERENCES events(id) ON DELETE CASCADE,
	url        TEXT    NOT NULL,
	alt        TEXT    NOT NULL DEFAULT '',
	actor      TEXT    NOT NULL,
	note_id    TEXT    NOT NULL UNIQUE,
	status     TEXT    NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','approved')),
	created_at INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_event_remote_images_event ON event_remote_images(event_id, status)`

// missingColumnsDDL: {table, column, ALTER} of migration 63 (#2028).
var missingColumnsDDL = [][3]string{
	{"events", "source_missing_since", "ALTER TABLE events ADD COLUMN source_missing_since INTEGER"},
	{"events", "source_missing_handled", "ALTER TABLE events ADD COLUMN source_missing_handled INTEGER NOT NULL DEFAULT 0"},
	{"fetch_sources", "missing_action", "ALTER TABLE fetch_sources ADD COLUMN missing_action TEXT NOT NULL DEFAULT 'flag'"},
	{"fetch_sources", "last_event_count", "ALTER TABLE fetch_sources ADD COLUMN last_event_count INTEGER NOT NULL DEFAULT 0"},
}

func logUnmappedCountries() {
	rows, err := db.Query(`SELECT DISTINCT country FROM locations WHERE country != '' AND country_code IS NULL ORDER BY country`)
	if err != nil {
		return
	}
	defer rows.Close()
	var unknown []string
	for rows.Next() {
		var c string
		if rows.Scan(&c) == nil {
			unknown = append(unknown, c)
		}
	}
	if len(unknown) > 0 {
		logging.Warnf("%d location(s) have unmapped country values (fix via admin UI): %v", len(unknown), unknown)
	}
}

// ensureEventLookupIndexes creates the v80 indexes (#2431). The lookups are
// "suggestion_token = ?" and "duplicate_of_id = ?", which imply the IS NOT
// NULL of the partial indexes, so the planner can use them. Duplicate
// tokens (never expected: they are hashes of random values) get a plain
// index instead of failing the start.
func ensureEventLookupIndexes(q querier) {
	if _, err := q.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_events_suggestion_token_u
		ON events(suggestion_token) WHERE suggestion_token IS NOT NULL`); err != nil {
		logging.Errorf("migration 80: unique suggestion_token index: %v — using a plain one", err)
		q.Exec(`CREATE INDEX IF NOT EXISTS idx_events_suggestion_token_p
			ON events(suggestion_token) WHERE suggestion_token IS NOT NULL`)
	}
	if _, err := q.Exec(`CREATE INDEX IF NOT EXISTS idx_events_duplicate_of_id
		ON events(duplicate_of_id) WHERE duplicate_of_id IS NOT NULL`); err != nil {
		logging.Errorf("migration 80: duplicate_of_id index: %v", err)
	}
}

// updatedByIDTables get updatedByIDColumn in migration 81 (#2438).
var updatedByIDTables = []string{"locations", "musicians", "organizations"}

const updatedByIDColumn = "updated_by_id INTEGER REFERENCES users(id) ON DELETE SET NULL"

// userLangColumn: migration 82 (#2439).
const userLangColumn = "lang TEXT NOT NULL DEFAULT ''"
