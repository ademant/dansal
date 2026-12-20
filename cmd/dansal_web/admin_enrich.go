package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/ademant/dansal/internal/logging"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const fdpFeedURL = "https://folkdance.page/index.json?styles=balfolk"

// ── folkdance.page feed types ─────────────────────────────────────────────────

type FDPFeed struct {
	Events []FDPEvent `json:"events"`
}

type FDPEvent struct {
	Name      string   `json:"name"`
	Links     []string `json:"links"`
	Start     string   `json:"start"`
	StartDate string   `json:"start_date"`
	City      string   `json:"city"`
	Country   string   `json:"country"`
	Bands     []string `json:"bands"`
	Price     string   `json:"price"`
	Cancelled bool     `json:"cancelled"`
}

// ── city alias DB helpers ─────────────────────────────────────────────────────

type CityAlias struct {
	ID        int
	Alias     string
	Canonical string
	Display   bool // #2231: shown on the city page (a real name, not a spelling variant)
}

// cityDisplayAliases returns the names of town shown on its city page and in
// its JSON-LD (#2231): city_aliases rows for that town with display = 1.
func cityDisplayAliases(db *sql.DB, town string) []string {
	if db == nil || town == "" {
		return nil
	}
	rows, err := db.Query("SELECT alias FROM city_aliases WHERE canonical = ? COLLATE NOCASE AND display = 1 AND alias != canonical COLLATE NOCASE ORDER BY alias COLLATE NOCASE", town)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var a string
		if rows.Scan(&a) == nil {
			out = append(out, a)
		}
	}
	return out
}

