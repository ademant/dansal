package main

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

// Directory of known fediverse servers (#2031), in remote_instances.
//
// Every host we hear from or deliver to gets a row. Inbound activity and
// delivery outcomes are collected in memory (postToInbox has no DB handle,
// and a write per activity would be wasteful) and flushed with the
// delivery stats once per poll cycle. A background loop refreshes stale
// NodeInfo and prunes hosts nobody needs any more. Webmin shows the table
// and sets blocked; isHostBlocked is the one check every path uses.

// nodeInfo is what a NodeInfo 2.x document tells about a server.
type nodeInfo struct {
	Software, Version  string
	Title, Description string
	UsersTotal         int
	UsersActiveMonth   int
}

const (
	instanceRefreshEvery = 10 * time.Minute
	instanceRefreshBatch = 20
	instancePruneAfter   = 180 * 24 * time.Hour
	blockCacheTTL        = 30 * time.Second
)

// hostOf returns the lowercased host of an URL (port kept when not the
// default), "" when unparseable.
func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	h := strings.ToLower(u.Hostname())
	if p := u.Port(); p != "" && p != "443" {
		h += ":" + p
	}
	return h
}

// ── activity tracker ─────────────────────────────────────────────────────

type hostActivity struct {
	known     bool  // just make sure the row exists (follower, follow)
	seenAt    int64 // inbound activity
	okAt      int64 // last successful delivery
	errAt     int64 // last failed delivery
	errText   string
	delivered bool
}

var instanceActivity struct {
	mu sync.Mutex
	m  map[string]*hostActivity
}

func trackHost(host string, f func(a *hostActivity)) {
	if host == "" {
		return
	}
	instanceActivity.mu.Lock()
	defer instanceActivity.mu.Unlock()
	if instanceActivity.m == nil {
		instanceActivity.m = map[string]*hostActivity{}
	}
	a := instanceActivity.m[host]
	if a == nil {
		a = &hostActivity{}
		instanceActivity.m[host] = a
	}
	f(a)
}

// noteHostKnown: a follower or followee lives on host.
func noteHostKnown(actorOrInbox string) {
	trackHost(hostOf(actorOrInbox), func(a *hostActivity) { a.known = true })
}

// noteHostSeen: a verified activity arrived from host.
func noteHostSeen(actor string) {
	now := time.Now().Unix()
	trackHost(hostOf(actor), func(a *hostActivity) { a.seenAt = now })
}

// noteDelivery records a delivery's outcome for the inbox's host.
func noteDelivery(inbox string, err error) {
	now := time.Now().Unix()
	trackHost(hostOf(inbox), func(a *hostActivity) {
		a.delivered = true
		if err == nil {
			a.okAt = now
		} else {
			a.errAt, a.errText = now, err.Error()
		}
	})
}

// flushInstanceActivity writes the collected activity to remote_instances.
func flushInstanceActivity(db *sql.DB, now time.Time) {
	instanceActivity.mu.Lock()
	m := instanceActivity.m
	instanceActivity.m = nil
	instanceActivity.mu.Unlock()
	if len(m) == 0 {
		return
	}
	tx, err := db.Begin()
	if err != nil {
		logging.Errorf("instances: flush: %v", err)
		return
	}
	defer tx.Rollback()
	for host, a := range m {
		tx.Exec(`INSERT INTO remote_instances (host, first_seen_at) VALUES (?, ?) ON CONFLICT(host) DO NOTHING`, host, now.Unix())
		if a.seenAt > 0 {
			tx.Exec("UPDATE remote_instances SET last_seen_at = MAX(last_seen_at, ?) WHERE host = ?", a.seenAt, host)
		}
		if a.okAt > 0 {
			tx.Exec("UPDATE remote_instances SET last_delivery_ok_at = MAX(last_delivery_ok_at, ?) WHERE host = ?", a.okAt, host)
		}
		if a.errAt > 0 {
			tx.Exec("UPDATE remote_instances SET last_delivery_error_at = ?, last_delivery_error = ? WHERE host = ? AND last_delivery_error_at < ?", a.errAt, a.errText, host, a.errAt)
		}
	}
	if err := tx.Commit(); err != nil {
		logging.Errorf("instances: flush: %v", err)
	}
}

// ── NodeInfo refresh and pruning ─────────────────────────────────────────

