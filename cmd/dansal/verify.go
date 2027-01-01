package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/ademant/dansal/internal/logging"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

var baseURLHostFallbackWarn sync.Once

// buildBaseURL returns the public base URL for link generation (magic-login,
// verification, password-reset, invite, booking links, …).
//
// SECURITY (#1972): these links carry one-time tokens, so their host must not
// be attacker-controlled. Both the X-Base-URL header and the request Host are
// client-settable, which lets a direct caller poison the host of an emailed
// link (host-header poisoning). Priority is therefore:
//  1. X-Base-URL, but ONLY from an authenticated internal caller
//     (isInternalCaller: loopback + X-Dansal-Internal), i.e. dansal-web's
//     own backend calls — a direct external caller's X-Base-URL is ignored.
//     dansal-web sends the domain the visitor is on, from its own allowlist
//     (web.yaml domain + ui_variants, #2283), never a raw Host header;
//  2. configured server.base_url;
//  3. inference from the request Host — last resort, only reached on an
//     instance with no base_url configured; logged once so the operator sets
//     base_url, which is the correct fix.
func buildBaseURL(r *http.Request) string {
	if isInternalCaller(r) {
		if base := strings.TrimRight(r.Header.Get("X-Base-URL"), "/"); base != "" {
			return base
		}
	}
	if base := strings.TrimRight(config.Server.BaseURL, "/"); base != "" {
		return base
	}
	baseURLHostFallbackWarn.Do(func() {
		logging.Warnf("buildBaseURL: server.base_url is not configured — token links fall back to the request Host, which is spoofable; set server.base_url (#1972)")
	})
	scheme := "https"
	if r.TLS == nil && r.Header.Get("X-Forwarded-Proto") != "https" {
		scheme = "http"
	}
	return scheme + "://" + r.Host
}

// linkBaseURL is the base for a token link whose request body may name one
// (base_url): honoured only from an internal caller (dansal-web, for a
// second domain #2283), like the X-Base-URL header (#1972). Anyone else
// could otherwise mail a victim a valid token on their own host (#2300).
// An external value is ignored silently, so callers learn nothing.
func linkBaseURL(r *http.Request, bodyBase string) string {
	if bodyBase = strings.TrimRight(bodyBase, "/"); bodyBase != "" && isInternalCaller(r) {
		return bodyBase
	}
	return buildBaseURL(r)
}

func generateVerificationToken() (string, error) {
	return generateToken(24)
}