func listCityAliases(db *sql.DB) ([]CityAlias, error) {
	rows, err := db.Query("SELECT id, alias, canonical, display FROM city_aliases ORDER BY alias COLLATE NOCASE")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CityAlias
	for rows.Next() {
		var a CityAlias
		if err := rows.Scan(&a.ID, &a.Alias, &a.Canonical, &a.Display); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// aliasMap returns a lowercase-keyed alias→canonical map.
func aliasMap(aliases []CityAlias) map[string]string {
	m := make(map[string]string, len(aliases))
	for _, a := range aliases {
		m[strings.ToLower(a.Alias)] = a.Canonical
	}
	return m
}

// loadEnrichAliases loads all three alias lists (city/country/region) shown
// on /admin/enrich, logging (not failing) on error like listCityAliases'
// existing call sites.
func loadEnrichAliases(db *sql.DB) (city []CityAlias, country []CountryAlias, region []RegionAlias) {
	var err error
	city, err = listCityAliases(db)
	if err != nil {
		logging.Errorf("admin enrich: could not load city aliases: %v", err)
	}
	country, err = listCountryAliases(db)
	if err != nil {
		logging.Errorf("admin enrich: could not load country aliases: %v", err)
	}
	region, err = listRegionAliases(db)
	if err != nil {
		logging.Errorf("admin enrich: could not load region aliases: %v", err)
	}
	return city, country, region
}

func translateCity(city string, m map[string]string) string {
	if c, ok := m[strings.ToLower(city)]; ok {
		return c
	}
	return city
}

// ── normalisation ─────────────────────────────────────────────────────────────

// normalizeForMatch strips common European accents, lowercases s, and
// equates "&" with "and" so enrichment matching handles both spellings.
func normalizeForMatch(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, "&", " and ")
	s = strings.Join(strings.Fields(s), " ") // collapse extra spaces
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case 'à', 'á', 'â', 'ä', 'ã', 'å', 'ā', 'ă':
			b.WriteByte('a')
		case 'è', 'é', 'ê', 'ë', 'ě', 'ē':
			b.WriteByte('e')
		case 'ì', 'í', 'î', 'ï':
			b.WriteByte('i')
		case 'ò', 'ó', 'ô', 'ö', 'õ':
			b.WriteByte('o')
		case 'ù', 'ú', 'û', 'ü':
			b.WriteByte('u')
		case 'ñ', 'ń':
			b.WriteByte('n')
		case 'ç', 'č':
			b.WriteByte('c')
		case 'ß':
			b.WriteString("ss")
		case 'š':
			b.WriteByte('s')
		case 'ž':
			b.WriteByte('z')
		case 'ř':
			b.WriteByte('r')
		case 'ý', 'ÿ':
			b.WriteByte('y')
		default:
			if unicode.IsPrint(r) {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}

// titleSimilarity returns a token-overlap score [0..1] between two event titles.
func titleSimilarity(a, b string) float64 {
	tokA := strings.Fields(normalizeForMatch(a))
	tokB := strings.Fields(normalizeForMatch(b))
	if len(tokA) == 0 || len(tokB) == 0 {
		return 0
	}
	setA := make(map[string]bool, len(tokA))
	for _, t := range tokA {
		setA[t] = true
	}
	shared := 0
	for _, t := range tokB {
		if setA[t] {
			shared++
		}
	}
	denom := len(tokA)
	if len(tokB) > denom {
		denom = len(tokB)
	}
	return float64(shared) / float64(denom)
}

// ── price parsing ─────────────────────────────────────────────────────────────

func parseFDPPrice(s string) *Pricing {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	switch strings.ToLower(s) {
	case "free":
		return &Pricing{Type: "free"}
	case "donation":
		return &Pricing{Type: "donation"}
	}
	currency := ""
	switch {
	case strings.ContainsRune(s, '€'):
		currency = "EUR"
	case strings.ContainsRune(s, '£'):
		currency = "GBP"
	case strings.ContainsRune(s, '$'):
		currency = "USD"
	default:
		return nil
	}
	// Strip everything except digits, dot, dash.
	var raw strings.Builder
	for _, r := range s {
		if (r >= '0' && r <= '9') || r == '.' || r == '-' {
			raw.WriteRune(r)
		}
	}
	parts := strings.SplitN(raw.String(), "-", 2)
	switch len(parts) {
	case 1:
		if v, err := strconv.ParseFloat(parts[0], 64); err == nil && v >= 0 {
			return &Pricing{Type: "single", Amount: v, Currency: currency}
		}
	case 2:
		lo, e1 := strconv.ParseFloat(parts[0], 64)
		hi, e2 := strconv.ParseFloat(parts[1], 64)
		if e1 == nil && e2 == nil && lo >= 0 && hi > 0 {
			return &Pricing{
				Type:     "multiple",
				Currency: currency,
				Prices:   []Price{{Label: "reduced", Amount: lo}, {Label: "normal", Amount: hi}},
			}
		}
	}
	return nil
}

// ── feed fetching ─────────────────────────────────────────────────────────────

func fetchFDPFeed(r *http.Request) ([]FDPEvent, error) {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, fdpFeedURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "dansal-enrich/1.0")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("folkdance.page returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	var feed FDPFeed
	if err := json.Unmarshal(body, &feed); err != nil {
		return nil, err
	}
	return feed.Events, nil
}

// ── matching ──────────────────────────────────────────────────────────────────

// fdpStartUnix returns the Unix timestamp for an fd.p event, or 0 on failure.
func fdpStartUnix(ev FDPEvent) int64 {
	if ev.Start != "" {
		if t, err := time.Parse(time.RFC3339, ev.Start); err == nil {
			return t.Unix()
		}
	}
	if ev.StartDate != "" {
		if t, err := time.Parse("2006-01-02", ev.StartDate); err == nil {
			return t.Unix()
		}
	}
	return 0
}

// eventStartUnix parses the ISO start_time from the dansal event list response.
func eventStartUnix(startTime string) int64 {
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05Z", "2006-01-02T15:04:05"} {
		if t, err := time.Parse(layout, startTime); err == nil {
			return t.Unix()
		}
	}
	return 0
}

// ── template data ─────────────────────────────────────────────────────────────

type MusicianOption struct {
	Name       string
	SelectedID int        // 0 = create new
	Linked     bool       // already linked to the event: nothing to do
	Similar    []Musician // #2236: similar existing musicians when SelectedID == 0
}

type EnrichRow struct {
	FDPEvent        FDPEvent
	Event           Event
	StartDate       string // "2026-06-27" pre-formatted
	MatchType       string // "url" or "city+date"
	Musicians       []MusicianOption
	HasPricing      bool
	PricingStr      string
	ProposedPricing *Pricing
	PricingGuess    bool // #2236: a price range mapped to reduced/normal
}

type AdminEnrichData struct {
	CityAliases    []CityAlias
	CountryAliases []CountryAlias
	RegionAliases  []RegionAlias
	AllMusicians   []Musician
	Rows           []EnrichRow
	Error          string
	FeedFetched    bool
}

// ── handlers ──────────────────────────────────────────────────────────────────

func adminEnrichPageHandler(cfg *Config, tmpls *Templates, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		cityAliases, countryAliases, regionAliases := loadEnrichAliases(db)
		renderTemplate(w, tmpls.adminEnrich, tmplData(r, cfg, i18n, "Enrich from folkdance.page", AdminEnrichData{
			CityAliases:    cityAliases,
			CountryAliases: countryAliases,
			RegionAliases:  regionAliases,
		}))
	}
}

