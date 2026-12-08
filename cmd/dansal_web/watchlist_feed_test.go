package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// wlFeedAPI fakes the API's single-event endpoint for the given events.
func wlFeedAPI(t *testing.T, events map[int]Event) *DansalClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var id int
		if _, err := fmt.Sscanf(r.URL.Path, "/api/v1/events/%d", &id); err == nil {
			if ev, ok := events[id]; ok {
				json.NewEncoder(w).Encode(ev)
				return
			}
			http.NotFound(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/v1/organizations") {
			w.Write([]byte("[]"))
			return
		}
		w.Write([]byte("{}"))
	}))
	t.Cleanup(srv.Close)
	return &DansalClient{BaseURL: srv.URL, HTTP: srv.Client()}
}

func TestWatchlistFeed(t *testing.T) {
	db, post := wlTestEnv(t)
	watchlistFeedCreateThrottle = newSubmissionThrottle(100, time.Hour)
	watchlistFeedReadThrottle = newSubmissionThrottle(100, time.Hour)
	cfg := &Config{Domain: "example.test", SiteName: "dansal"}
	now := time.Now().UTC()
	at := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }
	client := wlFeedAPI(t, map[int]Event{
		1: {ID: 1, Title: "Future bal", IsPublished: true, StartTime: at(48 * time.Hour), EndTime: at(51 * time.Hour)},
		2: {ID: 2, Title: "Cancelled bal", IsPublished: true, IsCancelled: true, StartTime: at(72 * time.Hour)},
		3: {ID: 3, Title: "Last week", IsPublished: true, StartTime: at(-7 * 24 * time.Hour), EndTime: at(-7*24*time.Hour + 3*time.Hour)},
		4: {ID: 4, Title: "Long ago", IsPublished: true, StartTime: at(-60 * 24 * time.Hour)},
		5: {ID: 5, Title: "Unstarred future", IsPublished: true, StartTime: at(96 * time.Hour)},
	})

	// A server copy with a key, then a feed for it.
	key := wlKeyFrom(t, post(wlForm(wlTestToken(t), wlUUID, "", "1,2,3,4,5,99")))
	createFeed := func(uuid, key string) *httptest.ResponseRecorder {
		form := url.Values{"_form_token": {wlTestToken(t)}, "dansal_phone2": {""}, "uuid": {uuid}, "key": {key}}
		req := httptest.NewRequest(http.MethodPost, "/watchlist/feed", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.RemoteAddr = wlTestIP + ":1234"
		rec := httptest.NewRecorder()
		watchlistFeedCreateHandler(cfg, db)(rec, req)
		return rec
	}
	tokenOf := func(rec *httptest.ResponseRecorder) string {
		var out map[string]string
		json.Unmarshal(rec.Body.Bytes(), &out)
		if !watchlistKeyRe.MatchString(out["token"]) {
			t.Fatalf("no token: %d %s", rec.Code, rec.Body)
		}
		return out["token"]
	}
	if rec := createFeed(wlOtherUID, key); rec.Code != http.StatusNotFound {
		t.Errorf("feed for another browser's key: %d", rec.Code)
	}
	tok := tokenOf(createFeed(wlUUID, key))
	if tok == key {
		t.Fatal("feed token equals the key")
	}
	get := func(token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/watchlist/feed/"+token+".ics?lang=en", nil)
		req.SetPathValue("file", token+".ics")
		req.RemoteAddr = wlTestIP + ":1234"
		rec := httptest.NewRecorder()
		watchlistFeedHandler(cfg, db, client, loadI18n(""))(rec, req)
		return rec
	}
	rec := get(tok)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "text/calendar") {
		t.Fatalf("feed: %d %s", rec.Code, rec.Header())
	}
	if rec.Header().Get("X-Robots-Tag") != "noindex" || !strings.HasPrefix(rec.Header().Get("Cache-Control"), "private") || rec.Header().Get("ETag") == "" {
		t.Errorf("headers: %v", rec.Header())
	}
	for _, want := range []string{"UID:event-1@", "UID:event-2@", "UID:event-3@", "UID:event-5@", "X-WR-CALNAME:dansal – Watchlist", "REFRESH-INTERVAL"} {
		if !strings.Contains(body, want) {
			t.Errorf("feed lacks %q", want)
		}
	}
	if !strings.Contains(feedVEventBlock(t, body, 2), "STATUS:CANCELLED") {
		t.Error("cancelled event not CANCELLED")
	}
	if strings.Contains(body, "UID:event-4@") || strings.Contains(body, "UID:event-99@") {
		t.Error("event over 30 days past, or unknown id, in the feed")
	}

	// An update (the auto-push) without 3 (ended, dropped by the page) and 5
	// (unstarred): 3 stays in the feed, 5 goes.
	if rec := post(wlForm(wlTestToken(t), wlUUID, key, "1,2")); rec.Code != http.StatusOK {
		t.Fatalf("update: %d %s", rec.Code, rec.Body)
	}
	body = get(tok).Body.String()
	if !strings.Contains(body, "UID:event-3@") || strings.Contains(body, "UID:event-5@") {
		t.Errorf("after update: ended kept=%v unstarred gone=%v", strings.Contains(body, "UID:event-3@"), !strings.Contains(body, "UID:event-5@"))
	}
	// Repeated updates don't hit the create limit.
	watchlistCreateThrottle = newSubmissionThrottle(1, time.Hour)
	for i := range 10 {
		if rec := post(wlForm(wlTestToken(t), wlUUID, key, "1,2")); rec.Code != http.StatusOK {
			t.Fatalf("update %d: %d", i, rec.Code)
		}
	}

	// New address: old token 404, new one works; unknown/garbage 404.
	tok2 := tokenOf(createFeed(wlUUID, key))
	if get(tok).Code != http.StatusNotFound || get(tok2).Code != http.StatusOK {
		t.Error("regenerate: old still works or new doesn't")
	}
	if get(strings.Repeat("0", 32)).Code != http.StatusNotFound || get("nothex").Code != http.StatusNotFound {
		t.Error("unknown token served")
	}
	// The key still syncs.
	if rec := wlLoad(db, key); rec.Code != http.StatusOK {
		t.Errorf("key load after feed regenerate: %d", rec.Code)
	}
}

func TestMergeRecentWatchlist(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	old := now.Add(-40 * 24 * time.Hour).Unix()
	got := mergeRecentWatchlist(`[1,2,3]`, fmt.Sprintf(`[{"id":7,"removed_at":%d},{"id":8,"removed_at":%d},{"id":2,"removed_at":%d}]`, old, now.Unix()-10, now.Unix()-10), `[2,3]`, now)
	var rs []watchlistRecent
	json.Unmarshal([]byte(got), &rs)
	ids := map[int]bool{}
	for _, r := range rs {
		ids[r.ID] = true
	}
	if !ids[1] || !ids[8] || ids[7] || ids[2] || len(rs) != 2 {
		t.Errorf("recent = %s", got)
	}
}

func TestRobotsDisallowsWatchlistFeed(t *testing.T) {
	if !strings.Contains(robotsDisallowBlock, "Disallow: /watchlist/feed/\n") {
		t.Error("robots.txt doesn't disallow /watchlist/feed/")
	}
}
