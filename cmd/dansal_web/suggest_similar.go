package main

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/ademant/dansal/internal/logging"
)

// #2365: GET /events/suggest/similar for the suggest wizard — published,
// upcoming events that may already be the one being suggested (API
// POST /api/v1/events/suggest/similar). Advisory and non-blocking: any
// failure answers an empty list. Throttled like the search (it fires on
// every date/venue change), not by publicThrottle, which guards the
// submissions themselves.

// SimilarEvent mirrors the API's possible match.
type SimilarEvent struct {
	ID             int      `json:"id"`
	ShortCode      string   `json:"short_code"`
	Title          string   `json:"title"`
	StartTime      string   `json:"start_time"`
	Location       string   `json:"location"`
	ShortName      string   `json:"short_name"`
	ParentLocation string   `json:"parent_location"`
	Town           string   `json:"town"`
	Reasons        []string `json:"reasons"`
}

// SimilarQuery is the API request body.
type SimilarQuery struct {
	Title     string         `json:"title"`
	StartTime string         `json:"start_time"`
	Location  map[string]any `json:"location"`
}

// FindSimilarEvents asks the API for possibly already listed events.
func (c *DansalClient) FindSimilarEvents(r *http.Request, q SimilarQuery) ([]SimilarEvent, error) {
	body, err := json.Marshal(q)
	if err != nil {
		return nil, err
	}
	var out []SimilarEvent
	return out, c.do(r.Context(), http.MethodPost, "/api/v1/events/suggest/similar", "", body, &out, http.StatusOK)
}

// similarHint is one card of the wizard hint.
type similarHint struct {
	URL   string `json:"url"`
	Title string `json:"title"`
	When  string `json:"when"`
	Venue string `json:"venue"`
}

// similarQueryFromForm reads the wizard's fields: start is the local
// "YYYY-MM-DDTHH:MM" the wizard composes, the rest the venue inputs.
func similarQueryFromForm(v map[string][]string) (SimilarQuery, bool) {
	get := func(k string) string {
		if s := v[k]; len(s) > 0 {
			return strings.TrimSpace(s[0])
		}
		return ""
	}
	start := get("start")
	if start == "" || len(start) > 40 {
		return SimilarQuery{}, false
	}
	loc := map[string]any{}
	for _, k := range []string{"location", "address", "town", "osm_type"} {
		if s := get(k); s != "" && len(s) <= 200 {
			loc[k] = s
		}
	}
	for _, k := range []string{"latitude", "longitude"} {
		if f, err := strconv.ParseFloat(get(k), 64); err == nil {
			loc[k] = f
		}
	}
	if n, err := strconv.ParseInt(get("osm_id"), 10, 64); err == nil && n > 0 {
		loc["osm_id"] = n
	}
	title := get("title")
	if len(title) > 300 {
		title = title[:300]
	}
	return SimilarQuery{Title: title, StartTime: start, Location: loc}, true
}

func suggestSimilarHandler(cfg *Config, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !suggestAvailable(cfg) {
			http.NotFound(w, r)
			return
		}
		out := []similarHint{}
		ip := getClientIP(r)
		if searchThrottle.isBlocked(ip) {
			writeJSONResponse(w, http.StatusOK, out)
			return
		}
		searchThrottle.record(ip)
		q, ok := similarQueryFromForm(r.URL.Query())
		if !ok {
			writeJSONResponse(w, http.StatusOK, out)
			return
		}
		matches, err := client.FindSimilarEvents(r, q)
		if err != nil {
			logging.Warnf("suggest similar: %v", err)
			writeJSONResponse(w, http.StatusOK, out)
			return
		}
		lang := i18n.detectLang(r)
		timeFormat := cfg.timeFormat()
		if tf := siteCfg.TimeFormatSite(); tf != "" {
			timeFormat = tf
		}
		formatTime := tmplFuncsTime["formatTime"].(func(...string) string)
		for _, m := range matches {
			loc := Location{Location: m.Location, ShortName: m.ShortName, ParentName: m.ParentLocation, Town: m.Town}
			if m.ParentLocation != "" {
				hasBuilding := 0 // PublicName only checks that there is one
				loc.ParentID = &hasBuilding
			}
			out = append(out, similarHint{
				URL:   "/events/" + strconv.Itoa(m.ID),
				Title: m.Title,
				When:  formatTime(lang, timeFormat, siteCfg.DateFormat(), m.StartTime),
				Venue: loc.PublicLabel(),
			})
		}
		writeJSONResponse(w, http.StatusOK, out)
	}
}
