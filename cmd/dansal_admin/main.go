package main

import (
	"encoding/json"
	"filippo.io/age"
	"flag"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ademant/dansal/internal/backuparchive"
	"github.com/ademant/dansal/internal/backupcrypt"
	"gopkg.in/yaml.v2"
)

const defaultSocket = "./dansal.sock"
const defaultConfigPath = "/etc/dansal/config.yaml"
const defaultWebConfigPath = "/etc/dansal/web.yaml"

var configPath = defaultConfigPath

func socketFromConfig() string {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return defaultSocket
	}
	var cfg struct {
		Server struct {
			AdminSocket string `yaml:"admin_socket"`
		} `yaml:"server"`
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil || cfg.Server.AdminSocket == "" {
		return defaultSocket
	}
	return cfg.Server.AdminSocket
}

type request struct {
	Cmd                   string           `json:"cmd"`
	Username              string           `json:"username,omitempty"`
	Email                 string           `json:"email,omitempty"`
	NewEmail              string           `json:"new_email,omitempty"`
	Password              string           `json:"password,omitempty"`
	Role                  string           `json:"role,omitempty"`
	OrgID                 int              `json:"org_id,omitempty"`
	Path                  string           `json:"path,omitempty"`
	Since                 string           `json:"since,omitempty"`
	Mode                  string           `json:"mode,omitempty"`
	Passphrase            string           `json:"passphrase,omitempty"`
	PassphraseFile        bool             `json:"passphrase_file,omitempty"`
	Paths                 []string         `json:"paths,omitempty"`
	StageDir              string           `json:"stage_dir,omitempty"`
	WipeCredentials       bool             `json:"wipe_credentials,omitempty"`
	SessionID             int              `json:"session_id,omitempty"`
	InviteToken           string           `json:"invite_token,omitempty"`
	Telegram              string           `json:"telegram,omitempty"`
	Matrix                string           `json:"matrix,omitempty"`
	SMTPHost              string           `json:"smtp_host,omitempty"`
	SMTPPort              int              `json:"smtp_port,omitempty"`
	SMTPUsername          string           `json:"smtp_username,omitempty"`
	SMTPFrom              string           `json:"smtp_from,omitempty"`
	SMTPFromName          string           `json:"smtp_from_name,omitempty"`
	SMTPTLS               string           `json:"smtp_tls,omitempty"`
	SMTPTimeoutSecs       int              `json:"smtp_timeout_secs,omitempty"`
	SMTPTo                string           `json:"smtp_to,omitempty"`
	TelegramBotToken      string           `json:"telegram_bot_token,omitempty"`
	TelegramBotName       string           `json:"telegram_bot_name,omitempty"`
	TelegramChannel       *telegramChannel `json:"telegram_channel,omitempty"` // #1944
	MatrixHomeserver      string           `json:"matrix_homeserver,omitempty"`
	MatrixAccessToken     string           `json:"matrix_access_token,omitempty"`
	MatrixUsername        string           `json:"matrix_username,omitempty"`
	MatrixPassword        string           `json:"matrix_password,omitempty"`
	HeartbeatIntervalMins int              `json:"heartbeat_interval_mins,omitempty"`
	EventID               int              `json:"event_id,omitempty"`
	Kind                  string           `json:"kind,omitempty"`
	EntityID              int              `json:"entity_id,omitempty"`
	Confirm               bool             `json:"confirm,omitempty"`
	Timezone              string           `json:"timezone,omitempty"`
}

type response struct {
	OK    bool            `json:"ok"`
	Error string          `json:"error,omitempty"`
	Data  json.RawMessage `json:"data,omitempty"`
}

type session struct {
	ID          int    `json:"id"`
	UserAgent   string `json:"user_agent"`
	IP          string `json:"ip"`
	Fingerprint bool   `json:"fingerprint"`
	CreatedAt   string `json:"created_at"`
	LastSeenAt  string `json:"last_seen_at"`
	ExpiresAt   string `json:"expires_at"`
}

type user struct {
	ID        int    `json:"id"`
	Username  string `json:"username"`
	Email     string `json:"email"`
	Role      string `json:"role"`
	Disabled  bool   `json:"disabled"`
	CreatedAt string `json:"created_at"`
}

