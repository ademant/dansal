package main

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

// Server-side watchlists (#1554). A visitor's list can be saved under a random
// key. The browser holds the key and a UUID; the server stores only SHA-256
// hashes of both, plus the ids. One list per UUID: saving with no key creates
// a new key and replaces the old one, which then stops working.

// watchlistDefaultRetentionMonths is used when webmin hasn't set
// site_settings.watchlist_retention_months.
const watchlistDefaultRetentionMonths = 12

func hashWatchlistToken(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// newWatchlistKey returns a random 128-bit key, hex-encoded.
func newWatchlistKey() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// saveWatchlistForUUID creates or replaces the list for a UUID, with a new key.
func saveWatchlistForUUID(db *sql.DB, uuidHash, keyHash, idsJSON string) error {
	_, err := db.Exec(`INSERT INTO watchlists (uuid_hash, key_hash, ids_json, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(uuid_hash) DO UPDATE SET key_hash = excluded.key_hash,
			ids_json = excluded.ids_json, updated_at = excluded.updated_at`,
		uuidHash, keyHash, idsJSON, time.Now().Unix())
	return err
}

// updateWatchlistByKey replaces the ids of the list that matches both the UUID
// and the key. It reports false when no such list exists.
//
// Ids dropped by this update are remembered for watchlistRecentKeep (#2029):
// the watchlist page removes ended events from the local list, and a
// subscribed calendar should keep them for a while.
func updateWatchlistByKey(db *sql.DB, uuidHash, keyHash, idsJSON string) (bool, error) {
	var oldIDs, oldRecent string
	err := db.QueryRow("SELECT ids_json, recent_json FROM watchlists WHERE uuid_hash = ? AND key_hash = ?", uuidHash, keyHash).Scan(&oldIDs, &oldRecent)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	now := time.Now()
	recent := mergeRecentWatchlist(oldIDs, oldRecent, idsJSON, now)
	res, err := db.Exec(`UPDATE watchlists SET ids_json = ?, recent_json = ?, updated_at = ?
		WHERE uuid_hash = ? AND key_hash = ?`,
		idsJSON, recent, now.Unix(), uuidHash, keyHash)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// watchlistRecentKeep is how long a removed id stays in recent_json.
const watchlistRecentKeep = 30 * 24 * time.Hour

type watchlistRecent struct {
	ID        int   `json:"id"`
	RemovedAt int64 `json:"removed_at"`
}

// mergeRecentWatchlist returns the new recent_json: earlier entries still
// within 30 days, plus the ids the update dropped; ids back on the list
// leave it.
func mergeRecentWatchlist(oldIDsJSON, oldRecentJSON, newIDsJSON string, now time.Time) string {
	var oldIDs, newIDs []int
	var recent []watchlistRecent
	json.Unmarshal([]byte(oldIDsJSON), &oldIDs)
	json.Unmarshal([]byte(newIDsJSON), &newIDs)
	json.Unmarshal([]byte(oldRecentJSON), &recent)
	keep := map[int]bool{}
	for _, id := range newIDs {
		keep[id] = true
	}
	cutoff := now.Add(-watchlistRecentKeep).Unix()
	out := []watchlistRecent{}
	seen := map[int]bool{}
	for _, r := range recent {
		if r.RemovedAt >= cutoff && !keep[r.ID] && !seen[r.ID] {
			seen[r.ID] = true
			out = append(out, r)
		}
	}
	for _, id := range oldIDs {
		if !keep[id] && !seen[id] {
			seen[id] = true
			out = append(out, watchlistRecent{ID: id, RemovedAt: now.Unix()})
		}
	}
	if len(out) > watchlistMaxIDs {
		out = out[len(out)-watchlistMaxIDs:]
	}
	b, _ := json.Marshal(out)
	return string(b)
}

// setWatchlistFeed gives the list matching uuid+key a new feed token hash
// (replacing, and so revoking, the old one).
func setWatchlistFeed(db *sql.DB, uuidHash, keyHash, feedHash string) (bool, error) {
	res, err := db.Exec("UPDATE watchlists SET feed_hash = ?, updated_at = ? WHERE uuid_hash = ? AND key_hash = ?",
		feedHash, time.Now().Unix(), uuidHash, keyHash)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// loadWatchlistFeed returns the ids and recently removed ids for a feed
// token hash. A read keeps the list from expiring (refreshed at most daily).
func loadWatchlistFeed(db *sql.DB, feedHash string) (ids []int, recent []watchlistRecent, ok bool) {
	var idsJSON, recentJSON string
	var updated int64
	if db.QueryRow("SELECT ids_json, recent_json, updated_at FROM watchlists WHERE feed_hash = ?", feedHash).Scan(&idsJSON, &recentJSON, &updated) != nil {
		return nil, nil, false
	}
	json.Unmarshal([]byte(idsJSON), &ids)
	json.Unmarshal([]byte(recentJSON), &recent)
	if now := time.Now(); now.Unix()-updated > 24*3600 {
		db.Exec("UPDATE watchlists SET updated_at = ? WHERE feed_hash = ?", now.Unix(), feedHash)
	}
	return ids, recent, true
}

// loadWatchlistByKey returns the stored ids JSON for a key, and whether a list
// exists for it. A successful load refreshes updated_at, so an active list
// doesn't expire.
func loadWatchlistByKey(db *sql.DB, keyHash string) (string, bool) {
	var idsJSON string
	err := db.QueryRow("SELECT ids_json FROM watchlists WHERE key_hash = ?", keyHash).Scan(&idsJSON)
	if err != nil {
		return "", false
	}
	db.Exec("UPDATE watchlists SET updated_at = ? WHERE key_hash = ?", time.Now().Unix(), keyHash)
	return idsJSON, true
}

// watchlistRetention reads the webmin-set retention in months.
func watchlistRetention(db *sql.DB) time.Duration {
	months := watchlistDefaultRetentionMonths
	if v := getSiteSetting(db, "watchlist_retention_months"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 120 {
			months = n
		}
	}
	return time.Duration(months) * 30 * 24 * time.Hour
}

// sweepWatchlists deletes lists that have had no save or load within the
// retention period. Called hourly from startDataRetentionSweep.
func sweepWatchlists(db *sql.DB) {
	cutoff := time.Now().Add(-watchlistRetention(db)).Unix()
	if res, err := db.Exec("DELETE FROM watchlists WHERE updated_at < ?", cutoff); err != nil {
		logging.Errorf("data retention sweep: watchlists: %v", err)
	} else if n, _ := res.RowsAffected(); n > 0 {
		logging.Debugf("data retention sweep: removed %d expired watchlist(s)", n)
	}
}
