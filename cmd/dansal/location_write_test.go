package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func authzCall(mux http.Handler, token, method, url, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, url, strings.NewReader(body))
	r.RemoteAddr = "192.0.2.1:5"
	r.Header.Set("Content-Type", "application/json")
	if method == http.MethodPatch {
		r.Header.Set("Content-Type", "application/merge-patch+json")
	}
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	return w
}

func mustExecSQL(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// #2437: members of an organization linked to a building manage its rooms.
func TestRoomAccessThroughBuilding(t *testing.T) {
	mux, tokens := newAuthzServer(t)
	user := tokens["user"]
	if w := authzCall(mux, user, "POST", "/api/v1/locations/1/children", `{"name":"Room"}`); w.Code != http.StatusForbidden {
		t.Fatalf("foreign building: add room = %d", w.Code)
	}
	mustExecSQL(t, "INSERT INTO locations(id,location,town,parent_id) VALUES(8,'Foreign room','T',1)")
	for _, c := range [][2]string{{"PATCH", `{"short_name":"x"}`}, {"PUT", `{"location":"x"}`}, {"DELETE", ""}} {
		if w := authzCall(mux, user, c[0], "/api/v1/locations/8", c[1]); w.Code != http.StatusForbidden {
			t.Errorf("foreign room: %s = %d", c[0], w.Code)
		}
	}

	mustExecSQL(t, "INSERT INTO location_organizations(location_id,organization_id) VALUES(1,2)")
	w := authzCall(mux, user, "POST", "/api/v1/locations/1/children", `{"name":"Room"}`)
	var room Location
	if err := json.Unmarshal(w.Body.Bytes(), &room); err != nil || w.Code != http.StatusCreated {
		t.Fatalf("add room = %d %s", w.Code, w.Body)
	}
	if room.UpdatedBy != "u@example.org" || room.UpdatedAt == 0 {
		t.Errorf("new room stamped by %q at %d", room.UpdatedBy, room.UpdatedAt)
	}
	url := w.Result().Header.Get("Location")
	if url == "" {
		url = "/api/v1/locations/" + strconv.Itoa(room.ID)
	}
	if w := authzCall(mux, user, "PATCH", url, `{"short_name":"R"}`); w.Code != http.StatusOK {
		t.Errorf("edit room = %d %s", w.Code, w.Body)
	}
	if w := authzCall(mux, user, "DELETE", url, ""); w.Code >= 300 {
		t.Errorf("delete room = %d %s", w.Code, w.Body)
	}
	// A link to a room gives no access to the building.
	mustExecSQL(t, "DELETE FROM location_organizations WHERE organization_id=2")
	mustExecSQL(t, "INSERT INTO location_organizations(location_id,organization_id) VALUES(8,2)")
	if w := authzCall(mux, user, "PATCH", "/api/v1/locations/1", `{"short_name":"x"}`); w.Code != http.StatusForbidden {
		t.Errorf("building through its room = %d", w.Code)
	}
}

// #2413: a location write and its aliases and organization links succeed or
// fail together.
func TestLocationWriteIsAtomic(t *testing.T) {
	for _, table := range []string{"location_aliases", "location_organizations"} {
		t.Run(table, func(t *testing.T) {
			mux, tokens := newAuthzServer(t)
			mustExecSQL(t, "INSERT INTO location_organizations(location_id,organization_id) VALUES(1,2)")
			mustExecSQL(t, "INSERT INTO location_aliases(location_id,alias) VALUES(1,'Old')")
			mustExecSQL(t, "CREATE TRIGGER fail BEFORE INSERT ON "+table+" BEGIN SELECT RAISE(ABORT,'test'); END")
			before := dbSnapshot(t)
			body := `{"location":"New","organization_ids":[2],"aliases":["New alias"]}`
			for _, c := range [][2]string{{"PUT", "/api/v1/locations/1"}, {"PATCH", "/api/v1/locations/1"}, {"POST", "/api/v1/locations"}} {
				if w := authzCall(mux, tokens["user"], c[0], c[1], body); w.Code != http.StatusInternalServerError {
					t.Errorf("%s = %d %s", c[0], w.Code, w.Body)
				}
			}
			if d := foreignChanges(before, dbSnapshot(t)); len(d) > 0 {
				t.Errorf("partly written: %s", strings.Join(d, "\n"))
			}
			var n int
			db.QueryRow("SELECT COUNT(*) FROM locations").Scan(&n)
			if n != 2 {
				t.Errorf("%d locations after a failed create, want 2", n)
			}
		})
	}
}

func TestLocationUnknownOrganization(t *testing.T) {
	mux, _ := newAuthzServer(t)
	w := authzCall(mux, testSession(t, 1), "POST", "/api/v1/locations", `{"location":"X","organization_ids":[99]}`)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"organization_ids"`) {
		t.Errorf("unknown organization = %d %s", w.Code, w.Body)
	}
}

func TestLocationMergeIsAtomic(t *testing.T) {
	for _, op := range []string{
		"INSERT ON location_aliases", "INSERT ON location_organizations", "UPDATE OF location_id ON events", "UPDATE OF address ON locations",
	} {
		t.Run(op, func(t *testing.T) {
			mux, _ := newAuthzServer(t)
			mustExecSQL(t, "UPDATE locations SET address='Street 1' WHERE id=1")
			mustExecSQL(t, "INSERT INTO location_aliases(location_id,alias) VALUES(1,'Old')")
			mustExecSQL(t, "INSERT INTO location_organizations(location_id,organization_id) VALUES(1,3)")
			mustExecSQL(t, "CREATE TRIGGER fail BEFORE "+op+" BEGIN SELECT RAISE(ABORT,'test'); END")
			before := dbSnapshot(t)
			w := authzCall(mux, testSession(t, 1), "POST", "/api/v1/locations/merge", `{"keep_id":2,"merge_id":1}`)
			if w.Code != http.StatusInternalServerError {
				t.Errorf("merge = %d %s", w.Code, w.Body)
			}
			if d := foreignChanges(before, dbSnapshot(t)); len(d) > 0 {
				t.Errorf("partly merged: %s", strings.Join(d, "\n"))
			}
		})
	}
}

// The GeoJSON import creates new locations (the INSERT had one placeholder too
// many, so every new one was skipped) and links known organizations only.
func TestImportLocationsGeoJSON(t *testing.T) {
	newAuthzServer(t)
	resp := importGeoJSON(t, `{"type":"FeatureCollection","features":[
		{"type":"Feature","geometry":{"type":"Point","coordinates":[8.5,50.1]},
		 "properties":{"name":"Imported Hall","town":"Elsewhere","organization_ids":[2,99]}}]}`)
	var id int
	var orgs string
	db.QueryRow("SELECT id FROM locations WHERE location='Imported Hall'").Scan(&id)
	db.QueryRow("SELECT COALESCE(GROUP_CONCAT(organization_id),'') FROM location_organizations WHERE location_id=?", id).Scan(&orgs)
	if id == 0 || orgs != "2" {
		t.Errorf("imported id %d with organizations %q: %+v", id, orgs, resp)
	}
}

func importGeoJSON(t *testing.T, body string) adminResponse {
	t.Helper()
	path := filepath.Join(t.TempDir(), "l.geojson")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return adminImportLocationsGeoJSON(adminRequest{Path: path})
}
