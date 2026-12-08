package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

// Outbound delivery visibility (#1950): every POST to a remote inbox is
// counted per (UTC day, target host, activity type, outcome). Counts collect
// in memory and are flushed to web.db's delivery_stats once per poll cycle,
// together with one journal summary line. Only the host is kept — no actor
// or inbox URLs.

// Delivery outcomes. outcomeGaveUp is not an attempt: the retry loop records
// it when it drops a delivery after maxDeliveryAttempts.
const (
	outcome2xx     = "2xx"
	outcome3xx     = "3xx"
	outcome4xx     = "4xx"
	outcome5xx     = "5xx"
	outcomeTimeout = "timeout"
	outcomeError   = "error" // DNS, connection refused, TLS, signing, …
	outcomeGaveUp  = "gave-up"
)

// deliveryStatsRetentionDays bounds delivery_stats.
const deliveryStatsRetentionDays = 30

type deliveryStatKey struct {
	Day, Host, Type, Outcome string
}

type deliveryCounter struct {
	mu sync.Mutex
	m  map[deliveryStatKey]int
}

var deliveryStats = &deliveryCounter{m: map[deliveryStatKey]int{}}

func (c *deliveryCounter) add(inboxURL, activityType, outcome string) {
	k := deliveryStatKey{
		Day:     time.Now().UTC().Format(time.DateOnly),
		Host:    deliveryHost(inboxURL),
		Type:    activityType,
		Outcome: outcome,
	}
	c.mu.Lock()
	c.m[k]++
	c.mu.Unlock()
}

// drain returns the collected counts and starts a fresh set.
func (c *deliveryCounter) drain() map[deliveryStatKey]int {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := c.m
	c.m = map[deliveryStatKey]int{}
	return m
}

// restore puts counts back after a failed flush so the next cycle retries.
func (c *deliveryCounter) restore(m map[deliveryStatKey]int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, n := range m {
		c.m[k] += n
	}
}

func deliveryHost(inboxURL string) string {
	if u, err := url.Parse(inboxURL); err == nil && u.Hostname() != "" {
		return strings.ToLower(u.Hostname())
	}
	return "unknown"
}

// activityTypeOf reads the top-level type of a serialized activity.
func activityTypeOf(body []byte) string {
	var a struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(body, &a) == nil && a.Type != "" {
		return a.Type
	}
	return "unknown"
}

// classifyDeliveryOutcome maps a POST result to an outcome. status is the
// HTTP status when a response arrived (err == nil), else 0.
func classifyDeliveryOutcome(status int, err error) string {
	if err != nil {
		var ne net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
			return outcomeTimeout
		}
		return outcomeError
	}
	switch {
	case status >= 200 && status < 300:
		return outcome2xx
	case status >= 300 && status < 400:
		return outcome3xx
	case status >= 400 && status < 500:
		return outcome4xx
	default:
		return outcome5xx
	}
}

// flushDeliveryStats upserts the collected counts into delivery_stats,
// prunes rows past the retention window and logs one summary line when
// anything was delivered. Called once per poll cycle.
func flushDeliveryStats(db *sql.DB, now time.Time) {
	flushInstanceActivity(db, now) // #2031
	m := deliveryStats.drain()
	if len(m) > 0 {
		if err := upsertDeliveryStats(db, m); err != nil {
			logging.Errorf("delivery stats: flush: %v", err)
			deliveryStats.restore(m)
		}
		if line := deliverySummary(m); line != "" {
			logging.Infof("%s", line)
		}
	}
	cutoff := now.UTC().AddDate(0, 0, -deliveryStatsRetentionDays).Format(time.DateOnly)
	if _, err := db.Exec("DELETE FROM delivery_stats WHERE day < ?", cutoff); err != nil {
		logging.Errorf("delivery stats: prune: %v", err)
	}
}

func upsertDeliveryStats(db *sql.DB, m map[deliveryStatKey]int) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`INSERT INTO delivery_stats (day, host, activity_type, outcome, count)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(day, host, activity_type, outcome) DO UPDATE SET count = count + excluded.count`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for k, n := range m {
		if _, err := stmt.Exec(k.Day, k.Host, k.Type, k.Outcome, n); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// deliverySummary renders "delivery: N sent, M failed, K gave up (Announce 2,
// Create 4)"; the per-type counts are attempts. Empty when nothing happened.
func deliverySummary(m map[deliveryStatKey]int) string {
	var sent, failed, gaveUp int
	byType := map[string]int{}
	for k, n := range m {
		switch k.Outcome {
		case outcomeGaveUp:
			gaveUp += n
			continue
		case outcome2xx:
			sent += n
		default:
			failed += n
		}
		byType[k.Type] += n
	}
	if sent+failed+gaveUp == 0 {
		return ""
	}
	types := make([]string, 0, len(byType))
	for t := range byType {
		types = append(types, t)
	}
	sort.Strings(types)
	parts := make([]string, len(types))
	for i, t := range types {
		parts[i] = fmt.Sprintf("%s %d", t, byType[t])
	}
	line := fmt.Sprintf("delivery: %d sent, %d failed", sent, failed)
	if gaveUp > 0 {
		line += fmt.Sprintf(", %d gave up", gaveUp)
	}
	if len(parts) > 0 {
		line += " (" + strings.Join(parts, ", ") + ")"
	}
	return line
}