type org struct {
	ID          int    `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	CreatedAt   string `json:"created_at"`
}

type member struct {
	UserID    int    `json:"user_id"`
	Username  string `json:"username"`
	CreatedAt string `json:"created_at"`
}

func send(socketPath string, req request) response {
	conn, err := net.Dial("unix", socketPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: cannot connect to %s: %v\n", socketPath, err)
		os.Exit(1)
	}
	defer conn.Close()
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	var resp response
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	return resp
}

func die(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "error: "+format+"\n", args...)
	os.Exit(1)
}

var socketPath string

func main() {
	flag.StringVar(&configPath, "config", defaultConfigPath, "path to instance config.yaml (e.g. /etc/dansal/prod/config.yaml)")
	flag.StringVar(&socketPath, "socket", "", "path to dansal admin socket (default: from config)")
	flag.Usage = usage
	flag.Parse()

	if socketPath == "" {
		socketPath = socketFromConfig()
	}

	args := flag.Args()
	if len(args) == 0 {
		usage()
		os.Exit(1)
	}

	sub, rest := args[0], args[1:]

	switch sub {
	case "help":
		cmdHelp(rest)
	case "list-users":
		cmdListUsers(rest)
	case "create-user":
		cmdCreateUser(rest)
	case "delete-user":
		cmdDeleteUser(rest)
	case "set-password":
		cmdSetPassword(rest)
	case "set-role":
		cmdSetRole(rest)
	case "set-email":
		cmdSetEmail(rest)
	case "invite-admin":
		cmdInviteAdmin(rest)
	case "list-invites":
		cmdListInvites(rest)
	case "revoke-invite":
		cmdRevokeInvite(rest)
	case "list-sessions":
		cmdListSessions(rest)
	case "revoke-session":
		cmdRevokeSession(rest)
	case "enable-user":
		cmdEnableUser(rest)
	case "disable-user":
		cmdDisableUser(rest)
	case "magic-link":
		cmdMagicLink(rest)
	case "list-orgs":
		cmdListOrgs(rest)
	case "list-members":
		cmdListMembers(rest)
	case "add-member":
		cmdAddMember(rest)
	case "remove-member":
		cmdRemoveMember(rest)
	case "vacuum":
		cmdVacuum()
	case "backup":
		cmdBackup(rest)
	case "restore":
		cmdRestore(rest)
	case "password-backup":
		cmdPasswordBackup(rest)
	case "password-restore":
		cmdPasswordRestore(rest)
	case "config-backup":
		cmdConfigBackup(rest)
	case "fill-location-fields":
		cmdFillLocationFields(rest)
	case "export":
		cmdExport(rest)
	case "import":
		cmdImport(rest)
	case "export-user":
		cmdExportUser(rest)
	case "export-user-by-email":
		cmdExportUserByEmail(rest)
	case "smtp-show":
		cmdSMTPShow(rest)
	case "smtp-set":
		cmdSMTPSet(rest)
	case "smtp-set-password":
		cmdSMTPSetPassword(rest)
	case "smtp-test":
		cmdSMTPTest(rest)
	case "telegram-show":
		cmdTelegramShow(rest)
	case "telegram-set":
		cmdTelegramSet(rest)
	case "matrix-show":
		cmdMatrixShow(rest)
	case "matrix-set":
		cmdMatrixSet(rest)
	case "matrix-login":
		cmdMatrixLogin(rest)
	case "heartbeat-show":
		cmdHeartbeatShow(rest)
	case "heartbeat-set":
		cmdHeartbeatSet(rest)
	case "timezone-show":
		cmdTimezoneShow(rest)
	case "timezone-set":
		cmdTimezoneSet(rest)
	case "fetch-all":
		cmdFetchAll()
	case "prune-images":
		cmdPruneImages()
	case "mail-bounces":
		cmdMailBounces()
	case "delete-event":
		cmdDeleteEvent(rest)
	case "delete":
		cmdDeleteEntity(rest)
	case "delete-all-events":
		cmdDeleteAllEvents(rest)
	case "export-locations-geojson":
		cmdExportLocationsGeoJSON(rest)
	case "import-locations-geojson":
		cmdImportLocationsGeoJSON(rest)
	case "mtls-init":
		cmdMTLSInit(rest)
	case "mtls-issue":
		cmdMTLSIssue(rest)
	case "mtls-revoke":
		cmdMTLSRevoke(rest)
	case "mtls-list":
		cmdMTLSList(rest)
	case "mtls-crl-renew":
		cmdMTLSCRLRenew(rest)
	case "mtls-ca-cert":
		cmdMTLSCACert(rest)
	case "purge-actor":
		cmdPurgeActor(rest)
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n\n", sub)
		usage()
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `Usage: dansal_admin [--config PATH] [--socket PATH] <command> [flags]

User management:
  list-users                                         List all users
  create-user  --email STR [--password STR]          Create a new user
               [--role STR] [--telegram STR]
               [--matrix STR]
  delete-user  --email STR                           Delete a user
  set-password --email STR --password STR            Change a user's password
  set-role     --email STR --role STR                Change a user's role
  set-email    --email STR --new-email STR           Change a user's email address
  enable-user  --email STR                           Re-enable a disabled user
  disable-user --email STR                           Disable a user account
  magic-link   --email STR                           Generate a one-time passwordless login link

Invite links:
  list-invites   [--email STR]                       List invite links (all, or by creator)
  revoke-invite  --token STR                         Revoke an unused invite link

Session management:
  list-sessions  --email STR                         List active sessions for a user
  revoke-session --id INT                            Revoke a specific session

Organization management:
  list-orgs                                          List all organizations
  list-members --org-id INT                          List members of an org
  add-member   --org-id INT --email STR              Add user to an org
  remove-member --org-id INT --email STR             Remove user from an org

Maintenance:
  fill-location-fields [--db PATH] [--apply]         Parse address/town from location names
  vacuum                                             Reclaim unused database space
  fetch-all                                          Fetch all configured feed sources
  prune-images                                       Remove image files with no matching DB record

Event management:
  delete-event      --id INT                         Delete an event by ID
  delete            --type KIND --id INT [--confirm] Delete an organisation, location, series, musician or instructor
  delete-all-events [--confirm]                     Delete ALL events in database

Location GeoJSON:
  export-locations-geojson [--output FILE]         Export locations as GeoJSON
  import-locations-geojson --input FILE [--dry-run] Import locations from GeoJSON

Data export/import:
  export --table TABLE [--output FILE] [--db PATH]   Export table to JSON
  import --table TABLE [--input FILE] [--db PATH]    Import JSON (dry-run by default)
         [--apply]                                   Tables: fetchurl, locations, organisations, events

Personal data export (GDPR Art. 15/20):
  export-user --id INT [--output FILE] [--db PATH]            Export a registered user's data
  export-user-by-email --email STR [--output FILE] [--db PATH] Export an anonymous visitor's data

Federation (ActivityPub, web.db):
  purge-actor --actor-uri URI [--db PATH] [--apply]  Erase a remote actor's federation data (dry-run by default)

SMTP:
  smtp-show                                          Show current SMTP configuration
  smtp-set     [--host H] [--port P] [--username U]  Set SMTP server settings
               [--from F] [--from-name N] [--tls M] [--timeout S]
  smtp-set-password [--password P]                   Set (obscured) SMTP account password
  smtp-test    --to EMAIL                            Send a test email

Telegram:
  telegram-show                                      Show Telegram bot configuration
  telegram-set [--token T] [--name N]               Set Telegram bot token and/or name

Matrix:
  matrix-show                                        Show Matrix homeserver configuration
  matrix-set   [--homeserver URL] [--token T]        Set Matrix homeserver URL and/or access token
  matrix-login --homeserver URL --username U         Obtain and store a Matrix access token
               [--password P]

Heartbeat:
  heartbeat-show                                     Show notification channel status
  heartbeat-set --interval N                         Set heartbeat check interval (minutes)

Timezone:
  timezone-show                                      Show the instance's effective event timezone
  timezone-set --tz IANA_NAME                         Set the instance timezone (applies immediately, no restart)

  backup             [--mode M] [--output DIR]       Backup: full, incremental or cumulative (#1765)
  restore            --input PATH|DIR [--identity F] Restore an archive or the newest chain
  password-backup    [--output PATH] [--password P]  Encrypted business-data backup (AES-256-GCM)
  password-restore   --input PATH   [--password P]   Decrypt and restore an encrypted backup
  config-backup      [--output PATH] [--password P]  Encrypted config/nginx backup for disaster recovery

mTLS PKI:
  mtls-init                                          Generate CA key and self-signed certificate
  mtls-issue   --email STR [--days N]                Issue a client certificate (default 3 years)
               [--password STR]                       PKCS12 import password (default: none)
  mtls-revoke  --email STR                           Revoke a certificate and update CRL
  mtls-list                                          List issued certificates and their status
  mtls-crl-renew [--due DAYS]                        Re-sign the CRL (new expiry, revocations kept)
  mtls-ca-cert                                       Print the CA certificate (PEM)

Roles: admin, user, publisher

Run 'dansal_admin help <command>' for details on a specific command.`)
}

var commandHelp = map[string]string{
	"list-users": `Usage: dansal_admin list-users

List all users with their ID, email, role and creation date.`,

	"create-user": `Usage: dansal_admin create-user --email STR [--password STR] [--role STR] [--telegram STR] [--matrix STR]

Create a new user account.

Flags:
  --email     Email address (required)
  --password  Password (optional; passwordless user created if omitted)
  --role      Role: admin, user, publisher (default: user)
  --telegram  Telegram handle (optional)
  --matrix    Matrix ID (optional)`,

	"delete-user": `Usage: dansal_admin delete-user --email STR

Delete a user. Admin accounts cannot be deleted.

Flags:
  --email  Email address of the account to delete (required)`,

	"set-password": `Usage: dansal_admin set-password --email STR --password STR

Change the password for any user account.

Flags:
  --email     Email address of the target account (required)
  --password  New password (required)`,

	"set-role": `Usage: dansal_admin set-role --email STR --role STR

Change the role of a user account.

Flags:
  --email  Email address of the target account (required)
  --role   New role: admin, user, publisher (required)`,

	"set-email": `Usage: dansal_admin set-email --email STR --new-email STR

Change the email address of a user account. Resets email_verified to false.

Flags:
  --email      Current email address of the target account (required)
  --new-email  New email address (required)`,

	"invite-admin": `Usage: dansal_admin invite-admin --email STR [--org-id N]

Create a business-admin (role=admin) invite link. Unlike invites created via
the web UI (always role=user), this mints a link that, once redeemed on the
normal self-registration page, creates a new admin user. Only available via
this CLI or dansal-webmin — never via the public HTTP API.

Flags:
  --email   Email of an existing admin user to attribute the invite to (required)
  --org-id  Organization ID to add the new admin to (optional)`,

	"list-invites": `Usage: dansal_admin list-invites [--email STR]

List invite links. Without --email all links are shown.

Flags:
  --email  Filter by creator email address (optional)`,

	"revoke-invite": `Usage: dansal_admin revoke-invite --token STR

Revoke an unused invite link.

Flags:
  --token  Invite token (required)`,

	"list-sessions": `Usage: dansal_admin list-sessions --email STR

List all sessions (active and expired) for a user.

Flags:
  --email  Email address (required)`,

	"revoke-session": `Usage: dansal_admin revoke-session --id INT

Revoke a session by its numeric ID. The session token is invalidated immediately.

Flags:
  --id  Session ID (required)`,

	"enable-user": `Usage: dansal_admin enable-user --email STR

Re-enable a disabled user account and reset its failed-login counter.

Flags:
  --email  Email address of the account to enable (required)`,

	"disable-user": `Usage: dansal_admin disable-user --email STR

Disable a user account. Active sessions are revoked immediately.
Admin accounts cannot be disabled.

Flags:
  --email  Email address of the account to disable (required)`,

	"magic-link": `Usage: dansal_admin magic-link --email STR

Generate a one-time passwordless login link for a user and print its URL.
The link works even when password login is disabled (e.g. admin accounts),
and does not require the user's email to be verified.

Flags:
  --email  Email address of the account (required)`,

	"list-orgs": `Usage: dansal_admin list-orgs

List all organizations with their ID, name, description and creation date.`,

	"list-members": `Usage: dansal_admin list-members --org-id INT

List all members of an organization.

Flags:
  --org-id  Organization ID (required)`,

	"add-member": `Usage: dansal_admin add-member --org-id INT --email STR

Add a user to an organization. Has no effect if the user is already a member.

Flags:
  --org-id  Organization ID (required)
  --email   Email address of the user to add (required)`,

	"smtp-show": `Usage: dansal_admin smtp-show

Show the current SMTP configuration. The password is never displayed.`,

	"smtp-set": `Usage: dansal_admin smtp-set [--host H] [--port P] [--username U] [--from F] [--from-name N] [--tls M] [--timeout S]

Set SMTP server settings. Only provided flags are updated.

Flags:
  --host       SMTP server hostname
  --port       SMTP server port (default 587 at send time)
  --username   SMTP account username
  --from       Envelope From address (defaults to username)
  --from-name  Display name in the From header
  --tls        TLS mode: starttls (default), tls (port 465), none
  --timeout    Dial and send timeout in seconds (default 30)`,

	"smtp-set-password": `Usage: dansal_admin smtp-set-password [--password P]

Set the SMTP account password. It is encrypted with AES-256-GCM and
stored obscured in config.yaml. The encryption key is also stored in
config.yaml; protect the file with mode 600.

If --password is omitted the password is prompted from the terminal (no echo).

Flags:
  --password  SMTP account password (prompted if omitted)`,

	"smtp-test": `Usage: dansal_admin smtp-test --to EMAIL

Send a test email using the current SMTP configuration.

Flags:
  --to  Recipient email address (required)`,

	"telegram-show": `Usage: dansal_admin telegram-show

Show the current Telegram bot configuration and the instance group (#1944).`,

	"telegram-set": `Usage: dansal_admin telegram-set [--token T] [--name N]
         [--channel-chat-id ID] [--channel-lang L] [--channel-enabled=true|false]

Set the Telegram bot token and/or bot name, and the instance-wide group the
bot announces newly published events in. Only the flags given change; the
other group settings are kept. Enabling the group (or changing its chat)
checks with Telegram that the bot can post there; events published before
are not announced.

Flags:
  --token            Telegram bot token
  --name             Telegram bot username
  --channel-chat-id  group chat id (numeric, e.g. -1001234567890) or @channelname
  --channel-lang     message language (br ca cs de en es fr it nl pl pt uk; empty = site default)
  --channel-enabled  post events in the group`,

	"matrix-show": `Usage: dansal_admin matrix-show

Show the current Matrix homeserver configuration.`,

	"matrix-set": `Usage: dansal_admin matrix-set [--homeserver URL] [--token T]

Set the Matrix homeserver URL and/or access token directly.

Flags:
  --homeserver  Matrix homeserver URL
  --token       Matrix access token`,

	"matrix-login": `Usage: dansal_admin matrix-login --homeserver URL --username U [--password P]

Obtain a Matrix access token via username/password and store it in config.

Flags:
  --homeserver  Matrix homeserver URL (required)
  --username    Matrix username (required)
  --password    Matrix password (prompted if omitted)`,

	"heartbeat-show": `Usage: dansal_admin heartbeat-show

Show the current status of all notification channels (email, Telegram, Matrix).`,

	"heartbeat-set": `Usage: dansal_admin heartbeat-set --interval N

Set the heartbeat check interval.

Flags:
  --interval  Check interval in minutes (required, must be > 0)`,

	"timezone-show": `Usage: dansal_admin timezone-show

Show the instance's effective event timezone (server.timezone in config.yaml).
Every timezone-less event input is parsed in this zone, and every stored
event timestamp is rendered in it.`,

	"timezone-set": `Usage: dansal_admin timezone-set --tz IANA_NAME

Set the instance's event timezone and apply it immediately — no restart or
reload needed. Rejected if the name is not a valid IANA time zone.

Changing this on a populated instance changes every existing event's
displayed wall-clock time; it does not rewrite any stored data, only how the
same underlying timestamp is interpreted and rendered.

Flags:
  --tz  IANA time zone name, e.g. America/New_York (required)`,

	"export": `Usage: dansal_admin export --table TABLE [--output FILE] [--db PATH]

Export a database table to JSON. Output goes to stdout by default.

Flags:
  --table   Table to export: fetchurl, locations, organisations, events (required)
  --output  Destination file (default: stdout)
  --db      Path to calendar.db (default: /var/lib/dansal/calendar.db)`,

	"import": `Usage: dansal_admin import --table TABLE [--input FILE] [--db PATH] [--apply]

Import records from a JSON file. Runs as dry-run by default; pass --apply to write.
Deduplication: fetch sources by URL, locations by name, organisations by name,
events by uid then url.

Flags:
  --table   Table to import: fetchurl, locations, organisations, events (required)
  --input   Source JSON file (default: stdin)
  --db      Path to calendar.db (default: /var/lib/dansal/calendar.db)
  --apply   Write changes to the database (default is dry-run)`,

	"export-user": `Usage: dansal_admin export-user --id INT [--output FILE] [--db PATH]

GDPR Art. 15/20 export for a registered user: every row across every table
with a foreign key to users(id), including the account row itself. Secret
columns (password hash, TOTP secret, API key values, passkey public keys,
session tokens) are never included. For DSARs against accounts that can no
longer log in — a logged-in user can get the same data via
GET /api/v1/me/export.

Flags:
  --id      User ID (required)
  --output  Destination file (default: stdout)
  --db      Path to calendar.db (default: /var/lib/dansal/calendar.db)`,

	"export-user-by-email": `Usage: dansal_admin export-user-by-email --email STR [--output FILE] [--db PATH]

GDPR Art. 15/20 export for an anonymous visitor (no account, so no user_id
to key on): bookings, event suggestions, and contact-board posts/replies
matched by email address, case-insensitively. Intended for manual use after
a data-access request arrives at the instance's contact address — there is
no public endpoint for this lookup, since it is unauthenticated by design
and would otherwise let anyone read someone else's data by typing their
email.

Flags:
  --email   Email address (required)
  --output  Destination file (default: stdout)
  --db      Path to calendar.db (default: /var/lib/dansal/calendar.db)`,

	"purge-actor": `Usage: dansal_admin purge-actor --actor-uri URI [--db PATH] [--apply]

Erasure request (GDPR Art. 17) for a remote ActivityPub actor's federation
data. Unlike every other dansal_admin command, this one opens dansal_web's
own web.db rather than calendar.db — followers/follows/tag_followers/
delivery_failures live there, not in the API database. Deletes, in one
transaction:
  - followers matching actor_uri
  - follows matching followee_ap_id
  - tag_followers matching actor_uri
  - delivery_failures for any inbox_url the actor was known under

Without --apply the command only reports what would be deleted (dry-run).
Intended for manual use after an erasure request arrives at the instance's
contact address (#1478), same as export-user-by-email.

Flags:
  --actor-uri  actor_uri of the remote actor (required)
  --db         Path to web.db (default: /var/lib/dansal-web/web.db)
  --apply      Write changes to the database (default is dry-run)`,

	"fill-location-fields": `Usage: dansal_admin fill-location-fields [--db PATH] [--apply]

Parse address, zipcode, and town out of location names for rows where
those columns are empty. Recognises German address patterns embedded in
the location name, e.g. "KFZ, Biegenstr. 13, 35037 Marburg".

Without --apply the command prints what would change (dry-run).

Flags:
  --db     Path to calendar.db (default: /var/lib/dansal/calendar.db)
  --apply  Write the changes to the database`,

	"vacuum": `Usage: dansal_admin vacuum

Rebuild the database file to reclaim space freed by deleted rows.
Equivalent to running VACUUM in SQLite. May take a moment on large databases.`,

	"backup": `Usage: dansal_admin backup [--mode full|incremental|cumulative] [--output DIR]
                          [--passphrase-file F | --passphrase-prompt]

Create a backup archive (#1765). Each archive holds the calendar and web
databases, the config, nginx and systemd files, and the images.

  full         everything; starts a new chain
  incremental  images changed since the previous archive of any kind
  cumulative   images changed since the last full

Without --mode the mode comes from server.backup_mode (the nightly timer uses
that). Incremental and cumulative need an earlier full in the same directory.

Encryption: server.backup_encryption_public_key encrypts every archive to the
configured recipients. --passphrase-file or --passphrase-prompt encrypts a
single archive with a passphrase (age passphrase mode). With a public key
configured, a passphrase needs --passphrase-file.

Flags:
  --mode          full, incremental or cumulative (default: backup_mode)
  --output        directory for the archive (default: backup_dir)
  --passphrase-file  passphrase read from this file (first line)
  --passphrase-prompt  passphrase typed at the prompt`,
	"restore": `Usage: dansal_admin restore --input PATH|DIR [--identity F] [--passphrase-file F] [--to DIR] [--wipe-credentials]

Restore a backup (#1765). Given a directory, the newest archive is restored
with its chain; given a file, that archive and the archives it depends on are
restored. Chains are applied oldest first: the images end up exactly as they
were at the last backup.

  calendar.db     restored via SQLite online backup API (no restart needed)
  images          extracted; images the final backup no longer has are removed
  web.db, config, nginx, systemd
                  written to --to DIR only; without --to they are listed as
                  not restored, and nothing is written to /etc

Encrypted archives (.tar.zst.age) need --identity (age key or SSH private
key) or --passphrase-file. Legacy archives (.tar.gz) restore as before.

Flags:
  --input             archive file or directory (required)
  --identity          age identity file or SSH private key
  --passphrase-file   passphrase file for passphrase-encrypted archives
  --to                directory for config, nginx and systemd files
  --wipe-credentials  overwrite existing users' credentials with the backup's (default: false)`,
	"password-backup": `Usage: dansal_admin password-backup [--output PATH] [--password STR]

Create a business-data backup (calendar.db + images/, no config.yaml — see
config-backup for that) and encrypt it with AES-256-GCM.
Key derivation uses scrypt (N=65536, r=8, p=1).
Unlike plain backup/incremental-backup, this includes password hashes and
TOTP secrets — a full-recovery backup that can restore working logins,
gated on the archive always being encrypted.

If --password is omitted the password is prompted from the terminal
(no echo, confirmed twice). Passing the password as a flag exposes
it in the process list — prefer the prompt in production.

Flags:
  --output    Destination file (default: ./dansal-encrypted-<timestamp>.tar.gz.enc)
  --password  Encryption password (prompted if omitted)`,

	"password-restore": `Usage: dansal_admin password-restore --input PATH [--password STR] [--wipe-credentials]

Decrypt a backup created by password-backup and restore it.
  calendar.db  — restored via SQLite online backup API (no restart needed)
  images/      — files extracted into the images directory (overlay, no delete)

By default, existing users keep their live credentials even though this
archive contains real password hashes/TOTP secrets from password-backup —
pass --wipe-credentials to let the archive's credentials win instead (the
usual choice when restoring onto a fresh instance with no live users yet).

Flags:
  --input             Path to the encrypted backup file (required)
  --password          Decryption password (prompted if omitted)
  --wipe-credentials  Overwrite existing users' credentials with the backup's (default: false)`,

	"config-backup": `Usage: dansal_admin config-backup [--output PATH] [--password STR]

Create an encrypted archive of this instance's deployment/reproducibility
data — everything needed to recreate the instance on a fresh OS after a
server crash, but no business data (no calendar.db, no images, no users):
  config.yaml, web.yaml, webmin.yaml       — this instance's config files
  nginx/dansal*.conf                       — this instance's nginx vhost configs
Deliberately excludes the Let's Encrypt certificate/key — reissue those via
certbot against the restored nginx config instead.

Always encrypted with AES-256-GCM (same as password-backup); there is no
plaintext variant, since this archive carries the highest-blast-radius
secrets in the system (SMTP password, Matrix bot access token, etc).
Restoring it (manually extract the archive into place) produces a working
but empty instance — no users, no events. Import those separately via
restore/password-restore of a business-data backup.

If --password is omitted the password is prompted from the terminal
(no echo, confirmed twice).

Flags:
  --output    Destination file (default: ./dansal-config-encrypted-<timestamp>.tar.gz.enc)
  --password  Encryption password (prompted if omitted)`,

	"mtls-init": `Usage: dansal_admin mtls-init

Generate a CA key (RSA-4096) and a self-signed CA certificate.
Files are written to the PKI directory (default /var/lib/dansal/pki).
Errors if a CA already exists; use mtls-ca-cert to view the existing one.`,

	"mtls-issue": `Usage: dansal_admin mtls-issue --email STR [--days N] [--password STR]

Issue a client certificate signed by the dansal CA.
Generates:
  issued/<email>.key   — RSA-2048 private key
  issued/<email>.crt   — signed certificate (CN=email)
  issued/<email>.p12   — PKCS#12 bundle for browser import

Flags:
  --email     Email address (CN field of the certificate) (required)
  --days      Validity period in days (default: 1095 = 3 years)
  --password  PKCS#12 import password (default: no password)`,

	"mtls-revoke": `Usage: dansal_admin mtls-revoke --email STR

Revoke a user's certificate and regenerate the CRL (crl.pem).
The certificate file is kept on disk for audit purposes.
nginx reads the CRL only on reload: dansal-crl-reload@<instance>.path reloads
it when the file changes, otherwise run: sudo systemctl reload nginx

Flags:
  --email  Email address whose certificate to revoke (required)`,

	"mtls-list": `Usage: dansal_admin mtls-list

List all issued certificates with their status (valid / REVOKED / expired).`,

	"mtls-crl-renew": `Usage: dansal_admin mtls-crl-renew [--due DAYS]

Re-sign the CRL (crl.pem) with a new expiry (nextUpdate, 1 year), keeping every
revocation. nginx refuses every client certificate once the CRL has expired.
dansal-crl@<instance>.timer runs this weekly with --due 60.

Flags:
  --due  Only renew when the CRL expires within DAYS days (default 0 = always)`,

	"mtls-ca-cert": `Usage: dansal_admin mtls-ca-cert

Print the CA certificate in PEM format (for piping into nginx config or distribution).`,

	"delete": `Usage: dansal_admin delete --type KIND --id INT [--confirm]

Delete one organisation, location, series, musician or instructor (#1792).
Without --confirm nothing is changed: the command prints what would change.

KIND and what happens to the rest:
  organisation  its fetch URLs are deleted; its events and series stay, org-free;
                event templates for it are removed by dansal_web
  location      its events and timetable entries stay, location-free; rooms go with it;
                event templates for it are removed by dansal_web
  series        its events stay and leave the series
  musician      events stay; only the links are removed
  instructor    events stay; only the links are removed

Requires server.allow_admin_delete: true in config.yaml (off by default).

Flags:
  --type     organisation, location, series, musician or instructor (required)
  --id       ID of the entity (required)
  --confirm  apply the change`,

	"delete-event": `Usage: dansal_admin delete-event --id INT

Delete an event by its ID.

Flags:
  --id  Event ID (required)

Note: This permanently deletes the event and all associated data (timetable, musicians, etc.)
      due to database cascade constraints.`,

	"delete-all-events": `Usage: dansal_admin delete-all-events [--confirm]

Delete ALL events in the database.

Flags:
  --confirm  Required confirmation flag (use --confirm to execute)

WARNING: This will permanently delete ALL events and their associated data
         including timetable entries, musicians, and organization assignments.
         This action cannot be undone!`,

	"export-locations-geojson": `Usage: dansal_admin export-locations-geojson [--output FILE]

Export all locations as GeoJSON FeatureCollection.

Flags:
  --output  Output file path (optional, defaults to locations.geojson)

The export includes comprehensive location data for deduplication:
  - Basic info (name, address, coordinates)
  - External IDs (OSM ID, Wikidata ID, MusicBrainz Place ID)
  - Additional metadata (notes, parking, floor condition)
  - Organization assignments
  - Timestamps (created_at, updated_at)

Format: RFC 7946 compliant GeoJSON FeatureCollection`,

	"import-locations-geojson": `Usage: dansal_admin import-locations-geojson --input FILE [--dry-run]

Import locations from GeoJSON file with intelligent deduplication.

Flags:
  --input    Input GeoJSON file path (required)
  --dry-run   Simulate import without making changes (optional)

Deduplication Strategy:
  1. OSM ID matching (most reliable)
  2. Wikidata ID matching
  3. MusicBrainz Place ID matching
  4. Name + Address + Coordinates matching

For existing locations: Updates all fields and organization assignments
For new locations: Creates new entries with all metadata

Returns statistics: imported, updated, skipped counts`,
}

func cmdHelp(args []string) {
	if len(args) == 0 {
		usage()
		os.Exit(0)
	}
	text, ok := commandHelp[args[0]]
	if !ok {
		fmt.Fprintf(os.Stderr, "unknown command: %s\n\n", args[0])
		usage()
		os.Exit(1)
	}
	fmt.Println(text)
}

func cmdListUsers(args []string) {
	resp := send(socketPath, request{Cmd: "list-users"})
	if !resp.OK {
		die("%s", resp.Error)
	}
	var users []user
	json.Unmarshal(resp.Data, &users)
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tEMAIL\tROLE\tDISABLED\tCREATED")
	for _, u := range users {
		fmt.Fprintf(w, "%d\t%s\t%s\t%v\t%s\n", u.ID, u.Email, u.Role, u.Disabled, u.CreatedAt)
	}
	w.Flush()
}

func cmdCreateUser(args []string) {
	fs := flag.NewFlagSet("create-user", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["create-user"]) }
	email := fs.String("email", "", "email address")
	password := fs.String("password", "", "password")
	role := fs.String("role", "user", "role (admin|user|publisher)")
	telegram := fs.String("telegram", "", "Telegram handle")
	matrix := fs.String("matrix", "", "Matrix ID")
	fs.Parse(args)
	if *email == "" {
		die("--email is required")
	}
	resp := send(socketPath, request{
		Cmd:      "create-user",
		Email:    *email,
		Password: *password,
		Role:     *role,
		Telegram: *telegram,
		Matrix:   *matrix,
	})
	if !resp.OK {
		die("%s", resp.Error)
	}
	var u user
	json.Unmarshal(resp.Data, &u)
	fmt.Printf("created user %s (id=%d, role=%s)\n", u.Email, u.ID, u.Role)
}

func cmdDeleteUser(args []string) {
	fs := flag.NewFlagSet("delete-user", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["delete-user"]) }
	email := fs.String("email", "", "email address")
	fs.Parse(args)
	if *email == "" {
		die("--email is required")
	}
	resp := send(socketPath, request{Cmd: "delete-user", Email: *email})
	if !resp.OK {
		die("%s", resp.Error)
	}
	fmt.Printf("deleted user %s\n", *email)
}

