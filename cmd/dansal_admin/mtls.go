package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"golang.org/x/term"
	"gopkg.in/yaml.v2"
	"software.sslmate.com/src/go-pkcs12"
)

const defaultPKIDir = "/var/lib/dansal/pki"

func pkiDir() string {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return defaultPKIDir
	}
	var cfg struct {
		Server struct {
			PKIDir string `yaml:"pki_dir"`
			DBPath string `yaml:"db_path"`
		} `yaml:"server"`
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return defaultPKIDir
	}
	if cfg.Server.PKIDir != "" {
		return cfg.Server.PKIDir
	}
	if cfg.Server.DBPath != "" {
		return filepath.Join(filepath.Dir(cfg.Server.DBPath), "pki")
	}
	return defaultPKIDir
}

func writePEM(path, pemType string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	return pem.Encode(f, &pem.Block{Type: pemType, Bytes: data})
}

// readPassphrase prompts on stderr and reads a passphrase without echo.
func readPassphrase(prompt string) ([]byte, error) {
	fmt.Fprint(os.Stderr, prompt)
	pass, err := term.ReadPassword(int(syscall.Stdin))
	fmt.Fprintln(os.Stderr)
	return pass, err
}

// writeEncryptedPEM encrypts data with AES-256-CBC under passphrase and writes
// a PEM file with the standard Proc-Type/DEK-Info encryption headers.
func writeEncryptedPEM(path, pemType string, data, passphrase []byte) error {
	//lint:ignore SA1019 existing encrypted ca.key files use RFC 1423 PEM encryption and the standard library has no replacement; the key never leaves the admin host
	block, err := x509.EncryptPEMBlock(rand.Reader, pemType, data, passphrase, x509.PEMCipherAES256)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	return pem.Encode(f, block)
}

func loadCACert(dir string) (*x509.Certificate, *rsa.PrivateKey, error) {
	keyPEM, err := os.ReadFile(filepath.Join(dir, "ca.key"))
	if err != nil {
		return nil, nil, fmt.Errorf("read ca.key: %w", err)
	}
	block, _ := pem.Decode(keyPEM)
	if block == nil {
		return nil, nil, fmt.Errorf("invalid ca.key PEM")
	}

	keyDER := block.Bytes
	//lint:ignore SA1019 existing encrypted ca.key files use RFC 1423 PEM encryption and the standard library has no replacement; the key never leaves the admin host
	if x509.IsEncryptedPEMBlock(block) {
		passphrase, err := readPassphrase("CA key passphrase: ")
		if err != nil {
			return nil, nil, fmt.Errorf("read passphrase: %w", err)
		}
		//lint:ignore SA1019 existing encrypted ca.key files use RFC 1423 PEM encryption and the standard library has no replacement; the key never leaves the admin host
		keyDER, err = x509.DecryptPEMBlock(block, passphrase)
		if err != nil {
			return nil, nil, fmt.Errorf("decrypt ca.key (wrong passphrase?): %w", err)
		}
	}

	caKey, err := x509.ParsePKCS1PrivateKey(keyDER)
	if err != nil {
		return nil, nil, fmt.Errorf("parse ca.key: %w", err)
	}

	certPEM, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
	if err != nil {
		return nil, nil, fmt.Errorf("read ca.crt: %w", err)
	}
	block, _ = pem.Decode(certPEM)
	if block == nil {
		return nil, nil, fmt.Errorf("invalid ca.crt PEM")
	}
	caCert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, nil, fmt.Errorf("parse ca.crt: %w", err)
	}
	return caCert, caKey, nil
}

