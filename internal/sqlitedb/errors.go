package sqlitedb

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/mattn/go-sqlite3"
)

// IsUnique reports a UNIQUE or PRIMARY KEY constraint violation (#2420).
func IsUnique(err error) bool {
	var e sqlite3.Error
	return errors.As(err, &e) && (e.ExtendedCode == sqlite3.ErrConstraintUnique || e.ExtendedCode == sqlite3.ErrConstraintPrimaryKey)
}

// IsForeignKey reports a FOREIGN KEY constraint violation.
func IsForeignKey(err error) bool {
	var e sqlite3.Error
	return errors.As(err, &e) && e.ExtendedCode == sqlite3.ErrConstraintForeignKey
}

// IsNoSuchTable reports a missing table. SQLite has no own code for it
// (plain SQLITE_ERROR), so this is the one place that reads the message.
func IsNoSuchTable(err error) bool {
	var e sqlite3.Error
	return errors.As(err, &e) && e.Code == sqlite3.ErrError && strings.Contains(e.Error(), "no such table")
}

// Querier is what QueryAll needs: *sql.DB, *sql.Tx and *sql.Conn have it.
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// QueryAll runs query and scans every row with scan. Unlike a bare
// rows.Next loop it returns a Scan error and rows.Err() — an interrupted
// read (context cancelled, I/O error, busy) otherwise looks like a
// complete, shorter list — and it always closes the rows.
func QueryAll[T any](ctx context.Context, q Querier, scan func(*sql.Rows) (T, error), query string, args ...any) ([]T, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