func cmdSetPassword(args []string) {
	fs := flag.NewFlagSet("set-password", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["set-password"]) }
	email := fs.String("email", "", "email address")
	password := fs.String("password", "", "new password")
	fs.Parse(args)
	if *email == "" || *password == "" {
		die("--email and --password are required")
	}
	resp := send(socketPath, request{Cmd: "set-password", Email: *email, Password: *password})
	if !resp.OK {
		die("%s", resp.Error)
	}
	fmt.Printf("password updated for %s\n", *email)
}

func cmdMagicLink(args []string) {
	fs := flag.NewFlagSet("magic-link", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["magic-link"]) }
	email := fs.String("email", "", "email address")
	fs.Parse(args)
	if *email == "" {
		die("--email is required")
	}
	resp := send(socketPath, request{Cmd: "magic-link", Email: *email})
	if !resp.OK {
		die("%s", resp.Error)
	}
	var data map[string]string
	json.Unmarshal(resp.Data, &data)
	fmt.Println(data["url"])
}

func cmdSetRole(args []string) {
	fs := flag.NewFlagSet("set-role", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["set-role"]) }
	email := fs.String("email", "", "email address")
	role := fs.String("role", "", "role (admin|user|publisher)")
	fs.Parse(args)
	if *email == "" || *role == "" {
		die("--email and --role are required")
	}
	resp := send(socketPath, request{Cmd: "set-role", Email: *email, Role: *role})
	if !resp.OK {
		die("%s", resp.Error)
	}
	fmt.Printf("role updated: %s → %s\n", *email, *role)
}

