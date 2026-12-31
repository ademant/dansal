package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeUsersSocket serves list-users on a unix socket with users.
func fakeUsersSocket(t *testing.T, users []adminUser) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "wm")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "s.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			var req socketRequest
			json.NewDecoder(c).Decode(&req)
			data, _ := json.Marshal(users)
			json.NewEncoder(c).Encode(socketResponse{OK: req.Cmd == "list-users", Data: data})
			c.Close()
		}
	}()
	return path
}

func certRequest(cn string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "127.0.0.1:5555"
	r.Header.Set("X-Client-Verified", "SUCCESS")
	r.Header.Set("X-Client-DN", "CN="+cn+",O=dansal")
	return r
}

// #2385: a disabled admin's still-valid certificate must not open webmin.
func TestCertAuthRefusesDisabledAdmin(t *testing.T) {
	cfg := &Config{AdminSocket: fakeUsersSocket(t, []adminUser{
		{ID: 1, Email: "on@example.org", Role: "admin"},
		{ID: 2, Email: "off@example.org", Role: "admin", Disabled: true},
		{ID: 3, Email: "user@example.org", Role: "user"},
	})}
	if su := certAuthSession(cfg, certRequest("on@example.org")); su == nil || su.ID != 1 || !su.CertAuth {
		t.Errorf("enabled admin: %+v", su)
	}
	for _, cn := range []string{"off@example.org", "user@example.org", "nobody@example.org"} {
		if su := certAuthSession(cfg, certRequest(cn)); su != nil {
			t.Errorf("%s got a session: %+v", cn, su)
		}
	}
	// Still listed on the users page.
	users, err := listAdminUsers(cfg.AdminSocket)
	if err != nil || len(users) != 2 {
		t.Errorf("listAdminUsers = %v, %v; want both admins", users, err)
	}
}

// A cookie from an earlier certificate session does not outlive the
// admin's disabling: requireLogin drops it instead of letting it run out.
func TestRequireLoginDropsStaleCertCookie(t *testing.T) {
	cfg := &Config{AdminSocket: fakeUsersSocket(t, []adminUser{
		{ID: 2, Email: "off@example.org", Role: "admin", Disabled: true},
	})}
	rec := httptest.NewRecorder()
	startCertSession(rec, &SessionUser{ID: 2, Email: "off@example.org", Role: "admin", CertAuth: true})
	r := certRequest("off@example.org")
	for _, c := range rec.Result().Cookies() {
		r.AddCookie(c)
	}
	reached := false
	out := httptest.NewRecorder()
	requireLogin(cfg, func(http.ResponseWriter, *http.Request) { reached = true })(out, r)
	if reached {
		t.Fatal("disabled admin reached the handler through the old cert cookie")
	}
	if out.Code != http.StatusSeeOther || !strings.HasPrefix(out.Header().Get("Location"), "/login") {
		t.Errorf("got %d %q, want redirect to /login", out.Code, out.Header().Get("Location"))
	}
	cleared := false
	for _, c := range out.Result().Cookies() {
		if c.MaxAge < 0 || (c.Value == "" && !c.Expires.IsZero() && c.Expires.Before(time.Now())) {
			cleared = true
		}
	}
	if !cleared {
		t.Error("stale session cookie not cleared")
	}

	// The login page renders instead of bouncing back to "/" (no redirect
	// loop), even if the browser still sends the old cookie.
	r2 := certRequest("off@example.org")
	r2.URL.Path = "/login"
	for _, c := range rec.Result().Cookies() {
		r2.AddCookie(c)
	}
	lr := httptest.NewRecorder()
	loginPageHandler(cfg, loadTemplates())(lr, r2)
	if lr.Code != http.StatusOK {
		t.Errorf("login page: %d %q, want 200", lr.Code, lr.Header().Get("Location"))
	}
}

func writeTestCRL(t *testing.T, next time.Time, revoked int) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour * 24 * 800),
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign, BasicConstraintsValid: true, IsCA: true}
	der, _ := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	ca, _ := x509.ParseCertificate(der)
	var entries []x509.RevocationListEntry
	for i := range revoked {
		entries = append(entries, x509.RevocationListEntry{SerialNumber: big.NewInt(int64(i + 10)), RevocationTime: time.Now()})
	}
	crl, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{Number: big.NewInt(1), ThisUpdate: time.Now().Add(-2 * time.Hour), NextUpdate: next, RevokedCertificateEntries: entries}, ca, key)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "crl.pem")
	os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "X509 CRL", Bytes: crl}), 0644)
	return path
}

func TestReadCRLStatus(t *testing.T) {
	now := time.Now()
	if st := readCRLStatus(filepath.Join(t.TempDir(), "none.pem"), now); st != nil {
		t.Errorf("no CRL: %+v", st)
	}
	for _, tc := range []struct {
		name    string
		next    time.Time
		level   string
		wantErr bool
	}{
		{"fresh", now.Add(200 * 24 * time.Hour), "ok", false},
		{"soon", now.Add(10 * 24 * time.Hour), "warn", false},
		{"expired", now.Add(-time.Hour), "danger", true},
	} {
		st := readCRLStatus(writeTestCRL(t, tc.next, 2), now)
		if st == nil || st.Level != tc.level || (st.Error != "") != tc.wantErr || st.Revoked != 2 {
			t.Errorf("%s: %+v", tc.name, st)
		}
	}
	bad := filepath.Join(t.TempDir(), "crl.pem")
	os.WriteFile(bad, []byte("garbage"), 0644)
	if st := readCRLStatus(bad, now); st == nil || st.Error == "" {
		t.Errorf("garbage CRL: %+v", st)
	}
}

func TestCRLPathDefault(t *testing.T) {
	if got := (&Config{Instance: "prod"}).crlPath(); got != "/var/lib/dansal/prod/pki/crl.pem" {
		t.Error(got)
	}
	if got := (&Config{Instance: "prod", CRLPath: "/x/crl.pem"}).crlPath(); got != "/x/crl.pem" {
		t.Error(got)
	}
}
