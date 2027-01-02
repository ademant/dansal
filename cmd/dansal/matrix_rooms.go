package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ademant/dansal/internal/bg"
	"github.com/ademant/dansal/internal/logging"
)

// Per-event Matrix rooms for the board (#2136).
//
// One loop in the API (runMatrixRooms, every minute) reconciles the live
// board posts (verified, not expired, event published) against
// matrix_board_messages, like the Telegram group loop (#1944): the tables
// are the queue, so every write path of the board (create, verify by mail,
// Telegram or manage link, edit, delete, expiry) is covered without hooks.
//
//   - an event's first live post → the bot creates a public, unencrypted
//     room (event_matrix_rooms), then posts every live post into it;
//   - a changed post → m.replace edit; a gone/expired/unverified post →
//     redaction. Never any contact data (email, Telegram, nickname);
//   - at event end + matrix_room_lock_days: a room someone other than the
//     bot ever joined is locked (final message, events_default 50, invite
//     only, out of the directory); an unused one is removed (out of the
//     directory, bot leaves and forgets).
//
// planMatrixRooms is pure; extend its tests when changing behaviour.

const (
	matrixRoomsTick       = time.Minute
	matrixRoomsMaxPerRun  = 20 // Matrix calls that change something, per run
	matrixRoomLockDefault = 30
)

const matrixEventRoomsDDL = `
CREATE TABLE IF NOT EXISTS event_matrix_rooms (
	event_id   INTEGER PRIMARY KEY,
	room_id    TEXT NOT NULL,
	state      TEXT NOT NULL DEFAULT 'open' CHECK(state IN ('open','locked','removed')),
	end_time   INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL DEFAULT 0,
	closed_at  INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS matrix_board_messages (
	post_id      INTEGER PRIMARY KEY,
	event_id     INTEGER NOT NULL,
	room_id      TEXT NOT NULL,
	mx_event_id  TEXT NOT NULL,
	content_hash TEXT NOT NULL,
	state        TEXT NOT NULL DEFAULT 'sent' CHECK(state IN ('sent','redacted'))
);`

// matrixEventRoomsOn: feature switched on and the bot configured.
func matrixEventRoomsOn() bool {
	return conf() != nil && conf().Server.MatrixEventRooms && conf().Server.MatrixHomeserver != "" && conf().Server.MatrixAccessToken != ""
}

func matrixRoomLockDays() int {
	if conf() == nil {
		return matrixRoomLockDefault
	}
	if d := conf().Server.MatrixRoomLockDays; d > 0 {
		return d
	}
	return matrixRoomLockDefault
}

func matrixToURL(roomID string) string { return "https://matrix.to/#/" + url.PathEscape(roomID) }

// matrixRoomLink (#2136, #2159): the matrix.to link of the event's open room
// (url), and whether the board offers the chat at all (chat): feature on,
// event published, and an open room or none yet before the lock date — a
// click then creates it (ensureMatrixRoom).
func matrixRoomLink(eventID int, now int64) (link string, chat bool) {
	if !matrixEventRoomsOn() {
		return "", false
	}
	var roomID, state string
	db.QueryRow("SELECT room_id, state FROM event_matrix_rooms WHERE event_id=?", eventID).Scan(&roomID, &state)
	switch state {
	case "open":
		return matrixToURL(roomID), true
	case "":
		var end int64
		var pub bool
		if db.QueryRow("SELECT CAST(end_time AS INTEGER), is_published FROM events WHERE id=?", eventID).Scan(&end, &pub) != nil || !pub {
			return "", false
		}
		return "", now < mxLockAt(end, matrixRoomLockDays())
	}
	return "", false
}

var (
	errMatrixRoomsOff   = errors.New("matrix rooms off")
	errMatrixRoomClosed = errors.New("matrix room closed")
)

// mxCreateMu serialises room creation between a click (ensureMatrixRoom)
// and the loop, so an event never gets two rooms.
var mxCreateMu sync.Mutex