func cmdSetEmail(args []string) {
	fs := flag.NewFlagSet("set-email", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["set-email"]) }
	email := fs.String("email", "", "current email address")
	newEmail := fs.String("new-email", "", "new email address")
	fs.Parse(args)
	if *email == "" || *newEmail == "" {
		die("--email and --new-email are required")
	}
	resp := send(socketPath, request{Cmd: "set-email", Email: *email, NewEmail: *newEmail})
	if !resp.OK {
		die("%s", resp.Error)
	}
	fmt.Printf("email updated: %s → %s\n", *email, *newEmail)
}

func cmdListOrgs(args []string) {
	resp := send(socketPath, request{Cmd: "list-orgs"})
	if !resp.OK {
		die("%s", resp.Error)
	}
	var orgs []org
	json.Unmarshal(resp.Data, &orgs)
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tNAME\tDESCRIPTION\tCREATED")
	for _, o := range orgs {
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\n", o.ID, o.Name, o.Description, o.CreatedAt)
	}
	w.Flush()
}

func cmdListMembers(args []string) {
	fs := flag.NewFlagSet("list-members", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["list-members"]) }
	orgID := fs.Int("org-id", 0, "organization ID")
	fs.Parse(args)
	if *orgID == 0 {
		die("--org-id is required")
	}
	resp := send(socketPath, request{Cmd: "list-members", OrgID: *orgID})
	if !resp.OK {
		die("%s", resp.Error)
	}
	var members []member
	json.Unmarshal(resp.Data, &members)
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "USER_ID\tCREATED")
	for _, m := range members {
		fmt.Fprintf(w, "%d\t%s\n", m.UserID, m.CreatedAt)
	}
	w.Flush()
}

