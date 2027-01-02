package main

import (
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/ademant/dansal/internal/logging"
)

// Admin merge of two musicians (#2202), the same model as the organisation
// merge (#1644): the survivor (keep, the {id} in the path) stays, the other
// (merge) is folded into it and deleted. Per field an empty side takes the
// other's value, equal values stay, and two different non-empty values need
// an explicit choice. The picture ("image") follows the same rule; the avatar
// is taken over only when the survivor has none. Both names end up as name
// variants of the survivor, so later suggestions and imports find it.

// musicianMergeTextFields are the musician columns compared in a merge.
var musicianMergeTextFields = []string{
	"bandname", "short_name", "internetsite", "description", "mbid", "wikidata_id",
	"discogs_id", "country", "begin_year", "biography", "members_json", "albums_json",
	"mastodon", "instagram", "facebook", "soundcloud", "spotify", "deezer", "genre", "email",
}

// musicianMergeRefTables lists every table with a foreign key to
// musicians(id). TestMusicianMergeCoversEveryForeignKey fails if the schema
// gains one that is not listed here.
var musicianMergeRefTables = []struct {
	table, column string
	unique        bool // key includes the musician: repoint with OR IGNORE
}{
	{"event_musicians", "musician_id", true},
	{"musician_aliases", "musician_id", true},
	{"timetable_entries", "musician_id", false},
	{"event_series", "musician_id", false},
}

type musicianMergeSide struct {
	ID        int
	Name      string
	Fields    map[string]string
	Aliases   []string
	Updated   int64
	CreatedAt int64
	ImageAI   bool
	HasImage  bool
	imagePath string
}

func (s musicianMergeSide) newerKey() int64 {
	if s.Updated > 0 {
		return s.Updated
	}
	return s.CreatedAt
}

func loadMusicianMergeSide(q querier, id int) (musicianMergeSide, error) {
	s := musicianMergeSide{Fields: map[string]string{}}
	cols := make([]string, len(musicianMergeTextFields))
	for i, f := range musicianMergeTextFields {
		if f == "begin_year" {
			cols[i] = "COALESCE(CAST(NULLIF(begin_year,0) AS TEXT),'')"
		} else {
			cols[i] = "COALESCE(" + f + ",'')"
		}
	}
	vals := make([]string, len(cols))
	ptrs := []any{&s.ID}
	for i := range vals {
		ptrs = append(ptrs, &vals[i])
	}
	ptrs = append(ptrs, &s.ImageAI, &s.Updated, &s.CreatedAt)
	query := "SELECT id, " + strings.Join(cols, ", ") +
		", COALESCE(image_ai_generated,0), COALESCE(updated_at,0), COALESCE(strftime('%s', created_at),0) FROM musicians WHERE id = ?"
	if err := q.QueryRow(query, id).Scan(ptrs...); err != nil {
		return musicianMergeSide{}, err
	}
	for i, f := range musicianMergeTextFields {
		s.Fields[f] = vals[i]
	}
	s.Name = s.Fields["bandname"]
	s.Aliases = loadMusicianAliases(q, id)
	if path, _, found := imagePathForID(musicianImagesDir, strconv.Itoa(id)); found {
		s.HasImage, s.imagePath = true, path
	}
	return s, nil
}

// musicianMergeConflicts returns the fields needing a choice.
func musicianMergeConflicts(keep, merge musicianMergeSide) []string {
	var out []string
	for _, f := range musicianMergeTextFields {
		k, m := keep.Fields[f], merge.Fields[f]
		if k != "" && m != "" && k != m {
			out = append(out, f)
		}
	}
	if keep.HasImage && merge.HasImage {
		out = append(out, "image")
	}
	return out
}

