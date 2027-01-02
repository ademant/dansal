package main

import (
	"context"
	"crypto/sha1" //nolint:gosec // HIBP k-anonymity API requires SHA-1
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ademant/dansal/internal/logging"

	"github.com/ademant/dansal/internal/userexport"
	"golang.org/x/crypto/bcrypt"
)

const (
	RoleAdmin     = "admin"
	RoleUser      = "user"
	RolePublisher = "publisher"
)

type User struct {
	ID               int    `json:"id"`
	Email            string `json:"email"`
	DisplayName      string `json:"display_name,omitempty"`
	Role             string `json:"role"`
	Description      string `json:"description,omitempty"`
	Telegram         string `json:"telegram,omitempty"`
	TelegramChatID   string `json:"telegram_chat_id,omitempty"`
	Matrix           string `json:"matrix,omitempty"`
	Mastodon         string `json:"mastodon,omitempty"`
	Website          string `json:"website,omitempty"`
	EmailVerified    bool   `json:"email_verified"`
	TelegramVerified bool   `json:"telegram_verified"`
	MatrixVerified   bool   `json:"matrix_verified"`
	Disabled         bool   `json:"disabled"`
	HasPassword      bool   `json:"has_password"`
	TOTPEnabled      bool   `json:"totp_enabled"`
	UserMetadata     string `json:"user_metadata,omitempty"`
	CreatedAt        string `json:"created_at"`
}

// DisplayOrEmail returns the user's display name, or the local part of the email if unset.
func (u User) DisplayOrEmail() string {
	if u.DisplayName != "" {
		return u.DisplayName
	}
	if idx := strings.Index(u.Email, "@"); idx > 0 {
		return u.Email[:idx]
	}
	return u.Email
}

type UserUpdateRequest struct {
	Email            string `json:"email"`
	DisplayName      string `json:"display_name"`
	Role             string `json:"role"`
	Description      string `json:"description"`
	Telegram         string `json:"telegram"`
	Matrix           string `json:"matrix"`
	Mastodon         string `json:"mastodon"`
	Website          string `json:"website"`
	EmailVerified    *bool  `json:"email_verified"`
	TelegramVerified *bool  `json:"telegram_verified"`
	MatrixVerified   *bool  `json:"matrix_verified"`
	Disabled         *bool  `json:"disabled"`
}

// passwordBytes returns the bcrypt input for password.
func passwordBytes(password string) []byte {
	h := sha256.Sum256([]byte(password)) //nolint:gosec
	return h[:]
}

// hashPassword hashes password with the configured KDF (argon2id by
// default, or pbkdf2 for FIPS 140 environments — see config.go's
// PasswordKDF and #802).
func hashPassword(password string) (string, error) {
	if password == "" {
		return "", nil
	}
	if passwordKDF() == "pbkdf2" {
		return hashPBKDF2(password)
	}
	return hashArgon2id(password)
}

// checkPassword verifies password against stored hash, which may be in any
// format ever produced by hashPassword (argon2id, pbkdf2) or the legacy
// bcrypt format it replaced. migrate reports whether stored should be
// replaced with hashPassword(password) — either because it's in a deprecated
// format (bcrypt) or because it doesn't match the currently configured KDF.
// Unsalted SHA-256 hashes are no longer accepted: none remained on any
// instance when the branch was removed (code-scanning alert #88).
func checkPassword(password, stored string) (ok, migrate bool) {
	if stored == "" {
		return false, false
	}
	switch {
	case strings.HasPrefix(stored, "$argon2id$"):
		if checkArgon2id(password, stored) {
			return true, passwordKDF() != "argon2id"
		}
		return false, false
	case strings.HasPrefix(stored, "$pbkdf2-sha256$"):
		if checkPBKDF2(password, stored) {
			return true, passwordKDF() != "pbkdf2"
		}
		return false, false
	case strings.HasPrefix(stored, "$2"):
		if bcrypt.CompareHashAndPassword([]byte(stored), passwordBytes(password)) == nil {
			return true, true
		}
		if bcrypt.CompareHashAndPassword([]byte(stored), []byte(password)) == nil {
			return true, true
		}
		return false, false
	default:
		return false, false
	}
}

// validateRole checks if the role is valid
func validateRole(role string) bool {
	return role == RoleAdmin || role == RoleUser || role == RolePublisher
}

