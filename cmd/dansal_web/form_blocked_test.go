package main

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ademant/dansal/internal/logging/logtest"
)

const ffUA = "Mozilla/5.0 (X11; Linux x86_64; rv:153.0) Gecko/20100101 Firefox/153.0"

func postBlocked(t *testing.T, body, ua, ip string) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api-internal/form-blocked", strings.NewReader(body))
	req.Header.Set("Content-Type", "text/plain;charset=UTF-8")
	req.Header.Set("User-Agent", ua)
	req.RemoteAddr = ip + ":1234"
	rec := httptest.NewRecorder()
	formBlockedHandler(rec, req)
	return rec.Code
}

func blockedLines(rec *logtest.Recorder) []string {
	var out []string
	for _, m := range rec.At(slog.LevelInfo) {
		if strings.HasPrefix(m, "form-blocked:") {
			out = append(out, m)
		}
	}
	return out
}

func TestFormBlockedLogLines(t *testing.T) {
	formBlockedThrottle = newSubmissionThrottle(100, time.Minute)
	rec := logtest.Capture(t)

	// No record: one line per field, OS and browser family/major, no IP, no UA.
	code := postBlocked(t, `{"form":"suggest","ref":"","build":"v1.8.8-53","fields":[`+
		`{"name":"url","problem":"format","visible":"false"},{"name":"title","problem":"missing","visible":"section"}]}`,
		ffUA, "203.0.113.7")
	if code != http.StatusNoContent {
		t.Fatalf("status %d", code)
	}
	want := []string{
		"form-blocked: form=suggest ref=- field=url problem=format visible=false build=v1.8.8-53 os=Linux browser=Firefox/153",
		"form-blocked: form=suggest ref=- field=title problem=missing visible=section build=v1.8.8-53 os=Linux browser=Firefox/153",
	}
	got := blockedLines(rec)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("lines:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, l := range got {
		if strings.Contains(l, "203.0.113") || strings.Contains(l, "Gecko") {
			t.Errorf("IP or full UA logged: %s", l)
		}
	}

	// With a record id: ref, no browser details.
	code = postBlocked(t, `{"form":"evt-form","ref":"4711","build":"","fields":[{"name":"start_time","problem":"missing","visible":"true"}]}`,
		ffUA, "203.0.113.8")
	if code != http.StatusNoContent {
		t.Fatalf("status %d", code)
	}
	got = blockedLines(rec)
	if l := got[len(got)-1]; l != "form-blocked: form=evt-form ref=4711 field=start_time problem=missing visible=true build=-" {
		t.Errorf("ref line = %q", l)
	}
}

func TestFormBlockedRejects(t *testing.T) {
	formBlockedThrottle = newSubmissionThrottle(100, time.Minute)
	rec := logtest.Capture(t)
	field := `{"name":"url","problem":"format","visible":"true"}`
	cases := map[string]string{
		"unknown form":    `{"form":"nope","fields":[` + field + `]}`,
		"bad field name":  `{"form":"suggest","fields":[{"name":"url=1 x","problem":"format","visible":"true"}]}`,
		"digit in name":   `{"form":"suggest","fields":[{"name":"url2","problem":"format","visible":"true"}]}`,
		"bad problem":     `{"form":"suggest","fields":[{"name":"url","problem":"evil","visible":"true"}]}`,
		"bad visible":     `{"form":"suggest","fields":[{"name":"url","problem":"format","visible":"maybe"}]}`,
		"bad ref":         `{"form":"suggest","ref":"12a","fields":[` + field + `]}`,
		"bad build":       `{"form":"suggest","build":"v1 x","fields":[` + field + `]}`,
		"no fields":       `{"form":"suggest","fields":[]}`,
		"too many fields": `{"form":"suggest","fields":[` + strings.TrimSuffix(strings.Repeat(field+",", 21), ",") + `]}`,
		"oversize":        `{"form":"suggest","build":"` + strings.Repeat("a", 5000) + `","fields":[` + field + `]}`,
		"not json":        `form=suggest`,
	}
	for name, body := range cases {
		if code := postBlocked(t, body, ffUA, "198.51.100.1"); code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", name, code)
		}
	}
	if l := blockedLines(rec); len(l) != 0 {
		t.Errorf("rejected reports were logged: %v", l)
	}
}

