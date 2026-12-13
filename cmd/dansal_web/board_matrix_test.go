package main

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestEventBoardMatrixLink (#2136): the board shows the room link only when
// the API reports an open room.
func TestEventBoardMatrixLink(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	siteCfg = newSiteSettingsCache(db)
	tmpls := loadTemplates()
	i18n := loadI18n("")
	req := httptest.NewRequest(http.MethodGet, "/events/1", nil)
	render := func(e Event) string {
		rec := httptest.NewRecorder()
		renderTemplate(rec, tmpls.event, tmplData(req, &Config{Domain: "example.test"}, i18n, e.Title, EventData{Event: e}))
		return rec.Body.String()
	}
	body := render(Event{ID: 1, Title: "Bal", StartTime: "2027-03-13T20:00:00+01:00", MatrixRoomURL: "https://matrix.to/#/%21room:hs"})
	if !strings.Contains(body, `href="https://matrix.to/#/%21room:hs"`) || !strings.Contains(body, `class="board-matrix"`) {
		t.Error("board lacks the Matrix room link")
	}
	if strings.Contains(render(Event{ID: 2, Title: "Bal", StartTime: "2027-03-13T20:00:00+01:00"}), `class="board-matrix"`) {
		t.Error("link shown without a room")
	}
}
