package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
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
		t.Error("link shown although the chat is not offered")
	}
	// #2159: no room yet → a POST button that has it created.
	body = render(Event{ID: 3, Title: "Bal", StartTime: "2027-03-13T20:00:00+01:00", MatrixChat: true})
	if !strings.Contains(body, `action="/events/3/matrix"`) || !strings.Contains(body, `method="post"`) {
		t.Error("board lacks the create-room button")
	}
}

// TestMatrixRoomHandler (#2159): redirect to the room, back to the board
// when unavailable, per-IP limit.
func TestMatrixRoomHandler(t *testing.T) {
	oldCall, oldThr := apSocketCall, matrixRoomThrottle
	t.Cleanup(func() { apSocketCall, matrixRoomThrottle = oldCall, oldThr })
	matrixRoomThrottle = newSubmissionThrottleForget(2, time.Hour, time.Hour)
	reply := "https://matrix.to/#/%21r:hs"
	var gotEvent int
	apSocketCall = func(_ string, req apSocketRequest, out any) error {
		gotEvent = req.EventID
		if req.Cmd != "matrix-room" {
			t.Errorf("cmd = %q", req.Cmd)
		}
		if reply == "" {
			return errors.New("unavailable")
		}
		return json.Unmarshal([]byte(`{"url":"`+reply+`"}`), out)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /events/{id}/matrix", matrixRoomHandler(&Config{}))
	post := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/events/7/matrix", nil)
		req.RemoteAddr = "192.0.2.1:1234"
		mux.ServeHTTP(rec, req)
		return rec
	}
	if rec := post(); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != reply || gotEvent != 7 {
		t.Errorf("created: %d %q event %d", rec.Code, rec.Header().Get("Location"), gotEvent)
	}
	reply = ""
	if rec := post(); !strings.HasPrefix(rec.Header().Get("Location"), "/events/7") {
		t.Errorf("unavailable: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	reply = "https://matrix.to/#/%21r:hs"
	gotEvent = 0
	if rec := post(); !strings.HasPrefix(rec.Header().Get("Location"), "/events/7") || gotEvent != 0 {
		t.Errorf("throttled: %q, API called for event %d", rec.Header().Get("Location"), gotEvent)
	}
}
