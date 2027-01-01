package main

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ademant/dansal/internal/logging"
	"golang.org/x/net/html"
)

// Fetch source type sitemap-ical (#2391): sites with no calendar-wide feed,
// only an iCal file per event page. The source URL is the site's sitemap;
// sitemap_path picks the event pages out of it. Each page names its iCal
// export and its event type; the iCal goes through parseICalBody and the
// shared import path like every feed.

const fetchTypeSitemapICal = "sitemap-ical"

// errSitemapPathRequired is answered when a sitemap-ical source has no path.
const errSitemapPathRequired = "sitemap_path is required for type sitemap-ical (e.g. /Veranstaltung/)"

var (
	// sitemapPagePause spaces the page requests of one run; a var for tests.
	sitemapPagePause = 2 * time.Second
	// sitemapMaxPages caps the pages fetched (not served from cache) per run.
	sitemapMaxPages = 40
)

// validSitemapPath: an absolute path prefix.
func validSitemapPath(p string) bool {
	return strings.HasPrefix(p, "/") && !strings.ContainsAny(p, "?# \t\n")
}

// sitemapPage is one <url> of a sitemap.
type sitemapPage struct {
	Loc     string
	LastMod int64 // 0 = not given
}

// parseSitemap reads a urlset or, for a sitemap index, the child sitemaps.
func parseSitemap(body []byte) (pages []sitemapPage, children []string, err error) {
	var doc struct {
		XMLName xml.Name
		URLs    []struct {
			Loc     string `xml:"loc"`
			LastMod string `xml:"lastmod"`
		} `xml:"url"`
		Sitemaps []struct {
			Loc string `xml:"loc"`
		} `xml:"sitemap"`
	}
	if err := xml.Unmarshal(stripBOM(body), &doc); err != nil {
		return nil, nil, fmt.Errorf("parse sitemap: %w", err)
	}
	switch doc.XMLName.Local {
	case "urlset":
		for _, u := range doc.URLs {
			pages = append(pages, sitemapPage{Loc: strings.TrimSpace(u.Loc), LastMod: parseSitemapLastMod(u.LastMod)})
		}
	case "sitemapindex":
		for _, s := range doc.Sitemaps {
			children = append(children, strings.TrimSpace(s.Loc))
		}
	default:
		return nil, nil, fmt.Errorf("parse sitemap: root element <%s> is neither urlset nor sitemapindex", doc.XMLName.Local)
	}
	return pages, children, nil
}

// parseSitemapLastMod reads the W3C datetime forms sitemaps use.
func parseSitemapLastMod(s string) int64 {
	s = strings.TrimSpace(s)
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02T15:04Z07:00", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.Unix()
		}
	}
	return 0
}

// sameHostUnder reports whether raw is on base's host and under path.
func sameHostUnder(raw string, base *url.URL, path string) bool {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	return strings.EqualFold(u.Hostname(), base.Hostname()) && strings.HasPrefix(u.Path, path)
}

// icalPageExtractor finds a page's iCal export and event type label. One per
// site plugin, so another plugin is one more entry.
type icalPageExtractor struct {
	Name    string
	Extract func(doc *html.Node, page *url.URL) (icalURL, label string, ok bool)
}

var icalPageExtractors = []icalPageExtractor{
	{Name: "eventprime", Extract: extractEventPrime},
}

