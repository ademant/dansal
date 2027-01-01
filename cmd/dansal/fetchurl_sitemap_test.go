package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// sitemapSite is a fake EventPrime site (#2391).
type sitemapSite struct {
	mu       sync.Mutex
	srv      *httptest.Server
	pages    map[string]sitemapFixturePage // path → page
	lastmod  map[string]string
	hits     map[string]int // page path → page requests
	failPage string
}

type sitemapFixturePage struct {
	eventID, label, title, uid string
	start                      time.Time
}

func (s *sitemapSite) handler(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case r.URL.Path == "/robots.txt":
		http.NotFound(w, r)
	case r.URL.Path == "/sitemap.xml":
		fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<sitemapindex xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
  <sitemap><loc>%s/event-sitemap.xml</loc></sitemap>
  <sitemap><loc>https://elsewhere.example/sitemap.xml</loc></sitemap>
</sitemapindex>`, s.srv.URL)
	case r.URL.Path == "/event-sitemap.xml":
		var b strings.Builder
		b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`)
		for p := range s.pages {
			fmt.Fprintf(&b, "<url><loc>%s%s</loc><lastmod>%s</lastmod></url>", s.srv.URL, p, s.lastmod[p])
		}
		fmt.Fprintf(&b, "<url><loc>%s/ueber-uns/</loc></url>", s.srv.URL)
		b.WriteString("<url><loc>https://elsewhere.example/Veranstaltung/fremd/</loc></url></urlset>")
		w.Write([]byte(b.String()))
	default:
		p, ok := s.pages[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("download") == "ical" {
			if r.URL.Query().Get("event") != p.eventID {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/force-download")
			fmt.Fprintf(w, "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//EventPrime//EN\r\nBEGIN:VEVENT\r\nUID:%s\r\nDTSTART:%s\r\nDTEND:%s\r\nSUMMARY:%s\r\nLOCATION:Hauptstraße 148\\, 02689 Sohland an der Spree\r\nLAST-MODIFIED:20261110\r\nURL:%s%s\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n",
				p.uid, p.start.UTC().Format("20060102T150405Z"), p.start.Add(3*time.Hour).UTC().Format("20060102T150405Z"), p.title, s.srv.URL, r.URL.Path)
			return
		}
		s.hits[r.URL.Path]++
		if r.URL.Path == s.failPage {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		label := ""
		if p.label != "" {
			label = `<span id="ep_single_event_event_type" class="ep-type"> ` + p.label + ` </span>`
		}
		fmt.Fprintf(w, `<html><body><h1>%s</h1>%s<div id="ep_event_ical_export" data-event_id="%s">iCal</div></body></html>`, p.title, label, p.eventID)
	}
}

func newSitemapSite(t *testing.T) *sitemapSite {
	t.Helper()
	start := time.Now().Add(20 * 24 * time.Hour).Truncate(time.Hour)
	s := &sitemapSite{
		pages: map[string]sitemapFixturePage{
			"/Veranstaltung/workshop/": {"7076", "Balfolk Workshop", "Internationale Kreistänze + Balfolk", "ep-7076", start},
			"/Veranstaltung/ball/":     {"7080", "Balfolk Live Musik &amp; Tanz", "Ball mit Band", "ep-7080", start.Add(48 * time.Hour)},
			"/Veranstaltung/neu/":      {"7090", "Etwas Neues", "Neues Format", "ep-7090", start.Add(96 * time.Hour)},
		},
		lastmod: map[string]string{
			"/Veranstaltung/workshop/": "2026-11-10T08:00:00+00:00",
			"/Veranstaltung/ball/":     "2026-11-11",
			"/Veranstaltung/neu/":      "2026-11-12T09:30:00+01:00",
		},
		hits: map[string]int{},
	}
	s.srv = httptest.NewServer(http.HandlerFunc(s.handler))
	t.Cleanup(s.srv.Close)
	return s
}

func setupSitemapTest(t *testing.T) (*sitemapSite, FetchSource) {
	t.Helper()
	setupDedupTestDB(t)
	withUnsafeTestClient(t)
	resetRobotsCacheForTest(t)
	oldPause := sitemapPagePause
	sitemapPagePause = 0
	t.Cleanup(func() { sitemapPagePause = oldPause })
	sitemapCache.Range(func(k, _ any) bool { sitemapCache.Delete(k); return true })
	missingNotes.Delete(1)

	for cat, slug := range map[string]string{"Balfolk Workshop": "dance-workshop", "Balfolk Live Musik & Tanz": "bal-folk"} {
		if _, err := db.Exec("INSERT INTO category_aliases (category, tag_slug) VALUES (?, ?)", cat, slug); err != nil {
			t.Fatal(err)
		}
	}
	site := newSitemapSite(t)
	if _, err := db.Exec("INSERT INTO fetch_sources (id, url, type, tags, sitemap_path) VALUES (1, ?, 'sitemap-ical', '[]', '/Veranstaltung/')", site.srv.URL+"/sitemap.xml"); err != nil {
		t.Fatal(err)
	}
	src, err := scanFetchSource(db.QueryRow("SELECT " + fetchSourceCols + " FROM fetch_sources WHERE id = 1"))
	if err != nil {
		t.Fatal(err)
	}
	return site, src
}

func runSitemapImport(t *testing.T, src FetchSource) ([]Event, ImportCounts, string) {
	t.Helper()
	missingNotes.Delete(src.ID)
	evs, counts, err := importFromSource(context.Background(), src)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	note, _ := missingNotes.LoadAndDelete(src.ID)
	s, _ := note.(string)
	return evs, counts, s
}

func tagsOfUID(t *testing.T, uid string) string {
	t.Helper()
	var tags sql.NullString
	db.QueryRow("SELECT GROUP_CONCAT(tag) FROM event_tags WHERE event_id = (SELECT id FROM events WHERE uid = ?)", uid).Scan(&tags)
	return tags.String
}

func TestSitemapICalImport(t *testing.T) {
	site, src := setupSitemapTest(t)

	evs, counts, note := runSitemapImport(t, src)
	if len(evs) != 3 || counts.New != 3 {
		t.Fatalf("first run: %d events, counts %+v", len(evs), counts)
	}
	if site.hits["/ueber-uns/"] != 0 {
		t.Fatal("a page outside sitemap_path was fetched")
	}
	// "workshop" follows from dance-workshop (syncEventTypeTags); bal-folk
	// is never guessed from the title "… + Balfolk".
	if got := tagsOfUID(t, "ep-7076"); !strings.Contains(got, "dance-workshop") || strings.Contains(got, "bal-folk") {
		t.Fatalf("workshop tags = %q", got)
	}
	if got := tagsOfUID(t, "ep-7080"); got != "bal-folk" {
		t.Fatalf("ball tags = %q", got)
	}
	if got := tagsOfUID(t, "ep-7090"); got != "" {
		t.Fatalf("unmapped label produced tags %q", got)
	}
	if !strings.Contains(note, "event type without category alias: Etwas Neues") {
		t.Fatalf("unmapped label not reported: %q", note)
	}
	var slm int64
	db.QueryRow("SELECT source_last_modified FROM events WHERE uid = 'ep-7076'").Scan(&slm)
	if want := time.Date(2026, 11, 10, 8, 0, 0, 0, time.UTC).Unix(); slm != want {
		t.Fatalf("source_last_modified = %d, want the sitemap lastmod %d", slm, want)
	}

	// Unchanged lastmod: no page requests, all events still delivered.
	before := site.hits["/Veranstaltung/workshop/"]
	evs, counts, _ = runSitemapImport(t, src)
	if site.hits["/Veranstaltung/workshop/"] != before {
		t.Fatal("unchanged page fetched again")
	}
	if len(evs) != 3 || counts.Unchanged != 3 {
		t.Fatalf("second run: %d events, counts %+v", len(evs), counts)
	}

	// Changed lastmod: fetched again, event updated.
	site.mu.Lock()
	p := site.pages["/Veranstaltung/workshop/"]
	p.title = "Workshop: Mazurka"
	site.pages["/Veranstaltung/workshop/"] = p
	site.lastmod["/Veranstaltung/workshop/"] = "2026-12-01T10:00:00+00:00"
	site.mu.Unlock()
	_, counts, _ = runSitemapImport(t, src)
	if counts.Updated != 1 || site.hits["/Veranstaltung/workshop/"] != before+1 {
		t.Fatalf("changed page: counts %+v, hits %d", counts, site.hits["/Veranstaltung/workshop/"])
	}
	var title string
	db.QueryRow("SELECT title FROM events WHERE uid = 'ep-7076'").Scan(&title)
	if title != "Workshop: Mazurka" {
		t.Fatalf("title = %q", title)
	}
}

func TestSitemapICalMissingCheck(t *testing.T) {
	site, src := setupSitemapTest(t)
	runSitemapImport(t, src)
	missingSince := func(uid string) bool {
		var v sql.NullInt64
		db.QueryRow("SELECT source_missing_since FROM events WHERE uid = ?", uid).Scan(&v)
		return v.Valid
	}

	// A page fails (its cache entry is stale): no event is taken for missing.
	site.mu.Lock()
	site.failPage = "/Veranstaltung/ball/"
	site.lastmod["/Veranstaltung/ball/"] = "2026-12-05"
	site.mu.Unlock()
	_, counts, note := runSitemapImport(t, src)
	if counts.Incomplete == "" || !strings.Contains(note, "missing check skipped: incomplete run") {
		t.Fatalf("incomplete run not reported: counts %+v, note %q", counts, note)
	}
	if missingSince("ep-7080") {
		t.Fatal("event of a failed page marked missing")
	}

	// The page is gone from the sitemap: normal missing handling.
	site.mu.Lock()
	site.failPage = ""
	delete(site.pages, "/Veranstaltung/ball/")
	site.mu.Unlock()
	runSitemapImport(t, src)
	if !missingSince("ep-7080") {
		t.Fatal("event of a removed page not marked missing")
	}
	if missingSince("ep-7076") {
		t.Fatal("cached page's event marked missing")
	}
}

func TestParseSitemap(t *testing.T) {
	pages, children, err := parseSitemap([]byte("\ufeff" + `<urlset><url><loc> https://a.example/Veranstaltung/x/ </loc><lastmod>2026-11-10</lastmod></url><url><loc>https://a.example/y</loc></url></urlset>`))
	if err != nil || len(children) != 0 || len(pages) != 2 {
		t.Fatalf("urlset: %v %v %v", pages, children, err)
	}
	if pages[0].Loc != "https://a.example/Veranstaltung/x/" || pages[0].LastMod != time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC).Unix() || pages[1].LastMod != 0 {
		t.Fatalf("pages = %+v", pages)
	}
	_, children, err = parseSitemap([]byte(`<sitemapindex><sitemap><loc>https://a.example/s1.xml</loc></sitemap></sitemapindex>`))
	if err != nil || len(children) != 1 {
		t.Fatalf("index: %v %v", children, err)
	}
	if _, _, err := parseSitemap([]byte(`<rss></rss>`)); err == nil {
		t.Fatal("rss accepted as sitemap")
	}
	for p, want := range map[string]bool{"/Veranstaltung/": true, "/": true, "": false, "Veranstaltung/": false, "/a?b": false} {
		if validSitemapPath(p) != want {
			t.Errorf("validSitemapPath(%q) = %v", p, !want)
		}
	}
}

