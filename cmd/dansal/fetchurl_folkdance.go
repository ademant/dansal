package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type folkdanceEvent struct {
	Name         string   `json:"name"`
	Links        []string `json:"links"`
	Start        string   `json:"start"`      // RFC3339 with offset, e.g. "2026-05-13T20:00:00+02:00"
	End          string   `json:"end"`        // RFC3339, optional
	StartDate    string   `json:"start_date"` // date-only fallback, e.g. "2026-05-22"
	EndDate      string   `json:"end_date"`   // date-only fallback
	Country      string   `json:"country"`
	City         string   `json:"city"`
	State        string   `json:"state"` // AU/US region
	Styles       []string `json:"styles"`
	Workshop     bool     `json:"workshop"`
	Social       bool     `json:"social"`
	Bands        []string `json:"bands"`
	Callers      []string `json:"callers"`
	Organisation string   `json:"organisation"`
	Price        string   `json:"price"`
	Details      string   `json:"details"`
	Cancelled    bool     `json:"cancelled"`
	Source       string   `json:"source"` // internal YAML path, ignored
}

func parseFolkdanceTime(datetime, date string) (string, error) {
	if datetime != "" {
		t, err := time.Parse(time.RFC3339, datetime)
		if err != nil {
			return "", err
		}
		return t.UTC().Format(time.RFC3339), nil
	}
	if date != "" {
		t, err := time.Parse("2006-01-02", date)
		if err != nil {
			return "", err
		}
		return t.UTC().Format(time.RFC3339), nil
	}
	return "", fmt.Errorf("no time value")
}

// parseFolkdancePrice converts a folkdance.page price string (e.g. "€12-€18",
// "$15", "donation", "10 PLN") into a structured Pricing, or nil when the
// string is empty or unparseable.
func parseFolkdancePrice(s string) *Pricing {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	lower := strings.ToLower(s)
	if lower == "free" {
		return &Pricing{Type: "free"}
	}
	if lower == "donation" {
		return &Pricing{Type: "donation"}
	}

	// stripSym strips a leading currency symbol and returns the remainder plus ISO code.
	stripSym := func(t string) (string, string) {
		switch {
		case strings.HasPrefix(t, "€"):
			return t[len("€"):], "EUR"
		case strings.HasPrefix(t, "£"):
			return t[len("£"):], "GBP"
		case strings.HasPrefix(t, "$"):
			return t[1:], "USD"
		}
		return t, ""
	}

	rest, currency := stripSym(s)

	// Range: "€12-€18" or "$15-$20" — hi may also carry a currency prefix.
	if idx := strings.Index(rest, "-"); idx > 0 {
		hiStr, _ := stripSym(rest[idx+1:])
		lo, errLo := strconv.ParseFloat(rest[:idx], 64)
		hi, errHi := strconv.ParseFloat(hiStr, 64)
		if errLo == nil && errHi == nil {
			return &Pricing{
				Type:     "multiple",
				Currency: currency,
				Prices:   []Price{{Label: "from", Amount: lo}, {Label: "to", Amount: hi}},
			}
		}
	}

	// Single amount with symbol prefix: "€98", "£7.50".
	if currency != "" {
		if amt, err := strconv.ParseFloat(rest, 64); err == nil {
			return &Pricing{Type: "single", Amount: amt, Currency: currency}
		}
	}

	// "10 PLN" style: numeric amount followed by a currency code.
	if parts := strings.Fields(s); len(parts) == 2 {
		if amt, err := strconv.ParseFloat(parts[0], 64); err == nil {
			return &Pricing{Type: "single", Amount: amt, Currency: parts[1]}
		}
	}

	return nil
}

func folkdanceLocationString(city, state, country string) string {
	parts := []string{city}
	if state != "" {
		parts = append(parts, state)
	}
	if country != "" {
		parts = append(parts, country)
	}
	return strings.Join(parts, ", ")
}

// ensureMusician returns the id of an existing musician matching bandname,
// or inserts a new one with just the bandname set.
func ensureMusician(q querier, bandname string) (int64, error) {
	if bandname == "" {
		return 0, nil
	}
	var id int64
	err := q.QueryRow("SELECT id FROM musicians WHERE bandname = ?", bandname).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	result, err := q.Exec("INSERT INTO musicians (bandname) VALUES (?)", bandname)
	if err != nil {
		return 0, err
	}
	if id, err = result.LastInsertId(); err != nil {
		return 0, err
	}
	return id, recordEntityCreated(q, entityMusician, int(id), systemActor) // #2438
}

