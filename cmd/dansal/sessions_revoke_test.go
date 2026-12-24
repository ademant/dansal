package main

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

// #2339: "sign out all other sessions" deletes the caller's other tokens,
// keeps the current one and leaves other users alone.
func TestRevokeOtherSessions(t *testing.T) {
	setupOIDCTestDB(t)
	exp := time.Now().Add(time.Hour).Unix()
	var ids []int64
	for _, q := range []struct {
		user int
		tok  string
	}{{1, "cur"}, {1, "phone"}, {1, "laptop"}, {2, "someone-else"}} {
		db.Exec("INSERT OR IGNORE INTO users (id, email, role) VALUES (?, ?, 'user')", q.user, "u"+strconv.Itoa(q.user)+"@example.org")
		res, err := db.Exec("INSERT INTO tokens (user_id, token, expires_at) VALUES (?, ?, ?)", q.user, sha256Hex(q.tok), exp)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		ids = append(ids, id)
	}
	call := func(session string) *httptest.ResponseRecorder {
		r := authedRequest(t, http.MethodPost, "/api/v1/sessions/revoke-others", nil, 1, RoleUser)
		r.Header.Set("X-Session-ID", session)
		w := httptest.NewRecorder()
		revokeOtherSessions(w, r)
		return w
	}
	if w := call(""); w.Code != http.StatusBadRequest {
		t.Errorf("without a session: %d, want 400", w.Code)
	}
	w := call(strconv.FormatInt(ids[0], 10))
	if w.Code != http.StatusOK || w.Body.String() != "{\"revoked\":2}\n" {
		t.Fatalf("revoke-others: %d %s", w.Code, w.Body.String())
	}
	var left []int64
	rows, _ := db.Query("SELECT id FROM tokens ORDER BY id")
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		left = append(left, id)
	}
	rows.Close()
	if len(left) != 2 || left[0] != ids[0] || left[1] != ids[3] {
		t.Errorf("tokens left = %v, want current %d and the other user's %d", left, ids[0], ids[3])
	}
}