func TestSitemapPathRequired(t *testing.T) {
	setupDedupTestDB(t)
	for _, c := range []struct {
		body string
		want int
	}{
		{`{"url":"https://a.example/sitemap.xml","type":"sitemap-ical"}`, http.StatusBadRequest},
		{`{"url":"https://a.example/sitemap.xml","type":"sitemap-ical","sitemap_path":"Veranstaltung"}`, http.StatusBadRequest},
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/feeds", strings.NewReader(c.body))
		req = withCallerRole(req, RoleAdmin)
		w := httptest.NewRecorder()
		fetchURL(w, req)
		if w.Code != c.want || !strings.Contains(w.Body.String(), "sitemap_path") {
			t.Fatalf("%s: %d %s", c.body, w.Code, w.Body.String())
		}
	}
}

// #2391: the CHECK rebuild on an existing DB keeps rows and foreign keys.
func TestSmokeMigrationFetchSourcesSitemapICal(t *testing.T) {
	setupDedupTestDB(t)
	// Back to the pre-#2391 shape: old CHECK, no sitemap_path, v78 unmarked.
	if err := rebuildTable("fetch_sources_chk", []string{
		strings.Replace(strings.Replace(`CREATE TABLE fetch_sources_chk (
			id INTEGER PRIMARY KEY AUTOINCREMENT, url TEXT UNIQUE NOT NULL,
			type TEXT NOT NULL DEFAULT 'ical' CHECK(type IN ('ical','json','folkdance-json','gancio-json','rss','kufer','jcal','jsonld','activitypub')),
			tags TEXT, organization_id INTEGER REFERENCES organizations(id) ON DELETE SET NULL,
			last_fetched_at INTEGER, last_result TEXT, created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			template_id INTEGER, template_mode TEXT NOT NULL DEFAULT '', template_data TEXT,
			consecutive_failures INTEGER NOT NULL DEFAULT 0, created_by_id INTEGER REFERENCES users(id),
			updated_at INTEGER, updated_by TEXT DEFAULT '', kufer_config TEXT, category_filter TEXT,
			imported_once INTEGER NOT NULL DEFAULT 0, licence TEXT NOT NULL DEFAULT '', attribution TEXT NOT NULL DEFAULT '',
			terms_url TEXT NOT NULL DEFAULT '', opt_out INTEGER NOT NULL DEFAULT 0, robots_ack_at TEXT NOT NULL DEFAULT '',
			robots_ack_by TEXT NOT NULL DEFAULT '', robots_ack_reason TEXT NOT NULL DEFAULT '', robots_ack_rule TEXT NOT NULL DEFAULT '',
			max_past_days INTEGER NOT NULL DEFAULT 1, max_future_days INTEGER NOT NULL DEFAULT 365,
			publish_mode TEXT NOT NULL DEFAULT 'auto', missing_action TEXT NOT NULL DEFAULT 'flag',
			last_event_count INTEGER NOT NULL DEFAULT 0)`, "\n", " ", -1), "\t", "", -1),
		`INSERT INTO fetch_sources_chk (` + fetchSourcesColumns + `) SELECT ` + fetchSourcesColumns + ` FROM fetch_sources`,
		`DROP TABLE fetch_sources`,
		`ALTER TABLE fetch_sources_chk RENAME TO fetch_sources`,
	}); err != nil {
		t.Fatal(err)
	}
	db.Exec("DELETE FROM schema_migrations WHERE version = 78")
	mustExecSM := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mustExecSM("INSERT INTO organizations (id, name) VALUES (5, 'Org')")
	mustExecSM("INSERT INTO dances (id, name) VALUES (9, 'Mazurka')")
	mustExecSM("INSERT INTO fetch_sources (id, url, type, organization_id, publish_mode) VALUES (3, 'https://a.example/f.ics', 'ical', 5, 'review')")
	mustExecSM("INSERT INTO fetch_source_dances (fetch_source_id, dance_id) VALUES (3, 9)")
	if _, err := db.Exec("INSERT INTO fetch_sources (url, type) VALUES ('https://b.example/s.xml', 'sitemap-ical')"); err == nil {
		t.Fatal("old CHECK accepted sitemap-ical")
	}

	migrateDB()
	var url, mode string
	var org int
	if err := db.QueryRow("SELECT url, organization_id, publish_mode FROM fetch_sources WHERE id = 3").Scan(&url, &org, &mode); err != nil || org != 5 || mode != "review" {
		t.Fatalf("row after migration: %q %d %q %v", url, org, mode, err)
	}
	var n int
	db.QueryRow("SELECT COUNT(*) FROM fetch_source_dances WHERE fetch_source_id = 3").Scan(&n)
	if n != 1 {
		t.Fatal("fetch_source_dances row lost")
	}
	rows, _ := db.Query("PRAGMA foreign_key_check")
	if rows.Next() {
		t.Fatal("foreign key violations after migration")
	}
	rows.Close()
	mustExecSM("INSERT INTO fetch_sources (url, type, sitemap_path) VALUES ('https://b.example/s.xml', 'sitemap-ical', '/Veranstaltung/')")
	migrateDB() // second start: no-op
	db.QueryRow("SELECT COUNT(*) FROM fetch_sources").Scan(&n)
	if n != 2 {
		t.Fatalf("%d sources after second start", n)
	}
	db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE name = 'fetch_sources_chk'").Scan(&n)
	if n != 0 {
		t.Fatal("shadow table left behind")
	}
}

