package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"regexp"
	"sync"
	"time"

	ics "github.com/arran4/golang-ical"
)

// Watchlist calendar feed (#2029). A list with a server copy can get a feed
// token, separate from its key: calendar URLs end up in calendar services
// and logs, so the token only reads, and "new address" replaces it (the old
// one then 404s) without touching cross-device sync with the key. Only the
// token's hash is stored.
//
//	POST /watchlist/feed               form-guarded: uuid, key → {"token": "…"}
//	GET  /watchlist/feed/{token}.ics   text/calendar

var (
	// New feed addresses: like new keys, 5 per hour per IP.
	watchlistFeedCreateThrottle = newSubmissionThrottle(5, time.Hour)
	// Calendar apps poll; a limit per token and IP stops hammering.
	watchlistFeedReadThrottle = newSubmissionThrottle(30, time.Hour)

	watchlistFeedFileRe = regexp.MustCompile(`^([0-9a-f]{32})\.ics$`)
)

// watchlistFeedPastKeep: ended events stay in the feed this long.
const watchlistFeedPastKeep = 30 * 24 * time.Hour

// watchlistFeedCreateHandler issues a new feed token for the list matching
// uuid+key, replacing an earlier one.
func watchlistFeedCreateHandler(cfg *Config, db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ip := getClientIP(r)
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		w.Header().Set("Cache-Control", "no-store")
		switch guardFormSubmit(w, r, cfg, ip) {
		case formGuardOK:
		case formGuardHoneypot:
			fake, _ := newWatchlistKey()
			writeJSONResponse(w, http.StatusOK, map[string]string{"token": fake})
			return
		default:
			writeJSONError(w, r, http.StatusForbidden, "form expired; reload and try again")
			return
		}
		uuid, key := r.FormValue("uuid"), r.FormValue("key")
		if !watchlistUUIDRe.MatchString(uuid) || !watchlistKeyRe.MatchString(key) {
			writeJSONError(w, r, http.StatusNotFound, "no watchlist for this key")
			return
		}
		if watchlistFeedCreateThrottle.isBlocked(ip) {
			writeJSONError(w, r, http.StatusTooManyRequests, "too many new addresses; try again later")
			return
		}
		token, err := newWatchlistKey()
		if err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "internal error")
			return
		}
		ok, err := setWatchlistFeed(db, hashWatchlistToken(uuid), hashWatchlistToken(key), hashWatchlistToken(token))
		if err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "internal error")
			return
		}
		if !ok {
			writeJSONError(w, r, http.StatusNotFound, "no watchlist for this key")
			return
		}
		watchlistFeedCreateThrottle.record(ip)
		writeJSONResponse(w, http.StatusOK, map[string]string{"token": token})
	}
}

// watchlistFeedEvents loads the list's events: everything on the list that
// exists and is published (cancelled ones included), plus recently removed
// ids whose event has ended; nothing that ended over 30 days ago.
func watchlistFeedEvents(ctx context.Context, client *DansalClient, ids []int, recent []watchlistRecent, now time.Time) ([]Event, error) {
	type item struct {
		id      int
		removed bool
	}
	var items []item
	seen := map[int]bool{}
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			items = append(items, item{id, false})
		}
	}
	for _, r := range recent {
		if !seen[r.ID] && r.RemovedAt >= now.Add(-watchlistRecentKeep).Unix() {
			seen[r.ID] = true
			items = append(items, item{r.ID, true})
		}
	}
	events := make([]Event, len(items))
	errs := make([]error, len(items))
	sem := make(chan struct{}, watchlistLookupConcurrency)
	var wg sync.WaitGroup
	for i, it := range items {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			events[i], errs[i] = client.GetEvent(ctx, it.id)
		}()
	}
	wg.Wait()
	var out []Event
	for i, it := range items {
		switch {
		case errors.Is(errs[i], errNotFound), errors.Is(errs[i], errExpired):
			continue // deleted or unknown: drops out
		case errs[i] != nil:
			return nil, errs[i]
		}
		ev := events[i]
		if !ev.IsPublished || watchlistEventEnded(ev, now.Add(-watchlistFeedPastKeep)) {
			continue
		}
		if it.removed && !watchlistEventEnded(ev, now) {
			continue // taken off the list by hand, not because it ended
		}
		out = append(out, ev)
	}
	return out, nil
}

// watchlistFeedHandler serves the calendar for a feed token.
func watchlistFeedHandler(cfg *Config, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Robots-Tag", "noindex")
		m := watchlistFeedFileRe.FindStringSubmatch(r.PathValue("file"))
		if m == nil {
			http.NotFound(w, r)
			return
		}
		limitKey := getClientIP(r) + "|" + m[1]
		if watchlistFeedReadThrottle.isBlocked(limitKey) {
			http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
			return
		}
		watchlistFeedReadThrottle.record(limitKey)
		ids, recent, ok := loadWatchlistFeed(db, hashWatchlistToken(m[1]))
		if !ok {
			http.NotFound(w, r)
			return
		}
		events, err := watchlistFeedEvents(r.Context(), client, ids, recent, time.Now())
		if err != nil {
			logHTTPError(w, r, err, "could not load events", http.StatusBadGateway)
			return
		}
		if events == nil {
			events = []Event{}
		}
		notModified := feedCacheHeaders(w, r, events)
		// Private to the token holder: no shared caches.
		w.Header().Set("Cache-Control", "private, max-age=900")
		if notModified {
			return
		}
		strs := i18n.Strings(i18n.detectLang(r))
		cal := ics.NewCalendar()
		cal.SetMethod(ics.MethodPublish)
		var newest time.Time
		for _, e := range events {
			if t := feedEventChangedAt(e); t.After(newest) {
				newest = t
			}
		}
		feedSetCalendarMeta(cal, strs, newest)
		tz := client.InstanceLocation(r.Context()).String()
		feedSetCalendarScope(cal, cfg, strs, strs.T("wl_header_title"), tz, newest)
		b := newICalBuilder(r.Context(), cfg, client, strs)
		for _, e := range events {
			feedAddEventToCalendar(cal, b, e)
		}
		w.Header().Set("Content-Type", "text/calendar; charset=utf-8")
		w.Header().Set("Content-Disposition", `inline; filename="watchlist.ics"`)
		w.Write([]byte(cal.Serialize()))
	}
}
