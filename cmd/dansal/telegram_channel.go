package main

// Telegram group announcements (#1944 instance group, #1945 per-org groups).
//
// One background loop (runTelegramChannels) reconciles the published,
// upcoming events against what was posted, per target chat:
//   - a new event gets a message;
//   - a changed event gets its message edited (silent, as edits are);
//   - a cancellation edits the message and posts one short notice as a reply,
//     so members notice;
//   - a deleted or unpublished event gets its message edited to a "removed"
//     note, an event moved to another org a "moved" note in the old org's
//     group (it is posted in the new one) — messages are never deleted.
//
// Living in the API rather than dansal_web's delivery poll, the loop sees every
// write path (UI, API clients, imports, approvals) and deletions, which the
// poll's upcoming-events list cannot show.
//
// telegram_channel_posts is both the record and the queue: work left over by
// the per-chat rate limit is simply found again on the next tick.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ademant/dansal/internal/bg"
	"github.com/ademant/dansal/internal/hashtags"
	"github.com/ademant/dansal/internal/logging"
)

const telegramChannelSchema = `
CREATE TABLE IF NOT EXISTS telegram_channel_targets (
	target_key TEXT PRIMARY KEY,  -- 'instance' or 'org:<id>'
	chat_id    TEXT NOT NULL,
	enabled_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS telegram_channel_posts (
	event_id     INTEGER NOT NULL,  -- no FK: a deleted event's message still gets its "removed" edit
	chat_id      TEXT NOT NULL,
	message_id   INTEGER NOT NULL DEFAULT 0,
	state        TEXT NOT NULL DEFAULT 'skipped',  -- skipped (existed before the chat was enabled), open, cancelled, closed, gone (message deleted in the group)
	content_hash TEXT NOT NULL DEFAULT '',
	title        TEXT NOT NULL DEFAULT '',
	start_time   INTEGER NOT NULL DEFAULT 0,
	posted_at    INTEGER,
	updated_at   INTEGER,
	PRIMARY KEY (event_id, chat_id)
);
CREATE INDEX IF NOT EXISTS idx_telegram_channel_posts_chat ON telegram_channel_posts(chat_id);
`

// ensureTelegramChannelSchema creates the two tables and the organizations
// columns; idempotent (migration 56 and its safety net, createTables).
func ensureTelegramChannelSchema(q interface {
	Exec(string, ...any) (sql.Result, error)
	QueryRow(string, ...any) *sql.Row
}) {
	if _, err := q.Exec(telegramChannelSchema); err != nil {
		logging.Errorf("telegram channel schema: %v", err)
	}
	for col, def := range map[string]string{
		"telegram_chat_id": "TEXT NOT NULL DEFAULT ''",
		"telegram_enabled": "INTEGER NOT NULL DEFAULT 0",
		"telegram_lang":    "TEXT NOT NULL DEFAULT ''",
	} {
		var n int
		q.QueryRow("SELECT COUNT(*) FROM pragma_table_info('organizations') WHERE name=?", col).Scan(&n)
		if n == 0 {
			q.Exec("ALTER TABLE organizations ADD COLUMN " + col + " " + def)
		}
	}
}

// tgChatIDRe: a numeric chat id (groups are negative, supergroups -100…) or
// a public @channelname.
var tgChatIDRe = regexp.MustCompile(`^(-?[0-9]{5,20}|@[A-Za-z][A-Za-z0-9_]{4,31})$`)

const (
	telegramTick          = time.Minute
	telegramChatSpacing   = 3 * time.Second // ≤ 20 messages a minute per group
	telegramPerChatPerRun = 15
	telegramErrorPause    = 5 * time.Minute
	telegramKeepDays      = 30 // rows of events that started longer ago are pruned
)

// tgSleep is time.Sleep; tests replace it.
var tgSleep = time.Sleep

// tgTarget is one chat events are announced in.
type tgTarget struct {
	Key    string // "instance" or "org:<id>"
	ChatID string
	Lang   string
	OrgID  int // 0 for the instance group
}

