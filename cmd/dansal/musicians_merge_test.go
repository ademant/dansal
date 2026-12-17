package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func musicianTestDB(t *testing.T) {
	t.Helper()
	setupDedupTestDB(t)
	dir := t.TempDir()
	oldCfg := config
	if config == nil {
		config = &Config{}
	}
	t.Cleanup(func() { config = oldCfg })
	oldAv, oldImg := musicianAvatars, musicianImagesDir
	musicianAvatars = newAvatarSet(dir+"/av", "/api/v1/musician-avatars/")
	musicianImagesDir = dir
	t.Cleanup(func() { musicianAvatars, musicianImagesDir = oldAv, oldImg })
}

func insertTestMusician(t *testing.T, name string, extra ...string) int {
	t.Helper()
	cols, vals := "bandname", []any{name}
	ph := "?"
	for i := 0; i+1 < len(extra); i += 2 {
		cols += ", " + extra[i]
		vals = append(vals, extra[i+1])
		ph += ", ?"
	}
	res, err := db.Exec("INSERT INTO musicians ("+cols+") VALUES ("+ph+")", vals...)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return int(id)
}

func musicianReq(t *testing.T, h http.HandlerFunc, method, target, id, body string, ct ...string) *httptest.ResponseRecorder {
	t.Helper()
	r := entityReq(method, target, body)
	if len(ct) > 0 {
		r.Header.Set("Content-Type", ct[0])
	}
	if id != "" {
		r.SetPathValue("id", id)
	}
	w := httptest.NewRecorder()
	h(w, r)
	return w
}

