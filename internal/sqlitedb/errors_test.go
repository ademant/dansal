package sqlitedb

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
)

func testDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "x.db"), Options{MaxOpen: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE p (id INTEGER PRIMARY KEY, name TEXT UNIQUE);
		CREATE TABLE c (p_id INTEGER REFERENCES p(id));
		INSERT INTO p VALUES (1, 'a'), (2, 'b'), (3, NULL)`); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestErrorKinds(t *testing.T) {
	db := testDB(t)
	_, err := db.Exec("INSERT INTO p (name) VALUES ('a')")
	if !IsUnique(err) || IsForeignKey(err) {
		t.Errorf("unique: %v", err)
	}
	_, err = db.Exec("INSERT INTO p (id) VALUES (1)")
	if !IsUnique(err) {
		t.Errorf("primary key: %v", err)
	}
	_, err = db.Exec("INSERT INTO c VALUES (99)")
	if !IsForeignKey(err) || IsUnique(err) {
		t.Errorf("foreign key: %v", err)
	}
	_, err = db.Exec("SELECT * FROM nope")
	if !IsNoSuchTable(err) {
		t.Errorf("no such table: %v", err)
	}
	if IsUnique(nil) || IsNoSuchTable(errors.New("no such table: x")) {
		t.Error("non-SQLite error matched")
	}
}

func TestQueryAll(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	scanName := func(r *sql.Rows) (string, error) {
		var s string
		return s, r.Scan(&s) // NULL → error
	}
	names, err := QueryAll(ctx, db, scanName, "SELECT name FROM p WHERE id <= ? ORDER BY id", 2)
	if err != nil || len(names) != 2 || names[1] != "b" {
		t.Fatalf("got %v %v", names, err)
	}
	// A Scan error is returned, not a shorter list.
	if got, err := QueryAll(ctx, db, scanName, "SELECT name FROM p ORDER BY id"); err == nil {
		t.Fatalf("scan error swallowed: %v", got)
	}
	// rows.Err: a cancelled context mid-read.
	cctx, cancel := context.WithCancel(ctx)
	n := 0
	_, err = QueryAll(cctx, db, func(r *sql.Rows) (int, error) {
		n++
		cancel()
		var v int
		return v, r.Scan(&v)
	}, "WITH RECURSIVE s(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM s WHERE x < 100000) SELECT x FROM s")
	if err == nil {
		t.Fatalf("interrupted read returned no error after %d rows", n)
	}
	// Pool connection released afterwards (MaxOpen 1).
	if err := db.QueryRow("SELECT 1").Scan(new(int)); err != nil {
		t.Fatalf("connection not released: %v", err)
	}
}
