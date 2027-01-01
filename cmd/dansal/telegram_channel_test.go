package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeTelegram is a Bot API stand-in recording every call.
type fakeTelegram struct {
	mu      sync.Mutex
	calls   []fakeTGCall
	nextMsg int64
	member  string // getChatMember status
	fail    map[string]string
}

type fakeTGCall struct {
	Method  string
	Payload map[string]any
}

func (f *fakeTelegram) byMethod(m string) []fakeTGCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeTGCall
	for _, c := range f.calls {
		if c.Method == m {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeTelegram) reset() {
	f.mu.Lock()
	f.calls = nil
	f.mu.Unlock()
}

func startFakeTelegram(t *testing.T) *fakeTelegram {
	t.Helper()
	f := &fakeTelegram{nextMsg: 100, member: "member", fail: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		var p map[string]any
		json.NewDecoder(r.Body).Decode(&p)
		f.mu.Lock()
		f.calls = append(f.calls, fakeTGCall{method, p})
		var result any = true
		switch method {
		case "sendMessage":
			f.nextMsg++
			result = map[string]any{"message_id": f.nextMsg}
		case "getMe":
			result = map[string]any{"id": 42}
		case "getChat":
			result = map[string]any{"type": "supergroup"}
		case "getChatMember":
			result = map[string]any{"status": f.member}
		}
		desc, failing := f.fail[method]
		f.mu.Unlock()
		if failing {
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": 400, "description": desc})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": result})
	}))
	oldBase, oldSleep := telegramAPIBase, tgSleep
	telegramAPIBase, tgSleep = srv.URL, func(time.Duration) {}
	t.Cleanup(func() {
		srv.Close()
		telegramAPIBase, tgSleep = oldBase, oldSleep
		tgState.Lock()
		tgState.pausedUntil = map[string]time.Time{}
		tgState.chats = map[string]*tgChatStatus{}
		tgState.Unlock()
	})
	return f
}

func tgBerlin(t *testing.T) {
	t.Helper()
	old := instanceTZ.Load()
	setInstanceLoc(mustLocation("Europe/Berlin"))
	t.Cleanup(func() { setInstanceLoc(old) })
}

func at(t *testing.T, s string) int64 {
	t.Helper()
	tm, err := time.ParseInLocation("2006-01-02 15:04", s, instanceLoc())
	if err != nil {
		t.Fatal(err)
	}
	return tm.Unix()
}

func TestTgWhen(t *testing.T) {
	tgBerlin(t)
	for _, c := range []struct{ lang, start, end, want string }{
		{"de", "2026-12-05 20:00", "2026-12-05 23:00", "Sa 05.12.2026 20:00–23:00"},
		{"en", "2026-12-05 20:00", "2026-12-06 02:00", "Sat 05.12.2026 20:00–02:00"},
		{"de", "2026-12-04 18:00", "2026-12-06 14:00", "Fr 04.12.2026 – So 06.12.2026"},
		{"nl", "2026-12-05 20:00", "", "za 05.12.2026 20:00"},
	} {
		var end int64
		if c.end != "" {
			end = at(t, c.end)
		}
		if got := tgWhen(c.lang, at(t, c.start), end); got != c.want {
			t.Errorf("tgWhen(%s %s–%s) = %q, want %q", c.lang, c.start, c.end, got, c.want)
		}
	}
}

func TestTgEventText(t *testing.T) {
	tgBerlin(t)
	setConf(&Config{Server: ServerConfig{BaseURL: "https://cal.example"}})
	e := tgEvent{ID: 7, Title: "Bal <b>& Co</b>", Start: at(t, "2026-12-05 20:00"), End: at(t, "2026-12-05 23:00"),
		Venue: "Kulturhaus (Saal)", Town: "Kassel", Tags: []string{"bal-folk", "fest-noz"}}
	extra := map[string][]string{"bal-folk": {"Balfolk", "Folkbal"}}
	got := tgEventText(e, "de", extra)
	want := "<b>Bal &lt;b&gt;&amp; Co&lt;/b&gt;</b>\n📅 Sa 05.12.2026 20:00–23:00\n📍 Kulturhaus (Saal), Kassel\n#BalFolk #FestNoz #Folkbal\nhttps://cal.example/events/7"
	if got != want {
		t.Errorf("text =\n%s\nwant\n%s", got, want)
	}
	if strings.Contains(got, "#bal-folk") {
		t.Error("hashtag with hyphen")
	}
	e.Cancelled = true
	if c := tgEventText(e, "en", nil); !strings.HasPrefix(c, "❌ <b>CANCELLED:</b> <s>Bal &lt;b&gt;") {
		t.Errorf("cancelled text = %q", c)
	}
	e.Venue, e.Town = "Kassel", "kassel"
	if c := tgEventText(e, "de", nil); !strings.Contains(c, "📍 Kassel\n") {
		t.Errorf("town equal to venue should appear once: %q", c)
	}
}

