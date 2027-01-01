package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// #2381: an expired manage link of a published event offers a clone; a
// clone may skip the email under the conditions in suggest_clone.go.
func TestSuggestCloneFromExpiredLink(t *testing.T) {
	old, oldCfg := db, config
	t.Cleanup(func() { db, config = old, oldCfg })
	conn, err := sql.Open("sqlite3", memDBDSN(""))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	db = conn
	if err := createTables(); err != nil {
		t.Fatal(err)
	}
	migrateDB()
	if instanceTimezone == nil {
		instanceTimezone, _ = time.LoadLocation("Europe/Berlin")
	}
	initSuggestRateLimiters(1000, 1000)
	config = &Config{SMTP: SMTPConfig{Host: "smtp.example.test"},
		Server: ServerConfig{MaxOpenTokensPerAddress: 5, MaxOpenSuggestionsPerVenue: 24, SuggestCloneMonths: 12}}
	fakeSendmail(t)

	mustExec := func(q string, args ...any) int64 {
		t.Helper()
		res, err := db.Exec(q, args...)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	loc := mustExec("INSERT INTO locations (location, town, latitude, longitude) VALUES ('Tanzhaus', 'Köln', 50.9, 6.9)")
	dance := mustExec("INSERT INTO dances (name, slug) VALUES ('Scottish', 'scottish')")
	band := mustExec("INSERT INTO musicians (bandname) VALUES ('Duo X')")
	// oldEvent: ended `ago`, link expired 3 days later.
	oldEvent := func(token, via string, published bool, ago time.Duration) int64 {
		end := time.Now().Add(-ago)
		id := mustExec(`INSERT INTO events (title, description, start_time, end_time, location_id, is_published, url,
			suggester_email, suggester_name, contact_email, suggestion_token, suggestion_token_expires_at, suggestion_token_via, short_code)
			VALUES ('Einfach tanzen', 'Jeden Monat', ?, ?, ?, ?, 'https://example.org/tanzen', 'orga@example.test', 'Orga', 'kontakt@example.test', ?, ?, ?, ?)`,
			end.Add(-3*time.Hour).Unix(), end.Unix(), loc, published, sha256Hex(token), end.Add(72*time.Hour).Unix(), via, "sc"+token)
		mustExec("INSERT INTO event_tags (event_id, tag) VALUES (?, 'bal-folk')", id)
		mustExec("INSERT INTO event_dances (event_id, dance_id) VALUES (?, ?)", id, dance)
		mustExec("INSERT INTO event_musicians (event_id, musician_id) VALUES (?, ?)", id, band)
		return id
	}
	month := 30 * 24 * time.Hour
	src := oldEvent("tok-old", "email", true, 3*month)
	oldEvent("tok-draft", "email", false, 3*month)
	oldEvent("tok-api", "api", true, 3*month)
	oldEvent("tok-legacy", "", true, 3*month)
	oldEvent("tok-ancient", "email", true, 13*month)

	manage := func(token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/events/suggest/manage/"+token, nil)
		r.SetPathValue("token", token)
		rec := httptest.NewRecorder()
		getSuggestManageEvent(rec, r)
		return rec
	}
	expired := func(token string) SuggestExpired {
		t.Helper()
		rec := manage(token)
		if rec.Code != http.StatusGone {
			t.Fatalf("%s: status %d, want 410: %s", token, rec.Code, rec.Body.String())
		}
		var e SuggestExpired
		json.Unmarshal(rec.Body.Bytes(), &e)
		return e
	}
	suggest := func(cloneOf, email string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(SuggestRequest{Title: "Einfach tanzen", Email: email, CloneOf: cloneOf,
			StartTime: time.Now().In(instanceTimezone).AddDate(0, 0, 17).Format(time.RFC3339),
			Location:  EventLocationRequest{Location: "Tanzhaus", Town: "Köln"}})
		r := httptest.NewRequest(http.MethodPost, "/api/v1/events/suggest", bytes.NewReader(body))
		r.RemoteAddr = "203.0.113.7:1"
		rec := httptest.NewRecorder()
		suggestHandler(rec, r)
		return rec
	}

	t.Run("410 carries the public fields only", func(t *testing.T) {
		rec := manage("tok-old")
		e := expired("tok-old")
		c := e.Clone
		if c.Title != "Einfach tanzen" || c.URL != "https://example.org/tanzen" || c.Location == nil || c.Location.Location != "Tanzhaus" ||
			len(c.Tags) != 1 || len(c.DanceIDs) != 1 || len(c.Musicians) != 1 || c.Musicians[0] != "Duo X" {
			t.Errorf("clone fields: %+v", c)
		}
		if !e.EmailOptional || e.ErrorCode != errCodeTokenExpired {
			t.Errorf("email_optional %v, code %q", e.EmailOptional, e.ErrorCode)
		}
		for _, leak := range []string{"orga@example.test", "kontakt@example.test", "\"Orga\"", "start_time", "tok-old"} {
			if strings.Contains(rec.Body.String(), leak) {
				t.Errorf("410 body contains %s: %s", leak, rec.Body.String())
			}
		}
	})
	t.Run("unpublished or unknown: 404", func(t *testing.T) {
		for _, tok := range []string{"tok-draft", "nope"} {
			if rec := manage(tok); rec.Code != http.StatusNotFound {
				t.Errorf("%s: status %d, want 404", tok, rec.Code)
			}
		}
	})
	t.Run("email required unless every condition holds", func(t *testing.T) {
		for _, tok := range []string{"tok-api", "tok-legacy", "tok-ancient"} {
			if expired(tok).EmailOptional {
				t.Errorf("%s: email_optional true", tok)
			}
			if rec := suggest(tok, ""); rec.Code != http.StatusBadRequest {
				t.Errorf("%s clone without email: status %d, want 400", tok, rec.Code)
			}
		}
	})
	t.Run("clone without email lands unpublished; second one the same day needs the email", func(t *testing.T) {
		if rec := suggest("tok-old", ""); rec.Code != http.StatusAccepted {
			t.Fatalf("clone: %d %s", rec.Code, rec.Body.String())
		}
		var pub bool
		var cloneOf sql.NullInt64
		var email string
		db.QueryRow("SELECT is_published, clone_of_id, COALESCE(suggester_email,'') FROM events WHERE clone_of_id IS NOT NULL").Scan(&pub, &cloneOf, &email)
		if pub || cloneOf.Int64 != src || email != "" {
			t.Errorf("clone stored published=%v clone_of=%v email=%q", pub, cloneOf, email)
		}
		if expired("tok-old").EmailOptional {
			t.Error("email still optional after today's clone")
		}
		if rec := suggest("tok-old", ""); rec.Code != http.StatusBadRequest {
			t.Errorf("second clone without email: %d, want 400", rec.Code)
		}
		if rec := suggest("tok-old", "orga@example.test"); rec.Code != http.StatusAccepted {
			t.Errorf("second clone with email: %d %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("a valid link still edits", func(t *testing.T) {
		mustExec("UPDATE events SET suggestion_token_expires_at = ? WHERE suggestion_token = ?", time.Now().Add(time.Hour).Unix(), sha256Hex("tok-api"))
		if rec := manage("tok-api"); rec.Code != http.StatusOK {
			t.Errorf("valid link: %d", rec.Code)
		}
	})
}