// POST /api/v1/users/{id}/verify — generate and send a verification link.
// Callers may only verify their own account unless they are admin.
func sendVerification(w http.ResponseWriter, r *http.Request) {
	callerID, callerRole := callerFromRequest(r)

	targetID, ok := requireIntPathValue(w, r, "id", "Invalid user ID")
	if !ok {
		return
	}
	if callerID != targetID && callerRole != RoleAdmin {
		writeError(w, "Forbidden", http.StatusForbidden)
		return
	}

	var req struct {
		Channel string `json:"channel"`
		BaseURL string `json:"base_url"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.Channel == "" {
		writeError(w, "channel is required (email, telegram, matrix)", http.StatusBadRequest)
		return
	}
	if req.Channel != "email" && req.Channel != "telegram" && req.Channel != "matrix" {
		writeError(w, "channel must be one of: email, telegram, matrix", http.StatusBadRequest)
		return
	}

	user, err := getUserByID(targetID)
	if !rowOr404(w, err, "User not found") {
		return
	}

	switch req.Channel {
	case "email":
		if user.Email == "" {
			writeError(w, "User has no email address", http.StatusBadRequest)
			return
		}
	case "telegram":
		if user.Telegram == "" {
			writeError(w, "User has no Telegram handle", http.StatusBadRequest)
			return
		}
	case "matrix":
		if user.Matrix == "" {
			writeError(w, "User has no Matrix ID", http.StatusBadRequest)
			return
		}
		if !isValidMatrixID(user.Matrix) {
			writeError(w, "Invalid Matrix ID format (must be @localpart:server) — update it in settings first", http.StatusBadRequest)
			return
		}
	}

	// Replace any existing pending token for this user+channel.
	db.Exec("DELETE FROM verification_tokens WHERE user_id=? AND channel=?", targetID, req.Channel)

	token, err := generateVerificationToken()
	if err != nil {
		writeError(w, "Failed to generate token", http.StatusInternalServerError)
		return
	}
	tokenHash := sha256Hex(token)
	expiresAt := time.Now().UTC().Add(time.Duration(config.Server.VerificationExpiryHours) * time.Hour)
	_, err = db.Exec(
		"INSERT INTO verification_tokens (token, user_id, channel, expires_at) VALUES (?, ?, ?, ?)",
		tokenHash, targetID, req.Channel, expiresAt.Unix(),
	)
	if err != nil {
		writeError(w, "Failed to create verification token", http.StatusInternalServerError)
		return
	}

	vURL := linkBaseURL(r, req.BaseURL) + "/verify/" + token

	// Telegram uses a deep link: the bot cannot push to users who haven't started it.
	// Return the link so the frontend can show it to the user.
	if req.Channel == "telegram" {
		botName := config.Server.TelegramBotName
		if botName == "" {
			db.Exec("DELETE FROM verification_tokens WHERE token=?", tokenHash)
			writeError(w, "telegram_bot_name not configured", http.StatusInternalServerError)
			return
		}
		deepLink := "https://t.me/" + botName + "?start=" + token
		logging.Infof("verify: generated telegram deep link for user %d (%s)", targetID, user.Email)
		writeJSON(w, map[string]string{"deep_link": deepLink})
		return
	}

	// Sent asynchronously — the response doesn't wait on delivery, so a send
	// failure is logged and cleans up the token, but is never surfaced to
	// the caller.
	go func() {
		var sendErr error
		switch req.Channel {
		case "email":
			var msgID string
			msgID, sendErr = sendEmailVerification(user, vURL)
			if sendErr == nil {
				db.Exec("UPDATE verification_tokens SET message_id=? WHERE token=?", msgID, tokenHash)
			}
		case "matrix":
			sendErr = sendMatrixVerification(user, vURL)
		}
		if sendErr != nil {
			db.Exec("DELETE FROM verification_tokens WHERE token=?", tokenHash)
			logging.Errorf("verify: send failed for user %d channel %s: %v", targetID, req.Channel, sendErr)
			return
		}
		logging.Infof("verify: sent %s verification to user %d (%s)", req.Channel, targetID, user.Email)
	}()

	w.WriteHeader(http.StatusNoContent)
}

// GET /api/v1/verify/{token} — public; marks the account verified and consumes the token.
func consumeVerification(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	noStoreTokenResponse(w)
	token := pathOrBodyToken(r)
	if token == "" {
		writeError(w, "token required", http.StatusBadRequest)
		return
	}

	var id, userID int
	var channel, expiresAt string
	err := db.QueryRow(
		"SELECT id, user_id, channel, expires_at FROM verification_tokens WHERE token=?", sha256Hex(token),
	).Scan(&id, &userID, &channel, &expiresAt)
	if !rowOr404(w, err, "Invalid or expired verification link") {
		return
	}

	exp, err := parseTokenExpiration(expiresAt)
	if err != nil || time.Now().After(exp) {
		db.Exec("DELETE FROM verification_tokens WHERE id=?", id)
		writeError(w, "Verification link has expired", http.StatusGone)
		return
	}

	col := map[string]string{
		"email":    "email_verified",
		"telegram": "telegram_verified",
		"matrix":   "matrix_verified",
	}[channel]
	if col == "" {
		writeError(w, "Unknown channel", http.StatusInternalServerError)
		return
	}

	db.Exec(fmt.Sprintf("UPDATE users SET %s=1 WHERE id=?", col), userID)
	db.Exec("DELETE FROM verification_tokens WHERE id=?", id)
	logging.Infof("verify: %s verified for user %d", channel, userID)

	json.NewEncoder(w).Encode(map[string]string{"channel": channel, "status": "verified"})
}

func sendEmailVerification(user User, verifyURL string) (string, error) {
	body := fmt.Sprintf(
		"Hello %s,\n\nplease verify your email address:\n\n%s\n\nThis link expires in %d hours.\n",
		user.DisplayOrEmail(), verifyURL, config.Server.VerificationExpiryHours,
	)
	return SendEmail(user.Email, "Verify your email address", body, false)
}

// matrixClient is package-level (like safeClient in fetchurl.go)
// so repeated sends reuse pooled connections/TLS sessions to the Matrix
// homeserver instead of paying a fresh handshake on every notification (#1319).
var matrixClient = &http.Client{Timeout: 30 * time.Second}

// sendMatrixMessage sends text to matrixID, reusing the DM room from any
// previous send to the same recipient (#1306) instead of createRoom-ing a
// fresh one — mirrors Telegram's stable chat_id, the closest Matrix has to
// offer being a persisted room rather than a persisted chat handle.
func sendMatrixMessage(matrixID, text string) error {
	homeserver := strings.TrimRight(config.Server.MatrixHomeserver, "/")
	accessToken := config.Server.MatrixAccessToken
	if homeserver == "" || accessToken == "" {
		return fmt.Errorf("matrix_homeserver or matrix_access_token not configured")
	}

	client := matrixClient

	var roomID string
	db.QueryRow("SELECT room_id FROM matrix_rooms WHERE matrix_id=?", matrixID).Scan(&roomID)

	if roomID != "" {
		if err := matrixSendToRoom(client, homeserver, accessToken, roomID, text); err == nil {
			return nil
		}
		// Stale mapping (e.g. the recipient left/rejected the room) — fall
		// through and create a fresh one below, same as a first-ever send.
		db.Exec("DELETE FROM matrix_rooms WHERE matrix_id=?", matrixID)
	}

	roomID, err := matrixCreateAndInviteRoom(client, homeserver, accessToken, matrixID)
	if err != nil {
		return err
	}
	db.Exec("INSERT OR REPLACE INTO matrix_rooms (matrix_id, room_id) VALUES (?, ?)", matrixID, roomID)

	return matrixSendToRoom(client, homeserver, accessToken, roomID, text)
}

// matrixCreateAndInviteRoom creates a minimal private DM room and invites
// matrixID into it. No preset, no inline invite — "trusted_private_chat" is
// not recognised by all Conduit versions and triggers M_BAD_JSON, so create
// and invite are kept as separate calls.
func matrixCreateAndInviteRoom(client *http.Client, homeserver, accessToken, matrixID string) (string, error) {
	createBody, _ := json.Marshal(map[string]any{
		"is_direct":  true,
		"visibility": "private",
	})
	req, _ := http.NewRequest("POST", homeserver+"/_matrix/client/v3/createRoom", bytes.NewReader(createBody))
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("Matrix createRoom: %w", err)
	}
	defer resp.Body.Close()

	var roomResult struct {
		RoomID  string `json:"room_id"`
		Error   string `json:"error"`
		ErrCode string `json:"errcode"`
	}
	json.NewDecoder(resp.Body).Decode(&roomResult)
	if roomResult.RoomID == "" {
		return "", fmt.Errorf("Matrix createRoom failed: %s: %s", roomResult.ErrCode, roomResult.Error)
	}

	inviteBody, _ := json.Marshal(map[string]string{"user_id": matrixID})
	inviteURL := fmt.Sprintf("%s/_matrix/client/v3/rooms/%s/invite",
		homeserver, url.PathEscape(roomResult.RoomID))
	req3, _ := http.NewRequest("POST", inviteURL, bytes.NewReader(inviteBody))
	req3.Header.Set("Authorization", "Bearer "+accessToken)
	req3.Header.Set("Content-Type", "application/json")
	resp3, err := client.Do(req3)
	if err != nil {
		return "", fmt.Errorf("Matrix invite: %w", err)
	}
	defer resp3.Body.Close()
	if resp3.StatusCode >= 300 {
		var invErr struct {
			ErrCode string `json:"errcode"`
			Error   string `json:"error"`
		}
		json.NewDecoder(resp3.Body).Decode(&invErr)
		return "", fmt.Errorf("Matrix invite failed: %s: %s", invErr.ErrCode, invErr.Error)
	}

	return roomResult.RoomID, nil
}

// matrixSendToRoom sends text as an m.room.message into an already-joined
// room.
func matrixSendToRoom(client *http.Client, homeserver, accessToken, roomID, text string) error {
	txnID := strconv.FormatInt(time.Now().UnixNano(), 10)
	sendURL := fmt.Sprintf("%s/_matrix/client/v3/rooms/%s/send/m.room.message/%s",
		homeserver, url.PathEscape(roomID), txnID)
	msgBody, _ := json.Marshal(map[string]any{"msgtype": "m.text", "body": text})
	req, _ := http.NewRequest("PUT", sendURL, bytes.NewReader(msgBody))
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("Matrix send message: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("Matrix send message: HTTP %d", resp.StatusCode)
	}
	return nil
}

func sendMatrixVerification(user User, verifyURL string) error {
	return sendMatrixMessage(user.Matrix, fmt.Sprintf(
		"Hello %s, please verify your Matrix account:\n\n%s\n\nThis link expires in %d hours.",
		user.DisplayOrEmail(), verifyURL, config.Server.VerificationExpiryHours,
	))
}
