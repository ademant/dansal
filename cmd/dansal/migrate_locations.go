package main

import (
	"fmt"
	"strings"

	"github.com/ademant/dansal/internal/logging"
)

// The value lists of the locations.parking / locations.floor_condition CHECKs.
// createTables() and migrateLocationsEnumChecks build the column definitions
// from these, and TestLocationEnumChecksMatchValidators keeps them equal to
// validParkingValues / validFloorConditionValues (#2378: 'carpet' was
// accepted by the API but refused by the fresh-install CHECK).
const (
	locParkingValuesSQL = `'','none','free','paid'`
	locFloorValuesSQL   = `'','parquet','stone','tiles','grass','sand','pavement','carpet'`
	locParkingColDef    = `parking TEXT CHECK(parking IS NULL OR parking IN (` + locParkingValuesSQL + `))`
	locFloorColDef      = `floor_condition TEXT CHECK(floor_condition IS NULL OR floor_condition IN (` + locFloorValuesSQL + `))`
)

// migrateLocationsEnumChecks puts the current CHECK constraints on
// locations.parking and locations.floor_condition (#739).
//
// #2378: the rebuild used to hard-code a column list from the time it was
// written (organization_id, wheelchair_accessible, …, since dropped), so it
// failed on every start and the CHECKs never landed. It now derives the new
// table from the live CREATE TABLE statement: only the two column
// definitions are swapped, every other column (with its FK, default, etc.),
// the indexes and the triggers are carried over as they are.
func migrateLocationsEnumChecks() {
	// Leftover shadow of a pre-#1419 failed rebuild.
	db.Exec("DROP TABLE IF EXISTS locations_chk")

	var schema string
	if err := db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='locations'").Scan(&schema); err != nil {
		return
	}
	shadow, changed, err := rewriteColumnDefs(schema, "locations_chk", map[string]string{
		"parking":         locParkingColDef,
		"floor_condition": locFloorColDef,
	})
	if err != nil {
		logging.Errorf("migrateLocationsEnumChecks: %v", err)
		return
	}
	if !changed {
		return
	}

	cols, err := tableColumnNames("locations")
	if err != nil {
		logging.Errorf("migrateLocationsEnumChecks: %v", err)
		return
	}
	sel := make([]string, len(cols))
	for i, c := range cols {
		switch c {
		case "parking":
			sel[i] = "CASE WHEN parking IS NULL OR parking IN (" + locParkingValuesSQL + ") THEN parking ELSE '' END"
		case "floor_condition":
			sel[i] = "CASE WHEN floor_condition IS NULL OR floor_condition IN (" + locFloorValuesSQL + ") THEN floor_condition ELSE '' END"
		default:
			sel[i] = quoteIdent(c)
		}
	}
	quoted := make([]string, len(cols))
	for i, c := range cols {
		quoted[i] = quoteIdent(c)
	}

	// DROP TABLE takes the indexes and triggers with it: recreate them in the
	// same transaction.
	var extras []string
	rows, err := db.Query("SELECT sql FROM sqlite_master WHERE tbl_name='locations' AND type IN ('index','trigger') AND sql IS NOT NULL")
	if err != nil {
		logging.Errorf("migrateLocationsEnumChecks: %v", err)
		return
	}
	for rows.Next() {
		var s string
		if rows.Scan(&s) == nil {
			extras = append(extras, s)
		}
	}
	rows.Close()

	stmts := append([]string{
		shadow,
		"INSERT INTO locations_chk (" + strings.Join(quoted, ", ") + ") SELECT " + strings.Join(sel, ", ") + " FROM locations",
		"DROP TABLE locations",
		"ALTER TABLE locations_chk RENAME TO locations",
	}, extras...)
	if err := rebuildTable("locations_chk", stmts); err != nil {
		logging.Errorf("migrateLocationsEnumChecks: rebuild failed, CHECKs not applied: %v", err)
		return
	}
	logging.Infof("migrateLocationsEnumChecks: added CHECK constraints to locations.parking and locations.floor_condition")
}

