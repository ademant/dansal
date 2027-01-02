package main

import (
	"bufio"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

type adminRequest struct {
	Cmd      string `json:"cmd"`
	Email    string `json:"email,omitempty"`
	NewEmail string `json:"new_email,omitempty"`
	Password string `json:"password,omitempty"`
	Role     string `json:"role,omitempty"`
	OrgID    int    `json:"org_id,omitempty"`
	// Kind, EntityID and Confirm drive "delete-entity" (#1792).
	Kind     string `json:"kind,omitempty"`
	EntityID int    `json:"entity_id,omitempty"`
	Confirm  bool   `json:"confirm,omitempty"`
	Path     string `json:"path,omitempty"`
	Since    string `json:"since,omitempty"`
	// Mode is full, incremental or cumulative for "backup" (#1765); empty = config.
	Mode           string `json:"mode,omitempty"`
	Passphrase     string `json:"passphrase,omitempty"`
	PassphraseFile bool   `json:"passphrase_file,omitempty"`
	// Paths is the archive chain for "restore", oldest first; StageDir receives
	// config, nginx and systemd files from a chain restore instead of /etc.
	Paths            []string `json:"paths,omitempty"`
	StageDir         string   `json:"stage_dir,omitempty"`
	WipeCredentials  bool     `json:"wipe_credentials,omitempty"`
	SessionID        int      `json:"session_id,omitempty"`
	InviteToken      string   `json:"invite_token,omitempty"`
	Telegram         string   `json:"telegram,omitempty"`
	Matrix           string   `json:"matrix,omitempty"`
	SMTPHost         string   `json:"smtp_host,omitempty"`
	SMTPPort         int      `json:"smtp_port,omitempty"`
	SMTPUsername     string   `json:"smtp_username,omitempty"`
	SMTPFrom         string   `json:"smtp_from,omitempty"`
	SMTPFromName     string   `json:"smtp_from_name,omitempty"`
	SMTPTLS          string   `json:"smtp_tls,omitempty"`
	SMTPTimeoutSecs  int      `json:"smtp_timeout_secs,omitempty"`
	SMTPTo           string   `json:"smtp_to,omitempty"`
	SMTPSendmail     string   `json:"smtp_sendmail,omitempty"`
	TelegramBotToken string   `json:"telegram_bot_token,omitempty"`
	TelegramBotName  string   `json:"telegram_bot_name,omitempty"`
	// TelegramChannel, when set, replaces the instance group settings (#1944).
	TelegramChannel   *telegramChannelSettings `json:"telegram_channel,omitempty"`
	MatrixHomeserver  string                   `json:"matrix_homeserver,omitempty"`
	MatrixAccessToken string                   `json:"matrix_access_token,omitempty"`
	MatrixUsername    string                   `json:"matrix_username,omitempty"`
	MatrixPassword    string                   `json:"matrix_password,omitempty"`
	// #2136: per-event board rooms; nil = unchanged.
	MatrixEventRooms      *bool   `json:"matrix_event_rooms,omitempty"`
	MatrixRoomLockDays    *int    `json:"matrix_room_lock_days,omitempty"`
	MatrixRoomLang        *string `json:"matrix_room_lang,omitempty"`
	HeartbeatIntervalMins int     `json:"heartbeat_interval_mins,omitempty"`
	EventID               int     `json:"event_id,omitempty"`
	Timezone              string  `json:"timezone,omitempty"`
	// #2024: activitypub fetch sources (dansal-web's inbox → API).
	URL           string           `json:"url,omitempty"`
	FetchSourceID int              `json:"fetch_source_id,omitempty"`
	APIngest      *apIngestPayload `json:"ap_ingest,omitempty"`
	// APResult (#2025): outcome of an outbox read, for "ap-source-result".
	APResult *apSourceResult `json:"ap_result,omitempty"`
	// RemoteImage (#2034): a fediverse photo for "remote-image".
	RemoteImage *remoteImagePayload `json:"remote_image,omitempty"`
}

type adminResponse struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
	Data  any    `json:"data,omitempty"`
}

func startAdminSocket(path string) net.Listener {
	if path == "" {
		path = "/var/lib/dansal/dansal.sock"
	}
	os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		logging.Errorf("Admin socket error: %v", err)
		return nil
	}
	if err := os.Chmod(path, 0600); err != nil {
		logging.Errorf("Admin socket chmod error: %v", err)
		ln.Close()
		return nil
	}
	logging.Infof("Admin socket listening on %s", path)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go handleAdminConn(conn)
		}
	}()
	return ln
}

func handleAdminConn(conn net.Conn) {
	defer conn.Close()
	var req adminRequest
	if err := json.NewDecoder(conn).Decode(&req); err != nil {
		json.NewEncoder(conn).Encode(adminResponse{OK: false, Error: "invalid request"})
		return
	}
	json.NewEncoder(conn).Encode(dispatchAdminCmd(req))
}

// mutatingAdminCmds lists admin-socket commands that change state and are
// worth an audit trail. Read-only commands (list-*, *-get, *-test) are noisy
// and lower-value, so they're not logged.
var mutatingAdminCmds = map[string]bool{
	"create-user":              true,
	"delete-user":              true,
	"set-password":             true,
	"set-role":                 true,
	"set-email":                true,
	"add-member":               true,
	"remove-member":            true,
	"vacuum":                   true,
	"backup":                   true,
	"restore":                  true,
	"config-backup":            true,
	"backup-with-credentials":  true,
	"magic-link":               true,
	"invite-admin":             true,
	"revoke-invite":            true,
	"revoke-session":           true,
	"enable-user":              true,
	"disable-user":             true,
	"smtp-set":                 true,
	"smtp-set-password":        true,
	"telegram-set":             true,
	"matrix-set":               true,
	"matrix-login":             true,
	"heartbeat-set":            true,
	"timezone-set":             true,
	"fetch-all":                true,
	"prune-images":             true,
	"mail-bounces":             true,
	"delete-event":             true,
	"delete-entity":            true,
	"delete-all-events":        true,
	"import-locations-geojson": true,
	"ap-source-ensure":         true,
}