func TestFormBlockedRateLimit(t *testing.T) {
	formBlockedThrottle = newSubmissionThrottle(3, time.Minute)
	logtest.Capture(t)
	body := `{"form":"settings","fields":[{"name":"email","problem":"format","visible":"true"}]}`
	for i := 0; i < 3; i++ {
		if code := postBlocked(t, body, ffUA, "192.0.2.9"); code != http.StatusNoContent {
			t.Fatalf("report %d: status %d", i, code)
		}
	}
	if code := postBlocked(t, body, ffUA, "192.0.2.9"); code != http.StatusTooManyRequests {
		t.Errorf("4th report: status %d, want 429", code)
	}
	if code := postBlocked(t, body, ffUA, "192.0.2.10"); code != http.StatusNoContent {
		t.Errorf("other IP: status %d", code)
	}
}

func TestUAParsing(t *testing.T) {
	cases := []struct{ ua, os, browser string }{
		{ffUA, "Linux", "Firefox/153"},
		{"Mozilla/5.0 (Linux; Android 15; Pixel 7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/141.0.0.0 Mobile Safari/537.36", "Android", "Chrome/141"},
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 18_2 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.2 Mobile/15E148 Safari/604.1", "iOS", "Safari/18"},
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 18_2 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) CriOS/141.0 Mobile/15E148 Safari/604.1", "iOS", "Chrome/141"},
		{"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/141.0.0.0 Safari/537.36 Edg/141.0.0.0", "Windows", "Edge/141"},
		{"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Safari/605.1.15", "macOS", "Safari/18"},
		{"Mozilla/5.0 (X11; CrOS x86_64 14541.0.0) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/141.0.0.0 Safari/537.36", "ChromeOS", "Chrome/141"},
		{"Mozilla/5.0 (Linux; Android 14; SM-S918B) AppleWebKit/537.36 (KHTML, like Gecko) SamsungBrowser/27.0 Chrome/125.0.0.0 Mobile Safari/537.36", "Android", "Samsung/27"},
		{"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/141.0.0.0 Safari/537.36 OPR/125.0.0.0", "Windows", "Opera/125"},
		{"curl/8.5.0", "other", "other"},
	}
	for _, c := range cases {
		if got := uaOS(c.ua); got != c.os {
			t.Errorf("uaOS(%q) = %s, want %s", c.ua, got, c.os)
		}
		if got := uaBrowser(c.ua); got != c.browser {
			t.Errorf("uaBrowser(%q) = %s, want %s", c.ua, got, c.browser)
		}
	}
}

// Every gated form in the templates resolves to a name the endpoint
// accepts (base.js: data-form-name, else the id without "-<n>"), and every
// accepted name is used somewhere.
func TestBlockedFormNamesCoverTemplates(t *testing.T) {
	formRe := regexp.MustCompile(`<form\b[^>]*>`)
	gatedRe := regexp.MustCompile(`\bdata-(save-gate|form-check|own-checks)\b`)
	nameRe := regexp.MustCompile(`\bdata-form-name="([^"]+)"`)
	idRe := regexp.MustCompile(`\bid="([^"]+)"`)
	scriptRe := regexp.MustCompile(`dansalSaveGate\(\s*(?:null|form)[^;]*?name:\s*'([a-z-]+)'`)
	used := map[string]bool{}
	files, _ := filepath.Glob("templates/*.html")
	for _, f := range files {
		b, _ := os.ReadFile(f)
		s := string(b)
		for _, tag := range formRe.FindAllString(s, -1) {
			if !gatedRe.MatchString(tag) {
				continue
			}
			name := ""
			if m := nameRe.FindStringSubmatch(tag); m != nil {
				name = m[1]
			} else if m := idRe.FindStringSubmatch(tag); m != nil {
				name = regexp.MustCompile(`-\{\{[^}]*\}\}$`).ReplaceAllString(m[1], "")
			}
			if !blockedFormNames[name] {
				t.Errorf("%s: gated form %q has no accepted form name (%q): add data-form-name and list it in blockedFormNames", f, tag, name)
			}
			used[name] = true
		}
		for _, m := range scriptRe.FindAllStringSubmatch(s, -1) {
			used[m[1]] = true
		}
		if strings.Contains(s, `dansalSaveGate(form,btn`) && strings.Contains(s, `id="evt-form"`) {
			used["evt-form"] = true
		}
	}
	for name := range blockedFormNames {
		if !used[name] {
			t.Errorf("blockedFormNames lists %q, which no template uses", name)
		}
	}
}