// extractEventPrime (WordPress EventPrime): the event ID is data-event_id on
// #ep_event_ical_export, the export is <page>?event=<ID>&download=ical, the
// type label is the text of #ep_single_event_event_type.
func extractEventPrime(doc *html.Node, page *url.URL) (string, string, bool) {
	var eventID, label string
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			switch htmlAttr(n, "id") {
			case "ep_event_ical_export":
				if v := htmlAttr(n, "data-event_id"); v != "" {
					eventID = v
				}
			case "ep_single_event_event_type":
				label = strings.Join(strings.Fields(htmlText(n)), " ")
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	if eventID == "" || strings.ContainsAny(eventID, "&?#/ ") {
		return "", "", false
	}
	u := *page
	q := u.Query()
	q.Set("event", eventID)
	q.Set("download", "ical")
	u.RawQuery = q.Encode()
	u.Fragment = ""
	return u.String(), label, true
}

func htmlAttr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func htmlText(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return b.String()
}

// sitemapCacheEntry is what a page delivered at its lastmod.
type sitemapCacheEntry struct {
	LastMod int64
	ICal    []byte
	Label   string
}

// sitemapCache keeps each page's iCal and label between runs, keyed by source
// and page URL; a page is fetched again only when its lastmod moves.
var sitemapCache sync.Map // "srcID|pageURL" → sitemapCacheEntry

func sitemapCacheKey(srcID int, page string) string { return fmt.Sprintf("%d|%s", srcID, page) }

// sitemapCrawl is one run's result.
type sitemapCrawl struct {
	Entries []icalImportEntry
	// Incomplete names why not every event page was read (page failed, cap
	// reached, robots.txt): the missing-event check must not run.
	Incomplete []string
	// Notes are for last_result: pages without or with an unmapped type label.
	Notes           []string
	Fetched, Cached int
}

// sitemapGet GETs u through safeClient with the size cap.
func sitemapGet(ctx context.Context, u string) ([]byte, error) {
	resp, err := getWithRetry(ctx, safeClient, u, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("remote returned %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxFeedBodySize))
}

// crawlSitemapICal reads src's sitemap and its event pages.
func crawlSitemapICal(ctx context.Context, src FetchSource, rep *icalParseReport) (sitemapCrawl, error) {
	var run sitemapCrawl
	if !validSitemapPath(src.SitemapPath) {
		return run, errors.New(errSitemapPathRequired)
	}
	base, err := url.Parse(src.URL)
	if err != nil || base.Host == "" {
		return run, fmt.Errorf("sitemap URL: %q", src.URL)
	}
	body, err := sitemapGet(ctx, src.URL)
	if err != nil {
		return run, fmt.Errorf("fetch sitemap: %w", err)
	}
	pages, children, err := parseSitemap(body)
	if err != nil {
		return run, err
	}
	// A sitemap index: one level, same host only.
	for _, child := range children {
		if !sameHostUnder(child, base, "/") {
			continue
		}
		b, err := sitemapGet(ctx, child)
		if err != nil {
			run.Incomplete = append(run.Incomplete, fmt.Sprintf("sitemap %s: %v", child, err))
			continue
		}
		p, _, err := parseSitemap(b)
		if err != nil {
			run.Incomplete = append(run.Incomplete, fmt.Sprintf("sitemap %s: %v", child, err))
			continue
		}
		pages = append(pages, p...)
	}

	seen := map[string]bool{}
	var noLabel, unmapped []string
	for _, p := range pages {
		if seen[p.Loc] || !sameHostUnder(p.Loc, base, src.SitemapPath) {
			continue
		}
		seen[p.Loc] = true

		key := sitemapCacheKey(src.ID, p.Loc)
		var entry sitemapCacheEntry
		if v, ok := sitemapCache.Load(key); ok && p.LastMod > 0 && v.(sitemapCacheEntry).LastMod == p.LastMod {
			entry = v.(sitemapCacheEntry)
			run.Cached++
		} else {
			if run.Fetched >= sitemapMaxPages {
				run.Incomplete = append(run.Incomplete, fmt.Sprintf("page cap of %d reached", sitemapMaxPages))
				break
			}
			if rule := robotsDisallowRule(ctx, p.Loc); rule != "" {
				run.Incomplete = append(run.Incomplete, fmt.Sprintf("%s: robots.txt (%s)", p.Loc, rule))
				continue
			}
			if run.Fetched > 0 && sitemapPagePause > 0 {
				select {
				case <-ctx.Done():
					return run, ctx.Err()
				case <-time.After(sitemapPagePause):
				}
			}
			run.Fetched++
			entry, err = fetchSitemapEventPage(ctx, p)
			if err != nil {
				run.Incomplete = append(run.Incomplete, fmt.Sprintf("%s: %v", p.Loc, err))
				logging.Warnf("sitemap-ical: source_id=%d page %s: %v", src.ID, p.Loc, err)
				continue
			}
			if p.LastMod > 0 {
				sitemapCache.Store(key, entry)
			}
		}

		entries, err := parseICalBody(entry.ICal, src, rep)
		if err != nil {
			run.Incomplete = append(run.Incomplete, fmt.Sprintf("%s: %v", p.Loc, err))
			continue
		}
		switch {
		case entry.Label == "":
			noLabel = append(noLabel, p.Loc)
		case len(resolveFeedTags([]string{entry.Label})) == 0:
			unmapped = append(unmapped, entry.Label)
		}
		for i := range entries {
			if entry.Label != "" {
				entries[i].req.Tags = mergeTags([]string{entry.Label}, entries[i].req.Tags)
			}
			if p.LastMod > 0 {
				entries[i].req.SourceLastModified = p.LastMod
			}
		}
		run.Entries = append(run.Entries, entries...)
	}
	if len(noLabel) > 0 {
		run.Notes = append(run.Notes, fmt.Sprintf("no event type on %d pages (%s)", len(noLabel), strings.Join(noLabel, ", ")))
	}
	if len(unmapped) > 0 {
		run.Notes = append(run.Notes, "event type without category alias: "+strings.Join(dedupStrings(unmapped), ", "))
	}
	return run, nil
}

// fetchSitemapEventPage reads one event page and its iCal export.
func fetchSitemapEventPage(ctx context.Context, p sitemapPage) (sitemapCacheEntry, error) {
	pageURL, err := url.Parse(p.Loc)
	if err != nil {
		return sitemapCacheEntry{}, err
	}
	body, err := sitemapGet(ctx, p.Loc)
	if err != nil {
		return sitemapCacheEntry{}, err
	}
	doc, err := html.Parse(strings.NewReader(string(body)))
	if err != nil {
		return sitemapCacheEntry{}, fmt.Errorf("parse page: %w", err)
	}
	for _, ex := range icalPageExtractors {
		icalURL, label, ok := ex.Extract(doc, pageURL)
		if !ok {
			continue
		}
		ics, err := sitemapGet(ctx, icalURL)
		if err != nil {
			return sitemapCacheEntry{}, fmt.Errorf("iCal export: %w", err)
		}
		return sitemapCacheEntry{LastMod: p.LastMod, ICal: ics, Label: label}, nil
	}
	return sitemapCacheEntry{}, errors.New("no iCal export found on the page")
}

func dedupStrings(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// importFromSitemapICal imports every event page's iCal through the shared
// path (importICalEntries): organizer org, images after commit.
func importFromSitemapICal(ctx context.Context, src FetchSource) ([]Event, ImportCounts, error) {
	rep := &icalParseReport{}
	run, err := crawlSitemapICal(ctx, src, rep)
	if err != nil {
		return nil, ImportCounts{}, err
	}
	evs, counts, err := importICalEntries(ctx, src, run.Entries)
	rep.fold(&counts)
	if len(run.Incomplete) > 0 {
		counts.Incomplete = strings.Join(run.Incomplete, "; ")
	}
	for _, n := range run.Notes {
		addRunNote(src.ID, n)
	}
	logging.Infof("sitemap-ical: source_id=%d pages fetched=%d cached=%d entries=%d incomplete=%d", src.ID, run.Fetched, run.Cached, len(run.Entries), len(run.Incomplete))
	return evs, counts, err
}

// previewSitemapICal is the preview's read-only crawl.
func previewSitemapICal(ctx context.Context, src FetchSource, rep *icalParseReport) ([]EventCreateRequest, error) {
	run, err := crawlSitemapICal(ctx, src, rep)
	if err != nil {
		return nil, err
	}
	reqs := make([]EventCreateRequest, 0, len(run.Entries))
	for _, e := range run.Entries {
		reqs = append(reqs, e.req)
	}
	return reqs, nil
}
