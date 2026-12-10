package main

// Location tree helpers (#2091): rooms are child locations (ParentID set),
// possibly nested (room → building → site). Both helpers work on the
// already-loaded GetLocations list and guard against parent cycles.

// countEventsWithAncestors counts each event for its own location and for
// every ancestor of it, so a building's count includes the events booked
// into its rooms. A room keeps its own count as well.
func countEventsWithAncestors(events []Event, locs []Location) map[int]int {
	parent := make(map[int]int, len(locs))
	for _, l := range locs {
		if l.ParentID != nil {
			parent[l.ID] = *l.ParentID
		}
	}
	counts := make(map[int]int)
	for _, ev := range events {
		if ev.LocationID == nil {
			continue
		}
		seen := map[int]bool{}
		for id := *ev.LocationID; id > 0 && !seen[id]; id = parent[id] {
			seen[id] = true
			counts[id]++
		}
	}
	return counts
}

// withDescendantLocations returns ids followed by every location below
// them (rooms, rooms of rooms), each id once, in a stable order: the given
// ids first, then descendants in the order of locs.
func withDescendantLocations(ids []int, locs []Location) []int {
	children := make(map[int][]int)
	for _, l := range locs {
		if l.ParentID != nil {
			children[*l.ParentID] = append(children[*l.ParentID], l.ID)
		}
	}
	out := make([]int, 0, len(ids))
	seen := make(map[int]bool)
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	for i := 0; i < len(out); i++ {
		for _, c := range children[out[i]] {
			if !seen[c] {
				seen[c] = true
				out = append(out, c)
			}
		}
	}
	return out
}
