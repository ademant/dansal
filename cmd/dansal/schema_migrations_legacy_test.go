package main

import "testing"

// TestLegacySchemaMigrationsConverted covers #2189: with the legacy
// schema_migrations table (no version column, as on dev/test/prod) every
// versioned block reran at each start — v2 among them, which deletes users
// without password, passkey and session. migrateDB now converts the table
// after the run, so the next start skips the blocks.
func TestLegacySchemaMigrationsConverted(t *testing.T) {
	setupDedupTestDB(t) // fresh: createTables + migrateDB

	// Turn it into the legacy shape found on the real instances.
	for _, stmt := range []string{
		`DROP TABLE schema_migrations`,
		`CREATE TABLE schema_migrations (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			migration_name TEXT UNIQUE NOT NULL,
			applied_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`INSERT INTO schema_migrations (migration_name) VALUES ('001_add_performance_indexes')`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if !schemaMigrationsLegacy() {
		t.Fatal("schemaMigrationsLegacy() = false for the legacy table")
	}

	// Start 1 with the legacy table: every block runs, then the table is converted.
	migrateDB()
	if schemaMigrationsLegacy() {
		t.Fatal("still legacy after migrateDB")
	}
	var n, maxV int
	db.QueryRow("SELECT COUNT(*), MAX(version) FROM schema_migrations").Scan(&n, &maxV)
	if n < 68 || maxV < 68 {
		t.Errorf("schema_migrations: %d versions, max %d; want every version up to at least 68", n, maxV)
	}
	var legacyRows int
	db.QueryRow("SELECT COUNT(*) FROM schema_migrations_legacy WHERE migration_name='001_add_performance_indexes'").Scan(&legacyRows)
	if legacyRows != 1 {
		t.Errorf("legacy row kept: %d, want 1", legacyRows)
	}

	// Start 2: v2 must not run again. A user it would delete (no password,
	// passkey or session, older than a day) survives.
	if _, err := db.Exec(`INSERT INTO users (id, email, role, password_hash, created_at)
		VALUES (4242, 'magic@example.org', 'user', '', datetime('now','-3 days'))`); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	migrateDB()
	var users int
	db.QueryRow("SELECT COUNT(*) FROM users WHERE id=4242").Scan(&users)
	if users != 1 {
		t.Error("v2 ran again: the magic-link user was deleted")
	}
}