// folkdanceEventToRequest converts a single folkdance.page event to an
// EventCreateRequest, skipping events with no name, an unparseable start time,
// or an end time already in the past. Feed-specific fields that need a
// database (musicians, organisation fallback) are resolved by the importer.
func folkdanceEventToRequest(fe folkdanceEvent, src FetchSource) (EventCreateRequest, bool) {
	if fe.Name == "" {
		return EventCreateRequest{}, false
	}
	startTime, err := parseFolkdanceTime(fe.Start, fe.StartDate)
	if err != nil {
		return EventCreateRequest{}, false
	}
	endTime := startTime
	if fe.End != "" {
		endTime, _ = parseFolkdanceTime(fe.End, "")
	} else if fe.EndDate != "" {
		// For date-only end values use end-of-day so multi-day events have a
		// sensible duration even when start and end fall on the same calendar date.
		if t, err := time.Parse("2006-01-02", fe.EndDate); err == nil {
			endTime = t.Add(24*time.Hour - time.Second).UTC().Format(time.RFC3339)
		}
	}
	if et, err := time.Parse(time.RFC3339, endTime); err == nil && et.Before(time.Now().UTC()) {
		return EventCreateRequest{}, false
	}

	var eventURL string
	if len(fe.Links) > 0 {
		eventURL = fe.Links[0]
	}

	return EventCreateRequest{
		Source:        src.URL,
		FetchSourceID: src.ID,
		EventWriteRequest: EventWriteRequest{
			Title:          fe.Name,
			Description:    fe.Details,
			StartTime:      startTime,
			EndTime:        endTime,
			HasBall:        fe.Social,
			HasWorkshop:    fe.Workshop,
			IsCancelled:    fe.Cancelled,
			Tags:           mergeTags(fe.Styles, src.Tags),
			URL:            eventURL,
			OrganizationID: src.OrganizationID,
			Dances:         src.DanceIDs,
			Pricing:        parseFolkdancePrice(fe.Price),
			Location: EventLocationRequest{
				Location: folkdanceLocationString(fe.City, fe.State, fe.Country),
				Town:     fe.City,
				Country:  fe.Country,
			},
		},
	}, true
}

// parseFolkdanceJSONToRequests converts a folkdance JSON body to
// EventCreateRequests without touching the database. Used by the preview
// endpoint; musician IDs are omitted since ensureMusician requires a DB.
func parseFolkdanceJSONToRequests(body []byte, src FetchSource) ([]EventCreateRequest, error) {
	var payload struct {
		Events []folkdanceEvent `json:"events"`
	}
	if err := json.Unmarshal(stripBOM(body), &payload); err != nil {
		return nil, fmt.Errorf("parse JSON: %w", err)
	}

	var reqs []EventCreateRequest
	for _, fe := range payload.Events {
		if req, ok := folkdanceEventToRequest(fe, src); ok {
			reqs = append(reqs, req)
		}
	}
	return reqs, nil
}

// folkdanceImportEntry bundles a folkdance event request with the raw feed
// data the importer needs to resolve organisation and musicians inside the
// import transaction (the preview builder must not touch the database).
type folkdanceImportEntry struct {
	req     EventCreateRequest
	org     string
	bands   []string
	callers []string
}

// parseFolkdanceImportEntries converts a folkdance JSON body to import entries
// without touching the database.
func parseFolkdanceImportEntries(body []byte, src FetchSource) ([]folkdanceImportEntry, error) {
	var payload struct {
		Events []folkdanceEvent `json:"events"`
	}
	if err := json.Unmarshal(stripBOM(body), &payload); err != nil {
		return nil, fmt.Errorf("parse JSON: %w", err)
	}

	var entries []folkdanceImportEntry
	for _, fe := range payload.Events {
		req, ok := folkdanceEventToRequest(fe, src)
		if !ok {
			continue
		}
		entries = append(entries, folkdanceImportEntry{
			req:     req,
			org:     fe.Organisation,
			bands:   fe.Bands,
			callers: fe.Callers,
		})
	}
	return entries, nil
}

func importFromFolkdanceJSON(ctx context.Context, src FetchSource) ([]Event, ImportCounts, error) {
	body, err := fetchFeedBody(ctx, src)
	if err != nil {
		return nil, ImportCounts{}, err
	}
	entries, err := parseFolkdanceImportEntries(body, src)
	if err != nil {
		return nil, ImportCounts{}, err
	}
	return importEntries(ctx, src, entries,
		func(e folkdanceImportEntry) EventCreateRequest { return e.req },
		func(tx querier, e folkdanceImportEntry, td *templateImportData, counts *ImportCounts, allEvents *[]Event) error {
			req := e.req
			if req.OrganizationID == nil {
				req.OrganizationID = ensureOrgByName(e.org)
			}
			var musicianIDs []int
			seenMusician := make(map[string]bool)
			for _, name := range append(e.bands, e.callers...) {
				if name == "" || seenMusician[name] {
					continue
				}
				seenMusician[name] = true
				id, err := ensureMusician(tx, name)
				if err != nil {
					return fmt.Errorf("ensureMusician %q: %w", name, err)
				}
				if id > 0 {
					musicianIDs = append(musicianIDs, int(id))
				}
			}
			req.Musicians = musicianIDs
			_, err := importSingleEvent(tx, req, td, src.TemplateMode, counts, allEvents)
			return err
		})
}

