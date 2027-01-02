package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// #1951: website fields are normalized on save and invalid ones are refused
// with a 400 naming the field.
func TestWebsiteValidationOnSave(t *testing.T) {
	setupDedupTestDB(t)
	db.Exec("INSERT INTO users (id, email, display_name, role) VALUES (1, 'admin@example.test', 'Admin', 'admin')")
	if orgAvatars == nil {
		orgAvatars = newAvatarSet(t.TempDir(), "/api/v1/org-avatars/")
	}

	w := httptest.NewRecorder()
	createOrganization(w, entityReq("POST", "/api/v1/organizations", `{"name":"Wandern","website":"www.wandernundtanzen.de"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("create: status = %d, body=%s", w.Code, w.Body.String())
	}
	var org Organization
	json.Unmarshal(w.Body.Bytes(), &org)
	if org.Website != "https://www.wandernundtanzen.de" {
		t.Errorf("stored website = %q, want https:// prefix", org.Website)
	}

	w = httptest.NewRecorder()
	createOrganization(w, entityReq("POST", "/api/v1/organizations", `{"name":"Kulturkreis","website":"Kulturkreis -Mülheim.de"}`))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "website") {
		t.Errorf("invalid website: status = %d body=%s, want 400 naming website", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	createInstructor(w, entityReq("POST", "/api/v1/instructors", `{"name":"Anna","website":"javascript:alert(1)"}`))
	if w.Code != http.StatusBadRequest {
		t.Errorf("instructor javascript: website: status = %d, want 400", w.Code)
	}
}

// #1951 migration 57: stored values are normalized where they parse; the
// others stay and are counted for a manual fix.
func TestNormalizeStoredWebsites(t *testing.T) {
	setupDedupTestDB(t)
	db.Exec(`INSERT INTO organizations (id, name, website) VALUES
		(101, 'a', 'Kulturforum-Logenhaus.de'),
		(102, 'b', 'Kulturkreis -Mülheim.de'),
		(103, 'c', 'https://ok.example.org'),
		(104, 'd', '')`)
	db.Exec(`INSERT INTO instructors (id, name, website) VALUES (201, 'i', 'www.tanz.de')`)

	fixed, invalid, err := normalizeStoredWebsites(db)
	if err != nil {
		t.Fatal(err)
	}
	if fixed != 2 || invalid != 1 {
		t.Errorf("fixed/invalid = %d/%d, want 2/1", fixed, invalid)
	}
	for id, want := range map[int]string{101: "https://Kulturforum-Logenhaus.de", 102: "Kulturkreis -Mülheim.de", 103: "https://ok.example.org", 104: ""} {
		var got string
		db.QueryRow("SELECT COALESCE(website,'') FROM organizations WHERE id=?", id).Scan(&got)
		if got != want {
			t.Errorf("org %d website = %q, want %q", id, got, want)
		}
	}
	var inst string
	db.QueryRow("SELECT website FROM instructors WHERE id=201").Scan(&inst)
	if inst != "https://www.tanz.de" {
		t.Errorf("instructor website = %q", inst)
	}
}
