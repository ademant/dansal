package main

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ademant/dansal/internal/logging/logtest"
)

func callLogout(t *testing.T, token string) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/login", nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rr := httptest.NewRecorder()
	logout(rr, req)
	return rr.Code
}

func tokenRows(t *testing.T, token string) int {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM tokens WHERE token = ?", sha256Hex(token)).Scan(&n); err != nil {
		t.Fatalf("count tokens: %v", err)
	}
	return n
}

// #1919: logout revokes the token row and stays idempotent.
func TestLogoutRevokesTokenIdempotent(t *testing.T) {
	setupDedupTestDB(t)
	res, err := db.Exec("INSERT INTO users (email, password_hash, role) VALUES ('lo@example.test', '', 'user')")
	if err != nil {
		t.Fatalf("insert user: %v", err)
	}
	uid, _ := res.LastInsertId()
	token, _, err := createTokenInDB(int(uid), "test-agent", "127.0.0.1", "", "password")
	if err != nil {
		t.Fatalf("create token: %v", err)
	}
	if tokenRows(t, token) != 1 {
		t.Fatal("token row not created")
	}

	rec := logtest.Capture(t)
	if code := callLogout(t, token); code != http.StatusNoContent {
		t.Fatalf("logout = %d, want 204", code)
	}
	if tokenRows(t, token) != 0 {
		t.Error("token row still present after logout")
	}
	if code := callLogout(t, token); code != http.StatusNoContent {
		t.Errorf("second logout = %d, want 204", code)
	}
	if code := callLogout(t, ""); code != http.StatusNoContent {
		t.Errorf("logout without header = %d, want 204", code)
	}
	if errs := rec.At(slog.LevelError); len(errs) != 0 {
		t.Errorf("unexpected Error lines: %q", errs)
	}
}

// A failed delete still answers 204 but is logged at Error, without the token.
func TestLogoutDeleteFailureIsLogged(t *testing.T) {
	setupDedupTestDB(t)
	if _, err := db.Exec("DROP TABLE tokens"); err != nil {
		t.Fatalf("drop tokens: %v", err)
	}
	rec := logtest.Capture(t)
	const token = "secret-token-value"
	if code := callLogout(t, token); code != http.StatusNoContent {
		t.Fatalf("logout = %d, want 204", code)
	}
	errs := rec.At(slog.LevelError)
	if len(errs) != 1 || !strings.Contains(errs[0], "logout: could not revoke token") {
		t.Fatalf("want 1 Error line for the failed revoke, got %q", errs)
	}
	if strings.Contains(errs[0], token) || strings.Contains(errs[0], sha256Hex(token)) {
		t.Errorf("token leaked into the log: %s", errs[0])
	}
}