// createMatrixRoom creates p's event room unless one exists by now; returns
// the room's state ("open", "locked", "removed") and id. Caller holds
// mxCreateMu.
func createMatrixRoom(mx *matrixAPI, p mxPost, now int64, lang string) (state, roomID string, err error) {
	db.QueryRow("SELECT room_id, state FROM event_matrix_rooms WHERE event_id=?", p.EventID).Scan(&roomID, &state)
	if state != "" {
		return state, roomID, nil
	}
	bot, err := mx.botID()
	if err != nil {
		return "", "", err
	}
	roomID, err = mx.createEventRoom(p, lang, bot, matrixOrgModerators(p.OrgID, bot))
	if err != nil {
		return "", "", fmt.Errorf("create room for event %d: %w", p.EventID, err)
	}
	if _, err := db.Exec("INSERT INTO event_matrix_rooms (event_id, room_id, state, end_time, created_at) VALUES (?, ?, 'open', ?, ?)",
		p.EventID, roomID, p.End, now); err != nil {
		return "", "", fmt.Errorf("store room for event %d: %w", p.EventID, err)
	}
	logging.Infof("matrix rooms: created %s for event %d", roomID, p.EventID)
	return "open", roomID, nil
}

// ensureMatrixRoom (#2159) returns the matrix.to link of the event's room,
// creating it on the spot (synchronously: the visitor's click waits for the
// redirect target). errMatrixRoomClosed when it is locked/removed, the event
// is past its lock date or not published.
func ensureMatrixRoom(eventID int, nowT time.Time) (string, error) {
	if !matrixEventRoomsOn() {
		return "", errMatrixRoomsOff
	}
	now := nowT.Unix()
	var p mxPost
	err := db.QueryRow(`SELECT e.id, e.title, CAST(e.start_time AS INTEGER), CAST(e.end_time AS INTEGER),
		COALESCE(NULLIF(l.town,''), lp.town, ''), COALESCE(e.organization_id,0)
		FROM events e LEFT JOIN locations l ON l.id = e.location_id LEFT JOIN locations lp ON lp.id = l.parent_id
		WHERE e.id = ? AND e.is_published = 1`, eventID).Scan(&p.EventID, &p.Title, &p.Start, &p.End, &p.Town, &p.OrgID)
	if err != nil {
		return "", errMatrixRoomClosed
	}
	mxCreateMu.Lock()
	defer mxCreateMu.Unlock()
	var roomID, state string
	db.QueryRow("SELECT room_id, state FROM event_matrix_rooms WHERE event_id=?", eventID).Scan(&roomID, &state)
	if state == "" && now >= mxLockAt(p.End, matrixRoomLockDays()) {
		return "", errMatrixRoomClosed
	}
	if state == "" {
		state, roomID, err = createMatrixRoom(newMatrixAPI(), p, now, matrixRoomLang())
		if err != nil {
			return "", err
		}
	}
	if state != "open" {
		return "", errMatrixRoomClosed
	}
	return matrixToURL(roomID), nil
}

// ── Plan (pure) ──────────────────────────────────────────────────────────

type mxPost struct {
	ID, EventID, Persons int
	Type, City, Message  string
	Title, Town          string
	Start, End           int64
	OrgID                int
}

type mxRoom struct {
	EventID int
	RoomID  string
	State   string
	End     int64
}

type mxMessage struct {
	PostID, EventID   int
	RoomID, MxEventID string
	Hash, State       string
}

type mxActionKind int

const (
	mxCreateRoom mxActionKind = iota
	mxSend
	mxEdit
	mxRedact
	mxClose
)

type mxAction struct {
	Kind mxActionKind
	Post mxPost    // create/send/edit
	Room mxRoom    // send/edit/redact/close
	Msg  mxMessage // edit/redact
	Text string    // send/edit
	Hash string    // send/edit
}

// mxLockAt is when an event's room is locked or removed.
func mxLockAt(end int64, lockDays int) int64 { return end + int64(lockDays)*86400 }

