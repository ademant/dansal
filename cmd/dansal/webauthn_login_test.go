package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ademant/dansal/internal/logging/logtest"
)

// TestPasskeyLoginChecks drives the real login handlers with a software
// authenticator (#2384): a correct assertion signs in, one wrong property
// gives 401, both with and without an identifier.
func TestPasskeyLoginChecks(t *testing.T) {
	setupLoginTest(t)
	uid := insertLoginUser(t, "ann@example.org", "Ann", RoleUser, "")
	other := insertLoginUser(t, "bob@example.org", "Bob", RoleUser, "")
	key := newSoftKey(t, uid, 32)
	key.store(t, uid, flagUP|flagUV)
	bobKey := newSoftKey(t, other, 32)
	bobKey.store(t, other, flagUP|flagUV)

	oldSession, oldChallenge := beginPasskeyLogin(t, "")
	_ = oldSession

	for _, tc := range []struct {
		name   string
		change func(c *ceremony)
		ok     bool
	}{
		{"correct", func(c *ceremony) {}, true},
		{"no user verification", func(c *ceremony) { c.Flags = flagUP }, true},
		{"signature of another key", func(c *ceremony) { c.Signer = bobKey.key }, false},
		{"wrong challenge", func(c *ceremony) { c.Challenge = b64(bytes.Repeat([]byte{7}, 32)) }, false},
		{"challenge of another session", func(c *ceremony) { c.Challenge = oldChallenge }, false},
		{"other site", func(c *ceremony) { c.Origin = "https://other.example" }, false},
		{"subdomain", func(c *ceremony) { c.Origin = "https://sub.dansal.example.com" }, false},
		{"parent domain", func(c *ceremony) { c.Origin = "https://example.com" }, false},
		{"plain http", func(c *ceremony) { c.Origin = "http://dansal.example.com" }, false},
		{"other RP ID", func(c *ceremony) { c.RPID = "other.example" }, false},
		{"parent RP ID", func(c *ceremony) { c.RPID = "example.com" }, false},
		{"registration type", func(c *ceremony) { c.Type = "webauthn.create" }, false},
		{"unknown type", func(c *ceremony) { c.Type = "nonsense" }, false},
		{"no user presence", func(c *ceremony) { c.Flags = flagUV }, false},
		{"backup eligible changed", func(c *ceremony) { c.Flags |= flagBE }, false},
		{"backed up but not eligible", func(c *ceremony) { c.Flags |= flagBS }, false},
		{"cross-origin frame", func(c *ceremony) {
			c.Client = map[string]any{"crossOrigin": true, "topOrigin": "https://other.example"}
		}, false},
		{"unknown credential", func(c *ceremony) { c.ID = bytes.Repeat([]byte{9}, 32) }, false},
		{"credential of another account", func(c *ceremony) { c.ID = bobKey.id }, false},
	} {
		for _, identifier := range []string{"", "ann@example.org"} {
			session, challenge := beginPasskeyLogin(t, identifier)
			c := key.newCeremony("webauthn.get", challenge)
			tc.change(&c)
			code, out := finishPasskeyLogin(t, session, c.assertion())
			want := http.StatusUnauthorized
			if tc.ok {
				want = http.StatusOK
			}
			if code != want {
				t.Errorf("%s (identifier %q): status %d %v, want %d", tc.name, identifier, code, out, want)
			}
			if tc.ok && int(out["user_id"].(float64)) != uid {
				t.Errorf("%s: signed in as %v, want %d", tc.name, out["user_id"], uid)
			}
		}
	}

	// A foreign user handle never leads to the account it names.
	session, challenge := beginPasskeyLogin(t, "")
	c := key.newCeremony("webauthn.get", challenge)
	c.Handle = userHandle(other)
	if code, _ := finishPasskeyLogin(t, session, c.assertion()); code != http.StatusUnauthorized {
		t.Errorf("foreign user handle, discoverable: status %d, want 401", code)
	}
	session, challenge = beginPasskeyLogin(t, "ann@example.org")
	c = key.newCeremony("webauthn.get", challenge)
	c.Handle = userHandle(other)
	if code, out := finishPasskeyLogin(t, session, c.assertion()); code == http.StatusOK && int(out["user_id"].(float64)) != uid {
		t.Errorf("foreign user handle, identifier: signed in as %v", out["user_id"])
	}
}

