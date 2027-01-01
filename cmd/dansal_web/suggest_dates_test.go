package main

import (
	"bytes"
	"encoding/json"
	"html"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// #2383: several dates in one suggestion — the wizard's further dates, the
// submit, its refusals, the group image and the review page's blocks.
func TestSuggestSeveralDatesWeb(t *testing.T) {
	setupSiteCfg(t)
	tokenThrottle = newSubmissionThrottle(1000, time.Minute)
	var mu sync.Mutex
	var gotDates []SuggestDateReq
	var imagePaths []string
	reply := "ok"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		switch p := r.URL.Path; {
		case p == "/api/v1/events/suggest":
			var body SuggestEventReq
			json.NewDecoder(r.Body).Decode(&body)
			gotDates = body.Dates
			switch reply {
			case "past":
				w.WriteHeader(http.StatusBadRequest)
				w.Write([]byte(`{"error":"date 2 (2030-01-24T19:00): start_time must not be in the past","error_code":"invalid","field":"dates[1].start_time"}`))
			case "full":
				w.WriteHeader(http.StatusTooManyRequests)
				w.Write([]byte(`{"error":"Too many dates for this venue","error_code":"suggest_venue_full","venue_remaining":4}`))
			default:
				w.WriteHeader(http.StatusAccepted)
				w.Write([]byte(`{"token":"t1","tokens":["t1","t2","t3"],"count":3,"remaining":4,"limit":5,"venue_remaining":21,"venue_limit":24}`))
			}
		case strings.HasSuffix(p, "/image"):
			imagePaths = append(imagePaths, r.URL.RequestURI())
			w.WriteHeader(http.StatusCreated)
		default:
			w.Write([]byte("[]"))
		}
	}))
	defer api.Close()
	cfg := &Config{Domain: "example.test", TelegramBotToken: "x", FormTokenMaxAgeMins: 30, SMTPHost: "smtp.example.test"}
	client := &DansalClient{BaseURL: api.URL, HTTP: api.Client()}
	tm, tr := loadTemplates(), loadI18n("")
	en := tr.Strings("en")

	submit := func(t *testing.T, n int, withImage bool) *httptest.ResponseRecorder {
		t.Helper()
		publicThrottle = newSubmissionThrottleForget(100, time.Minute, time.Hour)
		globalEmailSendRate = newEmailSendThrottle(time.Minute, 1000, 2000)
		ip := "198.51.100." + string(rune('0'+n))
		tok := issueFormToken(ip)
		oneTimeTokens.Store(tok, oneTimeToken{createdAt: time.Now().Add(-5 * time.Second), ip: ip})
		form := url.Values{"_form_token": {tok}, "dansal_title": {"Season Ball"}, "start_time": {"2030-01-17T19:00"}, "end_time": {"2030-01-17T23:00"},
			"location": {"Hall"}, "email": {"a@example.test"},
			"extra_start": {"2030-01-24T19:00", "", "2030-01-31T19:00"}, "extra_end": {"2030-01-24T23:00", "", ""}}
		var r *http.Request
		if withImage {
			var buf bytes.Buffer
			mw := multipart.NewWriter(&buf)
			for k, vs := range form {
				for _, v := range vs {
					mw.WriteField(k, v)
				}
			}
			fw, _ := mw.CreateFormFile("image", "a.png")
			fw.Write([]byte("\x89PNG fake"))
			mw.Close()
			r = httptest.NewRequest(http.MethodPost, "/events/suggest/submit", &buf)
			r.Header.Set("Content-Type", mw.FormDataContentType())
			sess := httptest.NewRecorder()
			setSession(sess, "session-token", SessionUser{ID: 4, Role: "user"}, time.Now().Add(time.Hour))
			for _, c := range sess.Result().Cookies() {
				r.AddCookie(c)
			}
		} else {
			r = httptest.NewRequest(http.MethodPost, "/events/suggest/submit", strings.NewReader(form.Encode()))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		r.Header.Set("User-Agent", "dates-test/1")
		r.AddCookie(&http.Cookie{Name: "dsw_lang", Value: "en"})
		r.RemoteAddr = ip + ":1"
		rec := httptest.NewRecorder()
		suggestSubmitHandler(cfg, tm, client, tr)(rec, r)
		return rec
	}

	t.Run("wizard: further dates only outside the manage link", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodGet, "/events/suggest", nil)
		rec := httptest.NewRecorder()
		suggestPageHandler(cfg, tm, client, tr)(rec, r)
		body := rec.Body.String()
		if !strings.Contains(body, `id="sg-more-add"`) || !strings.Contains(body, `name="extra_start"`) {
			t.Error("no further-dates control on the wizard")
		}
		checkInlineJS(t, body)
	})

	t.Run("submit sends every date, first one first", func(t *testing.T) {
		rec := submit(t, 1, false)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		want := []SuggestDateReq{{"2030-01-17T19:00", "2030-01-17T23:00"}, {"2030-01-24T19:00", "2030-01-24T23:00"}, {"2030-01-31T19:00", ""}}
		mu.Lock()
		got := gotDates
		mu.Unlock()
		if len(got) != len(want) {
			t.Fatalf("API got dates %+v", got)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("date %d: %+v, want %+v", i, got[i], want[i])
			}
		}
		loc := rec.Header().Get("Location")
		if !strings.Contains(loc, "vleft=21") || !strings.Contains(loc, "&n=3") {
			t.Errorf("done URL %q lacks the venue count or the number of dates", loc)
		}
		r := httptest.NewRequest(http.MethodGet, loc, nil)
		r.AddCookie(&http.Cookie{Name: "dsw_lang", Value: "en"})
		done := httptest.NewRecorder()
		suggestDoneHandler(cfg, tm, tr)(done, r)
		if !strings.Contains(html.UnescapeString(done.Body.String()), strings.Replace(en["suggest_done_dates"], "%d", "3", 1)) {
			t.Error("done page does not say how many dates were sent")
		}
	})

	t.Run("a logged-in send uploads the image once for the group", func(t *testing.T) {
		mu.Lock()
		imagePaths = nil
		mu.Unlock()
		if rec := submit(t, 2, true); rec.Code != http.StatusSeeOther {
			t.Fatalf("status %d", rec.Code)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(imagePaths) != 1 || imagePaths[0] != "/api/v1/events/suggest/manage/t1/image?group=1" {
			t.Errorf("image uploads %v", imagePaths)
		}
	})

	t.Run("a refused date is named and the dates come back", func(t *testing.T) {
		reply = "past"
		defer func() { reply = "ok" }()
		rec := submit(t, 3, false)
		body := html.UnescapeString(rec.Body.String())
		formatDate := tmplFuncsTime["formatDate"].(func(...string) string)
		if want := strings.Replace(en["suggest_error_date_n"], "%s", formatDate("en", siteCfg.DateFormat(), "2030-01-24T19:00"), 1); !strings.Contains(body, want) {
			t.Errorf("no message naming the date: want %q", want)
		}
		if !strings.Contains(body, `"extra_dates":[{"start_time":"2030-01-24T19:00","end_time":"2030-01-24T23:00"}`) {
			t.Error("the further dates are not in the prefill")
		}
	})

	t.Run("over the venue limit: how many dates still fit", func(t *testing.T) {
		reply = "full"
		defer func() { reply = "ok" }()
		body := html.UnescapeString(submit(t, 4, false).Body.String())
		if !strings.Contains(body, strings.Replace(en["suggest_error_venue_dates"], "%d", "4", 1)) {
			t.Error("no message with the remaining number of dates")
		}
	})
}

