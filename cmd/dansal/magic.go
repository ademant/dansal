package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

// createMagicToken generates and stores a magic login token for userID, replacing any existing one.
func createMagicToken(userID int) (token string, expiresAt time.Time, err error) {
	token, err = generateVerificationToken()
	if err != nil {
		return
	}
	expiresAt = time.Now().UTC().Add(time.Duration(conf().Server.MagicLoginExpirySecs) * time.Second)
	db.Exec("DELETE FROM magic_login_tokens WHERE user_id=?", userID)
	_, err = db.Exec(
		"INSERT INTO magic_login_tokens (token, user_id, expires_at) VALUES (?, ?, ?)",
		sha256Hex(token), userID, expiresAt.Unix(),
	)
	return
}

// POST /api/v1/users/{id}/magic-link — admin generates a one-time login link for a user.
// Returns {"url":"...","expires_at":"...","sent_to":"<channel or empty>"}.
// If the user has a verified Telegram or Matrix contact, the link is sent there automatically.
// For email-less users with no messaging contact the URL is returned for the admin to share manually.
func generateAdminMagicLink(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if !requireRole(w, r.Header.Get("X-User-Role"), RoleAdmin) {
		return
	}
	targetID, ok := requireIntPathValue(w, r, "id", "Invalid user ID")
	if !ok {
		return
	}
	var userID int
	var userEmail, telegramChatID, matrixID string
	var telegramVerified, matrixVerified int
	err := db.QueryRow(
		`SELECT id, COALESCE(email,''), COALESCE(telegram_chat_id,''), COALESCE(telegram_verified,0),
		 COALESCE(matrix,''), COALESCE(matrix_verified,0)
		 FROM users WHERE id=? AND disabled=0`, targetID,
	).Scan(&userID, &userEmail, &telegramChatID, &telegramVerified, &matrixID, &matrixVerified)
	if !rowOr404(w, err, "User not found") {
		return
	}
	token, expiresAt, err := createMagicToken(userID)
	if err != nil {
		writeError(w, "Failed to create token", http.StatusInternalServerError)
		return
	}
	magicURL := buildBaseURL(r) + "/login/magic/" + token
	msgText := fmt.Sprintf("An admin has generated a login link for your account:\n\n%s\n\nThis link expires in %d minutes and can only be used once.",
		magicURL, conf().Server.MagicLoginExpirySecs/60)

	// sentTo reflects the attempted channel, not confirmed delivery — the
	// actual send happens asynchronously below so this handler never blocks
	// on Telegram/Matrix API latency.
	sentTo := ""
	if telegramVerified == 1 && telegramChatID != "" {
		sentTo = "telegram"
		go func() {
			if err2 := sendTelegramMessage(telegramChatID, msgText); err2 != nil {
				logging.Errorf("magic: telegram send failed for user %d: %v", userID, err2)
			}
		}()
	} else if matrixVerified == 1 && matrixID != "" {
		sentTo = "matrix"
		go func() {
			if err2 := sendMatrixMessage(matrixID, msgText); err2 != nil {
				logging.Errorf("magic: matrix send failed for user %d: %v", userID, err2)
			}
		}()
	}

	logging.Debugf("magic: admin user %s generated login link for user %d (sent_to=%q)", r.Header.Get("X-User-ID"), userID, sentTo)
	json.NewEncoder(w).Encode(map[string]string{
		"url":        magicURL,
		"expires_at": expiresAt.Format(time.RFC3339),
		"sent_to":    sentTo,
	})
}

// POST /api/v1/users/me/magic-link — authenticated user generates a one-time
// login link for their own account, e.g. to scan on a second device and set
// up a passkey there. Respects the same last_magic_sent_at rate limit as the
// public magic-link request flow.
func generateSelfMagicLink(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	callerID, _ := callerFromRequest(r)

	// Rate limit: same cooldown as the public magic-link request endpoint.
	rateSecs := conf().Server.MagicLoginRateSecs
	var lastMagicSentAt string
	db.QueryRow("SELECT COALESCE(last_magic_sent_at,'') FROM users WHERE id=?", callerID).Scan(&lastMagicSentAt)
	if lastMagicSentAt != "" {
		if last, err := parseTokenExpiration(lastMagicSentAt); err == nil {
			retryAfter := int(time.Until(last.Add(time.Duration(rateSecs) * time.Second)).Seconds())
			if retryAfter > 0 {
				w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
				writeError(w, "Too many magic link requests", http.StatusTooManyRequests)
				return
			}
		}
	}

	token, expiresAt, err := createMagicToken(callerID)
	if err != nil {
		writeError(w, "Failed to create token", http.StatusInternalServerError)
		return
	}
	db.Exec("UPDATE users SET last_magic_sent_at=? WHERE id=?", time.Now().UTC().Unix(), callerID)

	logging.Infof("magic: user %d generated self magic link", callerID)
	json.NewEncoder(w).Encode(map[string]string{
		"url":        buildBaseURL(r) + "/login/magic/" + token,
		"expires_at": expiresAt.Format(time.RFC3339),
	})
}

