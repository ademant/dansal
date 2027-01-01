package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// #2300: a base_url in a request body only counts from an internal caller.
func TestLinkBaseURL(t *testing.T) {
	old := conf()
	defer func() { setConf(old) }()
	setConf(&Config{Server: ServerConfig{BaseURL: "https://real.example", InternalSharedSecret: "s3cr3t"}})
	req := func(internal bool) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/login/magic", nil)
		r.RemoteAddr = "127.0.0.1:5555"
		if internal {
			r.Header.Set("X-Dansal-Internal", "s3cr3t")
		}
		return r
	}
	for _, c := range []struct {
		name     string
		internal bool
		body     string
		want     string
	}{
		{"external body ignored", false, "https://evil.example", "https://real.example"},
		{"external, no body", false, "", "https://real.example"},
		{"internal body wins", true, "https://alt.example/", "https://alt.example"},
		{"internal, no body", true, "", "https://real.example"},
	} {
		if got := linkBaseURL(req(c.internal), c.body); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	// Right secret, but not from loopback: not internal.
	r := req(true)
	r.RemoteAddr = "203.0.113.9:4444"
	if got := linkBaseURL(r, "https://evil.example"); got != "https://real.example" {
		t.Errorf("non-loopback caller: got %q", got)
	}
}

// fakeSendmail points smtp.sendmail at a script appending each mail to a
// file and returns a function that waits for a mail containing want.
func fakeSendmail(t *testing.T) func(want string) string {
	t.Helper()
	dir := t.TempDir()
	out := filepath.Join(dir, "mail.txt")
	script := filepath.Join(dir, "sendmail")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncat >> '"+out+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	conf().SMTP.Sendmail = script
	conf().SMTP.From = "dansal@example.org"
	return func(want string) string {
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			b, _ := os.ReadFile(out)
			if strings.Contains(string(b), want) {
				os.Remove(out)
				return string(b)
			}
		}
		t.Fatalf("no mail containing %q", want)
		return ""
	}
}

// The public magic-login and board-renew endpoints mail their link on the
// configured base, whatever base_url an outside caller sends (#2300).
func TestTokenLinksIgnoreExternalBaseURL(t *testing.T) {
	withLoginLimiters(t, 1000)
	setupDedupTestDB(t)
	old := conf()
	defer func() { setConf(old) }()
	var cfg Config
	if conf() != nil {
		cfg = *conf()
	}
	cfg.Server.MagicLoginRateSecs = 60
	cfg.Server.BaseURL = "https://real.example"
	cfg.Server.InternalSharedSecret = "s3cr3t"
	setConf(&cfg)
	mail := fakeSendmail(t)

	if _, err := db.Exec(`INSERT INTO users (email, role, email_verified) VALUES ('v@example.org', 'user', 1)`); err != nil {
		t.Fatal(err)
	}
	evID, _, _, err := insertEvent(db, EventInput{Title: "Ball", StartTime: 2000000000, IsPublished: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO contact_posts (event_id, type, city, nickname, email, email_verified, expires_at)
		VALUES (?, 'ride_offer', 'Gent', 'v', 'v@example.org', 1, ?)`, evID, time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}

	call := func(h http.HandlerFunc, path, body string, internal bool) {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.RemoteAddr = "127.0.0.1:5555"
		if internal {
			r.Header.Set("X-Dansal-Internal", "s3cr3t")
		}
		w := httptest.NewRecorder()
		h(w, r)
		if w.Code >= 300 {
			t.Fatalf("%s: status %d %s", path, w.Code, w.Body.String())
		}
	}
	for _, tc := range []struct {
		h    http.HandlerFunc
		path string
		link string
	}{
		{requestMagicLogin, "/api/v1/login/magic", "/login/magic/"},
		{requestBoardSessionRenewHandler, "/api/v1/board-sessions/renew-request", "/board/renew-session/"},
	} {
		body := `{"email":"v@example.org","base_url":"https://evil.example"}`
		call(tc.h, tc.path, body, false)
		if m := mail(tc.link); !strings.Contains(m, "https://real.example"+tc.link) || strings.Contains(m, "evil.example") {
			t.Errorf("%s from outside: link not on the configured base:\n%s", tc.path, m)
		}
		db.Exec(`UPDATE users SET last_magic_sent_at=NULL`)
		call(tc.h, tc.path, `{"email":"v@example.org","base_url":"https://alt.example"}`, true)
		if m := mail(tc.link); !strings.Contains(m, "https://alt.example"+tc.link) {
			t.Errorf("%s from dansal-web: link not on its base:\n%s", tc.path, m)
		}
		db.Exec(`UPDATE users SET last_magic_sent_at=NULL`)
	}
}