// telegramTargets lists the enabled chats: the instance group when
// configured, then every org with its own group.
func telegramTargets(q querier) []tgTarget {
	if conf().Server.TelegramBotToken == "" {
		return nil
	}
	var out []tgTarget
	s := conf().Server
	if s.TelegramChannelEnabled && s.TelegramChannelChatID != "" {
		out = append(out, tgTarget{Key: "instance", ChatID: s.TelegramChannelChatID, Lang: s.TelegramChannelLang})
	}
	rows, err := q.Query(`SELECT id, telegram_chat_id, telegram_lang FROM organizations
		WHERE telegram_enabled=1 AND telegram_chat_id<>'' ORDER BY id`)
	if err != nil {
		logging.Errorf("telegram targets: %v", err)
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var t tgTarget
		if rows.Scan(&t.OrgID, &t.ChatID, &t.Lang) == nil {
			t.Key = "org:" + strconv.Itoa(t.OrgID)
			if t.Lang == "" {
				t.Lang = s.TelegramChannelLang
			}
			out = append(out, t)
		}
	}
	return out
}

// syncTelegramTargets records when each target was enabled. A target seen
// for the first time, or whose chat changed, gets a "skipped" row for every
// event already published and upcoming: no backfill, only events published
// from now on are announced. A target no longer enabled loses its row, so
// enabling it again starts afresh.
func syncTelegramTargets(targets []tgTarget, now int64) {
	known := map[string]string{}
	if rows, err := db.Query("SELECT target_key, chat_id FROM telegram_channel_targets"); err == nil {
		for rows.Next() {
			var k, c string
			if rows.Scan(&k, &c) == nil {
				known[k] = c
			}
		}
		rows.Close()
	}
	active := map[string]bool{}
	for _, t := range targets {
		active[t.Key] = true
		if c, ok := known[t.Key]; ok && c == t.ChatID {
			continue
		}
		db.Exec(`INSERT INTO telegram_channel_targets(target_key, chat_id, enabled_at) VALUES(?,?,?)
			ON CONFLICT(target_key) DO UPDATE SET chat_id=excluded.chat_id, enabled_at=excluded.enabled_at`, t.Key, t.ChatID, now)
		seed := `INSERT OR IGNORE INTO telegram_channel_posts(event_id, chat_id, state, title, start_time)
			SELECT id, ?, 'skipped', title, start_time FROM events WHERE is_published=1 AND start_time > ?`
		args := []any{t.ChatID, now}
		if t.OrgID > 0 {
			seed += " AND organization_id=?"
			args = append(args, t.OrgID)
		}
		if _, err := db.Exec(seed, args...); err != nil {
			logging.Errorf("telegram: seed %s: %v", t.Key, err)
		}
		logging.Infof("telegram: %s enabled for chat %s; events published from now on are announced", t.Key, t.ChatID)
	}
	for k := range known {
		if !active[k] {
			db.Exec("DELETE FROM telegram_channel_targets WHERE target_key=?", k)
		}
	}
}

// tgEvent is what a message is built from.
type tgEvent struct {
	ID         int
	Title      string
	Start, End int64
	Cancelled  bool
	OrgID      int
	Venue      string
	Town       string
	Tags       []string
}

// tgEventSelect is the query behind tgEvent; callers append WHERE/ORDER BY.
const tgEventSelect = `
		SELECT e.id, e.title, e.start_time, e.end_time, COALESCE(e.is_cancelled,0), COALESCE(e.organization_id,0),
		       COALESCE(l.location,''), COALESCE(p.location,''), COALESCE(NULLIF(l.town,''), p.town, '')
		  FROM events e
		  LEFT JOIN locations l ON l.id = e.location_id
		  LEFT JOIN locations p ON p.id = l.parent_id`

func scanTgEvent(sc interface{ Scan(...any) error }) (tgEvent, error) {
	var e tgEvent
	var cancelled int
	var room, building string
	if err := sc.Scan(&e.ID, &e.Title, &e.Start, &e.End, &cancelled, &e.OrgID, &room, &building, &e.Town); err != nil {
		return e, err
	}
	e.Cancelled = cancelled != 0
	e.Venue = room
	if building != "" { // a room: "Building (Room)"
		e.Venue = building + " (" + room + ")"
	}
	return e, nil
}

