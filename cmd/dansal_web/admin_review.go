package main

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Review inbox (#2369, artboard "Zu prüfen"): one page for everything that
// waits on an admin or organizer, one queue at a time. Lists come from the
// same API filters as the counts in the menu (GET /api/v1/dashboard/attention);
// every action posts to the existing admin routes with return= so they come
// back here (reviewReturn).

// reviewQueue is one queue of the inbox.
type reviewQueue struct {
	Key       string // ?q= value
	Label     string // i18n key of the name
	Desc      string // i18n key of the one-line description
	AdminOnly bool
	count     func(DashboardAttention) int
}

var reviewQueues = []reviewQueue{
	{"suggestions", "rv_q_suggestions", "rv_d_suggestions", false, func(a DashboardAttention) int { return a.Suggestions }},
	{"duplicates", "admin_filter_duplicates", "rv_d_duplicates", false, func(a DashboardAttention) int { return a.PossibleDuplicates }},
	{"imports", "rv_q_imports", "rv_d_imports", true, func(a DashboardAttention) int { return a.ImportReview }},
	{"unverified", "rv_q_unverified", "rv_d_unverified", false, func(a DashboardAttention) int { return a.SuggestionsUnverified }},
	{"no_location", "rv_q_no_location", "rv_d_no_location", false, func(a DashboardAttention) int { return a.NoLocation }},
	{"edits", "rv_q_edits", "rv_d_edits", false, func(a DashboardAttention) int { return a.PendingEdits }},
	{"registrations", "nav_admin_registrations", "rv_d_registrations", false, func(a DashboardAttention) int { return a.PendingRegistrations }},
	{"photos", "rimg_title", "rv_d_photos", true, func(a DashboardAttention) int { return a.RemoteImages }},
	{"feeds", "rv_q_feeds", "rv_d_feeds", true, func(a DashboardAttention) int { return a.FetchSuggestions }},
	{"bookings", "admin_bookings_title", "rv_d_bookings", false, func(a DashboardAttention) int { return a.BookingsWaiting }},
}

// ReviewQueueLink is a queue as the menu and the tab row show it.
type ReviewQueueLink struct {
	Key, Label string
	Count      int
	Current    bool
}

// reviewQueueLinks lists the queues the user can act on with their counts.
func reviewQueueLinks(a DashboardAttention, isAdmin bool, current string) []ReviewQueueLink {
	var out []ReviewQueueLink
	for _, q := range reviewQueues {
		if q.AdminOnly && !isAdmin {
			continue
		}
		out = append(out, ReviewQueueLink{Key: q.Key, Label: q.Label, Count: q.count(a), Current: q.Key == current})
	}
	return out
}

// reviewTotal sums the queues the user can act on (the "Admin N" badge).
func reviewTotal(a DashboardAttention, isAdmin bool) int {
	n := 0
	for _, l := range reviewQueueLinks(a, isAdmin, "") {
		n += l.Count
	}
	return n
}

// ReviewItem is one entry of an event queue.
type ReviewItem struct {
	Event    Event
	Past     bool // start date already over
	NoVenue  bool
	Rejected bool
}

// AdminReviewData feeds admin_review.html.
type AdminReviewData struct {
	Queues   []ReviewQueueLink
	Queue    reviewQueue
	Total    int
	Return   string // this page, for return= on every action form
	History  bool   // imports: showing the rejected ones; photos: the approved ones
	Items    []ReviewItem
	Photos   []RemoteImage
	Feeds    []PendingFetchSuggestion
	Regs     []PendingRegistration
	Bookings []WaitingBookings
	Err      bool
	IsAdmin  bool
}

func adminReviewHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if su.Role != "admin" && su.Role != "user" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		isAdmin := su.Role == "admin"
		att := dashAttention(r)
		q := r.URL.Query()
		key := q.Get("q")
		queue := reviewQueues[0]
		for _, rq := range reviewQueues {
			if rq.Key == key && (isAdmin || !rq.AdminOnly) {
				queue = rq
			}
		}
		history := q.Get("history") == "1" && (queue.Key == "imports" || queue.Key == "photos")
		ret := "/admin/review?q=" + queue.Key
		if history {
			ret += "&history=1"
		}
		data := AdminReviewData{
			Queues: reviewQueueLinks(att, isAdmin, queue.Key), Queue: queue, Total: reviewTotal(att, isAdmin),
			Return: ret, History: history, IsAdmin: isAdmin,
		}
		token := getSessionToken(r)
		ctx := r.Context()
		var err error
		switch queue.Key {
		case "photos":
			status := "pending"
			if history {
				status = "approved"
			}
			data.Photos, err = client.ListRemoteImages(ctx, status, token)
		case "feeds":
			var all []PendingFetchSuggestion
			all, err = client.ListFetchSuggestions(ctx, token)
			for _, s := range all {
				if s.Status == "" || s.Status == "pending" {
					data.Feeds = append(data.Feeds, s)
				}
			}
		case "registrations":
			data.Regs, err = client.ListPendingRegistrations(ctx, token)
		case "bookings":
			data.Bookings, err = client.ListWaitingBookings(ctx, token)
		default:
			data.Items, err = reviewEventItems(ctx, client, token, queue.Key, history)
		}
		data.Err = err != nil
		td := tmplData(r, cfg, i18n, i18n.T(r, "rv_title"), data)
		td.ReviewQueues = data.Queues // the menu marks the open queue
		renderTemplate(w, tmpls.adminReview, td)
	}
}

