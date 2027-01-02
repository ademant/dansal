// Package sqlitedb opens dansal's SQLite databases with one set of
// connection settings (#2429): calendar.db (API, dansal_admin), web.db
// (dansal-web, webmin) and the read-only views webmin takes.
//
// go-sqlite3 ignores DSN parameters it does not know, without an error
// (_mmap_size and _temp_store were such a case), so every setting here is
// either a parameter the driver parses or a PRAGMA run by the connect hook
// on every pool connection. sqlitedb_test.go reads each one back.
package sqlitedb

import (
	"database/sql"
	"fmt"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/mattn/go-sqlite3"
)

// DriverName is go-sqlite3 with the connect hook below. Open uses it unless
// Options.Driver names another (dansal's debug tracking driver wraps
// NewDriver).
const DriverName = "sqlite3_dansal"

// JournalSizeLimit caps the WAL file left behind after a checkpoint: without
// it (-1) the file never shrinks after a large import or VACUUM.
const JournalSizeLimit = 64 << 20

var registerOnce sync.Once

// NewDriver is go-sqlite3 with the pragmas that have no DSN parameter.
func NewDriver() *sqlite3.SQLiteDriver {
	return &sqlite3.SQLiteDriver{ConnectHook: func(c *sqlite3.SQLiteConn) error {
		_, err := c.Exec(fmt.Sprintf("PRAGMA journal_size_limit=%d", JournalSizeLimit), nil)
		return err
	}}
}

func register() {
	registerOnce.Do(func() { sql.Register(DriverName, NewDriver()) })
}

// Options adjust Open. The zero value is a read-write pool with the shared
// defaults.
type Options struct {
	// ReadOnly opens mode=ro: no journal mode, synchronous or txlock change
	// (a read-only connection can't switch them).
	ReadOnly bool
	// MaxOpen / MaxIdle: pool size; 0 leaves database/sql's default.
	MaxOpen, MaxIdle int
	// BusyTimeout: how long a locked database is waited for; 0 = 5 s.
	BusyTimeout time.Duration
	// StmtCache: prepared statements kept per connection (#2423); 0 = off.
	StmtCache int
	// CacheKiB: page cache per connection in KiB; 0 = 8000.
	CacheKiB int
	// Driver: a driver registered elsewhere that wraps NewDriver.
	Driver string
}

// DSN builds the connection string for path.
func DSN(path string, o Options) string {
	busy := o.BusyTimeout
	if busy <= 0 {
		busy = 5 * time.Second
	}
	cache := o.CacheKiB
	if cache <= 0 {
		cache = 8000
	}
	q := url.Values{}
	q.Set("_busy_timeout", strconv.FormatInt(busy.Milliseconds(), 10))
	q.Set("_foreign_keys", "on")
	q.Set("_cache_size", strconv.Itoa(-cache))
	if o.ReadOnly {
		q.Set("mode", "ro")
	} else {
		q.Set("_journal_mode", "WAL")
		q.Set("_synchronous", "NORMAL")
		// A transaction that reads, then writes can't upgrade a stale
		// snapshot; busy_timeout doesn't help it. IMMEDIATE takes the write
		// lock at BEGIN, so such a transaction waits instead of failing.
		q.Set("_txlock", "immediate")
	}
	if o.StmtCache > 0 {
		q.Set("_stmt_cache_size", strconv.Itoa(o.StmtCache))
	}
	return "file:" + path + "?" + q.Encode()
}

// Open opens path, applies the pool size and pings it, so a bad path or
// setting fails here and not on the first query.
func Open(path string, o Options) (*sql.DB, error) {
	driver := o.Driver
	if driver == "" {
		register()
		driver = DriverName
	}
	db, err := sql.Open(driver, DSN(path, o))
	if err != nil {
		return nil, err
	}
	if o.MaxOpen > 0 {
		db.SetMaxOpenConns(o.MaxOpen)
	}
	if o.MaxIdle > 0 {
		db.SetMaxIdleConns(o.MaxIdle)
	}
	db.SetConnMaxLifetime(time.Hour)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}