// planMatrixRooms decides what to do. posts are the live posts; rooms and
// msgs the stored state. Rooms are closed first, created next, then
// messages are sent, edited and redacted.
func planMatrixRooms(posts []mxPost, rooms map[int]mxRoom, msgs map[int]mxMessage, now int64, lockDays int, lang string) []mxAction {
	var acts []mxAction
	for _, r := range sortedRooms(rooms) {
		if r.State == "open" && r.End > 0 && now >= mxLockAt(r.End, lockDays) {
			acts = append(acts, mxAction{Kind: mxClose, Room: r})
		}
	}
	live := map[int]bool{}
	created := map[int]bool{}
	for _, p := range posts {
		live[p.ID] = true
		room, ok := rooms[p.EventID]
		if !ok {
			if !created[p.EventID] && now < mxLockAt(p.End, lockDays) {
				created[p.EventID] = true
				acts = append(acts, mxAction{Kind: mxCreateRoom, Post: p})
			}
			continue
		}
		if room.State != "open" || now >= mxLockAt(room.End, lockDays) {
			continue
		}
		text := mxPostText(p, lang)
		h := mxHash(text)
		m, sent := msgs[p.ID]
		switch {
		case !sent || m.State != "sent" || m.RoomID != room.RoomID:
			acts = append(acts, mxAction{Kind: mxSend, Post: p, Room: room, Text: text, Hash: h})
		case m.Hash != h:
			acts = append(acts, mxAction{Kind: mxEdit, Post: p, Room: room, Msg: m, Text: text, Hash: h})
		}
	}
	for _, m := range sortedMsgs(msgs) {
		if m.State != "sent" || live[m.PostID] {
			continue
		}
		room, ok := rooms[m.EventID]
		if !ok || room.State != "open" || room.RoomID != m.RoomID {
			continue
		}
		acts = append(acts, mxAction{Kind: mxRedact, Room: room, Msg: m})
	}
	return acts
}

func sortedRooms(m map[int]mxRoom) []mxRoom {
	out := make([]mxRoom, 0, len(m))
	for _, r := range m {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b mxRoom) int { return a.EventID - b.EventID })
	return out
}

func sortedMsgs(m map[int]mxMessage) []mxMessage {
	out := make([]mxMessage, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b mxMessage) int { return a.PostID - b.PostID })
	return out
}

var mxTypeIcons = map[string]string{
	"ride_offer": "🚗", "ride_request": "🚗", "sleep_offer": "🏠", "sleep_request": "🏠",
	"ticket_offer": "🎟️", "ticket_request": "🎟️", "lost_item": "🔍", "found_item": "📦",
}

// mxPostText is a board post as a room message: type, town, persons,
// message and the link to the post. No contact data, by construction: the
// mxPost type carries none.
func mxPostText(p mxPost, lang string) string {
	var b strings.Builder
	b.WriteString(mxTypeIcons[p.Type] + " " + emailText(lang, "mx_type_"+p.Type))
	if p.City != "" {
		b.WriteString(" · " + p.City)
	}
	if p.Persons > 1 {
		b.WriteString(" · " + fmt.Sprintf(emailText(lang, "mx_persons"), p.Persons))
	}
	if m := strings.TrimSpace(p.Message); m != "" {
		b.WriteString("\n" + m)
	}
	b.WriteString("\n→ " + mxPostLink(p))
	return b.String()
}

func mxPostLink(p mxPost) string {
	return tgEventURL(p.EventID) + "#board-post-" + strconv.Itoa(p.ID)
}

func mxHash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:8])
}

// mxRoomName/mxRoomTopic: event title, date and town, the link back to the
// board and the public-room notice.
func mxRoomName(p mxPost) string {
	name := p.Title
	if p.Start > 0 {
		name += " – " + time.Unix(p.Start, 0).In(instanceLoc()).Format("02.01.2006")
	}
	if p.Town != "" {
		name += " – " + p.Town
	}
	return name
}

func mxRoomTopic(p mxPost, lang string) string {
	return fmt.Sprintf(emailText(lang, "mx_topic"), tgEventURL(p.EventID))
}

// ── Execution ────────────────────────────────────────────────────────────

var mxState struct {
	sync.Mutex
	botID string
}

func runMatrixRooms() {
	// #2420: recovers per pass, stops on shutdown.
	bg.Loop("matrix rooms", matrixRoomsTick, true, func(context.Context) { runMatrixRoomsOnce(time.Now()) })
}

