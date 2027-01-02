package main

func createTables() error {
	schema := `
	CREATE TABLE IF NOT EXISTS users (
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
		lang TEXT NOT NULL DEFAULT '', -- #2439: language for notices
		totp_secret TEXT,
		totp_pending TEXT,
		user_metadata TEXT,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		last_active_at INTEGER,
		locked_until INTEGER
	);
	CREATE TABLE IF NOT EXISTS oidc_providers (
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
	);
	CREATE INDEX IF NOT EXISTS idx_oidc_providers_org_id ON oidc_providers(org_id);
	CREATE TABLE IF NOT EXISTS user_identities (
		user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		issuer_url TEXT NOT NULL,
		subject    TEXT NOT NULL,
		linked_at  DATETIME DEFAULT CURRENT_TIMESTAMP,
		provider_id INTEGER,
		PRIMARY KEY (issuer_url, subject)
	);
	CREATE INDEX IF NOT EXISTS idx_user_identities_user_id ON user_identities(user_id);
	CREATE TABLE IF NOT EXISTS oidc_flows (
		id            TEXT PRIMARY KEY,
		provider_id   INTEGER NOT NULL,
		state         TEXT NOT NULL,
		nonce         TEXT NOT NULL,
		pkce_verifier TEXT NOT NULL,
		redirect_uri  TEXT NOT NULL,
		invite_token  TEXT,
		link_user_id  INTEGER,
		expires_at    INTEGER NOT NULL
	);
	CREATE TABLE IF NOT EXISTS events (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		ical_sequence INTEGER NOT NULL DEFAULT 0,
		no_live_music INTEGER NOT NULL DEFAULT 0,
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
		suggester_email TEXT DEFAULT '', -- anonymous suggestions only (logged-in creates use created_by_id below); DSARs key on this, see dansal_admin export-user-by-email (#1480)
		suggester_name TEXT DEFAULT '',
		suggested_location_id INTEGER, -- venue created by this suggestion (#2204)
		suggestion_token TEXT,
		email_verified INTEGER DEFAULT 0,
		suggestion_token_expires_at INTEGER,
		suggestion_token_via TEXT NOT NULL DEFAULT '', -- 'email', 'api' or '' (#2379)
		clone_of_id INTEGER, -- published event this suggestion was cloned from (#2381)
		suggestion_group_id INTEGER, -- first event of a suggestion with several dates (#2383)
		source_hash TEXT NOT NULL DEFAULT '', -- what the feed delivered last time (#2394)
		pending_edit_json TEXT,
		pending_edit_submitted_at INTEGER,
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
		previous_start_time INTEGER,
		image_ai_generated INTEGER DEFAULT 0,
		timetable_tracks TEXT,
		timetable_room_order TEXT,
		reservation_requested INTEGER DEFAULT 0,
		attendance_mode TEXT NOT NULL DEFAULT 'offline',
		online_url TEXT NOT NULL DEFAULT '',
		import_rejected INTEGER NOT NULL DEFAULT 0,
		source_missing_since INTEGER,
		source_missing_handled INTEGER NOT NULL DEFAULT 0,
		-- location_id and organization_id are intentionally nullable (#736):
		-- events may be created without a venue (online/TBD) or outside any org (admin-only).
		-- Nullability is enforced at the endpoint level where required (e.g. non-admin batch import
		-- requires organization_id; sub-resource PUT .../location requires location_id).
		-- A room is just a location with parent_id set (#687) — location_id
		-- points at the child directly when a room is selected.
		FOREIGN KEY (location_id)     REFERENCES locations(id),
		FOREIGN KEY (organization_id) REFERENCES organizations(id) ON DELETE SET NULL
	);
	CREATE TABLE IF NOT EXISTS entity_redirects (
		entity     TEXT NOT NULL CHECK(entity IN ('event','location')),
		old_id     INTEGER NOT NULL,
		new_id     INTEGER NOT NULL,
		created_at INTEGER NOT NULL,
		PRIMARY KEY(entity, old_id)
	);
	CREATE TABLE IF NOT EXISTS event_series (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		slug TEXT UNIQUE NOT NULL,
		title TEXT NOT NULL,
		description TEXT DEFAULT '',
		organization_id INTEGER REFERENCES organizations(id) ON DELETE SET NULL,
		musician_id INTEGER REFERENCES musicians(id) ON DELETE SET NULL,
		instructor_id INTEGER REFERENCES instructors(id) ON DELETE SET NULL,
		default_location_id INTEGER REFERENCES locations(id) ON DELETE SET NULL,
		default_start_time TEXT DEFAULT '',
		default_end_time TEXT DEFAULT '',
		invite_token TEXT UNIQUE,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		updated_at INTEGER DEFAULT 0,
		created_by_id INTEGER REFERENCES users(id),
		updated_by TEXT DEFAULT '',
		template_data TEXT NOT NULL DEFAULT '{}',
		image_ai_generated INTEGER DEFAULT 0,
		cadence TEXT NOT NULL DEFAULT ''
	);
	CREATE TABLE IF NOT EXISTS tokens (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id INTEGER NOT NULL,
		token TEXT UNIQUE NOT NULL,
		expires_at INTEGER NOT NULL,
		user_agent TEXT,
		ip TEXT,
		fingerprint TEXT,
		last_seen_at INTEGER,
		ip_pinned INTEGER NOT NULL DEFAULT 0,
		login_method TEXT NOT NULL DEFAULT '',
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
	);
	-- The parent_id and geohash indexes are created by
	-- migrateDB()'s unconditional safety net, not here: on an existing DB where
	-- this CREATE TABLE is a no-op (table predates parent_id), an index on that
	-- column here would fail before migrateDB() gets a chance to add it.
	CREATE TABLE IF NOT EXISTS locations (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		location TEXT NOT NULL,
		short_name TEXT,
		address TEXT,
		zipcode TEXT,
		town TEXT,
		country TEXT,
		country_code TEXT,
		region TEXT,
		latitude REAL,
		longitude REAL,
		internetsite TEXT,
		osm_id INTEGER,
		osm_type TEXT,
		geohash TEXT,
		wikidata_id TEXT,
		mb_place_id TEXT,
		notes_md TEXT,
		attributes TEXT,
		` + locParkingColDef + `,
		` + locFloorColDef + `,
		no_street_shoes INTEGER DEFAULT 0,
		parent_id INTEGER REFERENCES locations(id) ON DELETE CASCADE,
		capacity INTEGER,
		size_sqm INTEGER,
		plan_x REAL,
		plan_y REAL,
		accessibility_note TEXT NOT NULL DEFAULT '',
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		updated_at INTEGER,
		updated_by TEXT DEFAULT '',
		updated_by_id INTEGER REFERENCES users(id) ON DELETE SET NULL
	);
	CREATE TABLE IF NOT EXISTS location_aliases (
		location_id INTEGER NOT NULL REFERENCES locations(id) ON DELETE CASCADE,
		alias TEXT NOT NULL,
		PRIMARY KEY (location_id, alias)
	);
	CREATE INDEX IF NOT EXISTS idx_location_aliases_alias ON location_aliases(alias);
	CREATE TABLE IF NOT EXISTS musician_aliases (
		musician_id INTEGER NOT NULL REFERENCES musicians(id) ON DELETE CASCADE,
		alias TEXT NOT NULL,
		PRIMARY KEY (musician_id, alias)
	);
	CREATE INDEX IF NOT EXISTS idx_musician_aliases_alias ON musician_aliases(alias);
	CREATE TABLE IF NOT EXISTS musicians (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		bandname TEXT NOT NULL,
		short_name TEXT,
		internetsite TEXT,
		description TEXT,
		mbid TEXT,
		wikidata_id TEXT,
		discogs_id TEXT,
		country TEXT,
		begin_year INTEGER,
		biography TEXT,
		members_json TEXT,
		albums_json TEXT,
		mastodon TEXT,
		instagram TEXT,
		facebook TEXT,
		soundcloud TEXT,
		spotify TEXT,
		deezer TEXT,
		genre TEXT,
		email TEXT,
		image_ai_generated INTEGER DEFAULT 0,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		updated_at INTEGER,
		updated_by TEXT DEFAULT '',
		created_by_id INTEGER REFERENCES users(id),
		updated_by_id INTEGER REFERENCES users(id) ON DELETE SET NULL
	);
	CREATE TABLE IF NOT EXISTS dances (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT UNIQUE NOT NULL,
		slug TEXT NOT NULL DEFAULT '',
		description TEXT NOT NULL DEFAULT '',
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		created_by_id INTEGER REFERENCES users(id),
		updated_at INTEGER,
		updated_by TEXT DEFAULT ''
	);
	CREATE TABLE IF NOT EXISTS fetch_sources (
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
		sitemap_path TEXT NOT NULL DEFAULT '',
		fetch_interval_hours INTEGER NOT NULL DEFAULT 1,
		http_etag TEXT NOT NULL DEFAULT '',
		http_last_modified TEXT NOT NULL DEFAULT ''
	);
	CREATE TABLE IF NOT EXISTS location_organizations (
		location_id INTEGER NOT NULL,
		organization_id INTEGER NOT NULL,
		PRIMARY KEY (location_id, organization_id),
		FOREIGN KEY (location_id) REFERENCES locations(id) ON DELETE CASCADE,
		FOREIGN KEY (organization_id) REFERENCES organizations(id) ON DELETE CASCADE
	);
	CREATE TABLE IF NOT EXISTS fetch_source_dances (
		fetch_source_id INTEGER NOT NULL,
		dance_id INTEGER NOT NULL,
		PRIMARY KEY (fetch_source_id, dance_id),
		FOREIGN KEY (fetch_source_id) REFERENCES fetch_sources(id) ON DELETE CASCADE,
		FOREIGN KEY (dance_id) REFERENCES dances(id) ON DELETE CASCADE
	);
	CREATE TABLE IF NOT EXISTS api_keys (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id INTEGER NOT NULL,
		name TEXT NOT NULL,
		api_key TEXT UNIQUE NOT NULL,
		expires_at INTEGER,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		signing_secret_enc TEXT,
		require_signature INTEGER NOT NULL DEFAULT 0,
		FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
	);
	CREATE TABLE IF NOT EXISTS organizations (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT UNIQUE NOT NULL,
		description TEXT DEFAULT '',
		actor_name TEXT,
		website TEXT,
		instagram TEXT,
		mastodon TEXT,
		facebook TEXT,
		contact_email TEXT,
		contact_name TEXT,
		notes_md TEXT,
		wikidata_id TEXT,
		chat_links TEXT,
		image_ai_generated INTEGER DEFAULT 0,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		updated_at INTEGER,
		updated_by TEXT DEFAULT '',
		telegram_chat_id TEXT NOT NULL DEFAULT '',
		telegram_enabled INTEGER NOT NULL DEFAULT 0,
		telegram_lang TEXT NOT NULL DEFAULT '',
		relay_opt_out INTEGER NOT NULL DEFAULT 0,
		updated_by_id INTEGER REFERENCES users(id) ON DELETE SET NULL
	);
	CREATE TABLE IF NOT EXISTS organization_members (
		organization_id INTEGER NOT NULL,
		user_id INTEGER NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (organization_id, user_id),
		FOREIGN KEY (organization_id) REFERENCES organizations(id) ON DELETE CASCADE,
		FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
	);
	CREATE TABLE IF NOT EXISTS invite_links (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		token TEXT UNIQUE NOT NULL,
		created_by INTEGER NOT NULL,
		role TEXT NOT NULL DEFAULT 'user' CHECK(role IN ('admin', 'user', 'publisher')),
		org_id INTEGER,
		expires_at INTEGER NOT NULL,
		used_at INTEGER,
		preset_email TEXT,
		invite_type TEXT NOT NULL DEFAULT 'link',
		target_user_id INTEGER,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (created_by) REFERENCES users(id) ON DELETE CASCADE,
		FOREIGN KEY (org_id) REFERENCES organizations(id) ON DELETE SET NULL,
		FOREIGN KEY (target_user_id) REFERENCES users(id) ON DELETE CASCADE
	);
	CREATE TABLE IF NOT EXISTS verification_tokens (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		token TEXT UNIQUE NOT NULL,
		user_id INTEGER NOT NULL,
		channel TEXT NOT NULL CHECK(channel IN ('email','telegram','matrix')),
		expires_at INTEGER NOT NULL,
		message_id TEXT NOT NULL DEFAULT '',
		delivery_failed INTEGER NOT NULL DEFAULT 0,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
	);
	CREATE TABLE IF NOT EXISTS magic_login_tokens (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		token TEXT UNIQUE NOT NULL,
		user_id INTEGER NOT NULL,
		expires_at INTEGER NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
	);
	CREATE TABLE IF NOT EXISTS timetable_entries (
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
		difficulty TEXT NOT NULL DEFAULT '' CHECK(difficulty IN ('','beginner','advanced','profi')),
		updated_at INTEGER NOT NULL DEFAULT 0,
		updated_by TEXT NOT NULL DEFAULT '',
		version INTEGER NOT NULL DEFAULT 1,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE,
		FOREIGN KEY (location_id) REFERENCES locations(id),
		FOREIGN KEY (musician_id) REFERENCES musicians(id) ON DELETE SET NULL,
		FOREIGN KEY (instructor_id) REFERENCES instructors(id) ON DELETE SET NULL
	);
	CREATE INDEX IF NOT EXISTS idx_timetable_event_id ON timetable_entries(event_id);
	CREATE TABLE IF NOT EXISTS timetable_history (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		event_id INTEGER NOT NULL REFERENCES events(id) ON DELETE CASCADE,
		changed_at INTEGER NOT NULL,
		changed_by TEXT DEFAULT '',
		snapshot TEXT NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_timetable_history_event ON timetable_history(event_id, changed_at DESC);
	CREATE TABLE IF NOT EXISTS event_locations (
		event_id INTEGER NOT NULL,
		location_id INTEGER NOT NULL,
		PRIMARY KEY (event_id, location_id),
		FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE,
		FOREIGN KEY (location_id) REFERENCES locations(id) ON DELETE CASCADE
	);
	CREATE TABLE IF NOT EXISTS event_musicians (
		event_id INTEGER NOT NULL,
		musician_id INTEGER NOT NULL,
		PRIMARY KEY (event_id, musician_id),
		FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE,
		FOREIGN KEY (musician_id) REFERENCES musicians(id) ON DELETE CASCADE
	);
	CREATE INDEX IF NOT EXISTS idx_event_musicians_musician_id ON event_musicians(musician_id);
	CREATE TABLE IF NOT EXISTS instructors (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT NOT NULL,
		bio TEXT,
		website TEXT,
		email TEXT,
		mastodon TEXT,
		instagram TEXT,
		facebook TEXT,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		created_by_id INTEGER REFERENCES users(id),
		updated_at INTEGER,
		updated_by TEXT DEFAULT ''
	);
	CREATE TABLE IF NOT EXISTS event_instructors (
		event_id INTEGER NOT NULL,
		instructor_id INTEGER NOT NULL,
		PRIMARY KEY (event_id, instructor_id),
		FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE,
		FOREIGN KEY (instructor_id) REFERENCES instructors(id) ON DELETE CASCADE
	);
	CREATE TABLE IF NOT EXISTS event_dances (
		event_id INTEGER NOT NULL,
		dance_id INTEGER NOT NULL,
		PRIMARY KEY (event_id, dance_id),
		FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE,
		FOREIGN KEY (dance_id) REFERENCES dances(id) ON DELETE CASCADE
	);
	CREATE TABLE IF NOT EXISTS event_tags (
		event_id INTEGER NOT NULL,
		tag TEXT NOT NULL,
		PRIMARY KEY (event_id, tag),
		FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE,
		FOREIGN KEY (tag) REFERENCES tags(slug) ON DELETE CASCADE
	);
	CREATE INDEX IF NOT EXISTS idx_event_tags_tag ON event_tags(tag, event_id);
	CREATE TABLE IF NOT EXISTS contact_posts (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		event_id INTEGER NOT NULL,
		type TEXT NOT NULL CHECK(type IN ('ride_offer','ride_request','sleep_offer','sleep_request','ticket_offer','ticket_request','lost_item','found_item')),
		city TEXT NOT NULL,
		osm_id INTEGER,
		lat REAL,
		lon REAL,
		persons INTEGER NOT NULL DEFAULT 1,
		message TEXT DEFAULT '',
		nickname TEXT NOT NULL,
		email TEXT NOT NULL DEFAULT '', -- anonymous (user_id NULL) posts are keyed by this for DSARs; see dansal_admin export-user-by-email (#1480)
		telegram_username TEXT,
		poster_telegram_chat_id TEXT,
		email_verified INTEGER DEFAULT 0,
		manage_token TEXT UNIQUE,
		user_id INTEGER REFERENCES users(id),
		expires_at INTEGER NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE
	);
	CREATE INDEX IF NOT EXISTS idx_contact_posts_event_id ON contact_posts(event_id);
	CREATE TABLE IF NOT EXISTS contact_requests (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		post_id INTEGER NOT NULL,
		sender_email TEXT NOT NULL DEFAULT '', -- no user_id at all (replies to someone else's post); DSARs key on this, see dansal_admin export-user-by-email (#1480)
		sender_telegram TEXT NOT NULL DEFAULT '',
		message TEXT NOT NULL,
		verify_token TEXT UNIQUE,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		expires_at DATETIME NOT NULL,
		FOREIGN KEY (post_id) REFERENCES contact_posts(id) ON DELETE CASCADE
	);
	CREATE TABLE IF NOT EXISTS bookings (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		event_id INTEGER NOT NULL,
		name TEXT NOT NULL,
		email TEXT NOT NULL, -- no user_id at all; DSARs key on this, see dansal_admin export-user-by-email (#1480)
		persons INTEGER NOT NULL DEFAULT 1,
		message TEXT DEFAULT '',
		status TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','confirmed','approved','checked_in','cancelled')),
		verify_token TEXT UNIQUE,
		qr_token TEXT UNIQUE,
		lang TEXT NOT NULL DEFAULT '',
		expires_at INTEGER NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE CASCADE
	);
	CREATE INDEX IF NOT EXISTS idx_bookings_event_id ON bookings(event_id);
	CREATE INDEX IF NOT EXISTS idx_events_url             ON events(url) WHERE url IS NOT NULL;
	CREATE INDEX IF NOT EXISTS idx_events_published_end_start ON events(end_time, start_time) WHERE is_published=1;
	CREATE INDEX IF NOT EXISTS idx_events_published_start_time ON events(start_time, end_time) WHERE is_published=1;
	CREATE INDEX IF NOT EXISTS idx_events_title_location  ON events(title, location_id);
	CREATE INDEX IF NOT EXISTS idx_events_location_id     ON events(location_id);
	CREATE INDEX IF NOT EXISTS idx_events_organization_id ON events(organization_id) WHERE organization_id IS NOT NULL;
	CREATE INDEX IF NOT EXISTS idx_events_end_time ON events(end_time);
	CREATE INDEX IF NOT EXISTS idx_locations_location     ON locations(location);
	CREATE INDEX IF NOT EXISTS idx_locations_town         ON locations(town);
	CREATE INDEX IF NOT EXISTS idx_tokens_expires_at      ON tokens(expires_at);
	CREATE INDEX IF NOT EXISTS idx_org_members_user_id    ON organization_members(user_id);
	CREATE INDEX IF NOT EXISTS idx_location_organizations_org_id ON location_organizations(organization_id);
	CREATE INDEX IF NOT EXISTS idx_events_created_at ON events(created_at);
	CREATE TABLE IF NOT EXISTS pending_registrations (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		verification_token TEXT UNIQUE NOT NULL,
		approval_token     TEXT UNIQUE NOT NULL,
		email              TEXT NOT NULL,
		description        TEXT DEFAULT '',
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
		approved           INTEGER DEFAULT 0,
		lang               TEXT NOT NULL DEFAULT '',
		approved_invite_url TEXT DEFAULT '',
		message_id         TEXT NOT NULL DEFAULT '',
		user_id             INTEGER REFERENCES users(id),
		created_at         DATETIME DEFAULT CURRENT_TIMESTAMP,
		expires_at         INTEGER NOT NULL,
		-- ON DELETE CASCADE is intentional (#743): a join request for a deleted org has nothing
		-- to point at and is meaningless, so silently removing it is the correct behaviour.
		FOREIGN KEY (org_id) REFERENCES organizations(id) ON DELETE CASCADE
	);
	-- #1360/#1361: external media links (video/audio/image URLs) for a musician,
	-- organization or location. Polymorphic on (owner_type, owner_id) with no
	-- foreign key, so owner delete handlers clear their rows explicitly.
	CREATE TABLE IF NOT EXISTS owner_media (
		id         INTEGER PRIMARY KEY AUTOINCREMENT,
		owner_type TEXT NOT NULL CHECK(owner_type IN ('musician','organization','location')),
		owner_id   INTEGER NOT NULL,
		kind       TEXT NOT NULL DEFAULT 'other',
		title      TEXT NOT NULL DEFAULT '',
		url        TEXT NOT NULL,
		sort_order INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX IF NOT EXISTS idx_owner_media_owner ON owner_media(owner_type, owner_id, sort_order);
	CREATE TABLE IF NOT EXISTS publisher_webhooks (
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
	);
	CREATE INDEX IF NOT EXISTS idx_publisher_webhooks_publisher ON publisher_webhooks(publisher_id);
	CREATE TABLE IF NOT EXISTS owner_gallery (
		id           INTEGER PRIMARY KEY AUTOINCREMENT,
		owner_type   TEXT NOT NULL CHECK(owner_type IN ('musician','organization','location')),
		owner_id     INTEGER NOT NULL,
		sort_order   INTEGER NOT NULL DEFAULT 0,
		caption      TEXT NOT NULL DEFAULT '',
		ai_generated INTEGER NOT NULL DEFAULT 0,
		created_at   INTEGER NOT NULL DEFAULT (strftime('%s','now'))
	);
	CREATE INDEX IF NOT EXISTS idx_owner_gallery_owner ON owner_gallery(owner_type, owner_id, sort_order);
	-- #1333 (phase 1): an anonymous visitor's suggestion of a new .ics/.json
	-- feed to import, pending admin/org-member review. org_id is set when the
	-- submitter picked an existing org; org_name (+ the other org_* fields)
	-- carries a proposed new org instead, materialised only on approval.
	-- location_mappings is a JSON array of {feed_name, matched_location_id,
	-- new_location} — see FetchSuggestLocationMapping in fetchurl_suggest.go.
	CREATE TABLE IF NOT EXISTS pending_fetch_suggestions (
		id                INTEGER PRIMARY KEY AUTOINCREMENT,
		token             TEXT NOT NULL UNIQUE,
		email             TEXT NOT NULL, -- no user_id at all; DSARs key on this, see dansal_admin export-user-by-email (#1480)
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
	);
	CREATE INDEX IF NOT EXISTS idx_events_time_range ON events(start_time, end_time);
	CREATE INDEX IF NOT EXISTS idx_tokens_user_id                    ON tokens(user_id);
	CREATE INDEX IF NOT EXISTS idx_events_series_id                  ON events(series_id);
	CREATE INDEX IF NOT EXISTS idx_events_created_by_id              ON events(created_by_id);
	CREATE INDEX IF NOT EXISTS idx_events_changed_by_id              ON events(changed_by_id);
	CREATE INDEX IF NOT EXISTS idx_events_fetch_source_id            ON events(fetch_source_id);
	CREATE INDEX IF NOT EXISTS idx_contact_posts_user_id             ON contact_posts(user_id);
	CREATE INDEX IF NOT EXISTS idx_verification_tokens_user_id       ON verification_tokens(user_id);
	CREATE INDEX IF NOT EXISTS idx_magic_login_tokens_user_id        ON magic_login_tokens(user_id);
	CREATE INDEX IF NOT EXISTS idx_api_keys_user_id                  ON api_keys(user_id);
	CREATE INDEX IF NOT EXISTS idx_invite_links_created_by           ON invite_links(created_by);
	CREATE INDEX IF NOT EXISTS idx_invite_links_org_id               ON invite_links(org_id);
	CREATE INDEX IF NOT EXISTS idx_timetable_entries_location_id     ON timetable_entries(location_id);
	CREATE INDEX IF NOT EXISTS idx_timetable_entries_musician_id     ON timetable_entries(musician_id);
	CREATE INDEX IF NOT EXISTS idx_event_locations_location_id       ON event_locations(location_id);
	CREATE INDEX IF NOT EXISTS idx_event_dances_dance_id             ON event_dances(dance_id);
	CREATE INDEX IF NOT EXISTS idx_event_instructors_instructor_id   ON event_instructors(instructor_id);
	CREATE INDEX IF NOT EXISTS idx_musicians_created_by_id           ON musicians(created_by_id);
	CREATE INDEX IF NOT EXISTS idx_instructors_created_by_id         ON instructors(created_by_id);
	CREATE INDEX IF NOT EXISTS idx_contact_requests_post_id          ON contact_requests(post_id);
	CREATE INDEX IF NOT EXISTS idx_pending_registrations_org_id      ON pending_registrations(org_id);
	CREATE INDEX IF NOT EXISTS idx_pending_registrations_user_id     ON pending_registrations(user_id);
	CREATE INDEX IF NOT EXISTS idx_fetch_sources_organization_id     ON fetch_sources(organization_id);
	CREATE INDEX IF NOT EXISTS idx_fetch_source_dances_dance_id      ON fetch_source_dances(dance_id);
	CREATE INDEX IF NOT EXISTS idx_contact_posts_active              ON contact_posts(expires_at, created_at) WHERE email_verified=1;
	CREATE TABLE IF NOT EXISTS tags (
		slug       TEXT PRIMARY KEY,
		name       TEXT NOT NULL,
		category   TEXT NOT NULL CHECK(category IN ('format','level','type')),
		emoji      TEXT NOT NULL DEFAULT '',
		home_group TEXT NOT NULL DEFAULT '',
		color      TEXT NOT NULL DEFAULT '',
		sort_order INTEGER NOT NULL DEFAULT 0,
		synonyms   TEXT NOT NULL DEFAULT '{}',
		hashtags   TEXT NOT NULL DEFAULT '[]',
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		created_by_id INTEGER REFERENCES users(id),
		updated_at INTEGER,
		updated_by TEXT DEFAULT ''
	);
	CREATE TABLE IF NOT EXISTS category_aliases (
		category   TEXT PRIMARY KEY,
		tag_slug   TEXT NOT NULL REFERENCES tags(slug) ON DELETE CASCADE,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	CREATE TABLE IF NOT EXISTS webauthn_credentials (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		credential_id BLOB NOT NULL UNIQUE,
		public_key BLOB NOT NULL,
		sign_count INTEGER NOT NULL DEFAULT 0,
		aaguid BLOB,
		flags INTEGER NOT NULL DEFAULT 0,
		name TEXT NOT NULL DEFAULT 'Passkey',
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_webauthn_credentials_user_id      ON webauthn_credentials(user_id);
	CREATE TABLE IF NOT EXISTS webauthn_sessions (
		id TEXT PRIMARY KEY,
		data TEXT NOT NULL,
		expires_at INTEGER NOT NULL
	);
	CREATE TABLE IF NOT EXISTS totp_used_codes (
		user_id    INTEGER NOT NULL,
		code       TEXT NOT NULL,
		expires_at INTEGER NOT NULL,
		PRIMARY KEY (user_id, code)
	);
	CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		applied_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	CREATE TABLE IF NOT EXISTS contact_post_images (
		id              INTEGER PRIMARY KEY AUTOINCREMENT,
		contact_post_id INTEGER NOT NULL REFERENCES contact_posts(id) ON DELETE CASCADE,
		created_at      INTEGER NOT NULL DEFAULT (unixepoch())
	);
	CREATE INDEX IF NOT EXISTS idx_contact_post_images_post_id ON contact_post_images(contact_post_id);
	CREATE TABLE IF NOT EXISTS verified_email_sessions (
		id              INTEGER PRIMARY KEY AUTOINCREMENT,
		token_hash      TEXT    NOT NULL UNIQUE,
		email           TEXT    NOT NULL,
		nickname        TEXT    NOT NULL DEFAULT '',
		created_at      INTEGER NOT NULL DEFAULT (unixepoch()),
		absolute_expiry INTEGER NOT NULL,
		expires_at      INTEGER NOT NULL,
		last_seen_at    INTEGER NOT NULL DEFAULT (unixepoch())
	);
	CREATE TABLE IF NOT EXISTS verified_email_session_renew_tokens (
		token_hash TEXT    PRIMARY KEY,
		email      TEXT    NOT NULL,
		expires_at INTEGER NOT NULL
	);
	CREATE TABLE IF NOT EXISTS matrix_rooms (
		matrix_id  TEXT    PRIMARY KEY,
		room_id    TEXT    NOT NULL,
		created_at INTEGER NOT NULL DEFAULT (unixepoch())
	);
	`
	_, err := db.Exec(schema)
	if err != nil {
		return err
	}
	// Mark all migrations as applied for fresh installs.
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(1)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(2)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(3)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(4)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(5)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(6)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(7)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(8)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(9)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(10)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(11)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(12)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(13)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(14)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(15)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(16)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(17)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(18)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(19)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(20)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(21)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(22)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(23)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(24)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(25)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(26)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(29)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(30)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(31)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(32)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(33)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(34)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(35)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(36)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(37)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(38)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(39)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(40)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(41)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(43)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(44)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(45)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(46)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(48)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(55)")
	db.Exec(telegramChannelSchema)
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(56)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(57)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(58)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(59)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(60)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(61)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(62)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(63)")
	db.Exec(eventRemoteImagesDDL)
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(64)")
	db.Exec(collectionsDDL)
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(65)")
	ensureTableVersions()
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(66)")
	db.Exec(matrixEventRoomsDDL)
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(67)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(68)") // #2187: data backfill only
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(69)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(70)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(71)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(72)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(73)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(74)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(75)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(76)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(77)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(78)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(79)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(80)")
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(81)")
	db.Exec(entityChangesDDL) // #2438
	db.Exec("INSERT OR IGNORE INTO schema_migrations(version) VALUES(82)")
	db.Exec(changeDisputesDDL)   // #2439
	ensureEventLookupIndexes(db) // #2431
	db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_users_display_name_unique
		ON users(display_name COLLATE NOCASE)
		WHERE display_name IS NOT NULL AND display_name != ''`)
	return nil
}
