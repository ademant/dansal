package main

import (
	"sort"
	"strings"
	"testing"
)

// prodLocationsSchema is locations as dev/prod carry it before #2378: the
// columns of its ALTER history (aliases JSON still there, organization_id and
// the accessibility booleans already dropped), no CHECKs.
const prodLocationsSchema = `CREATE TABLE locations (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	location TEXT NOT NULL,
	short_name TEXT, address TEXT, zipcode TEXT, town TEXT, country TEXT,
	country_code TEXT, region TEXT, latitude REAL, longitude REAL,
	internetsite TEXT, osm_id INTEGER, osm_type TEXT, geohash TEXT,
	wikidata_id TEXT, mb_place_id TEXT, notes_md TEXT,
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP, updated_at INTEGER, updated_by TEXT DEFAULT '',
	attributes TEXT, parking TEXT, floor_condition TEXT, no_street_shoes INTEGER DEFAULT 0,
	aliases TEXT NOT NULL DEFAULT '[]',
	parent_id INTEGER REFERENCES locations(id) ON DELETE CASCADE,
	capacity INTEGER, size_sqm INTEGER, plan_x REAL, plan_y REAL,
	accessibility_note TEXT NOT NULL DEFAULT ''
)`

// TestMigrateLocationsProdShape covers #2378: on a prod-shaped DB both
// location migrations failed on every start (stale column lists), and the
// alias migration re-imported the legacy JSON each time, so a deleted alias
// came back. After one start: no aliases column, deleted alias stays gone,
// CHECKs present, no locations_chk, rows/parent/indexes/triggers intact; the
// second start changes nothing.
func TestMigrateLocationsProdShape(t *testing.T) {
	conn := openTempDB(t)
	if err := createTables(); err != nil {
		t.Fatal(err)
	}
	migrateDB()

	for _, q := range []string{
		"DROP TABLE locations",
		prodLocationsSchema,
		"CREATE INDEX idx_locations_town ON locations(town)",
		"CREATE INDEX idx_locations_parent_id ON locations(parent_id)",
		`INSERT INTO locations (id, location, town, parking, floor_condition, aliases, accessibility_note)
			VALUES (1, 'Hall', 'Town', 'free', 'parquet', '["Old Hall","Deleted Alias"]', 'ramp')`,
		`INSERT INTO locations (id, location, parent_id, parking, floor_condition, aliases)
			VALUES (2, 'Room A', 1, 'bogus', 'carpet', '[]')`,
		"DELETE FROM location_aliases",
		// The junction is authoritative: "Deleted Alias" was removed in the UI.
		"INSERT INTO location_aliases (location_id, alias) VALUES (1, 'Old Hall'), (1, 'New Alias')",
		"CREATE TABLE locations_chk (id INTEGER PRIMARY KEY)",
	} {
		if _, err := conn.Exec(q); err != nil {
			t.Fatalf("setup %q: %v", q, err)
		}
	}
	ensureTableVersions() // triggers on the hand-made table, as on prod

	migrateDB()

	check := func(round string) {
		t.Helper()
		var n int
		conn.QueryRow("SELECT COUNT(*) FROM pragma_table_info('locations') WHERE name='aliases'").Scan(&n)
		if n != 0 {
			t.Errorf("%s: aliases column still present", round)
		}
		if tableExists(conn, "locations_chk") {
			t.Errorf("%s: locations_chk still present", round)
		}
		var aliases []string
		rows, _ := conn.Query("SELECT alias FROM location_aliases WHERE location_id=1 ORDER BY alias")
		for rows.Next() {
			var a string
			rows.Scan(&a)
			aliases = append(aliases, a)
		}
		rows.Close()
		if strings.Join(aliases, ",") != "New Alias,Old Hall" {
			t.Errorf("%s: aliases = %v, want [New Alias Old Hall] (deleted alias must not come back)", round, aliases)
		}
		var loc, note, parking, floor string
		var parent int
		conn.QueryRow("SELECT location, accessibility_note, parking FROM locations WHERE id=1").Scan(&loc, &note, &parking)
		if loc != "Hall" || note != "ramp" || parking != "free" {
			t.Errorf("%s: row 1 = %q %q %q", round, loc, note, parking)
		}
		conn.QueryRow("SELECT parent_id, parking, floor_condition FROM locations WHERE id=2").Scan(&parent, &parking, &floor)
		if parent != 1 || parking != "" || floor != "carpet" {
			t.Errorf("%s: row 2 parent=%d parking=%q floor=%q, want 1 '' carpet", round, parent, parking, floor)
		}
		if _, err := conn.Exec("UPDATE locations SET parking='bogus' WHERE id=1"); err == nil {
			t.Errorf("%s: parking CHECK missing", round)
		}
		if _, err := conn.Exec("UPDATE locations SET floor_condition='lava' WHERE id=1"); err == nil {
			t.Errorf("%s: floor_condition CHECK missing", round)
		}
		for _, want := range []string{"idx_locations_town", "idx_locations_parent_id", "tv_locations_update"} {
			conn.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE tbl_name='locations' AND name=?", want).Scan(&n)
			if n != 1 {
				t.Errorf("%s: %s missing after rebuild", round, want)
			}
		}
		var fk int
		conn.QueryRow("SELECT COUNT(*) FROM pragma_foreign_key_list('locations') WHERE \"from\"='parent_id' AND \"table\"='locations'").Scan(&fk)
		if fk != 1 {
			t.Errorf("%s: parent_id FK lost", round)
		}
		var bad int
		rows, _ = conn.Query("PRAGMA foreign_key_check")
		for rows.Next() {
			bad++
		}
		rows.Close()
		if bad != 0 {
			t.Errorf("%s: %d foreign key violations", round, bad)
		}
	}
	check("first start")

	var before, after string
	conn.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='locations'").Scan(&before)
	migrateDB()
	conn.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='locations'").Scan(&after)
	if before != after {
		t.Errorf("second start rebuilt locations again")
	}
	check("second start")
}

