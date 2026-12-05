package main

import (
	"database/sql"
	"net/http"

	"github.com/ademant/dansal/internal/logging"

	"github.com/ademant/dansal/internal/weburl"
)

// normalizeWebsite validates and canonicalizes a website field (#1951): empty
// stays empty, a scheme-less value gets https://, anything that isn't a
// usable http(s) address is an error. Shared with dansal_web's display-time
// check via internal/weburl.
func normalizeWebsite(raw string) (string, error) {
	return weburl.Normalize(raw)
}

// checkWebsite normalizes *v in place; on an invalid value it writes 400
// naming the field and returns false.
func checkWebsite(w http.ResponseWriter, field string, v *string) bool {
	n, err := normalizeWebsite(*v)
	if err != nil {
		writeError(w, field+": "+err.Error(), http.StatusBadRequest)
		return false
	}
	*v = n
	return true
}

// normalizeStoredWebsites is the one-time cleanup for website/internetsite
// values saved before the validation (#1951, migration 57): a value that
// normalizes is rewritten (typically "www.x.de" → "https://www.x.de"); one
// that doesn't is left as is and logged for a manual fix — dansal_web hides
// its link either way. Returns how many rows were rewritten and how many are
// invalid.
func normalizeStoredWebsites(db *sql.DB) (fixed, invalid int) {
	for _, tc := range [][2]string{
		{"organizations", "website"}, {"instructors", "website"}, {"users", "website"},
		{"locations", "internetsite"}, {"musicians", "internetsite"},
	} {
		table, col := tc[0], tc[1]
		type row struct {
			id  int
			raw string
		}
		var rows []row
		rs, err := db.Query("SELECT id, " + col + " FROM " + table + " WHERE " + col + " IS NOT NULL AND " + col + " <> ''")
		if err != nil {
			logging.Errorf("migrate 57: read %s.%s: %v", table, col, err)
			continue
		}
		for rs.Next() {
			var r row
			if rs.Scan(&r.id, &r.raw) == nil {
				rows = append(rows, r)
			}
		}
		rs.Close()
		for _, r := range rows {
			n, err := normalizeWebsite(r.raw)
			if err != nil {
				invalid++
				logging.Warnf("migrate 57: %s id=%d has an invalid %s %q — fix by hand", table, r.id, col, r.raw)
				continue
			}
			if n == r.raw {
				continue
			}
			if _, err := db.Exec("UPDATE "+table+" SET "+col+"=? WHERE id=?", n, r.id); err != nil {
				logging.Errorf("migrate 57: update %s id=%d %s: %v", table, r.id, col, err)
				continue
			}
			fixed++
		}
	}
	return fixed, invalid
}
