package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

// seedTokenRows fills every hashed token column with a raw value, as a
// database from before #2432 has it.
func seedTokenRows(t *testing.T) {
	t.Helper()
	later := time.Now().Add(time.Hour).Unix()
	for _, q := range []string{
		"INSERT INTO users(id,email,display_name,role) VALUES(8,'v@example.test','V','user')",
		fmt.Sprintf(`INSERT INTO events(id,title,description,start_time,end_time,is_published,suggestion_token,suggestion_token_expires_at)
			VALUES(1,'E','',%d,%d,0,'raw-suggest',%[1]d),(2,'no token','',%[1]d,%[1]d,1,NULL,NULL)`, later, later+60),
		fmt.Sprintf(`INSERT INTO contact_posts(id,event_id,type,city,nickname,email,telegram_username,email_verified,manage_token,expires_at)
			VALUES(1,1,'ride_offer','C','N','n@example.test','',1,'raw-manage',%d),(2,1,'ride_offer','C','T','','tg',0,'raw-tg',%[1]d)`, later),
		fmt.Sprintf(`INSERT INTO contact_requests(id,post_id,sender_email,sender_telegram,message,verify_token,expires_at)
			VALUES(1,1,'s@example.test','','hi','raw-request',%d),(2,1,'s@example.test','','hi','raw-request-tg',%[1]d)`, later),
		fmt.Sprintf(`INSERT INTO bookings(id,event_id,name,email,status,verify_token,expires_at)
			VALUES(1,1,'G','g@example.test','pending','raw-booking',%d)`, later),
		fmt.Sprintf("INSERT INTO verification_tokens(token,user_id,channel,expires_at) VALUES('raw-verify',8,'email',%d)", later),
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

func withTokenTestConfig(t *testing.T) {
	t.Helper()
	old := config
	t.Cleanup(func() { config = old })
	config = &Config{}
	config.Server.BaseURL = "https://dansal.example"
}

// #2432: links sent before the change keep working, the database no longer
// holds the raw value, and a stolen hash opens nothing.
func TestHashStoredTokens(t *testing.T) {
	setupDedupTestDB(t)
	withTokenTestConfig(t)
	seedTokenRows(t)
	migrateDB()
	stored := func() map[string]string {
		out := map[string]string{}
		for _, c := range hashedTokenColumns {
			rows, err := db.Query(fmt.Sprintf("SELECT id, %s FROM %s WHERE %[1]s IS NOT NULL", c.column, c.table))
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var id int
				var v string
				rows.Scan(&id, &v)
				out[fmt.Sprintf("%s#%d", c.table, id)] = v
			}
			rows.Close()
		}
		return out
	}
	first := stored()
	if len(first) != 7 {
		t.Fatalf("token rows: %v", first)
	}
	for k, v := range first {
		if len(v) != 64 || strings.Contains(v, "raw") {
			t.Errorf("%s still holds %q", k, v)
		}
	}
	migrateDB()
	if second := stored(); fmt.Sprint(second) != fmt.Sprint(first) {
		t.Errorf("a second run changed the hashes:\n%v\n%v", first, second)
	}

	call := func(h http.HandlerFunc, method, token string) int {
		r := httptest.NewRequest(method, "/x", nil)
		r.SetPathValue("token", token)
		w := httptest.NewRecorder()
		h(w, r)
		return w.Code
	}
	for _, c := range []struct {
		name, method, raw string
		h                 http.HandlerFunc
	}{
		{"suggestion", "GET", "raw-suggest", getSuggestManageEvent},
		{"board post", "GET", "raw-manage", getContactPostByToken},
		{"board reply", "GET", "raw-request", verifyContactRequest},
		{"booking", "GET", "raw-booking", verifyBooking},
		{"verification", "GET", "raw-verify", consumeVerification},
	} {
		if code := call(c.h, c.method, sha256Hex(c.raw)); code != http.StatusNotFound {
			t.Errorf("%s: the stored hash is accepted as a token (%d)", c.name, code)
		}
		if code := call(c.h, c.method, c.raw); code != http.StatusOK && code != http.StatusNoContent {
			t.Errorf("%s: the old link answers %d", c.name, code)
		}
	}
}

// The bot's /start confirms board posts and replies. It looked up a column
// dropped in #386 and confirmed neither.
func TestTelegramStartConfirmsBoard(t *testing.T) {
	setupDedupTestDB(t)
	withTokenTestConfig(t)
	seedTokenRows(t)
	if err := hashStoredTokens(); err != nil {
		t.Fatal(err)
	}
	start := func(token string) {
		r := httptest.NewRequest("POST", "/telegram/webhook",
			strings.NewReader(fmt.Sprintf(`{"message":{"chat":{"id":42},"text":"/start %s"}}`, token)))
		telegramWebhookHandler(httptest.NewRecorder(), r)
	}
	start("raw-tg")
	var verified int
	var chat string
	db.QueryRow("SELECT email_verified, COALESCE(poster_telegram_chat_id,'') FROM contact_posts WHERE id=2").Scan(&verified, &chat)
	if verified != 1 || chat != "42" {
		t.Errorf("post: verified=%d chat=%q", verified, chat)
	}
	start("raw-request-tg")
	var open int
	db.QueryRow("SELECT COUNT(*) FROM contact_requests WHERE id=2 AND verify_token IS NOT NULL").Scan(&open)
	if open != 0 {
		t.Error("reply was not confirmed")
	}
}

func TestResendManageSendsNewLink(t *testing.T) {
	setupDedupTestDB(t)
	withTokenTestConfig(t)
	seedTokenRows(t)
	if err := hashStoredTokens(); err != nil {
		t.Fatal(err)
	}
	mail := fakeSendmail(t)
	r := httptest.NewRequest("POST", "/", strings.NewReader(`{"email":"N@example.test"}`))
	r.Header.Set("Content-Type", "application/json")
	resendContactManage(httptest.NewRecorder(), r)
	m := regexp.MustCompile(`/contact-posts/manage/([\w-]+)`).FindStringSubmatch(mail("/contact-posts/manage/"))
	status := func(token string) int {
		r := httptest.NewRequest("GET", "/", nil)
		r.SetPathValue("token", token)
		w := httptest.NewRecorder()
		getContactPostByToken(w, r)
		return w.Code
	}
	if m == nil || status(m[1]) != http.StatusOK {
		t.Fatalf("mailed link %v does not work", m)
	}
	if status("raw-manage") != http.StatusNotFound {
		t.Error("the replaced link still works")
	}
}