// loadTelegramEvents returns the published events that have not started.
func loadTelegramEvents(now int64) ([]tgEvent, error) {
	rows, err := db.Query(tgEventSelect+`
		 WHERE e.is_published=1 AND e.start_time > ?
		 ORDER BY e.start_time, e.id`, now)
	if err != nil {
		return nil, err
	}
	var evs []tgEvent
	idx := map[int]int{}
	for rows.Next() {
		e, err := scanTgEvent(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		idx[e.ID] = len(evs)
		evs = append(evs, e)
	}
	rows.Close()
	tagRows, err := db.Query(`
		SELECT et.event_id, et.tag FROM event_tags et
		  JOIN events e ON e.id = et.event_id
		  LEFT JOIN tags t ON t.slug = et.tag
		 WHERE e.is_published=1 AND e.start_time > ?
		 ORDER BY COALESCE(t.sort_order, 9999), et.tag`, now)
	if err != nil {
		return nil, err
	}
	defer tagRows.Close()
	for tagRows.Next() {
		var id int
		var tag string
		if tagRows.Scan(&id, &tag) == nil {
			if i, ok := idx[id]; ok {
				evs[i].Tags = append(evs[i].Tags, tag)
			}
		}
	}
	return evs, nil
}

// loadPublishedTgEvent returns one published event (any start time) with its
// tags in vocabulary order, for the share text (#2002). sql.ErrNoRows when
// it doesn't exist or isn't published.
func loadPublishedTgEvent(id int) (tgEvent, error) {
	e, err := scanTgEvent(db.QueryRow(tgEventSelect+` WHERE e.id = ? AND e.is_published=1`, id))
	if err != nil {
		return e, err
	}
	rows, err := db.Query(`
		SELECT et.tag FROM event_tags et LEFT JOIN tags t ON t.slug = et.tag
		 WHERE et.event_id = ? ORDER BY COALESCE(t.sort_order, 9999), et.tag`, id)
	if err != nil {
		return e, err
	}
	defer rows.Close()
	for rows.Next() {
		var tag string
		if rows.Scan(&tag) == nil {
			e.Tags = append(e.Tags, tag)
		}
	}
	return e, rows.Err()
}

// loadExtraHashtags returns tags.hashtags (#1942) per slug.
func loadExtraHashtags() map[string][]string {
	out := map[string][]string{}
	rows, err := db.Query("SELECT slug, COALESCE(hashtags,'[]') FROM tags")
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var slug, raw string
		var hs []string
		if rows.Scan(&slug, &raw) == nil && json.Unmarshal([]byte(raw), &hs) == nil && len(hs) > 0 {
			out[slug] = hs
		}
	}
	return out
}

// ── message texts ─────────────────────────────────────────────────────────

func tgEventURL(id int) string {
	return strings.TrimRight(publicBaseURL(), "/") + "/events/" + strconv.Itoa(id)
}

// tgWhen formats an event's time span in the instance zone: one day
// "Sa 05.12.2026 20:00–23:00", overnight "… 20:00–02:00", several days
// "Fr 04.12.2026 – So 06.12.2026".
func tgWhen(lang string, start, end int64) string {
	days := strings.Fields(emailText(lang, "tg_weekdays"))
	day := func(t time.Time) string {
		if len(days) == 7 {
			return days[t.Weekday()] + " "
		}
		return ""
	}
	s := time.Unix(start, 0).In(instanceLoc())
	out := day(s) + s.Format("02.01.2006 15:04")
	if end <= start {
		return out
	}
	e := time.Unix(end, 0).In(instanceLoc())
	if e.Sub(s) > 24*time.Hour {
		return day(s) + s.Format("02.01.2006") + " – " + day(e) + e.Format("02.01.2006")
	}
	return out + "–" + e.Format("15:04")
}

// tgEventText is the HTML message for an event in lang (parse_mode HTML;
// everything from the database is escaped).
func tgEventText(e tgEvent, lang string, extra map[string][]string) string {
	return eventPostText(e, lang, extra, true)
}

// eventPostText builds the event announcement: HTML for the Telegram bot,
// or plain text to paste into any group or social network by hand (#2002,
// GET /api/v1/events/{id}/share-text). One builder, so both stay alike.
func eventPostText(e tgEvent, lang string, extra map[string][]string, asHTML bool) string {
	esc, bold, strike := func(s string) string { return s }, func(s string) string { return s }, func(s string) string { return s }
	if asHTML {
		esc = html.EscapeString
		bold = func(s string) string { return "<b>" + s + "</b>" }
		strike = func(s string) string { return "<s>" + s + "</s>" }
	}
	var b strings.Builder
	title := esc(e.Title)
	if e.Cancelled {
		fmt.Fprintf(&b, "❌ %s %s\n", bold(esc(emailText(lang, "tg_cancelled"))), strike(title))
	} else {
		fmt.Fprintf(&b, "%s\n", bold(title))
	}
	fmt.Fprintf(&b, "📅 %s\n", esc(tgWhen(lang, e.Start, e.End)))
	var place []string
	if v := strings.TrimSpace(e.Venue); v != "" {
		place = append(place, v)
	}
	if t := strings.TrimSpace(e.Town); t != "" && !strings.EqualFold(t, strings.TrimSpace(e.Venue)) {
		place = append(place, t)
	}
	if len(place) > 0 {
		fmt.Fprintf(&b, "📍 %s\n", esc(strings.Join(place, ", ")))
	}
	if hs := hashtags.Build(e.Tags, func(s string) []string { return extra[s] }); len(hs) > 0 {
		names := make([]string, len(hs))
		for i, h := range hs {
			names[i] = "#" + esc(h.Name)
		}
		b.WriteString(strings.Join(names, " ") + "\n")
	}
	b.WriteString(tgEventURL(e.ID))
	return b.String()
}

