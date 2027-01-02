package main

import (
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

var testHistory = EntityChangeLog{Kind: "musician", Total: 40, Entries: []EntityChange{
	{ID: 3, ChangedAt: 1800000000, UserName: "Ulla", Changes: []EntityFieldChange{
		{Field: "bandname", Old: "Duo", New: "Duo Neu"},
		{Field: "spotify", New: "https://open.spotify.com/artist/x"},
		{Field: "image"},
	}},
	{ID: 2, ChangedAt: 1790000000, UserName: "system", System: true, Changes: []EntityFieldChange{{Field: "genre", New: "Folk"}}},
	{ID: 1, ChangedAt: 1780000000, Changes: []EntityFieldChange{{Field: "created"}}},
}}

// #2438: the change log and the editor's name on the edit pages, in the
// v1 frame and in the v2 admin frame.
func TestEditPagesShowChangeLog(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	siteCfg = newSiteSettingsCache(db)
	tmpls, i18n := loadTemplates(), loadI18n("")

	musician := AdminMusicianEditData{Musician: Musician{ID: 5, Bandname: "Duo Neu", UpdatedAt: 1800000000, UpdatedBy: "Ulla"}, History: testHistory}
	locHistory := EntityChangeLog{Kind: "location", Total: 1, Entries: []EntityChange{
		{ID: 9, ChangedAt: 1800000000, UserName: "Ada", Changes: []EntityFieldChange{{Field: "town", Old: "Alt", New: "Neu"}, {Field: "attributes", New: map[string]any{"toilet": true, "quiet_room": false}}}},
	}}
	location := AdminLocationEditData{Location: Location{ID: 4, Location: "Saal", UpdatedAt: 1800000000, UpdatedBy: "Ada"}, History: locHistory}

	v1 := func(tmpl string, data any) string {
		req := httptest.NewRequest(http.MethodGet, "/admin/x/1/edit?lang=en", nil)
		req = withSessionUser(req, &SessionUser{ID: 1, Role: "admin"})
		rec := httptest.NewRecorder()
		switch tmpl {
		case "musician":
			renderTemplate(rec, tmpls.adminMusicianEdit, tmplData(req, &Config{Domain: "example.test"}, i18n, "t", data))
		default:
			renderTemplate(rec, tmpls.adminLocationEdit, tmplData(req, &Config{Domain: "example.test"}, i18n, "t", data))
		}
		body, _ := io.ReadAll(rec.Body)
		if strings.Contains(string(body), "template error") {
			t.Fatalf("template error: %s", body[max(0, len(body)-400):])
		}
		return string(body)
	}
	cfg := v2Config(t)
	pages := map[string]string{
		"v1 musician": v1("musician", musician),
		"v2 musician": v2RenderTmpl(t, cfg, "/admin/musicians/5/edit?lang=en", tmpls.adminMusicianEdit, musician, "admin"),
	}
	for name, body := range pages {
		for _, want := range []string{
			`id="sec-history"`, "Change log (40)", "by Ulla",
			"<strong>Band name</strong>: <del>Duo</del> → <ins>Duo Neu</ins>",
			"<strong>Spotify</strong>: <del>—</del>", // brand names untranslated, like the form
			"<strong>Photo</strong></li>",            // image changed, no values
			"automatic (import)", "deleted account", "<strong>Created</strong>",
			"Showing the newest 3 of 40 changes.",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: missing %q", name, want)
			}
		}
	}
	for name, body := range map[string]string{
		"v1 location": v1("location", location),
		"v2 location": v2RenderTmpl(t, cfg, "/admin/locations/4/edit?lang=en", tmpls.adminLocationEdit, location, "admin"),
	} {
		for _, want := range []string{"by Ada", "<strong>Town</strong>: <del>Alt</del> → <ins>Neu</ins>", "<ins>toilet</ins>"} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: missing %q", name, want)
			}
		}
		if strings.Contains(body, "Showing the newest") {
			t.Errorf("%s: 'showing' note with every entry shown", name)
		}
	}
	// A new entity has no log section.
	if body := v1("musician", AdminMusicianEditData{IsNew: true}); strings.Contains(body, `id="sec-history"`) {
		t.Error("new musician form shows a change log")
	}
}

