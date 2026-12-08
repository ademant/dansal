package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func intPtr2032(i int) *int { return &i }

func TestPlanAPReconcile(t *testing.T) {
	hashOf := func(e Event) string { return "h:" + e.Title }
	org7 := intPtr2032(7)
	current := map[int]Event{
		1: {ID: 1, Title: "same", OrganizationID: org7},
		2: {ID: 2, Title: "edited", OrganizationID: org7},
		3: {ID: 3, Title: "moved", OrganizationID: intPtr2032(9)},
		4: {ID: 4, Title: "orgless"},
		6: {ID: 6, Title: "legacy", OrganizationID: org7},
	}
	rows := []apTrackRow{
		{EventID: 1, OrgID: 7, Hash: "h:same"},
		{EventID: 2, OrgID: 7, Hash: "h:old"},
		{EventID: 2, OrgID: 0, Hash: "h:old"},
		{EventID: 3, OrgID: 7, Hash: "h:moved"},
		{EventID: 3, OrgID: -1, Hash: "h:moved"}, // tag row: org change is no move
		{EventID: 4, OrgID: 7, Hash: "h:orgless"},
		{EventID: 5, OrgID: 7, Hash: "h:x"}, // not upcoming → lookup
		{EventID: 6, OrgID: 7},              // pre-#2032 row → adopt
		{EventID: 8, OrgID: 0},              // pre-#2032, not upcoming → close
	}
	got := planAPReconcile(rows, current, hashOf, 50)
	var kinds []string
	for _, a := range got {
		kinds = append(kinds, fmt.Sprintf("%s:%d/%d", a.Kind, a.Row.EventID, a.Row.OrgID))
	}
	want := "update:2/7 update:2/0 move:3/7 delete:4/7 lookup:5/7 adopt:6/7 close:8/0"
	if strings.Join(kinds, " ") != want {
		t.Fatalf("plan = %v\nwant  %s", kinds, want)
	}
	for _, a := range got {
		if a.Kind == "update" && a.Hash != "h:edited" {
			t.Errorf("update hash = %q", a.Hash)
		}
		if a.Kind == "adopt" && a.Hash != "h:legacy" {
			t.Errorf("adopt hash = %q", a.Hash)
		}
	}

	// Bound: sending actions are capped; adopt/close are not.
	got = planAPReconcile(rows, current, hashOf, 2)
	var sends, free int
	for _, a := range got {
		if a.Kind == "adopt" || a.Kind == "close" {
			free++
		} else {
			sends++
		}
	}
	if sends != 2 || free != 2 {
		t.Errorf("bounded plan: sends=%d free=%d, want 2/2", sends, free)
	}
}

func TestPlanMissingEvent(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		e    Event
		err  error
		want string
	}{
		{"deleted", Event{}, errNotFound, "delete"},
		{"gone", Event{}, errExpired, "delete"},
		{"hidden", Event{}, errForbidden, "delete"},
		{"transient", Event{}, errors.New("timeout"), "skip"},
		{"unpublished", Event{IsPublished: false, StartTime: "2026-12-20T20:00:00Z"}, nil, "delete"},
		{"over", Event{IsPublished: true, StartTime: "2026-12-01T20:00:00Z", EndTime: "2026-12-01T23:00:00Z"}, nil, "close"},
		{"over, no end", Event{IsPublished: true, StartTime: "2026-12-01T20:00:00Z"}, nil, "close"},
		{"running", Event{IsPublished: true, StartTime: "2026-12-07T20:00:00Z", EndTime: "2026-12-09T20:00:00Z"}, nil, "skip"},
	}
	for _, c := range cases {
		if got := planMissingEvent(c.e, c.err, now); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestAPContentHash(t *testing.T) {
	cfg := &Config{Domain: "example.org"}
	base := Event{ID: 1, Title: "Bal", StartTime: "2026-12-20T20:00:00Z", IsPublished: true}
	h := apContentHash(cfg, base)
	if h != apContentHash(cfg, base) {
		t.Fatal("hash not stable")
	}
	stamp := base
	stamp.ChangedAt = "2026-12-08T10:00:00Z"
	if apContentHash(cfg, stamp) != h {
		t.Error("timestamp change alters the hash")
	}
	for name, mod := range map[string]func(*Event){
		"title":     func(e *Event) { e.Title = "Bal folk" },
		"cancelled": func(e *Event) { e.IsCancelled = true },
		"time":      func(e *Event) { e.StartTime = "2026-12-21T20:00:00Z" },
		"price":     func(e *Event) { e.Pricing = &Pricing{Type: "single", Amount: 12} },
		"sold out":  func(e *Event) { e.Availability = "sold_out" },
		"image":     func(e *Event) { e.ImageURL = "/api/v1/events/1/image" },
	} {
		e := base
		mod(&e)
		if apContentHash(cfg, e) == h {
			t.Errorf("%s change not in the hash", name)
		}
	}
}

func TestReconcileRows(t *testing.T) {
	db := initDB(filepath.Join(t.TempDir(), "web.db"))
	defer db.Close()
	for _, org := range []int{7, 0, -1, -4} {
		markDelivered(db, 1, org, false)
	}
	setDeliveredHash(db, 1, 7, "abc")
	rows, err := listTrackedDeliveries(db)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("tracked rows = %+v, want org 7, 0, -1 (no IndexNow sentinel)", rows)
	}
	for _, r := range rows {
		if r.OrgID == 7 && r.Hash != "abc" {
			t.Errorf("hash = %q", r.Hash)
		}
	}
	closeDelivered(db, 1, 7)
	markEventTransferred(db, 1, 0, 9) // transferred rows aren't tracked either
	rows, _ = listTrackedDeliveries(db)
	if len(rows) != 1 || rows[0].OrgID != -1 {
		t.Fatalf("after close/transfer: %+v", rows)
	}
	if !isDelivered(db, 1, 7) {
		t.Error("closing must keep the delivered mark (no re-Create)")
	}
}