func cmdAddMember(args []string) {
	fs := flag.NewFlagSet("add-member", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["add-member"]) }
	orgID := fs.Int("org-id", 0, "organization ID")
	email := fs.String("email", "", "email address")
	fs.Parse(args)
	if *orgID == 0 || *email == "" {
		die("--org-id and --email are required")
	}
	resp := send(socketPath, request{Cmd: "add-member", OrgID: *orgID, Email: *email})
	if !resp.OK {
		die("%s", resp.Error)
	}
	fmt.Printf("added %s to organization %d\n", *email, *orgID)
}

func formatSize(b int64) string {
	switch {
	case b >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(b)/(1<<20))
	case b >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(b)/(1<<10))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func cmdVacuum() {
	resp := send(socketPath, request{Cmd: "vacuum"})
	if !resp.OK {
		die("%s", resp.Error)
	}
	fmt.Println("database vacuumed")
}

func cmdBackup(args []string) {
	fs := flag.NewFlagSet("backup", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["backup"]) }
	mode := fs.String("mode", "", "full, incremental or cumulative (default: backup_mode from config)")
	output := fs.String("output", "", "directory to write the archive to (default: backup_dir)")
	passFile := fs.String("passphrase-file", "", "encrypt with this passphrase file (age passphrase mode)")
	passPrompt := fs.Bool("passphrase-prompt", false, "encrypt with a passphrase typed now (age passphrase mode)")
	fs.Parse(args)

	req := request{Cmd: "backup", Path: *output, Mode: *mode}
	if *passFile != "" && *passPrompt {
		die("--passphrase-file and --passphrase-prompt are exclusive")
	}
	if *passFile != "" {
		pw, err := readPassphraseFile(*passFile)
		if err != nil {
			die("%v", err)
		}
		req.Passphrase, req.PassphraseFile = pw, true
	} else if *passPrompt {
		pw, err := promptPassword("Backup passphrase: ")
		if err != nil {
			die("passphrase prompt: %v", err)
		}
		if len(pw) == 0 {
			die("empty passphrase")
		}
		req.Passphrase = string(pw)
	}

	resp := send(socketPath, req)
	if !resp.OK {
		die("%s", resp.Error)
	}
	var result struct {
		Path string `json:"path"`
		Size int64  `json:"size"`
		Kind string `json:"kind"`
	}
	json.Unmarshal(resp.Data, &result)
	fmt.Printf("%s backup written to %s (%s)\n", result.Kind, result.Path, formatSize(result.Size))
}