// adminAuditTarget returns a short, identifying description of req for audit
// logging. It must never include secrets (passwords, tokens, access tokens).
func adminAuditTarget(req adminRequest) string {
	switch req.Cmd {
	case "create-user", "delete-user", "set-password", "set-role", "enable-user", "disable-user", "magic-link", "invite-admin":
		return "email=" + req.Email
	case "set-email":
		return "email=" + req.Email + " new_email=" + req.NewEmail
	case "add-member", "remove-member":
		return fmt.Sprintf("org_id=%d email=%s", req.OrgID, req.Email)
	case "backup", "config-backup", "backup-with-credentials":
		return "path=" + req.Path + " mode=" + req.Mode
	case "restore":
		return fmt.Sprintf("path=%s wipe_credentials=%v", req.Path, req.WipeCredentials)
	case "revoke-invite":
		return "invite_token=" + req.InviteToken
	case "revoke-session":
		return fmt.Sprintf("session_id=%d", req.SessionID)
	case "smtp-set", "smtp-set-password":
		return "smtp_host=" + req.SMTPHost
	case "telegram-set":
		if c := req.TelegramChannel; c != nil {
			return fmt.Sprintf("telegram_bot_name=%s channel_chat_id=%s channel_lang=%s channel_enabled=%v", req.TelegramBotName, c.ChatID, c.Lang, c.Enabled)
		}
		return "telegram_bot_name=" + req.TelegramBotName
	case "matrix-set", "matrix-login":
		return fmt.Sprintf("matrix_homeserver=%s matrix_username=%s", req.MatrixHomeserver, req.MatrixUsername)
	case "heartbeat-set":
		return fmt.Sprintf("interval_mins=%d", req.HeartbeatIntervalMins)
	case "timezone-set":
		return "timezone=" + req.Timezone
	case "delete-event":
		return fmt.Sprintf("event_id=%d", req.EventID)
	case "ap-source-ensure":
		return fmt.Sprintf("url=%s org_id=%d", req.URL, req.OrgID)
	case "delete-entity":
		return fmt.Sprintf("kind=%s id=%d confirm=%t", req.Kind, req.EntityID, req.Confirm)
	default:
		return "-"
	}
}

func dispatchAdminCmd(req adminRequest) adminResponse {
	resp := dispatchAdminCmdInner(req)
	if mutatingAdminCmds[req.Cmd] {
		outcome := "ok"
		if !resp.OK {
			outcome = "error: " + resp.Error
		}
		logging.Infof("admin-audit: cmd=%s target=%s result=%s", req.Cmd, adminAuditTarget(req), outcome)
	}
	return resp
}

func dispatchAdminCmdInner(req adminRequest) adminResponse {
	switch req.Cmd {
	case "list-users":
		return adminListUsers()
	case "create-user":
		return adminCreateUser(req)
	case "delete-user":
		return adminDeleteUser(req)
	case "delete-entity":
		return adminDeleteEntity(req)
	case "set-password":
		return adminSetPassword(req)
	case "set-role":
		return adminSetRole(req)
	case "set-email":
		return adminSetEmail(req)
	case "list-orgs":
		return adminListOrgs()
	case "list-members":
		return adminListMembers(req)
	case "add-member":
		return adminAddMember(req)
	case "remove-member":
		return adminRemoveMember(req)
	case "vacuum":
		return adminVacuum()
	case "backup":
		return adminModeBackup(req)
	case "restore":
		return adminRestore(req)
	case "config-backup":
		return adminConfigBackup(req)
	case "backup-with-credentials":
		return adminBackupWithCredentials(req)
	case "list-backups":
		return adminListBackups(req)
	case "magic-link":
		return adminMagicLink(req)
	case "invite-admin":
		return adminCreateAdminInvite(req)
	case "list-invites":
		return adminListInvites(req)
	case "revoke-invite":
		return adminRevokeInvite(req)
	case "list-sessions":
		return adminListSessions(req)
	case "revoke-session":
		return adminRevokeSession(req)
	case "enable-user":
		return adminEnableUser(req)
	case "disable-user":
		return adminDisableUser(req)
	case "smtp-get":
		return adminSMTPGet()
	case "smtp-set":
		return adminSMTPSet(req)
	case "smtp-set-password":
		return adminSMTPSetPassword(req)
	case "smtp-test":
		return adminSMTPTest(req)
	case "telegram-get":
		return adminTelegramGet()
	case "telegram-set":
		return adminTelegramSet(req)
	case "matrix-get":
		return adminMatrixGet()
	case "matrix-set":
		return adminMatrixSet(req)
	case "matrix-login":
		return adminMatrixLogin(req)
	case "telegram-test":
		cs := probeTelegram()
		if !cs.OK {
			return adminResponse{OK: false, Error: cs.Error}
		}
		return adminResponse{OK: true}
	case "matrix-test":
		cs := probeMatrix()
		if !cs.OK {
			return adminResponse{OK: false, Error: cs.Error}
		}
		return adminResponse{OK: true}
	case "heartbeat-get":
		return adminHeartbeatGet()
	case "heartbeat-set":
		return adminHeartbeatSet(req)
	case "timezone-get":
		return adminTimezoneGet()
	case "timezone-set":
		return adminTimezoneSet(req)
	case "fetch-all":
		return adminFetchAll()
	case "prune-images":
		return adminPruneImages()
	case "mail-bounces":
		return adminMailBounces()
	case "delete-event":
		return adminDeleteEvent(req)
	case "delete-all-events":
		return adminDeleteAllEvents(req)
	case "export-locations-geojson":
		return adminExportLocationsGeoJSON(req)
	case "import-locations-geojson":
		return adminImportLocationsGeoJSON(req)
	case "ap-sources": // #2024
		return adminAPSources()
	case "ap-source-ensure":
		return adminAPSourceEnsure(req)
	case "ap-ingest":
		return adminAPIngest(req)
	case "ap-source-result": // #2025
		return adminAPSourceResult(req)
	case "remote-image": // #2034
		return adminRemoteImage(req)
	case "matrix-room": // #2159
		return adminMatrixRoom(req)
	default:
		return adminResponse{OK: false, Error: "unknown command: " + req.Cmd}
	}
}

