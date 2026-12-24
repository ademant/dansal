package main

// Helpers for the v2 directory pages (#2319–#2321).

// UpcomingCount is the number of organizations with published upcoming
// events (the band lead on the v2 /orgs page).
func (d OrgsListData) UpcomingCount() int {
	n := 0
	for _, it := range d.Items {
		if it.FutureEventCount > 0 {
			n++
		}
	}
	return n
}

// UnmappedCount is the number of organizations without any located venue,
// which the map cannot show.
func (d OrgsListData) UnmappedCount() int {
	onMap := map[string]bool{}
	for _, p := range d.MapPins {
		onMap[p.OrgSlug] = true
	}
	n := 0
	for _, it := range d.Items {
		if !onMap[it.Slug] {
			n++
		}
	}
	return n
}
