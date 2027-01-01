package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// #2002: the share text is the Telegram post as plain text — same lines, no
// HTML markup or escaping.
func TestEventPostTextPlain(t *testing.T) {
	tgBerlin(t)
	setConf(&Config{Server: ServerConfig{BaseURL: "https://cal.example"}})
	e := tgEvent{ID: 7, Title: "Bal <b>& Co</b>", Start: at(t, "2026-12-05 20:00"), End: at(t, "2026-12-05 23:00"),
		Venue: "Kulturhaus (Saal)", Town: "Kassel", Tags: []string{"bal-folk", "fest-noz"}}
	extra := map[string][]string{"bal-folk": {"Balfolk", "Folkbal"}}
	got := eventPostText(e, "de", extra, false)
	want := "Bal <b>& Co</b>\n📅 Sa 05.12.2026 20:00–23:00\n📍 Kulturhaus (Saal), Kassel\n#BalFolk #FestNoz #Folkbal\nhttps://cal.example/events/7"
	if got != want {
		t.Errorf("text =\n%s\nwant\n%s", got, want)
	}
	e.Cancelled = true
	if c := eventPostText(e, "en", nil, false); !strings.HasPrefix(c, "❌ CANCELLED: Bal <b>& Co</b>\n") {
		t.Errorf("cancelled text = %q", c)
	}
}

func TestGetEventShareText(t *testing.T) {
	tgBerlin(t)
	old, oldCfg := db, conf()
	t.Cleanup(func() {
		db = old
		setConf(oldCfg)
	})
	conn, err := sql.Open("sqlite3", memDBDSN(""))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	db = conn
	if err := createTables(); err != nil {
		t.Fatal(err)
	}
	migrateDB()
	setConf(&Config{Server: ServerConfig{BaseURL: "https://cal.example"}})
	start := at(t, "2026-12-12 20:00")
	db.Exec(`INSERT INTO locations (id, location, town) VALUES (1, 'Kulturhaus', 'Rennes')`)
	db.Exec(`INSERT INTO events (id, title, description, start_time, end_time, is_published, location_id) VALUES (1, 'Bal Folk', '', ?, ?, 1, 1)`, start, start+3*3600)
	db.Exec(`INSERT INTO events (id, title, description, start_time, end_time, is_published) VALUES (2, 'Draft', '', ?, ?, 0)`, start, start+3600)
	db.Exec(`INSERT INTO event_tags (event_id, tag) VALUES (1, 'bal-folk')`)

	get := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.SetPathValue("id", strings.Split(strings.TrimPrefix(path, "/api/v1/events/"), "/")[0])
		rec := httptest.NewRecorder()
		getEventShareText(rec, req)
		return rec
	}
	rec := get("/api/v1/events/1/share-text?lang=en")
	var body struct {
		Text string `json:"text"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	// The hashtag line also carries the seeded vocabulary's extra hashtags.
	lines := strings.Split(body.Text, "\n")
	if len(lines) != 5 || lines[0] != "Bal Folk" || lines[1] != "📅 Sat 12.12.2026 20:00–23:00" ||
		lines[2] != "📍 Kulturhaus, Rennes" || !strings.HasPrefix(lines[3], "#BalFolk") ||
		lines[4] != "https://cal.example/events/1" {
		t.Errorf("text =\n%s", body.Text)
	}
	if strings.Contains(body.Text, "<") {
		t.Errorf("plain text must not contain markup: %q", body.Text)
	}
	if rec := get("/api/v1/events/2/share-text"); rec.Code != http.StatusNotFound {
		t.Errorf("unpublished event: status %d, want 404", rec.Code)
	}
	if rec := get("/api/v1/events/99/share-text"); rec.Code != http.StatusNotFound {
		t.Errorf("missing event: status %d, want 404", rec.Code)
	}
	if rec := get("/api/v1/events/1/share-text?lang=xx"); rec.Code != http.StatusOK {
		t.Errorf("unknown lang: status %d, want 200 with the default language", rec.Code)
	}
}