func adminFetchAll() adminResponse {
	// #2395: last_fetched_at as epoch for the interval check.
	lastFetched := map[int]int64{}
	if lr, err := db.Query("SELECT id, COALESCE(last_fetched_at, 0) FROM fetch_sources"); err == nil {
		for lr.Next() {
			var id int
			var at int64
			if lr.Scan(&id, &at) == nil {
				lastFetched[id] = at
			}
		}
		lr.Close()
	}
	now := time.Now().Unix()
	rows, err := db.Query("SELECT " + fetchSourceCols + " FROM fetch_sources ORDER BY id")
	if err != nil {
		return adminResponse{OK: false, Error: err.Error()}
	}
	defer rows.Close()
	var sources []FetchSource
	for rows.Next() {
		src, err := scanFetchSource(rows)
		if err != nil {
			continue
		}
		// #2395: a source with a longer interval waits its turn; "run now"
		// and bulk fetches don't go through here.
		if !fetchIntervalDue(src.FetchIntervalHours, lastFetched[src.ID], now) {
			logging.Debugf("fetch-all: source_id=%d not due (every %d h)", src.ID, src.FetchIntervalHours)
			continue
		}
		// A one-shot source (jsonld: a single event page, not a
		// subscription, #1376) that already imported successfully once is
		// left out of the periodic refresh entirely — the page will 404
		// once the event has passed, and re-fetching it would just fail
		// forever and inflate consecutive_failures. An admin can still
		// force a re-run via the explicit per-source "run now" action.
		if src.Type == "jsonld" && src.ImportedOnce {
			continue
		}
		// OptOut (#1483, compliance G9): the publisher asked to stop being
		// fetched. Already-imported events and their attribution are left
		// as-is — this only stops future polling.
		if src.OptOut {
			continue
		}
		// #2024: activitypub sources are pushed to, never fetched.
		if skipScheduledFetch(src) {
			continue
		}
		sources = append(sources, src)
	}

	// robots.txt (#1545): a feed robots.txt disallows is never polled
	// automatically, even when an acknowledgement is on record — the
	// acknowledgement only allows manual fetches. Logged as a warning when
	// that changes, at debug level otherwise (#2395).
	kept := sources[:0]
	for _, src := range sources {
		disallowed := robotsDisallowRule(context.Background(), src.URL) != ""
		noteRobotsSkip(src.ID, disallowed)
		if disallowed {
			continue
		}
		kept = append(kept, src)
	}
	sources = kept

	type sourceResult struct {
		ID     int    `json:"id"`
		URL    string `json:"url"`
		Events int    `json:"events"`
		Error  string `json:"error,omitempty"`
	}
	// Fetch every source in parallel — each is an independent outbound HTTP
	// fetch to a different remote feed plus its own parse/import, same as
	// bulkFetchURLsByIDs (the equivalent HTTP-triggered bulk refresh, which
	// already did this). A plain sequential loop here made the CLI's
	// periodic refresh take roughly N times longer than it needs to (#1249).
	// Indexed writes into a pre-sized slice need no mutex — each goroutine
	// owns a distinct index.
	// #2395: sources on one host run one after another (two large feeds of
	// one site fetched at the same moment caused most of the timeouts);
	// different hosts still run in parallel.
	results := make([]sourceResult, len(sources))
	byHost := map[string][]int{}
	var hosts []string
	for i, src := range sources {
		h := hostOf(src.URL)
		if _, ok := byHost[h]; !ok {
			hosts = append(hosts, h)
		}
		byHost[h] = append(byHost[h], i)
	}
	var wg sync.WaitGroup
	ctx := context.Background()
	for _, h := range hosts {
		wg.Go(func() {
			for _, i := range byHost[h] {
				src := sources[i]
				events, _, fetchErr := importFromSource(ctx, src)
				r := sourceResult{ID: src.ID, URL: src.URL}
				if fetchErr != nil {
					r.Error = fetchErr.Error()
					recordFetchResult(src, 0, fetchErr)
					logging.Errorf("fetch-all: source_id=%d url=%q type=%s result=error err=%v", src.ID, src.URL, src.Type, fetchErr)
				} else {
					r.Events = len(events)
					recordFetchResult(src, len(events), nil)
					logging.Infof("fetch-all: source_id=%d url=%q type=%s result=ok events=%d", src.ID, src.URL, src.Type, len(events))
				}
				results[i] = r
			}
		})
	}
	wg.Wait()
	return adminResponse{OK: true, Data: results}
}

func adminListUsers() adminResponse {
	rows, err := db.Query("SELECT id, COALESCE(email,''), COALESCE(display_name,''), role, COALESCE(disabled,0), created_at FROM users ORDER BY id")
	if err != nil {
		return adminResponse{OK: false, Error: err.Error()}
	}
	defer rows.Close()
	users := []User{}
	for rows.Next() {
		var u User
		var disabled int
		if err := rows.Scan(&u.ID, &u.Email, &u.DisplayName, &u.Role, &disabled, &u.CreatedAt); err != nil {
			return adminResponse{OK: false, Error: err.Error()}
		}
		u.Disabled = disabled == 1
		users = append(users, u)
	}
	return adminResponse{OK: true, Data: users}
}

func adminListInvites(req adminRequest) adminResponse {
	var rows *sql.Rows
	var err error
	if req.Email == "" {
		rows, err = db.Query(
			"SELECT " + inviteLinkCols + " FROM invite_links ORDER BY created_at DESC",
		)
	} else {
		u, lookupErr := getUserByEmail(req.Email)
		if lookupErr != nil {
			return adminResponse{OK: false, Error: "user not found"}
		}
		rows, err = db.Query(
			"SELECT "+inviteLinkCols+" FROM invite_links WHERE created_by=? ORDER BY created_at DESC",
			u.ID,
		)
	}
	if err != nil {
		return adminResponse{OK: false, Error: err.Error()}
	}
	defer rows.Close()
	links := []InviteLink{}
	for rows.Next() {
		l, err := scanInvite(rows)
		if err != nil {
			return adminResponse{OK: false, Error: err.Error()}
		}
		links = append(links, l)
	}
	return adminResponse{OK: true, Data: links}
}

func adminRevokeInvite(req adminRequest) adminResponse {
	if req.InviteToken == "" {
		return adminResponse{OK: false, Error: "invite_token is required"}
	}
	var usedAt string
	if err := db.QueryRow("SELECT COALESCE(used_at,'') FROM invite_links WHERE token=?", req.InviteToken).Scan(&usedAt); err != nil {
		return adminResponse{OK: false, Error: "invite link not found"}
	}
	if usedAt != "" {
		return adminResponse{OK: false, Error: "invite link has already been used"}
	}
	db.Exec("DELETE FROM invite_links WHERE token=?", req.InviteToken)
	return adminResponse{OK: true}
}

func adminMagicLink(req adminRequest) adminResponse {
	if req.Email == "" {
		return adminResponse{OK: false, Error: "email is required"}
	}
	u, err := getUserByEmail(req.Email)
	if err != nil {
		return adminResponse{OK: false, Error: "user not found"}
	}
	userID := u.ID
	token, _, err := createMagicToken(userID)
	if err != nil {
		return adminResponse{OK: false, Error: "failed to create token: " + err.Error()}
	}
	url := publicBaseURL() + "/login/magic/" + token
	return adminResponse{OK: true, Data: map[string]string{"url": url}}
}

// adminCreateAdminInvite creates an invite link with role=admin. Only
// reachable via the local admin socket (dansal_admin CLI / dansal_webmin),
// never via the public HTTP API — see createInvite, which always forces
// role=user. req.Email identifies the existing admin user the invite is
// attributed to (the invite_links.created_by FK requires a real user id);
// it is not the invitee's email, since the invitee doesn't exist yet.
func adminCreateAdminInvite(req adminRequest) adminResponse {
	if req.Email == "" {
		return adminResponse{OK: false, Error: "email is required (existing admin to attribute the invite to)"}
	}
	u, err := getUserByEmail(req.Email)
	if err != nil {
		return adminResponse{OK: false, Error: "user not found"}
	}
	if u.Role != RoleAdmin {
		return adminResponse{OK: false, Error: "user is not an admin"}
	}
	var orgID *int
	if req.OrgID != 0 {
		orgID = &req.OrgID
	}
	link, err := createInviteRecord(u.ID, RoleAdmin, "link", orgID)
	if err != nil {
		return adminResponse{OK: false, Error: "failed to create invite: " + err.Error()}
	}
	base := conf().Server.BaseURL
	if base == "" {
		base = fmt.Sprintf("http://localhost%s", getPort())
	}
	url := base + "/invites/" + link.Token
	return adminResponse{OK: true, Data: map[string]string{"url": url, "expires_at": link.ExpiresAt}}
}

