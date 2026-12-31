package main

import (
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// testSession signs a user in and warms the credential cache.
func testSession(t *testing.T, userID int) string {
	t.Helper()
	token, _, err := createTokenInDB(userID, "test", "192.0.2.1", "", loginMethodPassword)
	if err != nil {
		t.Fatal(err)
	}
	if !sessionWorks(token) {
		t.Fatal("new session does not work")
	}
	return token
}

func sessionWorks(token string) bool {
	_, _, _, err := validateToken(token, "192.0.2.1")
	return err == nil
}

func passwordLogin(t *testing.T, email, password string) (int, any) {
	t.Helper()
	code, out := postJSON(t, login, "/api/v1/login", map[string]string{"email": email, "password": password})
	return code, out["error"]
}

const goodPassword = "a long enough passphrase 1"

// Every refused password login has the same status and text (#2384).
func TestLoginRefusalsLookAlike(t *testing.T) {
	setupLoginTest(t)
	insertLoginUser(t, "ann@example.org", "Ann", RoleUser, goodPassword)
	insertLoginUser(t, "admin@example.org", "Admin", RoleAdmin, goodPassword)
	insertLoginUser(t, "nopw@example.org", "NoPw", RoleUser, "")
	off := insertLoginUser(t, "off@example.org", "Off", RoleUser, goodPassword)
	db.Exec("UPDATE users SET disabled=1 WHERE id=?", off)
	for _, tc := range []struct{ email, password string }{
		{"ann@example.org", "wrong"},
		{"nobody@example.org", goodPassword},
		{"admin@example.org", goodPassword},
		{"nopw@example.org", goodPassword},
		{"off@example.org", goodPassword},
	} {
		if code, msg := passwordLogin(t, tc.email, tc.password); code != http.StatusUnauthorized || msg != "Invalid email or password" {
			t.Errorf("%s: %d %v", tc.email, code, msg)
		}
	}
	if code, msg := passwordLogin(t, "ann@example.org", goodPassword); code != http.StatusOK {
		t.Errorf("correct login: %d %v", code, msg)
	}
}

// Too many failures lock password login for a while, not the account.
func TestLoginLockIsTemporary(t *testing.T) {
	setupLoginTest(t)
	uid := insertLoginUser(t, "ann@example.org", "Ann", RoleUser, goodPassword)
	session := testSession(t, uid)
	lock := func() {
		for range config.Server.LoginMaxFailures {
			passwordLogin(t, "ann@example.org", "wrong")
		}
	}
	lock()
	if code, msg := passwordLogin(t, "ann@example.org", goodPassword); code != http.StatusUnauthorized || msg != "Invalid email or password" {
		t.Errorf("correct password while locked: %d %v", code, msg)
	}
	var disabled int
	db.QueryRow("SELECT disabled FROM users WHERE id=?", uid).Scan(&disabled)
	if disabled != 0 {
		t.Error("the lock disabled the account")
	}
	if !sessionWorks(session) {
		t.Error("the lock ended a running session")
	}

	// The window passes.
	past := time.Now().Add(-time.Duration(config.Server.LoginFailureWindowSecs+1) * time.Second).Unix()
	db.Exec("UPDATE users SET failed_login_since=?, locked_until=? WHERE id=?", past, time.Now().Unix()-1, uid)
	if code, _ := passwordLogin(t, "ann@example.org", "wrong"); code != http.StatusUnauthorized {
		t.Error("wrong password accepted")
	}
	if code, msg := passwordLogin(t, "ann@example.org", goodPassword); code != http.StatusOK {
		t.Errorf("correct password after the window: %d %v", code, msg)
	}

	// A used login link lifts the lock, an admin's enable-user too.
	lock()
	token, _, err := createMagicToken(uid)
	if err != nil {
		t.Fatal(err)
	}
	if code, out := postJSON(t, useMagicLogin, "/api/v1/login/magic/consume", map[string]string{"token": token}); code != http.StatusOK {
		t.Fatalf("magic login while locked: %d %v", code, out)
	}
	if code, _ := passwordLogin(t, "ann@example.org", goodPassword); code != http.StatusOK {
		t.Errorf("after the login link: %d", code)
	}
	lock()
	if res := adminEnableUser(adminRequest{Email: "ann@example.org"}); !res.OK {
		t.Fatal(res.Error)
	}
	if code, _ := passwordLogin(t, "ann@example.org", goodPassword); code != http.StatusOK {
		t.Errorf("after enable-user: %d", code)
	}

	// An admin's suspension never expires, whatever the counters say.
	if res := adminDisableUser(adminRequest{Email: "ann@example.org"}); !res.OK {
		t.Fatal(res.Error)
	}
	db.Exec("UPDATE users SET failed_login_count=99, failed_login_since=?, locked_until=? WHERE id=?", past, past, uid)
	if code, _ := passwordLogin(t, "ann@example.org", goodPassword); code != http.StatusUnauthorized {
		t.Errorf("suspended account signed in: %d", code)
	}
}

func TestLoginTOTPAndLimits(t *testing.T) {
	setupLoginTest(t)
	uid := insertLoginUser(t, "ann@example.org", "Ann", RoleUser, goodPassword)
	var hash string
	db.QueryRow("SELECT password_hash FROM users WHERE id=?", uid).Scan(&hash)
	if !strings.HasPrefix(hash, "$argon2id$") {
		t.Errorf("password stored as %.12s…, want argon2id", hash)
	}
	secret, err := totpNewSecret()
	if err != nil {
		t.Fatal(err)
	}
	db.Exec("UPDATE users SET totp_secret=? WHERE id=?", secret, uid)
	with := func(code string) (int, any) {
		status, out := postJSON(t, login, "/api/v1/login", map[string]string{"email": "ann@example.org", "password": goodPassword, "totp_code": code})
		return status, out["error"]
	}
	if code, msg := with(""); code != http.StatusUnauthorized || msg != "totp_required" {
		t.Errorf("no code: %d %v", code, msg)
	}
	if code, _ := with("000000"); code != http.StatusUnauthorized {
		t.Errorf("wrong code: %d", code)
	}
	code, err := totpGenerate(secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if n := inParallel(16, func(int) bool { return totpCheckAndMark(uid, secret, code, time.Now()) }); n != 1 {
		t.Errorf("one code accepted %d times", n)
	}
	if status, _ := with(code); status != http.StatusUnauthorized {
		t.Errorf("used code: %d", status)
	}

	withLoginLimiters(t, 2)
	for i, want := range []int{401, 401, 429} {
		if got, _ := passwordLogin(t, "nobody@example.org", "x"); got != want {
			t.Errorf("attempt %d: %d, want %d", i+1, got, want)
		}
	}
}

func TestMagicLoginHardening(t *testing.T) {
	setupLoginTest(t)
	uid := insertLoginUser(t, "ann@example.org", "Ann", RoleUser, "")
	unverified := insertLoginUser(t, "new@example.org", "New", RoleUser, "")
	db.Exec("UPDATE users SET email_verified=0 WHERE id=?", unverified)
	request := func(email string) int {
		code, _ := postJSON(t, requestMagicLogin, "/api/v1/login/magic", map[string]string{"email": email})
		return code
	}
	tokens := func() (n int) {
		db.QueryRow("SELECT COUNT(*) FROM magic_login_tokens").Scan(&n)
		return n
	}
	db.Exec("UPDATE users SET last_magic_sent_at=? WHERE id=?", time.Now().Unix(), uid)
	for _, email := range []string{"nobody@example.org", "new@example.org", "ann@example.org"} {
		if got := request(email); got != http.StatusNoContent {
			t.Errorf("%s: %d, want 204", email, got)
		}
	}
	if tokens() != 0 {
		t.Errorf("%d tokens created, want 0", tokens())
	}

	consume := func(token string) int {
		code, _ := postJSON(t, useMagicLogin, "/api/v1/login/magic/consume", map[string]string{"token": token})
		return code
	}
	token, _, err := createMagicToken(uid)
	if err != nil {
		t.Fatal(err)
	}
	var plain int
	db.QueryRow("SELECT COUNT(*) FROM magic_login_tokens WHERE token=?", token).Scan(&plain)
	if plain != 0 {
		t.Error("token stored in plain text")
	}
	if n := inParallel(8, func(int) bool { return consume(token) == http.StatusOK }); n != 1 {
		t.Errorf("one link signed in %d times", n)
	}
	if got := consume("made-up"); got != http.StatusNotFound {
		t.Errorf("made-up token: %d, want 404", got)
	}
	token, _, _ = createMagicToken(uid)
	db.Exec("UPDATE magic_login_tokens SET expires_at=?", time.Now().Unix()-1)
	if got := consume(token); got != http.StatusGone || tokens() != 0 {
		t.Errorf("expired link: %d with %d tokens left, want 410 and 0", got, tokens())
	}
	token, _, _ = createMagicToken(uid)
	db.Exec("UPDATE users SET disabled=1 WHERE id=?", uid)
	if got := consume(token); got != http.StatusForbidden {
		t.Errorf("suspended account: %d, want 403", got)
	}

	withLoginLimiters(t, 1)
	request("nobody@example.org")
	if got := request("nobody@example.org"); got != http.StatusTooManyRequests {
		t.Errorf("over the per-IP limit: %d, want 429", got)
	}
}

func TestSessionsAfterAccountChanges(t *testing.T) {
	setupLoginTest(t)
	uid := insertLoginUser(t, "ann@example.org", "Ann", RoleUser, goodPassword)
	current, other := testSession(t, uid), testSession(t, uid)
	change := func(token string, body map[string]any) int {
		code, _ := postJSON(t, func(w http.ResponseWriter, r *http.Request) {
			TokenMiddleware(http.HandlerFunc(changeOwnPassword)).ServeHTTP(w, r)
		}, "/api/v1/me/password", body, func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token) })
		return code
	}
	if got := change(current, map[string]any{"old_password": goodPassword, "new_password": "another long passphrase 2"}); got != http.StatusNoContent {
		t.Fatalf("password change: %d", got)
	}
	if !sessionWorks(current) || sessionWorks(other) {
		t.Errorf("after a password change: current works %v, other %v; want true, false", sessionWorks(current), sessionWorks(other))
	}
	db.Exec("INSERT INTO user_identities (user_id, issuer_url, subject) VALUES (?, 'https://idp.example', 's')", uid)
	other = testSession(t, uid)
	if got := change(current, map[string]any{"old_password": "another long passphrase 2", "remove": true}); got != http.StatusNoContent {
		t.Fatalf("password removal: %d", got)
	}
	if !sessionWorks(current) || sessionWorks(other) {
		t.Error("removing the password did not end exactly the other sessions")
	}

	// A new role counts at once, cached session or not.
	role := func() string {
		_, r, _, _ := validateToken(current, "192.0.2.1")
		return r
	}
	for _, want := range []string{RoleAdmin, RoleUser} {
		if res := adminSetRole(adminRequest{Email: "ann@example.org", Role: want}); !res.OK {
			t.Fatal(res.Error)
		}
		if got := role(); got != want {
			t.Errorf("role after set-role %s: %s", want, got)
		}
	}
	if res := adminSetRole(adminRequest{Email: "nobody@example.org", Role: RoleUser}); res.OK || res.Error != "user not found" {
		t.Errorf("set-role for an unknown user: %+v", res)
	}
	if res := adminDisableUser(adminRequest{Email: "ann@example.org"}); !res.OK || sessionWorks(current) {
		t.Errorf("a disabled user's session still works (%+v)", res)
	}

	// Client-made identity headers never reach a handler.
	r := httptest.NewRequest(http.MethodGet, "/x", nil)
	r.Header.Set("X-User-ID", "1")
	r.Header.Set("X-User-Role", RoleAdmin)
	r.Header.Set("X-Session-ID", "1")
	if callerIsAuthenticated(r) || r.Header.Get("X-User-ID")+r.Header.Get("X-User-Role")+r.Header.Get("X-Session-ID") != "" {
		t.Error("forged identity headers were kept")
	}
}