func loadCRL(dir string) (*x509.RevocationList, error) {
	data, err := os.ReadFile(filepath.Join(dir, "crl.pem"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, nil
	}
	return x509.ParseRevocationList(block.Bytes)
}

func revokedSerials(crl *x509.RevocationList) map[string]bool {
	out := make(map[string]bool)
	if crl == nil {
		return out
	}
	for _, rc := range crl.RevokedCertificateEntries {
		out[rc.SerialNumber.String()] = true
	}
	return out
}

// crlValidity is how long a freshly signed CRL is valid (its nextUpdate).
// nginx (ssl_crl) refuses every client certificate once that has passed, so
// dansal-crl@.timer re-signs it long before that
// (mtls-crl-renew --due 60, #2385).
const crlValidity = 365 * 24 * time.Hour

// crlEntries returns the revoked certificates of crl (nil: none).
func crlEntries(crl *x509.RevocationList) []pkix.RevokedCertificate {
	if crl == nil {
		return nil
	}
	out := make([]pkix.RevokedCertificate, 0, len(crl.RevokedCertificateEntries))
	for _, rc := range crl.RevokedCertificateEntries {
		out = append(out, pkix.RevokedCertificate{SerialNumber: rc.SerialNumber, RevocationTime: rc.RevocationTime})
	}
	return out
}

var errAlreadyRevoked = errors.New("already revoked")

// revokeSerial adds serial to the CRL in dir and re-signs it.
func revokeSerial(dir string, caCert *x509.Certificate, caKey *rsa.PrivateKey, serial *big.Int, now time.Time) error {
	existingCRL, err := loadCRL(dir)
	if err != nil {
		return fmt.Errorf("read CRL: %w", err)
	}
	entries := crlEntries(existingCRL)
	for _, rc := range entries {
		if rc.SerialNumber.Cmp(serial) == 0 {
			return errAlreadyRevoked
		}
	}
	entries = append(entries, pkix.RevokedCertificate{SerialNumber: serial, RevocationTime: now})
	return regenerateCRL(dir, caCert, caKey, entries)
}

// renewCRL re-signs the CRL in dir with a new nextUpdate, keeping its entries.
func renewCRL(dir string, caCert *x509.Certificate, caKey *rsa.PrivateKey) error {
	crl, err := loadCRL(dir)
	if err != nil {
		return fmt.Errorf("read CRL: %w", err)
	}
	return regenerateCRL(dir, caCert, caKey, crlEntries(crl))
}

// crlRenewalDue reports whether the CRL in dir expires within days (or is
// missing while a CA exists). No CA → nothing to renew.
func crlRenewalDue(dir string, days int, now time.Time) (bool, error) {
	if _, err := os.Stat(filepath.Join(dir, "ca.crt")); os.IsNotExist(err) {
		return false, nil
	}
	crl, err := loadCRL(dir)
	if err != nil {
		return false, err
	}
	if crl == nil {
		return true, nil
	}
	return !now.Add(time.Duration(days) * 24 * time.Hour).Before(crl.NextUpdate), nil
}

func regenerateCRL(dir string, caCert *x509.Certificate, caKey *rsa.PrivateKey, revoked []pkix.RevokedCertificate) error {
	entries := make([]x509.RevocationListEntry, len(revoked))
	for i, rc := range revoked {
		entries[i] = x509.RevocationListEntry{
			SerialNumber:   rc.SerialNumber,
			RevocationTime: rc.RevocationTime,
		}
	}
	now := time.Now()
	tpl := &x509.RevocationList{
		Number:                    big.NewInt(now.Unix()),
		ThisUpdate:                now,
		NextUpdate:                now.Add(crlValidity),
		RevokedCertificateEntries: entries,
	}
	der, err := x509.CreateRevocationList(rand.Reader, tpl, caCert, caKey)
	if err != nil {
		return err
	}
	// Written to a temp file and renamed into place: nginx (and the
	// dansal-crl-reload@.path unit watching the file) must never see half a
	// CRL (#2385).
	f, err := os.CreateTemp(dir, ".crl-*.pem")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := pem.Encode(f, &pem.Block{Type: "X509 CRL", Bytes: der}); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(0644); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "crl.pem"))
}

// nginxReloadHint is printed after the CRL changed: nginx reads ssl_crl only
// on start/reload.
const nginxReloadHint = "  nginx reads the CRL only on reload: dansal-crl-reload@<instance>.path does it\n" +
	"  automatically when enabled, otherwise run: sudo systemctl reload nginx\n"

