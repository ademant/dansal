package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// syncEventTypeTags reconciles has_ball / has_workshop / has_festival with the
// tags slice so that either source of truth (explicit booleans from importers,
// or tag slugs from the web UI) produces consistent DB state.
//
// Booleans → tags: if an importer set HasBall=true without including "bal-folk"
// in Tags, we add the tag. Likewise for workshop and festival.
// Tags → booleans: after the tag list is complete the booleans are re-derived
// so that tags are always authoritative.
// The "workshop" catch-all tag is added whenever any specific workshop tag is
// present, enabling a single ?tag=workshop filter later.
func syncEventTypeTags(w *EventWriteRequest) {
	has := func(slug string) bool {
		return slices.Contains(w.Tags, slug)
	}
	add := func(slug string) {
		if !has(slug) {
			w.Tags = append(w.Tags, slug)
		}
	}
	// booleans → tags (for importers that set booleans directly)
	if w.HasBall {
		add("bal-folk")
	}
	if w.HasFestival {
		add("festival")
	}
	if w.HasWorkshop && !has("dance-workshop") && !has("musician-workshop") && !has("workshop") {
		add("workshop")
	}
	// tags → booleans (tags are now authoritative)
	w.HasBall = has("bal-folk")
	w.HasFestival = has("festival")
	w.HasWorkshop = has("dance-workshop") || has("musician-workshop") || has("workshop")
	// ensure workshop catch-all is always present when any workshop tag is set
	if w.HasWorkshop {
		add("workshop")
	}
}

// batchInsertPairs inserts (leftID, rightVal) rows into a junction table with
// a single multi-row INSERT, avoiding one query per row.
func batchInsertPairs[T any](q querier, table, leftCol, rightCol string, leftID int, rightVals []T) error {
	if len(rightVals) == 0 {
		return nil
	}
	placeholders := make([]string, len(rightVals))
	args := make([]any, 0, len(rightVals)*2)
	for i, v := range rightVals {
		placeholders[i] = "(?, ?)"
		args = append(args, leftID, v)
	}
	_, err := q.Exec("INSERT OR IGNORE INTO "+table+" ("+leftCol+", "+rightCol+") VALUES "+strings.Join(placeholders, ","), args...)
	return err
}

// eventTags returns the stored tags of an event.
func eventTags(q querier, eventID int) ([]string, error) {
	rows, err := q.Query("SELECT tag FROM event_tags WHERE event_id=?", eventID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tags []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		tags = append(tags, t)
	}
	return tags, rows.Err()
}

// syncEventTags replaces all event_tags rows for eventID with the given tags.
func syncEventTags(q querier, eventID int, tags []string) error {
	if _, err := q.Exec("DELETE FROM event_tags WHERE event_id = ?", eventID); err != nil {
		return err
	}
	clean := make([]string, 0, len(tags))
	for _, tag := range tags {
		if t := strings.TrimSpace(tag); t != "" {
			clean = append(clean, t)
		}
	}
	return batchInsertPairs(q, "event_tags", "event_id", "tag", eventID, clean)
}

type Tag struct {
	Slug       string `json:"slug"`
	Name       string `json:"name"`
	Category   string `json:"category"`
	Emoji      string `json:"emoji,omitempty"`
	HomeGroup  string `json:"home_group,omitempty"`
	Color      string `json:"color,omitempty"`
	SortOrder  int    `json:"sort_order"`
	EventCount int    `json:"event_count,omitempty"`
	// Synonyms/Hashtags (#1942, #1943): from tags.yaml, see tagSeedEntry.
	Synonyms map[string][]string `json:"synonyms,omitempty"`
	Hashtags []string            `json:"hashtags,omitempty"`
}

func knownTagSlugs() (map[string]bool, error) {
	rows, err := db.Query("SELECT slug FROM tags")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	slugs := make(map[string]bool)
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		slugs[s] = true
	}
	return slugs, nil
}

// filterKnownTags drops any tag not present in the tags vocabulary table.
// Feed sources (RSS/Atom categories, iCal VCATEGORY, JSON category/style
// fields) commonly use their own taxonomy unrelated to dansal's; those terms
// are silently discarded here rather than rejected as invalid (see #923).
func filterKnownTags(tags []string) []string {
	if len(tags) == 0 {
		return tags
	}
	known, err := knownTagSlugs()
	if err != nil {
		return tags
	}
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		if known[t] {
			out = append(out, t)
		}
	}
	return out
}

// categoryAliasMap returns the admin-configured mapping of raw feed category
// strings (e.g. "Bal Folk Termine") to known tag slugs (e.g. "bal-folk"),
// set up via the import preview UI or the /admin/category-mappings page (#1093).
func categoryAliasMap() (map[string]string, error) {
	rows, err := db.Query("SELECT category, tag_slug FROM category_aliases")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := make(map[string]string)
	for rows.Next() {
		var category, slug string
		if err := rows.Scan(&category, &slug); err != nil {
			return nil, err
		}
		m[category] = slug
	}
	return m, rows.Err()
}

