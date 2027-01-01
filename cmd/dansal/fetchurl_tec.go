package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// tecVenueData holds the fields we care about from a TEC venue object.
type tecVenueData struct {
	Venue   string `json:"venue"`
	Address string `json:"address"`
	City    string `json:"city"`
	Zip     string `json:"zip"`
}

// tecVenueField handles the WordPress TEC API quirk where "venue" is an empty
// JSON array [] when unset, and an object when set.
type tecVenueField struct{ tecVenueData }

func (v *tecVenueField) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '[' {
		return nil // empty array — no venue set
	}
	return json.Unmarshal(b, &v.tecVenueData)
}

type tecEvent struct {
	ID       int    `json:"id"`
	GlobalID string `json:"global_id"`
	Title    string `json:"title"`
	// Description is HTML; stripped to plain text before storage.
	Description string `json:"description"`
	URL         string `json:"url"`
	StartDate   string `json:"start_date"` // "2026-05-31 19:00:00"
	EndDate     string `json:"end_date"`
	// ModifiedUTC (#2389): last change, UTC, "2026-05-31 19:00:00".
	ModifiedUTC string        `json:"modified_utc"`
	Timezone    string        `json:"timezone"`
	Cost        string        `json:"cost"`
	Venue       tecVenueField `json:"venue"`
	Categories  []struct {
		Name string `json:"name"`
		Slug string `json:"slug"`
	} `json:"categories"`
	Organizer []struct {
		Organizer string `json:"organizer"`
	} `json:"organizer"`
}

type tecResponse struct {
	Events     []tecEvent `json:"events"`
	TotalPages int        `json:"total_pages"`
}

var htmlTagRE = regexp.MustCompile(`<[^>]+>`)

func tecStripHTML(s string) string {
	s = htmlTagRE.ReplaceAllString(s, "")
	// #1405: html.UnescapeString covers the full HTML5 named-entity table
	// plus decimal/hex numeric references, replacing the previous hand-rolled
	// regex (numeric-only) + manual &amp;/&lt;/&gt;/&quot;/&#39; replacement.
	s = decodeHTMLEntities(s)
	s = strings.ReplaceAll(s, " ", " ") // &nbsp; decodes to U+00A0, not a plain space
	return strings.TrimSpace(s)
}

// tecJSONProbe returns true when the URL looks like a WordPress The Events Calendar REST API endpoint.
func tecJSONProbe(rawURL string) bool {
	lower := strings.ToLower(rawURL)
	return strings.Contains(lower, "wp-json/tribe/events") ||
		strings.Contains(lower, "wp-json/the-events-calendar")
}

func parseTECTime(dateStr, timezone string) (string, error) {
	loc := time.UTC
	if timezone != "" {
		if l, err := time.LoadLocation(timezone); err == nil {
			loc = l
		}
	}
	t, err := time.ParseInLocation("2006-01-02 15:04:05", dateStr, loc)
	if err != nil {
		return "", fmt.Errorf("parse TEC time %q: %w", dateStr, err)
	}
	return t.UTC().Format(time.RFC3339), nil
}

// tecEventToRequest converts a single tecEvent to an EventCreateRequest.
// orgID overrides organizer lookup when non-nil (used during actual import).
// For preview (no DB), pass orgID=src.OrganizationID and allowOrgLookup=false.
func tecEventToRequest(te tecEvent, src FetchSource, allowOrgLookup bool) (EventCreateRequest, bool) {
	if te.Title == "" || te.StartDate == "" {
		return EventCreateRequest{}, false
	}
	startTime, err := parseTECTime(te.StartDate, te.Timezone)
	if err != nil {
		return EventCreateRequest{}, false
	}
	endTime := startTime
	if te.EndDate != "" {
		if et, err2 := parseTECTime(te.EndDate, te.Timezone); err2 == nil {
			endTime = et
		}
	}

	feedTags := make([]string, 0, len(te.Categories))
	for _, c := range te.Categories {
		slug := c.Slug
		if slug == "" {
			slug = strings.ToLower(strings.ReplaceAll(c.Name, " ", "-"))
		}
		feedTags = append(feedTags, slug)
	}
	tags := mergeTags(feedTags, src.Tags)

	var orgID *int
	if src.OrganizationID != nil {
		orgID = src.OrganizationID
	} else if allowOrgLookup && len(te.Organizer) > 0 && te.Organizer[0].Organizer != "" {
		orgID = ensureOrgByName(te.Organizer[0].Organizer)
	}

	uid := te.GlobalID
	if uid == "" {
		host := strings.TrimPrefix(strings.TrimPrefix(src.URL, "https://"), "http://")
		uid = fmt.Sprintf("tec-%d@%s", te.ID, host)
	}

	var modified int64
	if t, err := time.Parse("2006-01-02 15:04:05", strings.TrimSpace(te.ModifiedUTC)); err == nil {
		modified = t.Unix()
	}

	return EventCreateRequest{
		UID:                uid,
		Source:             src.URL,
		FetchSourceID:      src.ID,
		SourceLastModified: modified,
		EventWriteRequest: EventWriteRequest{
			Title:          te.Title,
			Description:    tecStripHTML(te.Description),
			StartTime:      startTime,
			EndTime:        endTime,
			URL:            te.URL,
			Tags:           tags,
			OrganizationID: orgID,
			Dances:         src.DanceIDs,
			Location: EventLocationRequest{
				Location: tecStripHTML(te.Venue.Venue),
				Address:  tecStripHTML(te.Venue.Address),
				Town:     tecStripHTML(te.Venue.City),
				Zipcode:  te.Venue.Zip,
			},
		},
	}, true
}

