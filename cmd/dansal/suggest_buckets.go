package main

// #2382: the per-address cap on open suggestions counts venues ("buckets"),
// not events, so a year of dates at one venue uses one place. A bucket is
// the suggester address plus a venue; two suggestions share a venue when
// they are in the same building (a room counts as its building) or in the
// same geohash cell, the #2365 duplicate rule (sameGeoCell). Suggestions
// without a venue share one bucket. max_open_tokens_per_address keeps its
// meaning for registrations, bookings, board and feed suggestions.

const (
	errCodeSuggestTooManyVenues = "suggest_too_many_venues"
	errCodeSuggestVenueFull     = "suggest_venue_full"
)

// suggestBuckets describes an address's open suggestions, the new one
// included, grouped by venue.
type suggestBuckets struct {
	Count    int  // venues with at least one open suggestion
	NewVenue bool // the new suggestion is alone in its bucket
	InBucket int  // open suggestions in the new one's bucket, itself included
}

// sameSuggestVenue reports whether two suggestions fall into one bucket.
func sameSuggestVenue(a, b dupEvent) bool {
	if a.TopID == 0 || b.TopID == 0 {
		return a.TopID == b.TopID // no venue: the shared bucket
	}
	return a.TopID == b.TopID || sameGeoCell(a, b)
}

// planSuggestBuckets groups open (which contains newID) into buckets.
func planSuggestBuckets(open []dupEvent, newID int) suggestBuckets {
	root := make([]int, len(open))
	for i := range root {
		root[i] = i
	}
	var find func(int) int
	find = func(i int) int {
		if root[i] != i {
			root[i] = find(root[i])
		}
		return root[i]
	}
	for i := range open {
		for j := i + 1; j < len(open); j++ {
			if sameSuggestVenue(open[i], open[j]) {
				root[find(i)] = find(j)
			}
		}
	}
	var b suggestBuckets
	size := map[int]int{}
	newAt := -1
	for i, e := range open {
		size[find(i)]++
		if e.ID == newID {
			newAt = i
		}
	}
	b.Count = len(size)
	if newAt >= 0 {
		b.InBucket = size[find(newAt)]
		b.NewVenue = b.InBucket == 1
	}
	return b
}

// refusal returns the error code and message when the new suggestion is
// over a limit (perVenue 0 = no per-venue limit), else "".
func (b suggestBuckets) refusal(maxVenues, perVenue int) (code, msg string) {
	if b.NewVenue && b.Count > maxVenues {
		return errCodeSuggestTooManyVenues, "Too many venues with pending suggestions for this address. Please wait for existing ones to be reviewed first, or suggest further dates at one of these venues."
	}
	if perVenue > 0 && b.InBucket > perVenue {
		return errCodeSuggestVenueFull, "Too many pending suggestions for this venue. Please wait for existing ones to be reviewed first."
	}
	return "", ""
}

// loadSuggestBuckets groups the address's unpublished suggestions, the
// just-inserted newID among them (q is the inserting transaction).
func loadSuggestBuckets(q querier, email string, newID int) (suggestBuckets, error) {
	rows, err := q.Query(dupEventSelect+` WHERE LOWER(e.suggester_email) = LOWER(?) AND e.is_published = 0`, email)
	if err != nil {
		return suggestBuckets{}, err
	}
	defer rows.Close()
	var open []dupEvent
	for rows.Next() {
		e, err := scanDupEvent(rows)
		if err != nil {
			return suggestBuckets{}, err
		}
		open = append(open, e)
	}
	if err := rows.Err(); err != nil {
		return suggestBuckets{}, err
	}
	return planSuggestBuckets(open, newID), nil
}