// tgClosedText replaces the message of an event that was removed from the
// calendar (moved=false) or moved to another organization (moved=true).
func tgClosedText(lang, title string, eventID int, start int64, moved bool) string {
	key, icon := "tg_removed", "🗑"
	if moved {
		key, icon = "tg_moved", "↪"
	}
	s := fmt.Sprintf("%s <b>%s</b>\n<s>%s</s>\n📅 %s", icon, html.EscapeString(emailText(lang, key)),
		html.EscapeString(title), html.EscapeString(tgWhen(lang, start, 0)))
	if moved {
		s += "\n" + tgEventURL(eventID)
	}
	return s
}

func tgHash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:8])
}

// ── reconcile ─────────────────────────────────────────────────────────────

type tgPostRow struct {
	EventID   int
	ChatID    string
	MessageID int64
	State     string
	Hash      string
	Title     string
	Start     int64
}

type tgActionKind int

const (
	tgNew tgActionKind = iota
	tgEdit
	tgCancel // edit + short notice
	tgClose  // edit to removed/moved note
	tgForget // started or vanished: just mark closed, no Telegram call
)

type tgAction struct {
	Kind    tgActionKind
	EventID int
	ChatID  string
	MsgID   int64
	Text    string // new message text
	Notice  string // tgCancel: the short notice
	State   string // row state afterwards
	Title   string
	Start   int64
}

// planTelegram compares the wanted posts with the recorded ones. Pure, so
// tests cover it without Telegram or a database. lookup reports on an event
// that is not among the upcoming published ones.
func planTelegram(targets []tgTarget, events []tgEvent, posts map[string]tgPostRow, extra map[string][]string, now int64,
	lookup func(id int) (exists, published bool, start int64)) []tgAction {
	key := func(id int, chat string) string { return strconv.Itoa(id) + "|" + chat }
	var instance *tgTarget
	orgTarget := map[int]tgTarget{}
	chatLang := map[string]string{}
	for i, t := range targets {
		if t.OrgID == 0 {
			instance = &targets[i]
		} else {
			orgTarget[t.OrgID] = t
		}
		if _, ok := chatLang[t.ChatID]; !ok {
			chatLang[t.ChatID] = t.Lang
		}
	}
	chatsFor := func(orgID int) []string {
		var cs []string
		if instance != nil {
			cs = append(cs, instance.ChatID)
		}
		if t, ok := orgTarget[orgID]; ok && orgID > 0 && (instance == nil || t.ChatID != instance.ChatID) {
			cs = append(cs, t.ChatID)
		}
		return cs
	}

	var acts []tgAction
	seen := map[string]bool{}
	for _, e := range events {
		for _, chat := range chatsFor(e.OrgID) {
			k := key(e.ID, chat)
			seen[k] = true
			lang := chatLang[chat]
			text := tgEventText(e, lang, extra)
			a := tgAction{EventID: e.ID, ChatID: chat, Text: text, Title: e.Title, Start: e.Start}
			row, ok := posts[k]
			switch {
			case !ok || row.State == "closed":
				if e.Cancelled {
					continue // never announce an event that is already cancelled
				}
				a.Kind, a.State = tgNew, "open"
			case row.State == "skipped" || row.State == "gone":
				continue
			case row.State == "open" && e.Cancelled:
				a.Kind, a.State, a.MsgID = tgCancel, "cancelled", row.MessageID
				a.Notice = fmt.Sprintf("❌ %s", html.EscapeString(fmt.Sprintf(emailText(lang, "tg_cancel_notice"), e.Title, tgWhen(lang, e.Start, 0))))
			case row.Hash != tgHash(text) || (row.State == "cancelled") != e.Cancelled:
				a.Kind, a.MsgID = tgEdit, row.MessageID
				a.State = "open"
				if e.Cancelled {
					a.State = "cancelled"
				}
			default:
				continue
			}
			acts = append(acts, a)
		}
	}
	activeChat := map[string]bool{}
	for _, t := range targets {
		activeChat[t.ChatID] = true
	}
	for k, row := range posts {
		if seen[k] || !activeChat[row.ChatID] || (row.State != "open" && row.State != "cancelled") {
			continue
		}
		a := tgAction{EventID: row.EventID, ChatID: row.ChatID, MsgID: row.MessageID, State: "closed", Title: row.Title, Start: row.Start}
		exists, published, start := lookup(row.EventID)
		switch {
		case exists && published && start <= now, !exists && row.Start <= now, exists && !published && start <= now:
			a.Kind = tgForget // over: nothing to correct any more
		case exists && published:
			// Upcoming and published, but no longer meant for this chat:
			// moved to another org (or the org's group was switched).
			a.Kind, a.Text = tgClose, tgClosedText(chatLang[row.ChatID], row.Title, row.EventID, start, true)
		default: // deleted or unpublished before it started
			a.Kind, a.Text = tgClose, tgClosedText(chatLang[row.ChatID], row.Title, row.EventID, row.Start, false)
		}
		acts = append(acts, a)
	}
	return acts
}