// parseTECJSONToRequests converts a single-page TEC JSON body to EventCreateRequests
// without touching the database. Used by the preview endpoint.
func parseTECJSONToRequests(body []byte, src FetchSource) ([]EventCreateRequest, error) {
	var payload tecResponse
	if err := json.Unmarshal(stripBOM(body), &payload); err != nil {
		return nil, fmt.Errorf("parse TEC JSON: %w", err)
	}
	now := time.Now().UTC()
	var reqs []EventCreateRequest
	for _, te := range payload.Events {
		req, ok := tecEventToRequest(te, src, false)
		if !ok {
			continue
		}
		if et, err := time.Parse(time.RFC3339, req.EndTime); err == nil && et.Before(now) {
			continue
		}
		reqs = append(reqs, req)
	}
	return reqs, nil
}

// tecEndOfPages: TEC answers a page past the last one with 404
// "event-archive-page-not-found" (empty result on page > 1).
func tecEndOfPages(status int, body []byte) bool {
	var e struct {
		Code string `json:"code"`
	}
	json.Unmarshal(stripBOM(body), &e)
	return status == http.StatusNotFound && e.Code == "event-archive-page-not-found"
}

// tecErrorCode is the WordPress REST error code, for the message.
func tecErrorCode(body []byte) string {
	var e struct {
		Code string `json:"code"`
	}
	if json.Unmarshal(stripBOM(body), &e) == nil && e.Code != "" {
		return " (" + e.Code + ")"
	}
	return ""
}

func importFromTECJSON(ctx context.Context, src FetchSource) ([]Event, ImportCounts, error) {
	var allTECEvents []tecEvent
	for page := 1; ; page++ {
		u, err := url.Parse(src.URL)
		if err != nil {
			return nil, ImportCounts{}, fmt.Errorf("parse URL: %w", err)
		}
		q := u.Query()
		q.Set("page", fmt.Sprintf("%d", page))
		q.Set("per_page", "50")
		u.RawQuery = q.Encode()

		resp, err := getWithRetry(ctx, safeClient, u.String(), nil)
		if err != nil {
			return nil, ImportCounts{}, fmt.Errorf("fetch page %d: %w", page, err)
		}
		var payload tecResponse
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxFeedBodySize))
		resp.Body.Close()
		if readErr != nil {
			return nil, ImportCounts{}, fmt.Errorf("read page %d: %w", page, readErr)
		}
		// #2395: an HTTP error is an error, not an empty list (a 404
		// rest_no_route used to import as 0 events, run after run). The one
		// exception is TEC's own "no events on this page" past page 1.
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			if page > 1 && tecEndOfPages(resp.StatusCode, body) {
				break
			}
			return nil, ImportCounts{}, fmt.Errorf("page %d: remote returned %d%s", page, resp.StatusCode, tecErrorCode(body))
		}
		decErr := json.Unmarshal(stripBOM(body), &payload)
		if decErr != nil {
			return nil, ImportCounts{}, fmt.Errorf("parse page %d: %w", page, decErr)
		}
		allTECEvents = append(allTECEvents, payload.Events...)
		if page >= payload.TotalPages || payload.TotalPages == 0 {
			break
		}
	}

	// TEC needs the paginated fetch above before entries exist to import, so
	// it can't go through importParsedFeed like the single-request formats —
	// but the transaction/savepoint/commit skeleton is identical, so build
	// the request list first and hand it to the same shared importEntries
	// (#1006) the other importers use.
	now := time.Now().UTC()
	var reqs []EventCreateRequest
	for _, te := range allTECEvents {
		req, ok := tecEventToRequest(te, src, true)
		if !ok {
			continue
		}
		if et, err := time.Parse(time.RFC3339, req.EndTime); err == nil && et.Before(now) {
			continue
		}
		reqs = append(reqs, req)
	}

	return importEntries(ctx, src, reqs,
		func(r EventCreateRequest) EventCreateRequest { return r },
		func(tx querier, req EventCreateRequest, td *templateImportData, counts *ImportCounts, allEvents *[]Event) error {
			_, err := importSingleEvent(tx, req, td, src.TemplateMode, counts, allEvents)
			return err
		})
}
