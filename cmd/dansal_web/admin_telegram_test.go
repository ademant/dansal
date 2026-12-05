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

// TestSmokeRenderOrgEditTelegram (#1945): the org edit page carries the
// Telegram fieldset with its translated texts and the language choice.
func TestSmokeRenderOrgEditTelegram(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	siteCfg = newSiteSettingsCache(db)

	req := httptest.NewRequest(http.MethodGet, "/admin/organizations/5/edit?lang=de", nil)
	req = withSessionUser(req, &SessionUser{ID: 1, Role: "admin"})
	rec := httptest.NewRecorder()
	renderTemplate(rec, loadTemplates().adminOrgEdit, tmplData(req, &Config{Domain: "example.test"}, loadI18n(""), "t",
		AdminOrgEditData{Org: Organization{ID: 5, Name: "Folk"}, IsAdmin: true}))
	body, _ := io.ReadAll(rec.Body)
	s := string(body)
	if rec.Code != http.StatusOK || strings.Contains(s, "template error") {
		t.Fatalf("status=%d body=%s", rec.Code, s)
	}
	for _, want := range []string{`id="sec-telegram"`, "Telegram-Gruppe", `fetch('/admin/orgs/'+orgID+'/telegram')`, `<option value="nl">`} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q", want)
		}
	}
}

// TestAdminOrgTelegramSaveRelaysRefusal: the API's verification message
// reaches the form as a 400 with {"error"}.
func TestAdminOrgTelegramSaveRelaysRefusal(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/organizations/5/telegram" && r.Method == http.MethodPut:
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": "Telegram: the bot is not allowed to post in this chat"})
		default:
			json.NewEncoder(w).Encode([]any{})
		}
	}))
	defer api.Close()
	client := &DansalClient{BaseURL: api.URL, HTTP: api.Client()}
	req := httptest.NewRequest(http.MethodPost, "/admin/orgs/5/telegram", strings.NewReader(`{"chat_id":"-100123456","enabled":true}`))
	req.SetPathValue("id", "5")
	req = withSessionUser(req, &SessionUser{ID: 1, Role: "admin"})
	rec := httptest.NewRecorder()
	adminOrgTelegramSaveHandler(client)(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "not allowed to post") {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body)
	}
}