// reviewEventParams maps an event queue to its GET /api/v1/events filter.
func reviewEventParams(queue string, history bool) url.Values {
	p := url.Values{"include_past": {"true"}, "limit": {strconv.Itoa(apiListLimit)}}
	switch queue {
	case "suggestions", "unverified", "no_location":
		p.Set("review_queue", map[string]string{"suggestions": "suggestions", "unverified": "suggestions_unverified", "no_location": "no_location"}[queue])
	case "duplicates":
		p.Set("needs_duplicate_review", "true")
	case "imports":
		if history {
			p.Set("import_review", "rejected")
		} else {
			p.Set("import_review", "awaiting")
		}
	case "edits":
		p.Set("not_verified", "true")
	}
	return p
}

func reviewEventItems(ctx context.Context, client *DansalClient, token, queue string, history bool) ([]ReviewItem, error) {
	events, err := client.GetAdminEvents(ctx, token, reviewEventParams(queue, history))
	if err != nil {
		return nil, err
	}
	now := time.Now()
	var out []ReviewItem
	for _, e := range events {
		if queue == "edits" && e.PendingEditJSON == "" {
			continue // not_verified also returns unpublished events
		}
		it := ReviewItem{Event: e, NoVenue: e.Location == nil && e.AttendanceMode != "online", Rejected: e.ImportRejected}
		if t, ok := parseTime(e.StartTime); ok && t.Before(now) {
			it.Past = true
		}
		out = append(out, it)
	}
	return out, nil
}

// reviewReturn is where an admin action redirects: the inbox page the form
// came from (return=, only explicitly allowed /admin/review routes), else the action's own target.
func reviewReturn(r *http.Request, fallback string) string {
	p := strings.ReplaceAll(r.FormValue("return"), "\\", "/")
	u, err := url.Parse(p)
	if err != nil ||
		u.Scheme != "" ||
		u.Host != "" ||
		return fallback
	}


	allowedPaths := map[string]struct{}{
		"/admin/review": {},
		return fallback
	if _, ok := allowedPaths[u.Path]; !ok {
		return fallback
	}

	if u.RawQuery == "" {
		return u.Path
	}

	q := u.Query()
	clean := url.Values{}
	for _, key := range []string{"q", "history", "page"} {
		if vals, ok := q[key]; ok {
			for _, v := range vals {
				clean.Add(key, v)
			}
		}
	}
	if enc := clean.Encode(); enc != "" {
		return u.Path + "?" + enc
	}
	}

	// Allow only known query parameters used by the review inbox.
	in := u.Query()
	out := url.Values{}

	if q := strings.TrimSpace(in.Get("q")); q != "" {
		switch q {
		case "events", "edits", "bookings", "followers", "organizers":
			out.Set("q", q)
		default:
			return fallback
		}
	}
	if h := strings.TrimSpace(in.Get("history")); h != "" {
		if h == "1" || strings.EqualFold(h, "true") {
			out.Set("history", "1")
		} else {
			return fallback
		}
	}

	if enc := out.Encode(); enc != "" {
		return u.Path + "?" + enc
	}
	return u.Path
}

// WaitingBookings mirrors the API's GET /api/v1/bookings/waiting rows.
type WaitingBookings struct {
	EventID   int    `json:"event_id"`
	Title     string `json:"title"`
	StartTime string `json:"start_time"`
	Count     int    `json:"count"`
}

// ListWaitingBookings calls GET /api/v1/bookings/waiting (#2369).
func (c *DansalClient) ListWaitingBookings(ctx context.Context, token string) ([]WaitingBookings, error) {
	var out []WaitingBookings
	return out, c.do(ctx, http.MethodGet, "/api/v1/bookings/waiting", token, nil, &out)
}