func adminListSessions(req adminRequest) adminResponse {
	if req.Email == "" {
		return adminResponse{OK: false, Error: "email is required"}
	}
	u, err := getUserByEmail(req.Email)
	if err != nil {
		return adminResponse{OK: false, Error: "user not found"}
	}
	userID := u.ID
	rows, err := db.Query(`
		SELECT id,
		       COALESCE(user_agent,''),
		       COALESCE(ip,''),
		       CASE WHEN fingerprint IS NOT NULL AND fingerprint != '' THEN 1 ELSE 0 END,
		       created_at,
		       COALESCE(last_seen_at,''),
		       expires_at
		FROM tokens WHERE user_id=?
		ORDER BY COALESCE(last_seen_at, created_at) DESC`, userID)
	if err != nil {
		return adminResponse{OK: false, Error: err.Error()}
	}
	defer rows.Close()
	sessions := []Session{}
	for rows.Next() {
		var s Session
		var hasFP int
		if err := rows.Scan(&s.ID, &s.UserAgent, &s.IP, &hasFP, &s.CreatedAt, &s.LastSeenAt, &s.ExpiresAt); err != nil {
			return adminResponse{OK: false, Error: err.Error()}
		}
		s.LastSeenAt = epochStrToRFC3339(s.LastSeenAt)
		s.ExpiresAt = epochStrToRFC3339(s.ExpiresAt)
		s.Fingerprint = hasFP == 1
		sessions = append(sessions, s)
	}
	return adminResponse{OK: true, Data: sessions}
}

func adminRevokeSession(req adminRequest) adminResponse {
	if req.SessionID == 0 {
		return adminResponse{OK: false, Error: "session_id is required"}
	}
	if err := db.QueryRow("SELECT id FROM tokens WHERE id=?", req.SessionID).Scan(new(int)); err != nil {
		return adminResponse{OK: false, Error: "session not found"}
	}
	db.Exec("DELETE FROM tokens WHERE id=?", req.SessionID)
	// tokens.token is hashed at rest — invalidate(hashedToken) never matched
	// the raw-keyed cred cache, leaving the revoked session usable for up to
	// credCacheTTL. invalidateByTokenID prunes by the row id instead (#1004).
	credentials.invalidateByTokenID(req.SessionID)
	return adminResponse{OK: true}
}

func adminEnableUser(req adminRequest) adminResponse {
	if req.Email == "" {
		return adminResponse{OK: false, Error: "email is required"}
	}
	result, err := db.Exec(
		"UPDATE users SET disabled=0, failed_login_count=0, failed_login_since=NULL, locked_until=NULL WHERE email=?",
		req.Email,
	)
	if err != nil {
		return adminResponse{OK: false, Error: err.Error()}
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return adminResponse{OK: false, Error: "user not found"}
	}
	return adminResponse{OK: true}
}

func adminDisableUser(req adminRequest) adminResponse {
	if req.Email == "" {
		return adminResponse{OK: false, Error: "email is required"}
	}
	var userID int
	var role string
	if err := db.QueryRow("SELECT id, role FROM users WHERE email=?", req.Email).Scan(&userID, &role); err != nil {
		return adminResponse{OK: false, Error: "user not found"}
	}
	if role == RoleAdmin {
		return adminResponse{OK: false, Error: "cannot disable admin users"}
	}
	db.Exec("UPDATE users SET disabled=1 WHERE id=?", userID)
	credentials.pruneByUserID(userID)
	db.Exec("DELETE FROM tokens WHERE user_id=?", userID)
	return adminResponse{OK: true}
}

func adminCreateUser(req adminRequest) adminResponse {
	if req.Email == "" {
		return adminResponse{OK: false, Error: "email is required"}
	}
	role := req.Role
	if role == "" {
		role = RoleUser
	}
	if !validateRole(role) {
		return adminResponse{OK: false, Error: "invalid role: use admin, user, or publisher"}
	}
	if req.Password != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := validatePassword(ctx, req.Password); err != nil {
			return adminResponse{OK: false, Error: err.Error()}
		}
	}
	passwordHash, err := hashPassword(req.Password)
	if err != nil {
		return adminResponse{OK: false, Error: "internal error"}
	}
	result, err := db.Exec(
		"INSERT INTO users (email, password_hash, role, telegram, matrix) VALUES (?, ?, ?, ?, ?)",
		req.Email, passwordHash, role, req.Telegram, req.Matrix,
	)
	if err != nil {
		return adminResponse{OK: false, Error: "email already exists"}
	}
	id, _ := result.LastInsertId()
	return adminResponse{OK: true, Data: User{ID: int(id), Email: req.Email, Role: role, Telegram: req.Telegram, Matrix: req.Matrix}}
}

func adminDeleteUser(req adminRequest) adminResponse {
	if req.Email == "" {
		return adminResponse{OK: false, Error: "email is required"}
	}
	var userID int
	var role string
	if err := db.QueryRow("SELECT id, role FROM users WHERE email = ?", req.Email).Scan(&userID, &role); err != nil {
		return adminResponse{OK: false, Error: "user not found"}
	}
	if role == RoleAdmin {
		return adminResponse{OK: false, Error: "cannot delete admin users"}
	}
	if err := deleteUserByID(db, userID); err != nil {
		return adminResponse{OK: false, Error: "failed to delete user: " + err.Error()}
	}
	return adminResponse{OK: true}
}

