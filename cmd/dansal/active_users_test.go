package main

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"
)

// #2017: /api/v1/info reports active users (30/180 days) from
// users.last_active_at, which token activity keeps up to date.
func TestInfoActiveUsers(t *testing.T) {
	setupDedupTestDB(t)
	oldCfg := config
	config = &Config{Server: ServerConfig{DBPath: t.TempDir() + "/none.db", ImagesDir: t.TempDir()}}
	t.Cleanup(func() { config = oldCfg })
	now := time.Now().Unix()
	for i, tc := range []struct {
		lastActive any
		disabled   int
		verified   int
	}{
		{now - 2*86400, 0, 1},   // month + halfyear
		{now - 60*86400, 0, 1},  // halfyear only
		{now - 400*86400, 0, 1}, // neither
		{nil, 0, 1},             // never
		{now - 86400, 1, 1},     // disabled: not counted
		{now - 86400, 0, 0},     // unverified: not counted
	} {
		if _, err := db.Exec(`INSERT INTO users (id, email, role, disabled, email_verified, last_active_at) VALUES (?, ?, 'user', ?, ?, ?)`,
			100+i, "u"+string(rune('a'+i))+"@example.org", tc.disabled, tc.verified, tc.lastActive); err != nil {
			t.Fatal(err)
		}
	}
	rw := httptest.NewRecorder()
	getInfo(rw, httptest.NewRequest("GET", "/api/v1/info", nil))
	var info ServiceInfo
	json.Unmarshal(rw.Body.Bytes(), &info)
	if info.ActiveUsersMonth != 1 || info.ActiveUsersHalfyear != 2 {
		t.Errorf("active month/halfyear = %d/%d, want 1/2", info.ActiveUsersMonth, info.ActiveUsersHalfyear)
	}
}

func TestLastSeenBumpsUserActivity(t *testing.T) {
	setupDedupTestDB(t)
	// #2128: the shared-cache in-memory DB fails a write that collides with
	// the polling read below at once ("table is locked", no busy wait); one
	// connection makes updateLastSeen's goroutine and the SELECT queue up.
	db.SetMaxOpenConns(1)
	// updateLastSeen skips a token it saw within lastSeenUpdateInterval;
	// forget it so the test also holds when repeated (-count).
	lastSeenMu.Lock()
	delete(lastSeenCache, "tok-2017")
	lastSeenMu.Unlock()
	db.Exec(`INSERT INTO users (id, email, role, email_verified) VALUES (7, 'a@example.org', 'user', 1)`)
	db.Exec(`INSERT INTO tokens (user_id, token, expires_at) VALUES (7, ?, ?)`, sha256Hex("tok-2017"), time.Now().Add(time.Hour).Unix())
	updateLastSeen("tok-2017")
	deadline := time.Now().Add(2 * time.Second)
	for {
		var v *int64
		db.QueryRow(`SELECT last_active_at FROM users WHERE id=7`).Scan(&v)
		if v != nil && *v >= time.Now().Add(-time.Minute).Unix() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("users.last_active_at not set by token activity")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// #2083: a test that resets db right after a request must not crash the
// still-running last-seen write.
func TestLastSeenSurvivesDBReset(t *testing.T) {
	setupDedupTestDB(t)
	saved := db
	updateLastSeen("tok-2083")
	db = nil
	updateLastSeen("tok-2083-nil-db") // db nil: returns without a goroutine
	time.Sleep(100 * time.Millisecond)
	db = saved
}