func adminEnrichPreviewHandler(cfg *Config, tmpls *Templates, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}

		aliases, countryAliases, regionAliases := loadEnrichAliases(db)
		cityMap := aliasMap(aliases)
		musicians, err := client.GetMusicians(r.Context())
		if err != nil {
			logging.Errorf("admin enrich: could not load musicians: %v", err)
		}

		renderErr := func(msg string) {
			renderTemplate(w, tmpls.adminEnrich, tmplData(r, cfg, i18n, "Enrich from folkdance.page", AdminEnrichData{
				CityAliases:    aliases,
				CountryAliases: countryAliases,
				RegionAliases:  regionAliases,
				AllMusicians:   musicians,
				Error:          msg,
				FeedFetched:    true,
			}))
		}

		fdpEvents, err := fetchFDPFeed(r)
		if err != nil {
			renderErr("Failed to fetch feed: " + err.Error())
			return
		}

		// #2235: every upcoming published event, paged (the API caps a page
		// at apiListLimit), with its linked musicians.
		dansalEvents, err := loadEnrichEvents(r.Context(), client, time.Now())
		if err != nil {
			renderErr("Failed to fetch dansal events: " + err.Error())
			return
		}
		rows := buildEnrichRows(fdpEvents, dansalEvents, musicians, cityMap)

		renderTemplate(w, tmpls.adminEnrich, tmplData(r, cfg, i18n, "Enrich from folkdance.page", AdminEnrichData{
			CityAliases:    aliases,
			CountryAliases: countryAliases,
			RegionAliases:  regionAliases,
			AllMusicians:   musicians,
			Rows:           rows,
			FeedFetched:    true,
		}))
	}
}

// adminEnrichApplyHandler links the chosen musicians and pricing. Each select
// musician_<event> pairs by position with a hidden fdpname_<event> holding the
// fd.p spelling: "" = skip, "new:<name>" = create, "<id>" = existing. An
// existing musician picked for a spelling none of its names match gets that
// spelling as a name variant (#2236), so the next run matches on its own.
// Every link, creation and variant is logged with source=folkdance.page.
func adminEnrichApplyHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		token := getSessionToken(r)
		ctx := r.Context()

		// Cache of newly created musicians (name → id) to avoid duplicates.
		created := make(map[string]int)
		// Musicians whose variants changed in this run (id → current state).
		touched := make(map[int]Musician)

		for _, eventIDStr := range r.Form["include"] {
			eventID, err := strconv.Atoi(eventIDStr)
			if err != nil || eventID <= 0 {
				continue
			}
			picks := r.Form["musician_"+eventIDStr]
			names := r.Form["fdpname_"+eventIDStr]
			var musicianIDs []int
			linkNames := make(map[int]string)
			for i, val := range picks {
				val = strings.TrimSpace(val)
				fdpName := ""
				if i < len(names) {
					fdpName = strings.TrimSpace(names[i])
				}
				switch {
				case val == "":
					continue // skipped
				case strings.HasPrefix(val, "new:"):
					name := strings.TrimSpace(strings.TrimPrefix(val, "new:"))
					if name == "" {
						continue
					}
					id, ok := created[name]
					if !ok {
						m, err := client.CreateMusician(ctx, Musician{Bandname: name}, token)
						if err != nil {
							logging.Errorf("enrich: create musician %q: %v", name, err)
							continue
						}
						id = m.ID
						created[name] = id
						logging.Infof("enrich: created musician=%d source=folkdance.page name=%q", id, name)
					}
					musicianIDs = append(musicianIDs, id)
					linkNames[id] = name
				default:
					id, err := strconv.Atoi(val)
					if err != nil || id <= 0 {
						continue
					}
					musicianIDs = append(musicianIDs, id)
					linkNames[id] = fdpName
					if fdpName != "" {
						enrichRememberVariant(ctx, client, token, touched, id, fdpName)
					}
				}
			}
			var pricing *Pricing
			if r.FormValue("apply_pricing_"+eventIDStr) == "1" {
				if priceStr := r.FormValue("fdp_price_" + eventIDStr); priceStr != "" {
					pricing = parseFDPPrice(priceStr)
				}
			}
			if len(musicianIDs) == 0 && pricing == nil {
				continue
			}
			req := EnrichEventReq{AddMusicianIDs: musicianIDs, Pricing: pricing}
			if err := client.EnrichEvent(ctx, eventID, req, token); err != nil {
				logging.Errorf("enrich event %d: %v", eventID, err)
				continue
			}
			for _, id := range musicianIDs {
				logging.Infof("enrich: event=%d musician=%d source=folkdance.page name=%q", eventID, id, linkNames[id])
			}
			if pricing != nil {
				logging.Infof("enrich: event=%d pricing source=folkdance.page price=%q", eventID, r.FormValue("fdp_price_"+eventIDStr))
			}
		}
		http.Redirect(w, r, "/admin/enrich?applied=1", http.StatusSeeOther)
	}
}

