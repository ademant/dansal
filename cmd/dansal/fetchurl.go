package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/ademant/dansal/internal/logging"

	"github.com/ademant/dansal/internal/netutil"
)

type uaTransport struct{ rt http.RoundTripper }

func (t uaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get("User-Agent") == "" {
		req = req.Clone(req.Context())
		req.Header.Set("User-Agent", "dansal/1.0 (calendar feed importer; +https://github.com/ademant/dansal)")
	}
	return t.rt.RoundTrip(req)
}

// safeClient is used for user-supplied URLs; it blocks requests to
// non-public addresses to prevent SSRF (netutil.IsPublicAddr).
var safeClient = &http.Client{
	Timeout:   30 * time.Second,
	Transport: uaTransport{rt: &http.Transport{DialContext: netutil.SafeDialContext}},
}

// fetchTypeHeaders returns the fixed request headers a fetch type needs to
// get the right representation back from a content-negotiated server — e.g.
// a "jcal" source must ask for jCal explicitly (#1377), since without an
// Accept header a source that also serves other formats (a dansal instance's
// own /api/v1/events, for one) answers with its default representation
// instead. Static, admin-chosen-type-derived values only — dansal never
// stores feed credentials, so this must never grow into a place to stash an
// arbitrary or interpolated header.
func fetchTypeHeaders(fetchType string) map[string]string {
	if fetchType == "jcal" {
		return map[string]string{"Accept": "application/calendar+json"}
	}
	return nil
}