const userSelectCols = "id, COALESCE(email,''), COALESCE(display_name,''), role, COALESCE(description,''), COALESCE(telegram,''), COALESCE(telegram_chat_id,''), COALESCE(matrix,''), COALESCE(mastodon,''), COALESCE(website,''), COALESCE(email_verified,0), COALESCE(telegram_verified,0), COALESCE(matrix_verified,0), COALESCE(disabled,0), CASE WHEN password_hash != '' AND password_hash IS NOT NULL THEN 1 ELSE 0 END, CASE WHEN totp_secret IS NOT NULL AND totp_secret != '' THEN 1 ELSE 0 END, COALESCE(user_metadata,''), created_at"

type userScanner interface{ Scan(...any) error }

func scanUser(s userScanner) (User, error) {
	var u User
	var emailVer, telegramVer, matrixVer, disabled, hasPw, totpEnabled int
	if err := s.Scan(&u.ID, &u.Email, &u.DisplayName, &u.Role, &u.Description, &u.Telegram, &u.TelegramChatID, &u.Matrix, &u.Mastodon, &u.Website, &emailVer, &telegramVer, &matrixVer, &disabled, &hasPw, &totpEnabled, &u.UserMetadata, &u.CreatedAt); err != nil {
		return User{}, err
	}
	u.HasPassword = hasPw != 0
	u.TOTPEnabled = totpEnabled != 0
	u.EmailVerified = emailVer == 1
	u.TelegramVerified = telegramVer == 1
	u.MatrixVerified = matrixVer == 1
	u.Disabled = disabled == 1
	return u, nil
}

// publicUser strips PII fields that only the user themselves (or, for the
// list endpoint, no one but the user) should see. Only id, display_name,
// role, description, website, and created_at survive.
func publicUser(u User) User {
	return User{
		ID:          u.ID,
		DisplayName: u.DisplayName,
		Role:        u.Role,
		Description: u.Description,
		Website:     u.Website,
		CreatedAt:   u.CreatedAt,
	}
}

// listUser strips the subset of PII that must never appear in the bulk
// listing endpoint, even to admins. Full PII remains available via
// getUser when the caller is requesting their own record.
func listUser(u User) User {
	u.Email = ""
	u.Telegram = ""
	u.TelegramChatID = ""
	u.Matrix = ""
	return u
}

func getUserByID(id int) (User, error) {
	return scanUser(db.QueryRow("SELECT "+userSelectCols+" FROM users WHERE id=?", id))
}

func getUserByEmail(email string) (User, error) {
	return scanUser(db.QueryRow("SELECT "+userSelectCols+" FROM users WHERE email=?", email))
}

// resolveDisplayName returns callerID's display name (falling back to the
// email local-part, then the numeric ID) for "last updated by" attribution
// on events/locations/organizations/musicians/instructors.
func resolveDisplayName(callerID int) string {
	return resolveDisplayNameQ(db, callerID)
}

// resolveDisplayNameQ is resolveDisplayName through q, so callers inside a
// transaction (insertEvent) read on the same connection.
func resolveDisplayNameQ(q querier, callerID int) string {
	var name string
	if err := q.QueryRow(
		"SELECT COALESCE(NULLIF(display_name,''), SUBSTR(email,1,INSTR(email,'@')-1)) FROM users WHERE id = ?", callerID,
	).Scan(&name); err != nil || name == "" {
		return strconv.Itoa(callerID)
	}
	return name
}

// isDisplayNameTaken reports whether another user already holds name
// (case-insensitively). excludeID is the current user's ID for updates; pass 0
// for new insertions (no user has id=0 in an AUTOINCREMENT table).
func isDisplayNameTaken(name string, excludeID int64) bool {
	if name == "" {
		return false
	}
	var count int
	db.QueryRow(
		"SELECT COUNT(*) FROM users WHERE display_name=? COLLATE NOCASE AND id!=?",
		name, excludeID,
	).Scan(&count)
	return count > 0
}