// enrichRememberVariant adds fdpName as a name variant of musician id when
// none of its names match it yet (#2236). touched carries the musician's state
// across one apply run, so two spellings for the same musician both stay.
func enrichRememberVariant(ctx context.Context, client *DansalClient, token string, touched map[int]Musician, id int, fdpName string) {
	m, ok := touched[id]
	if !ok {
		var err error
		if m, err = client.GetMusician(ctx, id); err != nil {
			logging.Errorf("enrich: load musician %d: %v", id, err)
			return
		}
	}
	if !enrichAliasToAdd(m, fdpName) {
		return
	}
	aliases := append(slices.Clone(m.Aliases), fdpName)
	if err := client.SetMusicianAliases(ctx, id, aliases, token); err != nil {
		logging.Errorf("enrich: add name variant %q to musician %d: %v", fdpName, id, err)
		return
	}
	m.Aliases = aliases
	touched[id] = m
	logging.Infof("enrich: alias musician=%d source=folkdance.page name=%q", id, fdpName)
}

// adminEnrichAliasNewHandler adds a city alias to web.db.
func adminEnrichAliasNewHandler(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		alias := strings.TrimSpace(r.FormValue("alias"))
		canonical := strings.TrimSpace(r.FormValue("canonical"))
		if alias == "" || canonical == "" {
			http.Redirect(w, r, "/admin/enrich", http.StatusSeeOther)
			return
		}
		display := 0
		if r.FormValue("display") == "1" {
			display = 1
		}
		if _, err := db.Exec("INSERT OR REPLACE INTO city_aliases(alias, canonical, display) VALUES(?,?,?)", alias, canonical, display); err != nil {
			logging.Errorf("could not insert city alias %q→%q: %v", alias, canonical, err)
		}
		http.Redirect(w, r, "/admin/enrich", http.StatusSeeOther)
	}
}

// adminEnrichAliasDisplayHandler flips whether a city alias is shown on the
// city page (#2231).
func adminEnrichAliasDisplayHandler(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := requireLogin(w, r); !ok {
			return
		}
		id, err := strconv.Atoi(r.PathValue("id"))
		if err == nil && id > 0 {
			if _, err := db.Exec("UPDATE city_aliases SET display = 1 - display WHERE id=?", id); err != nil {
				logging.Errorf("could not toggle city alias %d: %v", id, err)
			}
		}
		http.Redirect(w, r, "/admin/enrich", http.StatusSeeOther)
	}
}

// adminEnrichAliasDeleteHandler removes a city alias from web.db.
func adminEnrichAliasDeleteHandler(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, err := strconv.Atoi(r.PathValue("id"))
		if err != nil || id <= 0 {
			http.Redirect(w, r, "/admin/enrich", http.StatusSeeOther)
			return
		}
		if _, err := db.Exec("DELETE FROM city_aliases WHERE id=?", id); err != nil {
			logging.Errorf("could not delete city alias %d: %v", id, err)
		}
		http.Redirect(w, r, "/admin/enrich", http.StatusSeeOther)
	}
}

// urlValues builds a url.Values from alternating key/value strings.
func urlValues(pairs ...string) map[string][]string {
	m := make(map[string][]string, len(pairs)/2)
	for i := 0; i+1 < len(pairs); i += 2 {
		m[pairs[i]] = []string{pairs[i+1]}
	}
	return m
}