// Finishing is one-time, also for requests that arrive together.
func TestPasskeyLoginSessionUsedOnce(t *testing.T) {
	setupLoginTest(t)
	uid := insertLoginUser(t, "ann@example.org", "Ann", RoleUser, "")
	key := newSoftKey(t, uid, 16)
	key.store(t, uid, flagUP|flagUV)

	for range 5 {
		session, challenge := beginPasskeyLogin(t, "")
		assertion := key.newCeremony("webauthn.get", challenge).assertion()
		if n := inParallel(8, func(int) bool {
			code, _ := finishPasskeyLogin(t, session, assertion)
			return code == http.StatusOK
		}); n != 1 {
			t.Fatalf("%d of 8 parallel finishes signed in, want 1", n)
		}
		if code, _ := finishPasskeyLogin(t, session, assertion); code != http.StatusBadRequest {
			t.Errorf("used session: status %d, want 400", code)
		}
	}
}

// The begin answer has the same status and shape for every identifier, and
// the placeholder credential is stable per identifier.
func TestPasskeyLoginBeginRevealsNothing(t *testing.T) {
	setupLoginTest(t)
	uid := insertLoginUser(t, "ann@example.org", "Ann", RoleUser, "")
	newSoftKey(t, uid, 32).store(t, uid, flagUP|flagUV)
	admin := insertLoginUser(t, "admin@example.org", "Admin", RoleAdmin, "")
	newSoftKey(t, admin, 32).store(t, admin, flagUP|flagUV)
	off := insertLoginUser(t, "off@example.org", "Off", RoleUser, "")
	newSoftKey(t, off, 32).store(t, off, flagUP|flagUV)
	db.Exec("UPDATE users SET disabled=1 WHERE id=?", off)
	insertLoginUser(t, "nokey@example.org", "NoKey", RoleUser, "")
	db.Exec("DROP INDEX IF EXISTS idx_users_display_name_unique")
	insertLoginUser(t, "twin1@example.org", "Twin", RoleUser, "")
	insertLoginUser(t, "twin2@example.org", "Twin", RoleUser, "")

	keysOf := func(m map[string]any) string {
		var ks []string
		for k := range m {
			ks = append(ks, k)
		}
		slices.Sort(ks)
		return strings.Join(ks, ",")
	}
	shape := func(identifier string) (string, string) {
		code, out := postJSON(t, webauthnLoginBegin, "/api/v1/auth/webauthn/login/begin", map[string]string{"email": identifier})
		if code != http.StatusOK {
			t.Fatalf("%s: status %d %v", identifier, code, out)
		}
		pk := publicKeyOptions(t, out)
		allow, _ := pk["allowCredentials"].([]any)
		if len(allow) != 1 {
			t.Fatalf("%s: allowCredentials = %v, want one", identifier, allow)
		}
		cred := allow[0].(map[string]any)
		uv, _ := pk["userVerification"].(string)
		return keysOf(out) + "|" + keysOf(pk) + "|" + keysOf(cred) + "|" + uv, cred["id"].(string)
	}
	want, _ := shape("ann@example.org")
	for _, id := range []string{"admin@example.org", "off@example.org", "nokey@example.org", "nobody@example.org", "Twin", "no such name"} {
		got, credID := shape(id)
		if got != want {
			t.Errorf("%s: answer looks like %q, an existing account's like %q", id, got, want)
		}
		if _, again := shape(id); again != credID {
			t.Errorf("%s: credential ID changed between calls", id)
		}
	}
	_, a := shape("nobody@example.org")
	if _, b := shape(" NOBODY@example.org "); a != b {
		t.Error("placeholder depends on case or spaces")
	}
	if _, b := shape("nobody2@example.org"); a == b {
		t.Error("two identifiers share a placeholder")
	}

	// Finishing for a placeholder is the same 401 as a wrong passkey.
	refusal := func(identifier string) (int, any) {
		session, challenge := beginPasskeyLogin(t, identifier)
		return func() (int, any) {
			code, out := finishPasskeyLogin(t, session, newSoftKey(t, 1, 32).newCeremony("webauthn.get", challenge).assertion())
			return code, out["error"]
		}()
	}
	wantCode, wantMsg := refusal("ann@example.org")
	if wantCode != http.StatusUnauthorized {
		t.Fatalf("wrong passkey: status %d", wantCode)
	}
	for _, id := range []string{"nobody@example.org", "nokey@example.org", "off@example.org", "Twin"} {
		if code, msg := refusal(id); code != wantCode || msg != wantMsg {
			t.Errorf("%s: finish answers %d %v, want %d %v", id, code, msg, wantCode, wantMsg)
		}
	}
}