// GET /api/v1/users - List all users (admin only; PII stripped even for admins)
func getUsers(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	_, callerRole := callerFromRequest(r)
	if callerRole != RoleAdmin {
		writeError(w, "Forbidden: admin only", http.StatusForbidden)
		return
	}

	query := "SELECT " + userSelectCols + " FROM users"
	var args []any
	writeTotalCountHeader(w, query, args)
	applyListPagination(r, "id ASC", &query, &args)

	rows, err := db.Query(query, args...)
	if err != nil {
		logging.Errorf("getUsers: db query: %v", err)
		writeError(w, "internal error", http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	users := []User{}
	for rows.Next() {
		user, err := scanUser(rows)
		if err != nil {
			logging.Errorf("getUsers: scan: %v", err)
			writeError(w, "internal error", http.StatusInternalServerError)
			return
		}
		users = append(users, listUser(user))
	}

	json.NewEncoder(w).Encode(users)
}

// GET /api/v1/users/{id} - Get a specific user. Callers requesting their own
// record get full PII; everyone else gets only the public subset.
func getUser(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	targetID, ok := requireIntPathValue(w, r, "id", "Invalid user ID")
	if !ok {
		return
	}
	user, err := scanUser(db.QueryRow("SELECT "+userSelectCols+" FROM users WHERE id = ?", targetID))
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, "User not found", http.StatusNotFound)
		return
	}
	if err != nil {
		logging.Errorf("getUser: scan: %v", err)
		writeError(w, "internal error", http.StatusInternalServerError)
		return
	}
	if callerID, _ := callerFromRequest(r); callerID != targetID {
		user = publicUser(user)
	}
	json.NewEncoder(w).Encode(user)
}

// GET /api/v1/users/{id}/organizations - IDs of organizations the user belongs to
func getUserOrganizations(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	targetID, ok := requireIntPathValue(w, r, "id", "Invalid user ID")
	if !ok {
		return
	}

	requesterID, requesterRole := callerFromRequest(r)
	if requesterRole != RoleAdmin && requesterID != targetID {
		writeError(w, "Forbidden: only the user or an admin may view this", http.StatusForbidden)
		return
	}

	orgSet := userOrgSet(targetID)
	ids := slices.Collect(maps.Keys(orgSet))
	sort.Ints(ids)
	json.NewEncoder(w).Encode(map[string][]int{"organization_ids": ids})
}

