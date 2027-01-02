package main

import (
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ademant/dansal/internal/sqlitedb"
)

func indexList(t *testing.T, conn *sql.DB) []string {
	t.Helper()
	rows, err := conn.Query("SELECT name FROM sqlite_master WHERE type='index' AND name NOT LIKE 'sqlite_autoindex%' ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		rows.Scan(&n)
		out = append(out, n)
	}
	return out
}

func freshMigratedDB(t *testing.T) *sql.DB {
	t.Helper()
	// A file DB with a real pool: some migration steps read on a second
	// connection, so a one-connection :memory: pool would deadlock.
	conn, err := sqlitedb.Open(filepath.Join(t.TempDir(), "m.db"), sqlitedb.Options{MaxOpen: 4})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	old := db
	db = conn
	t.Cleanup(func() { db = old })
	if err := createTables(); err != nil {
		t.Fatal(err)
	}
	migrateDB()
	return conn
}

// #2431: an old DB (plain token index, the three redundant indexes, v80
// not applied) ends with the same indexes as a fresh install; a second
// start changes nothing.
func TestMigrationV80Indexes(t *testing.T) {
	conn := freshMigratedDB(t)
	fresh := indexList(t, conn)
	for _, want := range []string{"idx_events_suggestion_token_u", "idx_events_duplicate_of_id"} {
		if !slices.Contains(fresh, want) {
			t.Fatalf("fresh install lacks %s", want)
		}
	}
	for _, gone := range []string{"idx_events_suggestion_token", "idx_location_organizations_location_id",
		"idx_fetch_source_dances_source_id", "idx_event_instructors_event_id"} {
		if slices.Contains(fresh, gone) {
			t.Fatalf("fresh install still has %s", gone)
		}
	}

	// Turn it into an old DB.
	for _, s := range []string{
		"DROP INDEX idx_events_suggestion_token_u", "DROP INDEX idx_events_duplicate_of_id",
		"CREATE INDEX idx_events_suggestion_token ON events(suggestion_token)",
		"CREATE INDEX idx_location_organizations_location_id ON location_organizations(location_id)",
		"CREATE INDEX idx_fetch_source_dances_source_id ON fetch_source_dances(fetch_source_id)",
		"CREATE INDEX idx_event_instructors_event_id ON event_instructors(event_id)",
		"DELETE FROM schema_migrations WHERE version = 80",
		"INSERT INTO events (title, start_time, end_time, suggestion_token) VALUES ('a', 1, 2, ''), ('b', 1, 2, '')",
	} {
		if _, err := conn.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	migrateDB()
	if got := indexList(t, conn); !slices.Equal(got, fresh) {
		t.Fatalf("old DB after migration:\n%v\nfresh:\n%v", got, fresh)
	}
	var empty int
	conn.QueryRow("SELECT COUNT(*) FROM events WHERE suggestion_token = ''").Scan(&empty)
	if empty != 0 {
		t.Fatalf("%d empty tokens left (would collide in the unique index)", empty)
	}
	migrateDB()
	if got := indexList(t, conn); !slices.Equal(got, fresh) {
		t.Fatalf("second start changed the indexes: %v", got)
	}
}

// The lookups must imply the partial conditions, or SQLite ignores the index.
func TestMigrationV80QueryPlans(t *testing.T) {
	conn := freshMigratedDB(t)
	plan := func(q string, args ...any) string {
		rows, err := conn.Query("EXPLAIN QUERY PLAN "+q, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			rows.Scan(&id, &parent, &notused, &detail)
			out = append(out, detail)
		}
		return strings.Join(out, " | ")
	}
	if p := plan("SELECT id FROM events WHERE suggestion_token = ?", "x"); !strings.Contains(p, "idx_events_suggestion_token_u") {
		t.Errorf("token lookup: %s", p)
	}
	// What the ON DELETE SET NULL action runs for each deleted event.
	if p := plan("SELECT id FROM events WHERE duplicate_of_id = ?", 1); !strings.Contains(p, "idx_events_duplicate_of_id") {
		t.Errorf("duplicate_of_id lookup: %s", p)
	}
}