func TestPasskeyLoginAccountRules(t *testing.T) {
	setupLoginTest(t)
	admin := insertLoginUser(t, "admin@example.org", "Admin", RoleAdmin, "")
	adminKey := newSoftKey(t, admin, 32)
	adminKey.store(t, admin, flagUP|flagUV)
	off := insertLoginUser(t, "off@example.org", "Off", RoleUser, "")
	offKey := newSoftKey(t, off, 32)
	offKey.store(t, off, flagUP|flagUV)
	db.Exec("UPDATE users SET disabled=1 WHERE id=?", off)

	for _, tc := range []struct {
		name, email string
		key         *softKey
		flags       byte
		status      int
		code        any
	}{
		{"admin without PIN", "admin@example.org", adminKey, flagUP, http.StatusForbidden, waErrUVRequired},
		{"admin with PIN", "admin@example.org", adminKey, flagUP | flagUV, http.StatusOK, nil},
		{"disabled account", "off@example.org", offKey, flagUP | flagUV, http.StatusForbidden, waErrDisabled},
	} {
		for _, identifier := range []string{"", tc.email} {
			session, challenge := beginPasskeyLogin(t, identifier)
			c := tc.key.newCeremony("webauthn.get", challenge)
			c.Flags = tc.flags
			code, out := finishPasskeyLogin(t, session, c.assertion())
			if code != tc.status || out["error_code"] != tc.code {
				t.Errorf("%s (identifier %q): %d %v, want %d %v", tc.name, identifier, code, out, tc.status, tc.code)
			}
		}
	}
}

// A signature counter that does not increase refuses the login and leaves the
// stored counter alone; authenticators that always report 0 are unaffected.
func TestPasskeyLoginCounter(t *testing.T) {
	setupLoginTest(t)
	uid := insertLoginUser(t, "ann@example.org", "Ann", RoleUser, "")
	key := newSoftKey(t, uid, 32)
	key.counter = 10
	key.store(t, uid, flagUP|flagUV)
	for _, identifier := range []string{"", "ann@example.org"} {
		for _, step := range []struct {
			counter uint32
			status  int
			stored  uint32
		}{{11, 200, 11}, {3, 401, 11}, {11, 401, 11}, {10, 401, 11}, {12, 200, 12}} {
			db.Exec("UPDATE webauthn_credentials SET sign_count=? WHERE user_id=?", map[bool]uint32{true: 10, false: 11}[step.counter == 11 && step.status == 200], uid)
			rec := logtest.Capture(t)
			session, challenge := beginPasskeyLogin(t, identifier)
			c := key.newCeremony("webauthn.get", challenge)
			c.Counter = step.counter
			code, out := finishPasskeyLogin(t, session, c.assertion())
			if code != step.status {
				t.Errorf("counter %d (identifier %q): status %d %v, want %d", step.counter, identifier, code, out, step.status)
			}
			var stored uint32
			db.QueryRow("SELECT sign_count FROM webauthn_credentials WHERE user_id=?", uid).Scan(&stored)
			if stored != step.stored {
				t.Errorf("counter %d: stored counter %d, want %d", step.counter, stored, step.stored)
			}
			if step.status == 401 && len(rec.Containing("did not increase")) == 0 {
				t.Errorf("counter %d: no warning logged", step.counter)
			}
		}
	}
}

