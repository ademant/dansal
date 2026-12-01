package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestBuildTimezoneOptions covers #1394's dropdown source: the curated list
// must always include the instance's actual effective value, even when an
// admin configured something not in the curated set, so the page never
// misrepresents what's really active.
func TestBuildTimezoneOptions(t *testing.T) {
	t.Run("current value already in the list", func(t *testing.T) {
		opts := buildTimezoneOptions("Europe/Berlin")
		if len(opts) != len(commonTimezones) {
			t.Fatalf("got %d options, want the unmodified curated list (%d)", len(opts), len(commonTimezones))
		}
		if !contains(opts, "Europe/Berlin") {
			t.Error("Europe/Berlin missing from its own list")
		}
	})

	t.Run("current value not in the curated list is added", func(t *testing.T) {
		const exotic = "Pacific/Kiritimati"
		opts := buildTimezoneOptions(exotic)
		if len(opts) != len(commonTimezones)+1 {
			t.Fatalf("got %d options, want %d (curated + the exotic value)", len(opts), len(commonTimezones)+1)
		}
		if !contains(opts, exotic) {
			t.Errorf("%s missing from options: %v", exotic, opts)
		}
	})

	t.Run("empty current value adds nothing", func(t *testing.T) {
		opts := buildTimezoneOptions("")
		if len(opts) != len(commonTimezones) {
			t.Fatalf("got %d options, want the unmodified curated list (%d)", len(opts), len(commonTimezones))
		}
	})
}

func contains(ss []string, s string) bool {
	for _, v := range ss {
		if v == s {
			return true
		}
	}
	return false
}

// TestOpenWebDB covers #1922: an empty path disables the web DB, a usable
// path opens it, and a configured but unusable path is an error naming it.
func TestOpenWebDB(t *testing.T) {
	if db, err := openWebDB(""); db != nil || err != nil {
		t.Errorf("empty path: db=%v err=%v, want nil, nil", db, err)
	}

	dir := t.TempDir()
	db, err := openWebDB(filepath.Join(dir, "web.db"))
	if err != nil || db == nil {
		t.Fatalf("usable path: db=%v err=%v", db, err)
	}
	if st := db.Stats(); st.MaxOpenConnections != 4 {
		t.Errorf("max open conns = %d, want 4", st.MaxOpenConnections)
	}
	db.Close()

	missingDir := filepath.Join(dir, "nope", "web.db")
	notSQLite := filepath.Join(dir, "garbage.db")
	if err := os.WriteFile(notSQLite, []byte(strings.Repeat("not a database ", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{missingDir, notSQLite} {
		db, err := openWebDB(p)
		if err == nil || db != nil {
			t.Errorf("%s: db=%v err=%v, want an error", p, db, err)
			continue
		}
		if !strings.Contains(err.Error(), p) {
			t.Errorf("%s: error %q does not name the path", p, err)
		}
	}
}
