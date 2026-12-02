package main

import (
	"strings"
)

// Organization home town (#1936): the city an organization demonstrably acts
// in, used by the web frontend as a city-level schema.org Place for events
// that have no location of their own. Only set when the org resolves to one
// town; never a venue, never coordinates.

// orgHomeVenue is one distinct (town, region, country) of a location linked to
// an organization via location_organizations.
type orgHomeVenue struct {
	Town, Region, CountryCode string
}

// orgHomeEventTown is the number of an organization's located, published
// events in one (town, region, country).
type orgHomeEventTown struct {
	Town, Region, CountryCode string
	Count                     int
}

// OrgHome is the resolved home town of an organization.
type OrgHome struct {
	Town        string
	Region      string // "" when the org's locations in Town disagree
	CountryCode string // "" when absent or ambiguous; the web side defaults it
}

const (
	orgHomeMinEvents    = 3    // step 2: fewest located events to infer a town from
	orgHomeShare        = 0.90 // steps 2 and 3: share of events in the home town
	orgHomeStrictEvents = 5    // step 3: below this, all events must be in the town
)

// resolveOrgHome applies the #1936 rule to one organization's linked venues
// and event distribution. Towns compare case-insensitively; empty towns are
// ignored throughout.
func resolveOrgHome(venues []orgHomeVenue, events []orgHomeEventTown) (OrgHome, bool) {
	key := func(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

	perTown := map[string]int{}
	total := 0
	for _, e := range events {
		if k := key(e.Town); k != "" {
			perTown[k] += e.Count
			total += e.Count
		}
	}

	// Step 1: exactly one distinct town among the linked venues.
	candidate := ""
	for _, v := range venues {
		k := key(v.Town)
		if k == "" {
			continue
		}
		if candidate == "" {
			candidate = k
		} else if candidate != k {
			candidate = ""
			break
		}
	}

	// Step 2: otherwise ≥ orgHomeMinEvents located events, ≥ 90 % in one town.
	if candidate == "" {
		if total < orgHomeMinEvents {
			return OrgHome{}, false
		}
		for k, n := range perTown {
			if float64(n) >= orgHomeShare*float64(total) {
				candidate = k
			}
		}
		if candidate == "" {
			return OrgHome{}, false
		}
	}

	// Step 3: the events must agree — protects single-venue national orgs.
	if total > 0 {
		n := perTown[candidate]
		if total < orgHomeStrictEvents && n != total {
			return OrgHome{}, false
		}
		if total >= orgHomeStrictEvents && float64(n) < orgHomeShare*float64(total) {
			return OrgHome{}, false
		}
	}

	// Display name, region and country come from the locations in the home
	// town: the linked venues when there are any, else the event locations.
	var spelled, regions, countries []string
	for _, v := range venues {
		if key(v.Town) == candidate {
			spelled = append(spelled, strings.TrimSpace(v.Town))
			regions = append(regions, v.Region)
			countries = append(countries, v.CountryCode)
		}
	}
	if len(spelled) == 0 {
		for _, e := range events {
			if key(e.Town) == candidate {
				spelled = append(spelled, strings.TrimSpace(e.Town))
				regions = append(regions, e.Region)
				countries = append(countries, e.CountryCode)
			}
		}
	}
	if len(spelled) == 0 {
		return OrgHome{}, false
	}
	return OrgHome{
		Town:        spelled[0],
		Region:      agreedValue(regions, false),
		CountryCode: agreedValue(countries, true),
	}, true
}

// agreedValue returns the single non-empty value all vals share
// (case-insensitively), or "" when any is empty or two differ. upper
// normalises the result (country codes).
func agreedValue(vals []string, upper bool) string {
	out := ""
	for _, v := range vals {
		v = strings.TrimSpace(v)
		if v == "" {
			return ""
		}
		if out == "" {
			out = v
		} else if !strings.EqualFold(out, v) {
			return ""
		}
	}
	if upper {
		return strings.ToUpper(out)
	}
	return out
}

// A room (parent_id set) inherits an empty town/region/country from its
// building, as inheritLocationFields does at read time.
const (
	orgHomeTownExpr  = `COALESCE(NULLIF(l.town,''), p.town, '')`
	orgHomePlaceCols = orgHomeTownExpr + `,
		COALESCE(NULLIF(l.region,''), p.region, ''),
		COALESCE(NULLIF(l.country_code,''), p.country_code, '')`
)

// loadOrgHomes resolves the home town of every organization in two grouped
// queries (the bulk pattern of FetchSourceIDs, #1163) rather than a
// correlated subquery per org.
func loadOrgHomes(q querier) map[int]OrgHome {
	venues := map[int][]orgHomeVenue{}
	if rows, err := q.Query(`
		SELECT lo.organization_id, ` + orgHomePlaceCols + `
		  FROM location_organizations lo
		  JOIN locations l ON l.id = lo.location_id
		  LEFT JOIN locations p ON p.id = l.parent_id
		 WHERE ` + orgHomeTownExpr + ` <> ''
		 GROUP BY 1,2,3,4`); err == nil {
		for rows.Next() {
			var id int
			var v orgHomeVenue
			if rows.Scan(&id, &v.Town, &v.Region, &v.CountryCode) == nil {
				venues[id] = append(venues[id], v)
			}
		}
		rows.Close()
	}
	events := map[int][]orgHomeEventTown{}
	if rows, err := q.Query(`
		SELECT e.organization_id, ` + orgHomePlaceCols + `, COUNT(*)
		  FROM events e
		  JOIN locations l ON l.id = e.location_id
		  LEFT JOIN locations p ON p.id = l.parent_id
		 WHERE e.is_published = 1 AND e.organization_id IS NOT NULL
		   AND ` + orgHomeTownExpr + ` <> ''
		 GROUP BY 1,2,3,4`); err == nil {
		for rows.Next() {
			var id int
			var t orgHomeEventTown
			if rows.Scan(&id, &t.Town, &t.Region, &t.CountryCode, &t.Count) == nil {
				events[id] = append(events[id], t)
			}
		}
		rows.Close()
	}
	homes := map[int]OrgHome{}
	for id := range venues {
		if h, ok := resolveOrgHome(venues[id], events[id]); ok {
			homes[id] = h
		}
	}
	for id := range events {
		if _, done := homes[id]; done {
			continue
		}
		if _, hasVenues := venues[id]; hasVenues {
			continue // already resolved (and rejected) above
		}
		if h, ok := resolveOrgHome(nil, events[id]); ok {
			homes[id] = h
		}
	}
	return homes
}

// setOrgHome copies h onto o.
func (o *Organization) setOrgHome(h OrgHome) {
	o.HomeTown, o.HomeRegion, o.HomeCountryCode = h.Town, h.Region, h.CountryCode
}