// runMatrixRoomsOnce does one reconcile pass; a no-op while the feature is
// off.
func runMatrixRoomsOnce(nowT time.Time) {
	if !matrixEventRoomsOn() {
		return
	}
	now := nowT.Unix()
	// Keep each open room's end time in step with its event (moved dates).
	db.Exec(`UPDATE event_matrix_rooms SET end_time = (SELECT CAST(end_time AS INTEGER) FROM events WHERE id = event_id)
	          WHERE state='open' AND EXISTS (SELECT 1 FROM events WHERE id = event_id)`)
	posts, err := loadMatrixPosts(now)
	if err != nil {
		logging.Errorf("matrix rooms: load posts: %v", err)
		return
	}
	rooms, msgs, err := loadMatrixState()
	if err != nil {
		logging.Errorf("matrix rooms: load state: %v", err)
		return
	}
	lang := matrixRoomLang()
	acts := planMatrixRooms(posts, rooms, msgs, now, matrixRoomLockDays(), lang)
	mx := newMatrixAPI()
	done := 0
	for _, a := range acts {
		if done >= matrixRoomsMaxPerRun {
			return // the rest next run
		}
		done++
		if err := applyMatrixAction(mx, a, now, lang, rooms); err != nil {
			if errors.Is(err, errMatrixRateLimited) {
				logging.Warnf("matrix rooms: rate limited, pausing until next run")
				return
			}
			logging.Errorf("matrix rooms: %v", err)
		}
	}
}

func matrixRoomLang() string {
	if l := conf().Server.MatrixRoomLang; l != "" {
		return l
	}
	return emailSiteDefault
}