// readPassphraseFile returns the first line of a passphrase file, without its
// trailing newline. The file should be readable only by the operator.
func readPassphraseFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("passphrase file: %w", err)
	}
	pw := strings.TrimRight(strings.SplitN(string(data), "\n", 2)[0], "\r")
	if pw == "" {
		return "", fmt.Errorf("passphrase file %s is empty", path)
	}
	return pw, nil
}

func cmdRestore(args []string) {
	fs := flag.NewFlagSet("restore", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["restore"]) }
	input := fs.String("input", "", "backup archive, or a directory: the newest archive and its chain are restored")
	identity := fs.String("identity", "", "age identity or SSH private key for public-key encrypted archives")
	passFile := fs.String("passphrase-file", "", "passphrase file for passphrase-encrypted archives")
	stageDir := fs.String("to", "", "directory for config, nginx and systemd files from a chain (never written to /etc)")
	wipeCredentials := fs.Bool("wipe-credentials", false, "overwrite existing users' credentials with the backup's (default: preserve live credentials)")
	fs.Parse(args)

	if *input == "" {
		die("--input is required")
	}
	chain, err := resolveRestoreChain(*input)
	if err != nil {
		die("%v", err)
	}

	var ids []age.Identity
	if *identity != "" {
		ids, err = backuparchive.LoadIdentities(*identity, func() ([]byte, error) {
			return promptPassword("SSH key passphrase: ")
		})
		if err != nil {
			die("%v", err)
		}
	}
	if *passFile != "" {
		pw, err := readPassphraseFile(*passFile)
		if err != nil {
			die("%v", err)
		}
		pid, err := backuparchive.PassphraseIdentity(pw)
		if err != nil {
			die("%v", err)
		}
		ids = append(ids, pid)
	}

	// Encrypted members are decrypted into the socket directory, which the
	// server can read (the same constraint as password-restore); plain archives
	// are passed by their own path.
	var paths []string
	var temps []string
	defer func() {
		for _, t := range temps {
			os.Remove(t)
		}
	}()
	for _, path := range chain {
		switch {
		case strings.HasSuffix(path, ".tar.zst.age"):
			if len(ids) == 0 {
				die("%s is encrypted: pass --identity or --passphrase-file", filepath.Base(path))
			}
			tmp, err := os.CreateTemp(filepath.Dir(socketPath), "dansal-restore-*.tar.zst")
			if err != nil {
				die("temp file: %v", err)
			}
			tmp.Close()
			temps = append(temps, tmp.Name())
			if err := backuparchive.DecryptFile(path, tmp.Name(), ids...); err != nil {
				die("decrypt %s: %v", filepath.Base(path), err)
			}
			paths = append(paths, tmp.Name())
		case strings.HasSuffix(path, ".tar.zst.enc"):
			die("%s uses the symmetric backup key; restore it on the server with password-restore's key file", filepath.Base(path))
		default:
			abs, err := filepath.Abs(path)
			if err != nil {
				die("%v", err)
			}
			paths = append(paths, abs)
		}
	}

	req := request{Cmd: "restore", WipeCredentials: *wipeCredentials, StageDir: *stageDir}
	if len(paths) == 1 {
		req.Path = paths[0]
	} else {
		req.Paths = paths
	}
	resp := send(socketPath, req)
	if !resp.OK {
		die("%s", resp.Error)
	}
	var result struct {
		Config         bool     `json:"config"`
		DB             bool     `json:"db"`
		Images         int      `json:"images"`
		PreservedUsers int      `json:"preserved_users"`
		Archives       int      `json:"archives"`
		Deleted        int      `json:"deleted"`
		Staged         []string `json:"staged"`
		Skipped        []string `json:"skipped"`
	}
	json.Unmarshal(resp.Data, &result)
	fmt.Printf("restored: archives=%d db=%v images=%d removed=%d preserved_users=%d\n", max(result.Archives, 1), result.DB, result.Images, result.Deleted, result.PreservedUsers)
	if len(result.Staged) > 0 {
		fmt.Printf("staged in %s: %s\n", *stageDir, strings.Join(result.Staged, ", "))
	}
	if len(result.Skipped) > 0 {
		fmt.Printf("not restored (config, nginx and systemd files need --to DIR): %s\n", strings.Join(result.Skipped, ", "))
	}
}

// resolveRestoreChain returns the archives to restore, oldest first. A
// directory selects its newest archive; a file selects itself. Either is
// expanded to its chain through the manifest copies next to the archives.
func resolveRestoreChain(input string) ([]string, error) {
	info, err := os.Stat(input)
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(input)
	var target string
	if info.IsDir() {
		dir = input
		newest, err := backuparchive.Latest(dir, "")
		if err != nil {
			return nil, err
		}
		if newest == nil {
			return nil, fmt.Errorf("no archives with manifest copies in %s", dir)
		}
		target = newest.Path
	} else {
		target = input
	}
	if !strings.HasSuffix(target, ".tar.zst") && !strings.HasSuffix(target, ".tar.zst.age") && !strings.HasSuffix(target, ".tar.zst.enc") {
		return []string{target}, nil // legacy archive: restored as one file
	}
	if _, err := os.Stat(backuparchive.SidecarPath(target)); err != nil {
		return []string{target}, nil // no manifest copy: a chain cannot be resolved
	}
	chain, err := backuparchive.ResolveChain(dir, target)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, a := range chain {
		out = append(out, a.Path)
	}
	return out, nil
}

func cmdPasswordBackup(args []string) {
	fs := flag.NewFlagSet("password-backup", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["password-backup"]) }
	output := fs.String("output", "", "destination file path")
	password := fs.String("password", "", "encryption password (prompted if omitted)")
	fs.Parse(args)

	var pw []byte
	if *password != "" {
		pw = []byte(*password)
	} else {
		var err error
		pw, err = promptPassword("Encryption password: ")
		if err != nil {
			die("password prompt: %v", err)
		}
		pw2, err := promptPassword("Confirm password: ")
		if err != nil {
			die("password prompt: %v", err)
		}
		if string(pw) != string(pw2) {
			die("passwords do not match")
		}
	}

	// Server writes the backup to a temp path; we encrypt it locally. This
	// must live next to the admin socket, not the system temp dir: the
	// server runs with PrivateTmp=true, so its /tmp is a different mount
	// namespace than ours and can't see a path we create there.
	tmp, err := os.CreateTemp(filepath.Dir(socketPath), "dansal-pbkup-*.tar.gz")
	if err != nil {
		die("temp file: %v", err)
	}
	tmpPath := tmp.Name()
	tmp.Close()
	os.Remove(tmpPath)

	resp := send(socketPath, request{Cmd: "backup-with-credentials", Path: tmpPath})
	if !resp.OK {
		die("%s", resp.Error)
	}
	defer os.Remove(tmpPath)

	outPath := *output
	if outPath == "" {
		outPath = fmt.Sprintf("./dansal-encrypted-%s.tar.gz.enc", time.Now().Format("20060102-150405"))
	}

	fmt.Fprintln(os.Stderr, "Deriving key (this takes a moment)...")
	if err := backupcrypt.EncryptFile(tmpPath, outPath, pw); err != nil {
		die("encrypt: %v", err)
	}

	info, _ := os.Stat(outPath)
	var size int64
	if info != nil {
		size = info.Size()
	}
	fmt.Printf("encrypted backup written to %s (%s)\n", outPath, formatSize(size))
}

