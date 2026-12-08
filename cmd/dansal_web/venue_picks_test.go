package main

import (
	"reflect"
	"testing"
)

// TestVenuePicks covers #2038's ordering: venues linked to the organisation
// first (by name, rooms labelled "Room — Building"), then the venues of its
// events by frequency, without duplicates, other organisations' events
// ignored, capped at max.
func TestVenuePicks(t *testing.T) {
	ip := func(v int) *int { return &v }
	const org = 5
	locs := []Location{
		{ID: 1, Location: "Folk house", ShortName: "Folkhaus", Town: "Köln", OrganizationIDs: []int{org},
			Children: []Location{{ID: 11, Location: "Small hall", ParentID: ip(1), OrganizationIDs: []int{org}}}},
		{ID: 2, Location: "Bürgerhaus", Town: "Bonn"},
		{ID: 3, Location: "Church", Town: "Bonn",
			Children: []Location{{ID: 31, Location: "Crypt", ParentID: ip(3)}}},
		{ID: 4, Location: "Barn", Town: "Aachen"},
		{ID: 9, Location: "Elsewhere", OrganizationIDs: []int{99}},
	}
	ev := func(orgID, locID int) Event { return Event{OrganizationID: ip(orgID), LocationID: ip(locID)} }
	events := []Event{
		ev(org, 31), ev(org, 31), ev(org, 31), // a room, used most
		ev(org, 2), ev(org, 2),
		ev(org, 4),
		ev(org, 1),          // linked already: no second chip
		ev(99, 9),           // another organisation
		{LocationID: ip(4)}, // no organisation
	}

	got := venuePicks(locs, events, org, 10)
	want := []VenuePick{
		{BuildingID: 1, BuildingName: "Folkhaus", Town: "Köln", Label: "Folkhaus", Kind: "org"},
		{BuildingID: 1, BuildingName: "Folkhaus", Town: "Köln", RoomID: 11, RoomName: "Small hall", Label: "Small hall — Folkhaus", Kind: "org"},
		{BuildingID: 3, BuildingName: "Church", Town: "Bonn", RoomID: 31, RoomName: "Crypt", Label: "Crypt — Church", Kind: "recent"},
		{BuildingID: 2, BuildingName: "Bürgerhaus", Town: "Bonn", Label: "Bürgerhaus", Kind: "recent"},
		{BuildingID: 4, BuildingName: "Barn", Town: "Aachen", Label: "Barn", Kind: "recent"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("picks =\n%+v\nwant\n%+v", got, want)
	}

	if got := venuePicks(locs, events, org, 3); len(got) != 3 || got[2].RoomID != 31 {
		t.Errorf("cap 3: got %+v", got)
	}
	if got := venuePicks(locs, nil, 42, 6); len(got) != 0 {
		t.Errorf("organisation without venues: got %+v, want none", got)
	}

	// A flat location list (room as its own entry) still gets the building.
	flat := []Location{{ID: 3, Location: "Church"}, {ID: 31, Location: "Crypt", ParentID: ip(3)}}
	if got := venuePicks(flat, []Event{ev(org, 31)}, org, 6); len(got) != 1 || got[0].BuildingID != 3 || got[0].Label != "Crypt — Church" {
		t.Errorf("flat list: got %+v", got)
	}
}
