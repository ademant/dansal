package main

import (
	"net/http"
	"strings"

	"github.com/ademant/dansal/internal/logging"
	"github.com/ademant/dansal/internal/strutil"
)

// Organisation page URLs (#2218): an org's page and fediverse actor live at
// /org/{slug}, where the slug is actor_name when set, else
// strutil.OrgSlug(name) — the same rule as dansal-web's effectiveSlug. The DB
// only keeps names unique byte for byte, so "test" and "Test", or "Bal Folk
// Köln" and "Bal-Folk Koln", got one URL and one of them no reachable page.
// Every create/rename therefore checks the effective slug here; there is no
// column to index, the org list is small.

// orgEffectiveSlug is the URL slug of an org with this name and actor_name.
func orgEffectiveSlug(name, actorName string) string {
	if actorName != "" {
		return actorName
	}
	return strutil.OrgSlug(name)
}

// checkOrgIdentity validates an org's name and actor_name against every other
// org (selfID 0 when creating) and writes the field error on failure: empty
// name or one without letters/digits (400), the reserved actor "relay", the
// same name or the same page URL as another org (409).
func checkOrgIdentity(w http.ResponseWriter, selfID int, name, actorName string) bool {
	if strings.TrimSpace(name) == "" {
		writeFieldError(w, "name", fieldRequired, "name is required", http.StatusBadRequest)
		return false
	}
	if strutil.OrgSlug(name) == "" {
		writeFieldError(w, "name", fieldInvalid, "name needs at least one letter or digit", http.StatusBadRequest)
		return false
	}
	if actorName == "relay" {
		writeFieldError(w, "actor_name", fieldReserved, "actor_name 'relay' is reserved", http.StatusConflict)
		return false
	}
	slug := orgEffectiveSlug(name, actorName)
	rows, err := db.Query("SELECT id, name, COALESCE(actor_name,'') FROM organizations WHERE id != ?", selfID)
	if err != nil {
		writeInternalError(w, err)
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var id int
		var otherName, otherActor string
		if rows.Scan(&id, &otherName, &otherActor) != nil {
			continue
		}
		if otherName == name || orgEffectiveSlug(otherName, otherActor) == slug {
			if actorName != "" && otherName != name {
				writeFieldError(w, "actor_name", fieldDuplicate, "actor_name already in use", http.StatusConflict)
			} else {
				writeFieldError(w, "name", fieldDuplicate, "name already in use", http.StatusConflict)
			}
			return false
		}
	}
	return true
}

// logOrgSlugCollisions reports orgs that already share a page URL (data from
// before #2218), so an instance can clean them up; it changes nothing.
func logOrgSlugCollisions() {
	rows, err := db.Query("SELECT id, name, COALESCE(actor_name,'') FROM organizations ORDER BY id")
	if err != nil {
		return
	}
	defer rows.Close()
	first := map[string]int{}
	for rows.Next() {
		var id int
		var name, actor string
		if rows.Scan(&id, &name, &actor) != nil {
			continue
		}
		slug := orgEffectiveSlug(name, actor)
		if prev, ok := first[slug]; ok {
			logging.Warnf("organizations: slug collision /org/%s: #%d and #%d share it; rename one or set an actor name", slug, prev, id)
			continue
		}
		first[slug] = id
	}
}
