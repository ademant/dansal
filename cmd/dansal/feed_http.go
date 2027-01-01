package main

import (
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

// #2395: feed fetching — one retry for one-off errors, conditional requests,
// per-source interval, quieter robots.txt skips.

// transientRetryPause is the pause before the one retry; a var for tests.
var transientRetryPause = 3 * time.Second

// transientFetchError: a timeout, a refused or reset connection, or a body
// cut off mid-transfer. Not a blocked (SSRF) or malformed address.
func transientFetchError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// transientStatus: the gateway errors worth one more try.
func transientStatus(code int) bool {
	return code == http.StatusBadGateway || code == http.StatusServiceUnavailable || code == http.StatusGatewayTimeout
}

// errNotModified: the feed answered 304 to a conditional request.
var errNotModified = errors.New("not modified")

// notModifiedRuns tells recordFetchResult that a run ended with 304.
var notModifiedRuns sync.Map // source id → true

// pendingValidators holds a run's new ETag/Last-Modified until the run
// succeeded: stored before the import, a failed import would be answered
// 304 next time and never be repeated.
var pendingValidators sync.Map // source id → [2]string

// withConditionalHeaders adds If-None-Match / If-Modified-Since from the
// source's stored validators.
func withConditionalHeaders(h map[string]string, srcID int) map[string]string {
	var etag, lastMod string
	db.QueryRow("SELECT http_etag, http_last_modified FROM fetch_sources WHERE id = ?", srcID).Scan(&etag, &lastMod)
	if etag == "" && lastMod == "" {
		return h
	}
	out := maps.Clone(h)
	if out == nil {
		out = map[string]string{}
	}
	if etag != "" {
		out["If-None-Match"] = etag
	}
	if lastMod != "" {
		out["If-Modified-Since"] = lastMod
	}
	return out
}

func noteFeedValidators(srcID int, etag, lastMod string) {
	pendingValidators.Store(srcID, [2]string{etag, lastMod})
}

// commitFeedValidators stores the validators of a successful run (none
// sent = none stored, so a feed that stops sending them is asked in full).
func commitFeedValidators(srcID int) {
	v, ok := pendingValidators.LoadAndDelete(srcID)
	if !ok {
		return
	}
	p := v.([2]string)
	importWriteMu.Lock()
	db.Exec("UPDATE fetch_sources SET http_etag = ?, http_last_modified = ? WHERE id = ?", p[0], p[1], srcID)
	importWriteMu.Unlock()
}

func dropFeedValidators(srcID int) { pendingValidators.Delete(srcID) }

// fetchIntervalDue reports whether fetch-all should fetch a source now:
// its fetch_interval_hours (default 1) has passed since last_fetched_at.
// A few minutes of slack so an hourly timer doesn't skip every other run.
func fetchIntervalDue(intervalHours int, lastFetched, now int64) bool {
	if intervalHours <= 1 || lastFetched <= 0 {
		return true
	}
	const slack = 10 * 60
	return now-lastFetched >= int64(intervalHours)*3600-slack
}

// validFetchInterval: 1 hour to 1 week.
func validFetchInterval(h int) bool { return h >= 1 && h <= 168 }

const errFetchInterval = "fetch_interval_hours must be between 1 and 168"

// robotsSkipLogged remembers which sources fetch-all last saw refused by
// robots.txt, so the skip is logged when that changes and at debug level
// otherwise (#2395).
var (
	robotsSkipMu     sync.Mutex
	robotsSkipLogged = map[int]bool{}
)

// noteRobotsSkip logs a source's robots.txt state for fetch-all.
func noteRobotsSkip(srcID int, disallowed bool) {
	robotsSkipMu.Lock()
	was, seen := robotsSkipLogged[srcID]
	robotsSkipLogged[srcID] = disallowed
	robotsSkipMu.Unlock()
	switch {
	case disallowed && (!seen || !was):
		logging.Warnf("fetch-all: source_id=%d skipped: robots.txt disallows it (manual fetch only)", srcID)
	case disallowed:
		logging.Debugf("fetch-all: source_id=%d skipped: robots.txt disallows it", srcID)
	case seen && was:
		logging.Infof("fetch-all: source_id=%d: robots.txt allows it again", srcID)
	}
}

// hostOf is the host a source is fetched from (sources on one host run one
// after another).
func hostOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return rawURL
	}
	return strings.ToLower(u.Hostname())
}
