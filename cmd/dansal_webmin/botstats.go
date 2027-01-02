package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"sort"
	"time"

	"github.com/ademant/dansal/internal/logging"
	"github.com/ademant/dansal/internal/sqlitedb"
)

// botCat defines the stacking order (bottom → top) and colours for the traffic chart.
type botCat struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Color string `json:"color"`
}

var botCategoryList = []botCat{
	{"browser", "Humans", "#4caf50"},
	{"activitypub", "ActivityPub", "#1e88e5"},
	{"http_library", "HTTP Library", "#00acc1"},
	{"search_engine", "Search Engine", "#3f51b5"},
	{"generic_bot", "Generic Bot", "#78909c"},
	{"uptime_monitor", "Uptime Monitor", "#8bc34a"},
	{"ai_crawler", "AI Crawler", "#9c27b0"},
	{"spam_scanner", "Spam Scanner", "#e91e63"},
	{"seo_scanner", "SEO Scanner", "#ff9800"},
	{"empty_ua", "Scanner/Attack", "#ef5350"},
}

var userRefList = []botCat{
	{"internal", "Within-site nav", "#4caf50"},
	{"search", "Search engines", "#1e88e5"},
	{"ai", "AI assistants", "#9c27b0"}, // #2110
	{"external", "External sites", "#ff9800"},
	{"direct", "Direct/bookmark", "#90a4ae"},
}

type botStatDay struct {
	Date          string
	TotalRequests int
	HumanCount    int
	BotCount      int
	InboxFailures int
	Categories    map[string]int
}

type userStatDay struct {
	Date           string
	TotalRequests  int
	DirectCount    int
	SearchCount    int
	ExternalCount  int
	InternalCount  int
	ClicksPerEntry float64
	ScannerSlip    int
	AICount        int // #2110; 0 for days before the column existed
}

// searchEngineTotal holds the aggregated referral count for one search engine.
type searchEngineTotal struct {
	Engine string
	Count  int
}

// fediStatDay holds one day's fediverse activity from fedi_stats_daily.
type fediStatDay struct {
	Date                   string
	FollowersGained        int
	EventsDeliveredCreates int
	EventsDeliveredUpdates int
	InboxTotal             int
	Inbox2xx               int
	Inbox4xx               int
	Inbox5xx               int
	ActorFetches           int
	WebfingerRequests      int
	NodeinfoRequests       int
	OutboxFetches          int
	FollowersFetches       int
	EventFetches           int
}

// fediSourceInstance is one remote fediverse instance with its aggregated
// request count (summed across the loaded date range).
type fediSourceInstance struct {
	Instance string
	Count    int
}

// fediLiveSnapshot holds data read live from web.db (always current).
type fediLiveSnapshot struct {
	TotalFollowers          int
	PendingDeliveryFailures int
	FollowersByOrg          []fediOrgFollowers
	TopInstances            []fediSourceInstance // lifetime top, not just 30d

	// Reach by audience (#1950): followers of org actors, of the relay actor
	// (followers.org_id = 0) and of tags.
	OrgFollowers   int
	RelayFollowers int
	TagFollowers   int

	// Outbound deliveries over the last fediDeliveryDays (#1950), from
	// delivery_stats. Empty on a web.db that predates the table.
	DeliveryByType []fediDeliveryType
	FailingHosts   []fediFailingHost
}

// fediDeliveryDays is the window of the outbound delivery summary.
const fediDeliveryDays = 7

type fediDeliveryType struct {
	Type       string
	Attempts   int // POSTs, excluding gave-up
	OK         int // 2xx
	GaveUp     int
	SuccessPct int
}

type fediFailingHost struct {
	Host    string
	Outcome string // 3xx/4xx/5xx/timeout/error/gave-up
	Count   int
}

type fediOrgFollowers struct {
	OrgID int
	Count int
}

