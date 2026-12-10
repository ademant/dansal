package main

import (
	"database/sql"
	"encoding/json"
	"github.com/ademant/dansal/internal/logging"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ademant/dansal/internal/webcommon"

	"github.com/ademant/dansal/internal/places"
)

// siteSettingsCache reads runtime-editable web settings from web.db at most
// once per ttl. Changes saved via webmin are visible within one window
// without any process signal or restart.
type siteSettingsCache struct {
	db  *sql.DB
	ttl time.Duration

	mu                   sync.RWMutex
	at                   time.Time
	contact              string
	siteName             string
	impressum            map[string]string
	legalPages           map[string]map[string]string
	indexNowKey          string
	holidayCountry       string
	placeCountries       []string // #1429: countries whose GeoNames places feed the city type-ahead
	rescheduledBadgeDays int
	defaultDanceIDs      []int
	bannerAIGenerated    bool
	logoAIGenerated      bool
	dateFormat           string            // "de" → DD.MM.YYYY; "" → locale-based
	timeFormatSite       string            // "24h" or "12h" override (empty = use web.yaml)
	tileToken            string            // #1269: public tile-proxy token, see getOrCreateTileToken in tiles.go
	sameAs               []string          // #1296: external profile URLs for the site-wide WebSite JSON-LD's sameAs
	homeIntro            map[string]string // #1298: lang -> homepage intro paragraph ("%s" placeholder for site name)
	descBall             map[string]string // #1290: lang -> default event description sentence for a ball/fest-noz-tagged event
	descWorkshop         map[string]string // #1290: lang -> default event description sentence for a workshop-tagged event
	descFestival         map[string]string // #1290: lang -> default event description sentence for a festival-tagged event
	securityContact      string            // #1477: security.txt Contact field (mailto: or https:)
	securityPolicy       string            // #1477: security.txt Policy field (optional URL)
	securityExpires      string            // #1477: security.txt Expires field (RFC3339, stable)
	publisher            *SitePublisher    // #2109: who runs the instance, nil when not set
}

// SitePublisher is the operator named as the WebSite JSON-LD's publisher
// (#2109), from webmin's publisher_* site settings.
type SitePublisher struct {
	Type string // "Organization" or "Person"
	Name string
	URL  string // optional
}

// parsePublisher builds the publisher from the stored settings; nil
// without a name. An unknown type counts as Organization, a URL that isn't
// absolute http(s) is dropped.
func parsePublisher(name, typ, rawURL string) *SitePublisher {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	p := &SitePublisher{Type: "Organization", Name: name}
	if typ == "Person" {
		p.Type = "Person"
	}
	if u, err := url.Parse(strings.TrimSpace(rawURL)); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" {
		p.URL = u.String()
	}
	return p
}

func newSiteSettingsCache(db *sql.DB) *siteSettingsCache {
	return &siteSettingsCache{db: db, ttl: 10 * time.Second}
}