// migrateLocationAliasesToJunction retires the legacy locations.aliases JSON
// column (#740: location_aliases is the only place aliases are read and
// written).
//
// #2378: it used to re-import the JSON into location_aliases on every start
// and then fail on a stale rebuild, so the column never went away and an
// alias deleted in the UI came back after each restart. Now the column is
// dropped with ALTER TABLE … DROP COLUMN in one transaction. The JSON is
// imported only when location_aliases is still empty — a DB upgraded
// straight from before #740 (createTables() has just created the empty
// table). Any DB that ran the old code already has every JSON alias in the
// junction table, and those missing from it were deleted on purpose.
func migrateLocationAliasesToJunction() {
	var n int
	db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('locations') WHERE name='aliases'").Scan(&n)
	if n == 0 {
		return // already migrated
	}
	tx, err := db.Begin()
	if err != nil {
		logging.Errorf("migrateLocationAliasesToJunction: begin: %v", err)
		return
	}
	defer tx.Rollback()
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS location_aliases (
			location_id INTEGER NOT NULL REFERENCES locations(id) ON DELETE CASCADE,
			alias TEXT NOT NULL,
			PRIMARY KEY (location_id, alias)
		)`,
		"CREATE INDEX IF NOT EXISTS idx_location_aliases_alias ON location_aliases(alias)",
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			logging.Errorf("migrateLocationAliasesToJunction: %v", err)
			return
		}
	}
	var existing int
	if err := tx.QueryRow("SELECT COUNT(*) FROM location_aliases").Scan(&existing); err != nil {
		logging.Errorf("migrateLocationAliasesToJunction: %v", err)
		return
	}
	if existing == 0 {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO location_aliases (location_id, alias)
			SELECT locations.id, j.value FROM locations, json_each(COALESCE(NULLIF(aliases,''),'[]')) j
			WHERE j.value != ''`); err != nil {
			logging.Errorf("migrateLocationAliasesToJunction: import: %v", err)
			return
		}
	}
	if _, err := tx.Exec("ALTER TABLE locations DROP COLUMN aliases"); err != nil {
		logging.Errorf("migrateLocationAliasesToJunction: drop column failed, aliases column kept: %v", err)
		return
	}
	if err := tx.Commit(); err != nil {
		logging.Errorf("migrateLocationAliasesToJunction: commit: %v", err)
		return
	}
	logging.Infof("migrateLocationAliasesToJunction: dropped legacy locations.aliases column")
}

// tableColumnNames lists a table's columns in declaration order.
func tableColumnNames(table string) ([]string, error) {
	rows, err := db.Query("SELECT name FROM pragma_table_info(?) ORDER BY cid", table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		cols = append(cols, c)
	}
	if len(cols) == 0 {
		return nil, fmt.Errorf("table %s has no columns", table)
	}
	return cols, rows.Err()
}

func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// rewriteColumnDefs takes a table's stored CREATE TABLE statement and returns
// it for table newName, with the definitions of the columns named in defs
// replaced (columns missing from the table are appended). changed reports
// whether any definition differed (whitespace and case of the column name
// ignored), i.e. whether a rebuild is needed at all.
func rewriteColumnDefs(createSQL, newName string, defs map[string]string) (string, bool, error) {
	open := strings.IndexByte(createSQL, '(')
	closeIdx := strings.LastIndexByte(createSQL, ')')
	if open < 0 || closeIdx <= open {
		return "", false, fmt.Errorf("cannot parse CREATE TABLE: %.60q", createSQL)
	}
	segs := splitTopLevel(createSQL[open+1 : closeIdx])
	seen := map[string]bool{}
	changed := false
	var cols, constraints []string
	for _, seg := range segs {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		name := strings.ToLower(firstIdent(seg))
		switch name {
		case "constraint", "primary", "unique", "check", "foreign":
			constraints = append(constraints, seg)
			continue
		}
		if def, ok := defs[name]; ok {
			seen[name] = true
			if normSQL(seg) != normSQL(def) {
				seg = def
				changed = true
			}
		}
		cols = append(cols, seg)
	}
	for name, def := range defs {
		if !seen[name] {
			cols = append(cols, def)
			changed = true
		}
	}
	body := strings.Join(append(cols, constraints...), ",\n\t")
	return "CREATE TABLE " + newName + " (\n\t" + body + "\n)" + createSQL[closeIdx+1:], changed, nil
}

// splitTopLevel splits a column list on commas outside parentheses and quotes.
func splitTopLevel(s string) []string {
	var out []string
	depth, start := 0, 0
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"', '`':
			quote = c
		case '[':
			quote = ']'
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	return append(out, s[start:])
}

// firstIdent returns the first identifier of a column definition, unquoted.
func firstIdent(seg string) string {
	if seg == "" {
		return ""
	}
	switch seg[0] {
	case '"', '`', '[':
		end := map[byte]byte{'"': '"', '`': '`', '[': ']'}[seg[0]]
		if j := strings.IndexByte(seg[1:], end); j >= 0 {
			return seg[1 : j+1]
		}
	}
	if f := strings.Fields(seg); len(f) > 0 {
		return f[0]
	}
	return ""
}

func normSQL(s string) string { return strings.Join(strings.Fields(s), " ") }
