package sqlitedb

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Every setting is read back from several pool connections: go-sqlite3
// ignores an unknown DSN parameter without an error (#2429).
func TestOpenSettingsOnEveryConnection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	db, err := Open(path, Options{MaxOpen: 3, StmtCache: 16})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	conns := make([]*sql.Conn, 3)
	for i := range conns {
		if conns[i], err = db.Conn(ctx); err != nil {
			t.Fatal(err)
		}
		defer conns[i].Close()
	}
	want := map[string]string{
		"journal_mode":       "wal",
		"synchronous":        "1", // NORMAL
		"busy_timeout":       "5000",
		"foreign_keys":       "1",
		"cache_size":         "-8000",
		"journal_size_limit": "67108864",
	}
	for i, c := range conns {
		for pragma, w := range want {
			var got string
			if err := c.QueryRowContext(ctx, "PRAGMA "+pragma).Scan(&got); err != nil {
				t.Fatalf("conn %d %s: %v", i, pragma, err)
			}
			if strings.ToLower(got) != w {
				t.Errorf("conn %d: %s = %s, want %s", i, pragma, got, w)
			}
		}
	}
}

func TestOpenReadOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	rw, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rw.Exec("CREATE TABLE t (v INTEGER)"); err != nil {
		t.Fatal(err)
	}
	defer rw.Close()
	ro, err := Open(path, Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	var n int
	if err := ro.QueryRow("SELECT COUNT(*) FROM t").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if _, err := ro.Exec("INSERT INTO t VALUES (1)"); err == nil {
		t.Fatal("read-only connection accepted a write")
	}
	var limit int
	ro.QueryRow("PRAGMA journal_size_limit").Scan(&limit)
	if limit != JournalSizeLimit {
		t.Errorf("journal_size_limit %d on the read-only pool", limit)
	}
}

// With a deferred BEGIN, concurrent read-then-write transactions fail at
// once with "database is locked" (a stale snapshot can't be upgraded);
// with _txlock=immediate they wait their turn.
func TestConcurrentReadThenWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	db, err := Open(path, Options{MaxOpen: 8})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE c (n INTEGER); INSERT INTO c VALUES (0)"); err != nil {
		t.Fatal(err)
	}
	const workers = 40
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tx, err := db.Begin()
			if err != nil {
				errs <- err
				return
			}
			defer tx.Rollback()
			var n int
			if err := tx.QueryRow("SELECT n FROM c").Scan(&n); err != nil {
				errs <- err
				return
			}
			if _, err := tx.Exec("UPDATE c SET n=?", n+1); err != nil {
				errs <- err
				return
			}
			errs <- tx.Commit()
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("read-then-write: %v", err)
		}
	}
	var n int
	db.QueryRow("SELECT n FROM c").Scan(&n)
	if n != workers {
		t.Fatalf("counter %d, want %d (lost updates)", n, workers)
	}
}