// getWithRetry performs a GET request via client, retrying on HTTP 429 with
// exponential backoff (1s, 2s, 4s, 8s). A Retry-After header, if present and
// between 1–300 seconds, overrides the computed delay. At most 5 attempts are
// made; the final 429 response is returned as-is so callers can log the status.
// headers (typically from fetchTypeHeaders) are set on every attempt; nil is fine.
func getWithRetry(ctx context.Context, client *http.Client, rawURL string, headers map[string]string) (*http.Response, error) {
	delays := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}
	retriedTransient := false
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, err
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		// #2395: one retry for a timeout, a refused/reset connection or a
		// 502/503/504, after a short pause; never for other 4xx/5xx.
		if !retriedTransient && ctx.Err() == nil && (transientFetchError(err) || (err == nil && transientStatus(resp.StatusCode))) {
			retriedTransient = true
			what := "error"
			if err != nil {
				what = err.Error()
			} else {
				what = resp.Status
				resp.Body.Close()
			}
			logging.Infof("fetch: %s from %s, retrying once in %s", what, rawURL, transientRetryPause)
			select {
			case <-time.After(transientRetryPause):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			attempt--
			continue
		}
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusTooManyRequests || attempt >= len(delays) {
			return resp, nil
		}
		delay := delays[attempt]
		if ra := resp.Header.Get("Retry-After"); ra != "" {
			if secs, err := strconv.Atoi(ra); err == nil && secs >= 1 && secs <= 300 {
				delay = time.Duration(secs) * time.Second
			}
		}
		resp.Body.Close()
		logging.Warnf("fetch: 429 from %s, retrying in %s (attempt %d)", rawURL, delay, attempt+1)
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// importFromSource dispatches to the correct importer based on src.Type.
func importFromSource(ctx context.Context, src FetchSource) ([]Event, ImportCounts, error) {
	events, counts, err := importFromSourceDispatch(ctx, src)
	// #2395: 304 = a successful run with nothing to do. No events were
	// delivered, which doesn't mean they are gone: no missing check.
	if errors.Is(err, errNotModified) {
		notModifiedRuns.Store(src.ID, true)
		db.Exec("UPDATE fetch_sources SET last_fetched_at = ? WHERE id = ?", time.Now().UTC().Unix(), src.ID)
		return nil, ImportCounts{}, nil
	}
	noteReviewRun(src, counts)
	if err == nil {
		commitFeedValidators(src.ID)
		reconcileMissing(src, events, counts) // #2028
	} else {
		dropFeedValidators(src.ID)
	}
	return events, counts, err
}

// importFromSourceDispatch validates the source URL, applies robots.txt and
// hands the source to its type's importer.
func importFromSourceDispatch(ctx context.Context, src FetchSource) ([]Event, ImportCounts, error) {
	// Defense-in-depth: re-validate scheme even though the URL was validated at
	// storage time, guarding against any future path that bypasses the handler check.
	if u, err := url.Parse(src.URL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, ImportCounts{}, fmt.Errorf("fetch URL must use http or https: %q", src.URL)
	}
	if skipScheduledFetch(src) {
		return nil, ImportCounts{}, errActivityPubPushOnly // #2024
	}
	// robots.txt (#1484, #1545). A feed robots.txt disallows is refused unless
	// someone has recorded an acknowledgement; an acknowledged feed is fetched
	// on manual action only (fetch-all skips it before it gets here). The
	// Crawl-delay spacing applies to every fetch. Only the importer's dispatch
	// point is gated, not fetchFeedBody, so the suggest-a-feed preview and the
	// single-event recheck stay exempt (see checkRobots' doc comment).
	if rule := robotsDisallowRule(ctx, src.URL); rule != "" && src.RobotsAckAt == "" {
		return nil, ImportCounts{}, fmt.Errorf("%w: %s", errRobotsNotAcknowledged, rule)
	}
	if allowed, reason := checkCrawlDelay(ctx, src.URL); !allowed {
		return nil, ImportCounts{}, fmt.Errorf("%s", reason)
	}
	noteRobotsFetchAttempt(src.URL)
	switch src.Type {
	case "json":
		return importFromJSONSource(ctx, src)
	case "folkdance-json":
		return importFromFolkdanceJSON(ctx, src)
	case "gancio-json":
		return importFromGancioJSON(ctx, src)
	case "rss":
		return importFromRSSSource(ctx, src)
	case "kufer":
		return importFromKuferSource(ctx, src)
	case "jcal":
		return importFromJcalSource(ctx, src)
	case "jsonld":
		return importFromJSONLDSource(ctx, src)
	case fetchTypeSitemapICal:
		return importFromSitemapICal(ctx, src)
	default:
		return importFromICalSource(ctx, src)
	}
}

// maxFeedBodySize caps how much of a remote feed fetchFeedBody reads into
// memory. The old per-parser 10 MiB LimitReader silently truncated larger
// bodies mid-event, so the fetch stage now reads the whole body up to a
// generous shared limit and each parser decides how much of it to consume
// (see #1006).
const maxFeedBodySize = 64 << 20

// fetchFeedBody fetches src.URL and returns the body bytes, handling the
// shared status-code check and the overall size cap. A stored source (ID > 0)
// asks conditionally (#2395): 304 returns errNotModified; new validators are
// kept pending until the run succeeds (commitFeedValidators).
func fetchFeedBody(ctx context.Context, src FetchSource) ([]byte, error) {
	headers := fetchTypeHeaders(src.Type)
	if src.ID > 0 {
		headers = withConditionalHeaders(headers, src.ID)
	}
	for attempt := 0; ; attempt++ {
		resp, err := getWithRetry(ctx, safeClient, src.URL, headers)
		if err != nil {
			return nil, fmt.Errorf("fetch: %w", err)
		}
		if resp.StatusCode == http.StatusNotModified && src.ID > 0 {
			resp.Body.Close()
			return nil, errNotModified
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			resp.Body.Close()
			return nil, fmt.Errorf("remote returned %d", resp.StatusCode)
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxFeedBodySize))
		resp.Body.Close()
		if err != nil {
			// A body cut off mid-transfer: one more try (#2395).
			if attempt == 0 && ctx.Err() == nil && transientFetchError(err) {
				logging.Infof("fetch: body of %s cut off (%v), retrying once", src.URL, err)
				continue
			}
			return nil, fmt.Errorf("read body: %w", err)
		}
		if src.ID > 0 {
			noteFeedValidators(src.ID, resp.Header.Get("ETag"), resp.Header.Get("Last-Modified"))
		}
		return body, nil
	}
}