func cmdMTLSInit(args []string) {
	fs := flag.NewFlagSet("mtls-init", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["mtls-init"]) }
	encryptKey := fs.Bool("encrypt-key", false, "protect the CA private key with a passphrase (prompted interactively)")
	fs.Parse(args)

	dir := pkiDir()
	crtPath := filepath.Join(dir, "ca.crt")

	if _, err := os.Stat(crtPath); err == nil {
		die("CA already exists at %s — use mtls-ca-cert to view it", crtPath)
	}

	if err := os.MkdirAll(filepath.Join(dir, "issued"), 0750); err != nil {
		die("create pki dir: %v", err)
	}

	var passphrase []byte
	if *encryptKey {
		p1, err := readPassphrase("CA key passphrase: ")
		if err != nil {
			die("read passphrase: %v", err)
		}
		p2, err := readPassphrase("Confirm passphrase: ")
		if err != nil {
			die("read passphrase: %v", err)
		}
		if string(p1) != string(p2) {
			die("passphrases do not match")
		}
		if len(p1) == 0 {
			die("passphrase must not be empty when --encrypt-key is set")
		}
		passphrase = p1
	}

	fmt.Fprintln(os.Stderr, "Generating RSA-4096 CA key (this takes a moment)...")
	caKey, err := rsa.GenerateKey(rand.Reader, 4096)
	if err != nil {
		die("generate CA key: %v", err)
	}

	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	now := time.Now()
	tpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   "dansal CA",
			Organization: []string{"dansal"},
		},
		NotBefore:             now,
		NotAfter:              now.Add(10 * 365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &caKey.PublicKey, caKey)
	if err != nil {
		die("create CA cert: %v", err)
	}

	keyPath := filepath.Join(dir, "ca.key")
	keyDER := x509.MarshalPKCS1PrivateKey(caKey)
	if len(passphrase) > 0 {
		if err := writeEncryptedPEM(keyPath, "RSA PRIVATE KEY", keyDER, passphrase); err != nil {
			die("write ca.key: %v", err)
		}
	} else {
		if err := writePEM(keyPath, "RSA PRIVATE KEY", keyDER); err != nil {
			die("write ca.key: %v", err)
		}
	}
	if err := writePEM(filepath.Join(dir, "ca.crt"), "CERTIFICATE", caDER); err != nil {
		die("write ca.crt: %v", err)
	}

	// Create empty CRL
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		die("parse new CA cert: %v", err)
	}
	if err := regenerateCRL(dir, caCert, caKey, nil); err != nil {
		die("create initial CRL: %v", err)
	}

	fmt.Printf("CA initialised.\n  CA cert: %s\n  CA key:  %s\n  CRL:     %s\n",
		filepath.Join(dir, "ca.crt"),
		filepath.Join(dir, "ca.key"),
		filepath.Join(dir, "crl.pem"),
	)
}

func cmdMTLSIssue(args []string) {
	fs := flag.NewFlagSet("mtls-issue", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["mtls-issue"]) }
	email := fs.String("email", "", "email address (CN of the cert)")
	days := fs.Int("days", 3*365, "validity in days")
	password := fs.String("password", "", "PKCS12 import password (empty = no password)")
	fs.Parse(args)

	if *email == "" {
		die("--email is required")
	}

	dir := pkiDir()
	caCert, caKey, err := loadCACert(dir)
	if err != nil {
		die("load CA: %v", err)
	}

	fmt.Fprintln(os.Stderr, "Generating RSA-2048 client key...")
	clientKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		die("generate key: %v", err)
	}

	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	now := time.Now()
	tpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   *email,
			Organization: []string{"dansal"},
		},
		NotBefore:   now,
		NotAfter:    now.Add(time.Duration(*days) * 24 * time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	certDER, err := x509.CreateCertificate(rand.Reader, tpl, caCert, &clientKey.PublicKey, caKey)
	if err != nil {
		die("create cert: %v", err)
	}
	clientCert, _ := x509.ParseCertificate(certDER)

	issuedDir := filepath.Join(dir, "issued")
	if err := os.MkdirAll(issuedDir, 0750); err != nil {
		die("create issued dir: %v", err)
	}

	keyPath := filepath.Join(issuedDir, *email+".key")
	crtPath := filepath.Join(issuedDir, *email+".crt")
	p12Path := filepath.Join(issuedDir, *email+".p12")

	if err := writePEM(keyPath, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(clientKey)); err != nil {
		die("write key: %v", err)
	}
	if err := writePEM(crtPath, "CERTIFICATE", certDER); err != nil {
		die("write cert: %v", err)
	}

	p12Data, err := pkcs12.Legacy.Encode(clientKey, clientCert, []*x509.Certificate{caCert}, *password)
	if err != nil {
		die("encode p12: %v", err)
	}
	if err := os.WriteFile(p12Path, p12Data, 0600); err != nil {
		die("write p12: %v", err)
	}

	fmt.Printf("Issued cert for %q.\n  Key:  %s\n  Cert: %s\n  P12:  %s\n  Expiry: %s\n",
		*email, keyPath, crtPath, p12Path, clientCert.NotAfter.Format("2006-01-02"))

	// Ensure a matching admin user exists so cert auth works immediately.
	resp := send(socketPath, request{Cmd: "list-users"})
	if !resp.OK {
		fmt.Fprintf(os.Stderr, "  warning: could not check users (%s) — create admin user manually if needed\n", resp.Error)
		return
	}
	var users []user
	json.Unmarshal(resp.Data, &users)
	for _, u := range users {
		if u.Email == *email {
			if u.Role != "admin" {
				fmt.Fprintf(os.Stderr, "  warning: user %q exists but has role %q — cert auth requires role=admin\n", *email, u.Role)
			} else {
				fmt.Printf("  Admin user %q already exists.\n", *email)
			}
			return
		}
	}
	cr := send(socketPath, request{Cmd: "create-user", Email: *email, Role: "admin"})
	if !cr.OK {
		fmt.Fprintf(os.Stderr, "  warning: could not create admin user (%s) — create it manually\n", cr.Error)
		return
	}
	fmt.Printf("  Created admin user %q (no password — cert auth only).\n", *email)
}

