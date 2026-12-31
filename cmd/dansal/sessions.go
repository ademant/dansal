package main

import (
	"encoding/json"
	"fmt"
	"github.com/ademant/dansal/internal/logging"
	"net/http"
	"strconv"
)

type Session struct {
	ID          int    `json:"id"`
	UserAgent   string `json:"user_agent,omitempty"`
	IP          string `json:"ip,omitempty"`
	Fingerprint bool   `json:"fingerprint"`
	CreatedAt   string `json:"created_at"`
	LastSeenAt  string `json:"last_seen_at,omitempty"`
	ExpiresAt   string `json:"expires_at"`
	Current     bool   `json:"current"`
	LoginMethod string `json:"login_method,omitempty"`
	// PasswordChangeWithoutOld (#1888), current session only: it was started
	// by a recent non-password login, so a new password may be set without
	// the old one (see recentNonPasswordLogin).
	PasswordChangeWithoutOld bool `json:"password_change_without_old,omitempty"`
}

// GET /api/v1/sessions — list active sessions for the authenticated user.
func getSessions(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	userID, _ := callerFromRequest(r)
	currentSessionID, _ := strconv.Atoi(r.Header.Get("X-Session-ID"))

	rows, err := db.Query(`
		SELECT id,
		       COALESCE(user_agent,''),
		       COALESCE(ip,''),
		       CASE WHEN fingerprint IS NOT NULL AND fingerprint != '' THEN 1 ELSE 0 END,
		       created_at,
		       COALESCE(last_seen_at,''),
		       expires_at,
		       login_method
		FROM tokens
		WHERE user_id = ? AND expires_at > strftime('%s','now')
		ORDER BY COALESCE(last_seen_at, created_at) DESC`, userID)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	defer rows.Close()

	sessions := []Session{}
	for rows.Next() {
		var s Session
		var hasFP int
		if err := rows.Scan(&s.ID, &s.UserAgent, &s.IP, &hasFP, &s.CreatedAt, &s.LastSeenAt, &s.ExpiresAt, &s.LoginMethod); err != nil {
			writeInternalError(w, err)
			return
		}
		s.LastSeenAt = epochStrToRFC3339(s.LastSeenAt)
		s.ExpiresAt = epochStrToRFC3339(s.ExpiresAt)
		s.Fingerprint = hasFP == 1
		s.Current = s.ID == currentSessionID
		sessions = append(sessions, s)
	}
	rows.Close()
	// After the loop: a query inside it needs a second pooled connection
	// while rows holds one (#2295).
	for i := range sessions {
		if sessions[i].Current {
			_, sessions[i].PasswordChangeWithoutOld = recentNonPasswordLogin(userID, sessions[i].ID)
		}
	}
	json.NewEncoder(w).Encode(sessions)
}

// DELETE /api/v1/sessions/{id} — revoke a specific session.
// Users may revoke their own sessions; admins may revoke any session.
func deleteSession(w http.ResponseWriter, r *http.Request) {
	callerID, callerRole := callerFromRequest(r)

	sessionID, ok := requireIntPathValue(w, r, "id", "Invalid session ID")
	if !ok {
		return
	}

	var ownerID int
	var token string
	err := db.QueryRow("SELECT user_id, token FROM tokens WHERE id=?", sessionID).Scan(&ownerID, &token)
	if !rowOr404(w, err, "Session not found") {
		return
	}

	if ownerID != callerID && callerRole != RoleAdmin {
		writeError(w, fmt.Sprintf("Forbidden: session belongs to user %d", ownerID), http.StatusForbidden)
		return
	}

	db.Exec("DELETE FROM tokens WHERE id=?", sessionID)
	// token here is the hashed value read back from the tokens table, not the
	// raw token the cache/lastSeenCache are keyed by — invalidate by tokenID
	// instead so the cached credential doesn't keep working for up to
	// credCacheTTL after revocation (#1004).
	credentials.invalidateByTokenID(sessionID)
	lastSeenMu.Lock()
	delete(lastSeenCache, token)
	lastSeenMu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// POST /api/v1/sessions/revoke-others (#2339) — sign out every other session
// of the caller (lost device); the current one stays. Needs a session: an
// API-key or anonymous call has no "current" to keep.
func revokeOtherSessions(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	userID, _ := callerFromRequest(r)
	currentSessionID, _ := strconv.Atoi(r.Header.Get("X-Session-ID"))
	if userID == 0 || currentSessionID == 0 {
		writeError(w, "only a signed-in session can sign out the others", http.StatusBadRequest)
		return
	}
	n, err := revokeSessionsExcept(userID, currentSessionID)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	json.NewEncoder(w).Encode(map[string]int{"revoked": n})
}

// revokeSessionsExcept ends every session of userID but keepID (0 = all) at
// once, cached credentials included, and returns how many there were.
func revokeSessionsExcept(userID, keepID int) (int, error) {
	rows, err := db.Query("DELETE FROM tokens WHERE user_id=? AND id!=? RETURNING id", userID, keepID)
	if err != nil {
		return 0, err
	}
	var ids []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	err = rows.Err()
	rows.Close()
	for _, id := range ids {
		credentials.invalidateByTokenID(id)
	}
	return len(ids), err
}

// endOtherSessions signs the caller out everywhere else after a login method
// was changed or removed (#2384): whoever used the old one must not stay
// signed in. A failure is logged, the change itself is already done.
func endOtherSessions(r *http.Request, userID int) {
	current, _ := strconv.Atoi(r.Header.Get("X-Session-ID"))
	n, err := revokeSessionsExcept(userID, current)
	if err != nil {
		logging.Errorf("sessions: could not end the other sessions of user %d: %v", userID, err)
		return
	}
	if n > 0 {
		logging.Infof("sessions: ended %d other session(s) of user %d after a login method change", n, userID)
	}
}
