package main

import (
	"fmt"
	"hash/fnv"
	"net/http"
	"strconv"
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
	// Read by eventListSelect and its attachments (#2421).
	"event_dances", "event_series", "fetch_sources", "contact_posts", "event_remote_images",
	"instructors", "event_instructors",
}

// versionedColumns limits a table's UPDATE trigger to the columns that reach a
// list payload. fetch_sources is stamped by every feed run (last_fetched_at,
// last_result): without this, each run would invalidate every event list. The
// last_fetched_at of an event list may therefore lag; the single event is exact.
var versionedColumns = map[string]string{
	"fetch_sources": "url, organization_id, attribution, licence, terms_url",
}

// eventListTables are the tables behind the public event lists and iCal feeds.
var eventListTables = []string{
	"events", "event_tags", "event_dances", "dances", "locations", "organizations",
	"event_series", "fetch_sources", "contact_posts", "event_remote_images",
	"musicians", "event_musicians", "instructors", "event_instructors",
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
			event := op
			if cols := versionedColumns[t]; cols != "" && op == "UPDATE" {
				event = "UPDATE OF " + cols
			}
			fmt.Fprintf(&b, "CREATE TRIGGER IF NOT EXISTS tv_%s_%s AFTER %s ON %s BEGIN UPDATE table_versions SET version = version + 1 WHERE name = '%s'; END;\n",
				t, strings.ToLower(op), event, t, t)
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

// tableVersions returns the counters of tables, joined in their order.
func tableVersions(tables []string) (string, error) {
	args := make([]any, len(tables))
	for i, t := range tables {
		args[i] = t
	}
	rows, err := db.Query("SELECT name, version FROM table_versions WHERE name IN ("+sqlPlaceholders(len(tables))+")", args...)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	versions := make(map[string]int64, len(tables))
	for rows.Next() {
		var name string
		var v int64
		if err := rows.Scan(&name, &v); err != nil {
			return "", err
		}
		versions[name] = v
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	parts := make([]string, len(tables))
	for i, t := range tables {
		v, ok := versions[t]
		if !ok {
			return "", fmt.Errorf("table_versions has no row for %s", t)
		}
		parts[i] = strconv.FormatInt(v, 10)
	}
	return strings.Join(parts, "."), nil
}

// listETag builds the ETag of a list response: the versions of the tables it
// reads, the request's query string, Accept header and the caller's role (an
// admin may see fields others don't), and whatever else the payload depends
// on (extra), e.g. the current minute for counts that change with time.
func listETag(r *http.Request, tables []string, extra ...any) (string, error) {
	versions, err := tableVersions(tables)
	if err != nil {
		return "", err
	}
	_, role := callerFromRequest(r)
	h := fnv.New64a()
	fmt.Fprintf(h, "%s|%s|%s", r.URL.RawQuery, role, r.Header.Get("Accept"))
	for _, x := range extra {
		fmt.Fprintf(h, "|%v", x)
	}
	return fmt.Sprintf(`"tv%s-%x"`, versions, h.Sum64()), nil
}

// checkListETag sets the list ETag and answers 304 when the client's
// If-None-Match matches. Returns true when the response is complete. With
// timeBucket the ETag changes every minute, for lists carrying future/past
// event counts. A missing table_versions row (DB not migrated) just skips the
// ETag.
func checkListETag(w http.ResponseWriter, r *http.Request, tables []string, timeBucket bool) bool {
	var extra []any
	if timeBucket {
		extra = append(extra, time.Now().Unix()/60)
	}
	return answerListETag(w, r, tables, extra...)
}

func answerListETag(w http.ResponseWriter, r *http.Request, tables []string, extra ...any) bool {
	etag, err := listETag(r, tables, extra...)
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

// checkEventListETag is checkListETag for the public event list and the iCal
// feeds (#2421). Besides the tables it covers the images, which are files, and
// the clock: nextEventListChange moves exactly when an event or board post
// drops out of the result, so an unchanged list keeps answering 304. There is
// no Last-Modified: no timestamp covers all of this.
func checkEventListETag(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Cache-Control", "public, max-age=60")
	next, err := nextEventListChange(time.Now().Unix())
	if err != nil {
		return false
	}
	return answerListETag(w, r, eventListTables, next, imgCache.fingerprint(), seriesImgCache.fingerprint())
}

// nextEventListChange returns the next start, end and board post expiry, the
// moments at which an event list changes without any write.
func nextEventListChange(now int64) (string, error) {
	var start, end, post int64
	err := db.QueryRow(`SELECT
		COALESCE((SELECT MIN(start_time) FROM events WHERE is_published = 1 AND start_time >= ?1), 0),
		COALESCE((SELECT MIN(end_time) FROM events WHERE is_published = 1 AND end_time >= ?1), 0),
		COALESCE((SELECT MIN(expires_at) FROM contact_posts WHERE email_verified = 1 AND expires_at > ?1), 0)`,
		now).Scan(&start, &end, &post)
	return fmt.Sprintf("%d-%d-%d", start, end, post), err
}
