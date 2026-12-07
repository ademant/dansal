package main

import (
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ademant/dansal/internal/webcommon"
)

// TestLoadLangMapWithDefault covers #1298/#1461: a per-language DB override
// is merged on top of the shipped default rather than replacing it, so a
// language the admin never touches (or whose row is explicitly empty —
// webmin's save handler stores "" for a language that still matches its
// default, see siteConfigLegalTextSaveHandler) still resolves to working
// default text instead of going silently blank.
func TestLoadLangMapWithDefault(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	defaults := webcommon.ParseLangYAML(webcommon.DefaultHomeIntroYAML)

	t.Run("empty DB returns the full shipped default", func(t *testing.T) {
		m := loadLangMapWithDefault(db, "home_intro", defaults)
		if len(m) < 12 {
			t.Fatalf("expected at least 12 default languages, got %d: %v", len(m), m)
		}
		if !strings.Contains(m["en"], "%s") {
			t.Errorf("expected the English default to carry a %%s placeholder, got %q", m["en"])
		}
	})

	t.Run("a DB override for one language leaves every other language on the default", func(t *testing.T) {
		setSiteSetting(db, "home_intro_en", "Custom %s text.")
		m := loadLangMapWithDefault(db, "home_intro", defaults)
		if m["en"] != "Custom %s text." {
			t.Errorf("en = %q, want the override", m["en"])
		}
		if m["de"] != defaults["de"] {
			t.Errorf("de should be unchanged from the default, got %q", m["de"])
		}
		setSiteSetting(db, "home_intro_en", "")
	})

	t.Run("an explicitly empty row for a language does not blank the default", func(t *testing.T) {
		setSiteSetting(db, "home_intro_en", "")
		setSiteSetting(db, "home_intro_de", "Custom.")
		m := loadLangMapWithDefault(db, "home_intro", defaults)
		if m["en"] != defaults["en"] {
			t.Errorf("en with an empty row should keep the default, got %q", m["en"])
		}
		if m["de"] != "Custom." {
			t.Errorf("de = %q, want the override", m["de"])
		}
	})
}

// TestSiteSettingsCacheHomeIntro covers the cache's language-fallback
// accessor: an unconfigured language falls back to "de".
func TestSiteSettingsCacheHomeIntro(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	cache := newSiteSettingsCache(db)

	if got := cache.HomeIntro("en"); !strings.Contains(got, "%s") {
		t.Errorf("HomeIntro(en) = %q, want the shipped English default", got)
	}
	// "xx" isn't a real language in the default set — must fall back to "de".
	if got, want := cache.HomeIntro("xx"), cache.HomeIntro("de"); got != want {
		t.Errorf("HomeIntro(xx) = %q, want the de fallback %q", got, want)
	}
}

// TestSmokeRenderIndexHomeIntro covers the actual index.html render: the
// paragraph appears above the event list, with "%s" already filled in with
// the site name.
func TestSmokeRenderIndexHomeIntro(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	siteCfg = newSiteSettingsCache(db)

	tmpls := loadTemplates()
	i18n := loadI18n("")
	cfg := &Config{Domain: "example.test", SiteName: "Example Calendar"}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Accept-Language", "en")

	rec := httptest.NewRecorder()
	homeIntro := HomeIntroHTML(siteCfg.HomeIntro(i18n.detectLang(req)), effectiveSiteName(cfg))
	renderTemplate(rec, tmpls.index, tmplData(req, cfg, i18n, "Events", IndexData{HomeIntro: homeIntro}))
	body, _ := io.ReadAll(rec.Body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, body)
	}
	// #1668: the intro lives in a header info button and a native <dialog>, not in
	// the list area. The dialog is closed by default (no "open" attribute) but
	// still present in the raw HTML for crawlers, with a translated button label.
	if strings.Contains(string(body), `<details class="home-intro">`) {
		t.Fatalf("the intro must no longer take space in the list area")
	}
	if !strings.Contains(string(body), `<dialog id="home-intro-dialog"`) || strings.Contains(string(body), `<dialog id="home-intro-dialog" open`) {
		t.Fatalf("expected a closed <dialog id=\"home-intro-dialog\">")
	}
	if !strings.Contains(string(body), `id="home-info-btn"`) || !strings.Contains(string(body), `aria-label="About this site"`) {
		t.Fatalf("expected the header info button with the translated label, body tail: %s", body[max(0, len(body)-800):])
	}
	if !strings.Contains(string(body), "Example Calendar is the community calendar") {
		t.Fatalf("expected the site name to be filled into the English default, body tail: %s", body[max(0, len(body)-800):])
	}
	// #1299: the decorative map is hidden from the accessibility tree — the
	// same event data is already accessible as text further down the page.
	if !strings.Contains(string(body), `id="map-container" aria-hidden="true"`) {
		t.Fatalf("expected #map-container to be aria-hidden, body tail: %s", body[max(0, len(body)-800):])
	}
}

// TestHomeIntroHTMLMarkdown covers #1991: the intro is Markdown, rendered and
// sanitised like the legal pages, with "%s" → site name and no fmt.Sprintf.
func TestHomeIntroHTMLMarkdown(t *testing.T) {
	cases := []struct {
		name, text, site string
		want, notWant    []string
	}{
		{"plain text unchanged", "%s is a calendar.", "Example",
			[]string{"<p>Example is a calendar.</p>"}, nil},
		{"link", "More: [about us](https://example.org/about)", "X",
			[]string{`<a href="https://example.org/about">about us</a>`}, nil},
		{"raw HTML not rendered", "Hi <script>alert(1)</script> <b>x</b>", "X",
			nil, []string{"<script", "<b>"}},
		{"javascript link dropped", "[click](javascript:alert(1))", "X",
			nil, []string{"javascript:"}},
		{"literal percent survives", "100 % free, %s", "Example",
			[]string{"100 % free, Example"}, []string{"NOVERB", "%!"}},
		{"%% from the Sprintf era stays one percent", "100 %% free", "X",
			[]string{"100 % free"}, []string{"%%"}},
		{"site name is plain text", "%s rocks", "*Bal* & <Folk> example.org",
			[]string{"*Bal* &amp; &lt;Folk&gt; example.org rocks"}, []string{"<em>", "<a "}},
		{"paragraphs", "one\n\ntwo", "X",
			[]string{"<p>one</p>", "<p>two</p>"}, nil},
		{"empty", "", "X", nil, []string{"<p>"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := string(HomeIntroHTML(c.text, c.site))
			for _, w := range c.want {
				if !strings.Contains(got, w) {
					t.Errorf("HomeIntroHTML(%q) = %q, want it to contain %q", c.text, got, w)
				}
			}
			for _, w := range c.notWant {
				if strings.Contains(got, w) {
					t.Errorf("HomeIntroHTML(%q) = %q, must not contain %q", c.text, got, w)
				}
			}
		})
	}
}