// folkdanceJSONProbe returns true when the URL looks like a folkdance.page JSON feed.
func folkdanceJSONProbe(rawURL string) bool {
	return strings.Contains(rawURL, "folkdance.page") && strings.Contains(rawURL, ".json")
}

// lowerURLPath returns the lowercased path component of rawURL, excluding
// any query string or fragment — a plain suffix check against the raw
// (lowercased) URL string breaks the moment a query string is appended
// (#1399).
func lowerURLPath(rawURL string) string {
	if u, err := url.Parse(rawURL); err == nil {
		return strings.ToLower(u.Path)
	}
	return strings.ToLower(rawURL)
}

// httpContentType fetches only the Content-Type header of a URL.
func httpContentType(rawURL string) string {
	if u, err := url.Parse(rawURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	resp, err := safeClient.Head(rawURL)
	if err != nil {
		return ""
	}
	resp.Body.Close()
	ct := resp.Header.Get("Content-Type")
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = ct[:i]
	}
	return strings.TrimSpace(ct)
}

// detectFetchType infers the fetch type from the URL and a HEAD request when
// the caller has not supplied an explicit type.
func detectFetchType(rawURL string) string {
	if gancioJSONProbe(rawURL) {
		return "json"
	}
	if folkdanceJSONProbe(rawURL) {
		return "json"
	}
	if tecJSONProbe(rawURL) {
		return "json"
	}
	if folkbalbendeJSONProbe(rawURL) {
		return "json"
	}
	lower := strings.ToLower(rawURL)
	// An explicit .ics/.ical extension in the URL's path is a more specific,
	// equally free signal than the generic rss/atom/xml/feed keywords below
	// — a calendar plugin's own /feed/ routing convention must not outrank
	// a URL that plainly names a calendar-file export (#1399: a
	// /feed/events.ics export was still misdetected as rss, making the
	// #1387 content-sniffing fix unreachable since this check runs first
	// and returns before any request is made). Checked against the parsed
	// path, not the raw lowercased string, so a query string can't break
	// the suffix match.
	if path := lowerURLPath(rawURL); strings.HasSuffix(path, ".ics") || strings.HasSuffix(path, ".ical") {
		return "ical"
	}
	if strings.Contains(lower, "rss") || strings.Contains(lower, "atom") ||
		strings.HasSuffix(lower, ".xml") || strings.Contains(lower, "/feed") {
		return "rss"
	}
	ct := httpContentType(rawURL)
	switch ct {
	case "application/json":
		return "json"
	case "application/calendar+json":
		return "jcal"
	case "application/rss+xml", "application/atom+xml":
		return "rss"
	case "application/xml", "text/xml":
		// Generic/ambiguous XML content types are also used by CMS plugins
		// that mislabel a real iCal export this way (#1387) — a URL naming
		// an .ics/.ical export is a strong hint, checked first since it's
		// free; otherwise sniff the body itself for a VCALENDAR block before
		// assuming RSS.
		if strings.Contains(lower, "ics") || strings.Contains(lower, "ical") || bodyLooksLikeICal(rawURL) {
			return "ical"
		}
		return "rss"
	default:
		return "ical"
	}
}

// icalSniffLimit bounds how much of an ambiguously-typed body
// bodyLooksLikeICal reads — only detection, not import, so a small prefix is
// enough and a large unrelated page can't make detection itself slow.
const icalSniffLimit = 512 << 10 // 512 KiB

// bodyLooksLikeICal fetches a URL already known to have an ambiguous XML
// content type and checks whether its body contains an embedded VCALENDAR
// block, so a feed that mislabels a real iCal export doesn't get routed to
// the RSS parser and silently discarded (#1387). The block may be wrapped in
// an HTML page (some CMS exports render it inside their own layout) — this
// only needs to find it, not extract it; parseICalBody does that part.
func bodyLooksLikeICal(rawURL string) bool {
	if u, err := url.Parse(rawURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return false
	}
	resp, err := safeClient.Get(rawURL)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, icalSniffLimit))
	if err != nil {
		return false
	}
	return bytes.Contains(body, []byte("BEGIN:VCALENDAR"))
}

// validFetchType returns true for recognised fetch type strings.
// "json" is the unified public type; "folkdance-json" and "gancio-json" are kept as aliases for backwards compatibility.
func validFetchType(t string) bool {
	return t == "ical" || t == "json" || t == "folkdance-json" || t == "gancio-json" || t == "rss" || t == "kufer" || t == "jcal" || t == "jsonld" || t == fetchTypeActivityPub || t == fetchTypeSitemapICal
}
