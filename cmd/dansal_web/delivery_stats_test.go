package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"testing"
	"time"
)

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

var _ net.Error = timeoutErr{}

func TestClassifyDeliveryOutcome(t *testing.T) {
	cases := []struct {
		status int
		err    error
		want   string
	}{
		{202, nil, outcome2xx},
		{200, nil, outcome2xx},
		{301, nil, outcome3xx},
		{401, nil, outcome4xx},
		{410, nil, outcome4xx},
		{500, nil, outcome5xx},
		{503, nil, outcome5xx},
		{0, fmt.Errorf("post: %w", context.DeadlineExceeded), outcomeTimeout},
		{0, &net.OpError{Op: "dial", Err: timeoutErr{}}, outcomeTimeout},
		{0, errors.New("connection refused"), outcomeError},
	}
	for _, c := range cases {
		if got := classifyDeliveryOutcome(c.status, c.err); got != c.want {
			t.Errorf("classify(%d, %v) = %q, want %q", c.status, c.err, got, c.want)
		}
	}
}

func TestDeliveryHostAndType(t *testing.T) {
	if h := deliveryHost("https://Mastodon.Social/users/a/inbox"); h != "mastodon.social" {
		t.Errorf("host = %q", h)
	}
	if h := deliveryHost("::bad"); h != "unknown" {
		t.Errorf("bad URL host = %q, want unknown", h)
	}
	if ty := activityTypeOf([]byte(`{"type":"Announce","object":{"type":"Note"}}`)); ty != "Announce" {
		t.Errorf("type = %q, want Announce", ty)
	}
	if ty := activityTypeOf([]byte(`not json`)); ty != "unknown" {
		t.Errorf("type = %q, want unknown", ty)
	}
}

func TestDeliverySummary(t *testing.T) {
	m := map[deliveryStatKey]int{
		{Day: "2026-12-05", Host: "a", Type: "Create", Outcome: outcome2xx}:    4,
		{Day: "2026-12-05", Host: "b", Type: "Announce", Outcome: outcome2xx}:  1,
		{Day: "2026-12-05", Host: "b", Type: "Announce", Outcome: outcome5xx}:  1,
		{Day: "2026-12-05", Host: "c", Type: "Create", Outcome: outcomeGaveUp}: 1,
	}
	want := "delivery: 5 sent, 1 failed, 1 gave up (Announce 2, Create 4)"
	if got := deliverySummary(m); got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	if got := deliverySummary(nil); got != "" {
		t.Errorf("empty summary = %q, want empty", got)
	}
}

// Counts add up across flushes (upsert) and rows past 30 days are pruned.
func TestFlushDeliveryStatsUpsertAndPrune(t *testing.T) {
	db := initDB(filepath.Join(t.TempDir(), "web.db"))
	defer db.Close()
	deliveryStats.drain() // isolate from other tests

	now := time.Now().UTC()
	today := now.Format(time.DateOnly)
	old := now.AddDate(0, 0, -31).Format(time.DateOnly)
	keep := now.AddDate(0, 0, -29).Format(time.DateOnly)
	for _, d := range []string{old, keep} {
		if _, err := db.Exec(`INSERT INTO delivery_stats VALUES (?, 'x', 'Create', '2xx', 1)`, d); err != nil {
			t.Fatal(err)
		}
	}

	deliveryStats.add("https://h.example/inbox", "Create", outcome2xx)
	deliveryStats.add("https://h.example/inbox", "Create", outcome2xx)
	flushDeliveryStats(db, now)
	deliveryStats.add("https://h.example/inbox", "Create", outcome2xx)
	deliveryStats.add("https://h.example/inbox", "Create", outcome4xx)
	flushDeliveryStats(db, now)

	var n int
	db.QueryRow(`SELECT count FROM delivery_stats WHERE day=? AND host='h.example' AND activity_type='Create' AND outcome='2xx'`, today).Scan(&n)
	if n != 3 {
		t.Errorf("2xx count = %d, want 3", n)
	}
	db.QueryRow(`SELECT count FROM delivery_stats WHERE day=? AND host='h.example' AND outcome='4xx'`, today).Scan(&n)
	if n != 1 {
		t.Errorf("4xx count = %d, want 1", n)
	}
	var oldRows, keptRows int
	db.QueryRow(`SELECT COUNT(*) FROM delivery_stats WHERE day=?`, old).Scan(&oldRows)
	db.QueryRow(`SELECT COUNT(*) FROM delivery_stats WHERE day=?`, keep).Scan(&keptRows)
	if oldRows != 0 || keptRows != 1 {
		t.Errorf("after prune: old=%d kept=%d, want 0/1", oldRows, keptRows)
	}
	if left := deliveryStats.drain(); len(left) != 0 {
		t.Errorf("counter not drained: %v", left)
	}
}