func TestPlanTelegram(t *testing.T) {
	tgBerlin(t)
	setConf(&Config{Server: ServerConfig{BaseURL: "https://cal.example"}})
	now := at(t, "2026-12-01 12:00")
	inst := tgTarget{Key: "instance", ChatID: "-1001", Lang: "de"}
	org := tgTarget{Key: "org:5", ChatID: "-1005", Lang: "en", OrgID: 5}
	ev := func(id, orgID int, cancelled bool) tgEvent {
		return tgEvent{ID: id, Title: "E" + string(rune('0'+id)), Start: at(t, "2026-12-05 20:00"), OrgID: orgID, Cancelled: cancelled}
	}
	text := func(e tgEvent, lang string) string { return tgEventText(e, lang, nil) }
	none := func(int) (bool, bool, int64) { return false, false, 0 }
	kinds := func(acts []tgAction) map[string]tgActionKind {
		m := map[string]tgActionKind{}
		for _, a := range acts {
			m[strings.Join([]string{string(rune('0' + a.EventID)), a.ChatID}, "|")] = a.Kind
		}
		return m
	}

	// New events: instance chat for every event, plus the org chat for the org's.
	acts := planTelegram([]tgTarget{inst, org}, []tgEvent{ev(1, 0, false), ev(2, 5, false), ev(3, 0, true)}, map[string]tgPostRow{}, nil, now, none)
	got := kinds(acts)
	if len(got) != 3 || got["1|-1001"] != tgNew || got["2|-1001"] != tgNew || got["2|-1005"] != tgNew {
		t.Errorf("new: %v", got)
	}
	for _, a := range acts {
		if a.EventID == 2 && a.ChatID == "-1005" && !strings.Contains(a.Text, "📅 Sat") {
			t.Errorf("org chat should use its language: %q", a.Text)
		}
	}

	// Same chat for instance and org: one post only.
	same := tgTarget{Key: "org:5", ChatID: "-1001", Lang: "en", OrgID: 5}
	if acts := planTelegram([]tgTarget{inst, same}, []tgEvent{ev(2, 5, false)}, map[string]tgPostRow{}, nil, now, none); len(acts) != 1 {
		t.Errorf("shared chat: %d actions", len(acts))
	}

	e1, e1c := ev(1, 0, false), ev(1, 0, true)
	row := func(state, hash string) map[string]tgPostRow {
		return map[string]tgPostRow{"1|-1001": {EventID: 1, ChatID: "-1001", MessageID: 9, State: state, Hash: hash, Title: "E1", Start: e1.Start}}
	}
	cases := []struct {
		name  string
		ev    []tgEvent
		posts map[string]tgPostRow
		look  func(int) (bool, bool, int64)
		want  tgActionKind
		n     int
	}{
		{"skipped stays quiet", []tgEvent{e1}, row("skipped", ""), none, 0, 0},
		{"gone is not reposted", []tgEvent{e1}, row("gone", ""), none, 0, 0},
		{"unchanged", []tgEvent{e1}, row("open", tgHash(text(e1, "de"))), none, 0, 0},
		{"changed → edit", []tgEvent{e1}, row("open", "old"), none, tgEdit, 1},
		{"cancelled → cancel", []tgEvent{e1c}, row("open", tgHash(text(e1, "de"))), none, tgCancel, 1},
		{"uncancelled → edit", []tgEvent{e1}, row("cancelled", tgHash(text(e1c, "de"))), none, tgEdit, 1},
		{"republished after removal → new", []tgEvent{e1}, row("closed", "x"), none, tgNew, 1},
		{"deleted → removed note", nil, row("open", "x"), none, tgClose, 1},
		{"unpublished → removed note", nil, row("open", "x"), func(int) (bool, bool, int64) { return true, false, e1.Start }, tgClose, 1},
		{"moved → moved note", nil, row("open", "x"), func(int) (bool, bool, int64) { return true, true, e1.Start }, tgClose, 1},
		{"started → forget", nil, row("open", "x"), func(int) (bool, bool, int64) { return true, true, now - 60 }, tgForget, 1},
	}
	for _, c := range cases {
		acts := planTelegram([]tgTarget{inst}, c.ev, c.posts, nil, now, c.look)
		if len(acts) != c.n || (c.n == 1 && acts[0].Kind != c.want) {
			t.Errorf("%s: got %+v", c.name, acts)
			continue
		}
		if c.n == 1 && c.want == tgCancel && !strings.Contains(acts[0].Notice, "E1 am Sa 05.12.2026 20:00 ist abgesagt.") {
			t.Errorf("%s: notice %q", c.name, acts[0].Notice)
		}
		if c.name == "moved → moved note" && !strings.Contains(acts[0].Text, "anderen Veranstalter") {
			t.Errorf("moved text %q", acts[0].Text)
		}
	}

	// A post in a chat that is no longer enabled is left alone.
	if acts := planTelegram([]tgTarget{org}, nil, row("open", "x"), nil, now, none); len(acts) != 0 {
		t.Errorf("inactive chat touched: %+v", acts)
	}
}