// resolveFeedTags maps raw feed category strings through category_aliases to
// known tag slugs, then applies the same known-slug filter as filterKnownTags.
// This lets an admin map a feed's own taxonomy onto dansal's tags once (#1093)
// instead of every future fetch of that source importing untagged.
func resolveFeedTags(tags []string) []string {
	if len(tags) == 0 {
		return tags
	}
	known, err := knownTagSlugs()
	if err != nil {
		return filterKnownTags(tags)
	}
	aliases, err := categoryAliasMap()
	if err != nil {
		aliases = nil
	}
	seen := make(map[string]bool, len(tags))
	out := make([]string, 0, len(tags))
	add := func(t string) {
		if t != "" && known[t] && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	for _, t := range tags {
		if known[t] {
			add(t)
			continue
		}
		if slug, ok := aliases[t]; ok {
			add(slug)
		}
	}
	return out
}

// CategoryAlias maps a raw feed category string to a known tag slug (#1093).
type CategoryAlias struct {
	Category string `json:"category"`
	TagSlug  string `json:"tag_slug"`
}

// GET /api/v1/category-aliases
func getCategoryAliases(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	rows, err := db.Query("SELECT category, tag_slug FROM category_aliases ORDER BY category")
	if err != nil {
		writeInternalError(w, err)
		return
	}
	defer rows.Close()
	aliases := []CategoryAlias{}
	for rows.Next() {
		var a CategoryAlias
		if err := rows.Scan(&a.Category, &a.TagSlug); err != nil {
			writeInternalError(w, err)
			return
		}
		aliases = append(aliases, a)
	}
	json.NewEncoder(w).Encode(aliases)
}

// categoryAliasWriteAllowed matches the fetchURL() create-source policy:
// admins and regular users may manage category mappings, publishers may not.
func categoryAliasWriteAllowed(w http.ResponseWriter, callerRole string) bool {
	if callerRole == RolePublisher {
		writeError(w, "Forbidden: publishers may not manage category mappings", http.StatusForbidden)
		return false
	}
	if callerRole != RoleAdmin && callerRole != RoleUser {
		writeError(w, "Forbidden", http.StatusForbidden)
		return false
	}
	return true
}

// POST /api/v1/category-aliases
func createCategoryAlias(w http.ResponseWriter, r *http.Request) {
	_, callerRole := callerFromRequest(r)
	if !categoryAliasWriteAllowed(w, callerRole) {
		return
	}
	var req CategoryAlias
	if !decodeJSONBody(w, r, &req) {
		return
	}
	req.Category = strings.TrimSpace(req.Category)
	req.TagSlug = strings.TrimSpace(req.TagSlug)
	if req.Category == "" || req.TagSlug == "" {
		writeError(w, "category and tag_slug are required", http.StatusBadRequest)
		return
	}
	known, err := knownTagSlugs()
	if err != nil {
		writeInternalError(w, err)
		return
	}
	if !known[req.TagSlug] {
		writeError(w, fmt.Sprintf("unknown tag %q", req.TagSlug), http.StatusBadRequest)
		return
	}
	if _, err := db.Exec(
		"INSERT INTO category_aliases (category, tag_slug) VALUES (?, ?) ON CONFLICT(category) DO UPDATE SET tag_slug=excluded.tag_slug",
		req.Category, req.TagSlug,
	); err != nil {
		writeInternalError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// DELETE /api/v1/category-aliases?category=...
func deleteCategoryAlias(w http.ResponseWriter, r *http.Request) {
	_, callerRole := callerFromRequest(r)
	if !categoryAliasWriteAllowed(w, callerRole) {
		return
	}
	category := r.URL.Query().Get("category")
	if category == "" {
		writeError(w, "category is required", http.StatusBadRequest)
		return
	}
	if _, err := db.Exec("DELETE FROM category_aliases WHERE category = ?", category); err != nil {
		writeInternalError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func validateTags(tags []string) error {
	if len(tags) == 0 {
		return nil
	}
	known, err := knownTagSlugs()
	if err != nil {
		return err
	}
	for _, t := range tags {
		if !known[t] {
			return fmt.Errorf("unknown tag %q", t)
		}
	}
	return nil
}

// GET /api/v1/tags
func getTags(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if checkListETag(w, r, []string{"tags", "event_tags"}, false) { // #2145
		return
	}
	rows, err := db.Query(`
		SELECT t.slug, t.name, t.category, t.emoji, t.home_group, t.color, t.sort_order, t.synonyms, t.hashtags, COUNT(et.event_id) AS event_count
		FROM tags t
		LEFT JOIN event_tags et ON et.tag = t.slug
		GROUP BY t.slug, t.name, t.category, t.emoji, t.home_group, t.color, t.sort_order, t.synonyms, t.hashtags
		ORDER BY t.category, t.name`)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	defer rows.Close()
	tags := []Tag{}
	for rows.Next() {
		var t Tag
		var synonyms, hashtags string
		if err := rows.Scan(&t.Slug, &t.Name, &t.Category, &t.Emoji, &t.HomeGroup, &t.Color, &t.SortOrder, &synonyms, &hashtags, &t.EventCount); err != nil {
			writeInternalError(w, err)
			return
		}
		json.Unmarshal([]byte(synonyms), &t.Synonyms)
		json.Unmarshal([]byte(hashtags), &t.Hashtags)
		tags = append(tags, t)
	}
	json.NewEncoder(w).Encode(tags)
}
