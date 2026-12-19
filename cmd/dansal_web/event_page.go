package main

import (
	"fmt"
	"github.com/ademant/dansal/internal/logging"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// /event/{id} page assembly — the concurrent lookups, canManage logic, and
// title building extracted from eventHandler so the handler stays readable
// (#1031).

// eventPageData bundles the per-event data fetched concurrently to render the
// event page.
type eventPageData struct {
	org                    *Organization
	slug                   string
	posts                  []ContactPost
	members                []OrgMember
	tagMap                 map[string]Tag
	userOrgs               []Organization
	prevEvent              *Event
	nextEvent              *Event
	seriesImageURL         string // populated from event.SeriesImageURL (already in event response)
	seriesImageAIGenerated bool
	timetableHistory       []TimetableHistoryEntry
	danceDescByName        map[string]string // #1290: dance name -> its own admin-entered description, for the auto-composed default event description
	// orgUpcomingCount/venueUpcomingCount (#1469): "N upcoming events by
	// this organiser/venue" hints on a past event's page, only ever
	// populated when the event is actually over (see loadEventPageData).
	// showVenueUpcoming is false when the venue's upcoming events are
	// exactly the organiser's (same set, not just the same count) — the org
	// line alone then covers it, per #1469.
	orgUpcomingCount   int
	venueUpcomingCount int
	showOrgUpcoming    bool
	showVenueUpcoming  bool
	// nextDate (#2228): on a past event's page, the next date to go to —
	// see pickNextDate. Comes from calls the page makes anyway.
	nextDate *Event
}

// fetchEventWithFallback fetches event id, preferring the authed endpoint when
// a session token is present and falling back to the public one.
func fetchEventWithFallback(r *http.Request, client *DansalClient, id int) (Event, error) {
	// Only attempt the authed endpoint for a confirmed session (valid signed
	// user cookie). A stale/invalid token cookie would otherwise make the
	// authed call fail, then fall back to the public one — a doubled round
	// trip on every such page view (perf #1032).
	if getSessionUser(r) != nil {
		if e, err := client.GetEventAuthed(r.Context(), id, getSessionToken(r)); err == nil {
			return e, nil
		}
	}
	return client.GetEvent(r.Context(), id)
}

// loadEventPageData runs all the independent lookups needed to render the
// event page concurrently.
func loadEventPageData(r *http.Request, client *DansalClient, event Event, su *SessionUser) eventPageData {
	token := getSessionToken(r)
	needMembers := su != nil && su.Role != "admin" && event.OrganizationID != nil

	var data eventPageData
	// series_image_url and series_image_ai_generated are already included in the
	// event API response — no extra call needed.
	data.seriesImageURL = event.SeriesImageURL
	data.seriesImageAIGenerated = event.SeriesImageAIGenerated
	var errs []string
	var mu sync.Mutex
	addErr := func(fn string, err error) {
		if err == nil {
			return
		}
		mu.Lock()
		errs = append(errs, fn+": "+err.Error())
		mu.Unlock()
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		tm, err := client.GetTagMap(r.Context())
		addErr("GetTagMap", err)
		data.tagMap = tm
	}()
	if event.OrganizationID != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			o, err := client.GetOrganization(r.Context(), *event.OrganizationID)
			if err == nil {
				data.org = &o
				data.slug = effectiveSlug(o)
			} else {
				addErr("GetOrganization", err)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		posts, err := client.GetContactPosts(r.Context(), event.ID)
		addErr("GetContactPosts", err)
		data.posts = posts
	}()
	if needMembers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ms, err := client.GetOrganizationMembers(r.Context(), *event.OrganizationID, token)
			if err != nil {
				addErr("GetOrganizationMembers", err)
				return
			}
			data.members = ms
		}()
	}
	// Series siblings for prev/next navigation.
	var seriesNext *Event // #2228: the series' first published date still ahead
	if event.SeriesID != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			siblings, err := client.GetEventsBySeries(r.Context(), *event.SeriesID)
			if err != nil {
				addErr("GetEventsBySeries", err)
				return
			}
			seriesNext = firstUpcoming(siblings, time.Now())
			for i, e := range siblings {
				if e.ID == event.ID {
					if i > 0 {
						prev := siblings[i-1]
						data.prevEvent = &prev
					}
					if i < len(siblings)-1 {
						next := siblings[i+1]
						data.nextEvent = &next
					}
					break
				}
			}
		}()
	}
	// #1176: only fetch the change journal when there's a timetable to have
	// a history of — most events have none, and the section is hidden
	// entirely when TimetableHistory is empty.
	if len(event.Timetable) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h, err := client.GetTimetableHistory(r.Context(), event.ID)
			addErr("GetTimetableHistory", err)
			data.timetableHistory = h
		}()
	}
	// #1469: "N upcoming events by this organiser/venue" hints, only ever
	// fetched when the event has actually ended (no extra calls on
	// upcoming event pages). venueLocationIDs combines a room with its
	// parent building into one comma-joined filter, matching the API's
	// existing location_id=a,b OR-list support, so the venue count is a
	// single call either way.
	var orgTotal, venueTotal, venueByOrgTotal int
	var orgNext, venueNext, venueByOrgNext *Event
	eventOver := eventIsOver(event.EndTime)
	venueLocationIDs := ""
	if eventOver && event.LocationID != nil {
		venueLocationIDs = strconv.Itoa(*event.LocationID)
		if event.Location != nil && event.Location.ParentID != nil {
			venueLocationIDs += "," + strconv.Itoa(*event.Location.ParentID)
		}
	}
	if eventOver && event.OrganizationID != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			next, n, err := client.GetNextEvent(r.Context(), fmt.Sprintf("organization_id=%d", *event.OrganizationID))
			addErr("GetNextEvent(org)", err)
			orgTotal, orgNext = n, next
		}()
	}
	if eventOver && venueLocationIDs != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			next, n, err := client.GetNextEvent(r.Context(), "location_id="+venueLocationIDs)
			addErr("GetNextEvent(venue)", err)
			venueTotal, venueNext = n, next
		}()
		// Only needed to tell whether the venue's upcoming events are
		// exactly the organiser's (same set, not just the same count) —
		// see the dedup decision below.
		if event.OrganizationID != nil {
			wg.Add(1)
			go func() {
				defer wg.Done()
				next, n, err := client.GetNextEvent(r.Context(), fmt.Sprintf("location_id=%s&organization_id=%d", venueLocationIDs, *event.OrganizationID))
				addErr("GetNextEvent(venueByOrg)", err)
				venueByOrgTotal, venueByOrgNext = n, next
			}()
		}
	}
	// #1290: only needed to compose a default description, so skip the call
	// entirely when the event already has its own (the common case once
	// organizers have written real ones) or has no dances to describe.
	if event.Description == "" && len(event.DanceNames) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dances, err := client.GetDances(r.Context())
			if err != nil {
				addErr("GetDances", err)
				return
			}
			m := make(map[string]string, len(dances))
			for _, d := range dances {
				if d.Description != "" {
					m[d.Name] = d.Description
				}
			}
			data.danceDescByName = m
		}()
	}
	// For logged-in users: fetch their orgs (for assign/publish flow and save-as-template).
	if su != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			allOrgs, err := client.GetOrganizations(r.Context())
			if err != nil {
				addErr("GetOrganizations", err)
				return
			}
			if su.Role == "admin" {
				data.userOrgs = allOrgs
			} else {
				orgIDs := getUserOrgIDs(r.Context(), client, su.ID, token)
				idSet := make(map[int]bool, len(orgIDs))
				for _, oid := range orgIDs {
					idSet[oid] = true
				}
				for _, o := range allOrgs {
					if idSet[o.ID] {
						data.userOrgs = append(data.userOrgs, o)
					}
				}
			}
		}()
	}
	wg.Wait()
	for _, e := range errs {
		logging.Errorf("event page: %s", e)
	}
	if eventOver {
		data.orgUpcomingCount = orgTotal
		data.venueUpcomingCount = venueTotal
		// data.org != nil: the org-detail fetch and the org upcoming-count
		// fetch are independent calls -- the template needs the org's name
		// to render the hint, so don't show it if that call happened to fail
		// while the count call succeeded.
		data.showOrgUpcoming = orgTotal > 0 && data.org != nil
		// Same set, not just the same count: every venue event is by this
		// org (venueByOrgTotal == venueTotal) AND this org has no upcoming
		// events anywhere else (venueByOrgTotal == orgTotal) — #1469 shows
		// only the org line then.
		sameSet := event.OrganizationID != nil && venueTotal > 0 &&
			venueByOrgTotal == venueTotal && venueByOrgTotal == orgTotal
		data.showVenueUpcoming = venueTotal > 0 && !sameSet
		data.nextDate = pickNextDate(event.ID, time.Now(), seriesNext, venueByOrgNext, orgNext, venueNext)
	}
	return data
}

