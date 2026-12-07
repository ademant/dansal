package main

import (
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// #2002: the web endpoint proxies the API's plain-text announcement in the
// page language, and answers JSON errors (no login redirect).
func TestAdminEventShareTextHandler(t *testing.T) {
	var gotPath string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.RequestURI()
		if r.URL.Path == "/api/v1/events/99/share-text" {
			http.Error(w, `{"error":"Event not found"}`, http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"text":"Bal Folk\n📅 Sa 12.12.2026 20:00"}`))
	}))
	defer api.Close()
	h := adminEventShareTextHandler(&DansalClient{BaseURL: api.URL, HTTP: api.Client()}, loadI18n(""))

	call := func(id string, user *SessionUser) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/admin/events/"+id+"/share-text", nil)
		req.SetPathValue("id", id)
		req.AddCookie(&http.Cookie{Name: "dsw_lang", Value: "fr"})
		if user != nil {
			req = withSessionUser(req, user)
		}
		rec := httptest.NewRecorder()
		h(rec, req)
		return rec
	}

	if rec := call("5", nil); rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Header().Get("Content-Type"), "json") {
		t.Errorf("logged out: status %d, type %q; want 401 JSON", rec.Code, rec.Header().Get("Content-Type"))
	}
	rec := call("5", &SessionUser{ID: 3, Role: "user"})
	var body struct {
		Text string `json:"text"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil || !strings.HasPrefix(body.Text, "Bal Folk\n📅") {
		t.Fatalf("logged in: status %d, body %s", rec.Code, rec.Body.String())
	}
	if gotPath != "/api/v1/events/5/share-text?lang=fr" {
		t.Errorf("API path = %q, want the page language passed on", gotPath)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
	}
	if rec := call("99", &SessionUser{ID: 3, Role: "user"}); rec.Code != http.StatusNotFound {
		t.Errorf("missing event: status %d, want 404", rec.Code)
	}
}

// The 📝 button and its dialog appear only for a logged-in user on a
// published event, and the page's inline JS still parses.
func TestEventPagePostTextButton(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	old := siteCfg
	defer func() { siteCfg = old }()
	siteCfg = newSiteSettingsCache(db)
	tmpls, i18n, cfg := loadTemplates(), loadI18n(""), &Config{Domain: "example.test"}

	render := func(ev Event, user *SessionUser) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/events/1", nil)
		req.AddCookie(&http.Cookie{Name: "dsw_lang", Value: "en"})
		if user != nil {
			req = withSessionUser(req, user)
		}
		rec := httptest.NewRecorder()
		renderTemplate(rec, tmpls.event, tmplData(req, cfg, i18n, ev.Title, EventData{Event: ev}))
		b, _ := io.ReadAll(rec.Body)
		if rec.Code != http.StatusOK || strings.Contains(string(b), "template error") {
			t.Fatalf("status %d, body tail %s", rec.Code, b[max(0, len(b)-500):])
		}
		return string(b)
	}
	ev := Event{ID: 1, Title: "Bal Folk", StartTime: "2099-12-12T20:00:00+01:00", EndTime: "2099-12-12T23:00:00+01:00", IsPublished: true}
	user := &SessionUser{ID: 3, Role: "user"}

	body := render(ev, user)
	for _, want := range []string{`id="post-text-btn" data-event-id="1"`, `id="post-text-dialog"`, `Text for groups &amp; social media`, `data-msg-error="Could not load the text."`} {
		if !strings.Contains(body, want) {
			t.Errorf("logged-in page missing %s", want)
		}
	}
	checkInlineJS(t, body)
	if strings.Contains(render(ev, nil), `id="post-text-btn"`) {
		t.Error("anonymous visitors must not get the post-text button")
	}
	ev.IsPublished = false
	if strings.Contains(render(ev, user), `id="post-text-btn"`) {
		t.Error("unpublished events have no share text")
	}
}
