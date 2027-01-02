package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// withLoginLimiters gives the per-IP login limiters a limit for one test.
func withLoginLimiters(t *testing.T, limit int) {
	t.Helper()
	oldLogin, oldBegin := loginRateLimiter.p.Load(), passkeyBeginLimiter.p.Load()
	t.Cleanup(func() {
		loginRateLimiter.set(oldLogin)
		passkeyBeginLimiter.set(oldBegin)
	})
	loginRateLimiter.set(NewRateLimiter(limit, time.Minute))
	passkeyBeginLimiter.set(NewRateLimiter(limit*passkeyBeginFactor, time.Minute))
}

// setupLoginTest points db at a file database (parallel requests need several
// connections on one database), sets a login config and high rate limits, and
// starts the relying party for https://dansal.example.com.
func setupLoginTest(t *testing.T) {
	t.Helper()
	oldDB, oldConfig, oldWA, oldOrigin := db, conf(), wauthn, waMainOrigin
	t.Cleanup(func() {
		db = oldDB
		setConf(oldConfig)
		wauthn = oldWA
		waMainOrigin = oldOrigin
	})

	conn, err := sql.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "calendar.db")+"?_journal_mode=WAL&_busy_timeout=20000&_txlock=immediate&_foreign_keys=on")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	db = conn
	if err := createTables(); err != nil {
		t.Fatalf("createTables: %v", err)
	}
	migrateDB()

	setConf(&Config{})
	conf().Server.BaseURL = "https://dansal.example.com"
	conf().Server.InviteSigningKeyPath = filepath.Join(t.TempDir(), "invite_signing_key.pem")
	conf().Server.InviteExpiryHours = 48
	conf().Server.InvitePublisherExpiryMinutes = 30
	conf().Server.LoginMaxFailures = 3
	conf().Server.LoginFailureWindowSecs = 600
	conf().Server.MagicLoginExpirySecs = 900
	conf().Server.MagicLoginRateSecs = 10
	if err := loadOrGenerateInviteSigningKey(); err != nil {
		t.Fatal(err)
	}
	withLoginLimiters(t, 10000)
	initWebAuthn()
	if wauthn == nil {
		t.Fatal("webauthn not initialised")
	}
}

// insertLoginUser creates an account; password may be empty.
func insertLoginUser(t *testing.T, email, name, role, password string) int {
	t.Helper()
	hash, err := hashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	var id int
	if err := db.QueryRow("INSERT INTO users (email, display_name, role, password_hash, email_verified) VALUES (?, ?, ?, ?, 1) RETURNING id",
		email, name, role, hash).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// postJSON calls h with body as JSON and decodes the answer.
func postJSON(t *testing.T, h http.HandlerFunc, target string, body any, prep ...func(*http.Request)) (int, map[string]any) {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, target, bytes.NewReader(b))
	r.Header.Set("Content-Type", "application/json")
	for _, p := range prep {
		p(r)
	}
	w := httptest.NewRecorder()
	h(w, r)
	out := map[string]any{}
	json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

// inParallel runs f n times at once and returns the number of true results.
func inParallel(n int, f func(i int) bool) int {
	var wg sync.WaitGroup
	start := make(chan struct{})
	hits := make([]bool, n)
	for i := range n {
		wg.Go(func() {
			<-start
			hits[i] = f(i)
		})
	}
	close(start)
	wg.Wait()
	count := 0
	for _, h := range hits {
		if h {
			count++
		}
	}
	return count
}

const (
	flagUP = 0x01
	flagUV = 0x04
	flagBE = 0x08
	flagBS = 0x10
	flagAT = 0x40
)

// softKey is a software authenticator holding one ES256 credential.
type softKey struct {
	key     *ecdsa.PrivateKey
	id      []byte
	handle  []byte
	counter uint32
}

func newSoftKey(t *testing.T, userID, idLen int) *softKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := make([]byte, idLen)
	rand.Read(id)
	return &softKey{key: key, id: id, handle: userHandle(userID)}
}

// cose returns the public key as a COSE_Key (EC2, ES256, P-256).
func (k *softKey) cose() []byte {
	pub, _ := k.key.PublicKey.Bytes() // 0x04 || X || Y
	out := []byte{0xa5, 0x01, 0x02, 0x03, 0x26, 0x20, 0x01, 0x21, 0x58, 0x20}
	out = append(out, pub[1:33]...)
	out = append(out, 0x22, 0x58, 0x20)
	return append(out, pub[33:]...)
}