func (c *siteSettingsCache) load() {
	contact := getSiteSetting(c.db, "contact")
	siteName := getSiteSetting(c.db, "site_name")
	indexNowKey := getSiteSetting(c.db, "indexnow_key")
	holidayCountry := getSiteSetting(c.db, "holiday_country")
	placeCountries := places.ParseCountries(getSiteSetting(c.db, "place_countries"))
	rescheduledBadgeDays := 7
	if v := getSiteSetting(c.db, "rescheduled_badge_days"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			rescheduledBadgeDays = n
		}
	}
	imp := make(map[string]string)
	for _, lang := range impressumLangs {
		if v := getSiteSetting(c.db, "impressum_"+lang); v != "" {
			imp[lang] = v
		}
	}
	legalPages := make(map[string]map[string]string, 2)
	for _, page := range []string{"privacy", "terms", "guide"} { // guide: #2006
		texts := make(map[string]string)
		for _, lang := range legalPageLangs {
			if v := getSiteSetting(c.db, page+"_"+lang); v != "" {
				texts[lang] = v
			}
		}
		legalPages[page] = texts
	}
	bannerAIGenerated := getSiteSetting(c.db, "banner_ai_generated") == "1"
	logoAIGenerated := getSiteSetting(c.db, "logo_ai_generated") == "1"
	defaultDanceIDs := parseDanceIDs(getSiteSetting(c.db, "default_dance_ids"))
	dateFormat := getSiteSetting(c.db, "date_format")
	timeFormatSite := getSiteSetting(c.db, "time_format")
	tileToken := getSiteSetting(c.db, "tile_token")
	sameAs := parseSameAs(getSiteSetting(c.db, "same_as"))
	// #1461: home_intro/default_desc_* moved from a single YAML-blob
	// site_settings row to one row per language (key_lang), same convention
	// as impressum_{lang} above — loadLangMapWithDefault merges those DB
	// overrides on top of the shipped Go-constant default per language,
	// same end result as the old blob-merge but without a single malformed
	// edit able to blank every language at once.
	homeIntro := loadLangMapWithDefault(c.db, "home_intro", webcommon.ParseLangYAML(webcommon.DefaultHomeIntroYAML))
	descBall := loadLangMapWithDefault(c.db, "default_desc_ball", webcommon.ParseLangYAML(webcommon.DefaultDescBallYAML))
	descWorkshop := loadLangMapWithDefault(c.db, "default_desc_workshop", webcommon.ParseLangYAML(webcommon.DefaultDescWorkshopYAML))
	descFestival := loadLangMapWithDefault(c.db, "default_desc_festival", webcommon.ParseLangYAML(webcommon.DefaultDescFestivalYAML))
	securityContact := getSiteSetting(c.db, "security_contact")
	securityPolicy := getSiteSetting(c.db, "security_policy")
	securityExpires := getSiteSetting(c.db, "security_expires")
	publisher := parsePublisher(getSiteSetting(c.db, "publisher_name"), getSiteSetting(c.db, "publisher_type"), getSiteSetting(c.db, "publisher_url"))
	c.mu.Lock()
	c.publisher = publisher
	c.contact, c.siteName, c.impressum, c.legalPages, c.indexNowKey, c.holidayCountry, c.rescheduledBadgeDays,
		c.defaultDanceIDs, c.bannerAIGenerated, c.logoAIGenerated,
		c.dateFormat, c.timeFormatSite, c.tileToken, c.sameAs, c.homeIntro,
		c.descBall, c.descWorkshop, c.descFestival,
		c.securityContact, c.securityPolicy, c.securityExpires, c.at =
		contact, siteName, imp, legalPages, indexNowKey, holidayCountry, rescheduledBadgeDays,
		defaultDanceIDs, bannerAIGenerated, logoAIGenerated,
		dateFormat, timeFormatSite, tileToken, sameAs, homeIntro,
		descBall, descWorkshop, descFestival,
		securityContact, securityPolicy, securityExpires, time.Now()
	c.placeCountries = placeCountries
	c.mu.Unlock()
}

// loadLangMapWithDefault reads one site_settings row per language
// (keyPrefix_lang) for home_intro/default_desc_* (#1461's per-language
// storage, same convention impressum_{lang} already used), merged ON TOP OF
// defaults rather than replacing it, so an admin who only edits a subset of
// languages still gets working default text for every language they didn't
// touch, instead of that language silently going blank. webmin's save
// handler clears (stores "") a language whose submitted text still matches
// its shipped default, so "" here means "no override" the same way a
// missing row does.
func loadLangMapWithDefault(db *sql.DB, keyPrefix string, defaults map[string]string) map[string]string {
	m := make(map[string]string, len(defaults))
	for lang, text := range defaults {
		m[lang] = text
	}
	for _, lang := range legalPageLangs {
		if v := getSiteSetting(db, keyPrefix+"_"+lang); v != "" {
			m[lang] = v
		}
	}
	return m
}

