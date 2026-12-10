package main

import (
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// #2107: /help has exactly one <h1>; the topics start at <h2>.
func TestHelpPageOutline(t *testing.T) {
	guideTestSetup(t, nil)
	rec := httptest.NewRecorder()
	helpHandler(&Config{Domain: "example.test"}, loadTemplates(), loadI18n(""), newHelpSystem(""))(rec, httptest.NewRequest(http.MethodGet, "/help?lang=en", nil))
	body := rec.Body.String()
	if n := strings.Count(body, "<h1"); n != 1 || !strings.Contains(body, `<h1 class="help-title">Help</h1>`) {
		t.Errorf("%d <h1> on /help", n)
	}
	if !strings.Contains(body, "<h2") {
		t.Error("help topics don't start at <h2>")
	}
	if got := string(renderHelpMarkdown([]byte("# A\n\n## B\n\n###### F\n"))); !strings.Contains(got, "<h2") || !strings.Contains(got, "<h3") || strings.Contains(got, "<h1") || strings.Contains(got, "<h7") {
		t.Errorf("headings not shifted: %s", got)
	}
}

// #2108: bulletin-board images get an alt text: the post's message, else a
// generic one.
func TestBoardImagesAlt(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	siteCfg = newSiteSettingsCache(db)
	tmpls, i18n, cfg := loadTemplates(), loadI18n(""), &Config{Domain: "example.test"}
	req := httptest.NewRequest(http.MethodGet, "/events/5?lang=en", nil)
	ev := Event{ID: 5, Title: "Ball", StartTime: "2026-07-01T20:00:00", EndTime: "2026-07-01T23:00:00", IsPublished: true}
	evRec := httptest.NewRecorder()
	renderTemplate(evRec, tmpls.event, tmplData(req, cfg, i18n, "Ball", EventData{Event: ev, ContactPosts: []ContactPost{
		{ID: 1, Type: "lost_item", Message: "Blue scarf left in the hall after the ball", Nickname: "A", ImageURLs: []string{"/img/1.jpg"}},
		{ID: 2, Type: "found_item", Nickname: "B", ImageURLs: []string{"/img/2.jpg"}},
	}}))
	b, _ := io.ReadAll(evRec.Body)
	body := string(b)
	for _, want := range []string{
		`<img src="/img/1.jpg" class="board-item-img" loading="lazy" alt="Blue scarf left in the hall after the ball">`,
		`<img src="/img/2.jpg" class="board-item-img" loading="lazy" alt="Image from the bulletin board">`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("event page lacks %s", want)
		}
	}

	rec := httptest.NewRecorder()
	renderTemplate(rec, tmpls.contactManage, tmplData(req, cfg, i18n, "x", ContactManageData{
		Token: "tok",
		Post:  ContactManageResult{ID: 1, Type: "lost_item", Images: []ContactPostImageInfo{{ID: 3, URL: "/img/3.jpg"}}},
	}))
	if b, _ := io.ReadAll(rec.Body); !strings.Contains(string(b), `class="manage-img-thumb" loading="lazy" alt="Image from the bulletin board">`) {
		t.Error("manage page thumbnail without alt")
	}
}
