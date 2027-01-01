package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// gancioStringOrSlice unmarshals a JSON value that may be either a string
// or an array of strings (Gancio's online_locations field varies by event).
type gancioStringOrSlice []string

func (s *gancioStringOrSlice) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '[' {
		var arr []string
		if err := json.Unmarshal(b, &arr); err != nil {
			return err
		}
		*s = arr
		return nil
	}
	var str string
	if err := json.Unmarshal(b, &str); err != nil {
		return err
	}
	if str != "" {
		*s = []string{str}
	} else {
		*s = nil
	}
	return nil
}

type gancioEvent struct {
	ID              int64               `json:"id"`
	Title           string              `json:"title"`
	Slug            string              `json:"slug"`
	StartDatetime   int64               `json:"start_datetime"`
	EndDatetime     int64               `json:"end_datetime"`
	Tags            []string            `json:"tags"`
	OnlineLocations gancioStringOrSlice `json:"online_locations"`
	MultiDate       bool                `json:"multidate"`
	ParentID        *int64              `json:"parentId"`
	Place           struct {
		ID        int64    `json:"id"`
		Name      string   `json:"name"`
		Address   string   `json:"address"`
		Latitude  *float64 `json:"latitude"`
		Longitude *float64 `json:"longitude"`
	} `json:"place"`
}

// gancioBaseURL returns the scheme+host of a Gancio API URL so that event
// page URLs can be constructed as <base>/event/<slug>.
func gancioBaseURL(rawURL string) string {
	if u, err := url.Parse(rawURL); err == nil && u.Host != "" {
		return u.Scheme + "://" + u.Host
	}
	return ""
}

// parseGancioAddress splits a Gancio place address string into town and
// country.  Gancio typically stores addresses like
// "Street, ZIP City, Country" (locale-dependent).  We take the last
// comma-separated segment as country and the second-to-last (minus any
// leading ZIP code) as town.
func parseGancioAddress(address string) (town, country string) {
	parts := strings.Split(address, ", ")
	if len(parts) == 0 {
		return "", ""
	}
	country = strings.TrimSpace(parts[len(parts)-1])
	if len(parts) >= 2 {
		raw := strings.TrimSpace(parts[len(parts)-2])
		// Strip leading ZIP code: "65929 Frankfurt am Main" → "Frankfurt am Main"
		if idx := strings.IndexByte(raw, ' '); idx > 0 {
			if _, err := strconv.Atoi(raw[:idx]); err == nil {
				raw = strings.TrimSpace(raw[idx+1:])
			}
		}
		town = raw
	}
	return town, country
}

func gancioEventsToRequests(events []gancioEvent, src FetchSource) []EventCreateRequest {
	base := gancioBaseURL(src.URL)
	now := time.Now().UTC()
	var reqs []EventCreateRequest

	for _, ge := range events {
		if ge.Title == "" || ge.StartDatetime == 0 {
			continue
		}

		startTime := time.Unix(ge.StartDatetime, 0).UTC()
		endTime := startTime
		if ge.EndDatetime > ge.StartDatetime {
			endTime = time.Unix(ge.EndDatetime, 0).UTC()
		}
		if endTime.Before(now) {
			continue
		}

		placeAddress := ge.Place.Address
		if strings.EqualFold(strings.TrimSpace(placeAddress), "online") {
			placeAddress = "" // #2044: Gancio's online place
		}
		town, country := parseGancioAddress(placeAddress)

		tags := mergeTags(ge.Tags, src.Tags)

		var eventURL string
		if ge.Slug != "" && base != "" {
			eventURL = base + "/event/" + ge.Slug
		}

		// #2044: Gancio's online locations are the event's online link
		// (they used to be parked in booking_url). Gancio files an
		// online-only event under a place called "online": that is no venue.
		placeName := ge.Place.Name
		var attendanceMode, onlineURL string
		for _, l := range ge.OnlineLocations {
			if u, err := url.Parse(strings.TrimSpace(l)); err == nil && u.Scheme == "https" && u.Host != "" {
				onlineURL = strings.TrimSpace(l)
				break
			}
		}
		placeIsOnline := strings.EqualFold(strings.TrimSpace(placeName), "online")
		if placeIsOnline {
			placeName = ""
		}
		if len(ge.OnlineLocations) > 0 || placeIsOnline {
			attendanceMode = "online"
			if placeName != "" || ge.Place.Latitude != nil {
				attendanceMode = "mixed"
			}
		}

		uid := fmt.Sprintf("%d@%s", ge.ID, strings.TrimPrefix(strings.TrimPrefix(base, "https://"), "http://"))

		req := EventCreateRequest{
			UID:           uid,
			Source:        src.URL,
			FetchSourceID: src.ID,
			EventWriteRequest: EventWriteRequest{
				Title:          ge.Title,
				StartTime:      startTime.Format(time.RFC3339),
				EndTime:        endTime.Format(time.RFC3339),
				Tags:           tags,
				URL:            eventURL,
				AttendanceMode: attendanceMode,
				OnlineURL:      onlineURL,
				OrganizationID: src.OrganizationID,
				Dances:         src.DanceIDs,
				Location: EventLocationRequest{
					Location:  placeName,
					Address:   placeAddress,
					Town:      town,
					Country:   country,
					Latitude:  ge.Place.Latitude,
					Longitude: ge.Place.Longitude,
				},
			},
		}
		reqs = append(reqs, req)
	}
	return reqs
}

// parseGancioJSONToRequests converts a Gancio /api/events JSON body to
// EventCreateRequests without touching the database. Used by the preview endpoint.
func parseGancioJSONToRequests(body []byte, src FetchSource) ([]EventCreateRequest, error) {
	var events []gancioEvent
	if err := json.Unmarshal(stripBOM(body), &events); err != nil {
		return nil, fmt.Errorf("parse gancio JSON: %w", err)
	}
	return gancioEventsToRequests(events, src), nil
}

func importFromGancioJSON(ctx context.Context, src FetchSource) ([]Event, ImportCounts, error) {
	return importParsedFeed(ctx, src, func(body []byte) ([]EventCreateRequest, error) {
		return parseGancioJSONToRequests(body, src)
	})
}

// gancioJSONProbe returns true when the URL looks like a Gancio API events endpoint.
func gancioJSONProbe(rawURL string) bool {
	lower := strings.ToLower(rawURL)
	return strings.Contains(lower, "/api/events")
}