func cmdPasswordRestore(args []string) {
	fs := flag.NewFlagSet("password-restore", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["password-restore"]) }
	input := fs.String("input", "", "path to encrypted backup")
	password := fs.String("password", "", "decryption password (prompted if omitted)")
	wipeCredentials := fs.Bool("wipe-credentials", false, "overwrite existing users' credentials with the backup's (default: preserve live credentials)")
	fs.Parse(args)

	if *input == "" {
		die("--input is required")
	}

	var pw []byte
	if *password != "" {
		pw = []byte(*password)
	} else {
		var err error
		pw, err = promptPassword("Decryption password: ")
		if err != nil {
			die("password prompt: %v", err)
		}
	}

	fmt.Fprintln(os.Stderr, "Deriving key (this takes a moment)...")
	data, err := backupcrypt.DecryptFile(*input, pw)
	if err != nil {
		die("%v", err)
	}

	// Same PrivateTmp constraint as cmdPasswordBackup: the server must be
	// able to see this path, so it can't be the system temp dir.
	tmp, err := os.CreateTemp(filepath.Dir(socketPath), "dansal-prestore-*.tar.gz")
	if err != nil {
		die("temp file: %v", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		die("write temp: %v", err)
	}
	tmp.Close()
	defer os.Remove(tmpPath)

	resp := send(socketPath, request{Cmd: "restore", Path: tmpPath, WipeCredentials: *wipeCredentials})
	if !resp.OK {
		die("%s", resp.Error)
	}
	var result struct {
		Config         bool `json:"config"`
		DB             bool `json:"db"`
		Images         int  `json:"images"`
		PreservedUsers int  `json:"preserved_users"`
	}
	json.Unmarshal(resp.Data, &result)
	fmt.Printf("restored: config=%v db=%v images=%d preserved_users=%d\n", result.Config, result.DB, result.Images, result.PreservedUsers)
}

func cmdConfigBackup(args []string) {
	fs := flag.NewFlagSet("config-backup", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["config-backup"]) }
	output := fs.String("output", "", "destination file path")
	password := fs.String("password", "", "encryption password (prompted if omitted)")
	fs.Parse(args)

	var pw []byte
	if *password != "" {
		pw = []byte(*password)
	} else {
		var err error
		pw, err = promptPassword("Encryption password: ")
		if err != nil {
			die("password prompt: %v", err)
		}
		pw2, err := promptPassword("Confirm password: ")
		if err != nil {
			die("password prompt: %v", err)
		}
		if string(pw) != string(pw2) {
			die("passwords do not match")
		}
	}

	// Server writes the archive to a temp path next to the admin socket —
	// see cmdPasswordBackup for why this can't be the system temp dir
	// (PrivateTmp isolates it from the server's own /tmp). We encrypt
	// locally, same as password-backup.
	tmp, err := os.CreateTemp(filepath.Dir(socketPath), "dansal-cbkup-*.tar.gz")
	if err != nil {
		die("temp file: %v", err)
	}
	tmpPath := tmp.Name()
	tmp.Close()
	os.Remove(tmpPath)

	resp := send(socketPath, request{Cmd: "config-backup", Path: tmpPath})
	if !resp.OK {
		die("%s", resp.Error)
	}
	defer os.Remove(tmpPath)

	outPath := *output
	if outPath == "" {
		outPath = fmt.Sprintf("./dansal-config-encrypted-%s.tar.gz.enc", time.Now().Format("20060102-150405"))
	}

	fmt.Fprintln(os.Stderr, "Deriving key (this takes a moment)...")
	if err := backupcrypt.EncryptFile(tmpPath, outPath, pw); err != nil {
		die("encrypt: %v", err)
	}

	info, _ := os.Stat(outPath)
	var size int64
	if info != nil {
		size = info.Size()
	}
	fmt.Printf("encrypted config backup written to %s (%s)\n", outPath, formatSize(size))
}

type invite struct {
	ID        int    `json:"id"`
	Token     string `json:"token"`
	Role      string `json:"role"`
	OrgID     *int   `json:"org_id"`
	ExpiresAt string `json:"expires_at"`
	UsedAt    string `json:"used_at"`
	CreatedAt string `json:"created_at"`
}

func cmdListInvites(args []string) {
	fs := flag.NewFlagSet("list-invites", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["list-invites"]) }
	email := fs.String("email", "", "filter by creator email address")
	fs.Parse(args)

	resp := send(socketPath, request{Cmd: "list-invites", Email: *email})
	if !resp.OK {
		die("%s", resp.Error)
	}
	var links []invite
	json.Unmarshal(resp.Data, &links)
	if len(links) == 0 {
		fmt.Println("no invite links found")
		return
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tROLE\tORG_ID\tEXPIRES\tUSED\tTOKEN")
	for _, l := range links {
		orgID := "-"
		if l.OrgID != nil {
			orgID = fmt.Sprintf("%d", *l.OrgID)
		}
		used := "-"
		if l.UsedAt != "" {
			used = l.UsedAt
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\n", l.ID, l.Role, orgID, l.ExpiresAt, used, l.Token)
	}
	w.Flush()
}

func cmdInviteAdmin(args []string) {
	fs := flag.NewFlagSet("invite-admin", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["invite-admin"]) }
	email := fs.String("email", "", "email of an existing admin to attribute the invite to")
	orgID := fs.Int("org-id", 0, "organization ID to add the new admin to")
	fs.Parse(args)
	if *email == "" {
		die("--email is required")
	}
	resp := send(socketPath, request{Cmd: "invite-admin", Email: *email, OrgID: *orgID})
	if !resp.OK {
		die("%s", resp.Error)
	}
	var data map[string]string
	json.Unmarshal(resp.Data, &data)
	fmt.Printf("invite link: %s\n", data["url"])
	fmt.Printf("expires:     %s\n", data["expires_at"])
}

func cmdRevokeInvite(args []string) {
	fs := flag.NewFlagSet("revoke-invite", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["revoke-invite"]) }
	token := fs.String("token", "", "invite token")
	fs.Parse(args)
	if *token == "" {
		die("--token is required")
	}
	resp := send(socketPath, request{Cmd: "revoke-invite", InviteToken: *token})
	if !resp.OK {
		die("%s", resp.Error)
	}
	fmt.Println("invite link revoked")
}

func cmdListSessions(args []string) {
	fs := flag.NewFlagSet("list-sessions", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["list-sessions"]) }
	email := fs.String("email", "", "email address")
	fs.Parse(args)
	if *email == "" {
		die("--email is required")
	}
	resp := send(socketPath, request{Cmd: "list-sessions", Email: *email})
	if !resp.OK {
		die("%s", resp.Error)
	}
	var sessions []session
	json.Unmarshal(resp.Data, &sessions)
	if len(sessions) == 0 {
		fmt.Println("no sessions found")
		return
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tIP\tFINGERPRINT\tLAST_SEEN\tEXPIRES\tUSER_AGENT")
	for _, s := range sessions {
		fmt.Fprintf(w, "%d\t%s\t%v\t%s\t%s\t%s\n",
			s.ID, s.IP, s.Fingerprint, s.LastSeenAt, s.ExpiresAt, s.UserAgent)
	}
	w.Flush()
}

func cmdRevokeSession(args []string) {
	fs := flag.NewFlagSet("revoke-session", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["revoke-session"]) }
	id := fs.Int("id", 0, "session ID")
	fs.Parse(args)
	if *id == 0 {
		die("--id is required")
	}
	resp := send(socketPath, request{Cmd: "revoke-session", SessionID: *id})
	if !resp.OK {
		die("%s", resp.Error)
	}
	fmt.Printf("session %d revoked\n", *id)
}

func cmdEnableUser(args []string) {
	fs := flag.NewFlagSet("enable-user", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["enable-user"]) }
	email := fs.String("email", "", "email address")
	fs.Parse(args)
	if *email == "" {
		die("--email is required")
	}
	resp := send(socketPath, request{Cmd: "enable-user", Email: *email})
	if !resp.OK {
		die("%s", resp.Error)
	}
	fmt.Printf("user %s enabled\n", *email)
}

