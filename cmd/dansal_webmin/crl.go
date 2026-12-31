package main

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

// crlWarnDays: below this many days before the CRL's nextUpdate, webmin
// warns. nginx (ssl_crl) refuses every client certificate once nextUpdate has
// passed, which locks all admins out of webmin (#2385). dansal-crl@.timer
// renews the CRL long before that (dansal_admin mtls-crl-renew --due).
const crlWarnDays = 30

// CRLStatus is the state of the instance's certificate revocation list.
type CRLStatus struct {
	Path       string
	NextUpdate time.Time
	DaysLeft   int
	Revoked    int
	Level      string // ok | warn | danger
	Error      string
}

// crlPath is the CRL nginx checks client certificates against: crl_path in
// webmin.yaml, else crl.pem in the instance's default PKI dir (dansal_admin's
// pkiDir: <dir of db_path>/pki).
func (c *Config) crlPath() string {
	if c.CRLPath != "" {
		return c.CRLPath
	}
	if c.Instance != "" {
		return filepath.Join("/var/lib/dansal", c.Instance, "pki", "crl.pem")
	}
	return "/var/lib/dansal/pki/crl.pem"
}

// readCRLStatus reads the CRL at path. nil when there is none (no mTLS CA on
// this instance).
func readCRLStatus(path string, now time.Time) *CRLStatus {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	st := &CRLStatus{Path: path, Level: "danger"}
	if err != nil {
		st.Error = err.Error()
		return st
	}
	block, _ := pem.Decode(data)
	if block == nil {
		st.Error = "no PEM block"
		return st
	}
	crl, err := x509.ParseRevocationList(block.Bytes)
	if err != nil {
		st.Error = err.Error()
		return st
	}
	st.NextUpdate = crl.NextUpdate
	st.Revoked = len(crl.RevokedCertificateEntries)
	st.DaysLeft = int(crl.NextUpdate.Sub(now).Hours() / 24)
	switch {
	case !now.Before(crl.NextUpdate):
		st.Error = "expired — nginx refuses every client certificate"
	case st.DaysLeft < crlWarnDays:
		st.Level = "warn"
	default:
		st.Level = "ok"
	}
	return st
}

// logCRLStatus writes a warning to the log when the CRL is unreadable,
// expired or about to expire.
func logCRLStatus(st *CRLStatus) {
	if st == nil {
		return
	}
	const fix = "run: dansal_admin mtls-crl-renew (or check dansal-crl@ timer)"
	switch {
	case st.Error != "":
		logging.Errorf("certificate revocation list %s: %s; %s", st.Path, st.Error, fix)
	case st.Level == "warn":
		logging.Warnf("certificate revocation list %s expires %s (%d days); %s",
			st.Path, st.NextUpdate.UTC().Format("2006-01-02"), st.DaysLeft, fix)
	}
}

// watchCRL logs the CRL state at start and once a day.
func watchCRL(cfg *Config) {
	for {
		logCRLStatus(readCRLStatus(cfg.crlPath(), time.Now()))
		time.Sleep(24 * time.Hour)
	}
}

func (s *CRLStatus) String() string {
	if s == nil {
		return "no CRL"
	}
	return fmt.Sprintf("%s: next update %s (%d days, %s)", s.Path, s.NextUpdate.Format(time.RFC3339), s.DaysLeft, s.Level)
}
