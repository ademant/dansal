package main

import (
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// boardPageTitle returns a dynamic title for the /board page based on which
// type groups are present in posts. Falls back to the bare nav_board label
// when there are no posts.
func boardPageTitle(strs I18nStrings, posts []ContactPost) string {
	if len(posts) == 0 {
		return strs.T("nav_board")
	}
	var hasRides, hasSleep, hasTickets, hasLostFound bool
	for _, p := range posts {
		switch p.Type {
		case "ride_offer", "ride_request":
			hasRides = true
		case "sleep_offer", "sleep_request":
			hasSleep = true
		case "ticket_offer", "ticket_request":
			hasTickets = true
		case "lost_item", "found_item":
			hasLostFound = true
		}
	}
	n := 0
	if hasRides {
		n++
	}
	if hasSleep {
		n++
	}
	if hasTickets {
		n++
	}
	if hasLostFound {
		n++
	}
	key := "board_page_title_mixed"
	if n == 1 {
		switch {
		case hasRides:
			key = "board_page_title_rides"
		case hasSleep:
			key = "board_page_title_sleep"
		case hasTickets:
			key = "board_page_title_tickets"
		case hasLostFound:
			key = "board_page_title_lostfound"
		}
	}
	return strs.TNF(key, len(posts), len(posts))
}

// boardMetaDesc builds a meta description for /board: a fixed lead saying what
// the board is, then the top events by post count (up to 3 names + dates),
// truncated to metaDescMaxLen. With no posts it is just the lead, so the page
// never gets an empty description (#1741).
func boardMetaDesc(posts []ContactPost, strs I18nStrings, lang string) string {
	lead := strs.T("board_meta_lead")
	if len(posts) == 0 {
		return lead
	}
	type evGroup struct {
		title string
		start string
		count int
	}
	groups := map[int]*evGroup{}
	var order []int
	for _, p := range posts {
		if p.Event == nil {
			continue
		}
		g, ok := groups[p.EventID]
		if !ok {
			g = &evGroup{title: p.Event.Title, start: p.Event.StartTime}
			groups[p.EventID] = g
			order = append(order, p.EventID)
		}
		g.count++
	}
	sort.Slice(order, func(i, j int) bool {
		return groups[order[i]].count > groups[order[j]].count
	})
	var parts []string
	for i, id := range order {
		if i >= 3 {
			break
		}
		g := groups[id]
		dateStr := formatDateStr(lang, siteCfg.DateFormat(), g.start)
		entry := g.title
		if dateStr != g.start {
			entry += " (" + dateStr + ")"
		}
		parts = append(parts, entry)
	}
	desc := strings.Join(parts, ", ")
	if more := len(order) - 3; more > 0 {
		desc += " +" + strconv.Itoa(more)
	}
	if desc == "" {
		return lead
	}
	return truncate(lead+" "+desc, metaDescMaxLen)
}

type BoardData struct {
	Posts         []ContactPost
	TownFilter    string
	Query         string
	Towns         []string
	ShowRides     bool
	ShowSleep     bool
	ShowTickets   bool
	ShowLostFound bool
	ResendSent    bool    // true when redirected back from POST /board/resend-manage
	RenewSent     bool    // true when redirected back from POST /board/renew-session
	RenewDone     bool    // true when redirected back from GET /board/renew-session/{token} (session set)
	Events        []Event // v2 (#2288): upcoming events for the new-entry form's picker
}

func boardHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()

		// Type group toggles: default all on; individual group off only if explicitly excluded.
		showRides := q.Get("rides") != "0"
		showSleep := q.Get("sleep") != "0"
		showTickets := q.Get("tickets") != "0"
		showLostFound := q.Get("lostfound") != "0"

		var typeList []string
		if showRides {
			typeList = append(typeList, "ride_offer", "ride_request")
		}
		if showSleep {
			typeList = append(typeList, "sleep_offer", "sleep_request")
		}
		if showTickets {
			typeList = append(typeList, "ticket_offer", "ticket_request")
		}
		if showLostFound {
			typeList = append(typeList, "lost_item", "found_item")
		}

		params := url.Values{}
		if len(typeList) < 8 { // if not all types, pass the filter
			params.Set("type", strings.Join(typeList, ","))
		}
		townFilter := q.Get("town")
		search := q.Get("q")
		if townFilter != "" {
			params.Set("town", townFilter)
		}
		if search != "" {
			params.Set("q", search)
		}

		var posts, allPosts []ContactPost
		if len(params) > 0 {
			// Filtered view: the town dropdown needs the unfiltered list, so
			// run both fetches concurrently instead of back-to-back (#1032).
			err := fetchParallel(
				func() error {
					p, eErr := client.GetAllContactPosts(r.Context(), params)
					if eErr != nil {
						return eErr
					}
					posts = p
					return nil
				},
				func() error {
					p, eErr := client.GetAllContactPosts(r.Context(), url.Values{})
					if eErr != nil {
						return eErr
					}
					allPosts = p
					return nil
				},
			)
			if err != nil {
				logHTTPError(w, r, err, "could not load board posts", http.StatusBadGateway)
				return
			}
		} else {
			var err error
			posts, err = client.GetAllContactPosts(r.Context(), params)
			if err != nil {
				logHTTPError(w, r, err, "could not load board posts", http.StatusBadGateway)
				return
			}
			allPosts = posts
		}
		townSet := map[string]struct{}{}
		for _, p := range allPosts {
			if p.Event != nil && p.Event.Town != "" {
				townSet[p.Event.Town] = struct{}{}
			}
		}
		towns := make([]string, 0, len(townSet))
		for t := range townSet {
			towns = append(towns, t)
		}
		sort.Strings(towns)

		strs := i18n.Strings(i18n.detectLang(r))
		title := boardPageTitle(strs, allPosts)
		data := BoardData{
			Posts:         posts,
			TownFilter:    townFilter,
			Query:         search,
			Towns:         towns,
			ShowRides:     showRides,
			ShowSleep:     showSleep,
			ShowTickets:   showTickets,
			ShowLostFound: showLostFound,
			// #1486: tokens issued lazily in JS on first user interaction
			ResendSent: q.Get("resend") == "1",
			RenewSent:  q.Get("renew") == "1",
			RenewDone:  q.Get("renewed") == "1",
		}
		if variantForRequest(r) != variantV1 {
			// The cached upcoming list; without it the form only lacks choices.
			if evs, err := client.GetEvents(r.Context(), ""); err == nil {
				data.Events = evs
			}
		}
		td := tmplData(r, cfg, i18n, title, data)
		td.MetaDescription = boardMetaDesc(allPosts, strs, i18n.detectLang(r))
		renderTemplate(w, tmpls.page(r, "board"), td)
	}
}
