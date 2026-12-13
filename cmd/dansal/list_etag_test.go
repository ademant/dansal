package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestListETagRevalidation covers #2145: each list answers 304 to its own
// ETag while nothing it reads changed, and 200 with a new ETag after a write
// to any table it depends on — including join tables (aliases, org links)
// and writes that bypass updated_at.
func TestListETagRevalidation(t *testing.T) {
	setupDancesTestDB(t)
	if orgAvatars == nil {
		orgAvatars = newAvatarSet(t.TempDir(), "/api/v1/org-avatars/")
	}
	if musicianAvatars == nil {
		musicianAvatars = newAvatarSet(t.TempDir(), "/api/v1/musician-avatars/")
	}

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mustExec(`INSERT INTO organizations(id, name) VALUES(1, 'Org')`)
	mustExec(`INSERT INTO locations(id, location, town) VALUES(1, 'Hall', 'Town')`)
	mustExec(`INSERT INTO musicians(id, bandname) VALUES(1, 'Band')`)

	get := func(h http.HandlerFunc, path, etag string) (int, string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, path, nil)
		if etag != "" {
			r.Header.Set("If-None-Match", etag)
		}
		rec := httptest.NewRecorder()
		h(rec, r)
		return rec.Code, rec.Header().Get("ETag")
	}

	cases := []struct {
		name  string
		h     http.HandlerFunc
		path  string
		write string
	}{
		{"locations/alias", getLocations, "/api/v1/locations?limit=1000&offset=0", `INSERT INTO location_aliases(location_id, alias) VALUES(1, 'Halle')`},
		{"locations/org link", getLocations, "/api/v1/locations?limit=1000&offset=0", `INSERT INTO location_organizations(location_id, organization_id) VALUES(1, 1)`},
		{"locations/row, no updated_at bump", getLocations, "/api/v1/locations?limit=1000&offset=0", `UPDATE locations SET town='Other' WHERE id=1`},
		{"organizations", getOrganizations, "/api/v1/organizations?limit=1000&offset=0", `UPDATE organizations SET website='https://example.org' WHERE id=1`},
		{"musicians", getMusicians, "/api/v1/musicians?with_event_counts=true&limit=1000&offset=0", `UPDATE musicians SET bandname='Band 2' WHERE id=1`},
		{"tags", getTags, "/api/v1/tags", `INSERT INTO tags(slug, name, category) VALUES('bal-folk', 'Bal', 'format')`},
		{"dances", getDances, "/api/v1/dances", `INSERT INTO dances(name) VALUES('An Dro')`},
	}
	for _, c := range cases {
		code, etag := get(c.h, c.path, "")
		if code != http.StatusOK || etag == "" {
			t.Fatalf("%s: first GET = %d, ETag %q", c.name, code, etag)
		}
		if code, _ := get(c.h, c.path, etag); code != http.StatusNotModified {
			t.Fatalf("%s: unchanged GET = %d, want 304", c.name, code)
		}
		mustExec(c.write)
		code, etag2 := get(c.h, c.path, etag)
		if code != http.StatusOK || etag2 == etag {
			t.Fatalf("%s: after write GET = %d, ETag %q (was %q), want 200 + new ETag", c.name, code, etag2, etag)
		}
	}

	// Another query string or role is another representation.
	_, plain := get(getLocations, "/api/v1/locations", "")
	_, filtered := get(getLocations, "/api/v1/locations?town=Other", "")
	if plain == filtered {
		t.Fatalf("query string must be part of the ETag: %q", plain)
	}
}

// TestTableVersionTriggersSurviveRebuild: ensureTableVersions is idempotent
// and restores a dropped trigger (a table rebuild drops its triggers).
func TestTableVersionTriggersSurviveRebuild(t *testing.T) {
	setupDancesTestDB(t)
	if _, err := db.Exec(`DROP TRIGGER tv_dances_insert`); err != nil {
		t.Fatal(err)
	}
	ensureTableVersions()
	ensureTableVersions()
	var before, after int
	db.QueryRow(`SELECT version FROM table_versions WHERE name='dances'`).Scan(&before)
	db.Exec(`INSERT INTO dances(name) VALUES('Scottish')`)
	db.QueryRow(`SELECT version FROM table_versions WHERE name='dances'`).Scan(&after)
	if after != before+1 {
		t.Fatalf("dances version %d -> %d, want +1", before, after)
	}
}