// TestTelegramChannelEndToEnd runs the loop against an in-memory DB and a
// fake Bot API: no backfill, post, edit, cancel (+ notice), removal.
func TestTelegramChannelEndToEnd(t *testing.T) {
	setupDedupTestDB(t)
	tgBerlin(t)
	fake := startFakeTelegram(t)
	setConf(&Config{Server: ServerConfig{BaseURL: "https://cal.example", TelegramBotToken: "T",
		TelegramChannelChatID: "-1001", TelegramChannelLang: "de", TelegramChannelEnabled: true}})
	now := time.Now()
	future := now.Add(48 * time.Hour).Unix()
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	mustExec("INSERT INTO events(id, title, start_time, end_time, is_published) VALUES(1,'Old ball',?,?,1)", future, future+3600)

	runTelegramOnce(now)
	if n := len(fake.byMethod("sendMessage")); n != 0 {
		t.Fatalf("backfilled %d events published before the group was enabled", n)
	}

	mustExec("INSERT INTO events(id, title, start_time, end_time, is_published) VALUES(2,'New ball',?,?,1)", future, future+3600)
	mustExec("INSERT INTO events(id, title, start_time, end_time, is_published) VALUES(3,'Draft',?,?,0)", future, future+3600)
	runTelegramOnce(now)
	sent := fake.byMethod("sendMessage")
	if len(sent) != 1 || !strings.Contains(sent[0].Payload["text"].(string), "<b>New ball</b>") || sent[0].Payload["chat_id"] != "-1001" {
		t.Fatalf("post: %+v", sent)
	}

	fake.reset()
	runTelegramOnce(now)
	if len(fake.calls) != 0 {
		t.Fatalf("idle run made calls: %+v", fake.calls)
	}

	mustExec("UPDATE events SET title='New ball (2nd edition)' WHERE id=2")
	runTelegramOnce(now)
	if ed := fake.byMethod("editMessageText"); len(ed) != 1 || ed[0].Payload["message_id"].(float64) != 101 {
		t.Fatalf("edit: %+v", fake.calls)
	}

	fake.reset()
	mustExec("UPDATE events SET is_cancelled=1 WHERE id=2")
	runTelegramOnce(now)
	ed, sent := fake.byMethod("editMessageText"), fake.byMethod("sendMessage")
	if len(ed) != 1 || !strings.Contains(ed[0].Payload["text"].(string), "ABGESAGT") || len(sent) != 1 ||
		!strings.Contains(sent[0].Payload["text"].(string), "ist abgesagt") {
		t.Fatalf("cancel: %+v", fake.calls)
	}

	fake.reset()
	mustExec("DELETE FROM events WHERE id=2")
	runTelegramOnce(now)
	if ed := fake.byMethod("editMessageText"); len(ed) != 1 || !strings.Contains(ed[0].Payload["text"].(string), "nicht mehr im Kalender") {
		t.Fatalf("removal: %+v", fake.calls)
	}
	fake.reset()
	runTelegramOnce(now)
	if len(fake.calls) != 0 {
		t.Fatalf("closed post touched again: %+v", fake.calls)
	}

	// Disable and re-enable: events published meanwhile are not backfilled.
	conf().Server.TelegramChannelEnabled = false
	runTelegramOnce(now)
	mustExec("INSERT INTO events(id, title, start_time, end_time, is_published) VALUES(4,'While off',?,?,1)", future, future+3600)
	conf().Server.TelegramChannelEnabled = true
	runTelegramOnce(now)
	if n := len(fake.byMethod("sendMessage")); n != 0 {
		t.Fatalf("re-enable backfilled %d", n)
	}
}

