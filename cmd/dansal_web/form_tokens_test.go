package main

import (
	"bytes"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ademant/dansal/internal/logging/logtest"
)

var (
	formTokenInputRe = regexp.MustCompile(`<input type="hidden" name="_form_token"[^>]*>`)
	emptyGeoTokenRe  = regexp.MustCompile(`setGeoToken\((""|'')\)`)
)

// #2380: every page that shows a guarded public form has valid tokens, error
// and expired-link variants included. An empty input is only allowed when
// base.js fills it on first use (data-token-lazy).
func TestPublicFormPagesHaveTokens(t *testing.T) {
	cfg := v2Config(t)
	cfg.TelegramBotToken, cfg.FormTokenMaxAgeMins = "x", 30 // suggestAvailable
	tm, tr := loadTemplates(), loadI18n("")
	prevTok, prevPub, prevAuth, prevMail := tokenThrottle, publicThrottle, authThrottle, globalEmailSendRate
	t.Cleanup(func() {
		tokenThrottle, publicThrottle, authThrottle, globalEmailSendRate = prevTok, prevPub, prevAuth, prevMail
	})
	tokenThrottle = newSubmissionThrottle(1000, time.Minute)
	authThrottle = newSubmissionThrottle(1000, time.Minute)
	publicThrottle = newSubmissionThrottleForget(1000, time.Minute, time.Hour)
	globalEmailSendRate = newEmailSendThrottle(time.Minute, 1000, 2000)

	// The API knows the manage token "good", refuses every write.
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := r.URL.Path
		switch {
		case r.Method != http.MethodGet:
			w.WriteHeader(http.StatusUnprocessableEntity)
			w.Write([]byte(`{"error":"refused"}`))
		case strings.HasSuffix(p, "/bad"):
			w.WriteHeader(http.StatusNotFound)
		case strings.HasSuffix(p, "/events/suggest/manage/old"): // #2381
			w.WriteHeader(http.StatusGone)
			w.Write([]byte(`{"error":"token expired","error_code":"token_expired","clone":{"title":"Old Ball"},"email_optional":true}`))
		case strings.HasSuffix(p, "/events/suggest/manage/good"):
			w.Write([]byte(`{"id":7,"title":"Managed Ball","start_time":"2030-05-01T20:00:00Z"}`))
		case strings.HasPrefix(p, "/api/v1/contact-posts/"):
			w.Write([]byte(`{"id":3,"event_id":7,"type":"ride_offer","nickname":"n","email_verified":true}`))
		case p == "/api/v1/info":
			w.Write([]byte(`{}`))
		default:
			w.Write([]byte("[]"))
		}
	}))
	defer api.Close()
	client := &DansalClient{BaseURL: api.URL, HTTP: api.Client()}
	confirmGet, confirmPost := confirmLinkRoute(cfg, tm, tr, confirmMagicLoginPage, func(http.ResponseWriter, *http.Request) {})

	render := func(page string, data any) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			renderTemplate(w, tm.page(r, page), tmplData(r, cfg, tr, "T", data))
		}
	}
	post := ContactPost{ID: 5, EventID: 1, Type: "ride_offer", City: "Augsburg", Persons: 2, Nickname: "nick"}
	form := url.Values{"dansal_title": {"Changed Ball"}, "start_time": {"2030-05-01T20:00"}, "feed_url": {"https://feed.example/x.ics"}, "email": {"a@example.test"}}

	for _, c := range []struct {
		name    string
		h       http.HandlerFunc
		method  string
		token   string // {token} path value
		query   string // appended to the request URL
		geo     bool   // page has the address search
		noForm  bool   // no _form_token input expected
		wantTxt string

		multipart bool
	}{
		{name: "suggest", h: suggestPageHandler(cfg, tm, client, tr), geo: true},
		{name: "suggest: import refused", h: suggestPreviewHandler(cfg, tm, client, tr), method: "POST", geo: true},
		{name: "suggest: submit error", h: func(w http.ResponseWriter, r *http.Request) {
			r.ParseForm()
			suggestError(w, r, cfg, tm, client, tr, "err")
		}, method: "POST", geo: true, wantTxt: "Changed Ball"},
		{name: "manage: clone of an expired link", h: suggestManagePageHandler(cfg, tm, client, tr), token: "old", query: "&clone=1", geo: true, wantTxt: "Old Ball"},
		{name: "manage", h: suggestManagePageHandler(cfg, tm, client, tr), token: "good", geo: true, noForm: true, wantTxt: "Managed Ball"},
		{name: "manage: save refused", h: suggestManageSubmitHandler(cfg, tm, client, tr), method: "POST", token: "good", geo: true, noForm: true, wantTxt: "Changed Ball", multipart: true},
		{name: "feed suggest", h: fetchSuggestPageHandler(cfg, tm, client, tr)},
		{name: "feed suggest: preview refused", h: fetchSuggestPreviewPageHandler(cfg, tm, client, tr), method: "POST"},
		{name: "register", h: render("register", RegisterPageData{})},
		{name: "register: error", h: render("register", RegisterPageData{Error: "register_error_pending"})},
		{name: "login", h: loginPageHandler(cfg, tm, client, tr)},
		{name: "login: expired page", h: loginHandler(cfg, tm, client, tr), method: "POST"},
		{name: "login link: expired page", h: magicRequestHandler(cfg, tm, client, tr), method: "POST"},
		{name: "confirm link", h: confirmGet},
		{name: "confirm link: retry", h: confirmPost, method: "POST"},
		{name: "contact manage", h: contactManageGetHandler(cfg, nil, tm, client, tr), token: "good"},
		{name: "event", h: render("event", EventData{Event: Event{ID: 1, Title: "E", StartTime: "2030-05-01T20:00:00Z", BookingEnabled: true}, ContactPosts: []ContactPost{post}, GeoToken: newFormToken()}), geo: true},
		{name: "board", h: render("board", BoardData{Posts: []ContactPost{post}})},
	} {
		for _, host := range []string{"main.example", "alt.example"} {
			t.Run(c.name+" "+host, func(t *testing.T) {
				method := c.method
				if method == "" {
					method = http.MethodGet
				}
				r := httptest.NewRequest(method, "/x?lang=en"+c.query, strings.NewReader(form.Encode()))
				r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				if c.multipart {
					var buf bytes.Buffer
					mw := multipart.NewWriter(&buf)
					for k, v := range form {
						mw.WriteField(k, v[0])
					}
					mw.Close()
					r = httptest.NewRequest(method, "/x?lang=en", &buf)
					r.Header.Set("Content-Type", mw.FormDataContentType())
				}
				r.Host = host
				r.SetPathValue("token", c.token)
				rec := httptest.NewRecorder()
				uiVariantMiddleware(cfg)(c.h).ServeHTTP(rec, r)
				body := rec.Body.String()
				if rec.Code != http.StatusOK {
					t.Fatalf("status %d: %.200s", rec.Code, body)
				}
				inputs := formTokenInputRe.FindAllString(body, -1)
				if (len(inputs) == 0) != c.noForm {
					t.Errorf("%d form token inputs, noForm = %v", len(inputs), c.noForm)
				}
				for _, in := range inputs {
					if strings.Contains(in, `value=""`) && !strings.Contains(in, "data-token-lazy") {
						t.Errorf("empty form token: %s", in)
					}
				}
				if emptyGeoTokenRe.MatchString(body) || strings.Contains(body, "setGeoToken(") != c.geo {
					t.Errorf("geo token empty or missing (want one: %v)", c.geo)
				}
				if !strings.Contains(body, c.wantTxt) {
					t.Errorf("page lacks %q", c.wantTxt)
				}
			})
		}
	}
}

// #2380: a website without event data is a normal answer, not an error line.
func TestURLDatesNoEventsNotLoggedAsError(t *testing.T) {
	prev := publicThrottle
	t.Cleanup(func() { publicThrottle = prev })
	publicThrottle = newSubmissionThrottleForget(1000, time.Minute, time.Hour)
	status := http.StatusUnprocessableEntity
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		w.Write([]byte(`{"error":"no machine-readable events"}`))
	}))
	defer api.Close()
	h := suggestURLDatesHandler(&Config{TelegramBotToken: "x"}, &DansalClient{BaseURL: api.URL, HTTP: api.Client()})
	logged := func() []logtest.Record {
		rec := logtest.Capture(t)
		h(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x?url=https://site.example/", nil))
		return rec.Containing("url-dates")
	}
	if got := logged(); len(got) != 1 || got[0].Level != slog.LevelDebug {
		t.Errorf("422 logged as %v, want one debug line", got)
	}
	status = http.StatusBadGateway
	if got := logged(); len(got) != 1 || got[0].Level != slog.LevelError {
		t.Errorf("502 logged as %v, want one error line", got)
	}
}
