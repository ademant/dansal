package main

import (
	"database/sql"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

// /fediverse (#2031): the servers dansal federates with, from web.db's
// remote_instances. dansal-web fills the table (discovery, NodeInfo,
// delivery outcomes) and enforces blocks; this page only reads it and sets
// blocked / queues a NodeInfo refresh.

type fediInstance struct {
	Host             string
	Software         string
	Version          string
	Title            string
	UsersTotal       int
	FirstSeen        int64
	LastSeen         int64
	DeliveryOK       int64
	DeliveryErrAt    int64
	DeliveryErr      string
	NodeInfoErr      string
	NodeInfoAt       int64
	Blocked          bool
	BlockedReason    string
	Followers        int // org + relay followers
	TagFollowers     int
	Follows          int
	RecentFailures   int // non-2xx deliveries in the last 7 days
	RecentDeliveries int
}

// HasErrors: the last delivery failed, or NodeInfo failed.
func (i fediInstance) HasErrors() bool {
	return i.DeliveryErrAt > i.DeliveryOK || i.NodeInfoErr != "" || i.RecentFailures > 0
}

// loadFediInstances reads the directory and joins the counts per host.
func loadFediInstances(db *sql.DB, now time.Time) ([]fediInstance, error) {
	rows, err := db.Query(`SELECT host, software, version, title, users_total, first_seen_at, last_seen_at,
		last_delivery_ok_at, last_delivery_error_at, last_delivery_error, nodeinfo_error, nodeinfo_fetched_at, blocked, blocked_reason
		FROM remote_instances`)
	if err != nil {
		return nil, err
	}
	byHost := map[string]*fediInstance{}
	var list []*fediInstance
	for rows.Next() {
		var i fediInstance
		if err := rows.Scan(&i.Host, &i.Software, &i.Version, &i.Title, &i.UsersTotal, &i.FirstSeen, &i.LastSeen,
			&i.DeliveryOK, &i.DeliveryErrAt, &i.DeliveryErr, &i.NodeInfoErr, &i.NodeInfoAt, &i.Blocked, &i.BlockedReason); err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, &i)
		byHost[i.Host] = &i
	}
	rows.Close()

	count := func(query string, add func(i *fediInstance, n int)) {
		r, err := db.Query(query)
		if err != nil {
			logging.Warnf("fediverse page: %v", err)
			return
		}
		defer r.Close()
		for r.Next() {
			var u string
			var n int
			if r.Scan(&u, &n) == nil {
				if i := byHost[urlHost(u)]; i != nil {
					add(i, n)
				}
			}
		}
	}
	count("SELECT actor_uri, 1 FROM followers", func(i *fediInstance, n int) { i.Followers += n })
	count("SELECT actor_uri, 1 FROM tag_followers", func(i *fediInstance, n int) { i.TagFollowers += n })
	count("SELECT followee_ap_id, 1 FROM follows", func(i *fediInstance, n int) { i.Follows += n })

	// delivery_stats is keyed by host already.
	since := now.AddDate(0, 0, -7).Format(time.DateOnly)
	if r, err := db.Query(`SELECT host, outcome, SUM(count) FROM delivery_stats WHERE day >= ? GROUP BY host, outcome`, since); err == nil {
		for r.Next() {
			var host, outcome string
			var n int
			if r.Scan(&host, &outcome, &n) == nil {
				if i := byHost[host]; i != nil {
					i.RecentDeliveries += n
					if outcome != "2xx" {
						i.RecentFailures += n
					}
				}
			}
		}
		r.Close()
	}
	out := make([]fediInstance, len(list))
	for k, i := range list {
		out[k] = *i
	}
	return out, nil
}

func urlHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	h := strings.ToLower(u.Hostname())
	if p := u.Port(); p != "" && p != "443" {
		h += ":" + p
	}
	return h
}