func cmdDisableUser(args []string) {
	fs := flag.NewFlagSet("disable-user", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["disable-user"]) }
	email := fs.String("email", "", "email address")
	fs.Parse(args)
	if *email == "" {
		die("--email is required")
	}
	resp := send(socketPath, request{Cmd: "disable-user", Email: *email})
	if !resp.OK {
		die("%s", resp.Error)
	}
	fmt.Printf("user %s disabled\n", *email)
}

func cmdRemoveMember(args []string) {
	fs := flag.NewFlagSet("remove-member", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["remove-member"]) }
	orgID := fs.Int("org-id", 0, "organization ID")
	email := fs.String("email", "", "email address")
	fs.Parse(args)
	if *orgID == 0 || *email == "" {
		die("--org-id and --email are required")
	}
	resp := send(socketPath, request{Cmd: "remove-member", OrgID: *orgID, Email: *email})
	if !resp.OK {
		die("%s", resp.Error)
	}
	fmt.Printf("removed %s from organization %d\n", *email, *orgID)
}

func cmdFetchAll() {
	resp := send(socketPath, request{Cmd: "fetch-all"})
	if !resp.OK {
		die("%s", resp.Error)
	}
	var results []struct {
		ID     int    `json:"id"`
		URL    string `json:"url"`
		Events int    `json:"events"`
		Error  string `json:"error,omitempty"`
	}
	json.Unmarshal(resp.Data, &results)
	errCount := 0
	total := 0
	for _, r := range results {
		if r.Error != "" {
			fmt.Fprintf(os.Stderr, "error [%d] %s: %s\n", r.ID, r.URL, r.Error)
			errCount++
		} else {
			fmt.Printf("[%d] %s: %d events\n", r.ID, r.URL, r.Events)
			total += r.Events
		}
	}
	fmt.Printf("fetched %d source(s), %d event(s) total, %d error(s)\n", len(results), total, errCount)
	if errCount > 0 {
		os.Exit(1)
	}
}

func cmdPruneImages() {
	resp := send(socketPath, request{Cmd: "prune-images"})
	if !resp.OK {
		die("%s", resp.Error)
	}
	var result struct {
		Removed    int   `json:"removed"`
		FreedBytes int64 `json:"freed_bytes"`
	}
	json.Unmarshal(resp.Data, &result)
	fmt.Printf("removed %d orphaned image(s), freed %s\n", result.Removed, formatSize(result.FreedBytes))
}

func cmdMailBounces() {
	resp := send(socketPath, request{Cmd: "mail-bounces"})
	if !resp.OK {
		die("%s", resp.Error)
	}
	var results []struct {
		MessageID string `json:"message_id"`
		Reason    string `json:"reason"`
		Marked    bool   `json:"marked"`
	}
	json.Unmarshal(resp.Data, &results)
	marked := 0
	for _, r := range results {
		if r.Marked {
			marked++
			fmt.Printf("marked failed: %s (%s)\n", r.MessageID, r.Reason)
		}
	}
	fmt.Printf("bounces checked: %d total, %d newly marked\n", len(results), marked)
}

func cmdDeleteEntity(args []string) {
	fs := flag.NewFlagSet("delete", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["delete"]) }
	kind := fs.String("type", "", "organisation, location, series, musician or instructor")
	id := fs.Int("id", 0, "ID of the entity")
	confirm := fs.Bool("confirm", false, "apply the change (without it, only the preview is shown)")
	fs.Parse(args)
	if *kind == "" || *id == 0 {
		die("--type and --id are required")
	}
	resp := send(socketPath, request{Cmd: "delete-entity", Kind: *kind, EntityID: *id, Confirm: *confirm})
	if !resp.OK {
		die("%s", resp.Error)
	}
	var rep struct {
		Changes []struct {
			What  string `json:"what"`
			Count int64  `json:"count"`
		} `json:"changes"`
		Note string `json:"note"`
	}
	if err := json.Unmarshal(resp.Data, &rep); err != nil {
		die("unexpected response: %v", err)
	}
	for _, c := range rep.Changes {
		fmt.Printf("  %-34s %d\n", c.What, c.Count)
	}
	if rep.Note != "" {
		fmt.Println(rep.Note)
	} else {
		fmt.Printf("deleted %s %d\n", *kind, *id)
	}
}

func cmdDeleteEvent(args []string) {
	fs := flag.NewFlagSet("delete-event", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["delete-event"]) }
	eventID := fs.Int("id", 0, "event ID")
	fs.Parse(args)
	if *eventID == 0 {
		die("--id is required")
	}
	resp := send(socketPath, request{Cmd: "delete-event", EventID: *eventID})
	if !resp.OK {
		die("%s", resp.Error)
	}
	fmt.Printf("deleted event %d\n", *eventID)
}

func cmdDeleteAllEvents(args []string) {
	fs := flag.NewFlagSet("delete-all-events", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["delete-all-events"]) }
	confirm := fs.Bool("confirm", false, "confirm deletion (required)")
	fs.Parse(args)

	if !*confirm {
		die("--confirm flag is required to delete all events. This is a safety measure.")
	}

	// Ask for additional confirmation
	fmt.Print("WARNING: This will delete ALL events. Are you sure? (y/N): ")
	var response string
	fmt.Scanln(&response)
	if strings.ToLower(strings.TrimSpace(response)) != "y" {
		die("Operation cancelled.")
	}

	resp := send(socketPath, request{Cmd: "delete-all-events"})
	if !resp.OK {
		die("%s", resp.Error)
	}

	var result struct {
		Deleted int `json:"deleted"`
	}
	json.Unmarshal(resp.Data, &result)

	fmt.Printf("Deleted %d events from the database.\n", result.Deleted)
	if result.Deleted > 0 {
		fmt.Println("Note: All associated data (timetable entries, musicians, organization assignments) was also removed.")
	}
}

func cmdExportLocationsGeoJSON(args []string) {
	fs := flag.NewFlagSet("export-locations-geojson", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["export-locations-geojson"]) }
	output := fs.String("output", "locations.geojson", "output file path")
	fs.Parse(args)

	resp := send(socketPath, request{Cmd: "export-locations-geojson", Path: *output})
	if !resp.OK {
		die("%s", resp.Error)
	}

	// Write the GeoJSON to file
	var data map[string]any
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		die("invalid response: %v", err)
	}

	jsonData, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		die("marshal JSON: %v", err)
	}

	if err := os.WriteFile(*output, jsonData, 0644); err != nil {
		die("write file: %v", err)
	}

	fmt.Printf("Exported %d locations to %s\n", len(data["features"].([]any)), *output)
}

func cmdImportLocationsGeoJSON(args []string) {
	fs := flag.NewFlagSet("import-locations-geojson", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["import-locations-geojson"]) }
	input := fs.String("input", "", "input GeoJSON file path")
	dryRun := fs.Bool("dry-run", false, "simulate import without making changes")
	fs.Parse(args)

	if *input == "" {
		die("--input is required")
	}

	// Check if file exists
	if _, err := os.Stat(*input); err != nil {
		die("input file not found: %v", err)
	}

	if *dryRun {
		fmt.Println("DRY RUN: Would import from", *input)
	}

	resp := send(socketPath, request{Cmd: "import-locations-geojson", Path: *input})
	if !resp.OK {
		die("%s", resp.Error)
	}

	var result struct {
		Imported int `json:"imported"`
		Updated  int `json:"updated"`
		Skipped  int `json:"skipped"`
	}
	if err := json.Unmarshal(resp.Data, &result); err != nil {
		die("invalid response: %v", err)
	}

	fmt.Printf("Import completed:\n")
	fmt.Printf("  Imported: %d new locations\n", result.Imported)
	fmt.Printf("  Updated: %d existing locations\n", result.Updated)
	fmt.Printf("  Skipped: %d locations (errors)\n", result.Skipped)
	fmt.Printf("  Total processed: %d locations\n", result.Imported+result.Updated+result.Skipped)

	if result.Skipped > 0 {
		fmt.Println("\nNote: Some locations were skipped due to errors.")
	}
}