// storeNodeInfo writes a lookup's result (err: keep the old data, set the error).
func storeNodeInfo(db *sql.DB, host string, ni nodeInfo, lookupErr error, now time.Time) {
	if lookupErr != nil {
		db.Exec(`INSERT INTO remote_instances (host, first_seen_at, nodeinfo_fetched_at, nodeinfo_error) VALUES (?, ?, ?, ?)
			ON CONFLICT(host) DO UPDATE SET nodeinfo_fetched_at = excluded.nodeinfo_fetched_at, nodeinfo_error = excluded.nodeinfo_error`,
			host, now.Unix(), now.Unix(), lookupErr.Error())
		return
	}
	db.Exec(`INSERT INTO remote_instances (host, software, version, title, description, users_total, users_active_month, first_seen_at, nodeinfo_fetched_at, nodeinfo_error)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, '')
		ON CONFLICT(host) DO UPDATE SET software = excluded.software, version = excluded.version, title = excluded.title,
			description = excluded.description, users_total = excluded.users_total, users_active_month = excluded.users_active_month,
			nodeinfo_fetched_at = excluded.nodeinfo_fetched_at, nodeinfo_error = ''`,
		host, strings.ToLower(ni.Software), ni.Version, ni.Title, ni.Description, ni.UsersTotal, ni.UsersActiveMonth, now.Unix(), now.Unix())
}

// staleInstances lists up to limit hosts whose NodeInfo is due: older than
// a day, or an hour after an error. Blocked hosts aren't contacted.
func staleInstances(db *sql.DB, now time.Time, limit int) []string {
	rows, err := db.Query(`SELECT host FROM remote_instances WHERE blocked = 0 AND (
			(nodeinfo_error = '' AND nodeinfo_fetched_at < ?) OR (nodeinfo_error != '' AND nodeinfo_fetched_at < ?))
		ORDER BY nodeinfo_fetched_at LIMIT ?`,
		now.Add(-nodeInfoTTL).Unix(), now.Add(-nodeInfoFailureTTL).Unix(), limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var h string
		if rows.Scan(&h) == nil {
			out = append(out, h)
		}
	}
	return out
}

// refreshInstances refreshes one batch of stale NodeInfo.
func refreshInstances(db *sql.DB, now time.Time) int {
	hosts := staleInstances(db, now, instanceRefreshBatch)
	for _, h := range hosts {
		ctx, cancel := context.WithTimeout(context.Background(), nodeInfoTimeout)
		ni, err := nodeInfoLookup(ctx, h)
		cancel()
		storeNodeInfo(db, h, ni, err, time.Now())
	}
	return len(hosts)
}

// pruneInstances drops hosts nobody needs: no followers, tag followers or
// follows there, nothing heard for 180 days, not blocked.
func pruneInstances(db *sql.DB, now time.Time) int64 {
	res, err := db.Exec(`DELETE FROM remote_instances WHERE blocked = 0
		AND MAX(last_seen_at, first_seen_at, last_delivery_ok_at) < ?
		AND NOT EXISTS (SELECT 1 FROM followers f WHERE f.actor_uri LIKE 'https://' || remote_instances.host || '/%')
		AND NOT EXISTS (SELECT 1 FROM tag_followers t WHERE t.actor_uri LIKE 'https://' || remote_instances.host || '/%')
		AND NOT EXISTS (SELECT 1 FROM follows w WHERE w.followee_ap_id LIKE 'https://' || remote_instances.host || '/%')`,
		now.Add(-instancePruneAfter).Unix())
	if err != nil {
		logging.Errorf("instances: prune: %v", err)
		return 0
	}
	n, _ := res.RowsAffected()
	return n
}

// startInstanceLoop runs the refresh/prune loop and keeps the block cache
// and the known-actor set (#2296) current. Never in an HTTP handler.
func startInstanceLoop(db *sql.DB) {
	loadBlockedHosts(db)
	loadKnownActors(db)
	go func() {
		for range time.Tick(blockCacheTTL) {
			loadBlockedHosts(db)
			loadKnownActors(db)
		}
	}()
	go func() {
		time.Sleep(time.Minute)
		for {
			now := time.Now()
			if n := refreshInstances(db, now); n > 0 {
				logging.Debugf("instances: refreshed NodeInfo of %d hosts", n)
			}
			if n := pruneInstances(db, now); n > 0 {
				logging.Infof("instances: pruned %d unused hosts", n)
			}
			time.Sleep(instanceRefreshEvery)
		}
	}()
}

// ── block ────────────────────────────────────────────────────────────────

var errHostBlocked = errors.New("host is blocked")

var blockedHosts atomic.Pointer[map[string]bool]

func loadBlockedHosts(db *sql.DB) {
	rows, err := db.Query("SELECT host FROM remote_instances WHERE blocked = 1")
	if err != nil {
		return
	}
	defer rows.Close()
	m := map[string]bool{}
	for rows.Next() {
		var h string
		if rows.Scan(&h) == nil {
			m[h] = true
		}
	}
	blockedHosts.Store(&m)
}

// isHostBlocked reports whether an admin blocked host (#2031). Used by the
// inbox, the follow handling, every delivery path and the federated-event
// list. Cached, refreshed every 30 s.
func isHostBlocked(host string) bool {
	p := blockedHosts.Load()
	return p != nil && host != "" && (*p)[host]
}

// isURLBlocked is isHostBlocked for an actor or inbox URL.
func isURLBlocked(raw string) bool { return isHostBlocked(hostOf(raw)) }