// filterSortInstances applies the page's query: software, errors=1,
// blocked=1, q (host substring) and sort (host, software, seen, errors,
// followers).
func filterSortInstances(all []fediInstance, q url.Values) []fediInstance {
	var out []fediInstance
	sw := strings.ToLower(q.Get("software"))
	needle := strings.ToLower(strings.TrimSpace(q.Get("q")))
	for _, i := range all {
		switch {
		case sw != "" && i.Software != sw:
		case q.Get("errors") == "1" && !i.HasErrors():
		case q.Get("blocked") == "1" && !i.Blocked:
		case needle != "" && !strings.Contains(i.Host, needle) && !strings.Contains(strings.ToLower(i.Title), needle):
		default:
			out = append(out, i)
		}
	}
	less := map[string]func(a, b fediInstance) bool{
		"host":      func(a, b fediInstance) bool { return a.Host < b.Host },
		"software":  func(a, b fediInstance) bool { return a.Software+a.Host < b.Software+b.Host },
		"seen":      func(a, b fediInstance) bool { return a.LastSeen > b.LastSeen },
		"errors":    func(a, b fediInstance) bool { return a.RecentFailures > b.RecentFailures },
		"followers": func(a, b fediInstance) bool { return a.Followers+a.TagFollowers > b.Followers+b.TagFollowers },
	}[q.Get("sort")]
	if less == nil {
		less = func(a, b fediInstance) bool {
			return a.Followers+a.TagFollowers+a.Follows > b.Followers+b.TagFollowers+b.Follows
		}
	}
	sort.SliceStable(out, func(x, y int) bool { return less(out[x], out[y]) })
	return out
}

func fediversePageHandler(cfg *Config, tmpls *Templates, db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data := map[string]any{"Flash": r.URL.Query().Get("flash"), "Query": r.URL.Query()}
		if db == nil {
			data["NoDB"] = true
		} else if all, err := loadFediInstances(db, time.Now()); err != nil {
			data["Error"] = err.Error()
		} else {
			software := map[string]bool{}
			blocked := 0
			for _, i := range all {
				if i.Software != "" {
					software[i.Software] = true
				}
				if i.Blocked {
					blocked++
				}
			}
			var sws []string
			for s := range software {
				sws = append(sws, s)
			}
			sort.Strings(sws)
			data["Instances"] = filterSortInstances(all, r.URL.Query())
			data["Total"] = len(all)
			data["BlockedCount"] = blocked
			data["SoftwareList"] = sws
		}
		renderTemplate(w, tmpls.fediverse, tmplData(r, cfg, "Fediverse servers", data))
	}
}

// fediverseActionHandler: refresh (queue a NodeInfo lookup), block, unblock.
func fediverseActionHandler(db *sql.DB, action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		host := strings.ToLower(r.PathValue("host"))
		back := "/fediverse"
		if db == nil || host == "" {
			http.Redirect(w, r, back, http.StatusSeeOther)
			return
		}
		var res sql.Result
		var err error
		var msg string
		switch action {
		case "refresh":
			// dansal-web's refresh loop picks it up within ten minutes.
			res, err = db.Exec("UPDATE remote_instances SET nodeinfo_fetched_at = 0, nodeinfo_error = '' WHERE host = ?", host)
			msg = "NodeInfo refresh queued for " + host
		case "block":
			reason := strings.TrimSpace(r.FormValue("reason"))
			if len(reason) > 300 {
				reason = reason[:300]
			}
			res, err = db.Exec("UPDATE remote_instances SET blocked = 1, blocked_reason = ? WHERE host = ?", reason, host)
			msg = host + " blocked (takes effect within 30 s)"
		case "unblock":
			res, err = db.Exec("UPDATE remote_instances SET blocked = 0, blocked_reason = '' WHERE host = ?", host)
			msg = host + " unblocked"
		}
		if err == nil {
			if n, _ := res.RowsAffected(); n == 0 {
				msg = "unknown host " + host
			} else {
				logging.Infof("webmin-audit: fediverse %s host=%s", action, host)
			}
		} else {
			msg = "error: " + err.Error()
		}
		http.Redirect(w, r, back+"?flash="+url.QueryEscape(msg), http.StatusSeeOther)
	}
}
