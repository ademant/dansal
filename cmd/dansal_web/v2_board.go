package main

import (
	"net/http"
	"strconv"
	"strings"
)

// v2 bulletin board (#2288): the categories the board's filter chips and
// new-entry form use, and the route that lets that form pick its event.

// boardCategory maps a contact-post type to its board category: ride, sleep,
// ticket or lostfound ("" for an unknown type).
func boardCategory(typ string) string {
	switch typ {
	case "ride_offer", "ride_request":
		return "ride"
	case "sleep_offer", "sleep_request":
		return "sleep"
	case "ticket_offer", "ticket_request":
		return "ticket"
	case "lost_item", "found_item":
		return "lostfound"
	}
	return ""
}

// boardIsOffer: an offer (ride, place to sleep, ticket, a found item) rather
// than a request (a lost item is someone looking for it).
func boardIsOffer(typ string) bool {
	return strings.HasSuffix(typ, "_offer") || typ == "found_item"
}

// boardPostType composes a post type from the v2 form's category and
// direction ("offer"/"request"); "" when the category is unknown, which the
// API refuses as a missing type.
func boardPostType(category, dir string) string {
	offer := dir != "request"
	switch category {
	case "ride", "sleep", "ticket":
		if offer {
			return category + "_offer"
		}
		return category + "_request"
	case "lostfound":
		if offer {
			return "found_item"
		}
		return "lost_item"
	}
	return ""
}

// boardCounts counts posts per category and direction for the filter chips:
// keys "all", the four categories, "offer" and "request".
func boardCounts(posts []ContactPost) map[string]int {
	n := map[string]int{"all": len(posts)}
	for _, p := range posts {
		n[boardCategory(p.Type)]++
		if boardIsOffer(p.Type) {
			n["offer"]++
		} else {
			n["request"]++
		}
	}
	return n
}

// boardNewPostHandler serves POST /board/post: the v2 board's new-entry
// form, which chooses its event in the form instead of the URL. It composes
// the type and hands over to the per-event handler, so tokens, throttling,
// verification (email/Telegram) and the result message on the event page
// stay one code path.
func boardNewPostHandler(post http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.Atoi(r.FormValue("event_id"))
		if err != nil || id <= 0 {
			http.Redirect(w, r, "/board#neu", http.StatusSeeOther)
			return
		}
		r.Form.Set("type", boardPostType(r.FormValue("category"), r.FormValue("dir")))
		r.SetPathValue("id", strconv.Itoa(id))
		post(w, r)
	}
}