// firstUpcoming is the first published, non-cancelled event that starts
// at or after now (events in start order).
func firstUpcoming(events []Event, now time.Time) *Event {
	for i := range events {
		if startsAtOrAfter(events[i], now) {
			return &events[i]
		}
	}
	return nil
}

func startsAtOrAfter(e Event, now time.Time) bool {
	if !e.IsPublished || e.IsCancelled {
		return false
	}
	t, err := time.Parse(time.RFC3339, e.StartTime)
	return err == nil && !t.Before(now)
}

// pickNextDate chooses the next date shown on a past event's page (#2228):
// the first candidate, in the order given (series → organiser + venue →
// organiser → venue), that is not this event and starts at or after now.
func pickNextDate(eventID int, now time.Time, candidates ...*Event) *Event {
	for _, c := range candidates {
		if c != nil && c.ID != eventID && startsAtOrAfter(*c, now) {
			return c
		}
	}
	return nil
}

// eventCanManage reports whether su may manage event's board and bookings.
func eventCanManage(su *SessionUser, event Event, members []OrgMember) bool {
	if su == nil {
		return false
	}
	if su.Role == "admin" {
		return true
	}
	if event.OrganizationID == nil {
		return false
	}
	for _, m := range members {
		if m.UserID == su.ID {
			return true
		}
	}
	return false
}

// eventPageTitle builds the "Title – Town, Date" page title. The town is
// left out when the title already names it (#1892), e.g. "Folkfest
// Hohnstein" in Hohnstein.
func eventPageTitle(event Event, lang string) string {
	var suffix []string
	if event.Location != nil && event.Location.Town != "" &&
		!mentions(event.Title, event.Location.Town) {
		suffix = append(suffix, event.Location.Town)
	}
	if d := formatDateStr(lang, siteCfg.DateFormat(), event.StartTime); d != event.StartTime {
		suffix = append(suffix, d)
	}
	if len(suffix) == 0 {
		return truncate(event.Title, eventTitleMaxLen)
	}
	tail := strings.Join(suffix, ", ")
	// #2227: the event title is trimmed at a word boundary, town and date stay.
	return shortEventTitle(event.Title, tail) + " – " + tail
}
