package main

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Timetable for screens and print (#2104): one model per day, shared by the
// display page's timetable mode (/display?event=N&mode=timetable, drawn by
// display.js) and the SVG renderer (timetable_svg.go). Positions are
// fractions of the day's time range (0..1) and of the column (lanes), so
// both outputs scale them to whatever space they have; the layout itself is
// the event page's timetableGrid.

// ttViewEntry is one slot.
type ttViewEntry struct {
	ID      int    `json:"id"`
	Title   string `json:"title"`
	Start   string `json:"start"` // "19:00"
	End     string `json:"end"`
	StartAt int64  `json:"start_at"` // unix seconds
	EndAt   int64  `json:"end_at"`
	Who     string `json:"who,omitempty"`  // musician / instructor
	Room    string `json:"room,omitempty"` // only in a single-column day
	Kind    string `json:"kind,omitempty"` // "workshop", "break" or ""
	// URL opens this entry's description on the event page; set only for
	// entries that have one (the print QR codes, #2104).
	URL string `json:"url,omitempty"`
	// Top/Height: fraction of the day's range; Left/Width: of the column.
	Top    float64 `json:"top"`
	Height float64 `json:"height"`
	Left   float64 `json:"left"`
	Width  float64 `json:"width"`
}

// ttViewColumn is a room (or the one column of a single-room day).
type ttViewColumn struct {
	Label   string        `json:"label"`
	Entries []ttViewEntry `json:"entries"`
}

// ttViewMark is an hour/half-hour line on the time axis.
type ttViewMark struct {
	Label string  `json:"label"`
	Top   float64 `json:"top"`
}

// ttViewDay is one day of the timetable.
type ttViewDay struct {
	Date    string         `json:"date"`  // YYYY-MM-DD
	Label   string         `json:"label"` // "Sa 12.12."
	StartAt int64          `json:"start_at"`
	EndAt   int64          `json:"end_at"` // the axis range, for the "now" line
	Columns []ttViewColumn `json:"columns"`
	Marks   []ttViewMark   `json:"marks"`
}

// ttView is what the display page's timetable mode gets.
type ttView struct {
	Title string      `json:"title"`
	Days  []ttViewDay `json:"days"`
}

// ttEntryURL is the deep link that opens an entry's description on the
// event page (#2104).
func ttEntryURL(domain string, eventID, entryID int) string {
	return fmt.Sprintf("https://%s/events/%d#tt-entry-%d", domain, eventID, entryID)
}

// ttClockMin parses "HH:MM" from a grid mark.
func ttClockMin(s string) int {
	m, _ := parseTimetableClock(s)
	return m
}

// buildTTDays lays out every day of the event's timetable that has entries.
// With dropPast, a day whose last slot has ended is left out (the screen
// shows only today and later). otherLabel names the column of entries
// without a room.
func buildTTDays(e Event, lang, domain, otherLabel string, now time.Time, dropPast bool) []ttViewDay {
	ref, err := time.Parse(time.RFC3339, e.StartTime)
	if err != nil {
		return nil
	}
	var out []ttViewDay
	for _, d := range timetableDays(e.Timetable, e.StartTime, e.EndTime) {
		if len(d.Entries) == 0 {
			continue
		}
		grid := timetableGrid(d.Entries)
		if len(grid.Columns) == 0 || len(grid.Marks) == 0 || grid.HeightPx <= 0 {
			continue
		}
		base, err := time.ParseInLocation("2006-01-02", d.Date, ref.Location())
		if err != nil {
			continue
		}
		// The grid's axis runs from its first mark over (marks-1) steps.
		rangeMin := ttClockMin(grid.Marks[0].Label)
		step := 60
		if len(grid.Marks) > 1 {
			step = (ttClockMin(grid.Marks[1].Label) - rangeMin + 24*60) % (24 * 60)
		}
		day := ttViewDay{
			Date:    d.Date,
			Label:   fmt.Sprintf("%s %02d.%02d.", locWeekday(lang, base.Weekday()), base.Day(), int(base.Month())),
			StartAt: base.Add(time.Duration(rangeMin) * time.Minute).Unix(),
		}
		day.EndAt = day.StartAt + int64((len(grid.Marks)-1)*step*60)
		for _, m := range grid.Marks {
			day.Marks = append(day.Marks, ttViewMark{Label: m.Label, Top: m.TopPx / grid.HeightPx})
		}
		single := len(grid.Columns) == 1
		lastEnd := int64(0)
		for _, col := range grid.Columns {
			vc := ttViewColumn{Label: col.Label}
			if col.IsOther {
				vc.Label = otherLabel
			}
			for _, p := range col.Panels {
				start, end, ok := timetableEntryStartEnd(p.Entry, e.StartTime)
				if !ok {
					continue
				}
				who := p.Entry.MusicianName
				if p.Entry.InstructorName != "" {
					who = strings.TrimPrefix(who+" · "+p.Entry.InstructorName, " · ")
				}
				ve := ttViewEntry{
					ID: p.Entry.ID, Title: p.Entry.Title, Start: p.Entry.StartTime, End: p.Entry.EndTime,
					StartAt: start.Unix(), EndAt: end.Unix(), Who: who,
					Kind:   strings.TrimPrefix(ttKindClass(p.Entry.EntryType), "tt-"),
					Top:    p.TopPx / grid.HeightPx,
					Height: p.HeightPx / grid.HeightPx,
					Left:   0, Width: 1,
				}
				if p.TotalLanes > 1 {
					ve.Left, ve.Width = p.LeftPct/100, p.WidthPct/100
				}
				if single {
					ve.Room = p.Entry.Room
					if p.Entry.LocationName != "" {
						ve.Room = p.Entry.LocationName
					}
				}
				if strings.TrimSpace(p.Entry.Description) != "" {
					ve.URL = ttEntryURL(domain, e.ID, p.Entry.ID)
				}
				lastEnd = max(lastEnd, ve.EndAt)
				vc.Entries = append(vc.Entries, ve)
			}
			// Soonest first, so a single-column day reads as a list.
			slices.SortStableFunc(vc.Entries, func(a, b ttViewEntry) int { return cmp.Compare(a.StartAt, b.StartAt) })
			day.Columns = append(day.Columns, vc)
		}
		if dropPast && lastEnd > 0 && lastEnd <= now.Unix() {
			continue
		}
		out = append(out, day)
	}
	return out
}
