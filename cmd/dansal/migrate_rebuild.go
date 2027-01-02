package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/ademant/dansal/internal/logging"
)

// migrateUsersRoles trims the users.role CHECK constraint back to the four
// active roles (admin, user, publisher, viewer), removing accountant and visitor
// which were prepared for a booking system that has since been removed.
// SQLite requires full table recreation to change a constraint.
func migrateUsersRoles() {
	var schema string
	if err := db.QueryRow(
		"SELECT sql FROM sqlite_master WHERE type='table' AND name='users'",
	).Scan(&schema); err != nil || !strings.Contains(schema, "accountant") {
		return // already up to date
	}

	conn, err := db.Conn(context.Background())
	if err != nil {
		logging.Errorf("migrateUsersRoles: get conn: %v", err)
		return
	}
	defer conn.Close()

	if _, err = conn.ExecContext(context.Background(), "PRAGMA foreign_keys=OFF"); err != nil {
		logging.Errorf("migrateUsersRoles: pragma off: %v", err)
		return
	}

	tx, err := conn.BeginTx(context.Background(), nil)
	if err != nil {
		logging.Errorf("migrateUsersRoles: begin: %v", err)
		conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
		return
	}

	stmts := []string{
		`CREATE TABLE users_v2 (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			username TEXT UNIQUE NOT NULL,
			email TEXT UNIQUE NOT NULL,
			password_hash TEXT NOT NULL,
			role TEXT DEFAULT 'user' CHECK(role IN ('admin','user','publisher','viewer')),
			telegram TEXT,
			matrix TEXT,
			email_verified INTEGER DEFAULT 0,
			telegram_verified INTEGER DEFAULT 0,
			matrix_verified INTEGER DEFAULT 0,
			disabled INTEGER DEFAULT 0,
			failed_login_count INTEGER DEFAULT 0,
			failed_login_since DATETIME,
			last_magic_sent_at DATETIME,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`INSERT INTO users_v2
			SELECT id, username, email, password_hash,
			       CASE WHEN role IN ('admin','user','publisher','viewer') THEN role ELSE 'user' END,
			       telegram, matrix,
			       email_verified, telegram_verified, matrix_verified, disabled,
			       failed_login_count, failed_login_since, last_magic_sent_at, created_at
			FROM users`,
		`DROP TABLE users`,
		`ALTER TABLE users_v2 RENAME TO users`,
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(context.Background(), stmt); err != nil {
			tx.Rollback()
			conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
			logging.Errorf("migrateUsersRoles: %v", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		logging.Errorf("migrateUsersRoles: commit: %v", err)
	}
	conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
}

func migrateLocationsLatLng() {
	var schema string
	if err := db.QueryRow(
		"SELECT sql FROM sqlite_master WHERE type='table' AND name='locations'",
	).Scan(&schema); err != nil || strings.Contains(schema, "latitude REAL") {
		return
	}

	conn, err := db.Conn(context.Background())
	if err != nil {
		logging.Errorf("migrateLocationsLatLng: %v", err)
		return
	}
	defer conn.Close()

	if _, err = conn.ExecContext(context.Background(), "PRAGMA foreign_keys=OFF"); err != nil {
		logging.Errorf("migrateLocationsLatLng: pragma off: %v", err)
		return
	}

	tx, err := conn.BeginTx(context.Background(), nil)
	if err != nil {
		conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
		logging.Errorf("migrateLocationsLatLng: begin: %v", err)
		return
	}

	stmts := []string{
		`CREATE TABLE locations_v2 (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			location TEXT NOT NULL,
			short_name TEXT,
			address TEXT,
			zipcode TEXT,
			town TEXT,
			country TEXT,
			latitude REAL,
			longitude REAL,
			internetsite TEXT,
			organization_id INTEGER,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`INSERT INTO locations_v2 SELECT id, location, short_name, address, zipcode, town, country,
			CASE WHEN latitude IS NULL OR latitude = '' THEN NULL ELSE CAST(latitude AS REAL) END,
			CASE WHEN longitude IS NULL OR longitude = '' THEN NULL ELSE CAST(longitude AS REAL) END,
			internetsite, organization_id, created_at FROM locations`,
		`DROP TABLE locations`,
		`ALTER TABLE locations_v2 RENAME TO locations`,
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(context.Background(), stmt); err != nil {
			tx.Rollback()
			conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
			logging.Errorf("migrateLocationsLatLng: %v", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		logging.Errorf("migrateLocationsLatLng: commit: %v", err)
	}
	conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
}

// migrateContactPostsCheckConstraint rebuilds contact_posts when the CHECK
// constraint is missing 'ticket_offer' and 'ticket_request'.
func migrateContactPostsCheckConstraint() {
	var schema string
	if err := db.QueryRow(
		"SELECT sql FROM sqlite_master WHERE type='table' AND name='contact_posts'",
	).Scan(&schema); err != nil || strings.Contains(schema, "ticket_offer") {
		return
	}

	conn, err := db.Conn(context.Background())
	if err != nil {
		logging.Errorf("migrateContactPostsCheckConstraint: get conn: %v", err)
		return
	}
	defer conn.Close()

	if _, err = conn.ExecContext(context.Background(), "PRAGMA foreign_keys=OFF"); err != nil {
		logging.Errorf("migrateContactPostsCheckConstraint: pragma off: %v", err)
		return
	}

	tx, err := conn.BeginTx(context.Background(), nil)
	if err != nil {
		conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
		logging.Errorf("migrateContactPostsCheckConstraint: begin: %v", err)
		return
	}

	stmts := []string{
		`CREATE TABLE contact_posts_v2 (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			event_id INTEGER NOT NULL,
			type TEXT NOT NULL CHECK(type IN ('ride_offer','ride_request','sleep_offer','sleep_request','ticket_offer','ticket_request')),
			city TEXT NOT NULL,
			persons INTEGER NOT NULL DEFAULT 1,
			message TEXT DEFAULT '',
			nickname TEXT NOT NULL,
			email TEXT NOT NULL DEFAULT '',
			telegram_username TEXT,
			poster_telegram_chat_id TEXT,
			email_verified INTEGER DEFAULT 0,
			verify_token TEXT UNIQUE,
			delete_token TEXT UNIQUE,
			expires_at DATETIME NOT NULL,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE
		)`,
		`INSERT INTO contact_posts_v2 SELECT id, event_id, type, city, persons, message, nickname,
			email, COALESCE(telegram_username,NULL), COALESCE(poster_telegram_chat_id,NULL),
			email_verified, verify_token, delete_token, expires_at, created_at FROM contact_posts`,
		`DROP TABLE contact_posts`,
		`ALTER TABLE contact_posts_v2 RENAME TO contact_posts`,
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(context.Background(), stmt); err != nil {
			tx.Rollback()
			conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
			logging.Errorf("migrateContactPostsCheckConstraint: %v", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		logging.Errorf("migrateContactPostsCheckConstraint: commit: %v", err)
	}
	conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
	logging.Infof("migrateContactPostsCheckConstraint: rebuilt contact_posts with ticket types")
}

// migrateContactPostsLostFound extends the CHECK constraint to include lost_item / found_item.
func migrateContactPostsLostFound() {
	var schema string
	if err := db.QueryRow(
		"SELECT sql FROM sqlite_master WHERE type='table' AND name='contact_posts'",
	).Scan(&schema); err != nil || strings.Contains(schema, "lost_item") {
		return
	}

	conn, err := db.Conn(context.Background())
	if err != nil {
		logging.Errorf("migrateContactPostsLostFound: get conn: %v", err)
		return
	}
	defer conn.Close()
	if _, err = conn.ExecContext(context.Background(), "PRAGMA foreign_keys=OFF"); err != nil {
		logging.Errorf("migrateContactPostsLostFound: pragma off: %v", err)
		return
	}
	tx, err := conn.BeginTx(context.Background(), nil)
	if err != nil {
		conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
		logging.Errorf("migrateContactPostsLostFound: begin: %v", err)
		return
	}
	stmts := []string{
		`CREATE TABLE contact_posts_v3 (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			event_id INTEGER NOT NULL,
			type TEXT NOT NULL CHECK(type IN ('ride_offer','ride_request','sleep_offer','sleep_request','ticket_offer','ticket_request','lost_item','found_item')),
			city TEXT NOT NULL,
			persons INTEGER NOT NULL DEFAULT 1,
			message TEXT DEFAULT '',
			nickname TEXT NOT NULL,
			email TEXT NOT NULL DEFAULT '',
			telegram_username TEXT,
			poster_telegram_chat_id TEXT,
			email_verified INTEGER DEFAULT 0,
			manage_token TEXT UNIQUE,
			user_id INTEGER REFERENCES users(id),
			expires_at INTEGER NOT NULL,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE
		)`,
		`INSERT INTO contact_posts_v3 SELECT id,event_id,type,city,persons,message,nickname,email,
			COALESCE(telegram_username,NULL),COALESCE(poster_telegram_chat_id,NULL),
			email_verified,manage_token,user_id,expires_at,created_at FROM contact_posts`,
		`DROP TABLE contact_posts`,
		`ALTER TABLE contact_posts_v3 RENAME TO contact_posts`,
		`CREATE INDEX IF NOT EXISTS idx_contact_posts_event_id ON contact_posts(event_id)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_contact_posts_manage_token ON contact_posts(manage_token)`,
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(context.Background(), stmt); err != nil {
			tx.Rollback()
			conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
			logging.Errorf("migrateContactPostsLostFound: %v", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		logging.Errorf("migrateContactPostsLostFound: commit: %v", err)
	}
	conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
	logging.Infof("migrateContactPostsLostFound: added lost_item/found_item types")
}

// migrateUsersDropUsername rebuilds the users table to replace username with display_name.
// Existing usernames are copied into display_name. Returns immediately if username column
// is already gone.
func migrateUsersDropUsername() {
	var schema string
	if err := db.QueryRow(
		"SELECT sql FROM sqlite_master WHERE type='table' AND name='users'",
	).Scan(&schema); err != nil || !strings.Contains(schema, "username") {
		return
	}

	conn, err := db.Conn(context.Background())
	if err != nil {
		logging.Errorf("migrateUsersDropUsername: get conn: %v", err)
		return
	}
	defer conn.Close()
	if _, err = conn.ExecContext(context.Background(), "PRAGMA foreign_keys=OFF"); err != nil {
		logging.Errorf("migrateUsersDropUsername: pragma off: %v", err)
		return
	}
	tx, err := conn.BeginTx(context.Background(), nil)
	if err != nil {
		conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
		logging.Errorf("migrateUsersDropUsername: begin: %v", err)
		return
	}
	stmts := []string{
		`CREATE TABLE users_v2 (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			email TEXT UNIQUE NOT NULL,
			display_name TEXT,
			password_hash TEXT NOT NULL DEFAULT '',
			role TEXT DEFAULT 'user' CHECK(role IN ('admin', 'user', 'publisher', 'viewer')),
			telegram TEXT,
			matrix TEXT,
			email_verified INTEGER DEFAULT 0,
			telegram_verified INTEGER DEFAULT 0,
			matrix_verified INTEGER DEFAULT 0,
			disabled INTEGER DEFAULT 0,
			failed_login_count INTEGER DEFAULT 0,
			failed_login_since INTEGER,
			last_magic_sent_at INTEGER,
			description TEXT,
			mastodon TEXT,
			website TEXT,
			telegram_chat_id TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`INSERT INTO users_v2 (id, email, display_name, password_hash, role, telegram, matrix,
		  email_verified, telegram_verified, matrix_verified, disabled, failed_login_count,
		  failed_login_since, last_magic_sent_at, description, mastodon, website, telegram_chat_id, created_at)
		 SELECT id, email, username, password_hash, role, telegram, matrix,
		  COALESCE(email_verified,0), COALESCE(telegram_verified,0), COALESCE(matrix_verified,0),
		  COALESCE(disabled,0), COALESCE(failed_login_count,0),
		  failed_login_since, last_magic_sent_at, description, mastodon, website, telegram_chat_id, created_at
		 FROM users`,
		`DROP TABLE users`,
		`ALTER TABLE users_v2 RENAME TO users`,
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(context.Background(), stmt); err != nil {
			tx.Rollback()
			conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
			logging.Errorf("migrateUsersDropUsername: %v", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		logging.Errorf("migrateUsersDropUsername: commit: %v", err)
	}
	conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
	logging.Infof("migrateUsersDropUsername: replaced username with display_name (backfilled from existing usernames)")
}

// migrateInviteLinksRole rebuilds invite_links to add a CHECK constraint on
// the role column, matching the constraint already present on users.role.
func migrateInviteLinksRole() {
	var schema string
	if err := db.QueryRow(
		"SELECT sql FROM sqlite_master WHERE type='table' AND name='invite_links'",
	).Scan(&schema); err != nil || strings.Contains(schema, "role IN ('admin'") {
		return
	}

	conn, err := db.Conn(context.Background())
	if err != nil {
		logging.Errorf("migrateInviteLinksRole: get conn: %v", err)
		return
	}
	defer conn.Close()

	if _, err = conn.ExecContext(context.Background(), "PRAGMA foreign_keys=OFF"); err != nil {
		logging.Errorf("migrateInviteLinksRole: pragma off: %v", err)
		return
	}

	tx, err := conn.BeginTx(context.Background(), nil)
	if err != nil {
		conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
		logging.Errorf("migrateInviteLinksRole: begin: %v", err)
		return
	}

	stmts := []string{
		`CREATE TABLE invite_links_v2 (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			token TEXT UNIQUE NOT NULL,
			created_by INTEGER NOT NULL,
			role TEXT NOT NULL DEFAULT 'user' CHECK(role IN ('admin', 'user', 'publisher', 'viewer')),
			org_id INTEGER,
			expires_at INTEGER NOT NULL,
			used_at INTEGER,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY (created_by) REFERENCES users(id) ON DELETE CASCADE,
			FOREIGN KEY (org_id) REFERENCES organizations(id) ON DELETE SET NULL
		)`,
		`INSERT INTO invite_links_v2
			SELECT id, token, created_by, role, org_id, expires_at, used_at, created_at
			FROM invite_links`,
		`DROP TABLE invite_links`,
		`ALTER TABLE invite_links_v2 RENAME TO invite_links`,
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(context.Background(), stmt); err != nil {
			tx.Rollback()
			conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
			logging.Errorf("migrateInviteLinksRole: %v", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		logging.Errorf("migrateInviteLinksRole: commit: %v", err)
	}
	conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
	logging.Infof("migrateInviteLinksRole: added CHECK constraint on role")
}

// migrateEventsFK adds FOREIGN KEY constraints on organization_id and
// fetch_source_id to the events table (SQLite requires a full table rebuild).
func migrateEventsFK() {
	var schema string
	if err := db.QueryRow(
		"SELECT sql FROM sqlite_master WHERE type='table' AND name='events'",
	).Scan(&schema); err != nil || strings.Contains(schema, "FOREIGN KEY (organization_id)") {
		return
	}

	conn, err := db.Conn(context.Background())
	if err != nil {
		logging.Errorf("migrateEventsFK: get conn: %v", err)
		return
	}
	defer conn.Close()

	if _, err = conn.ExecContext(context.Background(), "PRAGMA foreign_keys=OFF"); err != nil {
		logging.Errorf("migrateEventsFK: pragma off: %v", err)
		return
	}

	tx, err := conn.BeginTx(context.Background(), nil)
	if err != nil {
		conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
		logging.Errorf("migrateEventsFK: begin: %v", err)
		return
	}

	stmts := []string{
		`CREATE TABLE events_v2 (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			uid TEXT UNIQUE,
			title TEXT NOT NULL,
			description TEXT,
			start_time INTEGER NOT NULL,
			end_time INTEGER NOT NULL,
			location_id INTEGER,
			organization_id INTEGER,
			has_ball INTEGER DEFAULT 0,
			has_workshop INTEGER DEFAULT 0,
			has_festival INTEGER DEFAULT 0,
			is_cancelled INTEGER DEFAULT 0,
			is_published INTEGER DEFAULT 0,
			short_code TEXT UNIQUE,
			url TEXT,
			source TEXT,
			source_last_modified INTEGER,
			pricing TEXT,
			workshop_difficulty TEXT DEFAULT '',
			booking_url TEXT DEFAULT '',
			availability TEXT DEFAULT '',
			tickets_total INTEGER DEFAULT 0,
			booking_enabled INTEGER DEFAULT 0,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			changed_at INTEGER,
			changed_by TEXT DEFAULT '',
			fetch_source_id INTEGER,
			suggester_email TEXT DEFAULT '',
			suggestion_token TEXT,
			FOREIGN KEY (location_id)     REFERENCES locations(id),
			FOREIGN KEY (organization_id) REFERENCES organizations(id) ON DELETE SET NULL,
			FOREIGN KEY (fetch_source_id) REFERENCES fetch_sources(id) ON DELETE SET NULL
		)`,
		`INSERT INTO events_v2
			SELECT id, uid, title, description, start_time, end_time, location_id, organization_id,
				has_ball, has_workshop, has_festival, is_cancelled, is_published, short_code,
				url, source, source_last_modified, pricing, workshop_difficulty, booking_url,
				availability, tickets_total, booking_enabled, created_at, changed_at, changed_by,
				fetch_source_id, suggester_email, suggestion_token FROM events`,
		`DROP TABLE events`,
		`ALTER TABLE events_v2 RENAME TO events`,
		`CREATE INDEX IF NOT EXISTS idx_events_url             ON events(url) WHERE url IS NOT NULL`,
		`CREATE INDEX IF NOT EXISTS idx_events_published_start ON events(is_published, start_time)`,
		`CREATE INDEX IF NOT EXISTS idx_events_title_location  ON events(title, location_id)`,
		`CREATE INDEX IF NOT EXISTS idx_events_location_id     ON events(location_id)`,
		`CREATE INDEX IF NOT EXISTS idx_events_organization_id ON events(organization_id) WHERE organization_id IS NOT NULL`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_events_uid ON events(uid) WHERE uid IS NOT NULL`,
		`CREATE INDEX IF NOT EXISTS idx_events_end_time        ON events(end_time)`,
		`CREATE INDEX IF NOT EXISTS idx_events_created_at      ON events(created_at)`,
		`CREATE INDEX IF NOT EXISTS idx_events_suggestion_token ON events(suggestion_token)`,
		`CREATE INDEX IF NOT EXISTS idx_events_time_range      ON events(start_time, end_time)`,
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(context.Background(), stmt); err != nil {
			tx.Rollback()
			conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
			logging.Errorf("migrateEventsFK: %v", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		logging.Errorf("migrateEventsFK: commit: %v", err)
	}
	conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
	logging.Infof("migrateEventsFK: added FK constraints on organization_id and fetch_source_id")
}

// migrateEventTagsFK adds FOREIGN KEY (tag) REFERENCES tags(slug) ON DELETE CASCADE
// to event_tags. Orphaned rows are deleted first so the new FK is not violated.
func migrateEventTagsFK() {
	var schema string
	db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='event_tags'").Scan(&schema)
	if strings.Contains(schema, "REFERENCES tags") {
		return
	}
	db.Exec("DELETE FROM event_tags WHERE tag NOT IN (SELECT slug FROM tags)")
	conn, err := db.Conn(context.Background())
	if err != nil {
		logging.Errorf("migrateEventTagsFK: get conn: %v", err)
		return
	}
	defer conn.Close()
	ctx := context.Background()
	conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF")
	stmts := []string{
		`CREATE TABLE event_tags_new (
			event_id INTEGER NOT NULL,
			tag TEXT NOT NULL,
			PRIMARY KEY (event_id, tag),
			FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE,
			FOREIGN KEY (tag) REFERENCES tags(slug) ON DELETE CASCADE
		)`,
		`INSERT INTO event_tags_new SELECT event_id, tag FROM event_tags`,
		`DROP TABLE event_tags`,
		`ALTER TABLE event_tags_new RENAME TO event_tags`,
	}
	for _, s := range stmts {
		if _, err := conn.ExecContext(ctx, s); err != nil {
			conn.ExecContext(ctx, "PRAGMA foreign_keys=ON")
			logging.Errorf("migrateEventTagsFK: %v", err)
			return
		}
	}
	conn.ExecContext(ctx, "PRAGMA foreign_keys=ON")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_event_tags_tag ON event_tags(tag, event_id)")
	logging.Infof("migrateEventTagsFK: added FK from event_tags.tag to tags.slug")
}

// migrateEventTagsDropTagFK rebuilds event_tags without the FK on tag → tags.slug
// so feed-provided category slugs are preserved rather than rejected or filtered.
// Idempotent: no-op when the schema no longer references tags.
func migrateEventTagsDropTagFK() {
	var schema string
	db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='event_tags'").Scan(&schema)
	if !strings.Contains(schema, "REFERENCES tags") {
		return
	}
	conn, err := db.Conn(context.Background())
	if err != nil {
		logging.Errorf("migrateEventTagsDropTagFK: get conn: %v", err)
		return
	}
	defer conn.Close()
	ctx := context.Background()
	conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF")
	stmts := []string{
		`CREATE TABLE event_tags_new (
			event_id INTEGER NOT NULL,
			tag TEXT NOT NULL,
			PRIMARY KEY (event_id, tag),
			FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE
		)`,
		`INSERT INTO event_tags_new SELECT event_id, tag FROM event_tags`,
		`DROP TABLE event_tags`,
		`ALTER TABLE event_tags_new RENAME TO event_tags`,
	}
	for _, s := range stmts {
		if _, err := conn.ExecContext(ctx, s); err != nil {
			conn.ExecContext(ctx, "PRAGMA foreign_keys=ON")
			logging.Errorf("migrateEventTagsDropTagFK: %v", err)
			return
		}
	}
	conn.ExecContext(ctx, "PRAGMA foreign_keys=ON")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_event_tags_tag ON event_tags(tag, event_id)")
	logging.Infof("migrateEventTagsDropTagFK: removed FK from event_tags.tag to tags.slug")
}

// rebuildTable runs a CHECK-widening table rebuild (create shadow, copy rows,
// drop original, rename shadow into place) for the migrate*Type/EnumChecks
// functions below. #1419: these used to run as loose statements with no
// transaction, so one failure mid-sequence left the shadow table behind and
// every later rebuild of that table failed at startup with "table x_chk
// already exists" (only visible in the journal). Now a leftover shadow from
// an older failed run is dropped first, and the sequence runs in a single
// transaction on a dedicated connection, so a failure rolls back cleanly and
// the next startup simply retries.
func rebuildTable(shadow string, stmts []string) error {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("get conn: %w", err)
	}
	defer conn.Close()
	// PRAGMA foreign_keys is a no-op inside a transaction: toggle it outside.
	conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF")
	defer conn.ExecContext(ctx, "PRAGMA foreign_keys=ON")
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DROP TABLE IF EXISTS "+shadow); err != nil {
		return err
	}
	for _, st := range stmts {
		if _, err := tx.ExecContext(ctx, st); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// migrateFetchSourcesTypeCheck adds CHECK(type IN (...)) to fetch_sources.type.
// Any row with a now-invalid type is coerced to 'ical' before the rebuild.
func migrateFetchSourcesTypeCheck() {
	var schema string
	db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='fetch_sources'").Scan(&schema)
	if strings.Contains(schema, "CHECK(type IN") || strings.Contains(schema, "CHECK (type IN") {
		return
	}
	if err := rebuildTable("fetch_sources_chk", []string{
		`CREATE TABLE fetch_sources_chk (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			url TEXT UNIQUE NOT NULL,
			type TEXT NOT NULL DEFAULT 'ical' CHECK(type IN ('ical','json','folkdance-json','gancio-json','rss')),
			tags TEXT,
			organization_id INTEGER REFERENCES organizations(id) ON DELETE SET NULL,
			last_fetched_at INTEGER,
			last_result TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			template_id INTEGER,
			template_mode TEXT NOT NULL DEFAULT '',
			template_data TEXT,
			consecutive_failures INTEGER NOT NULL DEFAULT 0,
			dance_ids TEXT DEFAULT '[]',
			created_by_id INTEGER REFERENCES users(id),
			updated_at INTEGER,
			updated_by TEXT DEFAULT ''
		)`,
		`INSERT INTO fetch_sources_chk
			(id, url, type, tags, organization_id, last_fetched_at, last_result,
			 created_at, template_id, template_mode, template_data, consecutive_failures,
			 dance_ids, created_by_id, updated_at, updated_by)
		SELECT id, url,
			CASE WHEN type IN ('ical','json','folkdance-json','gancio-json','rss') THEN type ELSE 'ical' END,
			tags, organization_id, last_fetched_at, last_result,
			created_at, template_id, template_mode, template_data,
			COALESCE(consecutive_failures, 0),
			COALESCE(dance_ids, '[]'),
			created_by_id, updated_at, COALESCE(updated_by, '')
		FROM fetch_sources`,
		`DROP TABLE fetch_sources`,
		`ALTER TABLE fetch_sources_chk RENAME TO fetch_sources`,
	}); err != nil {
		logging.Errorf("migrateFetchSourcesTypeCheck: %v", err)
		return
	}
	db.Exec("CREATE INDEX IF NOT EXISTS idx_fetch_sources_organization_id ON fetch_sources(organization_id)")
	logging.Infof("migrateFetchSourcesTypeCheck: added CHECK constraint to fetch_sources.type")
}

// migrateFetchSourcesKuferType widens fetch_sources.type's CHECK constraint to
// allow 'kufer' (#932), following the exact rebuild pattern used when 'rss'
// was added in migrateFetchSourcesTypeCheck.
func migrateFetchSourcesKuferType() {
	var schema string
	db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='fetch_sources'").Scan(&schema)
	if strings.Contains(schema, "'kufer'") {
		return
	}
	if err := rebuildTable("fetch_sources_chk", []string{
		`CREATE TABLE fetch_sources_chk (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			url TEXT UNIQUE NOT NULL,
			type TEXT NOT NULL DEFAULT 'ical' CHECK(type IN ('ical','json','folkdance-json','gancio-json','rss','kufer')),
			tags TEXT,
			organization_id INTEGER REFERENCES organizations(id) ON DELETE SET NULL,
			last_fetched_at INTEGER,
			last_result TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			template_id INTEGER,
			template_mode TEXT NOT NULL DEFAULT '',
			template_data TEXT,
			consecutive_failures INTEGER NOT NULL DEFAULT 0,
			dance_ids TEXT DEFAULT '[]',
			created_by_id INTEGER REFERENCES users(id),
			updated_at INTEGER,
			updated_by TEXT DEFAULT '',
			kufer_config TEXT
		)`,
		`INSERT INTO fetch_sources_chk
			(id, url, type, tags, organization_id, last_fetched_at, last_result,
			 created_at, template_id, template_mode, template_data, consecutive_failures,
			 dance_ids, created_by_id, updated_at, updated_by, kufer_config)
		SELECT id, url, type, tags, organization_id, last_fetched_at, last_result,
			created_at, template_id, template_mode, template_data,
			COALESCE(consecutive_failures, 0),
			COALESCE(dance_ids, '[]'),
			created_by_id, updated_at, COALESCE(updated_by, ''), NULL
		FROM fetch_sources`,
		`DROP TABLE fetch_sources`,
		`ALTER TABLE fetch_sources_chk RENAME TO fetch_sources`,
	}); err != nil {
		logging.Errorf("migrateFetchSourcesKuferType: %v", err)
		return
	}
	db.Exec("CREATE INDEX IF NOT EXISTS idx_fetch_sources_organization_id ON fetch_sources(organization_id)")
	logging.Infof("migrateFetchSourcesKuferType: added 'kufer' to fetch_sources.type CHECK constraint")
}

// migrateFetchSourcesJcalType widens fetch_sources.type's CHECK constraint to
// allow 'jcal' (#1377), following the exact rebuild pattern used when
// 'kufer' was added in migrateFetchSourcesKuferType.
func migrateFetchSourcesJcalType() {
	var schema string
	db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='fetch_sources'").Scan(&schema)
	if strings.Contains(schema, "'jcal'") {
		return
	}
	if err := rebuildTable("fetch_sources_chk", []string{
		// #1376: dance_ids (an early denormalized column) was dropped in
		// favor of the fetch_source_dances join table, and category_filter
		// was added, both *before* this rebuild is ever actually reached on
		// a real DB (migrateDB() runs every block in sequence every startup)
		// — this rebuild's column list must track the table's real current
		// shape, not the shape it had when this function was first written,
		// or it silently drops category_filter data (and errors out on the
		// no-longer-existent dance_ids, since CREATE TABLE + rebuild happens
		// unconditionally once the version guard above lets it through).
		`CREATE TABLE fetch_sources_chk (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			url TEXT UNIQUE NOT NULL,
			type TEXT NOT NULL DEFAULT 'ical' CHECK(type IN ('ical','json','folkdance-json','gancio-json','rss','kufer','jcal')),
			tags TEXT,
			organization_id INTEGER REFERENCES organizations(id) ON DELETE SET NULL,
			last_fetched_at INTEGER,
			last_result TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			template_id INTEGER,
			template_mode TEXT NOT NULL DEFAULT '',
			template_data TEXT,
			consecutive_failures INTEGER NOT NULL DEFAULT 0,
			created_by_id INTEGER REFERENCES users(id),
			updated_at INTEGER,
			updated_by TEXT DEFAULT '',
			kufer_config TEXT,
			category_filter TEXT
		)`,
		`INSERT INTO fetch_sources_chk
			(id, url, type, tags, organization_id, last_fetched_at, last_result,
			 created_at, template_id, template_mode, template_data, consecutive_failures,
			 created_by_id, updated_at, updated_by, kufer_config, category_filter)
		SELECT id, url, type, tags, organization_id, last_fetched_at, last_result,
			created_at, template_id, template_mode, template_data,
			COALESCE(consecutive_failures, 0),
			created_by_id, updated_at, COALESCE(updated_by, ''), kufer_config, category_filter
		FROM fetch_sources`,
		`DROP TABLE fetch_sources`,
		`ALTER TABLE fetch_sources_chk RENAME TO fetch_sources`,
	}); err != nil {
		logging.Errorf("migrateFetchSourcesJcalType: %v", err)
		return
	}
	db.Exec("CREATE INDEX IF NOT EXISTS idx_fetch_sources_organization_id ON fetch_sources(organization_id)")
	logging.Infof("migrateFetchSourcesJcalType: added 'jcal' to fetch_sources.type CHECK constraint")
}

// fetchSourcesColumns is every fetch_sources column at the time of the
// 'activitypub' rebuild (#2024), in table order.
const fetchSourcesColumns = `id, url, type, tags, organization_id, last_fetched_at, last_result,
	created_at, template_id, template_mode, template_data, consecutive_failures,
	created_by_id, updated_at, updated_by, kufer_config, category_filter, imported_once,
	licence, attribution, terms_url, opt_out, robots_ack_at, robots_ack_by,
	robots_ack_reason, robots_ack_rule, max_past_days, max_future_days, publish_mode,
	missing_action, last_event_count`

// migrateFetchSourcesActivityPubType widens fetch_sources.type's CHECK
// constraint to allow 'activitypub' (#2024): a followed fediverse account
// as an event source. Same rebuild pattern as migrateFetchSourcesJsonldType,
// with every column the table has by now.
func migrateFetchSourcesActivityPubType() {
	var schema string
	db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='fetch_sources'").Scan(&schema)
	if schema == "" || strings.Contains(schema, "'activitypub'") {
		return
	}
	if err := rebuildTable("fetch_sources_chk", []string{
		`CREATE TABLE fetch_sources_chk (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			url TEXT UNIQUE NOT NULL,
			type TEXT NOT NULL DEFAULT 'ical' CHECK(type IN ('ical','json','folkdance-json','gancio-json','rss','kufer','jcal','jsonld','activitypub')),
			tags TEXT,
			organization_id INTEGER REFERENCES organizations(id) ON DELETE SET NULL,
			last_fetched_at INTEGER,
			last_result TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			template_id INTEGER,
			template_mode TEXT NOT NULL DEFAULT '',
			template_data TEXT,
			consecutive_failures INTEGER NOT NULL DEFAULT 0,
			created_by_id INTEGER REFERENCES users(id),
			updated_at INTEGER,
			updated_by TEXT DEFAULT '',
			kufer_config TEXT,
			category_filter TEXT,
			imported_once INTEGER NOT NULL DEFAULT 0,
			licence TEXT NOT NULL DEFAULT '',
			attribution TEXT NOT NULL DEFAULT '',
			terms_url TEXT NOT NULL DEFAULT '',
			opt_out INTEGER NOT NULL DEFAULT 0,
			robots_ack_at TEXT NOT NULL DEFAULT '',
			robots_ack_by TEXT NOT NULL DEFAULT '',
			robots_ack_reason TEXT NOT NULL DEFAULT '',
			robots_ack_rule TEXT NOT NULL DEFAULT '',
			max_past_days INTEGER NOT NULL DEFAULT 1,
			max_future_days INTEGER NOT NULL DEFAULT 365,
			publish_mode TEXT NOT NULL DEFAULT 'auto',
			missing_action TEXT NOT NULL DEFAULT 'flag',
			last_event_count INTEGER NOT NULL DEFAULT 0
		)`,
		`INSERT INTO fetch_sources_chk (` + fetchSourcesColumns + `) SELECT ` + fetchSourcesColumns + ` FROM fetch_sources`,
		`DROP TABLE fetch_sources`,
		`ALTER TABLE fetch_sources_chk RENAME TO fetch_sources`,
	}); err != nil {
		logging.Errorf("migrateFetchSourcesActivityPubType: %v", err)
		return
	}
	db.Exec("CREATE INDEX IF NOT EXISTS idx_fetch_sources_organization_id ON fetch_sources(organization_id)")
	logging.Infof("migrateFetchSourcesActivityPubType: added 'activitypub' to fetch_sources.type CHECK constraint")
}

// fetchSourcesColumnsV78 is fetchSourcesColumns plus v78's sitemap_path.
const fetchSourcesColumnsV78 = fetchSourcesColumns + `, sitemap_path`

// migrateFetchSourcesSitemapICalType widens fetch_sources.type's CHECK to
// allow 'sitemap-ical' (#2391). Runs after v78 added sitemap_path.
func migrateFetchSourcesSitemapICalType() {
	var schema string
	db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='fetch_sources'").Scan(&schema)
	if schema == "" || strings.Contains(schema, "'sitemap-ical'") {
		return
	}
	if err := rebuildTable("fetch_sources_chk", []string{
		`CREATE TABLE fetch_sources_chk (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			url TEXT UNIQUE NOT NULL,
			type TEXT NOT NULL DEFAULT 'ical' CHECK(type IN ('ical','json','folkdance-json','gancio-json','rss','kufer','jcal','jsonld','activitypub','sitemap-ical')),
			tags TEXT,
			organization_id INTEGER REFERENCES organizations(id) ON DELETE SET NULL,
			last_fetched_at INTEGER,
			last_result TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			template_id INTEGER,
			template_mode TEXT NOT NULL DEFAULT '',
			template_data TEXT,
			consecutive_failures INTEGER NOT NULL DEFAULT 0,
			created_by_id INTEGER REFERENCES users(id),
			updated_at INTEGER,
			updated_by TEXT DEFAULT '',
			kufer_config TEXT,
			category_filter TEXT,
			imported_once INTEGER NOT NULL DEFAULT 0,
			licence TEXT NOT NULL DEFAULT '',
			attribution TEXT NOT NULL DEFAULT '',
			terms_url TEXT NOT NULL DEFAULT '',
			opt_out INTEGER NOT NULL DEFAULT 0,
			robots_ack_at TEXT NOT NULL DEFAULT '',
			robots_ack_by TEXT NOT NULL DEFAULT '',
			robots_ack_reason TEXT NOT NULL DEFAULT '',
			robots_ack_rule TEXT NOT NULL DEFAULT '',
			max_past_days INTEGER NOT NULL DEFAULT 1,
			max_future_days INTEGER NOT NULL DEFAULT 365,
			publish_mode TEXT NOT NULL DEFAULT 'auto',
			missing_action TEXT NOT NULL DEFAULT 'flag',
			last_event_count INTEGER NOT NULL DEFAULT 0,
			sitemap_path TEXT NOT NULL DEFAULT ''
		)`,
		`INSERT INTO fetch_sources_chk (` + fetchSourcesColumnsV78 + `) SELECT ` + fetchSourcesColumnsV78 + ` FROM fetch_sources`,
		`DROP TABLE fetch_sources`,
		`ALTER TABLE fetch_sources_chk RENAME TO fetch_sources`,
	}); err != nil {
		logging.Errorf("migrateFetchSourcesSitemapICalType: %v", err)
		return
	}
	db.Exec("CREATE INDEX IF NOT EXISTS idx_fetch_sources_organization_id ON fetch_sources(organization_id)")
	logging.Infof("migrateFetchSourcesSitemapICalType: added 'sitemap-ical' to fetch_sources.type CHECK constraint")
}

// migrateFetchSourcesJsonldType widens fetch_sources.type's CHECK constraint
// to allow 'jsonld' (#1376), following the exact rebuild pattern used when
// 'jcal' was added in migrateFetchSourcesJcalType.
func migrateFetchSourcesJsonldType() {
	var schema string
	db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='fetch_sources'").Scan(&schema)
	if strings.Contains(schema, "'jsonld'") {
		return
	}
	// #1419: the safety net in migrateDB() may already have added
	// imported_once while this rebuild was still failing — carry its values
	// over instead of resetting them, so a one-shot jsonld import isn't redone.
	importedOnce := "0"
	var hasImportedOnce int
	db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('fetch_sources') WHERE name='imported_once'").Scan(&hasImportedOnce)
	if hasImportedOnce > 0 {
		importedOnce = "COALESCE(imported_once, 0)"
	}
	if err := rebuildTable("fetch_sources_chk", []string{
		`CREATE TABLE fetch_sources_chk (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			url TEXT UNIQUE NOT NULL,
			type TEXT NOT NULL DEFAULT 'ical' CHECK(type IN ('ical','json','folkdance-json','gancio-json','rss','kufer','jcal','jsonld')),
			tags TEXT,
			organization_id INTEGER REFERENCES organizations(id) ON DELETE SET NULL,
			last_fetched_at INTEGER,
			last_result TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			template_id INTEGER,
			template_mode TEXT NOT NULL DEFAULT '',
			template_data TEXT,
			consecutive_failures INTEGER NOT NULL DEFAULT 0,
			created_by_id INTEGER REFERENCES users(id),
			updated_at INTEGER,
			updated_by TEXT DEFAULT '',
			kufer_config TEXT,
			category_filter TEXT,
			imported_once INTEGER NOT NULL DEFAULT 0
		)`,
		`INSERT INTO fetch_sources_chk
			(id, url, type, tags, organization_id, last_fetched_at, last_result,
			 created_at, template_id, template_mode, template_data, consecutive_failures,
			 created_by_id, updated_at, updated_by, kufer_config, category_filter, imported_once)
		SELECT id, url, type, tags, organization_id, last_fetched_at, last_result,
			created_at, template_id, template_mode, template_data,
			COALESCE(consecutive_failures, 0),
			created_by_id, updated_at, COALESCE(updated_by, ''), kufer_config, category_filter, ` + importedOnce + `
		FROM fetch_sources`,
		`DROP TABLE fetch_sources`,
		`ALTER TABLE fetch_sources_chk RENAME TO fetch_sources`,
	}); err != nil {
		logging.Errorf("migrateFetchSourcesJsonldType: %v", err)
		return
	}
	db.Exec("CREATE INDEX IF NOT EXISTS idx_fetch_sources_organization_id ON fetch_sources(organization_id)")
	logging.Infof("migrateFetchSourcesJsonldType: added 'jsonld' to fetch_sources.type CHECK constraint and imported_once column")
}

// migrateTimetableEntriesBreakType widens timetable_entries.entry_type's CHECK
// constraint to allow 'break' alongside 'bal'/'workshop' (#895). SQLite can't
// alter a CHECK constraint in place, so this rebuilds the table exactly like
// migrateFetchSourcesTypeCheck above.
func migrateTimetableEntriesBreakType() {
	var schema string
	db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='timetable_entries'").Scan(&schema)
	if strings.Contains(schema, "'break'") {
		return
	}
	if err := rebuildTable("timetable_entries_chk", []string{
		`CREATE TABLE timetable_entries_chk (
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
			entry_type TEXT NOT NULL DEFAULT 'bal' CHECK(entry_type IN ('bal', 'workshop', 'break')),
			entry_date TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE,
			FOREIGN KEY (location_id) REFERENCES locations(id),
			FOREIGN KEY (musician_id) REFERENCES musicians(id) ON DELETE SET NULL,
			FOREIGN KEY (instructor_id) REFERENCES instructors(id) ON DELETE SET NULL
		)`,
		`INSERT INTO timetable_entries_chk
			(id, event_id, start_time, end_time, title, description, room,
			 location_id, musician_id, instructor_id, entry_type, entry_date, created_at)
		SELECT id, event_id, start_time, end_time, title, description, room,
			location_id, musician_id, instructor_id,
			CASE WHEN entry_type IN ('bal','workshop','break') THEN entry_type ELSE 'bal' END,
			entry_date, created_at
		FROM timetable_entries`,
		`DROP TABLE timetable_entries`,
		`ALTER TABLE timetable_entries_chk RENAME TO timetable_entries`,
	}); err != nil {
		logging.Errorf("migrateTimetableEntriesBreakType: %v", err)
		return
	}
	db.Exec("CREATE INDEX IF NOT EXISTS idx_timetable_event_id ON timetable_entries(event_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_timetable_entries_location_id ON timetable_entries(location_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_timetable_entries_musician_id ON timetable_entries(musician_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_timetable_entries_instructor_id ON timetable_entries(instructor_id)")
	logging.Infof("migrateTimetableEntriesBreakType: added 'break' to timetable_entries.entry_type CHECK constraint")
}

// migrateTimetableEntriesExtendedTypes extends the entry_type CHECK in
// timetable_entries to include 'session', 'dance-workshop', 'musician-workshop'
// for the dedicated timetable editor (#893).
func migrateTimetableEntriesExtendedTypes() {
	var schema string
	db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='timetable_entries'").Scan(&schema)
	if strings.Contains(schema, "'session'") {
		return
	}
	if err := rebuildTable("timetable_entries_chk", []string{
		`CREATE TABLE timetable_entries_chk (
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
			entry_type TEXT NOT NULL DEFAULT 'bal' CHECK(entry_type IN ('bal', 'workshop', 'break', 'session', 'dance-workshop', 'musician-workshop')),
			entry_date TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE,
			FOREIGN KEY (location_id) REFERENCES locations(id),
			FOREIGN KEY (musician_id) REFERENCES musicians(id) ON DELETE SET NULL,
			FOREIGN KEY (instructor_id) REFERENCES instructors(id) ON DELETE SET NULL
		)`,
		`INSERT INTO timetable_entries_chk
			(id, event_id, start_time, end_time, title, description, room,
			 location_id, musician_id, instructor_id, entry_type, entry_date, created_at)
		SELECT id, event_id, start_time, end_time, title, description, room,
			location_id, musician_id, instructor_id,
			CASE WHEN entry_type IN ('bal','workshop','break','session','dance-workshop','musician-workshop') THEN entry_type ELSE 'bal' END,
			entry_date, created_at
		FROM timetable_entries`,
		`DROP TABLE timetable_entries`,
		`ALTER TABLE timetable_entries_chk RENAME TO timetable_entries`,
	}); err != nil {
		logging.Errorf("migrateTimetableEntriesExtendedTypes: %v", err)
		return
	}
	db.Exec("CREATE INDEX IF NOT EXISTS idx_timetable_event_id ON timetable_entries(event_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_timetable_entries_location_id ON timetable_entries(location_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_timetable_entries_musician_id ON timetable_entries(musician_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_timetable_entries_instructor_id ON timetable_entries(instructor_id)")
	logging.Infof("migrateTimetableEntriesExtendedTypes: extended timetable_entries.entry_type CHECK constraint")
}

// migrateEventsEnumChecks adds CHECK constraints to events.workshop_difficulty
// and events.availability.
func migrateEventsEnumChecks() {
	var schema string
	db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='events'").Scan(&schema)
	if strings.Contains(schema, "CHECK(workshop_difficulty") || strings.Contains(schema, "CHECK (workshop_difficulty") {
		return
	}
	if err := rebuildTable("events_chk", []string{
		`CREATE TABLE events_chk (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			uid TEXT UNIQUE,
			title TEXT NOT NULL,
			description TEXT,
			start_time INTEGER NOT NULL,
			end_time INTEGER NOT NULL,
			location_id INTEGER,
			organization_id INTEGER,
			has_ball INTEGER DEFAULT 0,
			has_workshop INTEGER DEFAULT 0,
			has_festival INTEGER DEFAULT 0,
			is_cancelled INTEGER DEFAULT 0,
			is_published INTEGER DEFAULT 0,
			short_code TEXT UNIQUE,
			url TEXT,
			source TEXT,
			source_last_modified INTEGER,
			pricing TEXT,
			workshop_difficulty TEXT DEFAULT '' CHECK(workshop_difficulty IN ('','beginner','advanced','profi')),
			booking_url TEXT DEFAULT '',
			availability TEXT DEFAULT '' CHECK(availability IN ('','limited','sold_out')),
			tickets_total INTEGER DEFAULT 0,
			booking_enabled INTEGER DEFAULT 0,
			food TEXT DEFAULT '',
			drink TEXT DEFAULT '',
			floor_condition TEXT DEFAULT '',
			attributes TEXT,
			contact_name TEXT,
			contact_email TEXT,
			suggester_email TEXT DEFAULT '',
			suggestion_token TEXT,
			changed_at INTEGER,
			changed_by TEXT DEFAULT '',
			changed_by_id INTEGER REFERENCES users(id),
			created_by_id INTEGER REFERENCES users(id),
			fetch_source_id INTEGER,
			has_lost_found INTEGER NOT NULL DEFAULT 0,
			expires_at INTEGER,
			location_geohash TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			series_id INTEGER REFERENCES event_series(id) ON DELETE SET NULL,
			needs_duplicate_review INTEGER NOT NULL DEFAULT 0,
			duplicate_of_id INTEGER REFERENCES events(id) ON DELETE SET NULL,
			FOREIGN KEY (location_id)     REFERENCES locations(id),
			FOREIGN KEY (organization_id) REFERENCES organizations(id) ON DELETE SET NULL
		)`,
		`INSERT INTO events_chk
			(id, uid, title, description, start_time, end_time, location_id, organization_id,
			 has_ball, has_workshop, has_festival, is_cancelled, is_published, short_code, url,
			 source, source_last_modified, pricing, workshop_difficulty, booking_url, availability,
			 tickets_total, booking_enabled, food, drink, floor_condition, attributes,
			 contact_name, contact_email, suggester_email, suggestion_token,
			 changed_at, changed_by, changed_by_id, created_by_id, fetch_source_id,
			 location_geohash, created_at, series_id, needs_duplicate_review, duplicate_of_id)
		SELECT id, uid, title, description, start_time, end_time, location_id, organization_id,
			 has_ball, has_workshop, has_festival, is_cancelled, is_published, short_code, url,
			 source, source_last_modified, pricing,
			 CASE WHEN COALESCE(workshop_difficulty,'') IN ('','beginner','advanced','profi')
			      THEN COALESCE(workshop_difficulty,'') ELSE '' END,
			 booking_url,
			 CASE WHEN COALESCE(availability,'') IN ('','limited','sold_out')
			      THEN COALESCE(availability,'') ELSE '' END,
			 tickets_total, booking_enabled, food, drink, floor_condition, attributes,
			 contact_name, contact_email, suggester_email, suggestion_token,
			 changed_at, changed_by, changed_by_id, created_by_id, fetch_source_id,
			 location_geohash, created_at, series_id,
			 COALESCE(needs_duplicate_review, 0), duplicate_of_id
		FROM events`,
		`DROP TABLE events`,
		`ALTER TABLE events_chk RENAME TO events`,
	}); err != nil {
		logging.Errorf("migrateEventsEnumChecks: %v", err)
		return
	}
	// Recreate indexes dropped by the table rebuild.
	db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_events_uid ON events(uid) WHERE uid IS NOT NULL")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_events_organization_id ON events(organization_id) WHERE organization_id IS NOT NULL")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_events_end_time ON events(end_time)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_events_series_id ON events(series_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_events_created_by_id ON events(created_by_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_events_changed_by_id ON events(changed_by_id)")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_events_needs_duplicate_review ON events(needs_duplicate_review) WHERE needs_duplicate_review=1")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_events_published_end_start ON events(end_time, start_time) WHERE is_published=1")
	db.Exec("CREATE INDEX IF NOT EXISTS idx_events_published_start_time ON events(start_time, end_time) WHERE is_published=1")
	logging.Infof("migrateEventsEnumChecks: added CHECK constraints to events.workshop_difficulty and events.availability")
}

// migrateUsersEmailOptional makes users.email nullable so passkey-only accounts
// (no email address) are supported.
func migrateUsersEmailOptional() {
	var notNull int
	if err := db.QueryRow(`SELECT "notnull" FROM pragma_table_info('users') WHERE name='email'`).Scan(&notNull); err != nil || notNull == 0 {
		return // already nullable or can't determine
	}
	conn, err := db.Conn(context.Background())
	if err != nil {
		logging.Errorf("migrateUsersEmailOptional: get conn: %v", err)
		return
	}
	defer conn.Close()
	if _, err = conn.ExecContext(context.Background(), "PRAGMA foreign_keys=OFF"); err != nil {
		logging.Errorf("migrateUsersEmailOptional: pragma off: %v", err)
		return
	}
	tx, err := conn.BeginTx(context.Background(), nil)
	if err != nil {
		conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
		logging.Errorf("migrateUsersEmailOptional: begin: %v", err)
		return
	}
	stmts := []string{
		`CREATE TABLE users_v3 (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			email TEXT UNIQUE,
			display_name TEXT,
			password_hash TEXT NOT NULL DEFAULT '',
			role TEXT DEFAULT 'user' CHECK(role IN ('admin', 'user', 'publisher')),
			telegram TEXT,
			matrix TEXT,
			email_verified INTEGER DEFAULT 0,
			telegram_verified INTEGER DEFAULT 0,
			matrix_verified INTEGER DEFAULT 0,
			disabled INTEGER DEFAULT 0,
			failed_login_count INTEGER DEFAULT 0,
			failed_login_since INTEGER,
			last_magic_sent_at INTEGER,
			description TEXT,
			mastodon TEXT,
			website TEXT,
			telegram_chat_id TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`INSERT INTO users_v3 SELECT id, NULLIF(email,''), display_name, password_hash, role, telegram, matrix,
		  email_verified, telegram_verified, matrix_verified, disabled, failed_login_count,
		  failed_login_since, last_magic_sent_at, description, mastodon, website, telegram_chat_id, created_at
		 FROM users`,
		`DROP TABLE users`,
		`ALTER TABLE users_v3 RENAME TO users`,
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(context.Background(), stmt); err != nil {
			tx.Rollback()
			conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
			logging.Errorf("migrateUsersEmailOptional: %v", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		logging.Errorf("migrateUsersEmailOptional: commit: %v", err)
	}
	conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
	logging.Infof("migrateUsersEmailOptional: users.email is now nullable")
}

func migrateFetchSourcesDropTemplatesFK() {
	rows, err := db.Query("PRAGMA foreign_key_list(fetch_sources)")
	if err != nil {
		return
	}
	hasBadFK := false
	for rows.Next() {
		var id, seq int
		var table, from, to, onUpdate, onDelete, match string
		rows.Scan(&id, &seq, &table, &from, &to, &onUpdate, &onDelete, &match)
		if table == "event_templates" {
			hasBadFK = true
		}
	}
	rows.Close()
	if !hasBadFK {
		return
	}

	conn, err := db.Conn(context.Background())
	if err != nil {
		logging.Errorf("migrateFetchSourcesDropTemplatesFK: get conn: %v", err)
		return
	}
	defer conn.Close()
	ctx := context.Background()

	conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF")
	conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS fetch_sources_v2 (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		url TEXT UNIQUE NOT NULL,
		type TEXT NOT NULL DEFAULT 'ical',
		tags TEXT,
		organization_id INTEGER REFERENCES organizations(id) ON DELETE SET NULL,
		last_fetched_at INTEGER,
		last_result TEXT,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		template_id INTEGER,
		template_mode TEXT NOT NULL DEFAULT ''
	)`)
	conn.ExecContext(ctx, `INSERT OR IGNORE INTO fetch_sources_v2
		SELECT id, url, type, tags, organization_id, last_fetched_at, last_result,
		       created_at, template_id, template_mode FROM fetch_sources`)
	conn.ExecContext(ctx, `DROP TABLE fetch_sources`)
	conn.ExecContext(ctx, `ALTER TABLE fetch_sources_v2 RENAME TO fetch_sources`)
	conn.ExecContext(ctx, "PRAGMA foreign_keys=ON")
	logging.Infof("migrateFetchSourcesDropTemplatesFK: removed bad FK on fetch_sources.template_id")
}
