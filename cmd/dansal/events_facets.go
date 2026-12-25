package main

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// EventPlaceFacet is one (country, region, town) with its number of
// matching events (#2363). Region and town are the raw stored values; a
// room counts with its building's.
type EventPlaceFacet struct {
	CountryCode string `json:"country_code"`
	Country     string `json:"country"` // a stored country name (raw)
	Region      string `json:"region"`
	Town        string `json:"town"`
	Count       int    `json:"count"`
}

// getEventFacets is GET /api/v1/events/facets: how many published events
// match the list filters, per country / region / town. Always public and
// published-only, like nearby-counts. Events without a country are left
// out. Time window as the list: upcoming by default, include_past and
// end_time_after/end_time_before as on GET /api/v1/events.
func getEventFacets(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	where := "WHERE e.is_published = 1"
	args := []any{}
	if q.Get("include_past") != "true" {
		where += " AND e.end_time >= ?"
		args = append(args, time.Now().Unix())
	}
	for _, p := range []struct{ param, op string }{{"end_time_after", ">"}, {"end_time_before", "<"}} {
		if v := q.Get(p.param); v != "" {
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				where += " AND e.end_time " + p.op + " ?"
				args = append(args, n)
			}
		}
	}
	if err := applyEventFilters(r, &where, &args); err != nil {
		writeError(w, err.Error(), http.StatusBadRequest)
		return
	}
	where += " AND COALESCE(" + evCountrySQL + ", '') <> ''"
	rows, err := db.Query(`SELECT UPPER(`+evCountrySQL+`), COALESCE(MAX(COALESCE(NULLIF(l.country,''), lp.country)), ''),
		COALESCE(`+evRegionSQL+`, ''), COALESCE(`+evTownSQL+`, ''), COUNT(*)
		FROM events e `+eventLocationJoins+` `+where+`
		GROUP BY 1, 3, 4 ORDER BY 1, 3, 4`, args...)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	defer rows.Close()
	out := []EventPlaceFacet{}
	for rows.Next() {
		var f EventPlaceFacet
		if err := rows.Scan(&f.CountryCode, &f.Country, &f.Region, &f.Town, &f.Count); err != nil {
			writeInternalError(w, err)
			return
		}
		f.Region, f.Town = strings.TrimSpace(f.Region), strings.TrimSpace(f.Town)
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		writeInternalError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}