// ── status (webmin, heartbeat, org form) ──────────────────────────────────

type tgChatStatus struct {
	LastPostAt  time.Time `json:"last_post_at,omitzero"`
	LastError   string    `json:"last_error,omitempty"`
	LastErrorAt time.Time `json:"last_error_at,omitzero"`
	LastRun     time.Time `json:"last_run,omitzero"`
}

var tgState = struct {
	sync.Mutex
	chats       map[string]*tgChatStatus
	pausedUntil map[string]time.Time
	lastRun     time.Time
}{chats: map[string]*tgChatStatus{}, pausedUntil: map[string]time.Time{}}

func telegramChatStatus(chat string) tgChatStatus {
	tgState.Lock()
	defer tgState.Unlock()
	s := tgChatStatus{LastRun: tgState.lastRun}
	if c := tgState.chats[chat]; c != nil {
		s.LastPostAt, s.LastError, s.LastErrorAt = c.LastPostAt, c.LastError, c.LastErrorAt
	}
	return s
}

func tgNote(chat string, err error) {
	tgState.Lock()
	defer tgState.Unlock()
	c := tgState.chats[chat]
	if c == nil {
		c = &tgChatStatus{}
		tgState.chats[chat] = c
	}
	if err != nil {
		c.LastError, c.LastErrorAt = err.Error(), time.Now()
		return
	}
	c.LastPostAt, c.LastError = time.Now(), ""
}

// ── run ───────────────────────────────────────────────────────────────────

func runTelegramChannels() {
	// #2420: a panic in one pass is logged, the next pass runs; stops on
	// shutdown.
	bg.Loop("telegram channels", telegramTick, true, func(context.Context) { runTelegramOnce(time.Now()) })
}

// runTelegramOnce does one reconcile pass. Safe to call with nothing
// configured (returns at once).
func runTelegramOnce(nowT time.Time) {
	now := nowT.Unix()
	targets := telegramTargets(db)
	syncTelegramTargets(targets, now)
	tgState.Lock()
	tgState.lastRun = nowT
	tgState.Unlock()
	db.Exec("DELETE FROM telegram_channel_posts WHERE start_time < ?", now-telegramKeepDays*86400)
	if len(targets) == 0 {
		return
	}
	events, err := loadTelegramEvents(now)
	if err != nil {
		logging.Errorf("telegram: load events: %v", err)
		return
	}
	posts := map[string]tgPostRow{}
	chats := map[string]bool{}
	for _, t := range targets {
		chats[t.ChatID] = true
	}
	rows, err := db.Query("SELECT event_id, chat_id, message_id, state, content_hash, title, start_time FROM telegram_channel_posts")
	if err != nil {
		logging.Errorf("telegram: load posts: %v", err)
		return
	}
	for rows.Next() {
		var p tgPostRow
		if rows.Scan(&p.EventID, &p.ChatID, &p.MessageID, &p.State, &p.Hash, &p.Title, &p.Start) == nil && chats[p.ChatID] {
			posts[strconv.Itoa(p.EventID)+"|"+p.ChatID] = p
		}
	}
	rows.Close()
	acts := planTelegram(targets, events, posts, loadExtraHashtags(), now, func(id int) (bool, bool, int64) {
		var pub int
		var start int64
		err := db.QueryRow("SELECT COALESCE(is_published,0), start_time FROM events WHERE id=?", id).Scan(&pub, &start)
		return err == nil, pub == 1, start
	})
	executeTelegram(acts, nowT)
}