func TestPasskeyLoginRateLimit(t *testing.T) {
	setupLoginTest(t)
	withLoginLimiters(t, 2)
	begin := func(identifier, ip string) int {
		code, _ := postJSON(t, webauthnLoginBegin, "/api/v1/auth/webauthn/login/begin", map[string]string{"email": identifier}, func(r *http.Request) {
			r.RemoteAddr = "127.0.0.1:1"
			r.Header.Set("X-Forwarded-For", ip)
		})
		return code
	}
	for i, want := range []int{200, 200, 429} {
		if got := begin("nobody@example.org", "192.0.2.1"); got != want {
			t.Errorf("begin %d with identifier: %d, want %d", i+1, got, want)
		}
	}
	if got := begin("nobody@example.org", "192.0.2.2"); got != http.StatusOK {
		t.Errorf("another visitor: %d, want 200", got)
	}
	for i := range 2 * passkeyBeginFactor {
		if got := begin("", "192.0.2.1"); got != http.StatusOK {
			t.Fatalf("begin %d without identifier: %d, want 200", i+1, got)
		}
	}
	if got := begin("", "192.0.2.1"); got != http.StatusTooManyRequests {
		t.Errorf("begin without identifier over its own limit: %d, want 429", got)
	}
	code, _ := postJSON(t, webauthnLoginFinish, "/api/v1/auth/webauthn/login/finish?session_id=x", nil, func(r *http.Request) {
		r.RemoteAddr = "127.0.0.1:1"
		r.Header.Set("X-Forwarded-For", "192.0.2.1")
	})
	if code != http.StatusTooManyRequests {
		t.Errorf("finish over the limit: %d, want 429", code)
	}
}

// registerPasskey runs the ceremony of a signed-in user.
func registerPasskey(t *testing.T, userID int, role string, key *softKey, flags byte) (status int, options map[string]any) {
	t.Helper()
	asUser := func(r *http.Request) {
		r.Header.Set("X-User-ID", strconv.Itoa(userID))
		r.Header.Set("X-User-Role", role)
	}
	code, out := postJSON(t, webauthnUserRegisterBegin, "/api/v1/me/webauthn/register/begin", nil, asUser)
	if code != http.StatusOK {
		t.Fatalf("register begin: %d %v", code, out)
	}
	options = publicKeyOptions(t, out)
	c := key.newCeremony("webauthn.create", options["challenge"].(string))
	c.Flags = flags
	code, _ = postJSON(t, webauthnUserRegisterFinish, "/api/v1/me/webauthn/register/finish?session_id="+out["session_id"].(string), key.attestation(c), asUser)
	return code, options
}

func TestPasskeyRegistration(t *testing.T) {
	setupLoginTest(t)
	admin := insertLoginUser(t, "admin@example.org", "Admin", RoleAdmin, "")
	ann := insertLoginUser(t, "ann@example.org", "Ann", RoleUser, "")
	bob := insertLoginUser(t, "bob@example.org", "Bob", RoleUser, "")

	code, opts := registerPasskey(t, admin, RoleAdmin, newSoftKey(t, admin, 32), flagUP)
	if sel, _ := opts["authenticatorSelection"].(map[string]any); sel["userVerification"] != "required" {
		t.Errorf("admin registration options ask for %v", sel)
	}
	if code != http.StatusBadRequest {
		t.Errorf("admin passkey without PIN: status %d, want 400", code)
	}
	if code, _ := registerPasskey(t, admin, RoleAdmin, newSoftKey(t, admin, 32), flagUP|flagUV); code != http.StatusCreated {
		t.Errorf("admin passkey with PIN: status %d, want 201", code)
	}
	key := newSoftKey(t, ann, 1023)
	if code, _ := registerPasskey(t, ann, RoleUser, key, flagUP); code != http.StatusCreated {
		t.Errorf("credential ID of 1023 bytes: status %d, want 201", code)
	}
	if code, _ := registerPasskey(t, ann, RoleUser, newSoftKey(t, ann, 1024), flagUP); code == http.StatusCreated {
		t.Error("credential ID of 1024 bytes was accepted")
	}
	// Registering a known credential ID for another account, with the same or
	// another key, must not take it over.
	same := &softKey{key: key.key, id: key.id, handle: userHandle(bob)}
	foreign := newSoftKey(t, bob, 32)
	foreign.id = key.id
	for name, k := range map[string]*softKey{"same key": same, "other key": foreign} {
		if code, _ := registerPasskey(t, bob, RoleUser, k, flagUP); code == http.StatusCreated {
			t.Errorf("%s: credential ID of another account was accepted", name)
		}
	}
	var owner int
	db.QueryRow("SELECT user_id FROM webauthn_credentials WHERE credential_id=?", key.id).Scan(&owner)
	if owner != ann {
		t.Errorf("credential belongs to user %d, want %d", owner, ann)
	}
}

