package main

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// Musician name variants (#2202): other spellings a musician is known by
// ("Foo & Bar", "Foo and Bar", "Foo Bar (Town)"). Like location_aliases
// (#740) they feed matching only — the suggest people search, the import
// musician lookup and the admin name search — never the public name.

const musicianAliasesSchema = `CREATE TABLE IF NOT EXISTS musician_aliases (
	musician_id INTEGER NOT NULL REFERENCES musicians(id) ON DELETE CASCADE,
	alias TEXT NOT NULL,
	PRIMARY KEY (musician_id, alias)
)`

const (
	maxMusicianAliases  = 50
	maxMusicianAliasLen = 200
)

// normalizeMusicianAliases trims, drops empties, case-insensitive duplicates
// and the musician's own name; too many or too long variants are an error.
func normalizeMusicianAliases(bandname string, in []string) ([]string, error) {
	seen := map[string]bool{strings.ToLower(strings.TrimSpace(bandname)): true}
	out := []string{}
	for _, a := range in {
		a = strings.Join(strings.Fields(decodeHTMLEntities(a)), " ")
		if a == "" {
			continue
		}
		if utf8.RuneCountInString(a) > maxMusicianAliasLen {
			return nil, fmt.Errorf("name variant longer than %d characters", maxMusicianAliasLen)
		}
		k := strings.ToLower(a)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, a)
	}
	if len(out) > maxMusicianAliases {
		return nil, fmt.Errorf("at most %d name variants", maxMusicianAliases)
	}
	return out, nil
}

// replaceMusicianAliases sets the musician's whole variant list.
func replaceMusicianAliases(q querier, id int, aliases []string) error {
	if _, err := q.Exec("DELETE FROM musician_aliases WHERE musician_id = ?", id); err != nil {
		return err
	}
	for _, a := range aliases {
		if _, err := q.Exec("INSERT OR IGNORE INTO musician_aliases (musician_id, alias) VALUES (?, ?)", id, a); err != nil {
			return err
		}
	}
	return nil
}

// loadMusicianAliases returns one musician's variants, sorted.
func loadMusicianAliases(q querier, id int) []string {
	return loadAllMusicianAliases(q, id)[id]
}

// loadAllMusicianAliases returns the variants of every musician (or only of
// the given one when only > 0), keyed by musician id.
func loadAllMusicianAliases(q querier, only int) map[int][]string {
	query := "SELECT musician_id, alias FROM musician_aliases"
	var args []any
	if only > 0 {
		query += " WHERE musician_id = ?"
		args = append(args, only)
	}
	query += " ORDER BY musician_id, alias COLLATE NOCASE"
	out := map[int][]string{}
	rows, err := q.Query(query, args...)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id int
		var a string
		if rows.Scan(&id, &a) == nil {
			out[id] = append(out[id], a)
		}
	}
	return out
}

// saveMusicianAliasesAfterWrite runs after a PUT/PATCH: replaces the variants
// when the request carried them, and in any case drops a variant that is now
// the musician's own name (a rename to a former variant).
func saveMusicianAliasesAfterWrite(q querier, id int, bandname string, replace bool, aliases []string) error {
	if replace {
		if err := replaceMusicianAliases(q, id, aliases); err != nil {
			return err
		}
	}
	_, err := q.Exec("DELETE FROM musician_aliases WHERE musician_id = ? AND alias = ? COLLATE NOCASE", id, strings.TrimSpace(bandname))
	return err
}