type BotStatsPageData struct {
	BotDays []botStatDay
	// BotDaysDesc mirrors BotDays newest-first, for the daily-summary table
	// (charts still read BotDays, which must stay oldest-first left-to-right).
	BotDaysDesc   []botStatDay
	UserDays      []userStatDay
	UserDayMap    map[string]*userStatDay
	BotChartJSON  string
	UserChartJSON string
	Latest        *botStatDay
	LatestUser    *userStatDay
	HasData       bool
	DBMissing     bool

	// Search engine referral breakdown (all-time sum from user_stats_referrers).
	SearchEngines    []searchEngineTotal
	TotalSearchCount int
	// AI assistant referrals (#2110, user_stats_referrers source "ai:…"),
	// counted since AISince (older days aren't reclassified).
	AIAssistants []searchEngineTotal
	TotalAICount int
	AISince      string

	// Fediverse
	FediDays []fediStatDay
	// FediDaysDesc mirrors FediDays newest-first, for the daily-summary table
	// (the chart still reads FediDays, which must stay oldest-first).
	FediDaysDesc     []fediStatDay
	FediTopInstances []fediSourceInstance // aggregated over loaded fedi days
	FediLive         *fediLiveSnapshot
	FediChartJSON    string // inbox success/fail + actor fetches stacked bar
	FediFollowChart  string // daily followers gained line/bar
	FediHasData      bool
}

// openReadonlyDB opens an SQLite database read-only with a busy timeout.
// immutable=1 is intentionally not used (see #996).
func openReadonlyDB(path string) (*sql.DB, error) {
	return sqlitedb.Open(path, sqlitedb.Options{ReadOnly: true})
}