func TestNoteStatusAdmissionTickets(t *testing.T) {
	str := I18nStrings{
		"ap_note_cancelled": "Cancelled", "ap_note_postponed": "Postponed – new date: %s",
		"ap_note_free": "Free", "ap_note_donation": "Donation", "ap_note_sold_out": "Sold out",
		"ap_note_limited": "Few tickets left", "ap_note_tickets": "Tickets",
	}
	cfg := &Config{Domain: "example.org"}
	if got := noteStatusBanner(str, Event{IsCancelled: true}); !strings.Contains(got, "❌ Cancelled") {
		t.Errorf("cancel banner %q", got)
	}
	got := noteStatusBanner(str, Event{StartTime: "2026-12-20T20:00:00Z", PreviousStartTime: "2026-12-13T20:00:00Z"})
	if !strings.Contains(got, "🔁 Postponed – new date: 20.12.2026 20:00") {
		t.Errorf("postponed banner %q", got)
	}
	if noteStatusBanner(str, Event{StartTime: "2026-12-20T20:00:00Z"}) != "" {
		t.Error("banner on a normal event")
	}
	for _, c := range []struct {
		e    Event
		want string
	}{
		{Event{Pricing: &Pricing{Type: "free"}}, "🎟 Free</p>"},
		{Event{Pricing: &Pricing{Type: "donation"}}, "🎟 Donation</p>"},
		{Event{Pricing: &Pricing{Type: "single", Amount: 12}}, "🎟 12 €</p>"},
		{Event{Pricing: &Pricing{Type: "single", Amount: 12.5, Currency: "CHF"}}, "🎟 12.50 CHF</p>"},
		{Event{Pricing: &Pricing{Type: "multiple", Prices: []Price{{Amount: 15}, {Amount: 10}}}}, "🎟 10–15 €</p>"},
		{Event{Pricing: &Pricing{Type: "single", Amount: 12}, Availability: "sold_out"}, "🎟 12 € · Sold out</p>"},
		{Event{Availability: "limited"}, "🎟 Few tickets left</p>"},
		{Event{}, ""},
	} {
		if got := noteAdmission(str, c.e); !strings.HasSuffix(got, c.want) || (c.want == "") != (got == "") {
			t.Errorf("admission %+v = %q, want …%q", c.e.Pricing, got, c.want)
		}
	}
	if got := noteTicketLink(str, cfg, Event{ID: 3, BookingURL: "https://tickets.example/x"}); !strings.Contains(got, `href="https://tickets.example/x"`) {
		t.Errorf("booking url link %q", got)
	}
	if got := noteTicketLink(str, cfg, Event{ID: 3, BookingEnabled: true}); !strings.Contains(got, `href="https://example.org/events/3"`) {
		t.Errorf("registration link %q", got)
	}
	if noteTicketLink(str, cfg, Event{ID: 3, BookingURL: "https://t.example", Availability: "sold_out"}) != "" ||
		noteTicketLink(str, cfg, Event{ID: 3, BookingURL: "https://t.example", IsCancelled: true}) != "" {
		t.Error("ticket link on sold-out/cancelled event")
	}
}
