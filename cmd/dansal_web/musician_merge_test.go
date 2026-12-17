package main

import (
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// #2202: a typed name equal to a stored name variant is "known", not
// "similar" — no "did you mean" dialog for the suggester.
func TestMatchPeopleAlias(t *testing.T) {
	entries := peopleEntriesFrom([]Musician{{ID: 1, Bandname: "Foo & Bar", Aliases: []string{"FooandBar", "Foo Bar (Testville)"}}}, nil)
	for _, typed := range []string{"FooandBar", "foo bar (testville)"} {
		res := matchPeople([]string{typed}, "musician", entries)
		if len(res) != 1 || res[0].Status != "known" || res[0].Match != "Foo & Bar" {
			t.Errorf("%q: %+v, want known as Foo & Bar", typed, res)
		}
	}
}

func mergePageSetup(t *testing.T) (*Templates, *I18n, *Config) {
	t.Helper()
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	siteCfg = newSiteSettingsCache(db)
	return loadTemplates(), loadI18n(""), &Config{Domain: "example.test"}
}

// The shared merge page serves musicians: comparison rows with labels
// (i18n key or literal), radio choices, and the post to the musician route;
// the submit passes choices through and returns to the edit form.
func TestAdminMusicianMerge(t *testing.T) {
	tmpls, i18n, cfg := mergePageSetup(t)
	var posted string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/musicians/3/merge-preview":
			w.Write([]byte(`{"keep":{"id":3,"name":"Foo & Bar"},"merge":{"id":7,"name":"FooandBar"},
				"fields":[{"field":"genre","keep":"folk","merge":"trad","newer":"merge","choice":""},
				{"field":"bandname","keep":"Foo & Bar","merge":"FooandBar","newer":"merge","choice":""},
				{"field":"country","keep":"FR","merge":"","newer":"merge","choice":"keep"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/musicians/3/merge":
			b, _ := io.ReadAll(r.Body)
			posted = string(b)
			w.Write([]byte(`{"id":3}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer api.Close()
	client := &DansalClient{BaseURL: api.URL, HTTP: api.Client()}

	req := httptest.NewRequest(http.MethodGet, "/admin/musicians/3/merge?with=7", nil)
	req.AddCookie(&http.Cookie{Name: "dsw_lang", Value: "en"})
	req.SetPathValue("id", "3")
	req = withSessionUser(req, &SessionUser{ID: 1, Role: "admin"})
	rec := httptest.NewRecorder()
	adminMusicianMergePageHandler(cfg, tmpls, client, i18n)(rec, req)
	html := rec.Body.String()
	for _, want := range []string{
		"Merge musicians",
		`action="/admin/musicians/3/merge"`,
		`name="choice_genre" value="merge" checked`,
		`<th scope="row">Genre</th>`,
		`<th scope="row">Band name</th>`,
		`name="merge_id" value="7"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("merge page lacks %q", want)
		}
	}

	form := url.Values{"merge_id": {"7"}, "choice_genre": {"merge"}, "choice_bandname": {"keep"}, "choice_bogus": {"merge"}}
	req = httptest.NewRequest(http.MethodPost, "/admin/musicians/3/merge", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetPathValue("id", "3")
	req = withSessionUser(req, &SessionUser{ID: 1, Role: "admin"})
	rec = httptest.NewRecorder()
	adminMusicianMergeSubmitHandler(cfg, tmpls, client, i18n)(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/admin/musicians/3/edit" {
		t.Fatalf("submit: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if !strings.Contains(posted, `"merge_id":7`) || !strings.Contains(posted, `"genre":"merge"`) || strings.Contains(posted, "bogus") {
		t.Errorf("posted %s", posted)
	}
}

// The musician form shows the variants one per line, and reading the form
// back gives the same list.
func TestAdminMusicianFormAliases(t *testing.T) {
	tmpls, i18n, cfg := mergePageSetup(t)
	req := httptest.NewRequest(http.MethodGet, "/admin/musicians/3/edit", nil)
	req = withSessionUser(req, &SessionUser{ID: 1, Role: "admin"})
	rec := httptest.NewRecorder()
	renderTemplate(rec, tmpls.adminMusicianEdit, tmplData(req, cfg, i18n, "t", AdminMusicianEditData{
		Musician: Musician{ID: 3, Bandname: "Foo & Bar", Aliases: []string{"FooandBar", "Foo et Bar"}},
	}))
	html := rec.Body.String()
	if !strings.Contains(html, ">FooandBar\nFoo et Bar</textarea>") {
		t.Errorf("aliases textarea not filled")
	}
	if !strings.Contains(html, `href="/admin/musicians/3/merge"`) {
		t.Errorf("merge link missing for admin")
	}
	form := url.Values{"bandname": {"Foo & Bar"}, "aliases": {"FooandBar\r\n\r\n Foo et Bar "}}
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.ParseForm()
	if got := musicianFromForm(r).Aliases; len(got) != 2 || got[1] != "Foo et Bar" {
		t.Errorf("aliases from form = %q", got)
	}
}