func TestCertLoginRefusesDisabledAdmin(t *testing.T) {
	setupLoginTest(t)
	uid := insertLoginUser(t, "admin@example.org", "Admin", RoleAdmin, "")
	call := func() int {
		code, _ := postJSON(t, certLogin, "/api/v1/cert-login", map[string]string{"email": "admin@example.org"}, func(r *http.Request) { r.RemoteAddr = "127.0.0.1:1" })
		return code
	}
	if got := call(); got != http.StatusOK {
		t.Fatalf("admin: %d", got)
	}
	db.Exec("UPDATE users SET disabled=1 WHERE id=?", uid)
	if got := call(); got != http.StatusForbidden {
		t.Errorf("disabled admin: %d, want 403", got)
	}
}

// Whether a key must sign its writes does not depend on the credential cache.
func TestSignatureCheckedWithWarmCache(t *testing.T) {
	setupLoginTest(t)
	oldKey := signingKey
	t.Cleanup(func() { signingKey = oldKey })
	signingKey, _ = hex.DecodeString(strings.Repeat("ab", 32))
	config.Server.Signing = RequestSigningConfig{Enabled: true, MaxSkewSecs: 300}

	uid := insertLoginUser(t, "pub@example.org", "Pub", RolePublisher, "")
	key, _ := generateAPIKey()
	const secret = "signing-secret"
	db.Exec("INSERT INTO api_keys (user_id, name, api_key, signing_secret_enc, require_signature) VALUES (?, 'k', ?, ?, 1)", uid, hashAPIKey(key), signingSecretEncrypt(secret))
	status := func(r *http.Request) int {
		r.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		TokenMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })).ServeHTTP(w, r)
		return w.Code
	}
	credentials.pruneByUserID(uid)
	for _, state := range []string{"cold", "warm", "warm again"} {
		if got := status(httptest.NewRequest(http.MethodPost, "/api/v1/events", strings.NewReader("{}"))); got != http.StatusUnauthorized {
			t.Errorf("unsigned write, %s cache: %d, want 401", state, got)
		}
		nonce, _ := generateToken(16)
		nonce = sha256Hex(nonce)[:32]
		if got := status(newSignedRequest(t, secret, http.MethodPost, "/api/v1/events", nonce, time.Now(), "{}")); got != http.StatusOK {
			t.Errorf("signed write, %s cache: %d, want 200", state, got)
		}
	}
}

