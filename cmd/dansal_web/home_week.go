package main

import (
	"context"
	"slices"
	"strconv"
	"time"
)

// Home page first paint (#2147): the capped upcoming list (GetEvents, 100
// events) can stop before the end of the current week on a busy instance,
// leaving the week table, heat map and map to fill in via /events-more
// after first paint. GetHomeEvents adds the rest of the week.

// homeWeekCap bounds the week request; a week beyond it is completed by the
// existing /events-more path.
const homeWeekCap = 300

// homeWeekMargin extends the week end so visitors west of the instance
// time zone (whose Sunday ends later) still get their whole week.
const homeWeekMargin = 12 * time.Hour

// homeWeekEnd is next Monday 00:00 in loc plus homeWeekMargin.
func homeWeekEnd(now time.Time, loc *time.Location) time.Time {
	t := now.In(loc)
	days := (8 - int(t.Weekday())) % 7
	if days == 0 {
		days = 7
	}
	monday := time.Date(t.Year(), t.Month(), t.Day()+days, 0, 0, 0, 0, loc)
	return monday.Add(homeWeekMargin)
}

// homeEventsNeedWeek reports whether the capped list ends before weekEnd
// while more events exist server-side.
func homeEventsNeedWeek(events []Event, total int, weekEnd time.Time) bool {
	if len(events) == 0 || len(events) >= total {
		return false
	}
	last, ok := parseTime(events[len(events)-1].StartTime)
	return ok && last.Before(weekEnd)
}

// mergeEventsByID returns a ∪ b without duplicate IDs, ordered by start
// time (stable, a first).
func mergeEventsByID(a, b []Event) []Event {
	seen := make(map[int]bool, len(a)+len(b))
	out := make([]Event, 0, len(a)+len(b))
	for _, list := range [][]Event{a, b} {
		for _, e := range list {
			if !seen[e.ID] {
				seen[e.ID] = true
				out = append(out, e)
			}
		}
	}
	slices.SortStableFunc(out, func(x, y Event) int {
		tx, _ := parseTime(x.StartTime)
		ty, _ := parseTime(y.StartTime)
		return tx.Compare(ty)
	})
	return out
}

// GetHomeEvents is GetEvents("") completed to the end of the current week
// (instance time zone). The week request is cached per week and revalidated
// with the events ETag like the main list.
func (c *DansalClient) GetHomeEvents(ctx context.Context) ([]Event, error) {
	events, err := c.GetEvents(ctx, "")
	if err != nil {
		return nil, err
	}
	weekEnd := homeWeekEnd(time.Now(), c.InstanceLocation(ctx))
	if !homeEventsNeedWeek(events, c.EventsTotal(), weekEnd) {
		return events, nil
	}
	week, err := c.getWeekEvents(ctx, weekEnd)
	if err != nil {
		return events, nil // first paint stays as before; /events-more fills in
	}
	return mergeEventsByID(events, week), nil
}

func (c *DansalClient) getWeekEvents(ctx context.Context, weekEnd time.Time) ([]Event, error) {
	path := "/api/v1/events?is_published=true&limit=" + strconv.Itoa(homeWeekCap) +
		"&start_time_before=" + strconv.FormatInt(weekEnd.Unix(), 10)
	c.mu.Lock()
	if c.homeWeekPath != path { // new week: drop last week's entry
		c.homeWeekPath = path
		c.homeWeekCache = cacheEntry[[]Event]{version: c.homeWeekCache.version + 1} // fences a running refresh
	}
	c.mu.Unlock()
	return cachedSlice(ctx, &c.mu, &c.homeWeekCache, eventsTTL, func(ctx context.Context) ([]Event, error) {
		c.mu.Lock()
		etag := c.homeWeekCache.etag
		c.mu.Unlock()
		var week []Event
		newETag, notModified, _, err := c.getConditional(ctx, path, etag, &week)
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		c.homeWeekCache.etag = newETag
		if notModified {
			week = c.homeWeekCache.val
		}
		c.mu.Unlock()
		return week, nil
	})
}
