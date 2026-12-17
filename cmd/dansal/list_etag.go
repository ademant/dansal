package main

import (
	"fmt"
	"hash/fnv"
	"net/http"
	"strings"
	"time"

	"github.com/ademant/dansal/internal/httpcond"
)

// List ETags (#2145): dansal-web caches the location/organization/musician/
// tag/dance lists and revalidates them with If-None-Match, so a change made
// through any write path (UI, API clients, imports, dansal_admin, webmin)
// shows up within seconds instead of after a fixed TTL.
//
// The validator is not derived from updated_at columns: not every write path
// bumps them, and join tables (aliases, org links, event tags) have none.
// Instead, SQLite triggers bump a per-table counter in table_versions on every
// INSERT/UPDATE/DELETE, whoever writes. Table rebuild migrations drop a
// table's triggers; tableVersionsDDL runs again at the end of migrateDB, and
// CREATE TRIGGER IF NOT EXISTS puts them back.

// versionedTables are the tables whose writes change a list payload.
var versionedTables = []string{
	"locations", "location_aliases", "location_organizations",
	"organizations", "musicians", "musician_aliases", "event_musicians", "timetable_entries",
	"tags", "event_tags", "dances", "events",
}

// tableVersionsDDL creates table_versions, one row per versioned table, and
// the three triggers per table. Idempotent.
var tableVersionsDDL = func() string {
	var b strings.Builder
	b.WriteString(`CREATE TABLE IF NOT EXISTS table_versions (
	name    TEXT PRIMARY KEY,
	version INTEGER NOT NULL DEFAULT 0
);
`)
	for _, t := range versionedTables {
		fmt.Fprintf(&b, "INSERT OR IGNORE INTO table_versions(name, version) VALUES('%s', 0);\n", t)
		for _, op := range []string{"INSERT", "UPDATE", "DELETE"} {
			fmt.Fprintf(&b, "CREATE TRIGGER IF NOT EXISTS tv_%s_%s AFTER %s ON %s BEGIN UPDATE table_versions SET version = version + 1 WHERE name = '%s'; END;\n",
				t, strings.ToLower(op), op, t, t)
		}
	}
	return b.String()
}()

// ensureTableVersions applies tableVersionsDDL statement by statement: a table
// that does not exist yet (fresh test DBs that create only part of the
// schema) must not keep the triggers of the others from being created.
func ensureTableVersions() {
	for _, stmt := range strings.Split(tableVersionsDDL, ";\n") {
		if s := strings.TrimSpace(stmt); s != "" {
			db.Exec(s)
		}
	}
}

// listETag builds the ETag of a list response: the versions of the tables it
// reads, the request's query string and the caller's role (an admin may see
// fields others don't), and — for lists carrying future/past event counts,
// which change as time passes without any write — the current minute.
func listETag(r *http.Request, tables []string, timeBucket bool) (string, error) {
	var parts []string
	for _, t := range tables {
		var v int64
		if err := db.QueryRow("SELECT version FROM table_versions WHERE name = ?", t).Scan(&v); err != nil {
			return "", err
		}
		parts = append(parts, fmt.Sprint(v))
	}
	_, role := callerFromRequest(r)
	h := fnv.New64a()
	fmt.Fprintf(h, "%s|%s|%s", r.URL.RawQuery, role, r.Header.Get("Accept"))
	if timeBucket {
		fmt.Fprintf(h, "|%d", time.Now().Unix()/60)
	}
	return fmt.Sprintf(`"tv%s-%x"`, strings.Join(parts, "."), h.Sum64()), nil
}

// checkListETag sets the list ETag and answers 304 when the client's
// If-None-Match matches. Returns true when the response is complete. A
// missing table_versions row (DB not migrated) just skips the ETag.
func checkListETag(w http.ResponseWriter, r *http.Request, tables []string, timeBucket bool) bool {
	etag, err := listETag(r, tables, timeBucket)
	if err != nil {
		return false
	}
	w.Header().Set("ETag", etag)
	if httpcond.ETagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return true
	}
	return false
}
