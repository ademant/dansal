package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseSuggestSpans(t *testing.T) {
	if instanceTimezone == nil {
		instanceTimezone, _ = time.LoadLocation("Europe/Berlin")
	}
	today := startOfTodayUnix()
	day := func(d int, hm string) string {
		return time.Now().In(instanceTimezone).AddDate(0, 0, d).Format("2006-01-02") + "T" + hm + ":00"
	}
	for _, tc := range []struct {
		name      string
		req       SuggestRequest
		wantN     int
		wantField string
		wantCode  string
	}{
		{"single date", SuggestRequest{StartTime: day(3, "20:00")}, 1, "", ""},
		{"single past date keeps its field", SuggestRequest{StartTime: day(-3, "20:00")}, 0, "start_time", "invalid"},
		{"three dates", SuggestRequest{Dates: []SuggestDate{{StartTime: day(9, "20:00")}, {StartTime: day(2, "20:00")}, {StartTime: day(16, "20:00")}}}, 3, "", ""},
		{"one past date names it", SuggestRequest{Dates: []SuggestDate{{StartTime: day(9, "20:00")}, {StartTime: day(-2, "20:00")}}}, 0, "dates[1].start_time", "invalid"},
		{"an empty date", SuggestRequest{Dates: []SuggestDate{{StartTime: day(9, "20:00")}, {}}}, 0, "dates[1].start_time", "required"},
		{"two dates on one evening", SuggestRequest{Dates: []SuggestDate{{StartTime: day(9, "20:00")}, {StartTime: day(9, "21:00")}}}, 0, "dates[1].start_time", "duplicate"},
		{"too many dates", SuggestRequest{Dates: make([]SuggestDate, maxSuggestDates+1)}, 0, "dates", "invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spans, fe := parseSuggestSpans(tc.req, today)
			if tc.wantField != "" {
				if fe == nil || fe.Field != tc.wantField || fe.Code != tc.wantCode {
					t.Fatalf("got %+v, want field %s code %s", fe, tc.wantField, tc.wantCode)
				}
				if strings.HasPrefix(fe.Field, "dates[") && !strings.Contains(fe.Msg, "date 2") {
					t.Errorf("message does not name the date: %q", fe.Msg)
				}
				return
			}
			if fe != nil || len(spans) != tc.wantN {
				t.Fatalf("got %d spans, %+v", len(spans), fe)
			}
			for i := 1; i < len(spans); i++ {
				if spans[i].Start <= spans[i-1].Start {
					t.Error("spans not in date order")
				}
			}
			if spans[0].End != spans[0].Start+3600 {
				t.Error("no end time: not one hour after the start")
			}
		})
	}
	if got := shiftEntryDate("2027-03-30", 7); got != "2027-04-06" {
		t.Errorf("shiftEntryDate: %s", got)
	}
	if got := shiftEntryDate("", 7); got != "" {
		t.Errorf("shiftEntryDate empty: %q", got)
	}
}

