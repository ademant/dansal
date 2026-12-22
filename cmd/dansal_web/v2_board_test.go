package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestBoardPostType(t *testing.T) {
	for _, c := range []struct{ cat, dir, want string }{
		{"ride", "offer", "ride_offer"}, {"ride", "request", "ride_request"}, {"ride", "", "ride_offer"},
		{"sleep", "request", "sleep_request"}, {"ticket", "offer", "ticket_offer"},
		{"lostfound", "offer", "found_item"}, {"lostfound", "request", "lost_item"},
		{"", "offer", ""}, {"car", "offer", ""},
	} {
		if got := boardPostType(c.cat, c.dir); got != c.want {
			t.Errorf("boardPostType(%q,%q) = %q, want %q", c.cat, c.dir, got, c.want)
		}
	}
	// Every composed type maps back to its category and direction.
	for _, typ := range []string{"ride_offer", "ride_request", "sleep_offer", "sleep_request", "ticket_offer", "ticket_request", "lost_item", "found_item"} {
		dir := "request"
		if boardIsOffer(typ) {
			dir = "offer"
		}
		if got := boardPostType(boardCategory(typ), dir); got != typ {
			t.Errorf("round trip %q → %q", typ, got)
		}
	}
	n := boardCounts([]ContactPost{{Type: "ride_offer"}, {Type: "ride_request"}, {Type: "lost_item"}})
	if n["all"] != 3 || n["ride"] != 2 || n["lostfound"] != 1 || n["offer"] != 1 || n["request"] != 2 || n["sleep"] != 0 {
		t.Errorf("boardCounts = %v", n)
	}
}

// POST /board/post hands over to the per-event handler with the event in
// the path and the composed type; without an event it goes back to the form.
func TestBoardNewPostHandler(t *testing.T) {
	var gotID, gotType string
	h := boardNewPostHandler(func(w http.ResponseWriter, r *http.Request) {
		gotID, gotType = r.PathValue("id"), r.FormValue("type")
		w.WriteHeader(http.StatusTeapot)
	})
	post := func(form url.Values) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/board/post", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		h(w, r)
		return w
	}
	w := post(url.Values{"event_id": {"12"}, "category": {"lostfound"}, "dir": {"request"}, "type": {"ride_offer"}})
	if w.Code != http.StatusTeapot || gotID != "12" || gotType != "lost_item" {
		t.Errorf("handover: code %d id %q type %q", w.Code, gotID, gotType)
	}
	for _, ev := range []string{"", "0", "x", "-3"} {
		w = post(url.Values{"event_id": {ev}, "category": {"ride"}})
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/board#neu" {
			t.Errorf("event_id %q: code %d location %q", ev, w.Code, w.Header().Get("Location"))
		}
	}
}

func TestV2BoardRender(t *testing.T) {
	cfg := v2Config(t)
	tmpls, i18n := loadTemplates(), loadI18n("")
	data := BoardData{
		Posts: []ContactPost{
			{ID: 4, EventID: 9, Type: "ride_offer", City: "Leipzig", Persons: 3, Nickname: "anna", Message: "Fahre <b>früh</b>", CreatedAt: "2026-12-20T10:00:00Z",
				Event: &ContactPostEvent{ID: 9, Title: "Ball X", StartTime: "2099-07-01T20:00:00+02:00"}},
			{ID: 5, EventID: 9, Type: "lost_item", City: "Gent", Persons: 1, Nickname: "jo", TelegramUsername: "jo"},
		},
		Events: []Event{{ID: 9, Title: "Ball X", StartTime: "2099-07-01T20:00:00+02:00"}},
	}
	body := v2Render(t, cfg, "/board?lang=de", func(w http.ResponseWriter, r *http.Request) {
		renderTemplate(w, tmpls.page(r, "board"), tmplData(r, cfg, i18n, "Board", data))
	})
	for _, want := range []string{
		`class="v2-band-title">Pinnwand</h1>`, `href="#neu"`,
		`data-bcat="" aria-pressed="true">Alle <b>2</b>`, `data-bcat="ride" aria-pressed="false">Fahrten <b>1</b>`,
		`id="board-post-4" data-cat="ride" data-dir="offer"`, `id="board-post-5" data-cat="lostfound" data-dir="request"`,
		`Mitfahrgelegenheit anbieten · 3`, `Fahre &lt;b&gt;früh&lt;/b&gt;`, `<a href="/events/9">Ball X`,
		`data-form-name="board-contact" method="post" action="/events/9/board/4/contact"`,
		`data-form-name="board-new-post" method="post" action="/board/post"`,
		`<option value="9">Ball X`, `<label for="bn-city">Stadt</label><input id="bn-city"`,
		`action="/board/resend-manage"`, `action="/board/renew-session"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("v2 board lacks %q", want)
		}
	}
	// A Telegram post is answered via Telegram: no reply form.
	if strings.Contains(body, `/board/5/contact`) {
		t.Error("reply form shown for a Telegram post")
	}
	checkInlineJS(t, body)

	empty := v2Render(t, cfg, "/board?lang=de", func(w http.ResponseWriter, r *http.Request) {
		renderTemplate(w, tmpls.page(r, "board"), tmplData(r, cfg, i18n, "Board", BoardData{}))
	})
	if !strings.Contains(empty, `id="v2-board-empty">Keine Einträge.</p>`) {
		t.Error("empty board lacks its empty state")
	}
}