// TestMusicianAliases (#2202): variants are written with PUT/PATCH, cleaned,
// returned in the list and the single GET, found by ?name=, and a rename to
// a former variant drops that variant.
func TestMusicianAliases(t *testing.T) {
	musicianTestDB(t)
	id := insertTestMusician(t, "Foo & Bar")
	sid := strconv.Itoa(id)

	w := musicianReq(t, updateMusician, http.MethodPut, "/api/v1/musicians/"+sid, sid,
		`{"bandname":"Foo & Bar","aliases":["  Foo and   Bar ","foo AND bar","","Foo & Bar","Foo-Bar (Testville)"]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", w.Code, w.Body)
	}
	if got := loadMusicianAliases(db, id); !slices.Equal(got, []string{"Foo and Bar", "Foo-Bar (Testville)"}) {
		t.Fatalf("aliases after PUT = %q", got)
	}

	// PUT without aliases leaves them alone.
	musicianReq(t, updateMusician, http.MethodPut, "/api/v1/musicians/"+sid, sid, `{"bandname":"Foo & Bar","genre":"folk"}`)
	if got := loadMusicianAliases(db, id); len(got) != 2 {
		t.Fatalf("aliases after PUT without field = %q", got)
	}

	// List and name search.
	w = musicianReq(t, getMusicians, http.MethodGet, "/api/v1/musicians?name=testville", "", "")
	var list []Musician
	json.Unmarshal(w.Body.Bytes(), &list)
	if len(list) != 1 || list[0].ID != id || len(list[0].Aliases) != 2 {
		t.Fatalf("?name= by alias: %s", w.Body)
	}

	// Rename to a variant: that variant goes.
	w = musicianReq(t, patchMusician, http.MethodPatch, "/api/v1/musicians/"+sid, sid, `{"bandname":"Foo and Bar"}`, "application/merge-patch+json")
	if w.Code != http.StatusOK {
		t.Fatalf("PATCH: %d %s", w.Code, w.Body)
	}
	var m Musician
	json.Unmarshal(w.Body.Bytes(), &m)
	if !slices.Equal(m.Aliases, []string{"Foo-Bar (Testville)"}) {
		t.Fatalf("aliases after rename = %q", m.Aliases)
	}

	// Too long a variant is refused.
	w = musicianReq(t, patchMusician, http.MethodPatch, "/api/v1/musicians/"+sid, sid,
		`{"aliases":["`+strings.Repeat("x", maxMusicianAliasLen+1)+`"]}`, "application/merge-patch+json")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("long alias: %d, want 400", w.Code)
	}
}

// TestMergeMusicians (#2202): links move without duplicate pairs, a conflict
// needs a choice, the choice is applied, both names become variants, the
// dropped musician is gone.
func TestMergeMusicians(t *testing.T) {
	musicianTestDB(t)
	keep := insertTestMusician(t, "Foo & Bar", "genre", "folk", "country", "FR")
	drop := insertTestMusician(t, "FooandBar", "genre", "trad", "internetsite", "https://foo.example")
	db.Exec("INSERT INTO musician_aliases (musician_id, alias) VALUES (?, 'Foo et Bar')", drop)

	now := time.Now().Unix()
	shared, _, _, err := insertEvent(db, EventInput{Title: "Shared", StartTime: now + 86400, EndTime: now + 90000, IsPublished: true})
	if err != nil {
		t.Fatal(err)
	}
	only, _, _, err := insertEvent(db, EventInput{Title: "Only drop", StartTime: now + 2*86400, EndTime: now + 2*86400 + 3600, IsPublished: true})
	if err != nil {
		t.Fatal(err)
	}
	db.Exec("INSERT INTO event_musicians (event_id, musician_id) VALUES (?, ?), (?, ?), (?, ?)", shared, keep, shared, drop, only, drop)
	db.Exec("INSERT INTO timetable_entries (event_id, musician_id, title, start_time, end_time) VALUES (?, ?, 'set', '20:00', '21:00')", only, drop)

	sk := strconv.Itoa(keep)
	w := musicianReq(t, getMusicianMergePreview, http.MethodGet, "/api/v1/musicians/"+sk+"/merge-preview?merge_id="+strconv.Itoa(drop), sk, "")
	if w.Code != http.StatusOK {
		t.Fatalf("preview: %d %s", w.Code, w.Body)
	}
	var prev struct {
		Fields []orgMergeField `json:"fields"`
	}
	json.Unmarshal(w.Body.Bytes(), &prev)
	byField := map[string]orgMergeField{}
	for _, f := range prev.Fields {
		byField[f.Field] = f
	}
	if byField["genre"].Choice != "" || byField["internetsite"].Choice != "merge" || byField["country"].Choice != "keep" {
		t.Fatalf("preview fields: %+v", prev.Fields)
	}

	body := `{"merge_id":` + strconv.Itoa(drop) + `}`
	if w := musicianReq(t, mergeMusicians, http.MethodPost, "/api/v1/musicians/"+sk+"/merge", sk, body); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("merge without choice: %d, want 422", w.Code)
	}
	body = `{"merge_id":` + strconv.Itoa(drop) + `,"choices":{"genre":"merge","bandname":"keep"}}`
	if w := musicianReq(t, mergeMusicians, http.MethodPost, "/api/v1/musicians/"+sk+"/merge", sk, body); w.Code != http.StatusOK {
		t.Fatalf("merge: %d %s", w.Code, w.Body)
	}

	m, err := getMusicianByID(db, keep)
	if err != nil {
		t.Fatal(err)
	}
	if m.Genre != "trad" || m.Internetsite != "https://foo.example" || m.Country != "FR" || m.Bandname != "Foo & Bar" {
		t.Errorf("survivor fields: %+v", m)
	}
	if got := loadMusicianAliases(db, keep); !slices.Equal(got, []string{"Foo et Bar", "FooandBar"}) {
		t.Errorf("survivor aliases = %q", got)
	}
	var n int
	db.QueryRow("SELECT COUNT(*) FROM musicians WHERE id = ?", drop).Scan(&n)
	if n != 0 {
		t.Errorf("dropped musician still there")
	}
	db.QueryRow("SELECT COUNT(*) FROM event_musicians WHERE musician_id = ?", keep).Scan(&n)
	if n != 2 {
		t.Errorf("survivor event links = %d, want 2 (shared once + only)", n)
	}
	db.QueryRow("SELECT COUNT(*) FROM event_musicians WHERE musician_id = ?", drop).Scan(&n)
	if n != 0 {
		t.Errorf("dropped links left: %d", n)
	}
	db.QueryRow("SELECT COUNT(*) FROM timetable_entries WHERE musician_id = ?", keep).Scan(&n)
	if n != 1 {
		t.Errorf("timetable entry not moved")
	}
	db.QueryRow("SELECT COUNT(*) FROM musician_aliases WHERE musician_id = ?", drop).Scan(&n)
	if n != 0 {
		t.Errorf("dropped aliases left: %d", n)
	}
}

// TestMusicianMergeCoversEveryForeignKey fails when the schema gains a table
// with a foreign key to musicians that the merge does not handle.
func TestMusicianMergeCoversEveryForeignKey(t *testing.T) {
	setupDedupTestDB(t)
	rows, err := db.Query(`SELECT m.name, p."from" FROM sqlite_master m JOIN pragma_foreign_key_list(m.name) p
		WHERE m.type = 'table' AND p."table" = 'musicians'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	handled := map[string]bool{}
	for _, ref := range musicianMergeRefTables {
		handled[ref.table+"."+ref.column] = true
	}
	for rows.Next() {
		var tbl, col string
		rows.Scan(&tbl, &col)
		if !handled[tbl+"."+col] {
			t.Errorf("foreign key %s.%s -> musicians is not handled by the musician merge", tbl, col)
		}
	}
}
