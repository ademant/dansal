package main

import (
	"database/sql"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestIndexCardsData (#2023): the rows carry what the card view draws —
// image (event, else series), series flag and a plain-text excerpt — and
// the page has the table/cards switch.
func TestIndexCardsData(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	siteCfg = newSiteSettingsCache(db)

	series := 7
	events := []Event{
		{ID: 1, Title: "With image", StartTime: "2026-07-01T20:00:00", EndTime: "2026-07-01T23:30:00", Tags: []string{"bal-folk"}, ImageURL: "/api/v1/images/1", Description: "## Heading\n\n**Live** music &amp; dance with [a band](https://example.org). " + strings.Repeat("Lots more words here. ", 20)},
		{ID: 2, Title: "Series only", StartTime: "2026-07-02T20:00:00", Tags: []string{"concert"}, SeriesID: &series, SeriesImageURL: "/api/v1/series-images/7"},
		{ID: 3, Title: "Plain", StartTime: "2026-07-03T20:00:00"},
	}
	td := tmplData(httptest.NewRequest("GET", "/", nil), &Config{Domain: "example.test"}, loadI18n(""), "Events", IndexData{
		Events: events, TagMap: defaultTestTagMap(), FederatedEvents: []FederatedEvent{{ID: 100, Name: "Remote", StartTime: "2026-07-04T20:00:00"}},
		HolidayDates: "[]",
	})
	rec := httptest.NewRecorder()
	renderTemplate(rec, loadTemplates().index, td)
	body, _ := io.ReadAll(rec.Body)
	page := string(body)

	row := func(id string) string {
		i := strings.Index(page, `data-id="`+id+`"`)
		if i < 0 {
			t.Fatalf("row %s missing", id)
		}
		start := strings.LastIndex(page[:i], "<tr")
		return page[start : start+strings.Index(page[start:], ">")]
	}
	r1, r2, r3, fed := row("1"), row("2"), row("3"), row("100")
	for _, c := range []struct{ row, want string }{
		{r1, `data-img="/api/v1/images/1"`},
		{r1, `data-series=""`},
		{r1, `data-end="2026-07-01T23:30:00"`},
		{r2, `data-img="/api/v1/series-images/7"`},
		{r2, `data-series="1"`},
		{r3, `data-img=""`},
		{r3, `data-excerpt=""`},
	} {
		if !strings.Contains(c.row, c.want) {
			t.Errorf("row lacks %s: %s", c.want, c.row)
		}
	}
	if strings.Contains(fed, "data-img") {
		t.Error("federated row has an image")
	}
	m := regexp.MustCompile(`data-excerpt="([^"]*)"`).FindStringSubmatch(r1)
	if m == nil {
		t.Fatal("no excerpt")
	}
	ex := m[1]
	if strings.ContainsAny(ex, "*#[]") || !strings.HasPrefix(ex, "Heading Live music &amp; dance with a band") || !strings.HasSuffix(ex, "…") || len([]rune(ex)) > 150 {
		t.Errorf("excerpt not plain/truncated: %q", ex)
	}
	for _, want := range []string{`id="view-table"`, `id="view-cards"`, `data-msg-series=`, `function buildTile(r, spanPos)`} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %s", want)
		}
	}

	// The page's inline scripts must parse (node --check), when node is there.
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	re := regexp.MustCompile(`(?s)<script nonce="[^"]*">(.*?)</script>`)
	for i, sm := range re.FindAllStringSubmatch(page, -1) {
		f := filepath.Join(t.TempDir(), "s.js")
		os.WriteFile(f, []byte(sm[1]), 0o644)
		if out, err := exec.Command(node, "--check", f).CombinedOutput(); err != nil {
			t.Errorf("inline script %d: %v\n%s", i, err, out)
		}
	}
}