// POST /api/v1/login/magic — request a magic login link.
// Body: {"email":"..."}, optional "channel":"email"|"telegram".
// Always returns 204 to prevent user enumeration, also while the per-user
// cooldown runs (only an existing account has one, #2384). 429 comes from the
// per-IP login limit, the same for every address.
func requestMagicLogin(w http.ResponseWriter, r *http.Request) {
	if !loginRateLimiter.Allow(getClientIP(r)) {
		writeError(w, "Too many requests", http.StatusTooManyRequests)
		return
	}
	var req struct {
		Email   string `json:"email"`
		Channel string `json:"channel"` // "email" (default) or "telegram"
		BaseURL string `json:"base_url"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.Email == "" {
		writeError(w, "email is required", http.StatusBadRequest)
		return
	}
	if req.Channel == "" {
		req.Channel = "email"
	}

	var user User
	var emailVerified, telegramVerified, matrixVerified int
	var telegramChatID, matrixID, lastMagicSentAt string

	// #2335: the login page's field takes an e-mail address or a display
	// name, like password login; per channel also the verified Matrix ID or
	// Telegram handle. Not found, ambiguous or unverified stays a silent 204.
	userID, err := resolveMagicUser(strings.TrimSpace(req.Email), req.Channel)
	if errors.Is(err, sql.ErrNoRows) || err == errAmbiguousIdentifier {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err != nil {
		writeError(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	const q = `SELECT id, email, COALESCE(display_name,''), role, created_at,
	            COALESCE(email_verified,0), COALESCE(last_magic_sent_at,''),
	            COALESCE(telegram_verified,0), COALESCE(telegram_chat_id,''),
	            COALESCE(matrix_verified,0), COALESCE(matrix,'')
	           FROM users WHERE `
	err = db.QueryRow(q+"id=?", userID).Scan(
		&user.ID, &user.Email, &user.DisplayName, &user.Role, &user.CreatedAt,
		&emailVerified, &lastMagicSentAt, &telegramVerified, &telegramChatID,
		&matrixVerified, &matrixID)

	// Anti-enumeration: silently succeed if user not found or channel not available.
	if errors.Is(err, sql.ErrNoRows) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err != nil {
		writeError(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	switch req.Channel {
	case "telegram":
		if telegramVerified == 0 || telegramChatID == "" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
	case "matrix":
		if matrixVerified == 0 || matrixID == "" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
	default: // "email"
		if emailVerified == 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}

	// Per-user cooldown between login links; silent, see above.
	if lastMagicSentAt != "" {
		cooldown := time.Duration(conf().Server.MagicLoginRateSecs) * time.Second
		if last, err := parseTokenExpiration(lastMagicSentAt); err == nil && time.Now().Before(last.Add(cooldown)) {
			logging.Debugf("magic: request for user %d ignored, last link is under %s old", user.ID, cooldown)
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}

	token, _, err := createMagicToken(user.ID)
	if err != nil {
		writeError(w, "Failed to create magic token", http.StatusInternalServerError)
		return
	}

	db.Exec("UPDATE users SET last_magic_sent_at=? WHERE id=?", time.Now().UTC().Unix(), user.ID)

	magicURL := linkBaseURL(r, req.BaseURL) + "/login/magic/" + token

	msgText := fmt.Sprintf(
		"Use the link below to sign in to dansal:\n\n%s\n\nThis link expires in %d minutes and can only be used once.",
		magicURL, conf().Server.MagicLoginExpirySecs/60,
	)

	// Sent asynchronously — the response doesn't wait on delivery, so a
	// failure here is logged and cleans up the token, but is never surfaced
	// to the caller (matches this handler's "always returns 204" contract).
	// conn is taken now: the goroutine may outlive a test that swaps the
	// package db and restores it (to nil) when it ends.
	conn := db
	go func() {
		var err error
		switch req.Channel {
		case "telegram":
			err = sendTelegramMessage(telegramChatID, msgText)
		case "matrix":
			err = sendMatrixMessage(matrixID, msgText)
		default: // "email"
			_, err = SendEmail(user.Email, "Your passwordless login link", msgText, false)
		}
		if err != nil {
			conn.Exec("DELETE FROM magic_login_tokens WHERE token=?", sha256Hex(token))
			logging.Errorf("magic: send failed for user %d (%s) via %s: %v", user.ID, user.Email, req.Channel, err)
			return
		}
		logging.Debugf("magic: sent login link to user %d (%s) via %s", user.ID, user.Email, req.Channel)
	}()

	w.WriteHeader(http.StatusNoContent)
}

// resolveMagicUser finds the account a login-link request names (#2335):
// for channel matrix an identifier like @user:server matches the verified
// Matrix ID, for channel telegram an @handle the verified Telegram user name
// (both case-insensitively); anything else resolves like password login
// (e-mail, then a unique display name). sql.ErrNoRows or
// errAmbiguousIdentifier when no single account fits.
func resolveMagicUser(identifier, channel string) (int, error) {
	if identifier == "" {
		return 0, sql.ErrNoRows
	}
	var col string
	switch {
	case channel == "matrix" && strings.HasPrefix(identifier, "@") && strings.Contains(identifier, ":"):
		col = "matrix = ? COLLATE NOCASE AND matrix_verified = 1"
	case channel == "telegram" && strings.HasPrefix(identifier, "@"):
		col = "(telegram = ? COLLATE NOCASE OR telegram = ? COLLATE NOCASE) AND telegram_verified = 1"
	}
	if col != "" {
		args := []any{identifier}
		if channel == "telegram" {
			args = append(args, strings.TrimPrefix(identifier, "@"))
		}
		rows, err := db.Query("SELECT id FROM users WHERE "+col+" LIMIT 2", args...)
		if err != nil {
			return 0, err
		}
		defer rows.Close()
		var ids []int
		for rows.Next() {
			var id int
			if err := rows.Scan(&id); err != nil {
				return 0, err
			}
			ids = append(ids, id)
		}
		switch len(ids) {
		case 1:
			return ids[0], nil
		case 0:
			// Not a handle we know: fall through to e-mail / display name.
		default:
			return 0, errAmbiguousIdentifier
		}
	}
	u, err := resolveLoginUser(identifier, false)
	if err != nil {
		return 0, err
	}
	return u.ID, nil
}

// POST /api/v1/login/magic/consume ({"token": …} or Bearer) — consume a
// magic login token and issue a session. The GET …/login/magic/{token} form
// is a deprecated alias (#1968).
func useMagicLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	noStoreTokenResponse(w)
	token := pathOrBodyToken(r)
	if token == "" {
		writeError(w, "token required", http.StatusBadRequest)
		return
	}

	var userID int
	var expiresAt string
	// Consumed in one statement, so parallel requests get it only once (#2384).
	err := db.QueryRow(
		"DELETE FROM magic_login_tokens WHERE token=? RETURNING user_id, expires_at", sha256Hex(token),
	).Scan(&userID, &expiresAt)
	if !rowOr404(w, err, "Invalid or expired login link") {
		return
	}

	exp, err := parseTokenExpiration(expiresAt)
	if err != nil || time.Now().After(exp) {
		writeError(w, "Login link has expired", http.StatusGone)
		return
	}

	// Reset the failed-login counter and its temporary lock; magic link proves delivery-channel access
	// but must not lift an explicit admin suspension.
	db.Exec("UPDATE users SET failed_login_count=0, failed_login_since=NULL, locked_until=NULL WHERE id=?", userID)
	credentials.pruneByUserID(userID)

	user, err := getUserByID(userID)
	if err != nil {
		writeError(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	if user.Disabled {
		writeError(w, "This account has been disabled. Please contact the administrator.", http.StatusForbidden)
		return
	}

	clientIP := getClientIP(r)
	sessionToken, sessionExpiry, err := createTokenInDB(user.ID, r.UserAgent(), clientIP, "", loginMethodMagic)
	if err != nil {
		logging.Errorf("magic: failed to create session for user %d: %v", user.ID, err)
		writeError(w, "Failed to create session", http.StatusInternalServerError)
		return
	}

	logging.Debugf("magic: user %d (%s) logged in via magic link from %s", user.ID, user.Email, clientIP)
	json.NewEncoder(w).Encode(LoginResponse{
		Token:     sessionToken,
		ExpiresAt: sessionExpiry.Format(time.RFC3339),
		User:      user,
	})
}