func loadMatrixPosts(now int64) ([]mxPost, error) {
	rows, err := db.Query(`SELECT cp.id, cp.event_id, cp.type, COALESCE(cp.city,''), COALESCE(cp.persons,0), COALESCE(cp.message,''),
		e.title, CAST(e.start_time AS INTEGER), CAST(e.end_time AS INTEGER), COALESCE(NULLIF(l.town,''), lp.town, ''), COALESCE(e.organization_id,0)
		FROM contact_posts cp JOIN events e ON e.id = cp.event_id
		LEFT JOIN locations l ON l.id = e.location_id LEFT JOIN locations lp ON lp.id = l.parent_id
		WHERE cp.email_verified = 1 AND cp.expires_at > ? AND e.is_published = 1
		ORDER BY cp.id`, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []mxPost
	for rows.Next() {
		var p mxPost
		if err := rows.Scan(&p.ID, &p.EventID, &p.Type, &p.City, &p.Persons, &p.Message, &p.Title, &p.Start, &p.End, &p.Town, &p.OrgID); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func loadMatrixState() (map[int]mxRoom, map[int]mxMessage, error) {
	rooms := map[int]mxRoom{}
	rows, err := db.Query("SELECT event_id, room_id, state, end_time FROM event_matrix_rooms")
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var r mxRoom
		if rows.Scan(&r.EventID, &r.RoomID, &r.State, &r.End) == nil {
			rooms[r.EventID] = r
		}
	}
	rows.Close()
	msgs := map[int]mxMessage{}
	rows, err = db.Query("SELECT post_id, event_id, room_id, mx_event_id, content_hash, state FROM matrix_board_messages")
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var m mxMessage
		if rows.Scan(&m.PostID, &m.EventID, &m.RoomID, &m.MxEventID, &m.Hash, &m.State) == nil {
			msgs[m.PostID] = m
		}
	}
	return rooms, msgs, rows.Err()
}

func applyMatrixAction(mx *matrixAPI, a mxAction, now int64, lang string, rooms map[int]mxRoom) error {
	switch a.Kind {
	case mxCreateRoom:
		// A click may have created it since the plan was made.
		mxCreateMu.Lock()
		state, roomID, err := createMatrixRoom(mx, a.Post, now, lang)
		mxCreateMu.Unlock()
		if err != nil {
			return err
		}
		rooms[a.Post.EventID] = mxRoom{EventID: a.Post.EventID, RoomID: roomID, State: state, End: a.Post.End}
	case mxSend:
		evID, err := mx.sendText(a.Room.RoomID, a.Text, nil)
		if err != nil {
			return fmt.Errorf("send post %d: %w", a.Post.ID, err)
		}
		db.Exec("INSERT OR REPLACE INTO matrix_board_messages (post_id, event_id, room_id, mx_event_id, content_hash, state) VALUES (?, ?, ?, ?, ?, 'sent')",
			a.Post.ID, a.Post.EventID, a.Room.RoomID, evID, a.Hash)
	case mxEdit:
		if _, err := mx.sendText(a.Room.RoomID, a.Text, &a.Msg.MxEventID); err != nil {
			return fmt.Errorf("edit post %d: %w", a.Post.ID, err)
		}
		db.Exec("UPDATE matrix_board_messages SET content_hash=? WHERE post_id=?", a.Hash, a.Post.ID)
	case mxRedact:
		if err := mx.redact(a.Room.RoomID, a.Msg.MxEventID); err != nil {
			return fmt.Errorf("redact post %d: %w", a.Msg.PostID, err)
		}
		db.Exec("UPDATE matrix_board_messages SET state='redacted' WHERE post_id=?", a.Msg.PostID)
	case mxClose:
		return closeMatrixRoom(mx, a.Room, now, lang)
	}
	return nil
}

// closeMatrixRoom locks a used room and removes an unused one (#2136).
func closeMatrixRoom(mx *matrixAPI, r mxRoom, now int64, lang string) error {
	bot, err := mx.botID()
	if err != nil {
		return err
	}
	used, err := mx.roomEverJoined(r.RoomID, bot)
	if err != nil {
		return fmt.Errorf("members of %s: %w", r.RoomID, err)
	}
	// Out of the room directory either way.
	if err := mx.do(http.MethodPut, "/_matrix/client/v3/directory/list/room/"+url.PathEscape(r.RoomID), map[string]string{"visibility": "private"}, nil); err != nil {
		return fmt.Errorf("directory %s: %w", r.RoomID, err)
	}
	if !used {
		mx.do(http.MethodPost, "/_matrix/client/v3/rooms/"+url.PathEscape(r.RoomID)+"/leave", map[string]any{}, nil)
		mx.do(http.MethodPost, "/_matrix/client/v3/rooms/"+url.PathEscape(r.RoomID)+"/forget", map[string]any{}, nil)
		db.Exec("UPDATE event_matrix_rooms SET state='removed', closed_at=? WHERE event_id=?", now, r.EventID)
		logging.Infof("matrix rooms: removed unused %s (event %d)", r.RoomID, r.EventID)
		return nil
	}
	if _, err := mx.sendText(r.RoomID, fmt.Sprintf(emailText(lang, "mx_closed"), tgEventURL(r.EventID)), nil); err != nil {
		return fmt.Errorf("final message %s: %w", r.RoomID, err)
	}
	var pl map[string]any
	if err := mx.do(http.MethodGet, "/_matrix/client/v3/rooms/"+url.PathEscape(r.RoomID)+"/state/m.room.power_levels/", nil, &pl); err != nil {
		return fmt.Errorf("power levels %s: %w", r.RoomID, err)
	}
	pl["events_default"] = 50
	if err := mx.do(http.MethodPut, "/_matrix/client/v3/rooms/"+url.PathEscape(r.RoomID)+"/state/m.room.power_levels/", pl, nil); err != nil {
		return fmt.Errorf("lock %s: %w", r.RoomID, err)
	}
	if err := mx.do(http.MethodPut, "/_matrix/client/v3/rooms/"+url.PathEscape(r.RoomID)+"/state/m.room.join_rules/", map[string]string{"join_rule": "invite"}, nil); err != nil {
		return fmt.Errorf("join rule %s: %w", r.RoomID, err)
	}
	db.Exec("UPDATE event_matrix_rooms SET state='locked', closed_at=? WHERE event_id=?", now, r.EventID)
	logging.Infof("matrix rooms: locked %s (event %d)", r.RoomID, r.EventID)
	return nil
}

// matrixOrgModerators: verified Matrix IDs of the organizing org's members.
func matrixOrgModerators(orgID int, bot string) []string {
	if orgID == 0 {
		return nil
	}
	rows, err := db.Query(`SELECT u.matrix FROM users u JOIN organization_members m ON m.user_id = u.id
		WHERE m.organization_id = ? AND u.matrix_verified = 1 AND COALESCE(u.matrix,'') != '' AND COALESCE(u.disabled,0) = 0`, orgID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil && strings.HasPrefix(id, "@") && id != bot {
			out = append(out, id)
		}
	}
	return out
}

// ── Matrix client-server API ─────────────────────────────────────────────

var errMatrixRateLimited = errors.New("matrix: rate limited")

type matrixAPI struct {
	hs, token string
	client    *http.Client
}

func newMatrixAPI() *matrixAPI {
	return &matrixAPI{hs: strings.TrimRight(conf().Server.MatrixHomeserver, "/"), token: conf().Server.MatrixAccessToken, client: matrixClient}
}

// do sends a JSON request; out (if non-nil) receives the JSON answer.
func (m *matrixAPI) do(method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, m.hs+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+m.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode == http.StatusTooManyRequests {
		return errMatrixRateLimited
	}
	if resp.StatusCode >= 300 {
		var e struct {
			ErrCode string `json:"errcode"`
			Error   string `json:"error"`
		}
		json.Unmarshal(data, &e)
		return fmt.Errorf("%s %s: HTTP %d %s %s", method, path, resp.StatusCode, e.ErrCode, e.Error)
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

func (m *matrixAPI) botID() (string, error) {
	mxState.Lock()
	id := mxState.botID
	mxState.Unlock()
	if id != "" {
		return id, nil
	}
	var who struct {
		UserID string `json:"user_id"`
	}
	if err := m.do(http.MethodGet, "/_matrix/client/v3/account/whoami", nil, &who); err != nil {
		return "", err
	}
	mxState.Lock()
	mxState.botID = who.UserID
	mxState.Unlock()
	return who.UserID, nil
}

// createEventRoom: public, world-readable, unencrypted; the bot keeps 100,
// the organizers get 50.
func (m *matrixAPI) createEventRoom(p mxPost, lang, bot string, mods []string) (string, error) {
	users := map[string]int{bot: 100}
	for _, u := range mods {
		users[u] = 50
	}
	body := map[string]any{
		"preset":     "public_chat",
		"visibility": "public",
		"name":       mxRoomName(p),
		"topic":      mxRoomTopic(p, lang),
		"initial_state": []map[string]any{
			{"type": "m.room.history_visibility", "state_key": "", "content": map[string]string{"history_visibility": "world_readable"}},
			{"type": "m.room.guest_access", "state_key": "", "content": map[string]string{"guest_access": "can_join"}},
		},
		"power_level_content_override": map[string]any{"users": users, "events_default": 0},
	}
	var res struct {
		RoomID string `json:"room_id"`
	}
	if err := m.do(http.MethodPost, "/_matrix/client/v3/createRoom", body, &res); err != nil {
		return "", err
	}
	if res.RoomID == "" {
		return "", errors.New("createRoom: no room_id")
	}
	return res.RoomID, nil
}

// sendText sends a text message, or an m.replace edit of replaces.
func (m *matrixAPI) sendText(roomID, text string, replaces *string) (string, error) {
	content := map[string]any{"msgtype": "m.notice", "body": text}
	if replaces != nil {
		content = map[string]any{
			"msgtype":       "m.notice",
			"body":          "* " + text,
			"m.new_content": map[string]any{"msgtype": "m.notice", "body": text},
			"m.relates_to":  map[string]any{"rel_type": "m.replace", "event_id": *replaces},
		}
	}
	var res struct {
		EventID string `json:"event_id"`
	}
	path := "/_matrix/client/v3/rooms/" + url.PathEscape(roomID) + "/send/m.room.message/" + mxTxnID()
	if err := m.do(http.MethodPut, path, content, &res); err != nil {
		return "", err
	}
	return res.EventID, nil
}

func (m *matrixAPI) redact(roomID, eventID string) error {
	path := "/_matrix/client/v3/rooms/" + url.PathEscape(roomID) + "/redact/" + url.PathEscape(eventID) + "/" + mxTxnID()
	return m.do(http.MethodPut, path, map[string]any{}, nil)
}

// roomEverJoined: anyone other than the bot has a membership event in the
// room. The bot invites nobody, so any such member joined at some point
// (join, or leave/ban after joining).
func (m *matrixAPI) roomEverJoined(roomID, bot string) (bool, error) {
	var res struct {
		Chunk []struct {
			StateKey string `json:"state_key"`
			Content  struct {
				Membership string `json:"membership"`
			} `json:"content"`
		} `json:"chunk"`
	}
	if err := m.do(http.MethodGet, "/_matrix/client/v3/rooms/"+url.PathEscape(roomID)+"/members", nil, &res); err != nil {
		return false, err
	}
	for _, c := range res.Chunk {
		if c.StateKey != bot && c.Content.Membership != "invite" {
			return true, nil
		}
	}
	return false, nil
}

var mxTxnSeq struct {
	sync.Mutex
	n int64
}

func mxTxnID() string {
	mxTxnSeq.Lock()
	defer mxTxnSeq.Unlock()
	mxTxnSeq.n++
	return "dansal-" + strconv.FormatInt(time.Now().UnixNano(), 36) + "-" + strconv.FormatInt(mxTxnSeq.n, 36)
}
