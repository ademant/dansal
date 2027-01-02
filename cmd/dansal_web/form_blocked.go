package main

// Blocked Send/Save reports (#2220). When a visitor presses Send or Save and
// the shared form checks in base.js (dansalReportBlocked) refuse it, the
// browser sends one beacon here: which form, which fields, what was wrong
// with each and whether the visitor could see it. Never values. Nothing is
// stored -- each blocking field becomes one log line, so a form bug (a field
// nobody can see that still blocks: visible=false) shows up in the journal
// instead of only through a chance mail. The IP is used for the in-memory
// rate limit only and is never logged; the full User-Agent neither.

import (
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

// blockedFormNames are the forms base.js may report: data-form-name, else
// the form's id with a trailing "-<number>" dropped, else the name a script
// gate passes. TestBlockedFormNamesCoverTemplates keeps it in step with the
// gated forms in the templates.
var blockedFormNames = map[string]bool{
	"change-dispute":       true, // base.html entity-history (#2439)
	"board-contact":        true, // board.html bgc-cf-{id}
	"board-new-post":       true, // v2/board.html (#2288)
	"board-post-form":      true,
	"booking-form":         true,
	"ce-form":              true,
	"contact-form":         true, // event.html contact-form-{id}
	"contact-manage":       true,
	"dance-desc-form":      true,
	"description":          true, // admin_event_description.html (script gate)
	"evt-form":             true,
	"feed-suggest":         true,
	"fetch-edit-form":      true,
	"instructor-edit-form": true,
	"loc-edit-form":        true,
	"mus-form":             true,
	"org-edit-form":        true,
	"register-form":        true,
	"series-header-form":   true,
	"series-image-form":    true,
	"settings":             true,
	"settings-contacts":    true, // settings.html contacts form (#2338)
	"suggest":              true,
	"timetable":            true, // admin_timetable.html (script gate)
}

// blockedProblems are the kinds base.js derives from ValidityState, plus
// "rule" (a wizard rule beyond the browser's checks) and "server" (a field
// the server refused, #2217).
var blockedProblems = map[string]bool{
	"missing": true, "format": true, "too_short": true, "too_long": true,
	"range": true, "step": true, "rule": true, "server": true, "other": true,
}

const (
	blockedMaxBody   = 4 << 10
	blockedMaxFields = 20
)

var (
	blockedFieldRe = regexp.MustCompile(`^[a-z_]{1,40}$`)
	blockedBuildRe = regexp.MustCompile(`^[A-Za-z0-9._+-]{0,40}$`)
	blockedRefRe   = regexp.MustCompile(`^[0-9]{0,12}$`)
)

// Ten reports per IP and ten minutes: a visitor pressing a blocked Send a
// few times on a few forms, not a flood.
var formBlockedThrottle = newSubmissionThrottle(10, 10*time.Minute)

type blockedReport struct {
	Form   string         `json:"form"`
	Ref    string         `json:"ref"`
	Build  string         `json:"build"`
	Fields []blockedField `json:"fields"`
}

type blockedField struct {
	Name    string `json:"name"`
	Problem string `json:"problem"`
	Visible string `json:"visible"`
}

func (rep *blockedReport) valid() bool {
	if !blockedFormNames[rep.Form] || !blockedRefRe.MatchString(rep.Ref) || !blockedBuildRe.MatchString(rep.Build) {
		return false
	}
	if len(rep.Fields) == 0 || len(rep.Fields) > blockedMaxFields {
		return false
	}
	for _, f := range rep.Fields {
		if !blockedFieldRe.MatchString(f.Name) || !blockedProblems[f.Problem] {
			return false
		}
		if f.Visible != "true" && f.Visible != "false" && f.Visible != "section" {
			return false
		}
	}
	return true
}

// blockedLogLines: one line per field. With a record id the reporter can be
// found through that record, so no browser details; without one, the OS and
// browser family/major from the User-Agent.
func blockedLogLines(rep *blockedReport, ua string) []string {
	ref, client := "-", ""
	if rep.Ref != "" {
		ref = rep.Ref
	} else {
		client = " os=" + uaOS(ua) + " browser=" + uaBrowser(ua)
	}
	build := rep.Build
	if build == "" {
		build = "-"
	}
	out := make([]string, 0, len(rep.Fields))
	for _, f := range rep.Fields {
		out = append(out, "form-blocked: form="+rep.Form+" ref="+ref+" field="+f.Name+
			" problem="+f.Problem+" visible="+f.Visible+" build="+build+client)
	}
	return out
}

func formBlockedHandler(w http.ResponseWriter, r *http.Request) {
	ip := getClientIP(r)
	if formBlockedThrottle.isBlocked(ip) {
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	// sendBeacon posts text/plain (a type that needs no preflight); the
	// body is JSON either way.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, blockedMaxBody))
	var rep blockedReport
	if err != nil || json.Unmarshal(body, &rep) != nil || !rep.valid() {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	formBlockedThrottle.record(ip)
	for _, line := range blockedLogLines(&rep, r.UserAgent()) {
		logging.Infof("%s", line)
	}
	w.WriteHeader(http.StatusNoContent)
}

// uaOS: the operating system family named in a User-Agent. Android before
// Linux (its UA names both), iOS before macOS.
func uaOS(ua string) string {
	switch {
	case strings.Contains(ua, "Android"):
		return "Android"
	case strings.Contains(ua, "iPhone"), strings.Contains(ua, "iPad"), strings.Contains(ua, "iPod"):
		return "iOS"
	case strings.Contains(ua, "CrOS"):
		return "ChromeOS"
	case strings.Contains(ua, "Windows"):
		return "Windows"
	case strings.Contains(ua, "Macintosh"), strings.Contains(ua, "Mac OS X"):
		return "macOS"
	case strings.Contains(ua, "Linux"), strings.Contains(ua, "X11"):
		return "Linux"
	}
	return "other"
}

// uaBrowsers: token in the UA → family, most specific first (Edge and Opera
// also say Chrome; Chrome also says Safari).
var uaBrowsers = []struct{ token, family string }{
	{"Edg/", "Edge"}, {"EdgA/", "Edge"}, {"EdgiOS/", "Edge"},
	{"OPR/", "Opera"},
	{"SamsungBrowser/", "Samsung"},
	{"Firefox/", "Firefox"}, {"FxiOS/", "Firefox"},
	{"CriOS/", "Chrome"}, {"Chrome/", "Chrome"},
	{"Version/", "Safari"},
}

// uaBrowser: "Family/major", e.g. "Firefox/153"; "other" when unknown.
func uaBrowser(ua string) string {
	for _, b := range uaBrowsers {
		i := strings.Index(ua, b.token)
		if i < 0 {
			continue
		}
		if b.family == "Safari" && !strings.Contains(ua, "Safari/") {
			continue
		}
		v := ua[i+len(b.token):]
		n := 0
		for n < len(v) && n < 4 && v[n] >= '0' && v[n] <= '9' {
			n++
		}
		if n == 0 {
			return b.family
		}
		major, _ := strconv.Atoi(v[:n])
		return b.family + "/" + strconv.Itoa(major)
	}
	return "other"
}