// TestSuggestSeveralDates drives #2383 through suggestHandler.
func TestSuggestSeveralDates(t *testing.T) {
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
		Server: ServerConfig{MaxOpenTokensPerAddress: 5, MaxOpenSuggestionsPerVenue: 24, ImagesDir: t.TempDir(), ImageFormat: "jpeg",
			ImageXMax: 1024, ImageYMax: 1024, MaxBodyBytes: 10 << 20}}
	waitMail := fakeSendmail(t)

	lat, lon := 52.5, 13.4
	hall := EventLocationRequest{Location: "Season Hall", Town: "Town", Latitude: &lat, Longitude: &lon}
	date := func(d int) string {
		return time.Now().In(instanceTimezone).AddDate(0, 0, d).Format("2006-01-02") + "T20:00:00"
	}
	post := func(req SuggestRequest) *httptest.ResponseRecorder {
		t.Helper()
		body, _ := json.Marshal(req)
		r := httptest.NewRequest(http.MethodPost, "/api/v1/events/suggest", bytes.NewReader(body))
		r.RemoteAddr = "203.0.113.20:1"
		rec := httptest.NewRecorder()
		suggestHandler(rec, r)
		return rec
	}
	count := func(q string, args ...any) int {
		var n int
		if err := db.QueryRow(q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	season := func(title, email string, n int) SuggestRequest {
		req := SuggestRequest{Title: title, Email: email, Location: hall, Tags: []string{"bal-folk"},
			Musicians: []string{"Duo Season"}, Timetable: []TimetableEntryRequest{{StartTime: "20:00", EndTime: "21:00", Title: "Intro", EntryDate: date(7)[:10]}}}
		for i := range n {
			req.Dates = append(req.Dates, SuggestDate{StartTime: date(7 * (i + 1)), EndTime: date(7 * (i + 1))[:11] + "23:30:00"})
		}
		return req
	}

	// A published event on the second date: that date alone is flagged.
	db.Exec(`INSERT INTO events (title, start_time, end_time, is_published, location_id)
		VALUES ('Season Ball', ?, ?, 1, NULL)`, mustUnix(t, date(14)), mustUnix(t, date(14))+3600)

	// 12 dates: 12 events, one group, one mail, one rate-limit hit.
	initSuggestRateLimiters(1, 1000)
	rec := post(season("Season Ball", "season@example.test", 12))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("12 dates: %d %s", rec.Code, rec.Body.String())
	}
	var resp SuggestResponse
	json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp.Count != 12 || *resp.VenueRemaining != 12 || *resp.Remaining != 4 {
		t.Errorf("response %+v (venue %d, venues %d)", resp, *resp.VenueRemaining, *resp.Remaining)
	}
	if resp.Token != "" || resp.Tokens != nil {
		t.Error("anonymous send got the manage tokens")
	}
	if n := count("SELECT COUNT(*) FROM events WHERE suggester_email = 'season@example.test'"); n != 12 {
		t.Fatalf("%d events, want 12", n)
	}
	var first, groups int
	db.QueryRow("SELECT MIN(id), COUNT(DISTINCT suggestion_group_id) FROM events WHERE suggester_email = 'season@example.test'").Scan(&first, &groups)
	if groups != 1 || count("SELECT COUNT(*) FROM events WHERE suggestion_group_id = ?", first) != 12 {
		t.Errorf("group: %d groups, first %d", groups, first)
	}
	if n := count("SELECT COUNT(DISTINCT suggestion_token) FROM events WHERE suggestion_group_id = ?", first); n != 12 {
		t.Errorf("%d distinct manage tokens, want 12", n)
	}
	if n := count("SELECT COUNT(*) FROM events WHERE suggestion_group_id = ? AND location_id = (SELECT id FROM locations WHERE location = 'Season Hall') AND suggested_location_id = location_id", first); n != 12 {
		t.Errorf("%d events share the new venue and its check, want 12", n)
	}
	for _, q := range []string{
		"SELECT COUNT(*) FROM event_tags t JOIN events e ON e.id = t.event_id WHERE e.suggestion_group_id = ? AND t.tag = 'bal-folk'",
		"SELECT COUNT(*) FROM event_musicians m JOIN events e ON e.id = m.event_id WHERE e.suggestion_group_id = ?",
		"SELECT COUNT(*) FROM timetable_entries x JOIN events e ON e.id = x.event_id WHERE e.suggestion_group_id = ?",
	} {
		if n := count(q, first); n != 12 {
			t.Errorf("%s: %d, want 12", q[:60], n)
		}
	}
	// The timetable day moves with each date.
	var lastDay string
	db.QueryRow("SELECT x.entry_date FROM timetable_entries x JOIN events e ON e.id = x.event_id WHERE e.suggestion_group_id = ? ORDER BY e.start_time DESC LIMIT 1", first).Scan(&lastDay)
	if lastDay != date(84)[:10] {
		t.Errorf("last date's timetable day %s, want %s", lastDay, date(84)[:10])
	}
	if n := count("SELECT COUNT(*) FROM events WHERE suggestion_group_id = ? AND needs_duplicate_review = 1", first); n != 1 {
		t.Errorf("%d flagged dates, want 1 (the second)", n)
	}
	var flaggedStart int64
	db.QueryRow("SELECT start_time FROM events WHERE suggestion_group_id = ? AND needs_duplicate_review = 1", first).Scan(&flaggedStart)
	if flaggedStart != mustUnix(t, date(14)) {
		t.Error("the flagged date is not the one already listed")
	}
	mail := waitMail("/events/suggest/manage/")
	if n := strings.Count(mail, "/events/suggest/manage/"); n != 12 {
		t.Errorf("mail has %d manage links, want 12", n)
	}
	if !strings.Contains(mail, "12 dates") {
		t.Error("mail does not say how many dates")
	}
	// The same visitor's next request hits the rate limit: the send was one.
	if rec := post(season("Other", "season2@example.test", 1)); rec.Code != http.StatusTooManyRequests {
		t.Errorf("second request: %d, want 429 (limit 1)", rec.Code)
	}
	initSuggestRateLimiters(1000, 1000)

	// One past date: nothing stored.
	before := count("SELECT COUNT(*) FROM events")
	req := season("Past Season", "past@example.test", 3)
	req.Dates[2].StartTime = date(-5)
	if rec := post(req); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"dates[2].start_time"`) {
		t.Errorf("past date: %d %s", rec.Code, rec.Body.String())
	}
	if count("SELECT COUNT(*) FROM events") != before {
		t.Error("a send with a past date stored events")
	}

	// Over the per-venue limit: nothing stored, the number still allowed
	// in the answer (12 of 24 used).
	locs := count("SELECT COUNT(*) FROM locations")
	rec = post(season("Season Ball 2", "season@example.test", 13))
	var refusal struct {
		Code string `json:"error_code"`
		Left *int   `json:"venue_remaining"`
	}
	json.Unmarshal(rec.Body.Bytes(), &refusal)
	if rec.Code != http.StatusTooManyRequests || refusal.Code != errCodeSuggestVenueFull || refusal.Left == nil || *refusal.Left != 12 {
		t.Fatalf("13 more dates: %d %s", rec.Code, rec.Body.String())
	}
	if count("SELECT COUNT(*) FROM events") != before || count("SELECT COUNT(*) FROM locations") != locs {
		t.Error("a refused send stored something")
	}

	// Publishing the group skips the flagged date (#2366).
	var blocked []int
	rows, _ := db.Query("SELECT id FROM events WHERE suggestion_group_id = ? ORDER BY start_time", first)
	var ids []int
	for rows.Next() {
		var id int
		rows.Scan(&id)
		ids = append(ids, id)
	}
	rows.Close()
	db.Exec("UPDATE events SET suggested_location_id = NULL WHERE suggestion_group_id = ?", first) // venue check answered
	for _, id := range ids {
		if !requirePublishable(httptest.NewRecorder(), fmt.Sprint(id)) {
			blocked = append(blocked, id)
		}
	}
	if len(blocked) != 1 {
		t.Errorf("publish all: %d blocked, want 1", len(blocked))
	}

	// An authenticated send gets every token; one image upload reaches every
	// unpublished date of the group.
	rec = httptest.NewRecorder()
	body, _ := json.Marshal(season("Image Season", "", 3))
	r := httptest.NewRequest(http.MethodPost, "/api/v1/events/suggest", bytes.NewReader(body))
	r.RemoteAddr = "203.0.113.21:1"
	config.SMTP.Host = "" // no mail: the email may be empty
	config.SMTP.Sendmail = ""
	suggestHandler(rec, r)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("image season: %d %s", rec.Code, rec.Body.String())
	}
	var imgIDs []int
	rows, _ = db.Query("SELECT id FROM events WHERE title = 'Image Season' ORDER BY start_time")
	var tokens []string
	for rows.Next() {
		var id int
		rows.Scan(&id)
		imgIDs = append(imgIDs, id)
		tokens = append(tokens, fmt.Sprintf("image-season-%d", id))
	}
	rows.Close()
	for i, id := range imgIDs { // only hashes are stored (#2432): set known tokens
		db.Exec("UPDATE events SET suggestion_token = ? WHERE id = ?", sha256Hex(tokens[i]), id)
	}
	db.Exec("UPDATE events SET is_published = 1 WHERE id = ?", imgIDs[2]) // already reviewed: keeps its own image
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("image", "a.png")
	img := image.NewRGBA(image.Rect(0, 0, 40, 30))
	img.Set(1, 1, color.RGBA{200, 10, 10, 255})
	png.Encode(fw, img)
	mw.Close()
	r = httptest.NewRequest(http.MethodPost, "/api/v1/events/suggest/manage/"+tokens[0]+"/image?group=1", &buf)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	r.SetPathValue("token", tokens[0])
	rec = httptest.NewRecorder()
	postSuggestManageImage(rec, r)
	if rec.Code != http.StatusCreated {
		t.Fatalf("image upload: %d %s", rec.Code, rec.Body.String())
	}
	for i, id := range imgIDs {
		_, err := os.Stat(filepath.Join(config.Server.ImagesDir, fmt.Sprintf("%d.sq.jpeg", id)))
		if has := err == nil; has != (i < 2) || imgCache.has(id) != (i < 2) {
			t.Errorf("date %d: image %v, want %v", i+1, has, i < 2)
		}
	}
}

func mustUnix(t *testing.T, s string) int64 {
	t.Helper()
	v, err := parseTimeToUnix(s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}
