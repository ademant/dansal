package webcommon

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	_ "github.com/mattn/go-sqlite3"
)

// TestClientIP_OnlyTrustsForwardedHeadersFromLoopback covers #1534: a direct
// (non-loopback) connection must never have its X-Forwarded-For/X-Real-IP
// honoured, since those are otherwise trivially spoofable to defeat
// IP-keyed rate limiting. Only a request whose actual TCP peer is loopback
// (i.e. relayed by the local nginx reverse proxy) gets them trusted.
func TestClientIP_OnlyTrustsForwardedHeadersFromLoopback(t *testing.T) {
	tests := []struct {
		name       string
		remoteAddr string
		xff        string
		xRealIP    string
		want       string
	}{
		{
			name:       "direct connection ignores spoofed X-Forwarded-For",
			remoteAddr: "203.0.113.5:1234",
			xff:        "9.9.9.9",
			want:       "203.0.113.5",
		},
		{
			name:       "direct connection ignores spoofed X-Real-IP",
			remoteAddr: "203.0.113.5:1234",
			xRealIP:    "9.9.9.9",
			want:       "203.0.113.5",
		},
		{
			name:       "loopback peer (reverse proxy) honours X-Forwarded-For",
			remoteAddr: "127.0.0.1:54321",
			xff:        "198.51.100.7, 10.0.0.1",
			want:       "198.51.100.7",
		},
		{
			name:       "loopback peer honours X-Real-IP when no XFF",
			remoteAddr: "127.0.0.1:54321",
			xRealIP:    "198.51.100.7",
			want:       "198.51.100.7",
		},
		{
			name:       "loopback peer with no forwarded headers falls back to peer",
			remoteAddr: "127.0.0.1:54321",
			want:       "127.0.0.1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = tt.remoteAddr
			if tt.xff != "" {
				r.Header.Set("X-Forwarded-For", tt.xff)
			}
			if tt.xRealIP != "" {
				r.Header.Set("X-Real-IP", tt.xRealIP)
			}
			if got := ClientIP(r); got != tt.want {
				t.Errorf("ClientIP() = %q, want %q", got, tt.want)
			}
		})
	}
}

func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	// One connection: each ":memory:" connection is its own database.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestParseLangYAML(t *testing.T) {
	m := ParseLangYAML(`en: "Hello %s"
de: "Hallo %s"
`)
	if m["en"] != "Hello %s" || m["de"] != "Hallo %s" {
		t.Fatalf("ParseLangYAML = %+v", m)
	}

	// Malformed input must not panic — logged and an empty map returned.
	m = ParseLangYAML("not: [valid: yaml")
	if len(m) != 0 {
		t.Errorf("ParseLangYAML(malformed) = %+v, want empty map", m)
	}
}

// TestMigrateLegacyLangBlob covers #1461's one-time backfill from the
// pre-#1461 single-blob site_settings row into one row per language.
func TestMigrateLegacyLangBlob(t *testing.T) {
	db := openTestDB(t)
	langs := []string{"de", "en", "fr"}

	t.Run("no legacy blob is a no-op", func(t *testing.T) {
		if err := MigrateLegacyLangBlob(db, "home_intro", langs); err != nil {
			t.Fatal(err)
		}
		for _, lang := range langs {
			if v := GetSiteSetting(db, "home_intro_"+lang); v != "" {
				t.Errorf("home_intro_%s = %q, want empty (nothing to migrate)", lang, v)
			}
		}
	})

	t.Run("a populated blob splits into per-language rows and the blob is cleared", func(t *testing.T) {
		SetSiteSetting(db, "default_desc_ball", `en: "English text."
de: "Deutscher Text."
`)
		if err := MigrateLegacyLangBlob(db, "default_desc_ball", langs); err != nil {
			t.Fatal(err)
		}

		if got := GetSiteSetting(db, "default_desc_ball_en"); got != "English text." {
			t.Errorf("default_desc_ball_en = %q, want migrated English text", got)
		}
		if got := GetSiteSetting(db, "default_desc_ball_de"); got != "Deutscher Text." {
			t.Errorf("default_desc_ball_de = %q, want migrated German text", got)
		}
		if got := GetSiteSetting(db, "default_desc_ball_fr"); got != "" {
			t.Errorf("default_desc_ball_fr = %q, want empty (not present in the blob)", got)
		}
		if got := GetSiteSetting(db, "default_desc_ball"); got != "" {
			t.Errorf("default_desc_ball blob = %q, want cleared after migration", got)
		}
	})

	t.Run("idempotent: a second call is a no-op since the blob is already cleared", func(t *testing.T) {
		SetSiteSetting(db, "default_desc_ball_en", "Edited after migration.")
		if err := MigrateLegacyLangBlob(db, "default_desc_ball", langs); err != nil {
			t.Fatal(err)
		}
		if got := GetSiteSetting(db, "default_desc_ball_en"); got != "Edited after migration." {
			t.Errorf("default_desc_ball_en = %q, a second migrate call must not overwrite a post-migration edit", got)
		}
	})
}

