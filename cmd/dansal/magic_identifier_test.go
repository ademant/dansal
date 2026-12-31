package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// #2335: a login link can be requested with the e-mail (any case), a unique
// display name (users.display_name is unique), or per channel the verified Matrix ID / Telegram handle.
// Unknown, ambiguous or unverified stays a silent 204 without a link.
func TestMagicLoginIdentifiers(t *testing.T) {
	setupDedupTestDB(t)
	withLoginLimiters(t, 1000)
	old := config
	defer func() { config = old }()
	var cfg Config
	if config != nil {
		cfg = *config
	}
	cfg.Server.BaseURL = "https://real.example"
	config = &cfg
	fakeSendmail(t)

	for _, q := range []string{
		`INSERT INTO users (id, email, role, display_name, email_verified, telegram, telegram_verified, telegram_chat_id, matrix, matrix_verified)
		 VALUES (1, 'fan@example.org', 'user', 'Folk Fan', 1, 'folkfan', 1, '42', '@fan:example.org', 1)`,
		`INSERT INTO users (id, email, role, display_name, email_verified) VALUES (2, 'a@example.org', 'user', 'Twin', 1)`,
		`INSERT INTO users (id, email, role, display_name, email_verified, telegram, telegram_verified, telegram_chat_id) VALUES (4, 'c@example.org', 'user', 'Quiet', 1, 'quiet', 0, '7')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name, channel, identifier string
		want                      int // user who got a link, 0 = none
	}{
		{"email mixed case", "email", "Fan@Example.ORG", 1},
		{"display name", "email", "folk fan", 1},
		{"display name via telegram", "telegram", "Folk Fan", 1},
		{"telegram handle", "telegram", "@FolkFan", 1},
		{"matrix id", "matrix", "@FAN:example.org", 1},
		{"matrix id on telegram channel", "telegram", "@fan:example.org", 0},
		{"display name of an unverified channel", "telegram", "Twin", 0},
		{"unverified telegram", "telegram", "@quiet", 0},
		{"unknown", "email", "nobody", 0},
	} {
		db.Exec(`UPDATE users SET last_magic_sent_at=NULL`)
		r := httptest.NewRequest(http.MethodPost, "/api/v1/login/magic", strings.NewReader(`{"email":"`+c.identifier+`","channel":"`+c.channel+`"}`))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		requestMagicLogin(w, r)
		if w.Code != http.StatusNoContent {
			t.Fatalf("%s: status %d", c.name, w.Code)
		}
		got := 0
		db.QueryRow(`SELECT id FROM users WHERE last_magic_sent_at IS NOT NULL`).Scan(&got)
		if got != c.want {
			t.Errorf("%s: link for user %d, want %d", c.name, got, c.want)
		}
	}
	// Password, passkey and link share the lookup: e-mail case doesn't matter.
	if u, err := resolveLoginUser("FAN@example.org", false); err != nil || u.ID != 1 {
		t.Errorf("resolveLoginUser mixed case = %d, %v", u.ID, err)
	}
}
