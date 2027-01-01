package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// #2383: one suggestion may carry several dates (dates: [...]); each becomes
// its own event, stored together in one transaction and grouped by
// events.suggestion_group_id. No recurrence rule, no generated occurrences
// (#1185): the dates are exactly the ones the visitor listed.

// maxSuggestDates caps the dates of one send (a weekly event for a year).
const maxSuggestDates = 52

// suggestMinDateGap: two dates of one send closer than this are one event
// (the duplicate rule's ±3 h window).
const suggestMinDateGap = 3 * 3600

// SuggestDate is one date of a suggestion with several dates.
type SuggestDate struct {
	StartTime string `json:"start_time"`
	EndTime   string `json:"end_time,omitempty"`
}

// suggestSpan is a parsed date; Index is its place in the request.
type suggestSpan struct {
	Start, End int64
	Index      int
}

// parseSuggestSpans parses the request's dates (or its single start/end),
// refuses past ones and dates of one send closer than 3 h, and returns them
// in chronological order. The field of a refusal names the date
// (dates[i].start_time); a single date keeps start_time and its messages.
func parseSuggestSpans(req SuggestRequest, today int64) ([]suggestSpan, *fieldError) {
	if len(req.Dates) == 0 {
		start, err := parseTimeToUnix(req.StartTime)
		if err != nil {
			return nil, &fieldError{"start_time", "invalid", "invalid start_time: " + err.Error()}
		}
		if start < today {
			return nil, &fieldError{"start_time", "invalid", "start_time must not be in the past"}
		}
		return []suggestSpan{{Start: start, End: suggestEnd(start, req.EndTime)}}, nil
	}
	if len(req.Dates) > maxSuggestDates {
		return nil, &fieldError{"dates", "invalid", fmt.Sprintf("at most %d dates per suggestion", maxSuggestDates)}
	}
	spans := make([]suggestSpan, 0, len(req.Dates))
	for i, d := range req.Dates {
		field := fmt.Sprintf("dates[%d].start_time", i)
		if strings.TrimSpace(d.StartTime) == "" {
			return nil, &fieldError{field, "required", fmt.Sprintf("date %d: start_time is required", i+1)}
		}
		start, err := parseTimeToUnix(d.StartTime)
		if err != nil {
			return nil, &fieldError{field, "invalid", fmt.Sprintf("date %d (%s): invalid start_time: %v", i+1, d.StartTime, err)}
		}
		if start < today {
			return nil, &fieldError{field, "invalid", fmt.Sprintf("date %d (%s): start_time must not be in the past", i+1, d.StartTime)}
		}
		spans = append(spans, suggestSpan{Start: start, End: suggestEnd(start, d.EndTime), Index: i})
	}
	slices.SortStableFunc(spans, func(a, b suggestSpan) int { return int(a.Start - b.Start) })
	for i := 1; i < len(spans); i++ {
		if spans[i].Start-spans[i-1].Start < suggestMinDateGap {
			later := spans[i]
			return nil, &fieldError{fmt.Sprintf("dates[%d].start_time", later.Index), "duplicate",
				fmt.Sprintf("date %d (%s) is within 3 hours of another date of this suggestion", later.Index+1, req.Dates[later.Index].StartTime)}
		}
	}
	return spans, nil
}

// suggestEnd is the end time given, else one hour after the start (an
// unparseable end counts as none, as before #2383).
func suggestEnd(start int64, end string) int64 {
	if end != "" {
		if et, err := parseTimeToUnix(end); err == nil {
			return et
		}
	}
	return start + 3600
}

// setSuggestionGroup marks ids (the events of one send) as one group, named
// after the first.
func setSuggestionGroup(q querier, ids []int) error {
	args := make([]any, 0, len(ids)+1)
	args = append(args, ids[0])
	for _, id := range ids {
		args = append(args, id)
	}
	_, err := q.Exec(`UPDATE events SET suggestion_group_id = ? WHERE id IN (`+sqlPlaceholders(len(ids))+`)`, args...)
	return err
}

// localDayOffset is the number of calendar days (instance zone) from a to b.
func localDayOffset(a, b int64) int {
	day := func(t int64) time.Time {
		l := time.Unix(t, 0).In(instanceTimezone)
		return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, time.UTC)
	}
	return int(day(b).Sub(day(a)).Hours() / 24)
}

// shiftEntryDate moves a timetable entry_date (YYYY-MM-DD) by days; other
// values stay as they are.
func shiftEntryDate(s string, days int) string {
	if days == 0 || s == "" {
		return s
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return s
	}
	return t.AddDate(0, 0, days).Format("2006-01-02")
}

// suggestDateLabel formats a date for the mail and the admin notice.
func suggestDateLabel(t int64) string {
	return time.Unix(t, 0).In(instanceTimezone).Format("Mon 2 Jan 2006, 15:04")
}

// suggestDatesLabel is the admin notice's date part: the date, or the count
// and the first and last date.
func suggestDatesLabel(spans []suggestSpan) string {
	if len(spans) == 1 {
		return suggestDateLabel(spans[0].Start)
	}
	return fmt.Sprintf("%d dates, %s – %s", len(spans), suggestDateLabel(spans[0].Start), suggestDateLabel(spans[len(spans)-1].Start))
}

// suggestManageMailBody is the suggester's mail: the manage link, or for a
// send of several dates every date with its own link (#2383).
func suggestManageMailBody(base string, spans []suggestSpan, tokens []string) string {
	link := func(token string) string { return base + "/events/suggest/manage/" + token }
	if len(tokens) == 1 {
		return fmt.Sprintf(
			"Thank you for suggesting an event! Your submission has been received and is now waiting for review.\n\n"+
				"Use this link to review or edit it at any time:\n\n%s\n",
			link(tokens[0]),
		)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Thank you for suggesting an event! Your submission with %d dates has been received and is now waiting for review.\n\n", len(tokens))
	b.WriteString("Each date has its own link to review or edit it at any time:\n\n")
	for i, token := range tokens {
		fmt.Fprintf(&b, "%s\n%s\n\n", suggestDateLabel(spans[i].Start), link(token))
	}
	return b.String()
}

// suggestionGroupPeers lists the other unpublished events of id's group
// (#2383); none for a single date.
func suggestionGroupPeers(q querier, id int) []int {
	rows, err := q.Query(`SELECT p.id FROM events e JOIN events p ON p.suggestion_group_id = e.suggestion_group_id
		WHERE e.id = ? AND e.suggestion_group_id IS NOT NULL AND p.id != e.id AND p.is_published = 0 ORDER BY p.start_time`, id)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var p int
		if rows.Scan(&p) == nil {
			out = append(out, p)
		}
	}
	return out
}

// copyEventImage gives event to the stored image files of event from (the
// full image and its thumbnails, AVIF and JPEG siblings), so one upload is
// encoded once for a group (#2383).
func copyEventImage(dir string, from, to int) error {
	copied := false
	for _, suffix := range []string{"", ".sq", ".wide"} {
		for _, ext := range []string{".avif", ".jpeg"} {
			src := filepath.Join(dir, fmt.Sprintf("%d%s%s", from, suffix, ext))
			data, err := os.ReadFile(src)
			if errors.Is(err, os.ErrNotExist) {
				continue
			} else if err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%d%s%s", to, suffix, ext)), data, 0o644); err != nil {
				return err
			}
			copied = true
		}
	}
	if !copied {
		return fmt.Errorf("no image stored for event %d", from)
	}
	imgCache.add(to)
	return nil
}