// TestMigrateLegacyLangBlobFailSafe covers #1921: a failed language write,
// malformed YAML, a nil DB and a missing table leave the legacy value in
// place.
func TestMigrateLegacyLangBlobFailSafe(t *testing.T) {
	langs := []string{"en", "de"}
	blob := "en: \"English.\"\nde: \"Deutsch.\"\n"

	t.Run("a failed language write rolls back and keeps the blob", func(t *testing.T) {
		db := openTestDB(t)
		SetSiteSetting(db, "home_intro", blob)
		if _, err := db.Exec(`CREATE TRIGGER fail_de BEFORE INSERT ON site_settings
			WHEN NEW.key = 'home_intro_de' BEGIN SELECT RAISE(ABORT, 'boom'); END`); err != nil {
			t.Fatal(err)
		}
		err := MigrateLegacyLangBlob(db, "home_intro", langs)
		if err == nil || !strings.Contains(err.Error(), "home_intro_de") {
			t.Fatalf("err = %v, want a write error naming home_intro_de", err)
		}
		if got := GetSiteSetting(db, "home_intro"); got != blob {
			t.Errorf("blob = %q, want it kept", got)
		}
		if got := GetSiteSetting(db, "home_intro_en"); got != "" {
			t.Errorf("home_intro_en = %q, want rolled back", got)
		}
	})

	t.Run("malformed YAML is an error and the blob stays", func(t *testing.T) {
		db := openTestDB(t)
		SetSiteSetting(db, "home_intro", "not: [valid: yaml")
		if err := MigrateLegacyLangBlob(db, "home_intro", langs); err == nil {
			t.Fatal("want an error for malformed YAML")
		}
		if got := GetSiteSetting(db, "home_intro"); got != "not: [valid: yaml" {
			t.Errorf("blob = %q, want it unchanged", got)
		}
	})

	t.Run("nil DB is a no-op", func(t *testing.T) {
		if err := MigrateLegacyLangBlob(nil, "home_intro", langs); err != nil {
			t.Errorf("err = %v, want nil", err)
		}
	})

	t.Run("missing table is a no-op", func(t *testing.T) {
		db, err := sql.Open("sqlite3", ":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		db.SetMaxOpenConns(1)
		if err := MigrateLegacyLangBlob(db, "home_intro", langs); err != nil {
			t.Errorf("err = %v, want nil", err)
		}
	})
}

// TestMigrateLegacyLangBlobConcurrent covers #1921: dansal-web and
// dansal-webmin migrating the same DB at once both succeed and leave one
// consistent result.
func TestMigrateLegacyLangBlobConcurrent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "web.db")
	open := func() *sql.DB {
		db, err := sql.Open("sqlite3", path+"?_busy_timeout=5000&_journal_mode=WAL")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db
	}
	a, b := open(), open()
	if _, err := a.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`); err != nil {
		t.Fatal(err)
	}
	SetSiteSetting(a, "home_intro", "en: \"English.\"\nde: \"Deutsch.\"\n")

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, db := range []*sql.DB{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = MigrateLegacyLangBlob(db, "home_intro", []string{"en", "de"})
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("migration %d: %v", i, err)
		}
	}
	if got := GetSiteSetting(a, "home_intro"); got != "" {
		t.Errorf("blob = %q, want cleared", got)
	}
	if GetSiteSetting(a, "home_intro_en") != "English." || GetSiteSetting(a, "home_intro_de") != "Deutsch." {
		t.Errorf("language rows missing: en=%q de=%q", GetSiteSetting(a, "home_intro_en"), GetSiteSetting(a, "home_intro_de"))
	}
}