// musicianMergeFieldsFor is the comparison the admin sees: every field whose
// values differ, with the automatic choice where none is needed.
func musicianMergeFieldsFor(keep, merge musicianMergeSide) []orgMergeField {
	newer := "keep"
	if merge.newerKey() > keep.newerKey() {
		newer = "merge"
	}
	conflicts := map[string]bool{}
	for _, f := range musicianMergeConflicts(keep, merge) {
		conflicts[f] = true
	}
	var out []orgMergeField
	for _, f := range musicianMergeTextFields {
		k, m := keep.Fields[f], merge.Fields[f]
		if k == m {
			continue
		}
		fd := orgMergeField{Field: f, Keep: k, Merge: m, Newer: newer}
		if !conflicts[f] {
			fd.Choice = autoChoice(k, m)
		}
		out = append(out, fd)
	}
	if keep.HasImage != merge.HasImage || conflicts["image"] {
		fd := orgMergeField{Field: "image", Keep: yesNo(keep.HasImage), Merge: yesNo(merge.HasImage), Newer: newer}
		if !conflicts["image"] {
			fd.Choice = autoChoice(boolStr(keep.HasImage), boolStr(merge.HasImage))
		}
		out = append(out, fd)
	}
	return out
}

// musicianMergeAliases is the survivor's variant list after the merge: both
// sides' variants and both names, minus the final name.
func musicianMergeAliases(keep, merge musicianMergeSide, finalName string) []string {
	all := append(append(append([]string{}, keep.Aliases...), merge.Aliases...), keep.Name, merge.Name)
	out, _ := normalizeMusicianAliases(finalName, all)
	if len(out) > maxMusicianAliases {
		out = out[:maxMusicianAliases]
	}
	return out
}

type musicianMergeSummary struct {
	ID      int      `json:"id"`
	Name    string   `json:"name"`
	Aliases []string `json:"aliases,omitempty"`
}

// GET /api/v1/musicians/{id}/merge-preview?merge_id=N (admin)
func getMusicianMergePreview(w http.ResponseWriter, r *http.Request) {
	_, role := callerFromRequest(r)
	if !requireRole(w, role, RoleAdmin) {
		return
	}
	keepID, mergeID, ok := musicianMergeIDs(w, r.PathValue("id"), r.URL.Query().Get("merge_id"))
	if !ok {
		return
	}
	keep, err := loadMusicianMergeSide(db, keepID)
	if err != nil {
		writeError(w, "Musician not found", http.StatusNotFound)
		return
	}
	merge, err := loadMusicianMergeSide(db, mergeID)
	if err != nil {
		writeError(w, "Musician not found", http.StatusNotFound)
		return
	}
	writeJSON(w, map[string]any{
		"keep":   musicianMergeSummary{ID: keep.ID, Name: keep.Name, Aliases: keep.Aliases},
		"merge":  musicianMergeSummary{ID: merge.ID, Name: merge.Name, Aliases: merge.Aliases},
		"fields": musicianMergeFieldsFor(keep, merge),
	})
}