// parseSameAs splits the webmin-managed same_as setting (one URL per line)
// into a clean list — trimmed, blank lines dropped. Returns nil (not an
// empty slice) when nothing is configured, so callers can treat "no sameAs"
// and "not yet loaded" the same way.
func parseSameAs(raw string) []string {
	var out []string
	for _, line := range strings.Split(raw, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}

// parseDanceIDs decodes the JSON array stored in the default_dance_ids site
// setting, returning nil for a missing or unparseable value.
func parseDanceIDs(raw string) []int {
	if raw == "" {
		return nil
	}
	var ids []int
	if err := json.Unmarshal([]byte(raw), &ids); err != nil {
		logging.Warnf("could not parse default_dance_ids %q: %v", raw, err)
		return nil
	}
	return ids
}

func (c *siteSettingsCache) ensure() {
	c.mu.RLock()
	stale := time.Since(c.at) > c.ttl
	c.mu.RUnlock()
	if stale {
		c.load()
	}
}

func (c *siteSettingsCache) Contact() string {
	c.ensure()
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.contact
}

func (c *siteSettingsCache) SiteName() string {
	c.ensure()
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.siteName
}

func (c *siteSettingsCache) IndexNowKey() string {
	c.ensure()
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.indexNowKey
}

// PlaceCountries lists the countries configured for the city type-ahead's
// local place table (#1429); empty means none.
func (c *siteSettingsCache) PlaceCountries() []string {
	c.ensure()
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.placeCountries
}

func (c *siteSettingsCache) HolidayCountry() string {
	c.ensure()
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.holidayCountry
}

func (c *siteSettingsCache) TileToken() string {
	c.ensure()
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.tileToken
}

// Publisher returns the site's operator for the WebSite JSON-LD (#2109),
// nil when none is configured.
func (c *siteSettingsCache) Publisher() *SitePublisher {
	c.ensure()
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.publisher
}

// SameAs returns the webmin-configured external profile URLs (#1296) for
// the site-wide WebSite JSON-LD's sameAs, or nil when none are configured.
func (c *siteSettingsCache) SameAs() []string {
	c.ensure()
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.sameAs
}

// HomeIntro returns the "%s"-templated homepage intro Markdown for lang
// (#1298), falling back to "de" when lang isn't present — matching
// pages.go's existing fallback convention for this kind of admin-editable
// site text — or "" if neither is set (home_intro's own parse failure
// already falls back to the shipped default before this is ever reached,
// so "" here only happens for a lang genuinely absent from both).
func (c *siteSettingsCache) HomeIntro(lang string) string {
	c.ensure()
	c.mu.RLock()
	defer c.mu.RUnlock()
	if v, ok := c.homeIntro[lang]; ok {
		return v
	}
	return c.homeIntro["de"]
}

// DescBall/DescWorkshop/DescFestival return the webmin-editable default
// event-description sentence for lang (#1290), falling back to "de" when
// lang isn't present — same convention as HomeIntro.
func (c *siteSettingsCache) DescBall(lang string) string {
	c.ensure()
	c.mu.RLock()
	defer c.mu.RUnlock()
	if v, ok := c.descBall[lang]; ok {
		return v
	}
	return c.descBall["de"]
}

func (c *siteSettingsCache) DescWorkshop(lang string) string {
	c.ensure()
	c.mu.RLock()
	defer c.mu.RUnlock()
	if v, ok := c.descWorkshop[lang]; ok {
		return v
	}
	return c.descWorkshop["de"]
}

func (c *siteSettingsCache) DescFestival(lang string) string {
	c.ensure()
	c.mu.RLock()
	defer c.mu.RUnlock()
	if v, ok := c.descFestival[lang]; ok {
		return v
	}
	return c.descFestival["de"]
}

// DefaultDanceIDs returns the admin-configured dance presets for the event
// form, or nil when none are set.
func (c *siteSettingsCache) DefaultDanceIDs() []int {
	c.ensure()
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.defaultDanceIDs
}

// RescheduledBadgeDays returns how many days before an event's start_time the
// "Rescheduled" badge should be shown on its public page (#927). Default 7.
func (c *siteSettingsCache) RescheduledBadgeDays() int {
	c.ensure()
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.rescheduledBadgeDays
}

func (c *siteSettingsCache) Impressum() map[string]string {
	c.ensure()
	c.mu.RLock()
	defer c.mu.RUnlock()
	cp := make(map[string]string, len(c.impressum))
	for k, v := range c.impressum {
		cp[k] = v
	}
	return cp
}

func (c *siteSettingsCache) ImpressumText(lang string) string {
	c.ensure()
	c.mu.RLock()
	defer c.mu.RUnlock()
	if v := c.impressum[lang]; v != "" {
		return v
	}
	for _, fallback := range []string{"en", "de"} {
		if v := c.impressum[fallback]; v != "" {
			return v
		}
	}
	for _, fallback := range impressumLangs {
		if v := c.impressum[fallback]; v != "" {
			return v
		}
	}
	return ""
}

// LegalPageText returns the webmin-managed Markdown for a privacy or terms
// page, preferring the requested language and falling back to English,
// German, then the first configured language.
func (c *siteSettingsCache) LegalPageText(page, lang string) string {
	c.ensure()
	c.mu.RLock()
	defer c.mu.RUnlock()
	texts := c.legalPages[page]
	if v := texts[lang]; v != "" {
		return v
	}
	for _, fallback := range []string{"en", "de"} {
		if v := texts[fallback]; v != "" {
			return v
		}
	}
	for _, fallback := range legalPageLangs {
		if v := texts[fallback]; v != "" {
			return v
		}
	}
	return ""
}

// LegalPageTextLang is LegalPageText plus the language whose text was
// returned ("" when none): the guide (#2006) points its canonical at that
// language when the visitor's own has no text, instead of publishing the
// fallback text as a second page.
func (c *siteSettingsCache) LegalPageTextLang(page, lang string) (text, textLang string) {
	c.ensure()
	c.mu.RLock()
	defer c.mu.RUnlock()
	texts := c.legalPages[page]
	for _, l := range append([]string{lang, "en", "de"}, legalPageLangs...) {
		if v := texts[l]; v != "" {
			return v, l
		}
	}
	return "", ""
}

func (c *siteSettingsCache) HasLegalPage(page string) bool {
	c.ensure()
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, text := range c.legalPages[page] {
		if text != "" {
			return true
		}
	}
	return false
}

func (c *siteSettingsCache) BannerAIGenerated() bool {
	c.ensure()
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.bannerAIGenerated
}

func (c *siteSettingsCache) LogoAIGenerated() bool {
	c.ensure()
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.logoAIGenerated
}

// DateFormat returns the site-wide date notation override.
// "de" means DD.MM.YYYY (numeric); "" means locale-based (the default).
func (c *siteSettingsCache) DateFormat() string {
	c.ensure()
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.dateFormat
}

// TimeFormatSite returns the site-wide time notation override from the
// database, or "" when none is set (falls back to web.yaml time_format).
func (c *siteSettingsCache) TimeFormatSite() string {
	c.ensure()
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.timeFormatSite
}

// SecurityContact returns the webmin-configured security contact (mailto: or
// https: URL) for security.txt (#1477), or "" when not set in the DB.
func (c *siteSettingsCache) SecurityContact() string {
	c.ensure()
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.securityContact
}

// SecurityPolicy returns the optional webmin-configured security policy URL
// for security.txt (#1477), or "" when not set.
func (c *siteSettingsCache) SecurityPolicy() string {
	c.ensure()
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.securityPolicy
}

// SecurityExpires returns the stable RFC3339 Expires value for security.txt
// (#1477). Empty string means unset — callers fall back to a dynamic 1-year
// window only in that case.
func (c *siteSettingsCache) SecurityExpires() string {
	c.ensure()
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.securityExpires
}
