package main

import (
	"database/sql"
	"errors"
	"testing"
)

func ptr[T any](v T) *T { return &v }

// #2418: validateEventPatch refuses the same things patchEvent did inline.
func TestValidateEventPatch(t *testing.T) {
	for _, c := range []struct {
		name  string
		req   EventMergePatchRequest
		field string // "" = plain message
		msg   string // "" = ok
	}{
		{"empty ok", EventMergePatchRequest{}, "", ""},
		{"title empty", EventMergePatchRequest{Title: ptr("")}, "title", "title is required"},
		{"no live music + musicians", EventMergePatchRequest{NoLiveMusic: ptr(true), Musicians: &[]int{1}}, "", errNoLiveMusicWithMusicians.Error()},
		{"no live music, no musicians", EventMergePatchRequest{NoLiveMusic: ptr(true), Musicians: &[]int{}}, "", ""},
		{"bad food", EventMergePatchRequest{Food: ptr("caviar")}, "", "invalid food value"},
		{"bad drink", EventMergePatchRequest{Drink: ptr("x")}, "", "invalid drink value"},
		{"bad floor", EventMergePatchRequest{FloorCondition: ptr("x")}, "", "invalid floor_condition value"},
		{"empty attendance", EventMergePatchRequest{AttendanceMode: ptr("")}, "", "invalid attendance_mode value (offline, online or mixed)"},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := validateEventPatch(&c.req)
			if c.msg == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("accepted")
			}
			var fe *fieldError
			if c.field != "" {
				if !errors.As(err, &fe) || fe.Field != c.field || fe.Msg != c.msg {
					t.Fatalf("got %v, want field %s %q", err, c.field, c.msg)
				}
			} else if errors.As(err, &fe) || err.Error() != c.msg {
				t.Fatalf("got %v, want %q", err, c.msg)
			}
		})
	}
}

// #2418: applyEventPatch keeps what the patch omits and takes what it carries.
func TestApplyEventPatch(t *testing.T) {
	row := eventRow{
		Title: "Bal", Description: "d", Start: 1_800_000_000, End: 1_800_010_000,
		HasBall: true, IsPublished: true, Food: "snacks", AttendanceMode: "offline",
		TicketsTotal: 40, LocationID: sql.NullInt64{Int64: 7, Valid: true},
		OrgID:   sql.NullInt64{Int64: 3, Valid: true},
		Pricing: sql.NullString{String: `{"prices":[]}`, Valid: true},
	}

	v, err := applyEventPatch(row, &EventMergePatchRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if v.Title != "Bal" || v.Start != row.Start || !v.HasBall || v.LocationID != int64(7) || v.OrgID != int64(3) ||
		v.Pricing != `{"prices":[]}` || v.NoLiveMusic != nil || v.TimetableTracks != nil || v.PreviousStart != nil || v.TicketsTotal != 40 {
		t.Fatalf("empty patch changed something: %+v", v)
	}

	v, err = applyEventPatch(row, &EventMergePatchRequest{
		Title: ptr("Bal &amp; Fest"), HasBall: ptr(false), TicketsTotal: ptr(0),
		LocationID: ptr(0), OrganizationID: ptr(9), NoLiveMusic: ptr(true),
		StartTime: ptr("2027-06-01T20:00:00"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if v.Title != "Bal & Fest" || v.HasBall || v.TicketsTotal != 0 || v.LocationID != nil || v.OrgID != int64(9) || v.NoLiveMusic != 1 {
		t.Fatalf("patch not applied: %+v", v)
	}
	if v.PreviousStart != row.Start {
		t.Fatalf("published event moved: previous start %v", v.PreviousStart)
	}

	if _, err := applyEventPatch(row, &EventMergePatchRequest{StartTime: ptr("soon")}); err == nil {
		t.Fatal("bad start accepted")
	} else if fe := (*fieldError)(nil); !errors.As(err, &fe) || fe.Field != "start_time" {
		t.Fatalf("start error %v", err)
	}
	if _, err := applyEventPatch(row, &EventMergePatchRequest{AttendanceMode: ptr("online"), OnlineURL: ptr("http://x")}); err == nil || err.Error() != "online_url must be an https URL" {
		t.Fatalf("online url: %v", err)
	}
}
