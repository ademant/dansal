package main

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// #2005: /llms.txt uses the effective public site name (webmin site_name
// first, like page titles and the WebSite JSON-LD) and lists the main public
// landing pages and feeds.
func TestLlmsTxt(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	db.Exec(`INSERT INTO site_settings (key, value) VALUES ('site_name', 'Balfolk Kalender')`)
	old := siteCfg
	defer func() { siteCfg = old }()
	siteCfg = newSiteSettingsCache(db)

	rec := httptest.NewRecorder()
	llmsTxtHandler(&Config{Domain: "cal.example", SiteName: "dansal"})(rec, httptest.NewRequest(http.MethodGet, "/llms.txt", nil))
	body := rec.Body.String()
	if !strings.HasPrefix(body, "# Balfolk Kalender\n") {
		t.Errorf("title line = %q, want the webmin site name", strings.SplitN(body, "\n", 2)[0])
	}
	for _, path := range []string{"/)", "/festivals)", "/cities)", "/musicians)", "/organizations)", "/help)", "/sitemap.xml)", "/feed/events.ics)", "/feed/events.rss)"} {
		if !strings.Contains(body, "](https://cal.example"+path) {
			t.Errorf("llms.txt missing link to %s", strings.TrimSuffix(path, ")"))
		}
	}
	if strings.Contains(body, "%!") {
		t.Errorf("format error in output: %s", body)
	}
}
