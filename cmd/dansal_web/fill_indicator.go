package main

// Fill indicator for suggestions (#2221): how complete an entry is, shown
// to the suggester near Send (wizard, JS) and to admins on the approval form
// and the admin event list (here, from the stored event).
//
// Percentage and colour are independent:
//   - percent: filled items / all items, equal weight, optional ones included;
//   - red: something blocks (wizard: a required field missing or invalid;
//     admin: the venue check is open, a duplicate review is open, the date
//     is in the past);
//   - yellow: nothing blocks, but a key detail is missing (description,
//     website, contact; on the admin side also the organizer);
//   - green: nothing blocks and every key detail is there.
//
// The item list exists twice -- fillItems here and SG_FILL_ITEMS in
// events_suggest.html -- keep them in step (the wizard has no organizer:
// suggesters cannot set one).

import (
	"context"
	"strings"
	"sync"
	"time"
)

// fillItems: every counted item in display order, with its i18n key
// (fill_item_<key>). key marks a key detail (yellow when missing).
var fillItems = []struct {
	key       string
	keyDetail bool
	filled    func(e *Event) bool
}{
	{"title", false, func(e *Event) bool { return strings.TrimSpace(e.Title) != "" }},
	{"date", false, func(e *Event) bool { return e.StartTime != "" }},
	{"venue", false, func(e *Event) bool {
		return e.LocationID != nil || (e.AttendanceMode == "online" && e.OnlineURL != "")
	}},
	{"tags", false, func(e *Event) bool { return len(e.Tags) > 0 }},
	{"description", true, func(e *Event) bool { return strings.TrimSpace(e.Description) != "" }},
	{"website", true, func(e *Event) bool { return strings.TrimSpace(e.URL) != "" }},
	{"contact", true, func(e *Event) bool { return e.ContactName != "" || e.ContactEmail != "" }},
	{"image", false, func(e *Event) bool { return e.ImageURL != "" || e.RemoteImageURL != "" || e.SeriesImageURL != "" }},
	{"people", false, func(e *Event) bool { return len(e.Musicians) > 0 || len(e.Instructors) > 0 || e.NoLiveMusic }},
	{"dances", false, func(e *Event) bool { return len(e.DanceNames) > 0 }},
	{"pricing", false, func(e *Event) bool { return e.Pricing != nil && e.Pricing.Type != "" && e.Pricing.Type != "none" }},
	{"timetable", false, func(e *Event) bool { return len(e.Timetable) > 0 }},
	{"food", false, func(e *Event) bool { return e.Food != "" || e.Drink != "" }},
	{"organizer", true, func(e *Event) bool { return e.OrganizationID != nil }},
}

// FillState is what the fill-meter partial shows.
type FillState struct {
	Percent int
	Level   string   // red, yellow, green
	Notes   []string // i18n keys: the blocking items (red) or the missing key details (yellow)
}

// eventFill rates a stored event for the admin side (organizer counted).
func eventFill(e *Event, now time.Time) FillState {
	filled := 0
	var missingKey []string
	for _, it := range fillItems {
		if it.filled(e) {
			filled++
		} else if it.keyDetail {
			missingKey = append(missingKey, "fill_item_"+it.key)
		}
	}
	var blocking []string
	if strings.TrimSpace(e.Title) == "" {
		blocking = append(blocking, "fill_item_title")
	}
	if e.StartTime == "" {
		blocking = append(blocking, "fill_item_date")
	} else if t, ok := parseTime(e.StartTime); ok && t.Before(now) {
		blocking = append(blocking, "fill_block_past")
	}
	if e.VenueUnchecked {
		blocking = append(blocking, "fill_block_venue")
	}
	if e.NeedsDuplicateReview {
		blocking = append(blocking, "fill_block_duplicate")
	}
	st := FillState{Percent: filled * 100 / len(fillItems)}
	switch {
	case len(blocking) > 0:
		st.Level, st.Notes = "red", blocking
	case len(missingKey) > 0:
		st.Level, st.Notes = "yellow", missingKey
	default:
		st.Level = "green"
	}
	return st
}

// suggestionFill: the indicator for an open suggestion, nil for any other
// event.
func suggestionFill(e *Event, now time.Time) *FillState {
	if !isOpenSuggestion(e) {
		return nil
	}
	st := eventFill(e, now)
	return &st
}

// listFillMax caps how many open suggestions of one list page are rated:
// each needs the full event (lists carry no timetable, musicians or
// instructors).
const listFillMax = 50

// listSuggestionFill rates the open suggestions of an admin list page,
// fetching each full event, a few at a time. A failed fetch just leaves
// that row without an indicator.
func listSuggestionFill(ctx context.Context, client *DansalClient, token string, events []Event) map[int]FillState {
	var ids []int
	for i := range events {
		if isOpenSuggestion(&events[i]) && len(ids) < listFillMax {
			ids = append(ids, events[i].ID)
		}
	}
	out := make(map[int]FillState, len(ids))
	if len(ids) == 0 {
		return out
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 6)
	now := time.Now()
	for _, id := range ids {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			ev, err := client.GetEventAuthed(ctx, id, token)
			if err != nil {
				return
			}
			st := eventFill(&ev, now)
			mu.Lock()
			out[id] = st
			mu.Unlock()
		})
	}
	wg.Wait()
	return out
}

// isOpenSuggestion: an unpublished event that came in as a suggestion -- the
// ones the approval form and the admin list rate.
func isOpenSuggestion(e *Event) bool {
	return !e.IsPublished && e.SuggesterEmail != ""
}
