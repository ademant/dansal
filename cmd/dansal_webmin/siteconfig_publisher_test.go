package main

import (
	"bytes"
	"database/sql"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// #2109: the publisher fields are saved; the type is Organization unless
// Person is chosen; the name is capped at 200 characters.
func TestSiteConfigPublisherSave(t *testing.T) {
	db, err := openWebDB(filepath.Join(t.TempDir(), "web.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	old := startPlaceSync
	startPlaceSync = func(*Config, *sql.DB, []string, bool) {}
	defer func() { startPlaceSync = old }()

	save := func(fields map[string]string) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		for k, v := range fields {
			mw.WriteField(k, v)
		}
		mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/site-config", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		siteConfigSaveHandler(&Config{}, db)(httptest.NewRecorder(), req)
	}
	save(map[string]string{"publisher_name": "  Balfolk Leipzig e. V. ", "publisher_type": "Organization", "publisher_url": " https://verein.example "})
	if getSiteSetting(db, "publisher_name") != "Balfolk Leipzig e. V." || getSiteSetting(db, "publisher_type") != "Organization" || getSiteSetting(db, "publisher_url") != "https://verein.example" {
		t.Error("organization publisher not saved")
	}
	save(map[string]string{"publisher_name": "Erika Muster", "publisher_type": "Person"})
	if getSiteSetting(db, "publisher_type") != "Person" || getSiteSetting(db, "publisher_url") != "" {
		t.Error("person publisher not saved")
	}
	save(map[string]string{"publisher_name": strings.Repeat("ä", 300), "publisher_type": "Robot"})
	if n := len([]rune(getSiteSetting(db, "publisher_name"))); n != 200 || getSiteSetting(db, "publisher_type") != "Organization" {
		t.Errorf("name %d runes, type %q", n, getSiteSetting(db, "publisher_type"))
	}
}
