package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPlanMatrixRooms(t *testing.T) {
	config = &Config{Server: ServerConfig{BaseURL: "https://cal.example"}}
	now := int64(2_000_000_000)
	end := now + 3600
	post := func(id, ev int) mxPost {
		return mxPost{ID: id, EventID: ev, Type: "ride_offer", City: "Köln", Persons: 2, Title: "Bal", End: end}
	}
	open := mxRoom{EventID: 1, RoomID: "!r1:x", State: "open", End: end}
	text := mxPostText(post(10, 1), "en")
	kinds := func(acts []mxAction) []mxActionKind {
		var k []mxActionKind
		for _, a := range acts {
			k = append(k, a.Kind)
		}
		return k
	}
	eq := func(a, b []mxActionKind) bool {
		if len(a) != len(b) {
			return false
		}
		for i := range a {
			if a[i] != b[i] {
				return false
			}
		}
		return true
	}
	cases := []struct {
		name  string
		posts []mxPost
		rooms map[int]mxRoom
		msgs  map[int]mxMessage
		now   int64
		want  []mxActionKind
	}{
		{"first post creates one room", []mxPost{post(10, 1), post(11, 1)}, nil, nil, now, []mxActionKind{mxCreateRoom}},
		{"open room: send new posts", []mxPost{post(10, 1)}, map[int]mxRoom{1: open}, nil, now, []mxActionKind{mxSend}},
		{"unchanged post: nothing", []mxPost{post(10, 1)}, map[int]mxRoom{1: open},
			map[int]mxMessage{10: {PostID: 10, EventID: 1, RoomID: "!r1:x", MxEventID: "$a", Hash: mxHash(text), State: "sent"}}, now, nil},
		{"changed post: edit", []mxPost{post(10, 1)}, map[int]mxRoom{1: open},
			map[int]mxMessage{10: {PostID: 10, EventID: 1, RoomID: "!r1:x", MxEventID: "$a", Hash: "old", State: "sent"}}, now, []mxActionKind{mxEdit}},
		{"gone post: redact", nil, map[int]mxRoom{1: open},
			map[int]mxMessage{10: {PostID: 10, EventID: 1, RoomID: "!r1:x", MxEventID: "$a", Hash: "h", State: "sent"}}, now, []mxActionKind{mxRedact}},
		{"redacted stays redacted", nil, map[int]mxRoom{1: open},
			map[int]mxMessage{10: {PostID: 10, EventID: 1, RoomID: "!r1:x", MxEventID: "$a", Hash: "h", State: "redacted"}}, now, nil},
		{"lock date reached: close, no sends", []mxPost{post(10, 1)}, map[int]mxRoom{1: open}, nil, mxLockAt(end, 30), []mxActionKind{mxClose}},
		{"no room after the lock date", []mxPost{post(10, 1)}, nil, nil, mxLockAt(end, 30) + 1, nil},
		{"locked room: nothing", []mxPost{post(10, 1)}, map[int]mxRoom{1: {EventID: 1, RoomID: "!r1:x", State: "locked", End: end}}, nil, now, nil},
	}
	for _, c := range cases {
		rooms, msgs := c.rooms, c.msgs
		if rooms == nil {
			rooms = map[int]mxRoom{}
		}
		if msgs == nil {
			msgs = map[int]mxMessage{}
		}
		if got := kinds(planMatrixRooms(c.posts, rooms, msgs, c.now, 30, "en")); !eq(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

// fakeHomeserver records the client-server calls the loop makes.
type fakeHomeserver struct {
	mu       sync.Mutex
	calls    []string
	bodies   []string
	members  []map[string]any
	powerLvl map[string]any
	n        int
}

func (f *fakeHomeserver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, _ := io.ReadAll(r.Body)
	p := r.URL.EscapedPath()
	f.calls = append(f.calls, r.Method+" "+p)
	f.bodies = append(f.bodies, string(b))
	f.n++
	switch {
	case strings.HasSuffix(p, "/account/whoami"):
		json.NewEncoder(w).Encode(map[string]string{"user_id": "@bot:hs"})
	case strings.HasSuffix(p, "/createRoom"):
		json.NewEncoder(w).Encode(map[string]string{"room_id": "!room:hs"})
	case strings.Contains(p, "/send/") || strings.Contains(p, "/redact/"):
		json.NewEncoder(w).Encode(map[string]string{"event_id": "$e" + string(rune('a'+f.n))})
	case strings.HasSuffix(p, "/members"):
		json.NewEncoder(w).Encode(map[string]any{"chunk": f.members})
	case strings.Contains(p, "m.room.power_levels") && r.Method == http.MethodGet:
		json.NewEncoder(w).Encode(map[string]any{"users": map[string]int{"@bot:hs": 100}, "events_default": 0})
	case strings.Contains(p, "m.room.power_levels"):
		json.Unmarshal(b, &f.powerLvl)
		w.Write([]byte("{}"))
	default:
		w.Write([]byte("{}"))
	}
}

func (f *fakeHomeserver) reset() (calls, bodies []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	calls, bodies = f.calls, f.bodies
	f.calls, f.bodies = nil, nil
	return
}

func countPrefix(calls []string, sub string) int {
	n := 0
	for _, c := range calls {
		if strings.Contains(c, sub) {
			n++
		}
	}
	return n
}

// TestMatrixRoomsLifecycle (#2136): room on the first post, posts mirrored
// without contact data, edit, redaction, then lock (used) or removal
// (unused) at the lock date.
func TestMatrixRoomsLifecycle(t *testing.T) {
	setupDedupTestDB(t)
	fake := &fakeHomeserver{}
	hs := httptest.NewServer(fake)
	defer hs.Close()
	config = &Config{Server: ServerConfig{BaseURL: "https://cal.example", MatrixEventRooms: true,
		MatrixHomeserver: hs.URL, MatrixAccessToken: "tok", MatrixRoomLang: "en"}}
	mxState.Lock()
	mxState.botID = ""
	mxState.Unlock()
	db.Exec(matrixEventRoomsDDL)

	now := time.Unix(2_000_000_000, 0)
	end := now.Unix() + 3600
	evID, _, _, err := insertEvent(db, EventInput{Title: "Bal Folk", StartTime: end - 7200, EndTime: end, IsPublished: true})
	if err != nil {
		t.Fatal(err)
	}
	res, err := db.Exec(`INSERT INTO contact_posts (event_id, type, city, persons, message, nickname, email, telegram_username, manage_token, email_verified, expires_at)
		VALUES (?, 'ride_offer', 'Köln', 2, 'Two seats', 'Anna', 'anna@example.org', 'annatg', 'tok1', 1, ?)`, evID, end+86400)
	if err != nil {
		t.Fatal(err)
	}
	postID, _ := res.LastInsertId()

	runMatrixRoomsOnce(now) // creates the room
	calls, bodies := fake.reset()
	if countPrefix(calls, "/createRoom") != 1 {
		t.Fatalf("calls = %v, want one createRoom", calls)
	}
	for i, c := range calls {
		if strings.HasSuffix(c, "/createRoom") {
			for _, want := range []string{`"preset":"public_chat"`, `"world_readable"`, `"@bot:hs":100`} {
				if !strings.Contains(bodies[i], want) {
					t.Errorf("createRoom body lacks %s: %s", want, bodies[i])
				}
			}
			if strings.Contains(bodies[i], "m.room.encryption") {
				t.Error("room must not be encrypted")
			}
		}
	}
	if u, chat := matrixRoomLink(evID, now.Unix()); u != "https://matrix.to/#/%21room:hs" || !chat {
		t.Errorf("matrixRoomLink = %q, %v", u, chat)
	}

	runMatrixRoomsOnce(now) // sends the post
	calls, bodies = fake.reset()
	if countPrefix(calls, "/send/") != 1 {
		t.Fatalf("calls = %v, want one send", calls)
	}
	sent := strings.Join(bodies, "")
	for _, bad := range []string{"anna@example.org", "annatg", "Anna"} {
		if strings.Contains(sent, bad) {
			t.Errorf("room message carries contact data %q: %s", bad, sent)
		}
	}
	if !strings.Contains(sent, "Two seats") || !strings.Contains(sent, "Köln") {
		t.Errorf("room message lacks the post: %s", sent)
	}

	runMatrixRoomsOnce(now) // unchanged: nothing
	if calls, _ = fake.reset(); countPrefix(calls, "/send/")+countPrefix(calls, "/redact/") != 0 {
		t.Errorf("unchanged run made calls: %v", calls)
	}

	db.Exec("UPDATE contact_posts SET message='One seat left' WHERE id=?", postID)
	runMatrixRoomsOnce(now)
	calls, bodies = fake.reset()
	if countPrefix(calls, "/send/") != 1 || !strings.Contains(strings.Join(bodies, ""), "m.replace") {
		t.Errorf("edit: calls %v", calls)
	}

	db.Exec("DELETE FROM contact_posts WHERE id=?", postID)
	runMatrixRoomsOnce(now)
	if calls, _ = fake.reset(); countPrefix(calls, "/redact/") != 1 {
		t.Errorf("delete: calls %v, want one redact", calls)
	}

	// Lock date, someone joined: final message, read-only, invite-only.
	fake.members = []map[string]any{
		{"state_key": "@bot:hs", "content": map[string]string{"membership": "join"}},
		{"state_key": "@guest:other", "content": map[string]string{"membership": "leave"}},
	}
	runMatrixRoomsOnce(time.Unix(mxLockAt(end, 30), 0))
	calls, _ = fake.reset()
	var state string
	db.QueryRow("SELECT state FROM event_matrix_rooms WHERE event_id=?", evID).Scan(&state)
	if state != "locked" || countPrefix(calls, "m.room.join_rules") != 1 || countPrefix(calls, "/directory/list/room/") != 1 {
		t.Errorf("lock: state %q calls %v", state, calls)
	}
	if v, _ := fake.powerLvl["events_default"].(float64); v != 50 {
		t.Errorf("power levels after lock = %v, want events_default 50", fake.powerLvl)
	}
	if u, chat := matrixRoomLink(evID, now.Unix()); u != "" || chat {
		t.Error("locked room still linked")
	}

	// A never-used room is removed instead.
	db.Exec("UPDATE event_matrix_rooms SET state='open' WHERE event_id=?", evID)
	fake.members = []map[string]any{{"state_key": "@bot:hs", "content": map[string]string{"membership": "join"}}}
	runMatrixRoomsOnce(time.Unix(mxLockAt(end, 30), 0))
	calls, _ = fake.reset()
	db.QueryRow("SELECT state FROM event_matrix_rooms WHERE event_id=?", evID).Scan(&state)
	if state != "removed" || countPrefix(calls, "/leave") != 1 || countPrefix(calls, "/forget") != 1 || countPrefix(calls, "/send/") != 0 {
		t.Errorf("remove: state %q calls %v", state, calls)
	}

	// Feature off: nothing at all.
	config.Server.MatrixEventRooms = false
	runMatrixRoomsOnce(now)
	if calls, _ = fake.reset(); len(calls) != 0 {
		t.Errorf("feature off made calls: %v", calls)
	}
}

// TestEnsureMatrixRoomOnClick (#2159): the chat is offered before any board
// post; a click creates the room once, the loop then uses that room.
func TestEnsureMatrixRoomOnClick(t *testing.T) {
	setupDedupTestDB(t)
	fake := &fakeHomeserver{}
	hs := httptest.NewServer(fake)
	defer hs.Close()
	config = &Config{Server: ServerConfig{BaseURL: "https://cal.example", MatrixEventRooms: true,
		MatrixHomeserver: hs.URL, MatrixAccessToken: "tok", MatrixRoomLang: "en"}}
	mxState.Lock()
	mxState.botID = ""
	mxState.Unlock()
	db.Exec(matrixEventRoomsDDL)

	now := time.Now()
	end := now.Unix() + 3600
	evID, _, _, err := insertEvent(db, EventInput{Title: "Bal Folk", StartTime: end - 7200, EndTime: end, IsPublished: true})
	if err != nil {
		t.Fatal(err)
	}
	if u, chat := matrixRoomLink(evID, now.Unix()); u != "" || !chat {
		t.Fatalf("before any room: %q, %v; want chat offered without link", u, chat)
	}
	u, err := ensureMatrixRoom(evID, now)
	if err != nil || u != "https://matrix.to/#/%21room:hs" {
		t.Fatalf("ensureMatrixRoom = %q, %v", u, err)
	}
	if u2, err := ensureMatrixRoom(evID, now); err != nil || u2 != u {
		t.Fatalf("second click = %q, %v", u2, err)
	}
	if calls, _ := fake.reset(); countPrefix(calls, "/createRoom") != 1 {
		t.Fatalf("calls = %v, want exactly one createRoom", calls)
	}
	if link, chat := matrixRoomLink(evID, now.Unix()); link != u || !chat {
		t.Errorf("after click: %q, %v", link, chat)
	}

	// The first board post goes into the clicked room, no second room.
	db.Exec(`INSERT INTO contact_posts (event_id, type, city, persons, message, nickname, email, manage_token, email_verified, expires_at)
		VALUES (?, 'ride_offer', 'Köln', 1, 'Seat', 'Anna', 'anna@example.org', 'tok1', 1, ?)`, evID, end+86400)
	runMatrixRoomsOnce(now)
	if calls, _ := fake.reset(); countPrefix(calls, "/createRoom") != 0 || countPrefix(calls, "/rooms/%21room:hs/send/") != 1 {
		t.Errorf("loop after click: %v", calls)
	}

	// Past the lock date, unpublished, or feature off: no chat, no room.
	old, _, _, _ := insertEvent(db, EventInput{Title: "Old Bal", StartTime: now.Unix() - 40*86400, EndTime: now.Unix() - 39*86400, IsPublished: true})
	draft, _, _, _ := insertEvent(db, EventInput{Title: "Draft Bal", StartTime: end + 86400, EndTime: end + 90000})
	db.Exec("UPDATE events SET is_published=0 WHERE id=?", draft)
	for _, id := range []int{old, draft} {
		if _, chat := matrixRoomLink(id, now.Unix()); chat {
			t.Errorf("event %d: chat offered", id)
		}
		if _, err := ensureMatrixRoom(id, now); !errors.Is(err, errMatrixRoomClosed) {
			t.Errorf("event %d: ensure err = %v", id, err)
		}
	}
	config.Server.MatrixEventRooms = false
	if _, err := ensureMatrixRoom(evID, now); !errors.Is(err, errMatrixRoomsOff) {
		t.Errorf("feature off: %v", err)
	}
	if calls, _ := fake.reset(); countPrefix(calls, "/createRoom") != 0 {
		t.Errorf("unexpected createRoom: %v", calls)
	}
}
