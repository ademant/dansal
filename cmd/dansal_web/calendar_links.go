package main

import (
	"net/url"
	"strings"
	"time"
)

// "Add to Google Calendar" / "Add to Outlook" links (#2030). Plain links with
// the event in the query string: nothing is loaded from Google or Microsoft
// until the visitor clicks. Built here so escaping and time handling are
// tested in Go.

// calendarLinkDefaultDuration is used when an event has no end time (the
// .ics export then has no DTEND; a template link needs an end).
const calendarLinkDefaultDuration = 3 * time.Hour

const calendarLinkDescMax = 500

type calendarLinkTimes struct {
	start, end time.Time
	allDay     bool // multi-day: whole days, end exclusive (as in the .ics)
}

func calendarTimes(e Event) (calendarLinkTimes, bool) {
	start, err := time.Parse(time.RFC3339, e.StartTime)
	if err != nil {
		return calendarLinkTimes{}, false
	}
	end, err := time.Parse(time.RFC3339, e.EndTime)
	if err != nil || !end.After(start) {
		end = start.Add(calendarLinkDefaultDuration)
		return calendarLinkTimes{start: start, end: end}, true
	}
	if start.Format("20060102") != end.Format("20060102") && e.EndTime != "" {
		// Same rule as the .ics export: a multi-day event is all-day.
		d0 := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, time.UTC)
		d1 := time.Date(end.Year(), end.Month(), end.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, 1)
		return calendarLinkTimes{start: d0, end: d1, allDay: true}, true
	}
	return calendarLinkTimes{start: start, end: end}, true
}

// calendarLinkLocation is venue, address and town (as the event page shows
// them), or "Online".
func calendarLinkLocation(e Event) string {
	if l := e.Location; l != nil {
		var parts []string
		for _, p := range []string{l.Location, l.Address, strings.TrimSpace(l.Zipcode + " " + l.Town)} {
			if p = strings.TrimSpace(p); p != "" && !strings.Contains(strings.Join(parts, ", "), p) {
				parts = append(parts, p)
			}
		}
		return strings.Join(parts, ", ")
	}
	if e.AttendanceMode == "online" {
		return "Online"
	}
	return ""
}

// calendarLinkDetails is the plain-text description, cut to ~500
// characters on a word boundary, followed by the event page URL.
func calendarLinkDetails(e Event, pageURL string) string {
	d := plainTextDesc(e.Description)
	if r := []rune(d); len(r) > calendarLinkDescMax {
		cut := string(r[:calendarLinkDescMax])
		if i := strings.LastIndexByte(cut, ' '); i > calendarLinkDescMax/2 {
			cut = cut[:i]
		}
		d = cut + " …"
	}
	if d != "" {
		return d + "\n\n" + pageURL
	}
	return pageURL
}

// googleCalendarURL returns the template link, "" for cancelled events or
// unparseable times.
func googleCalendarURL(e Event, pageURL string) string {
	ts, ok := calendarTimes(e)
	if !ok || e.IsCancelled {
		return ""
	}
	var dates string
	if ts.allDay {
		dates = ts.start.Format("20060102") + "/" + ts.end.Format("20060102")
	} else {
		dates = ts.start.UTC().Format("20060102T150405Z") + "/" + ts.end.UTC().Format("20060102T150405Z")
	}
	q := url.Values{}
	q.Set("action", "TEMPLATE")
	q.Set("text", e.Title)
	q.Set("dates", dates)
	q.Set("details", calendarLinkDetails(e, pageURL))
	if loc := calendarLinkLocation(e); loc != "" {
		q.Set("location", loc)
	}
	return "https://calendar.google.com/calendar/render?" + q.Encode()
}

// outlookCalendarURL returns the outlook.live.com compose link (personal
// accounts; work/school accounts are redirected by Microsoft after login).
func outlookCalendarURL(e Event, pageURL string) string {
	ts, ok := calendarTimes(e)
	if !ok || e.IsCancelled {
		return ""
	}
	q := url.Values{}
	q.Set("subject", e.Title)
	if ts.allDay {
		q.Set("allday", "true")
		q.Set("startdt", ts.start.Format("2006-01-02"))
		q.Set("enddt", ts.end.Format("2006-01-02"))
	} else {
		q.Set("startdt", ts.start.UTC().Format("2006-01-02T15:04:05Z"))
		q.Set("enddt", ts.end.UTC().Format("2006-01-02T15:04:05Z"))
	}
	q.Set("body", calendarLinkDetails(e, pageURL))
	if loc := calendarLinkLocation(e); loc != "" {
		q.Set("location", loc)
	}
	return "https://outlook.live.com/calendar/0/action/compose?" + q.Encode()
}
