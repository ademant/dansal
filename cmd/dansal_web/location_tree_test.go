package main

import (
	"reflect"
	"testing"
)

func intp(n int) *int { return &n }

// Site 1 > building 2 > rooms 3, 4; room 5 of building 6; 7 has no parent.
var treeLocs = []Location{
	{ID: 1},
	{ID: 2, ParentID: intp(1)},
	{ID: 3, ParentID: intp(2)},
	{ID: 4, ParentID: intp(2)},
	{ID: 5, ParentID: intp(6)},
	{ID: 6},
	{ID: 7},
}

func TestCountEventsWithAncestors(t *testing.T) {
	evs := []Event{
		{LocationID: intp(3)}, {LocationID: intp(3)}, {LocationID: intp(4)},
		{LocationID: intp(2)}, {LocationID: intp(5)}, {LocationID: intp(7)}, {},
	}
	got := countEventsWithAncestors(evs, treeLocs)
	want := map[int]int{1: 4, 2: 4, 3: 2, 4: 1, 5: 1, 6: 1, 7: 1}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("counts = %v, want %v", got, want)
	}
}

func TestCountEventsWithAncestorsCycle(t *testing.T) {
	locs := []Location{{ID: 1, ParentID: intp(2)}, {ID: 2, ParentID: intp(1)}}
	got := countEventsWithAncestors([]Event{{LocationID: intp(1)}}, locs)
	if want := (map[int]int{1: 1, 2: 1}); !reflect.DeepEqual(got, want) {
		t.Errorf("counts with a parent cycle = %v, want %v", got, want)
	}
}

func TestWithDescendantLocations(t *testing.T) {
	for _, c := range []struct {
		in, want []int
	}{
		{[]int{2}, []int{2, 3, 4}},
		{[]int{1}, []int{1, 2, 3, 4}},
		{[]int{3}, []int{3}},
		{[]int{6, 2, 6}, []int{6, 2, 5, 3, 4}},
		{[]int{99}, []int{99}},
	} {
		if got := withDescendantLocations(c.in, treeLocs); !reflect.DeepEqual(got, c.want) {
			t.Errorf("withDescendantLocations(%v) = %v, want %v", c.in, got, c.want)
		}
	}
	cyc := []Location{{ID: 1, ParentID: intp(2)}, {ID: 2, ParentID: intp(1)}}
	if got := withDescendantLocations([]int{1}, cyc); !reflect.DeepEqual(got, []int{1, 2}) {
		t.Errorf("with a parent cycle = %v, want [1 2]", got)
	}
}