func loadBotStatsDB(dbPath string) ([]botStatDay, []userStatDay, []searchEngineTotal, error) {
	db, err := openReadonlyDB(dbPath)
	if err != nil {
		return nil, nil, nil, err
	}
	defer db.Close()

	// --- bot meta ---
	rows, err := db.Query(`SELECT date, total_requests, human_count, bot_count, inbox_failures
		FROM bot_stats_meta ORDER BY date`)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()

	dayMap := map[string]*botStatDay{}
	var botDays []*botStatDay
	for rows.Next() {
		var d botStatDay
		rows.Scan(&d.Date, &d.TotalRequests, &d.HumanCount, &d.BotCount, &d.InboxFailures)
		d.Categories = map[string]int{}
		dayMap[d.Date] = &d
		botDays = append(botDays, &d)
	}

	// --- bot categories ---
	crows, err := db.Query(`SELECT date, category, count FROM bot_stats_daily ORDER BY date`)
	if err != nil {
		return nil, nil, nil, err
	}
	defer crows.Close()
	for crows.Next() {
		var date, cat string
		var count int
		crows.Scan(&date, &cat, &count)
		if r, ok := dayMap[date]; ok {
			r.Categories[cat] = count
		}
	}

	// --- user meta ---
	// ai_count came with #2110: older DBs don't have it until user-stats.py
	// next stores a day.
	aiCol := "0"
	var hasAI int
	db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('user_stats_meta') WHERE name='ai_count'`).Scan(&hasAI)
	if hasAI > 0 {
		aiCol = "ai_count"
	}
	urows, err := db.Query(`SELECT date, total_requests, direct_count, search_count,
		external_count, internal_count, clicks_per_entry, scanner_slipthrough, ` + aiCol + `
		FROM user_stats_meta ORDER BY date`)
	if err != nil {
		return nil, nil, nil, err
	}
	defer urows.Close()

	var userDays []userStatDay
	for urows.Next() {
		var d userStatDay
		urows.Scan(&d.Date, &d.TotalRequests, &d.DirectCount, &d.SearchCount,
			&d.ExternalCount, &d.InternalCount, &d.ClicksPerEntry, &d.ScannerSlip, &d.AICount)
		userDays = append(userDays, d)
	}

	// --- search engine breakdown (all-time sum; table may not exist yet) ---
	engines := referrerTotals(db, "search:")

	result := make([]botStatDay, len(botDays))
	for i, d := range botDays {
		result[i] = *d
	}
	return result, userDays, engines, nil
}

// referrerTotals sums user_stats_referrers over all days for the sources
// with prefix ("search:", "ai:"), largest first, prefix stripped. nil when
// the table doesn't exist yet.
func referrerTotals(db *sql.DB, prefix string) []searchEngineTotal {
	rows, err := db.Query(`
		SELECT SUBSTR(source, ?) AS name, SUM(count) AS total
		FROM user_stats_referrers
		WHERE source LIKE ? || '%'
		GROUP BY source
		ORDER BY total DESC`, len(prefix)+1, prefix)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []searchEngineTotal
	for rows.Next() {
		var e searchEngineTotal
		rows.Scan(&e.Engine, &e.Count)
		out = append(out, e)
	}
	return out
}

// loadAIAssistants is the AI assistant breakdown (#2110) and the first day
// with any AI assistant referral.
func loadAIAssistants(dbPath string) ([]searchEngineTotal, string) {
	db, err := openReadonlyDB(dbPath)
	if err != nil {
		return nil, ""
	}
	defer db.Close()
	var since sql.NullString
	db.QueryRow(`SELECT MIN(date) FROM user_stats_referrers WHERE source LIKE 'ai:%'`).Scan(&since)
	return referrerTotals(db, "ai:"), since.String
}

// loadFediStatsDB reads fediverse daily stats and per-instance request counts
// from the bot-stats DB, returning up to the last 60 days.
func loadFediStatsDB(dbPath string) ([]fediStatDay, []fediSourceInstance, error) {
	db, err := openReadonlyDB(dbPath)
	if err != nil {
		return nil, nil, err
	}
	defer db.Close()

	// The fedi stats tables don't exist on a fresh bot-stats DB — not an
	// error, just no data. Check the schema explicitly instead of parsing the
	// error text.
	var exists int
	if err := db.QueryRow(
		"SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='fedi_stats_daily'").Scan(&exists); err != nil {
		return nil, nil, err
	}
	if exists == 0 {
		return nil, nil, nil
	}

	rows, err := db.Query(`
		SELECT date,
		       followers_gained, events_delivered_creates, events_delivered_updates,
		       inbox_total, inbox_2xx, inbox_4xx, inbox_5xx,
		       actor_fetches, webfinger_requests, nodeinfo_requests,
		       outbox_fetches, followers_fetches, event_fetches
		FROM fedi_stats_daily
		ORDER BY date DESC LIMIT 60`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	var days []fediStatDay
	for rows.Next() {
		var d fediStatDay
		rows.Scan(&d.Date,
			&d.FollowersGained, &d.EventsDeliveredCreates, &d.EventsDeliveredUpdates,
			&d.InboxTotal, &d.Inbox2xx, &d.Inbox4xx, &d.Inbox5xx,
			&d.ActorFetches, &d.WebfingerRequests, &d.NodeinfoRequests,
			&d.OutboxFetches, &d.FollowersFetches, &d.EventFetches)
		days = append(days, d)
	}
	// Return oldest-first for chart rendering.
	for i, j := 0, len(days)-1; i < j; i, j = i+1, j-1 {
		days[i], days[j] = days[j], days[i]
	}

	// Aggregate instance counts across the loaded date range.
	instMap := map[string]int{}
	irows, err := db.Query(`
		SELECT instance, SUM(count) as total
		FROM fedi_source_instances
		WHERE date >= (SELECT MIN(date) FROM fedi_stats_daily)
		GROUP BY instance
		ORDER BY total DESC
		LIMIT 20`)
	if err == nil {
		defer irows.Close()
		for irows.Next() {
			var inst string
			var cnt int
			irows.Scan(&inst, &cnt)
			instMap[inst] = cnt
		}
	}
	var instances []fediSourceInstance
	for inst, cnt := range instMap {
		instances = append(instances, fediSourceInstance{Instance: inst, Count: cnt})
	}
	// Sort descending by count.
	sort.Slice(instances, func(i, j int) bool {
		return instances[i].Count > instances[j].Count
	})

	return days, instances, nil
}

// loadFediLive reads the current fediverse state directly from web.db.
func loadFediLive(webDBPath string) *fediLiveSnapshot {
	if webDBPath == "" {
		return nil
	}
	db, err := openReadonlyDB(webDBPath)
	if err != nil {
		logging.Errorf("fedi live: open web.db: %v", err)
		return nil
	}
	defer db.Close()

	snap := &fediLiveSnapshot{}

	// Total followers.
	if err := db.QueryRow("SELECT COUNT(*) FROM followers").Scan(&snap.TotalFollowers); err != nil {
		logging.Errorf("fedi live: count followers: %v", err)
	}

	// Pending delivery failures.
	if err := db.QueryRow("SELECT COUNT(*) FROM delivery_failures").Scan(&snap.PendingDeliveryFailures); err != nil {
		logging.Errorf("fedi live: count delivery failures: %v", err)
	}

	// Followers per org.
	orgRows, err := db.Query("SELECT org_id, COUNT(*) FROM followers GROUP BY org_id ORDER BY COUNT(*) DESC")
	if err != nil {
		logging.Errorf("fedi live: followers by org: %v", err)
	} else {
		defer orgRows.Close()
		for orgRows.Next() {
			var of fediOrgFollowers
			if err := orgRows.Scan(&of.OrgID, &of.Count); err != nil {
				logging.Errorf("fedi live: followers by org scan: %v", err)
				continue
			}
			snap.FollowersByOrg = append(snap.FollowersByOrg, of)
		}
	}

	// Top follower instances (lifetime, from followers.actor_uri).
	instRows, err := db.Query(`
		SELECT
			CASE
				WHEN instr(substr(actor_uri, instr(actor_uri,'://')+3), '/') > 0
				THEN substr(actor_uri, instr(actor_uri,'://')+3,
				            instr(substr(actor_uri, instr(actor_uri,'://')+3),'/')-1)
				ELSE substr(actor_uri, instr(actor_uri,'://')+3)
			END AS host,
			COUNT(*) as n
		FROM followers
		GROUP BY host
		ORDER BY n DESC
		LIMIT 15`)
	if err != nil {
		logging.Errorf("fedi live: top instances: %v", err)
	} else {
		defer instRows.Close()
		for instRows.Next() {
			var fi fediSourceInstance
			if err := instRows.Scan(&fi.Instance, &fi.Count); err != nil {
				logging.Errorf("fedi live: top instances scan: %v", err)
				continue
			}
			snap.TopInstances = append(snap.TopInstances, fi)
		}
	}

	loadFediDeliveries(db, snap)
	return snap
}

// loadFediDeliveries fills the audience counts and the outbound delivery
// summary (#1950). Query errors (e.g. an older web.db) are logged and leave
// the fields empty.
func loadFediDeliveries(db *sql.DB, snap *fediLiveSnapshot) {
	if err := db.QueryRow(`SELECT
			COALESCE(SUM(CASE WHEN org_id > 0 THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN org_id = 0 THEN 1 ELSE 0 END), 0)
		FROM followers`).Scan(&snap.OrgFollowers, &snap.RelayFollowers); err != nil {
		logging.Errorf("fedi live: followers by audience: %v", err)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM tag_followers").Scan(&snap.TagFollowers); err != nil {
		logging.Errorf("fedi live: count tag followers: %v", err)
	}

	since := time.Now().UTC().AddDate(0, 0, -(fediDeliveryDays - 1)).Format(time.DateOnly)
	rows, err := db.Query(`SELECT activity_type,
			SUM(CASE WHEN outcome <> 'gave-up' THEN count ELSE 0 END),
			SUM(CASE WHEN outcome = '2xx' THEN count ELSE 0 END),
			SUM(CASE WHEN outcome = 'gave-up' THEN count ELSE 0 END)
		FROM delivery_stats WHERE day >= ?
		GROUP BY activity_type ORDER BY 2 DESC`, since)
	if err != nil {
		logging.Errorf("fedi live: deliveries by type: %v", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var d fediDeliveryType
		if err := rows.Scan(&d.Type, &d.Attempts, &d.OK, &d.GaveUp); err != nil {
			logging.Errorf("fedi live: deliveries by type scan: %v", err)
			continue
		}
		if d.Attempts > 0 {
			d.SuccessPct = d.OK * 100 / d.Attempts
		}
		snap.DeliveryByType = append(snap.DeliveryByType, d)
	}

	hrows, err := db.Query(`SELECT host, outcome, SUM(count) AS n
		FROM delivery_stats WHERE day >= ? AND outcome <> '2xx'
		GROUP BY host, outcome ORDER BY n DESC LIMIT 15`, since)
	if err != nil {
		logging.Errorf("fedi live: failing hosts: %v", err)
		return
	}
	defer hrows.Close()
	for hrows.Next() {
		var h fediFailingHost
		if err := hrows.Scan(&h.Host, &h.Outcome, &h.Count); err != nil {
			logging.Errorf("fedi live: failing hosts scan: %v", err)
			continue
		}
		snap.FailingHosts = append(snap.FailingHosts, h)
	}
}

// chartDates truncates YYYY-MM-DD labels to MM-DD for compact chart axes.
func chartDates(dates []string) []string {
	out := make([]string, len(dates))
	for i, d := range dates {
		if len(d) >= 10 {
			out[i] = d[5:]
		}
	}
	return out
}

// buildChartJSON renders the shared chart payload: date labels, the category
// legend, and one stacked series per category.
func buildChartJSON(dates []string, cats []botCat, series map[string][]int) string {
	b, _ := json.Marshal(map[string]any{
		"dates":      chartDates(dates),
		"categories": cats,
		"series":     series,
	})
	return string(b)
}

// buildFediChartJSON builds a stacked-bar chart JSON for inbox activity
// (2xx success, 4xx rejection, 5xx error) plus actor fetches as a separate series.
func buildFediChartJSON(days []fediStatDay) string {
	cats := []botCat{
		{"inbox_2xx", "Inbox accepted", "#4caf50"},
		{"inbox_4xx", "Inbox rejected", "#ff9800"},
		{"inbox_5xx", "Inbox error", "#e53935"},
		{"actor_fetches", "Actor fetches", "#1e88e5"},
		{"webfinger", "WebFinger", "#00acc1"},
	}
	dates := make([]string, len(days))
	series := map[string][]int{}
	for _, c := range cats {
		series[c.Key] = make([]int, len(days))
	}
	for i, d := range days {
		dates[i] = d.Date
		series["inbox_2xx"][i] = d.Inbox2xx
		series["inbox_4xx"][i] = d.Inbox4xx
		series["inbox_5xx"][i] = d.Inbox5xx
		series["actor_fetches"][i] = d.ActorFetches
		series["webfinger"][i] = d.WebfingerRequests
	}
	return buildChartJSON(dates, cats, series)
}

// buildFediFollowChartJSON builds a simple bar chart of daily followers gained.
func buildFediFollowChartJSON(days []fediStatDay) string {
	cats := []botCat{
		{"gained", "New followers", "#4caf50"},
		{"delivers", "Events delivered", "#1e88e5"},
	}
	dates := make([]string, len(days))
	series := map[string][]int{
		"gained":   make([]int, len(days)),
		"delivers": make([]int, len(days)),
	}
	for i, d := range days {
		dates[i] = d.Date
		series["gained"][i] = d.FollowersGained
		series["delivers"][i] = d.EventsDeliveredCreates + d.EventsDeliveredUpdates
	}
	return buildChartJSON(dates, cats, series)
}

// reverseBotDays returns a newest-first copy of days, leaving the input
// (oldest-first, used by the chart) untouched.
func reverseBotDays(days []botStatDay) []botStatDay {
	out := make([]botStatDay, len(days))
	for i, d := range days {
		out[len(days)-1-i] = d
	}
	return out
}

// reverseFediDays returns a newest-first copy of days, leaving the input
// (oldest-first, used by the chart) untouched.
func reverseFediDays(days []fediStatDay) []fediStatDay {
	out := make([]fediStatDay, len(days))
	for i, d := range days {
		out[len(days)-1-i] = d
	}
	return out
}

func buildBotChartJSON(days []botStatDay) string {
	dates := make([]string, len(days))
	series := map[string][]int{}
	for _, c := range botCategoryList {
		series[c.Key] = make([]int, len(days))
	}
	for i, d := range days {
		dates[i] = d.Date
		for _, c := range botCategoryList {
			series[c.Key][i] = d.Categories[c.Key]
		}
	}
	return buildChartJSON(dates, botCategoryList, series)
}

func buildUserChartJSON(days []userStatDay) string {
	dates := make([]string, len(days))
	series := map[string][]int{
		"direct":   make([]int, len(days)),
		"search":   make([]int, len(days)),
		"ai":       make([]int, len(days)),
		"external": make([]int, len(days)),
		"internal": make([]int, len(days)),
	}
	for i, d := range days {
		dates[i] = d.Date
		series["direct"][i] = d.DirectCount
		series["search"][i] = d.SearchCount
		series["ai"][i] = d.AICount
		series["external"][i] = d.ExternalCount
		series["internal"][i] = d.InternalCount
	}
	return buildChartJSON(dates, userRefList, series)
}

func botStatsPageHandler(cfg *Config, tmpls *Templates) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data := BotStatsPageData{}

		if cfg.BotStatsDBPath == "" {
			data.DBMissing = true
		} else {
			botDays, userDays, engines, err := loadBotStatsDB(cfg.BotStatsDBPath)
			if err != nil {
				logging.Errorf("bot-stats db: %v", err)
				data.DBMissing = true
			} else {
				data.BotDays = botDays
				data.BotDaysDesc = reverseBotDays(botDays)
				data.UserDays = userDays
				data.HasData = len(botDays) > 0
				if data.HasData {
					latest := botDays[len(botDays)-1]
					data.Latest = &latest
					data.BotChartJSON = buildBotChartJSON(botDays)
				}
				if len(userDays) > 0 {
					latest := userDays[len(userDays)-1]
					data.LatestUser = &latest
					data.UserChartJSON = buildUserChartJSON(userDays)
					data.UserDayMap = make(map[string]*userStatDay, len(userDays))
					for i := range userDays {
						data.UserDayMap[userDays[i].Date] = &userDays[i]
					}
				}
				data.SearchEngines = engines
				for _, e := range engines {
					data.TotalSearchCount += e.Count
				}
				data.AIAssistants, data.AISince = loadAIAssistants(cfg.BotStatsDBPath)
				for _, e := range data.AIAssistants {
					data.TotalAICount += e.Count
				}

				// Fediverse historical data from the same bot-stats DB.
				fediDays, fediInst, fErr := loadFediStatsDB(cfg.BotStatsDBPath)
				if fErr != nil {
					logging.Errorf("fedi-stats db: %v", fErr)
				} else {
					data.FediDays = fediDays
					data.FediDaysDesc = reverseFediDays(fediDays)
					data.FediTopInstances = fediInst
					data.FediHasData = len(fediDays) > 0
					if data.FediHasData {
						data.FediChartJSON = buildFediChartJSON(fediDays)
						data.FediFollowChart = buildFediFollowChartJSON(fediDays)
					}
				}
			}
		}

		// Fediverse live snapshot — read from web.db regardless of bot-stats DB.
		data.FediLive = loadFediLive(cfg.WebDBPath)

		d := tmplData(r, cfg, "Bot & Traffic Stats", data)
		renderTemplate(w, tmpls.botStats, d)
	}
}