func adminSetPassword(req adminRequest) adminResponse {
	if req.Email == "" || req.Password == "" {
		return adminResponse{OK: false, Error: "email and password are required"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := validatePassword(ctx, req.Password); err != nil {
		return adminResponse{OK: false, Error: err.Error()}
	}
	passwordHash, err := hashPassword(req.Password)
	if err != nil {
		return adminResponse{OK: false, Error: "internal error"}
	}
	result, err := db.Exec("UPDATE users SET password_hash = ? WHERE email = ?",
		passwordHash, req.Email)
	if err != nil {
		return adminResponse{OK: false, Error: err.Error()}
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return adminResponse{OK: false, Error: "user not found"}
	}
	return adminResponse{OK: true}
}

func adminSetRole(req adminRequest) adminResponse {
	if req.Email == "" || req.Role == "" {
		return adminResponse{OK: false, Error: "email and role are required"}
	}
	if !validateRole(req.Role) {
		return adminResponse{OK: false, Error: "invalid role: use admin, user, or publisher"}
	}
	var userID int
	err := db.QueryRow("UPDATE users SET role = ? WHERE email = ? RETURNING id", req.Role, req.Email).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		return adminResponse{OK: false, Error: "user not found"}
	}
	if err != nil {
		return adminResponse{OK: false, Error: err.Error()}
	}
	// The cached role would otherwise stay in force for up to credCacheTTL (#2384).
	credentials.pruneByUserID(userID)
	return adminResponse{OK: true}
}

func adminSetEmail(req adminRequest) adminResponse {
	if req.Email == "" || req.NewEmail == "" {
		return adminResponse{OK: false, Error: "email and new_email are required"}
	}
	if !isValidEmail(req.NewEmail) {
		return adminResponse{OK: false, Error: "invalid email address"}
	}
	result, err := db.Exec("UPDATE users SET email = ?, email_verified = 0 WHERE email = ?", req.NewEmail, req.Email)
	if err != nil {
		return adminResponse{OK: false, Error: "email already in use"}
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return adminResponse{OK: false, Error: "user not found"}
	}
	return adminResponse{OK: true}
}

func adminListOrgs() adminResponse {
	rows, err := db.Query("SELECT id, name, description, created_at FROM organizations ORDER BY id")
	if err != nil {
		return adminResponse{OK: false, Error: err.Error()}
	}
	defer rows.Close()
	orgs := []Organization{}
	for rows.Next() {
		var o Organization
		if err := rows.Scan(&o.ID, &o.Name, &o.Description, &o.CreatedAt); err != nil {
			return adminResponse{OK: false, Error: err.Error()}
		}
		orgs = append(orgs, o)
	}
	return adminResponse{OK: true, Data: orgs}
}

func adminListMembers(req adminRequest) adminResponse {
	if req.OrgID == 0 {
		return adminResponse{OK: false, Error: "org_id is required"}
	}
	rows, err := db.Query(`
		SELECT om.organization_id, om.user_id, COALESCE(u.email,''), COALESCE(u.display_name,''), om.created_at
		FROM organization_members om
		JOIN users u ON om.user_id = u.id
		WHERE om.organization_id = ?
		ORDER BY om.created_at`, req.OrgID)
	if err != nil {
		return adminResponse{OK: false, Error: err.Error()}
	}
	defer rows.Close()
	members := []OrganizationMember{}
	for rows.Next() {
		var m OrganizationMember
		if err := rows.Scan(&m.OrganizationID, &m.UserID, &m.Email, &m.DisplayName, &m.CreatedAt); err != nil {
			return adminResponse{OK: false, Error: err.Error()}
		}
		members = append(members, m)
	}
	return adminResponse{OK: true, Data: members}
}

func adminAddMember(req adminRequest) adminResponse {
	if req.OrgID == 0 || req.Email == "" {
		return adminResponse{OK: false, Error: "org_id and email are required"}
	}
	userID, err := userIDByEmail(req.Email)
	if err != nil {
		return adminResponse{OK: false, Error: "user not found"}
	}
	if err := addOrgMember(db, req.OrgID, userID); err != nil {
		return adminResponse{OK: false, Error: err.Error()}
	}
	return adminResponse{OK: true}
}

func adminPruneImages() adminResponse {
	imagesDir := conf().Server.ImagesDir
	type pruneResult struct {
		Removed    int   `json:"removed"`
		FreedBytes int64 `json:"freed_bytes"`
	}
	var result pruneResult
	remove := func(path string) {
		info, _ := os.Stat(path)
		if removeErr := os.Remove(path); removeErr == nil {
			if info != nil {
				result.FreedBytes += info.Size()
			}
			result.Removed++
			logging.Debugf("prune-images: removed %s", path)
		}
	}
	err := filepath.WalkDir(imagesDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		// Generated per-event banner overlays (#1082, #1083): "still needed"
		// depends on the event's current series/org-banner fallback tier, not
		// a simple row-exists check, so these are handled separately from the
		// generic .avif path below.
		if name := d.Name(); strings.HasSuffix(name, ".jpg") && strings.HasPrefix(name, "banner-") {
			// Plain-tier files are banner-plain-{id}-{hash}.jpg (#1897): stale
			// once the event's title, date or venue no longer hash to {hash}.
			if rest, ok := strings.CutPrefix(strings.TrimSuffix(name, ".jpg"), "banner-plain-"); ok {
				idPart, hash, found := strings.Cut(rest, "-")
				if id, convErr := strconv.Atoi(idPart); convErr == nil && found && !plainBannerFileValid(id, hash) {
					remove(path)
				}
				return nil
			}
			tier := "series"
			idStr := strings.TrimPrefix(name, "banner-")
			if strings.HasPrefix(idStr, "org-") {
				tier = "org"
				idStr = strings.TrimPrefix(idStr, "org-")
			}
			id, convErr := strconv.Atoi(strings.TrimSuffix(idStr, ".jpg"))
			if convErr != nil {
				return nil
			}
			if !eventBannerFileStillValid(id, tier) {
				remove(path)
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".avif") {
			return nil
		}
		idStr := strings.TrimSuffix(d.Name(), ".avif")
		id, err := strconv.Atoi(idStr)
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(imagesDir, path)
		parts := strings.SplitN(rel, string(filepath.Separator), 2)
		var table, col string
		switch parts[0] {
		case "musicians":
			table, col = "musicians", "id"
		case "orgs":
			table, col = "organizations", "id"
		default:
			table, col = "events", "id"
		}
		var exists int
		db.QueryRow("SELECT COUNT(*) FROM "+table+" WHERE "+col+" = ?", id).Scan(&exists)
		if exists > 0 {
			return nil
		}
		remove(path)
		return nil
	})
	if err != nil {
		return adminResponse{OK: false, Error: err.Error()}
	}
	return adminResponse{OK: true, Data: result}
}

func adminVacuum() adminResponse {
	db.Exec("DELETE FROM pending_registrations WHERE approved=0 AND expires_at < strftime('%s','now')")
	if _, err := db.Exec("VACUUM"); err != nil {
		return adminResponse{OK: false, Error: err.Error()}
	}
	return adminResponse{OK: true}
}

func adminSMTPGet() adminResponse {
	return adminResponse{OK: true, Data: smtpPublicConfig()}
}

func adminSMTPSet(req adminRequest) adminResponse {
	err := updateConf(func(n *Config) error {
		if req.SMTPSendmail != "" {
			// Local MTA mode: store sendmail path, clear SMTP server fields.
			n.SMTP.Sendmail = req.SMTPSendmail
			n.SMTP.Host, n.SMTP.Port, n.SMTP.Username, n.SMTP.TLS = "", 0, "", ""
		} else if req.SMTPHost != "" {
			// Remote SMTP mode: store host, clear sendmail path.
			n.SMTP.Sendmail = ""
			n.SMTP.Host = req.SMTPHost
			n.SMTP.Port = cmp.Or(req.SMTPPort, n.SMTP.Port)
			n.SMTP.Username = cmp.Or(req.SMTPUsername, n.SMTP.Username)
			n.SMTP.TLS = cmp.Or(req.SMTPTLS, n.SMTP.TLS)
			n.SMTP.TimeoutSecs = cmp.Or(req.SMTPTimeoutSecs, n.SMTP.TimeoutSecs)
		}
		n.SMTP.From = cmp.Or(req.SMTPFrom, n.SMTP.From)
		n.SMTP.FromName = cmp.Or(req.SMTPFromName, n.SMTP.FromName)
		return nil
	})
	if err != nil {
		return adminResponse{OK: false, Error: "save config: " + err.Error()}
	}
	return adminResponse{OK: true, Data: smtpPublicConfig()}
}

func adminSMTPSetPassword(req adminRequest) adminResponse {
	if req.Password == "" {
		return adminResponse{OK: false, Error: "password is required"}
	}
	err := updateConf(func(n *Config) (err error) {
		n.SMTP.Password, n.SMTP.PasswordKey, err = smtpObscure(req.Password, n.SMTP.PasswordKey)
		return err
	})
	if err != nil {
		return adminResponse{OK: false, Error: "save password: " + err.Error()}
	}
	return adminResponse{OK: true}
}

func adminSMTPTest(req adminRequest) adminResponse {
	if req.SMTPTo == "" {
		return adminResponse{OK: false, Error: "smtp_to is required"}
	}
	if _, err := SendEmail(req.SMTPTo, "Dansal SMTP Test", "This is a test email sent by Dansal to verify SMTP configuration.", false); err != nil {
		return adminResponse{OK: false, Error: err.Error()}
	}
	return adminResponse{OK: true}
}

func smtpPublicConfig() map[string]any {
	timeout := conf().SMTP.TimeoutSecs
	if timeout == 0 {
		timeout = 30
	}
	return map[string]any{
		"host":         conf().SMTP.Host,
		"port":         conf().SMTP.Port,
		"username":     conf().SMTP.Username,
		"from":         conf().SMTP.From,
		"from_name":    conf().SMTP.FromName,
		"tls":          conf().SMTP.TLS,
		"timeout_secs": timeout,
		"password_set": conf().SMTP.Password != "",
		"sendmail":     conf().SMTP.Sendmail,
	}
}

func adminMailBounces() adminResponse {
	const logPath = "/var/log/mail.log"
	f, err := os.Open(logPath)
	if err != nil {
		return adminResponse{OK: false, Error: "open mail log: " + err.Error()}
	}
	defer f.Close()

	// queueID → messageID (from cleanup lines)
	queueToMsgID := map[string]string{}
	// queueID → bounce reason (from smtp/lmtp lines with status=bounced/expired)
	queueBounced := map[string]string{}

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		// Format: "<timestamp> <host> postfix/SERVICE[PID]: QUEUEID: message"
		_, after, ok := strings.Cut(line, "]: ")
		if !ok {
			continue
		}
		rest := after
		before0, after0, ok0 := strings.Cut(rest, ": ")
		if !ok0 {
			continue
		}
		queueID := before0
		msg := after0

		if after, ok := strings.CutPrefix(msg, "message-id="); ok {
			queueToMsgID[queueID] = strings.TrimSpace(after)
			continue
		}
		if strings.Contains(msg, "status=bounced") || strings.Contains(msg, "status=expired") {
			reason := ""
			if _, after, ok := strings.Cut(msg, " ("); ok {
				reason = after
				if end := strings.LastIndex(reason, ")"); end >= 0 {
					reason = reason[:end]
				}
			}
			queueBounced[queueID] = reason
		}
	}
	if err := scanner.Err(); err != nil {
		return adminResponse{OK: false, Error: "scan mail log: " + err.Error()}
	}

	type bounceResult struct {
		MessageID string `json:"message_id"`
		Reason    string `json:"reason"`
		Marked    bool   `json:"marked"`
	}
	var results []bounceResult
	for queueID, msgID := range queueToMsgID {
		reason, bounced := queueBounced[queueID]
		if !bounced {
			continue
		}
		res, err := db.Exec(
			"UPDATE verification_tokens SET delivery_failed=1 WHERE message_id=? AND delivery_failed=0",
			msgID,
		)
		marked := err == nil
		if marked {
			if n, _ := res.RowsAffected(); n == 0 {
				marked = false
			}
		}
		results = append(results, bounceResult{MessageID: msgID, Reason: reason, Marked: marked})
		if marked {
			logging.Warnf("mail-bounces: marked delivery_failed for message_id=%s", msgID)
		}
	}
	if results == nil {
		results = []bounceResult{}
	}
	return adminResponse{OK: true, Data: results}
}