// #2391: the preview crawls too, read-only, with the labels resolved.
func TestSitemapICalPreview(t *testing.T) {
	site, _ := setupSitemapTest(t)
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mw.WriteField("url", site.srv.URL+"/sitemap.xml")
	mw.WriteField("type", "sitemap-ical")
	mw.WriteField("sitemap_path", "/Veranstaltung/")
	mw.Close()
	req := withCallerRole(httptest.NewRequest(http.MethodPost, "/api/v1/events/preview", &buf), RoleAdmin)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	previewEventsHandler(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("preview: %d %s", w.Code, w.Body.String())
	}
	var reqs []EventCreateRequest
	if err := json.Unmarshal(w.Body.Bytes(), &reqs); err != nil || len(reqs) != 3 {
		t.Fatalf("preview: %d requests, %v", len(reqs), err)
	}
	for _, r := range reqs {
		if r.UID == "ep-7080" && (len(r.Tags) != 1 || r.Tags[0] != "bal-folk" || r.DuplicateStatus != "new") {
			t.Fatalf("ball preview: %+v %q", r.Tags, r.DuplicateStatus)
		}
	}
	var n int
	db.QueryRow("SELECT COUNT(*) FROM events").Scan(&n)
	if n != 0 {
		t.Fatal("preview wrote events")
	}
}