// A fresh install already has the current CHECKs (no rebuild) and accepts
// every value the API validates — 'carpet' was refused before #2378.
func TestMigrateLocationsFreshInstall(t *testing.T) {
	conn := openTempDB(t)
	if err := createTables(); err != nil {
		t.Fatal(err)
	}
	var before, after string
	conn.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='locations'").Scan(&before)
	migrateDB()
	conn.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='locations'").Scan(&after)
	if before != after {
		t.Errorf("migrateDB rebuilt a fresh locations table:\n%s\n---\n%s", before, after)
	}
	for v := range validFloorConditionValues {
		if _, err := conn.Exec("INSERT INTO locations (location, floor_condition) VALUES ('x', ?)", v); err != nil {
			t.Errorf("floor_condition %q refused: %v", v, err)
		}
	}
	for v := range validParkingValues {
		if _, err := conn.Exec("INSERT INTO locations (location, parking) VALUES ('x', ?)", v); err != nil {
			t.Errorf("parking %q refused: %v", v, err)
		}
	}
}

// The CHECK lists and the API validators must name the same values.
func TestLocationEnumChecksMatchValidators(t *testing.T) {
	for _, c := range []struct {
		sql  string
		vals map[string]bool
	}{{locParkingValuesSQL, validParkingValues}, {locFloorValuesSQL, validFloorConditionValues}} {
		var fromSQL, fromGo []string
		for _, v := range strings.Split(c.sql, ",") {
			fromSQL = append(fromSQL, strings.Trim(v, "'"))
		}
		for v := range c.vals {
			fromGo = append(fromGo, v)
		}
		sort.Strings(fromSQL)
		sort.Strings(fromGo)
		if strings.Join(fromSQL, ",") != strings.Join(fromGo, ",") {
			t.Errorf("CHECK values %v != validator values %v", fromSQL, fromGo)
		}
	}
}

func TestRewriteColumnDefs(t *testing.T) {
	in := "CREATE TABLE t (id INTEGER, \"parking\" TEXT DEFAULT 'a,b', note TEXT CHECK(note IN ('x','y')), PRIMARY KEY(id))"
	out, changed, err := rewriteColumnDefs(in, "t_chk", map[string]string{"parking": "parking TEXT", "extra": "extra INT"})
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	want := "CREATE TABLE t_chk (\n\tid INTEGER,\n\tparking TEXT,\n\tnote TEXT CHECK(note IN ('x','y')),\n\textra INT,\n\tPRIMARY KEY(id)\n)"
	if out != want {
		t.Errorf("got\n%s\nwant\n%s", out, want)
	}
	if _, changed, _ := rewriteColumnDefs(out, "t_chk", map[string]string{"parking": "parking  TEXT", "extra": "extra INT"}); changed {
		t.Error("identical definitions reported as changed")
	}
}