func TestChangeValue(t *testing.T) {
	long := strings.Repeat("x", 200)
	for _, c := range []struct {
		in   any
		want string
	}{
		{nil, "—"}, {"", "—"}, {true, "✓"}, {false, "✗"}, {50.5, "50.5"},
		{[]any{"a", "b"}, "a, b"}, {map[string]any{"b": true, "a": true, "c": false}, "a, b"},
		{[]any{map[string]any{"url": "https://x.example"}}, "https://x.example"},
		{long, strings.Repeat("x", changeValueMax) + "…"},
	} {
		if got := changeValue(c.in); got != c.want {
			t.Errorf("changeValue(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}

// #2439: an open report marks the "last changed" line and the entry, shows
// the message, offers close and the save question; closed, only the outcome
// stays. The pages are signed-in only (anonymous visitors never see them).
func TestEditPagesShowDisputes(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	siteCfg = newSiteSettingsCache(db)
	tmpls, i18n := loadTemplates(), loadI18n("")
	render := func(h EntityChangeLog) string {
		req := httptest.NewRequest(http.MethodGet, "/admin/locations/4/edit?lang=en", nil)
		req = withSessionUser(req, &SessionUser{ID: 2, Role: "user"})
		rec := httptest.NewRecorder()
		renderTemplate(rec, tmpls.adminLocationEdit, tmplData(req, &Config{Domain: "example.test"}, i18n, "t",
			AdminLocationEditData{Location: Location{ID: 4, Location: "Saal", UpdatedAt: 1800000000, UpdatedBy: "Ada"}, History: h}))
		body, _ := io.ReadAll(rec.Body)
		if strings.Contains(string(body), "template error") {
			t.Fatalf("template error: %s", body[max(0, len(body)-400):])
		}
		return string(body)
	}
	entry := EntityChange{ID: 9, ChangedAt: 1800000000, UserName: "Ulla", Changes: []EntityFieldChange{{Field: "town", Old: "Alt", New: "Falsch"}}}

	open := entry
	open.Dispute = &ChangeDispute{ID: 1, Open: true, CreatedAt: 1800000100, ReporterName: "Paul", Message: "Die Stadt heißt Alt."}
	open.CanClose = true
	body := render(EntityChangeLog{Kind: "location", ID: 4, Total: 1, Entries: []EntityChange{open},
		Open: []OpenDispute{{ID: 1, ChangeID: 9, EntityType: "location", EntityID: 4, ChangedAt: 1800000000, ChangeUserName: "Ulla"}}, Notice: "unnotified"})
	for _, want := range []string{
		`class="disputed-line"`, "reported as wrong: change of", "by Ulla",
		`class="eh-disputed"`, "Reported by Paul", "Die Stadt heißt Alt.",
		`action="/admin/locations/4/changes/9/dispute/close"`, `value="correct"`,
		`name="resolve_dispute" value="9"`, "This save fixes the reported change",
		"nobody could be notified", `<details class="entity-history" id="sec-history" open>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("open report: missing %q", want)
		}
	}
	if strings.Contains(body, `changes/9/dispute"`) {
		t.Error("open report: a second report is offered")
	}

	closed := entry
	closed.Dispute = &ChangeDispute{ID: 1, CreatedAt: 1800000100, ClosedAt: 1800000200, ClosedByName: "Ulla", Outcome: "correct"}
	closed.CanDispute = true
	body = render(EntityChangeLog{Kind: "location", ID: 4, Total: 1, Entries: []EntityChange{closed}})
	for _, bad := range []string{`class="disputed-line"`, `class="eh-disputed"`, "resolve_dispute", "dispute/close", "disputed-mark"} {
		if strings.Contains(body, bad) {
			t.Errorf("closed report: still shows %q", bad)
		}
	}
	for _, want := range []string{"Change confirmed as correct by Ulla", `action="/admin/locations/4/changes/9/dispute"`, `maxlength="500" required`} {
		if !strings.Contains(body, want) {
			t.Errorf("closed report: missing %q", want)
		}
	}
}

// The report/close form posts reach the API with the session token and come
// back to the change list with the outcome.
func TestAdminDisputeHandler(t *testing.T) {
	var got []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, r.Method+" "+r.URL.Path+" "+string(b)+" "+r.Header.Get("Authorization"))
		switch {
		case strings.HasSuffix(r.URL.Path, "/close"):
			w.WriteHeader(http.StatusNoContent)
		case strings.Contains(r.URL.Path, "/changes/8/"):
			http.Error(w, `{"error":"already"}`, http.StatusConflict)
		default:
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"notified":false}`)
		}
	}))
	defer api.Close()
	client := &DansalClient{BaseURL: api.URL, HTTP: api.Client()}
	post := func(h http.HandlerFunc, path, cid, form string) string {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(&http.Cookie{Name: "dsw_token", Value: "tok"})
		req = withSessionUser(req, &SessionUser{ID: 2, Role: "user"})
		req.SetPathValue("id", "4")
		req.SetPathValue("change_id", cid)
		rec := httptest.NewRecorder()
		h(rec, req)
		return rec.Header().Get("Location")
	}
	if loc := post(adminDisputeHandler(client, "locations", false), "/", "9", "message=falsch"); loc != "/admin/locations/4/edit?dispute=unnotified#sec-history" {
		t.Errorf("report redirect: %q", loc)
	}
	if loc := post(adminDisputeHandler(client, "locations", false), "/", "8", "message=falsch"); !strings.Contains(loc, "dispute=failed") {
		t.Errorf("refused report redirect: %q", loc)
	}
	if loc := post(adminDisputeHandler(client, "musicians", true), "/", "9", "outcome=resolved"); loc != "/admin/musicians/4/edit?dispute=closed#sec-history" {
		t.Errorf("close redirect: %q", loc)
	}
	if len(got) != 3 || !strings.Contains(got[0], `POST /api/v1/locations/4/changes/9/dispute {"message":"falsch"} Bearer tok`) ||
		!strings.Contains(got[2], `/api/v1/musicians/4/changes/9/dispute/close {"outcome":"resolved"}`) {
		t.Errorf("API calls: %q", got)
	}
}