func cmdMTLSRevoke(args []string) {
	fs := flag.NewFlagSet("mtls-revoke", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["mtls-revoke"]) }
	email := fs.String("email", "", "email address whose cert to revoke")
	fs.Parse(args)

	if *email == "" {
		die("--email is required")
	}

	dir := pkiDir()
	caCert, caKey, err := loadCACert(dir)
	if err != nil {
		die("load CA: %v", err)
	}

	crtPath := filepath.Join(dir, "issued", *email+".crt")
	certPEM, err := os.ReadFile(crtPath)
	if err != nil {
		die("read cert %s: %v", crtPath, err)
	}
	block, _ := pem.Decode(certPEM)
	if block == nil {
		die("invalid cert PEM at %s", crtPath)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		die("parse cert: %v", err)
	}

	switch err := revokeSerial(dir, caCert, caKey, cert.SerialNumber, time.Now()); {
	case errors.Is(err, errAlreadyRevoked):
		die("cert for %q is already revoked", *email)
	case err != nil:
		die("regenerate CRL: %v", err)
	}

	fmt.Printf("Revoked cert for %q (serial %s). CRL updated.\n", *email, cert.SerialNumber)
	fmt.Print(nginxReloadHint)
}

// cmdMTLSCRLRenew re-signs the CRL with a new nextUpdate, keeping every
// revocation (#2385). With --due N it does nothing unless the CRL expires
// within N days — what dansal-crl@.timer runs. The due check reads only
// crl.pem, so an encrypted CA key is asked for only when a renewal is due.
func cmdMTLSCRLRenew(args []string) {
	fs := flag.NewFlagSet("mtls-crl-renew", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["mtls-crl-renew"]) }
	due := fs.Int("due", 0, "only renew when the CRL expires within this many days (0 = always)")
	fs.Parse(args)

	dir := pkiDir()
	if *due > 0 {
		ok, err := crlRenewalDue(dir, *due, time.Now())
		if err != nil {
			die("read CRL: %v", err)
		}
		if !ok {
			fmt.Printf("CRL in %s not due for renewal.\n", dir)
			return
		}
	}
	caCert, caKey, err := loadCACert(dir)
	if err != nil {
		die("load CA: %v", err)
	}
	if err := renewCRL(dir, caCert, caKey); err != nil {
		die("renew CRL: %v", err)
	}
	crl, _ := loadCRL(dir)
	fmt.Printf("CRL renewed: %s, valid until %s, %d revoked.\n",
		filepath.Join(dir, "crl.pem"), crl.NextUpdate.Format("2006-01-02"), len(crl.RevokedCertificateEntries))
	fmt.Print(nginxReloadHint)
}

func cmdMTLSList(args []string) {
	dir := pkiDir()
	issuedDir := filepath.Join(dir, "issued")

	crl, _ := loadCRL(dir)
	revoked := revokedSerials(crl)

	entries, err := os.ReadDir(issuedDir)
	if err != nil {
		if os.IsNotExist(err) {
			fmt.Println("No certs issued yet.")
			return
		}
		die("read issued dir: %v", err)
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "USERNAME\tSERIAL\tISSUED\tEXPIRY\tSTATUS")
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".crt") {
			continue
		}
		username := strings.TrimSuffix(e.Name(), ".crt")
		certPEM, err := os.ReadFile(filepath.Join(issuedDir, e.Name()))
		if err != nil {
			continue
		}
		block, _ := pem.Decode(certPEM)
		if block == nil {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			continue
		}
		status := "valid"
		if revoked[cert.SerialNumber.String()] {
			status = "REVOKED"
		} else if time.Now().After(cert.NotAfter) {
			status = "expired"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n",
			username,
			cert.SerialNumber.String(),
			cert.NotBefore.Format("2006-01-02"),
			cert.NotAfter.Format("2006-01-02"),
			status,
		)
	}
	w.Flush()
	if crl != nil {
		fmt.Printf("\nCRL valid until %s.\n", crl.NextUpdate.Format("2006-01-02"))
	}
}

func cmdMTLSCACert(args []string) {
	dir := pkiDir()
	data, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
	if err != nil {
		die("read ca.crt: %v", err)
	}
	os.Stdout.Write(data)
}
