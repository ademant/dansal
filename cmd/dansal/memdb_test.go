package main

import (
	"fmt"
	"sync/atomic"
)

var memDBSeq atomic.Int64

// memDBDSN returns a DSN for a fresh, uniquely named shared-cache in-memory
// SQLite database. cache=shared keeps every pooled connection of one test on
// the same database (#1466); the unique name keeps tests apart (#1992). With
// the anonymous "file::memory:?cache=shared" every test shared one database,
// which outlived the test whenever a background goroutine (e.g. an admin
// notification) still held a connection, so the next test's createTables()
// ran on top of the previous test's rows. extra is appended as further
// query parameters, e.g. "_foreign_keys=on".
func memDBDSN(extra string) string {
	dsn := fmt.Sprintf("file:testdb-%d?mode=memory&cache=shared", memDBSeq.Add(1))
	if extra != "" {
		dsn += "&" + extra
	}
	return dsn
}
