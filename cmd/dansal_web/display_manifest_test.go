package main

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
)

// #2129: each configured screen gets its own full-screen manifest whose
// start_url (and id) is /display with the same query.
func TestDisplayManifest(t *testing.T) {
	db := initDB(":memory:")
	t.Cleanup(func() { db.Close() })
	oldSite := siteCfg
	t.Cleanup(func() { siteCfg = oldSite })
	siteCfg = newSiteSettingsCache(db)
	h := displayManifestHandler(&Config{Domain: "example.org", SiteName: `Bal "Folk"`})
	get := func(q string) displayManifest {
		t.Helper()
		rec := httptest.NewRecorder()
		h(rec, httptest.NewRequest("GET", "/display/manifest.json"+q, nil))
		if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/manifest+json" {
			t.Fatalf("%s: %d %s", q, rec.Code, rec.Header().Get("Content-Type"))
		}
		var m displayManifest
		if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
			t.Fatalf("%s: invalid JSON: %v\n%s", q, err, rec.Body.String())
		}
		return m
	}

	m := get("?org=org-one&mode=list&tag=bal-folk&seconds=12")
	if m.StartURL != "/display?org=org-one&mode=list&tag=bal-folk&seconds=12" || m.ID != m.StartURL {
		t.Errorf("start_url %q id %q", m.StartURL, m.ID)
	}
	if m.Display != "fullscreen" || len(m.DisplayOverride) == 0 || m.DisplayOverride[0] != "fullscreen" || m.Scope != "/display" {
		t.Errorf("display %q override %v scope %q", m.Display, m.DisplayOverride, m.Scope)
	}
	if m.ShortName != `Bal "Folk"` || len(m.Icons) != 3 {
		t.Errorf("name %q icons %d", m.ShortName, len(m.Icons))
	}

	if m := get(""); m.StartURL != "/display" {
		t.Errorf("no query: start_url %q", m.StartURL)
	}
	// Whatever the query says, start_url stays a same-origin /display path.
	if m := get("?x=%2F%2Fevil.example%2F&org=a%22b"); m.StartURL != "/display?x=%2F%2Fevil.example%2F&org=a%22b" {
		t.Errorf("start_url %q", m.StartURL)
	}
}
