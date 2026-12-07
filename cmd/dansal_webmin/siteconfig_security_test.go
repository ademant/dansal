package main

import (
	"bytes"
	"database/sql"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
)

// #2019: the security contact is saved only as a valid RFC 9116 URI; an
// invalid one keeps the stored value and is reported in the flash message.
func TestSiteConfigSecurityContactValidation(t *testing.T) {
	db, err := openWebDB(filepath.Join(t.TempDir(), "web.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	old := startPlaceSync
	startPlaceSync = func(*Config, *sql.DB, []string, bool) {}
	defer func() { startPlaceSync = old }()

	save := func(contact string) string {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		mw.WriteField("security_contact", contact)
		mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/site-config", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		rec := httptest.NewRecorder()
		siteConfigSaveHandler(&Config{}, db)(rec, req)
		u, _ := url.Parse(rec.Header().Get("Location"))
		return u.Query().Get("flash")
	}
	for _, tc := range []struct{ in, stored string }{
		{"security@example.org", "mailto:security@example.org"},
		{"tel:+49-30-1234567", "tel:+49-30-1234567"},
		{"https://example.org/security", "https://example.org/security"},
		{"mailto:sec@example.org", "mailto:sec@example.org"},
	} {
		if flash := save(tc.in); flash != "Settings saved" {
			t.Errorf("%q: flash %q", tc.in, flash)
		}
		if got := getSiteSetting(db, "security_contact"); got != tc.stored {
			t.Errorf("%q stored as %q, want %q", tc.in, got, tc.stored)
		}
	}
	for _, in := range []string{"http://example.org/security", "gopher://example.org", "not an address"} {
		flash := save(in)
		if !strings.Contains(flash, "security contact (kept unchanged)") {
			t.Errorf("%q: flash %q, want a rejection", in, flash)
		}
		if got := getSiteSetting(db, "security_contact"); got != "mailto:sec@example.org" {
			t.Errorf("%q overwrote the stored contact: %q", in, got)
		}
	}
	if flash := save(""); flash != "Settings saved" || getSiteSetting(db, "security_contact") != "" {
		t.Error("clearing the contact must still work")
	}
}