// store saves the credential for userID as if it had been registered with flags.
func (k *softKey) store(t *testing.T, userID int, flags byte) {
	t.Helper()
	if _, err := db.Exec("INSERT INTO webauthn_credentials (user_id, credential_id, public_key, sign_count, aaguid, flags) VALUES (?, ?, ?, ?, ?, ?)",
		userID, k.id, k.cose(), k.counter, make([]byte, 16), flags); err != nil {
		t.Fatal(err)
	}
}

// ceremony is what one response says; the zero value of each field is replaced
// by the correct one in newCeremony, tests then change what they are about.
type ceremony struct {
	Type      string
	Challenge string
	Origin    string
	RPID      string
	Flags     byte
	Counter   uint32
	Handle    []byte
	ID        []byte
	Client    map[string]any // extra clientDataJSON members
	Signer    *ecdsa.PrivateKey
}

func (k *softKey) newCeremony(typ, challenge string) ceremony {
	return ceremony{
		Type: typ, Challenge: challenge, Origin: "https://dansal.example.com", RPID: "dansal.example.com",
		Flags: flagUP | flagUV, Counter: k.counter, Handle: k.handle, ID: k.id, Signer: k.key,
	}
}

func (c ceremony) clientData() []byte {
	m := map[string]any{"type": c.Type, "challenge": c.Challenge, "origin": c.Origin, "crossOrigin": false}
	for k, v := range c.Client {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return b
}

func (c ceremony) authData() []byte {
	rp := sha256.Sum256([]byte(c.RPID))
	out := append(rp[:], c.Flags)
	return binary.BigEndian.AppendUint32(out, c.Counter)
}

var b64 = base64.RawURLEncoding.EncodeToString

// assertion builds the JSON navigator.credentials.get() would lead to.
func (c ceremony) assertion() map[string]any {
	client, auth := c.clientData(), c.authData()
	clientHash := sha256.Sum256(client)
	digest := sha256.Sum256(append(append([]byte{}, auth...), clientHash[:]...))
	sig, _ := ecdsa.SignASN1(rand.Reader, c.Signer, digest[:])
	resp := map[string]any{"clientDataJSON": b64(client), "authenticatorData": b64(auth), "signature": b64(sig)}
	if c.Handle != nil {
		resp["userHandle"] = b64(c.Handle)
	}
	return map[string]any{"id": b64(c.ID), "rawId": b64(c.ID), "type": "public-key", "response": resp}
}

// attestation builds the JSON navigator.credentials.create() would lead to,
// with attestation format "none".
func (k *softKey) attestation(c ceremony) map[string]any {
	c.Flags |= flagAT
	auth := append(c.authData(), make([]byte, 16)...)
	auth = binary.BigEndian.AppendUint16(auth, uint16(len(c.ID)))
	auth = append(append(auth, c.ID...), k.cose()...)
	obj := []byte{0xa3, 0x63, 'f', 'm', 't', 0x64, 'n', 'o', 'n', 'e', 0x67, 'a', 't', 't', 'S', 't', 'm', 't', 0xa0, 0x68, 'a', 'u', 't', 'h', 'D', 'a', 't', 'a', 0x59}
	obj = append(binary.BigEndian.AppendUint16(obj, uint16(len(auth))), auth...)
	return map[string]any{"id": b64(c.ID), "rawId": b64(c.ID), "type": "public-key",
		"response": map[string]any{"clientDataJSON": b64(c.clientData()), "attestationObject": b64(obj)}}
}

// publicKeyOptions returns the publicKey part of a begin answer.
func publicKeyOptions(t *testing.T, answer map[string]any) map[string]any {
	t.Helper()
	opts, _ := answer["options"].(map[string]any)
	pk, _ := opts["publicKey"].(map[string]any)
	if pk == nil {
		t.Fatalf("no publicKey options in %v", answer)
	}
	return pk
}

// beginPasskeyLogin starts a login ("" = discoverable).
func beginPasskeyLogin(t *testing.T, identifier string) (session, challenge string) {
	t.Helper()
	code, out := postJSON(t, webauthnLoginBegin, "/api/v1/auth/webauthn/login/begin", map[string]string{"email": identifier})
	if code != http.StatusOK {
		t.Fatalf("begin for %q: status %d %v", identifier, code, out)
	}
	return out["session_id"].(string), publicKeyOptions(t, out)["challenge"].(string)
}

func finishPasskeyLogin(t *testing.T, session string, assertion map[string]any) (int, map[string]any) {
	t.Helper()
	return postJSON(t, webauthnLoginFinish, "/api/v1/auth/webauthn/login/finish?session_id="+session, assertion)
}