func TestCreateAPIKeyNeedsSession(t *testing.T) {
	setupLoginTest(t)
	uid := insertLoginUser(t, "pub@example.org", "Pub", RolePublisher, "")
	key, _ := generateAPIKey()
	db.Exec("INSERT INTO api_keys (user_id, name, api_key) VALUES (?, 'k', ?)", uid, hashAPIKey(key))
	pinned, _, err := createPinnedTokenInDB(uid, "192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, credential string
		want             int
	}{
		{"API key", key, http.StatusForbidden},
		{"API key again (cached)", key, http.StatusForbidden},
		{"publisher token made from the key", pinned, http.StatusForbidden},
		{"session", testSession(t, uid), http.StatusCreated},
	} {
		code, out := postJSON(t, func(w http.ResponseWriter, r *http.Request) {
			TokenMiddleware(http.HandlerFunc(createAPIKey)).ServeHTTP(w, r)
		}, "/api/v1/apikeys", map[string]string{"name": "new"}, func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+tc.credential) })
		if code != tc.want {
			t.Errorf("%s: %d %v, want %d", tc.name, code, out, tc.want)
		}
	}
}

// Of redemptions that arrive together, one makes an account.
func TestInviteRedeemedOnce(t *testing.T) {
	setupLoginTest(t)
	admin := insertLoginUser(t, "admin@example.org", "Admin", RoleAdmin, "")
	res, err := db.Exec("INSERT INTO organizations (name) VALUES ('Org')")
	if err != nil {
		t.Fatal(err)
	}
	org64, _ := res.LastInsertId()
	org := int(org64)
	count := func(role string) (n int) {
		db.QueryRow("SELECT COUNT(*) FROM users WHERE role=?", role).Scan(&n)
		return n
	}
	for _, tc := range []struct {
		name, role string
		org        *int
		h          http.HandlerFunc
	}{
		{"user", RoleUser, nil, useInvite},
		{"publisher", RolePublisher, &org, redeemPublisherInvite},
	} {
		for round := range 3 {
			inv, err := createInviteRecord(admin, tc.role, "link", tc.org)
			if err != nil {
				t.Fatal(err)
			}
			before := count(tc.role)
			n := inParallel(8, func(i int) bool {
				code, out := postJSON(t, tc.h, "/x", map[string]string{"display_name": "u" + strconv.Itoa(round) + "-" + strconv.Itoa(i)},
					func(r *http.Request) { r.SetPathValue("token", inv.Token) })
				if code != http.StatusCreated && (code != http.StatusGone || out["error_code"] != "invite_used") {
					t.Errorf("%s: refused with %d %v, want 410 invite_used", tc.name, code, out)
				}
				return code == http.StatusCreated
			})
			if made := count(tc.role) - before; n != 1 || made != 1 {
				t.Errorf("%s: %d of 8 redemptions succeeded, %d accounts made; want 1 and 1", tc.name, n, made)
			}
		}
	}
	// A refused redemption leaves the invite usable.
	inv, _ := createInviteRecord(admin, RoleUser, "link", nil)
	code, _ := postJSON(t, useInvite, "/x", map[string]string{"display_name": "Admin"}, func(r *http.Request) { r.SetPathValue("token", inv.Token) })
	if code != http.StatusConflict || !isInviteUsable(inv.Token) {
		t.Errorf("taken name: %d, invite usable %v; want 409, true", code, isInviteUsable(inv.Token))
	}
}

