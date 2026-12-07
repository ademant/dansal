package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// #2010: organizations.relay_opt_out defaults to false (shared), a PUT that
// omits the field leaves it alone (clients like wp-dansal don't know it),
// and PUT/PATCH with the field set it.
func TestOrganizationRelayOptOut(t *testing.T) {
	setupDedupTestDB(t)
	if orgAvatars == nil {
		orgAvatars = newAvatarSet(t.TempDir(), "/api/v1/org-avatars/")
	}
	db.Exec("INSERT INTO users (id, email, role) VALUES (1, 'admin@example.org', 'admin')")
	db.Exec("INSERT INTO organizations (id, name) VALUES (1, 'Org')")

	do := func(h http.HandlerFunc, method, body string) {
		t.Helper()
		r := mediaTestRequest(method, "/api/v1/organizations/1", body)
		if method == http.MethodPatch {
			r.Header.Set("Content-Type", "application/merge-patch+json")
		}
		r.SetPathValue("id", "1")
		rw := httptest.NewRecorder()
		h(rw, r)
		if rw.Code != http.StatusOK {
			t.Fatalf("%s %s = %d: %s", method, body, rw.Code, rw.Body)
		}
	}
	optOut := func() bool {
		t.Helper()
		r := mediaTestRequest("GET", "/api/v1/organizations/1", "")
		r.SetPathValue("id", "1")
		rw := httptest.NewRecorder()
		getOrganization(rw, r)
		var o Organization
		json.Unmarshal(rw.Body.Bytes(), &o)
		return o.RelayOptOut
	}

	if optOut() {
		t.Fatal("new organization must be shared by default")
	}
	do(updateOrganization, http.MethodPut, `{"name":"Org","relay_opt_out":true}`)
	if !optOut() {
		t.Fatal("PUT relay_opt_out=true not stored")
	}
	do(updateOrganization, http.MethodPut, `{"name":"Org","description":"x"}`)
	if !optOut() {
		t.Fatal("PUT without the field must leave the opt-out unchanged")
	}
	do(patchOrganization, http.MethodPatch, `{"relay_opt_out":false}`)
	if optOut() {
		t.Fatal("PATCH relay_opt_out=false not stored")
	}
}