func adminRemoveMember(req adminRequest) adminResponse {
	if req.OrgID == 0 || req.Email == "" {
		return adminResponse{OK: false, Error: "org_id and email are required"}
	}
	userID, err := userIDByEmail(req.Email)
	if err != nil {
		return adminResponse{OK: false, Error: "user not found"}
	}
	result, err := db.Exec(
		"DELETE FROM organization_members WHERE organization_id = ? AND user_id = ?",
		req.OrgID, userID,
	)
	if err != nil {
		return adminResponse{OK: false, Error: err.Error()}
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return adminResponse{OK: false, Error: "member not found in organization"}
	}
	return adminResponse{OK: true}
}

func adminDeleteEvent(req adminRequest) adminResponse {
	if req.EventID == 0 {
		return adminResponse{OK: false, Error: "event_id is required"}
	}

	// Check if event exists first
	var exists int
	if err := db.QueryRow("SELECT COUNT(*) FROM events WHERE id = ?", req.EventID).Scan(&exists); err != nil {
		return adminResponse{OK: false, Error: err.Error()}
	}
	if exists == 0 {
		return adminResponse{OK: false, Error: "event not found"}
	}

	// Tombstone first (#1933) so the public page answers 410 Gone, as for a
	// delete through the API (hardDeleteEvent).
	insertEntityTombstone("event", req.EventID)
	// Delete the event (cascade will handle related tables)
	result, err := db.Exec("DELETE FROM events WHERE id = ?", req.EventID)
	if err != nil {
		return adminResponse{OK: false, Error: err.Error()}
	}

	if n, _ := result.RowsAffected(); n == 0 {
		return adminResponse{OK: false, Error: "event not found"}
	}

	return adminResponse{OK: true}
}

func adminDeleteAllEvents(req adminRequest) adminResponse {
	// Count events before deletion for reporting
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM events").Scan(&count); err != nil {
		return adminResponse{OK: false, Error: err.Error()}
	}

	if count == 0 {
		return adminResponse{OK: true, Data: map[string]int{"deleted": 0}}
	}

	// Tombstone every id first (#1933) so their public pages answer 410 Gone.
	db.Exec(`INSERT INTO entity_redirects(entity,old_id,new_id,created_at)
		SELECT 'event', id, 0, unixepoch() FROM events WHERE true
		ON CONFLICT(entity,old_id) DO NOTHING`)
	// Delete all events (cascade will handle related tables)
	result, err := db.Exec("DELETE FROM events")
	if err != nil {
		return adminResponse{OK: false, Error: err.Error()}
	}

	// Also clear any organization-event assignments that might remain
	db.Exec("DELETE FROM location_organizations WHERE location_id NOT IN (SELECT id FROM locations)")

	if n, _ := result.RowsAffected(); n > 0 {
		return adminResponse{OK: true, Data: map[string]int{"deleted": int(n)}}
	}

	return adminResponse{OK: true, Data: map[string]int{"deleted": 0}}
}

