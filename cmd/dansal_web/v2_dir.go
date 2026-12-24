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

// NextKey is the tile's next event start as a sortable key ("" without one)
// for the v2 /cities sort (#2320).
func (t cityTile) NextKey() string {
	if !t.HasNext {
		return ""
	}
	return t.next.UTC().Format("2006-01-02T15:04")
}

// UpcomingCount is the number of musicians with upcoming events (#2321).
func (d MusiciansPageData) UpcomingCount() int {
	n := 0
	for _, m := range d.Musicians {
		if m.FutureEventCount > 0 {
			n++
		}
	}
	return n
}

// v2Groups is homeGroups over the cached tag vocabulary, for v2 pages whose
// handler loads no tag map (venue #2326, tag #2328): the kind chip of an
// event row. Without a cached vocabulary the rows simply have no chip.
func v2Groups(strs I18nStrings) []HomeGroup {
	m := map[string]Tag{}
	for _, t := range loadTagVocab() {
		m[t.Slug] = t
	}
	return homeGroups(strs, m)
}