// TestTelegramOrgGroup (#1945): an org's events go to its own group too; a
// transfer leaves a "moved" note in the old group and posts in the new one.
func TestTelegramOrgGroup(t *testing.T) {
	setupDedupTestDB(t)
	tgBerlin(t)
	fake := startFakeTelegram(t)
	setConf(&Config{Server: ServerConfig{BaseURL: "https://cal.example", TelegramBotToken: "T"}})
	now := time.Now()
	future := now.Add(48 * time.Hour).Unix()
	db.Exec("INSERT INTO organizations(id, name, telegram_chat_id, telegram_enabled, telegram_lang) VALUES(5,'A','-1005',1,'en'),(6,'B','-1006',1,'')")
	runTelegramOnce(now) // enable both, nothing to seed
	db.Exec("INSERT INTO events(id, title, start_time, end_time, is_published, organization_id) VALUES(1,'Ball',?,?,1,5)", future, future+3600)
	runTelegramOnce(now)
	if s := fake.byMethod("sendMessage"); len(s) != 1 || s[0].Payload["chat_id"] != "-1005" {
		t.Fatalf("org post: %+v", s)
	}
	fake.reset()
	db.Exec("UPDATE events SET organization_id=6 WHERE id=1")
	runTelegramOnce(now)
	ed, sent := fake.byMethod("editMessageText"), fake.byMethod("sendMessage")
	if len(ed) != 1 || ed[0].Payload["chat_id"] != "-1005" || !strings.Contains(ed[0].Payload["text"].(string), "another organizer") ||
		len(sent) != 1 || sent[0].Payload["chat_id"] != "-1006" {
		t.Fatalf("transfer: %+v", fake.calls)
	}
}

func TestTelegramRateLimitPauses(t *testing.T) {
	setupDedupTestDB(t)
	tgBerlin(t)
	fake := startFakeTelegram(t)
	setConf(&Config{Server: ServerConfig{BaseURL: "https://cal.example", TelegramBotToken: "T",
		TelegramChannelChatID: "-1001", TelegramChannelEnabled: true}})
	now := time.Now()
	runTelegramOnce(now)
	future := now.Add(48 * time.Hour).Unix()
	for i := 1; i <= telegramPerChatPerRun+5; i++ {
		db.Exec("INSERT INTO events(id, title, start_time, end_time, is_published) VALUES(?,?,?,?,1)", i, "E", future, future)
	}
	runTelegramOnce(now)
	if n := len(fake.byMethod("sendMessage")); n != telegramPerChatPerRun {
		t.Fatalf("sent %d in one run, want the cap %d", n, telegramPerChatPerRun)
	}
	fake.reset()
	fake.fail["sendMessage"] = "Too Many Requests: retry after 30"
	runTelegramOnce(now)
	if n := len(fake.byMethod("sendMessage")); n != 1 {
		t.Fatalf("after an error the chat must pause: %d calls", n)
	}
	if st := telegramChatStatus("-1001"); st.LastError == "" {
		t.Error("error not recorded for the status page")
	}
}

func TestVerifyTelegramChat(t *testing.T) {
	fake := startFakeTelegram(t)
	setConf(&Config{Server: ServerConfig{TelegramBotToken: "T"}})
	if err := verifyTelegramChat("T", "-1001234567890"); err != nil {
		t.Errorf("member: %v", err)
	}
	fake.member = "left"
	if err := verifyTelegramChat("T", "-1001234567890"); err == nil {
		t.Error("a bot that left must fail")
	}
	if err := verifyTelegramChat("T", "not a chat"); err == nil {
		t.Error("bad chat id accepted")
	}
}

