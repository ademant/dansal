package main

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/ademant/dansal/internal/sqlitedb"
)

// #2423: with the statement cache on, an online restore (restoreDB) swaps
// the database under connections holding prepared statements. SQLite
// re-prepares them on the schema change; the next query must see the
// restored rows and columns, on every pool connection.
func TestRestoreWithStatementCache(t *testing.T) {
	dir := t.TempDir()
	live, err := sqlitedb.Open(filepath.Join(dir, "live.db"), sqlitedb.Options{MaxOpen: 3, StmtCache: apiStmtCacheSize})
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	old := db
	db = live
	t.Cleanup(func() { db = old })

	if _, err := live.Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT); INSERT INTO t VALUES (1, 'before')`); err != nil {
		t.Fatal(err)
	}
	read := func() string {
		var v string
		if err := live.QueryRow("SELECT v FROM t WHERE id=?", 1).Scan(&v); err != nil {
			t.Fatalf("read: %v", err)
		}
		return v
	}
	// Warm the cache on several connections at once.
	hold := make([]*sql.Conn, 3)
	for i := range hold {
		hold[i], _ = live.Conn(t.Context())
		var v string
		if err := hold[i].QueryRowContext(t.Context(), "SELECT v FROM t WHERE id=?", 1).Scan(&v); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range hold {
		c.Close()
	}

	// The backup has another schema (an extra column) and other data.
	srcPath := filepath.Join(dir, "src.db")
	src, err := sql.Open("sqlite3", srcPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, extra INTEGER, v TEXT); INSERT INTO t VALUES (1, 7, 'after')`); err != nil {
		t.Fatal(err)
	}
	src.Close()

	if err := restoreDB(srcPath); err != nil {
		t.Fatal(err)
	}
	for range 6 { // more reads than connections: every cached copy
		if got := read(); got != "after" {
			t.Fatalf("after restore: %q", got)
		}
	}
	var extra int
	if err := live.QueryRow("SELECT extra FROM t WHERE id=1").Scan(&extra); err != nil || extra != 7 {
		t.Fatalf("restored column: %d %v", extra, err)
	}
}