// PUT /api/v1/users/{id} - Update user
func updateUser(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	id := r.PathValue("id")
	targetID, err := strconv.Atoi(id)
	if err != nil {
		writeError(w, "Invalid user ID", http.StatusBadRequest)
		return
	}

	requesterID, requesterRole := callerFromRequest(r)

	var req UserUpdateRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}

	if req.Role != "" && !validateRole(req.Role) {
		writeError(w, "Invalid role. Allowed values: admin, user, publisher", http.StatusBadRequest)
		return
	}

	if requesterRole != RoleAdmin && requesterID != targetID {
		writeError(w, "Forbidden: only the user or an admin may update this account", http.StatusForbidden)
		return
	}

	if req.Role != "" && requesterRole != RoleAdmin {
		writeError(w, "Forbidden: only admin may change role", http.StatusForbidden)
		return
	}

	user, err := scanUser(db.QueryRow("SELECT "+userSelectCols+" FROM users WHERE id = ?", id))
	if !rowOr404(w, err, "User not found") {
		return
	}
	wasDisabled := user.Disabled

	// Publishers are locked to their initial organisation — org reassignment is blocked.
	if user.Role == RolePublisher && req.Role != "" && req.Role != RolePublisher {
		writeError(w, "Publisher accounts cannot change role", http.StatusBadRequest)
		return
	}

	if req.Email != "" && req.Email != user.Email {
		// Only self-service email changes go through the API; an admin
		// changing someone else's email is not exposed here (#613).
		if requesterID != targetID {
			writeError(w, "Forbidden: only the account owner may change their email", http.StatusForbidden)
			return
		}
		if !isValidEmail(req.Email) {
			writeError(w, "invalid email address", http.StatusUnprocessableEntity)
			return
		}
		if err := validateEmailDomain(r.Context(), req.Email); err != nil {
			writeError(w, err.Error(), http.StatusUnprocessableEntity)
			return
		}
		user.Email = req.Email
		user.EmailVerified = false
	}
	if req.DisplayName != "" {
		if req.DisplayName != user.DisplayName && isDisplayNameTaken(req.DisplayName, int64(targetID)) {
			writeError(w, "Display name is already taken", http.StatusConflict)
			return
		}
		user.DisplayName = req.DisplayName
	}
	if req.Role != "" {
		user.Role = req.Role
	}
	if req.Description != "" {
		user.Description = req.Description
	}
	if req.Telegram != "" && req.Telegram != user.Telegram {
		user.Telegram = req.Telegram
		user.TelegramVerified = false
		user.TelegramChatID = ""
	}
	if req.Matrix != "" && req.Matrix != user.Matrix {
		if !isValidMatrixID(req.Matrix) {
			writeError(w, "Invalid Matrix ID: must be @localpart:server", http.StatusBadRequest)
			return
		}
		user.Matrix = req.Matrix
		user.MatrixVerified = false
	}
	if req.Mastodon != "" {
		user.Mastodon = req.Mastodon
	}
	if req.Website != "" {
		if !checkWebsite(w, "website", &req.Website) {
			return
		}
		user.Website = req.Website
	}
	if req.EmailVerified != nil {
		if requesterRole != RoleAdmin {
			writeError(w, "Forbidden: only admin may change verification flags", http.StatusForbidden)
			return
		}
		user.EmailVerified = *req.EmailVerified
	}
	if req.TelegramVerified != nil {
		if requesterRole != RoleAdmin {
			writeError(w, "Forbidden: only admin may change verification flags", http.StatusForbidden)
			return
		}
		user.TelegramVerified = *req.TelegramVerified
	}
	if req.MatrixVerified != nil {
		if requesterRole != RoleAdmin {
			writeError(w, "Forbidden: only admin may change verification flags", http.StatusForbidden)
			return
		}
		user.MatrixVerified = *req.MatrixVerified
	}
	if req.Disabled != nil {
		if requesterRole != RoleAdmin {
			writeError(w, "Forbidden: only admin may change disabled flag", http.StatusForbidden)
			return
		}
		user.Disabled = *req.Disabled
	}

	_, err = db.Exec(
		"UPDATE users SET email=?, display_name=?, role=?, description=?, telegram=?, telegram_chat_id=?, matrix=?, mastodon=?, website=?, email_verified=?, telegram_verified=?, matrix_verified=?, disabled=? WHERE id=?",
		user.Email, user.DisplayName, user.Role, user.Description, user.Telegram, user.TelegramChatID, user.Matrix, user.Mastodon, user.Website, user.EmailVerified, user.TelegramVerified, user.MatrixVerified, user.Disabled, id,
	)
	if err != nil {
		writeError(w, "Failed to update user", http.StatusInternalServerError)
		return
	}
	// Evict cached credentials immediately so a role change or disable takes
	// effect on the next request instead of lingering for credCacheTTL.
	credentials.pruneByUserID(targetID)

	// Safety net for a disabled->enabled transition made here (the generic
	// admin toggle, e.g. from /admin/users) rather than through
	// approveRegHandler's dedicated /admin/registrations approve action: a
	// join_org registrant's pending_registrations row carries the org they
	// asked to join, but only approveRegHandler ever reads it — enabling the
	// account any other way left the user active with no org membership at
	// all, and the stale pending_registrations row lingering forever. Finish
	// the same join_org work here too so "enable this user" always leaves a
	// consistent result regardless of which admin screen did it. new_org
	// registrations are deliberately left alone — auto-creating an
	// organisation as a side effect of an unrelated toggle is a bigger,
	// less predictable change than joining one that already exists and
	// that the registrant explicitly chose.
	if wasDisabled && req.Disabled != nil && !*req.Disabled {
		var pendingID, orgID int
		var regType string
		err := db.QueryRow(
			"SELECT id, reg_type, org_id FROM pending_registrations WHERE user_id=? AND reg_type='join_org'", targetID,
		).Scan(&pendingID, &regType, &orgID)
		if err == nil {
			db.Exec("INSERT OR IGNORE INTO organization_members (organization_id, user_id) VALUES (?,?)", orgID, targetID)
			db.Exec("DELETE FROM pending_registrations WHERE id=?", pendingID)
		}
	}

	json.NewEncoder(w).Encode(user)
}