func TestOrgTelegramEndpoints(t *testing.T) {
	setupDedupTestDB(t)
	fake := startFakeTelegram(t)
	setConf(&Config{Server: ServerConfig{TelegramBotToken: "T", TelegramBotName: "dansalbot"}})
	db.Exec("INSERT INTO users(id, email, password_hash, role) VALUES(10,'m@x','x','user'),(11,'o@x','x','user')")
	db.Exec("INSERT INTO organizations(id, name, updated_at) VALUES(5,'Folk e.V.',123)")
	db.Exec("INSERT INTO organization_members(organization_id, user_id) VALUES(5,10)")
	call := func(h http.HandlerFunc, method string, uid int, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/api/v1/organizations/5/telegram", strings.NewReader(body))
		r.SetPathValue("id", "5")
		r.Header.Set("X-User-ID", strconv.Itoa(uid))
		r.Header.Set("X-User-Role", RoleUser)
		rec := httptest.NewRecorder()
		h(rec, r)
		return rec
	}
	if rec := call(getOrgTelegram, "GET", 11, ""); rec.Code != http.StatusForbidden {
		t.Errorf("non-member GET: %d", rec.Code)
	}
	rec := call(getOrgTelegram, "GET", 10, "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"available":true`) || !strings.Contains(rec.Body.String(), `"bot_name":"dansalbot"`) {
		t.Errorf("member GET: %d %s", rec.Code, rec.Body)
	}

	fake.member = "left"
	if rec := call(putOrgTelegram, "PUT", 10, `{"chat_id":"-1001234567890","enabled":true}`); rec.Code != 400 || !strings.Contains(rec.Body.String(), "not allowed to post") {
		t.Errorf("refused chat saved: %d %s", rec.Code, rec.Body)
	}
	fake.member = "administrator"
	if rec := call(putOrgTelegram, "PUT", 10, `{"chat_id":"-1001234567890","enabled":true,"lang":"xx"}`); rec.Code != 400 {
		t.Errorf("bad language: %d", rec.Code)
	}
	rec = call(putOrgTelegram, "PUT", 10, `{"chat_id":"-1001234567890","enabled":true,"lang":"nl"}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"enabled":true`) {
		t.Fatalf("save: %d %s", rec.Code, rec.Body)
	}
	var chat, lang string
	var enabled int
	var updated int64
	db.QueryRow("SELECT telegram_chat_id, telegram_enabled, telegram_lang, updated_at FROM organizations WHERE id=5").Scan(&chat, &enabled, &lang, &updated)
	if chat != "-1001234567890" || enabled != 1 || lang != "nl" {
		t.Errorf("stored %q %d %q", chat, enabled, lang)
	}
	if updated != 123 {
		t.Errorf("updated_at changed to %d: would break the org form's If-Match", updated)
	}
	// Re-saving the same enabled chat does not verify (or greet) again.
	fake.reset()
	call(putOrgTelegram, "PUT", 10, `{"chat_id":"-1001234567890","enabled":true,"lang":"de"}`)
	if n := len(fake.byMethod("getChatMember")); n != 0 {
		t.Errorf("unchanged chat re-verified (%d calls)", n)
	}
}

func TestAdminTelegramSetChannel(t *testing.T) {
	fake := startFakeTelegram(t)
	setConf(&Config{Server: ServerConfig{TelegramBotToken: "T"}})
	fake.member = "kicked"
	if r := adminTelegramSet(adminRequest{TelegramChannel: &telegramChannelSettings{ChatID: "-1001234567890", Enabled: true}}); r.OK {
		t.Fatal("refused chat accepted")
	}
	if conf().Server.TelegramChannelEnabled {
		t.Fatal("setting applied despite refusal")
	}
	fake.member = "member"
	if r := adminTelegramSet(adminRequest{TelegramChannel: &telegramChannelSettings{ChatID: "-1001234567890", Lang: "fr", Enabled: true}}); !r.OK {
		t.Fatalf("set: %s", r.Error)
	}
	s := conf().Server
	if s.TelegramChannelChatID != "-1001234567890" || s.TelegramChannelLang != "fr" || !s.TelegramChannelEnabled {
		t.Errorf("config = %+v", s)
	}
	data := adminTelegramGet().Data.(map[string]any)
	if ch := data["channel"].(telegramChannelSettings); ch.ChatID != "-1001234567890" || ch.Status == nil {
		t.Errorf("telegram-get channel = %+v", ch)
	}
}
