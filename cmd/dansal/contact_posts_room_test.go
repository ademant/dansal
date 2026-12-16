package main

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
)

// TestBoardTownFilterIncludesRoomEvents covers #2186: the board's town filter
// compared the room's own (empty) town, so posts for events held in a room
// never matched the building's town, and the shown town was empty.
func TestBoardTownFilterIncludesRoomEvents(t *testing.T) {
	setupDedupTestDB(t)
	near, far := roomFilterFixture(t) // rooms in Bonn and Paris, no town of their own
	for i, ev := range []int{near, far} {
		if _, err := db.Exec(
			`INSERT INTO contact_posts (event_id, type, city, persons, nickname, email, manage_token, email_verified, expires_at)
			 VALUES (?, 'ride_offer', 'Köln', 1, 'Rider', 'rider@example.com', ?, 1, 9999999999)`,
			ev, "room-tok-"+string(rune('a'+i)),
		); err != nil {
			t.Fatalf("insert post: %v", err)
		}
	}

	w := httptest.NewRecorder()
	listAllContactPosts(w, httptest.NewRequest("GET", "/api/v1/contact-posts?town=bonn", nil))
	if w.Code != 200 {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	var posts []ContactPost
	if err := json.Unmarshal(w.Body.Bytes(), &posts); err != nil {
		t.Fatalf("decode: %v, body=%s", err, w.Body.String())
	}
	if len(posts) != 1 || posts[0].EventID != near {
		t.Fatalf("posts = %+v, want only the post of the Bonn room event %d", posts, near)
	}
	if posts[0].Event == nil || posts[0].Event.Town != "Bonn" {
		t.Errorf("event town = %+v, want inherited %q", posts[0].Event, "Bonn")
	}
	if tc := w.Header().Get("X-Total-Count"); tc != "1" {
		t.Errorf("X-Total-Count = %q, want 1", tc)
	}
}