// v74 on a database from before it: the columns appear and each identity gets
// the provider it can only have come from.
func TestLoginHardeningMigration(t *testing.T) {
	setupLoginTest(t)
	uid := insertLoginUser(t, "ann@example.org", "Ann", RoleUser, "")
	for _, q := range []string{
		"ALTER TABLE users DROP COLUMN locked_until",
		"ALTER TABLE user_identities DROP COLUMN provider_id",
		"INSERT INTO organizations (id, name) VALUES (1,'A'),(2,'B')",
		`INSERT INTO oidc_providers (id, org_id, issuer_url, client_id, client_secret, display_name) VALUES
			(1, 1, 'https://both.example', 'c', 's', 'org'), (2, NULL, 'https://both.example/', 'c', 's', 'instance'),
			(3, 1, 'https://one.example', 'c', 's', 'one'),
			(4, 1, 'https://two.example', 'c', 's', 'a'), (5, 2, 'https://two.example', 'c', 's', 'b')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	want := map[string]int{"https://both.example": 2, "https://one.example": 3, "https://two.example": 0, "https://gone.example": 0}
	for issuer := range want {
		db.Exec("INSERT INTO user_identities (user_id, issuer_url, subject) VALUES (?, ?, 's')", uid, issuer)
	}
	migrateDB()
	migrateDB() // again: must change nothing
	for issuer, provider := range want {
		var got int
		if err := db.QueryRow("SELECT COALESCE(provider_id,0) FROM user_identities WHERE issuer_url=?", issuer).Scan(&got); err != nil || got != provider {
			t.Errorf("%s: provider %d (%v), want %d", issuer, got, err, provider)
		}
	}
	if _, err := db.Exec("UPDATE users SET locked_until=NULL"); err != nil {
		t.Error(err)
	}
}