func TestGroupReviewItems(t *testing.T) {
	g := func(id int) *int { return &id }
	items := []ReviewItem{
		{Event: Event{ID: 1}},
		{Event: Event{ID: 10, SuggestionGroupID: g(10)}},
		{Event: Event{ID: 2}},
		{Event: Event{ID: 11, SuggestionGroupID: g(10)}},
		{Event: Event{ID: 20, SuggestionGroupID: g(20)}}, // the rest of its group is published
		{Event: Event{ID: 12, SuggestionGroupID: g(10)}},
	}
	out := groupReviewItems(items)
	var order []int
	for _, it := range out {
		order = append(order, it.Event.ID)
	}
	want := []int{1, 10, 11, 12, 2, 20}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("order %v, want %v", order, want)
		}
	}
	if !out[1].GroupHead || len(out[1].GroupIDs) != 3 || !out[2].Grouped || out[2].GroupHead || out[5].Grouped {
		t.Errorf("group marks wrong: %+v", out)
	}

	// The page shows the block with one "publish all" for the three.
	setupSiteCfg(t)
	tm, tr := loadTemplates(), loadI18n("")
	data := AdminReviewData{Queue: reviewQueues[0], Items: out, Return: "/admin/review?q=suggestions"}
	r := httptest.NewRequest(http.MethodGet, "/admin/review", nil)
	r.AddCookie(&http.Cookie{Name: "dsw_lang", Value: "en"})
	rec := httptest.NewRecorder()
	renderTemplate(rec, tm.adminReview, tmplData(r, &Config{Domain: "example.test"}, tr, "Review", data))
	body := rec.Body.String()
	i := strings.Index(body, `class="rv-group-publish"`)
	if i < 0 {
		t.Fatal("no publish-all form")
	}
	form := body[i : i+strings.Index(body[i:], "</form>")]
	for _, id := range []string{"10", "11", "12"} {
		if !strings.Contains(form, `name="event_ids" value="`+id+`"`) {
			t.Errorf("publish-all lacks event %s", id)
		}
	}
	if strings.Count(body, `class="rv-item no-cb rv-grouped"`)+strings.Count(body, `class="rv-item rv-grouped"`) != 3 {
		t.Error("not three grouped items")
	}
}