// POST /api/v1/musicians/{id}/merge (admin)
// Body: {"merge_id": M, "choices": {"<field>": "keep"|"merge"}}. A missing
// choice for a conflicting field returns 422 with the fields still to decide.
func mergeMusicians(w http.ResponseWriter, r *http.Request) {
	callerID, role := callerFromRequest(r)
	if !requireRole(w, role, RoleAdmin) {
		return
	}
	var req struct {
		MergeID int               `json:"merge_id"`
		Choices map[string]string `json:"choices"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	keepID, mergeID, ok := musicianMergeIDs(w, r.PathValue("id"), strconv.Itoa(req.MergeID))
	if !ok {
		return
	}
	allowed := map[string]bool{"image": true}
	for _, f := range musicianMergeTextFields {
		allowed[f] = true
	}
	for f, v := range req.Choices {
		if !allowed[f] || (v != "keep" && v != "merge") {
			writeError(w, "choices: unknown field or value other than keep/merge: "+f, http.StatusBadRequest)
			return
		}
	}

	tx, err := db.Begin()
	if err != nil {
		writeInternalError(w, err)
		return
	}
	defer tx.Rollback()
	before, err := snapshotEntity(tx, entityMusician, keepID) // #2438
	if err != nil {
		writeInternalError(w, err)
		return
	}
	keep, err := loadMusicianMergeSide(tx, keepID)
	if err != nil {
		writeError(w, "Musician not found", http.StatusNotFound)
		return
	}
	merge, err := loadMusicianMergeSide(tx, mergeID)
	if err != nil {
		writeError(w, "Musician not found", http.StatusNotFound)
		return
	}
	var missing []string
	for _, f := range musicianMergeConflicts(keep, merge) {
		if req.Choices[f] == "" {
			missing = append(missing, f)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		writeJSONStatus(w, http.StatusUnprocessableEntity, map[string]any{
			"error":   "choose a value for every conflicting field",
			"missing": missing,
		})
		return
	}

	final := make(map[string]string, len(musicianMergeTextFields))
	for _, f := range musicianMergeTextFields {
		k, m := keep.Fields[f], merge.Fields[f]
		switch {
		case k == m:
			final[f] = k
		case k == "" || m == "":
			final[f] = autoChoiceValue(k, m)
		case req.Choices[f] == "merge":
			final[f] = m
		default:
			final[f] = k
		}
	}
	takeImage := merge.HasImage && (!keep.HasImage || req.Choices["image"] == "merge")
	imageAI := keep.ImageAI
	if takeImage {
		imageAI = merge.ImageAI
	}
	aliases := musicianMergeAliases(keep, merge, final["bandname"])

	for _, t := range musicianMergeRefTables {
		if t.table == "musician_aliases" {
			continue // rewritten below; the dropped row's go with it
		}
		verb := "UPDATE"
		if t.unique {
			verb = "UPDATE OR IGNORE"
		}
		if _, err := tx.Exec(verb+" "+t.table+" SET "+t.column+" = ? WHERE "+t.column+" = ?", keepID, mergeID); err != nil {
			writeInternalError(w, err)
			return
		}
		if t.unique { // pairs the survivor already had
			if _, err := tx.Exec("DELETE FROM "+t.table+" WHERE "+t.column+" = ?", mergeID); err != nil {
				writeInternalError(w, err)
				return
			}
		}
	}
	if err := mergeOwnerMedia(tx, ownerTypeMusician, keepID, mergeID); err != nil {
		writeInternalError(w, err)
		return
	}
	// Gallery pictures are files named by their own id: re-own the rows,
	// after the survivor's pictures.
	var maxOrder int
	tx.QueryRow("SELECT COALESCE(MAX(sort_order),0) FROM owner_gallery WHERE owner_type = ? AND owner_id = ?", ownerTypeMusician, keepID).Scan(&maxOrder)
	if _, err := tx.Exec("UPDATE owner_gallery SET owner_id = ?, sort_order = sort_order + ? WHERE owner_type = ? AND owner_id = ?",
		keepID, maxOrder+1, ownerTypeMusician, mergeID); err != nil {
		writeInternalError(w, err)
		return
	}
	if _, err := tx.Exec("DELETE FROM musician_aliases WHERE musician_id = ?", mergeID); err != nil {
		writeInternalError(w, err)
		return
	}
	if _, err := tx.Exec("DELETE FROM musicians WHERE id = ?", mergeID); err != nil {
		writeInternalError(w, err)
		return
	}
	beginYear, _ := strconv.Atoi(final["begin_year"])
	if _, err := tx.Exec(`UPDATE musicians SET bandname=?, short_name=?, internetsite=?, description=?, mbid=?,
		 wikidata_id=?, discogs_id=?, country=?, begin_year=?, biography=?, members_json=?, albums_json=?,
		 mastodon=?, instagram=?, facebook=?, soundcloud=?, spotify=?, deezer=?, genre=?, email=?,
		 image_ai_generated=?, updated_at=strftime('%s','now'), updated_by=?, updated_by_id=? WHERE id=?`,
		final["bandname"], final["short_name"], final["internetsite"], final["description"], final["mbid"],
		final["wikidata_id"], final["discogs_id"], final["country"], beginYear, final["biography"], final["members_json"], final["albums_json"],
		final["mastodon"], final["instagram"], final["facebook"], final["soundcloud"], final["spotify"], final["deezer"], final["genre"], final["email"],
		imageAI, personActor(tx, callerID).Name, personActor(tx, callerID).idArg(), keepID); err != nil {
		writeInternalError(w, err)
		return
	}
	if err := replaceMusicianAliases(tx, keepID, aliases); err != nil {
		writeInternalError(w, err)
		return
	}
	if err := recordMusicianMerge(tx, keepID, merge, before, personActor(tx, callerID), takeImage); err != nil {
		writeInternalError(w, err)
		return
	}
	if err := tx.Commit(); err != nil {
		writeInternalError(w, err)
		return
	}

	// Files follow the committed rows; a failure is logged and leaves the
	// merged data in place.
	if takeImage {
		if err := replaceMusicianImage(keepID, merge.imagePath); err != nil {
			logging.Errorf("musician merge %d into %d: image copy: %v", mergeID, keepID, err)
		}
	}
	if merge.HasImage {
		os.Remove(merge.imagePath)
		musicianImgCache.remove(mergeID)
	}
	if src, found := musicianAvatars.path(strconv.Itoa(mergeID)); found {
		if !musicianAvatars.has(keepID) {
			if err := os.Rename(src, filepath.Join(musicianAvatars.dir, strconv.Itoa(keepID)+".jpg")); err != nil {
				logging.Errorf("musician merge %d into %d: avatar: %v", mergeID, keepID, err)
			} else {
				musicianAvatars.add(keepID)
			}
		} else {
			os.Remove(src)
		}
		musicianAvatars.remove(mergeID)
	}
	writeJSON(w, map[string]any{"id": keepID})
}

// musicianMergeIDs parses and checks the two ids of a merge request.
func musicianMergeIDs(w http.ResponseWriter, keepStr, mergeStr string) (int, int, bool) {
	keepID, err1 := strconv.Atoi(keepStr)
	mergeID, err2 := strconv.Atoi(mergeStr)
	if err1 != nil || err2 != nil || keepID <= 0 || mergeID <= 0 {
		writeError(w, "keep and merge musician ids are required", http.StatusBadRequest)
		return 0, 0, false
	}
	if keepID == mergeID {
		writeError(w, "keep and merge must be different musicians", http.StatusBadRequest)
		return 0, 0, false
	}
	return keepID, mergeID, true
}

// replaceMusicianImage copies the picture at src to the survivor, replacing
// the one it has.
func replaceMusicianImage(keepID int, src string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if old, _, found := imagePathForID(musicianImagesDir, strconv.Itoa(keepID)); found {
		if err := os.Remove(old); err != nil {
			return err
		}
	}
	out, err := os.Create(filepath.Join(musicianImagesDir, strconv.Itoa(keepID)+strings.ToLower(filepath.Ext(src))))
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	musicianImgCache.add(keepID)
	return nil
}

// recordMusicianMerge writes the survivor's change-log row (the merge, the
// fields it took over, the picture) and moves the merged entry's history
// to it (#2438).
func recordMusicianMerge(tx *sql.Tx, keepID int, merge musicianMergeSide, before map[string]any, a changeActor, tookImage bool) error {
	after, err := snapshotEntity(tx, entityMusician, keepID)
	if err != nil {
		return err
	}
	changes := append([]fieldChange{{Field: "merged", New: fmt.Sprintf("%s (#%d)", merge.Name, merge.ID)}}, diffSnapshots(before, after)...)
	if tookImage {
		changes = append(changes, fieldChange{Field: "image"})
	}
	if err := recordEntityChanges(tx, entityMusician, keepID, a, changes); err != nil {
		return err
	}
	return moveEntityChanges(tx, entityMusician, merge.ID, keepID)
}
