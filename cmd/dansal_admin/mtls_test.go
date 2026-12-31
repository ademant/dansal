package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// testCA writes a CA key + certificate into a temp PKI dir (2048 bits to
// keep the test fast).
func testCA(t *testing.T) (string, *x509.Certificate, *rsa.PrivateKey) {
	t.Helper()
	dir := t.TempDir()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(10 * 365 * 24 * time.Hour),
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign, BasicConstraintsValid: true, IsCA: true}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := writePEM(filepath.Join(dir, "ca.key"), "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(key)); err != nil {
		t.Fatal(err)
	}
	if err := writePEM(filepath.Join(dir, "ca.crt"), "CERTIFICATE", der); err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(der)
	return dir, ca, key
}

// #2385: empty CRL with the CA, revoke adds the serial, renewal moves
// nextUpdate and keeps the entries, the due check only fires near expiry.
func TestCRLLifecycle(t *testing.T) {
	dir, ca, key := testCA(t)
	now := time.Now()

	if due, err := crlRenewalDue(dir, 60, now); err != nil || !due {
		t.Errorf("CA without CRL: due=%v err=%v, want due", due, err)
	}
	if err := regenerateCRL(dir, ca, key, nil); err != nil { // what mtls-init does
		t.Fatal(err)
	}
	crl, err := loadCRL(dir)
	if err != nil || crl == nil || len(crl.RevokedCertificateEntries) != 0 {
		t.Fatalf("empty CRL: %v %v", crl, err)
	}
	if err := crl.CheckSignatureFrom(ca); err != nil {
		t.Errorf("CRL not signed by the CA: %v", err)
	}
	if fi, _ := os.Stat(filepath.Join(dir, "crl.pem")); fi.Mode().Perm() != 0644 {
		t.Errorf("crl.pem mode %v, want 0644 (nginx reads it)", fi.Mode().Perm())
	}

	serial := big.NewInt(4242)
	if err := revokeSerial(dir, ca, key, serial, now); err != nil {
		t.Fatal(err)
	}
	if err := revokeSerial(dir, ca, key, serial, now); !errors.Is(err, errAlreadyRevoked) {
		t.Errorf("second revoke: %v, want errAlreadyRevoked", err)
	}
	crl, _ = loadCRL(dir)
	if !revokedSerials(crl)["4242"] || len(crl.RevokedCertificateEntries) != 1 {
		t.Fatalf("serial not in CRL: %v", crl.RevokedCertificateEntries)
	}

	if due, _ := crlRenewalDue(dir, 60, now); due {
		t.Error("fresh CRL reported due")
	}
	later := now.Add(crlValidity - 30*24*time.Hour)
	if due, _ := crlRenewalDue(dir, 60, later); !due {
		t.Error("CRL 30 days before expiry not reported due")
	}

	old := crl.NextUpdate
	time.Sleep(1100 * time.Millisecond) // CRL times have second resolution
	if err := renewCRL(dir, ca, key); err != nil {
		t.Fatal(err)
	}
	crl, _ = loadCRL(dir)
	if !crl.NextUpdate.After(old) {
		t.Errorf("nextUpdate %v not after %v", crl.NextUpdate, old)
	}
	if !revokedSerials(crl)["4242"] || len(crl.RevokedCertificateEntries) != 1 {
		t.Errorf("renewal lost entries: %v", crl.RevokedCertificateEntries)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".crl-*")); len(left) != 0 {
		t.Errorf("temp files left: %v", left)
	}
}

func TestCRLRenewalDueWithoutCA(t *testing.T) {
	if due, err := crlRenewalDue(t.TempDir(), 60, time.Now()); due || err != nil {
		t.Errorf("no CA: due=%v err=%v", due, err)
	}
}