// GET /api/v1/me - Full profile for the authenticated user, plus token expiry.
func getMe(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	callerID, _ := callerFromRequest(r)
	if callerID == 0 {
		writeError(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	user, err := getUserByID(callerID)
	if err != nil {
		logging.Errorf("getMe: %v", err)
		writeError(w, "internal error", http.StatusInternalServerError)
		return
	}
	// Look up token expiry so callers can re-issue session cookies with the right TTL.
	var rawExpiry string
	if parts := strings.SplitN(r.Header.Get("Authorization"), " ", 2); len(parts) == 2 {
		db.QueryRow("SELECT expires_at FROM tokens WHERE token = ?", sha256Hex(parts[1])).Scan(&rawExpiry)
	}
	type meResponse struct {
		User
		TokenExpiresAt string `json:"token_expires_at,omitempty"`
	}
	json.NewEncoder(w).Encode(meResponse{User: user, TokenExpiresAt: epochStrToRFC3339(rawExpiry)})
}

// GET /api/v1/me/stats - Event counts for the authenticated user.
func getMeStats(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	callerID, _ := callerFromRequest(r)
	var created, lastEdited int
	db.QueryRow("SELECT COUNT(*) FROM events WHERE created_by_id = ?", callerID).Scan(&created)
	db.QueryRow("SELECT COUNT(*) FROM events WHERE changed_by_id = ?", callerID).Scan(&lastEdited)
	json.NewEncoder(w).Encode(map[string]int{
		"events_created":     created,
		"events_last_edited": lastEdited,
	})
}

// GET /api/v1/me/export - Art. 15/20 self-service data export (#1479): every
// row across every table with a foreign key to users(id), including the
// caller's own account row. See internal/userexport for what's covered and
// what's redacted.
func getMeExport(w http.ResponseWriter, r *http.Request) {
	callerID, _ := callerFromRequest(r)
	if callerID == 0 {
		writeError(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	data, err := userexport.Export(db, int64(callerID))
	if err != nil {
		logging.Errorf("getMeExport: %v", err)
		writeError(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(data)
}

// DELETE /api/v1/users/me - Self-deletion by the authenticated user.
func deleteOwnAccount(w http.ResponseWriter, r *http.Request) {
	callerID, _ := callerFromRequest(r)
	if callerID == 0 {
		writeError(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	var role string
	if err := db.QueryRow("SELECT role FROM users WHERE id=?", callerID).Scan(&role); err != nil {
		writeError(w, "User not found", http.StatusNotFound)
		return
	}
	if role == RoleAdmin {
		writeError(w, "Admin accounts cannot be self-deleted", http.StatusForbidden)
		return
	}
	deleteUserByID(db, callerID)
	w.WriteHeader(http.StatusNoContent)
}

// POST /api/v1/pending-invites/{id}/resend — admin; generates a fresh invite for an existing preset_email invite.
func resendInvite(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r.Header.Get("X-User-Role"), RoleAdmin) {
		return
	}
	callerID, _ := callerFromRequest(r)
	id, ok := requireIntPathValue(w, r, "id", "invalid id")
	if !ok {
		return
	}

	var presetEmail, roleVal string
	var orgID sql.NullInt64
	if err := db.QueryRow(
		"SELECT preset_email, role, org_id FROM invite_links WHERE id=? AND preset_email IS NOT NULL AND preset_email != '' AND used_at IS NULL",
		id,
	).Scan(&presetEmail, &roleVal, &orgID); errors.Is(err, sql.ErrNoRows) {
		writeError(w, "pending invite not found", http.StatusNotFound)
		return
	} else if err != nil {
		writeError(w, "internal error", http.StatusInternalServerError)
		return
	}

	// Delete the old invite.
	db.Exec("DELETE FROM invite_links WHERE id=?", id)

	// Create a fresh one.
	expiresAtTime := time.Now().UTC().Add(time.Duration(conf().Server.InviteExpiryHours) * time.Hour)
	var orgVal any
	var orgIDPtr *int
	if orgID.Valid {
		orgVal = orgID.Int64
		id := int(orgID.Int64)
		orgIDPtr = &id
	}
	newToken, err := signInviteJWT(roleVal, orgIDPtr, inviteTokenType(roleVal), expiresAtTime)
	if err != nil {
		writeError(w, "failed to generate token", http.StatusInternalServerError)
		return
	}
	if _, err := db.Exec(
		"INSERT INTO invite_links (token, created_by, role, org_id, expires_at, preset_email) VALUES (?,?,?,?,?,?)",
		newToken, callerID, roleVal, orgVal, expiresAtTime.Unix(), presetEmail,
	); err != nil {
		writeError(w, "failed to create invite", http.StatusInternalServerError)
		return
	}

	base := buildBaseURL(r)
	setupURL := base + "/invites/" + newToken
	go notifyUser("", "", false, presetEmail, "Your account setup link has been renewed",
		fmt.Sprintf("A new account setup link has been generated for you.\n\n%s\n\nThe link is valid for %d hours.", setupURL, conf().Server.InviteExpiryHours))

	writeJSON(w, map[string]string{"invite_url": setupURL})
}

// GET /api/v1/pending-invites — admin; lists unused invite_links with preset_email set.
func listPendingInvites(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if !requireRole(w, r.Header.Get("X-User-Role"), RoleAdmin) {
		return
	}
	rows, err := db.Query(
		`SELECT id, token, role, org_id, expires_at, created_at, preset_email
		 FROM invite_links WHERE preset_email IS NOT NULL AND preset_email != '' AND used_at IS NULL
		 ORDER BY created_at DESC`,
	)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	defer rows.Close()

	type pendingInvite struct {
		ID          int    `json:"id"`
		Token       string `json:"token"`
		Role        string `json:"role"`
		OrgID       *int   `json:"org_id,omitempty"`
		ExpiresAt   string `json:"expires_at"`
		CreatedAt   string `json:"created_at"`
		PresetEmail string `json:"preset_email"`
	}
	result := []pendingInvite{}
	for rows.Next() {
		var p pendingInvite
		var orgID sql.NullInt64
		if err := rows.Scan(&p.ID, &p.Token, &p.Role, &orgID, &p.ExpiresAt, &p.CreatedAt, &p.PresetEmail); err != nil {
			writeInternalError(w, err)
			return
		}
		p.ExpiresAt = epochStrToRFC3339(p.ExpiresAt)
		if orgID.Valid {
			id := int(orgID.Int64)
			p.OrgID = &id
		}
		result = append(result, p)
	}
	json.NewEncoder(w).Encode(result)
}

// isPasswordPwned checks whether the given password appears in the HaveIBeenPwned
// breach database using the k-anonymity API (only the first 5 hex chars of the
// SHA-1 hash are sent to the server). Returns true when the password was found.
// On any network/API error it returns false (fail open) so a transient HIBP
// outage never blocks users from changing their password.
func isPasswordPwned(ctx context.Context, password string) bool {
	h := sha1.New() //nolint:gosec // SHA-1 mandated by HIBP k-anonymity API
	h.Write([]byte(password))
	hash := strings.ToUpper(hex.EncodeToString(h.Sum(nil)))
	prefix, suffix := hash[:5], hash[5:]

	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"https://api.pwnedpasswords.com/range/"+prefix, nil)
	if err != nil {
		return false
	}
	req.Header.Set("Add-Padding", "true")

	resp, err := safeClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return false
	}

	for line := range strings.SplitSeq(string(body), "\n") {
		parts := strings.SplitN(strings.TrimSpace(line), ":", 2)
		if len(parts) == 2 && strings.EqualFold(parts[0], suffix) {
			return true
		}
	}
	return false
}

// POST /api/v1/user/password — authenticated user sets or changes their own password.
// If the user already has a password, old_password is required for verification.
func changeOwnPassword(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	userIDStr := r.Header.Get("X-User-ID")
	userID, err := strconv.Atoi(userIDStr)
	if err != nil || userID == 0 {
		writeError(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	var req struct {
		OldPassword string `json:"old_password"`
		NewPassword string `json:"new_password"`
		// TOTPCode (#1888) authorises the change instead of the old password
		// when the account has TOTP enabled.
		TOTPCode string `json:"totp_code"`
		// Lang is the language of the change notification e-mail.
		Lang string `json:"lang"`
		// Remove (#2339) asks to delete the password. An empty new_password
		// without it is a missing field, no longer a silent removal.
		Remove bool `json:"remove"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.NewPassword == "" && !req.Remove {
		writeFieldError(w, "new_password", "required", "new_password is required (set remove to delete the password)", http.StatusBadRequest)
		return
	}
	if req.NewPassword != "" && req.Remove {
		writeError(w, "remove and new_password exclude each other", http.StatusBadRequest)
		return
	}
	var existingHash, email string
	db.QueryRow("SELECT COALESCE(password_hash,''), COALESCE(email,'') FROM users WHERE id=?", userID).Scan(&existingHash, &email)

	// authorisedBy names what allowed the change, for the log (#1888).
	authorisedBy := "first-password"
	if existingHash != "" {
		switch {
		case req.OldPassword != "":
			ok, _ := checkPassword(req.OldPassword, existingHash)
			if !ok {
				writeError(w, "Current password is incorrect", http.StatusUnauthorized)
				return
			}
			authorisedBy = "old-password"
		case req.TOTPCode != "":
			secret := getUserTOTPSecret(userID)
			if secret == "" || !totpCheckAndMark(userID, secret, req.TOTPCode, time.Now()) {
				writeError(w, "Invalid TOTP code", http.StatusUnauthorized)
				return
			}
			authorisedBy = "totp"
		default:
			sessionID, _ := strconv.Atoi(r.Header.Get("X-Session-ID"))
			method, ok := recentNonPasswordLogin(userID, sessionID)
			if !ok {
				writeError(w, "Current password is required", http.StatusBadRequest)
				return
			}
			authorisedBy = "recent-" + method + "-login"
		}
	}

	// remove: true (#2339; an empty new_password before) means "remove my
	// password entirely" (#1096) —
	// allowed only when a passkey or linked OIDC identity remains, so the
	// account is never left with zero login methods. Deliberately not
	// hasOtherLoginMethod here: that helper counts the *current* password as
	// a login method, which is exactly the one about to be cleared.
	if req.Remove {
		var credCount, identCount int
		db.QueryRow("SELECT COUNT(*) FROM webauthn_credentials WHERE user_id=?", userID).Scan(&credCount)
		db.QueryRow("SELECT COUNT(*) FROM user_identities WHERE user_id=?", userID).Scan(&identCount)
		if credCount+identCount == 0 {
			writeError(w, "Cannot remove your password without another login method (passkey or SSO) configured", http.StatusConflict)
			return
		}
		if _, err := db.Exec("UPDATE users SET password_hash='' WHERE id=?", userID); err != nil {
			writeError(w, "Failed to update password", http.StatusInternalServerError)
			return
		}
		logging.Infof("password: user %d removed their password (authorised by %s)", userID, authorisedBy)
		endOtherSessions(r, userID)
		notifyPasswordChanged(email, req.Lang, existingHash != "")
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if err := validatePassword(r.Context(), req.NewPassword); err != nil {
		writePasswordError(w, err, http.StatusBadRequest)
		return
	}

	newHash, err := hashPassword(req.NewPassword)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	if _, err := db.Exec("UPDATE users SET password_hash=? WHERE id=?", newHash, userID); err != nil {
		writeError(w, "Failed to update password", http.StatusInternalServerError)
		return
	}
	logging.Infof("password: user %d set a new password (authorised by %s)", userID, authorisedBy)
	endOtherSessions(r, userID)
	notifyPasswordChanged(email, req.Lang, existingHash != "")
	w.WriteHeader(http.StatusNoContent)
}

// passwordResetWindow is how recent a non-password login must be for its
// session to set a new password without the old one (#1888).
const passwordResetWindow = 15 * time.Minute

// recentNonPasswordLogin reports whether sessionID belongs to userID, was
// started by a magic link, passkey or SSO login, and is at most
// passwordResetWindow old. It returns the login method. A session started by
// password (or one from before tokens.login_method existed) never qualifies:
// its holder is expected to know the password. So does an API key, which
// has no session ID.
func recentNonPasswordLogin(userID, sessionID int) (string, bool) {
	if sessionID == 0 {
		return "", false
	}
	var method string
	err := db.QueryRow(
		`SELECT login_method FROM tokens
		 WHERE id=? AND user_id=? AND login_method IN (?, ?, ?)
		   AND created_at >= datetime('now', ?)
		   AND expires_at > strftime('%s','now')`,
		sessionID, userID, loginMethodMagic, loginMethodPasskey, loginMethodOIDC,
		fmt.Sprintf("-%d seconds", int(passwordResetWindow.Seconds())),
	).Scan(&method)
	if err != nil {
		return "", false
	}
	return method, true
}

// notifyPasswordChanged mails the account's address that its password was
// changed (#1888), so an owner whose live session was misused learns of it.
// Only a change or removal of an existing password is reported, not the
// first one being set. Sent in a goroutine; errors are only logged.
func notifyPasswordChanged(email, lang string, hadPassword bool) {
	if email == "" || !hadPassword {
		return
	}
	subject, body := emailMessage(registerLang(lang), "subject_password_changed", "password_changed")
	// The SMTP config is captured here, not read in the goroutine (see
	// sendEmailWithConfig).
	if conf() == nil {
		return
	}
	smtpCfg := conf().SMTP
	go func() {
		if _, err := sendEmailWithConfig(smtpCfg, email, subject, body, false); err != nil {
			logging.Errorf("password: send change notification: %v", err)
		}
	}()
}
