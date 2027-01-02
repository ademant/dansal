package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

// #2379: only an authenticated caller gets the manage token in the response;
// an anonymous one receives it by email alone.
func TestSuggestTokenOnlyForAuthenticatedCallers(t *testing.T) {
	setupDedupTestDB(t)
	oldConfig := conf()
	t.Cleanup(func() { setConf(oldConfig) })
	setConf(&Config{Server: ServerConfig{MaxOpenTokensPerAddress: 10}})
	waitMail := fakeSendmail(t)
	initSuggestRateLimiters(100, 100)
	db.Exec("INSERT INTO users (id, role, display_name, password_hash, disabled) VALUES (1, 'user', 'U', '', 0)")
	db.Exec("INSERT INTO tokens (user_id, token, expires_at) VALUES (1, ?, ?)", sha256Hex("tok-2379"), time.Now().Add(time.Hour).Unix())

	for i, c := range []struct {
		name, auth string
		wantToken  bool
		wantVia    string
	}{
		{"anonymous", "", false, "email"},
		{"invalid credentials count as anonymous", "Bearer expired", false, "email"},
		{"authenticated", "Bearer tok-2379", true, "api"},
	} {
		t.Run(c.name, func(t *testing.T) {
			title := "Token Ball " + string(rune('A'+i))
			body, _ := json.Marshal(SuggestRequest{
				Title: title, Email: "suggester@example.test",
				StartTime: time.Now().AddDate(0, 0, 10*(i+1)).Format(time.RFC3339),
			})
			req := httptest.NewRequest(http.MethodPost, "/api/v1/events/suggest", strings.NewReader(string(body)))
			if c.auth != "" {
				req.Header.Set("Authorization", c.auth)
			}
			rec := httptest.NewRecorder()
			suggestHandler(rec, req)
			if rec.Code != http.StatusAccepted {
				t.Fatalf("status = %d: %s", rec.Code, rec.Body)
			}
			var stored, via string
			if err := db.QueryRow("SELECT suggestion_token, suggestion_token_via FROM events WHERE title = ?", title).Scan(&stored, &via); err != nil {
				t.Fatal(err)
			}
			if via != c.wantVia {
				t.Errorf("suggestion_token_via = %q, want %q", via, c.wantVia)
			}
			var resp map[string]any
			json.Unmarshal(rec.Body.Bytes(), &resp)
			got, present := resp["token"]
			if present != c.wantToken || (present && sha256Hex(got.(string)) != stored) {
				t.Errorf("token present = %v, want %v", present, c.wantToken)
			}
			mail := waitMail("/events/suggest/manage/") // sent to every caller
			m := regexp.MustCompile(`/events/suggest/manage/([\w-]+)`).FindStringSubmatch(mail)
			if m == nil || sha256Hex(m[1]) != stored || m[1] == stored {
				t.Errorf("mailed link %v doesn't match the stored hash %s", m, stored)
			}
		})
	}
}

// Without mail an anonymous token reaches nobody.
func TestSuggestTokenViaEmptyWithoutMail(t *testing.T) {
	setupDedupTestDB(t)
	oldConfig := conf()
	t.Cleanup(func() { setConf(oldConfig) })
	setConf(&Config{})
	initSuggestRateLimiters(100, 100)
	body, _ := json.Marshal(SuggestRequest{Title: "No Mail Ball", StartTime: time.Now().AddDate(0, 0, 5).Format(time.RFC3339)})
	rec := httptest.NewRecorder()
	suggestHandler(rec, httptest.NewRequest(http.MethodPost, "/api/v1/events/suggest", strings.NewReader(string(body))))
	var via string
	if err := db.QueryRow("SELECT suggestion_token_via FROM events WHERE title = 'No Mail Ball'").Scan(&via); err != nil {
		t.Fatal(err)
	}
	if via != "" || strings.Contains(rec.Body.String(), "token") {
		t.Errorf("via = %q, body = %s", via, rec.Body)
	}
}

// The column is added on an existing DB, also when 73 was pre-marked.
func TestMigration73SuggestionTokenVia(t *testing.T) {
	conn := setupDedupTestDB(t)
	has := func() (n int) {
		conn.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='suggestion_token_via'").Scan(&n)
		return n
	}
	for _, marked := range []bool{false, true} {
		if _, err := conn.Exec("ALTER TABLE events DROP COLUMN suggestion_token_via"); err != nil {
			t.Fatal(err)
		}
		if !marked {
			conn.Exec("DELETE FROM schema_migrations WHERE version = 73")
		}
		migrateDB()
		if has() != 1 {
			t.Errorf("pre-marked=%v: column missing after migrateDB", marked)
		}
	}
	var v sql.NullInt64
	if conn.QueryRow("SELECT version FROM schema_migrations WHERE version = 73").Scan(&v); !v.Valid {
		t.Error("73 not marked")
	}
}