func adminExportLocationsGeoJSON(req adminRequest) adminResponse {
	// Organisation assignments in one query, read before the locations result
	// set opens. Querying per location inside that loop needed a second pool
	// connection for every row, which is the deadlock in #1736.
	orgsByLocation := map[int][]int{}
	if orgRows, err := db.Query("SELECT location_id, organization_id FROM location_organizations ORDER BY location_id, organization_id"); err == nil {
		for orgRows.Next() {
			var lid, oid int
			if orgRows.Scan(&lid, &oid) == nil {
				orgsByLocation[lid] = append(orgsByLocation[lid], oid)
			}
		}
		orgRows.Close()
	}

	rows, err := db.Query(`SELECT id, location, COALESCE(short_name,''), COALESCE(address,''),
		COALESCE(zipcode,''), COALESCE(town,''), COALESCE(country,''),
		COALESCE(country_code,''), COALESCE(region,''), 
		COALESCE(latitude,0), COALESCE(longitude,0), COALESCE(internetsite,''),
		COALESCE(osm_id,0), COALESCE(osm_type,''), COALESCE(wikidata_id,''),
		COALESCE(mb_place_id,''), COALESCE(geohash,''), COALESCE(notes_md,''),
		COALESCE(parking,''), COALESCE(floor_condition,''), created_at, COALESCE(updated_at,0)
		FROM locations ORDER BY id`)
	if err != nil {
		return adminResponse{OK: false, Error: err.Error()}
	}
	defer rows.Close()

	features := make([]map[string]any, 0)
	for rows.Next() {
		var loc Location
		var latitude, longitude sql.NullFloat64
		var osmID sql.NullInt64
		var updatedAt sql.NullInt64

		if err := rows.Scan(&loc.ID, &loc.Location, &loc.ShortName, &loc.Address,
			&loc.Zipcode, &loc.Town, &loc.Country, &loc.CountryCode, &loc.Region,
			&latitude, &longitude, &loc.Internetsite, &osmID, &loc.OsmType,
			&loc.WikidataID, &loc.MBPlaceID, &loc.Geohash, &loc.NotesMd,
			&loc.Parking, &loc.FloorCondition, &loc.CreatedAt, &updatedAt); err != nil {
			continue
		}

		if latitude.Valid {
			f := float64(latitude.Float64)
			loc.Latitude = &f
		}
		if longitude.Valid {
			f := float64(longitude.Float64)
			loc.Longitude = &f
		}
		if osmID.Valid {
			id := int64(osmID.Int64)
			loc.OsmID = &id
		}
		if updatedAt.Valid {
			loc.UpdatedAt = int64(updatedAt.Int64)
		}

		loc.OrganizationIDs = orgsByLocation[loc.ID]

		features = append(features, locationGeoJSONFeature(loc))
	}

	featureCollection := map[string]any{
		"type":           "FeatureCollection",
		"features":       features,
		"generated_at":   time.Now().Format(time.RFC3339),
		"dansal_version": "1.0",
	}

	return adminResponse{OK: true, Data: featureCollection}
}

func locationGeoJSONFeature(loc Location) map[string]any {
	var geometry any
	if loc.Latitude != nil && loc.Longitude != nil {
		geometry = map[string]any{
			"type":        "Point",
			"coordinates": []float64{*loc.Longitude, *loc.Latitude},
		}
	}

	// Create properties with all fields for deduplication
	properties := map[string]any{
		"id":               loc.ID,
		"name":             loc.Location,
		"short_name":       loc.ShortName,
		"address":          loc.Address,
		"zipcode":          loc.Zipcode,
		"town":             loc.Town,
		"country":          loc.Country,
		"country_code":     loc.CountryCode,
		"region":           loc.Region,
		"internetsite":     loc.Internetsite,
		"osm_id":           loc.OsmID,
		"osm_type":         loc.OsmType,
		"wikidata_id":      loc.WikidataID,
		"mb_place_id":      loc.MBPlaceID,
		"geohash":          loc.Geohash,
		"notes":            loc.NotesMd,
		"parking":          loc.Parking,
		"floor_condition":  loc.FloorCondition,
		"created_at":       loc.CreatedAt,
		"updated_at":       loc.UpdatedAt,
		"organization_ids": loc.OrganizationIDs,
	}

	return map[string]any{
		"type":       "Feature",
		"geometry":   geometry,
		"properties": properties,
	}
}

func adminImportLocationsGeoJSON(req adminRequest) adminResponse {
	if req.Path == "" {
		return adminResponse{OK: false, Error: "path is required"}
	}

	// Read the GeoJSON file
	data, err := os.ReadFile(req.Path)
	if err != nil {
		return adminResponse{OK: false, Error: "read file: " + err.Error()}
	}

	var featureCollection struct {
		Type       string           `json:"type"`
		Features   []map[string]any `json:"features"`
		Properties map[string]any   `json:"properties,omitempty"`
	}

	if err := json.Unmarshal(data, &featureCollection); err != nil {
		return adminResponse{OK: false, Error: "parse GeoJSON: " + err.Error()}
	}

	if featureCollection.Type != "FeatureCollection" {
		return adminResponse{OK: false, Error: "expected GeoJSON FeatureCollection"}
	}

	// Process each feature
	imported := 0
	skipped := 0
	updated := 0

	for _, feature := range featureCollection.Features {
		if feature["type"] != "Feature" {
			continue
		}

		properties, ok := feature["properties"].(map[string]any)
		if !ok {
			continue
		}

		// Extract location data
		loc := Location{
			Location:       getString(properties, "name"),
			ShortName:      getString(properties, "short_name"),
			Address:        getString(properties, "address"),
			Zipcode:        getString(properties, "zipcode"),
			Town:           getString(properties, "town"),
			Country:        getString(properties, "country"),
			CountryCode:    getString(properties, "country_code"),
			Region:         getString(properties, "region"),
			Internetsite:   getString(properties, "internetsite"),
			OsmType:        getString(properties, "osm_type"),
			WikidataID:     getString(properties, "wikidata_id"),
			MBPlaceID:      getString(properties, "mb_place_id"),
			Geohash:        getString(properties, "geohash"),
			NotesMd:        getString(properties, "notes"),
			Parking:        getString(properties, "parking"),
			FloorCondition: getString(properties, "floor_condition"),
			CreatedAt:      getString(properties, "created_at"),
		}

		// Extract numeric/pointer fields
		if osmID := getInt(properties, "osm_id"); osmID != 0 {
			id64 := int64(osmID)
			loc.OsmID = &id64
		}
		if lat := getFloat(properties, "latitude"); lat != 0 {
			loc.Latitude = &lat
		}
		if lon := getFloat(properties, "longitude"); lon != 0 {
			loc.Longitude = &lon
		}
		if updatedAt := getInt64(properties, "updated_at"); updatedAt != 0 {
			loc.UpdatedAt = updatedAt
		}

		// Extract organization IDs
		if orgIDs, ok := properties["organization_ids"].([]any); ok {
			for _, orgID := range orgIDs {
				if id, ok := orgID.(float64); ok {
					loc.OrganizationIDs = append(loc.OrganizationIDs, int(id))
				}
			}
		}

		// The file may come from another instance: link known organizations only.
		loc.OrganizationIDs = slices.DeleteFunc(loc.OrganizationIDs, func(id int) bool {
			var n int
			return db.QueryRow("SELECT 1 FROM organizations WHERE id=?", id).Scan(&n) != nil
		})

		// Check for existing location using multiple deduplication strategies
		existingID, _ := findExistingLocation(loc)

		if existingID > 0 {
			// Update existing location
			if err := updateLocation(existingID, loc); err != nil {
				logging.Warnf("import location %q: %v", loc.Location, err)
				skipped++
				continue
			}
			updated++
		} else {
			// Insert new location
			if err := insertLocation(loc); err != nil {
				logging.Warnf("import location %q: %v", loc.Location, err)
				skipped++
				continue
			}
			imported++
		}
	}

	return adminResponse{OK: true, Data: map[string]int{
		"imported": imported,
		"updated":  updated,
		"skipped":  skipped,
	}}
}

