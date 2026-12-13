package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func TestHomeWeekEnd(t *testing.T) {
	berlin, _ := time.LoadLocation("Europe/Berlin")
	for _, c := range []struct{ now, want string }{
		{"2026-12-14T09:00:00+01:00", "2026-12-21T12:00:00+01:00"}, // Monday
		{"2026-12-18T23:30:00+01:00", "2026-12-21T12:00:00+01:00"}, // Friday
		{"2026-12-20T23:59:00+01:00", "2026-12-21T12:00:00+01:00"}, // Sunday
	} {
		now, _ := time.Parse(time.RFC3339, c.now)
		want, _ := time.Parse(time.RFC3339, c.want)
		if got := homeWeekEnd(now, berlin); !got.Equal(want) {
			t.Errorf("homeWeekEnd(%s) = %s, want %s", c.now, got, want)
		}
	}
}

// TestGetHomeEvents (#2147): a capped list that stops mid-week is completed
// with the rest of the week, deduplicated and in order; a list that already
// reaches past the week end needs no second request.
func TestGetHomeEvents(t *testing.T) {
	now := time.Now()
	weekEnd := homeWeekEnd(now, time.Local)
	ev := func(id int, at time.Time) Event { return Event{ID: id, StartTime: at.Format(time.RFC3339)} }
	soon := now.Add(time.Minute)
	capped := []Event{ev(1, soon), ev(2, soon.Add(time.Second))}
	week := []Event{ev(2, soon.Add(time.Second)), ev(3, weekEnd.Add(-time.Hour))}
	weekCalls := 0
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/info":
			json.NewEncoder(w).Encode(DansalInfo{})
		case r.URL.Query().Get("start_time_before") != "":
			weekCalls++
			if r.URL.Query().Get("start_time_before") != strconv.FormatInt(weekEnd.Unix(), 10) {
				t.Errorf("week bound = %s", r.URL.Query().Get("start_time_before"))
			}
			json.NewEncoder(w).Encode(week)
		default:
			w.Header().Set("X-Total-Count", "50")
			json.NewEncoder(w).Encode(capped)
		}
	}))
	defer api.Close()
	c := &DansalClient{BaseURL: api.URL, HTTP: api.Client()}

	got, err := c.GetHomeEvents(context.Background())
	if err != nil || len(got) != 3 || got[0].ID != 1 || got[1].ID != 2 || got[2].ID != 3 || weekCalls != 1 {
		t.Fatalf("GetHomeEvents = %+v, %v (week calls %d), want 1,2,3 with one week call", got, err, weekCalls)
	}

	// The capped list already reaches beyond the week: no week request.
	c2 := &DansalClient{BaseURL: api.URL, HTTP: api.Client()}
	capped = []Event{ev(1, soon), ev(4, weekEnd.Add(time.Hour))}
	weekCalls = 0
	if got, _ := c2.GetHomeEvents(context.Background()); len(got) != 2 || weekCalls != 0 {
		t.Errorf("past week end: got %d events, %d week calls; want 2, 0", len(got), weekCalls)
	}
}
