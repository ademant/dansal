package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"html"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeEventAPI records the API writes the event form handlers make.
type fakeEventAPI struct {
	mu     sync.Mutex
	writes []string          // "METHOD /path"
	bodies map[string][]byte // last body per "METHOD /path"
}

func (f *fakeEventAPI) handler(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	key := r.Method + " " + r.URL.Path
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodGet {
		f.mu.Lock()
		f.writes = append(f.writes, key)
		f.bodies[key] = body
		f.mu.Unlock()
	}
	switch {
	case key == "GET /api/v1/events/42" || key == "PUT /api/v1/events/42":
		json.NewEncoder(w).Encode(map[string]any{"id": 42, "title": "Ball", "start_time": "2026-12-20T20:00:00Z"})
	case key == "POST /api/v1/events":
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode([]map[string]any{{"id": 43, "title": "Ball", "start_time": "2026-12-20T20:00:00Z"}})
	case key == "POST /api/v1/locations":
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{"id": 9, "location": "Kulturhaus"})
	case r.Method == http.MethodGet:
		w.Write([]byte(`[]`))
	default:
		w.Write([]byte(`{}`))
	}
}

func (f *fakeEventAPI) wrote(key string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, w := range f.writes {
		if w == key {
			return true
		}
	}
	return false
}

// eventFormRequest builds the multipart POST the event form submits, with an
// inline "new location" that has an address and coordinates.
func eventFormRequest(t *testing.T, target, locName string) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range map[string]string{
		"title":           "Ball",
		"date":            "2026-12-20",
		"start_time":      "20:00",
		"loc_choice":      "new",
		"new_loc_name":    locName,
		"new_loc_address": "Hauptstraße 5",
		"new_loc_zip":     "12345",
		"new_loc_town":    "Musterstadt",
		"new_loc_lat":     "51.123456",
		"new_loc_lng":     "9.654321",
	} {
		mw.WriteField(k, v)
	}
	mw.Close()
	r := httptest.NewRequest(http.MethodPost, target, &buf)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	return withSessionUser(r, &SessionUser{ID: 1, Role: "admin"})
}

func newLocTestEnv(t *testing.T) (*fakeEventAPI, *Config, *Templates, *DansalClient, *I18n) {
	t.Helper()
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	siteCfg = newSiteSettingsCache(db)

	f := &fakeEventAPI{bodies: map[string][]byte{}}
	api := httptest.NewServer(http.HandlerFunc(f.handler))
	t.Cleanup(api.Close)
	return f, &Config{Domain: "example.test"}, loadTemplates(), &DansalClient{BaseURL: api.URL, HTTP: api.Client()}, loadI18n("")
}

// #1980: an inline new location without a name, but with address and
// coordinates, must not be silently dropped — the form comes back with an
// error, the typed values kept, and nothing is written to the API.
func TestEventFormNewLocationWithoutNameIsRejected(t *testing.T) {
	cases := []struct {
		name   string
		target string
		handle func(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc
		write  string
	}{
		{"create", "/admin/events/new", func(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
			return (&server{cfg: cfg, tmpls: tmpls, client: client, i18n: i18n}).adminEventCreateHandler()
		}, "POST /api/v1/events"},
		{"edit", "/admin/events/42", func(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
			return (&server{cfg: cfg, tmpls: tmpls, client: client, i18n: i18n}).adminEventSaveHandler()
		}, "PUT /api/v1/events/42"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, cfg, tmpls, client, i18n := newLocTestEnv(t)
			req := eventFormRequest(t, tc.target+"?lang=en", "   ")
			req.SetPathValue("id", "42")
			rec := httptest.NewRecorder()
			tc.handle(cfg, tmpls, client, i18n)(rec, req)

			page := rec.Body.String()
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d, want the form re-rendered; body=%s", rec.Code, page)
			}
			if f.wrote(tc.write) || f.wrote("POST /api/v1/locations") {
				t.Fatalf("API writes %v — nothing may be saved while the location has no name", f.writes)
			}
			msg := html.EscapeString(i18n.T(req, "evt_loc_name_required"))
			if !strings.Contains(page, msg) {
				t.Errorf("error message %q not shown", msg)
			}
			for _, want := range []string{
				`value="Hauptstraße 5"`, `value="12345"`, `value="Musterstadt"`,
				`value="51.123456"`, `value="9.654321"`,
				`id="loc_choice" name="loc_choice" value="new"`, `aria-invalid="true"`,
			} {
				if !strings.Contains(page, want) {
					t.Errorf("re-rendered form lacks %s", want)
				}
			}
		})
	}
}

// With a name, the same submit goes through: create sends the location with
// the event and creates the standalone location; edit sends it with the update.
func TestEventFormNewLocationWithNameIsSaved(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		f, cfg, tmpls, client, i18n := newLocTestEnv(t)
		rec := httptest.NewRecorder()
		(&server{cfg: cfg, tmpls: tmpls, client: client, i18n: i18n}).adminEventCreateHandler()(rec, eventFormRequest(t, "/admin/events/new", "Kulturhaus"))
		if !f.wrote("POST /api/v1/events") || !f.wrote("POST /api/v1/locations") {
			t.Fatalf("writes = %v, want the event and the location created (status %d)", f.writes, rec.Code)
		}
		assertLocName(t, f.bodies["POST /api/v1/events"], "Kulturhaus")
		var loc Location
		json.Unmarshal(f.bodies["POST /api/v1/locations"], &loc)
		if loc.Location != "Kulturhaus" || loc.Latitude == nil || *loc.Latitude != 51.123456 {
			t.Errorf("created location = %+v", loc)
		}
	})
	t.Run("edit", func(t *testing.T) {
		f, cfg, tmpls, client, i18n := newLocTestEnv(t)
		req := eventFormRequest(t, "/admin/events/42", "Kulturhaus")
		req.SetPathValue("id", "42")
		rec := httptest.NewRecorder()
		(&server{cfg: cfg, tmpls: tmpls, client: client, i18n: i18n}).adminEventSaveHandler()(rec, req)
		if !f.wrote("PUT /api/v1/events/42") {
			t.Fatalf("writes = %v, want the event updated (status %d)", f.writes, rec.Code)
		}
		assertLocName(t, f.bodies["PUT /api/v1/events/42"], "Kulturhaus")
	})
}

func assertLocName(t *testing.T, body []byte, want string) {
	t.Helper()
	var ev struct {
		Location EventLocReq `json:"location"`
	}
	if err := json.Unmarshal(body, &ev); err != nil {
		t.Fatalf("event body: %v (%s)", err, body)
	}
	if ev.Location.Location != want || ev.Location.Address != "Hauptstraße 5" {
		t.Errorf("event location = %+v, want name %q with the typed address", ev.Location, want)
	}
}