// An invited passkey account is disabled until finish consumed the invite,
// and a new begin replaces the placeholder of the last one.
func TestPasskeyInvitePlaceholder(t *testing.T) {
	setupLoginTest(t)
	admin := insertLoginUser(t, "admin@example.org", "Admin", RoleAdmin, "")
	inv, err := createInviteRecord(admin, RoleUser, "link", nil)
	if err != nil {
		t.Fatal(err)
	}
	call := func(h http.HandlerFunc, target string, body any) (int, map[string]any) {
		return postJSON(t, h, target, body, func(r *http.Request) { r.SetPathValue("token", inv.Token) })
	}
	begin := func() (string, string) {
		code, out := call(webauthnInviteBegin, "/x", map[string]string{"display_name": "Newcomer"})
		if code != http.StatusOK {
			t.Fatalf("begin: %d %v", code, out)
		}
		return out["session_id"].(string), publicKeyOptions(t, out)["challenge"].(string)
	}
	users := func(where string) (n int) {
		db.QueryRow("SELECT COUNT(*) FROM users WHERE display_name='Newcomer' AND " + where).Scan(&n)
		return n
	}
	first, _ := begin()
	session, challenge := begin()
	if users("disabled=1") != 1 || users("disabled=0") != 0 {
		t.Fatalf("after two begins: %d disabled, %d enabled accounts, want 1 and 0", users("disabled=1"), users("disabled=0"))
	}
	key := newSoftKey(t, 0, 32)
	att := key.attestation(key.newCeremony("webauthn.create", challenge))
	if code, _ := call(webauthnInviteFinish, "/x?session_id="+first, att); code != http.StatusBadRequest {
		t.Errorf("replaced ceremony: status %d, want 400", code)
	}
	if code, out := call(webauthnInviteFinish, "/x?session_id="+session, att); code != http.StatusCreated {
		t.Fatalf("finish: %d %v", code, out)
	}
	if users("disabled=0") != 1 || users("disabled=1") != 0 {
		t.Error("the account is not enabled after finish")
	}
	if isInviteUsable(inv.Token) {
		t.Error("invite still usable")
	}
}

// Deleting a passkey ends the other sessions, not the current one.
func TestPasskeyDeleteEndsOtherSessions(t *testing.T) {
	setupLoginTest(t)
	uid := insertLoginUser(t, "ann@example.org", "Ann", RoleUser, "a long enough passphrase 1")
	newSoftKey(t, uid, 32).store(t, uid, flagUP)
	current, other := testSession(t, uid), testSession(t, uid)
	var credID int
	db.QueryRow("SELECT id FROM webauthn_credentials").Scan(&credID)
	r := httptest.NewRequest(http.MethodDelete, "/x", nil)
	r.Header.Set("Authorization", "Bearer "+current)
	r.SetPathValue("id", strconv.Itoa(credID))
	w := httptest.NewRecorder()
	TokenMiddleware(http.HandlerFunc(webauthnUserCredentialDelete)).ServeHTTP(w, r)
	if w.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	if !sessionWorks(current) || sessionWorks(other) {
		t.Errorf("current session works: %v, other: %v; want true, false", sessionWorks(current), sessionWorks(other))
	}
}
