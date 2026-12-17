package main

import (
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// #2216: the required marker finds a field's label through label[for=id] or
// a wrapping <label>; a field with neither must carry an aria-label (a
// single-field add row). And no template writes the asterisk itself.
func TestRequiredFieldsHaveLabels(t *testing.T) {
	fieldRe := regexp.MustCompile(`<(input|select|textarea)\b([^>]*)>`)
	reqRe := regexp.MustCompile(`(^|[\s}])required([\s{>]|$)`)
	idRe := regexp.MustCompile(`\bid="([^"]+)"`)
	starRe := regexp.MustCompile(`\s\*\s*</label>|\}\s\*\{\{end\}\}</label>`)
	dirs := []string{"templates", filepath.Join("..", "dansal_webmin", "templates")}
	for _, dir := range dirs {
		files, _ := filepath.Glob(filepath.Join(dir, "*.html"))
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			s := string(b)
			if starRe.MatchString(s) {
				t.Errorf("%s: hand-written required asterisk in a label (the marker adds it)", f)
			}
			for _, m := range fieldRe.FindAllStringSubmatchIndex(s, -1) {
				attrs := s[m[4]:m[5]]
				if !reqRe.MatchString(attrs) || strings.Contains(attrs, `type="hidden"`) || strings.Contains(attrs, "aria-label=") {
					continue
				}
				if id := idRe.FindStringSubmatch(attrs); id != nil && strings.Contains(s, `for="`+id[1]+`"`) {
					continue
				}
				pre := s[:m[0]]
				if strings.LastIndex(pre, "<label") > strings.LastIndex(pre, "</label>") {
					continue // wrapping label
				}
				t.Errorf("%s:%d: required field without a label the marker can find (add label for=/id, or aria-label)",
					f, strings.Count(pre, "\n")+1)
			}
		}
	}
}

// #2215: the event form requires date, start and end time — but not in
// template mode, where a template has no date and its times are optional.
func TestEventFormDateTimesRequired(t *testing.T) {
	tmpls, i18n, cfg := mergePageSetup(t)
	render := func(d AdminEventFormData) string {
		req := httptest.NewRequest(http.MethodGet, "/admin/events/new", nil)
		req = withSessionUser(req, &SessionUser{ID: 1, Role: "admin"})
		rec := httptest.NewRecorder()
		renderTemplate(rec, tmpls.adminEventForm, tmplData(req, cfg, i18n, "t", d))
		b, _ := io.ReadAll(rec.Body)
		return string(b)
	}
	html := render(AdminEventFormData{IsNew: true})
	for _, re := range []string{`id="date" type="date" name="date" required`, `name="start_time" required`, `name="end_time" required`} {
		if !strings.Contains(html, re) {
			t.Errorf("new event form lacks %q", re)
		}
	}
	html = render(AdminEventFormData{IsNew: true, IsTemplateMode: true})
	if strings.Contains(html, `name="start_time" required`) || strings.Contains(html, `name="end_time" required`) {
		t.Errorf("template mode requires times")
	}
}

// #2217: the API's field reaches the form: apiErr parses it, adminSaveError
// keeps it, the save-error partial renders the marker base.js reads.
func TestServerFieldReachesForm(t *testing.T) {
	resp := &http.Response{StatusCode: http.StatusConflict, Body: io.NopCloser(strings.NewReader(
		`{"error":"name already in use","error_code":"duplicate","field":"name"}`))}
	err := apiErr(resp)
	var ae *apiHTTPError
	if !errors.As(err, &ae) || ae.Field != "name" || ae.ErrorCode != "duplicate" {
		t.Fatalf("apiErr = %#v", err)
	}
	se := adminSaveError(err)
	if se.Field != "name" || se.Code != "duplicate" || se.Detail != "name already in use" {
		t.Fatalf("SaveError = %+v", se)
	}

	db, _ := sql.Open("sqlite3", ":memory:")
	defer db.Close()
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	siteCfg = newSiteSettingsCache(db)
	tmpls, i18n, cfg := loadTemplates(), loadI18n(""), &Config{Domain: "example.test"}
	req := httptest.NewRequest(http.MethodGet, "/admin/musicians/new", nil)
	req.AddCookie(&http.Cookie{Name: "dsw_lang", Value: "en"})
	req = withSessionUser(req, &SessionUser{ID: 1, Role: "admin"})
	rec := httptest.NewRecorder()
	renderTemplate(rec, tmpls.adminMusicianEdit, tmplData(req, cfg, i18n, "t", AdminMusicianEditData{
		IsNew: true, ErrorKey: se.Key, ErrorDetail: se.Detail, ErrorField: se.Field, ErrorCode: se.Code,
	}))
	if html := rec.Body.String(); !strings.Contains(html, `data-server-field="name" data-server-code="duplicate" data-server-msg="Already in use`) {
		t.Errorf("save-error partial lacks the field marker")
	}
}