// executeTelegram carries out acts, round-robin across chats, at most
// telegramPerChatPerRun per chat and one call every telegramChatSpacing per
// chat. A chat that answers 429 or fails is paused; its remaining work waits
// for a later run.
func executeTelegram(acts []tgAction, nowT time.Time) {
	queues := map[string][]tgAction{}
	var order []string
	for _, a := range acts {
		if a.Kind == tgForget {
			db.Exec("UPDATE telegram_channel_posts SET state='closed', updated_at=? WHERE event_id=? AND chat_id=?", nowT.Unix(), a.EventID, a.ChatID)
			continue
		}
		if _, ok := queues[a.ChatID]; !ok {
			order = append(order, a.ChatID)
		}
		queues[a.ChatID] = append(queues[a.ChatID], a)
	}
	next := map[string]time.Time{}
	count := map[string]int{}
	for progressed := true; progressed; {
		progressed = false
		for _, chat := range order {
			q := queues[chat]
			tgState.Lock()
			paused := time.Now().Before(tgState.pausedUntil[chat])
			tgState.Unlock()
			if len(q) == 0 || paused || count[chat] >= telegramPerChatPerRun {
				continue
			}
			if wait := time.Until(next[chat]); wait > 0 {
				tgSleep(wait)
			}
			err := doTelegramAction(q[0])
			queues[chat] = q[1:]
			next[chat] = time.Now().Add(telegramChatSpacing)
			count[chat]++
			progressed = true
			tgNote(chat, err)
			if err != nil {
				pause := telegramErrorPause
				if d := tgRetryDelay(err); d > 0 {
					pause = d
				}
				tgState.Lock()
				tgState.pausedUntil[chat] = time.Now().Add(pause)
				tgState.Unlock()
				logging.Warnf("telegram: chat %s event %d: %v (pausing %s)", chat, q[0].EventID, err, pause)
			}
		}
	}
}

// doTelegramAction performs one action and records the result.
func doTelegramAction(a tgAction) error {
	now := time.Now().Unix()
	save := func(msgID int64, hash string) {
		db.Exec(`INSERT INTO telegram_channel_posts(event_id, chat_id, message_id, state, content_hash, title, start_time, posted_at, updated_at)
			VALUES(?,?,?,?,?,?,?,?,?)
			ON CONFLICT(event_id, chat_id) DO UPDATE SET message_id=excluded.message_id, state=excluded.state,
				content_hash=excluded.content_hash, title=excluded.title, start_time=excluded.start_time, updated_at=excluded.updated_at`,
			a.EventID, a.ChatID, msgID, a.State, hash, a.Title, a.Start, now, now)
	}
	switch a.Kind {
	case tgNew:
		var msg struct {
			MessageID int64 `json:"message_id"`
		}
		if err := tgCall("sendMessage", map[string]any{"chat_id": a.ChatID, "text": a.Text, "parse_mode": "HTML"}, &msg); err != nil {
			return err
		}
		save(msg.MessageID, tgHash(a.Text))
		return nil
	case tgEdit, tgCancel, tgClose:
		err := tgCall("editMessageText", map[string]any{"chat_id": a.ChatID, "message_id": a.MsgID, "text": a.Text, "parse_mode": "HTML"}, nil)
		if te, ok := err.(*tgError); ok && te.notModified() {
			err = nil
		}
		if te, ok := err.(*tgError); ok && te.gone() && strings.Contains(strings.ToLower(te.Description), "message") {
			// A group admin deleted the message: stop tracking it, never repost.
			a.State = "gone"
			save(a.MsgID, tgHash(a.Text))
			return nil
		}
		if err != nil {
			return err
		}
		save(a.MsgID, tgHash(a.Text))
		if a.Kind == tgCancel && a.Notice != "" {
			if err := tgCall("sendMessage", map[string]any{
				"chat_id": a.ChatID, "text": a.Notice, "parse_mode": "HTML",
				"reply_parameters":     map[string]any{"message_id": a.MsgID, "allow_sending_without_reply": true},
				"link_preview_options": map[string]any{"is_disabled": true},
			}, nil); err != nil {
				return err // the edit is recorded; the notice is not retried
			}
		}
		return nil
	}
	return nil
}
