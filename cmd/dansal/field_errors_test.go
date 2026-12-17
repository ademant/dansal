package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fieldErrBody struct {
	Error     string `json:"error"`
	ErrorCode string `json:"error_code"`
	Field     string `json:"field"`
}

// fieldTestDB is setupDedupTestDB plus the avatar sets org/instructor
// responses read.
func fieldTestDB(t *testing.T) {
	t.Helper()
	setupDedupTestDB(t)
	if orgAvatars == nil || instructorAvatars == nil {
		initAvatarCaches(t.TempDir())
	}
}

func callJSON(t *testing.T, h http.HandlerFunc, method, target, id, body string, ct ...string) (int, fieldErrBody) {
	t.Helper()
	r := entityReq(method, target, body)
	r.Header.Set("Content-Type", "application/json")
	if len(ct) > 0 {
		r.Header.Set("Content-Type", ct[0])
	}
	if id != "" {
		r.SetPathValue("id", id)
	}
	w := httptest.NewRecorder()
	h(w, r)
	var b fieldErrBody
	json.Unmarshal(w.Body.Bytes(), &b)
	return w.Code, b
}

// #2215: a missing or unreadable event time is a 400 naming the field, not
// a 500; the shared create path returns a *fieldError imports can log.
func TestEventTimeFieldErrors(t *testing.T) {
	fieldTestDB(t)
	cases := []struct {
		body, field, code string
	}{
		{`{"title":"x","start_time":"","end_time":"2027-01-01T22:00:00"}`, "start_time", fieldRequired},
		{`{"title":"x","start_time":"tomorrow","end_time":"2027-01-01T22:00:00"}`, "start_time", fieldInvalid},
		{`{"title":"x","start_time":"2027-01-01T20:00:00"}`, "end_time", fieldRequired},
		{`{"title":"x","start_time":"2027-01-01T20:00:00","end_time":"late"}`, "end_time", fieldInvalid},
	}
	for _, c := range cases {
		code, b := callJSON(t, createEvent, http.MethodPost, "/api/v1/events", "", c.body)
		if code != http.StatusBadRequest || b.Field != c.field || b.ErrorCode != c.code {
			t.Errorf("%s: %d %+v, want 400 %s/%s", c.body, code, b, c.field, c.code)
		}
	}
	_, _, err := createEventFromRequest(db, EventCreateRequest{Title: "imp", StartTime: "bad", EndTime: "bad"}, 0, true, nil)
	if err == nil || !strings.HasPrefix(err.Error(), "start_time: ") {
		t.Errorf("import error text = %v", err)
	}
}

// #2217: field-specific refusals carry field + error_code.
func TestFieldTaggedRefusals(t *testing.T) {
	fieldTestDB(t)
	cases := []struct {
		name                string
		h                   http.HandlerFunc
		target, body, field string
		code                string
		status              int
	}{
		{"location name", createLocation, "/api/v1/locations", `{"location":""}`, "location", fieldRequired, 400},
		{"location country", createLocation, "/api/v1/locations", `{"location":"Hall","country_code":"deu"}`, "country_code", fieldInvalid, 400},
		{"instructor", createInstructor, "/api/v1/instructors", `{"name":""}`, "name", fieldRequired, 400},
		{"dance", createDance, "/api/v1/dances", `{"name":""}`, "name", fieldRequired, 400},
		{"series", createSeries, "/api/v1/series", `{"title":""}`, "title", fieldRequired, 400},
		{"org name", createOrganization, "/api/v1/organizations", `{"name":""}`, "name", fieldRequired, 400},
		{"org relay", createOrganization, "/api/v1/organizations", `{"name":"Relay Folk","actor_name":"relay"}`, "actor_name", fieldReserved, 409},
	}
	for _, c := range cases {
		code, b := callJSON(t, c.h, http.MethodPost, c.target, "", c.body)
		if code != c.status || b.Field != c.field || b.ErrorCode != c.code {
			t.Errorf("%s: %d %+v, want %d %s/%s", c.name, code, b, c.status, c.field, c.code)
		}
	}
}

// #2218: two orgs never share a page URL (effective slug).
func TestOrgSlugCollisions(t *testing.T) {
	fieldTestDB(t)
	create := func(body string) (int, fieldErrBody) {
		return callJSON(t, createOrganization, http.MethodPost, "/api/v1/organizations", "", body)
	}
	for _, body := range []string{`{"name":"test"}`, `{"name":"Bal Folk Köln"}`, `{"name":"Other","actor_name":"tanzhaus"}`} {
		if code, b := create(body); code != http.StatusCreated && code != http.StatusOK {
			t.Fatalf("seed %s: %d %+v", body, code, b)
		}
	}
	refused := []struct{ body, field, code string }{
		{`{"name":"Test"}`, "name", fieldDuplicate},
		{`{"name":"test "}`, "name", fieldDuplicate},
		{`{"name":"Bal-Folk Koln"}`, "name", fieldDuplicate},
		{`{"name":"Tanzhaus"}`, "name", fieldDuplicate},                      // slug = another org's actor_name
		{`{"name":"New","actor_name":"test"}`, "actor_name", fieldDuplicate}, // actor = another org's name slug
		{`{"name":"!!!"}`, "name", fieldInvalid},
	}
	for _, c := range refused {
		code, b := create(c.body)
		if b.Field != c.field || b.ErrorCode != c.code || (code != http.StatusConflict && code != http.StatusBadRequest) {
			t.Errorf("%s: %d %+v, want %s/%s", c.body, code, b, c.field, c.code)
		}
	}

	var testID, otherID string
	db.QueryRow("SELECT CAST(id AS TEXT) FROM organizations WHERE name='test'").Scan(&testID)
	db.QueryRow("SELECT CAST(id AS TEXT) FROM organizations WHERE name='Other'").Scan(&otherID)
	patch := func(id, body string) (int, fieldErrBody) {
		return callJSON(t, patchOrganization, http.MethodPatch, "/api/v1/organizations/"+id, id, body, "application/merge-patch+json")
	}
	// Renaming to its own name in another case stays allowed.
	if code, b := patch(testID, `{"name":"Test"}`); code != http.StatusOK {
		t.Errorf("own rename: %d %+v", code, b)
	}
	// Renaming onto another org's exact name or slug: 409, not 500.
	if code, b := patch(otherID, `{"name":"Test","actor_name":""}`); code != http.StatusConflict || b.Field != "name" {
		t.Errorf("rename onto existing: %d %+v", code, b)
	}
	if code, b := patch(otherID, `{"name":"TEST!","actor_name":""}`); code != http.StatusConflict || b.Field != "name" {
		t.Errorf("rename onto slug: %d %+v", code, b)
	}
}