// Helper functions for import
func getString(m map[string]any, key string) string {
	if val, ok := m[key]; ok {
		if s, ok := val.(string); ok {
			return s
		}
	}
	return ""
}

func getInt(m map[string]any, key string) int {
	if val, ok := m[key]; ok {
		if f, ok := val.(float64); ok {
			return int(f)
		}
	}
	return 0
}

func getInt64(m map[string]any, key string) int64 {
	if val, ok := m[key]; ok {
		if f, ok := val.(float64); ok {
			return int64(f)
		}
	}
	return 0
}

func getFloat(m map[string]any, key string) float64 {
	if val, ok := m[key]; ok {
		if f, ok := val.(float64); ok {
			return f
		}
	}
	return 0
}

func findExistingLocation(loc Location) (int, string) {
	// Check by OSM ID (most reliable)
	if loc.OsmID != nil && *loc.OsmID > 0 {
		var id int
		if err := db.QueryRow("SELECT id FROM locations WHERE osm_id = ?", loc.OsmID).Scan(&id); err == nil {
			return id, "osm_id"
		}
	}

	// Check by Wikidata ID
	if loc.WikidataID != "" {
		var id int
		if err := db.QueryRow("SELECT id FROM locations WHERE wikidata_id = ?", loc.WikidataID).Scan(&id); err == nil {
			return id, "wikidata_id"
		}
	}

	// Check by MusicBrainz Place ID
	if loc.MBPlaceID != "" {
		var id int
		if err := db.QueryRow("SELECT id FROM locations WHERE mb_place_id = ?", loc.MBPlaceID).Scan(&id); err == nil {
			return id, "mb_place_id"
		}
	}

	// Check by exact name + address + coordinates (for locations without external IDs)
	if loc.Location != "" && (loc.Address != "" || (loc.Latitude != nil && loc.Longitude != nil)) {
		query := "SELECT id FROM locations WHERE location = ?"
		params := []any{loc.Location}

		if loc.Address != "" {
			query += " AND address = ?"
			params = append(params, loc.Address)
		}

		if loc.Latitude != nil && loc.Longitude != nil {
			query += " AND latitude = ? AND longitude = ?"
			params = append(params, *loc.Latitude, *loc.Longitude)
		}

		var id int
		if err := db.QueryRow(query, params...).Scan(&id); err == nil {
			return id, "name_address_coords"
		}
	}

	return 0, ""
}

func updateLocation(id int, loc Location) error {
	query := `UPDATE locations SET 
		location = ?,
		short_name = ?,
		address = ?,
		zipcode = ?,
		town = ?,
		country = ?,
		country_code = ?,
		region = ?,
		latitude = ?,
		longitude = ?,
		internetsite = ?,
		osm_id = ?,
		osm_type = ?,
		wikidata_id = ?,
		mb_place_id = ?,
		geohash = ?,
		notes_md = ?,
		parking = ?,
		floor_condition = ?,
		updated_at = ?
		WHERE id = ?`

	return inTx(func(tx *sql.Tx) error {
		return trackEntityChange(tx, entityLocation, id, systemActor, func() error { return updateLocationTx(tx, query, id, loc) })
	})
}

// updateLocationTx is updateLocation's write (admin socket import, logged
// as "system", #2438).
func updateLocationTx(tx *sql.Tx, query string, id int, loc Location) error {
	{
		if _, err := tx.Exec(query,
			loc.Location,
			loc.ShortName,
			loc.Address,
			loc.Zipcode,
			loc.Town,
			loc.Country,
			loc.CountryCode,
			loc.Region,
			loc.Latitude,
			loc.Longitude,
			loc.Internetsite,
			loc.OsmID,
			loc.OsmType,
			loc.WikidataID,
			loc.MBPlaceID,
			nullIfEmpty(loc.Geohash),
			loc.NotesMd,
			loc.Parking,
			loc.FloorCondition,
			time.Now().Unix(),
			id,
		); err != nil {
			return err
		}
		syncLocationEventsGeohash(tx, id) // #2187: coordinates may have changed
		return syncLocationOrgs(tx, id, loc.OrganizationIDs)
	}
}

func insertLocation(loc Location) error {
	query := `INSERT INTO locations (
		location, short_name, address, zipcode, town, country, country_code, region,
		latitude, longitude, internetsite, osm_id, osm_type, wikidata_id, mb_place_id,
		geohash, notes_md, parking, floor_condition, created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	return inTx(func(tx *sql.Tx) error {
		res, err := tx.Exec(query,
			loc.Location,
			loc.ShortName,
			loc.Address,
			loc.Zipcode,
			loc.Town,
			loc.Country,
			loc.CountryCode,
			loc.Region,
			loc.Latitude,
			loc.Longitude,
			loc.Internetsite,
			loc.OsmID,
			loc.OsmType,
			loc.WikidataID,
			loc.MBPlaceID,
			nullIfEmpty(loc.Geohash),
			loc.NotesMd,
			loc.Parking,
			loc.FloorCondition,
			time.Now().Format("2006-01-02 15:04:05"),
			time.Now().Unix(),
		)
		if err != nil {
			return err
		}
		id, _ := res.LastInsertId()
		if err := syncLocationOrgs(tx, int(id), loc.OrganizationIDs); err != nil {
			return err
		}
		return recordEntityCreated(tx, entityLocation, int(id), systemActor)
	})
}
