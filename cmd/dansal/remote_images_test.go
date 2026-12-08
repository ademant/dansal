package main

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestRemoteImageStaging(t *testing.T) {
	setupDedupTestDB(t)
	old := notifyRemoteImage
	t.Cleanup(func() { notifyRemoteImage = old })
	notified := make(chan int, 10)
	notifyRemoteImage = func(eventID int, _ string) { notified <- eventID }

	start := time.Now().Add(48 * time.Hour).Truncate(time.Hour)
	mk := func(title, code string, published bool) int {
		var counts ImportCounts
		var all []Event
		evs, err := importSingleEvent(db, *apTestEvent(title, start), nil, "", &counts, &all)
		if err != nil || len(evs) != 1 {
			t.Fatal(err)
		}
		db.Exec("UPDATE events SET short_code = ?, is_published = ? WHERE id = ?", code, published, evs[0].ID)
		return evs[0].ID
	}
	bal := mk("Bal A", "aaaa1111", true)
	other := mk("Bal B", "bbbb2222", true)
	mk("Draft", "cccc3333", false)

	const actor = "https://pixel.example/users/ann"
	call := func(p remoteImagePayload) string {
		t.Helper()
		res := adminRemoteImage(adminRequest{RemoteImage: &p})
		if !res.OK {
			return "error: " + res.Error
		}
		return res.Data.(map[string]any)["status"].(string)
	}
	up := func(note, url string, codes ...string) string {
		return call(remoteImagePayload{Action: "upsert", Actor: actor, NoteID: note, URL: url, Alt: "dancers", Codes: codes})
	}
	n1 := "https://pixel.example/p/ann/1"
	for name, c := range map[string]struct{ url, codes, want string }{
		"no match":    {"https://pixel.example/m/1.jpg", "ffff0000", "ignored"},
		"ambiguous":   {"https://pixel.example/m/1.jpg", "aaaa1111 bbbb2222", "ignored"},
		"draft event": {"https://pixel.example/m/1.jpg", "cccc3333", "ignored"},
		"http url":    {"http://pixel.example/m/1.jpg", "aaaa1111", "ignored"},
		"javascript":  {"javascript:alert(1)", "aaaa1111", "ignored"},
	} {
		codes := strings.Fields(c.codes)
		if got := up("https://pixel.example/p/x-"+name, c.url, codes...); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
	if got := up(n1, "https://cdn.example/m/1.jpg", "AAAA1111", "aaaa1111"); got != "pending" {
		t.Fatalf("stage: %s", got)
	}
	if id := <-notified; id != bal {
		t.Errorf("notified %d", id)
	}
	ev, _ := getEventByID(db, bal)
	if ev.RemoteImageURL != "" {
		t.Error("pending image shown")
	}
	// Approve through the API.
	var riID int
	db.QueryRow("SELECT id FROM event_remote_images WHERE note_id = ?", n1).Scan(&riID)
	act := func(method, path string, h http.HandlerFunc) int {
		rr := httptest.NewRecorder()
		r := httptest.NewRequest(method, path, nil)
		r.SetPathValue("id", strconv.Itoa(riID))
		r.Header.Set("X-User-Role", RoleAdmin)
		h(rr, r)
		return rr.Code
	}
	if c := act("POST", "/api/v1/remote-images/x/approve", remoteImageActionHandler); c != http.StatusNoContent {
		t.Fatalf("approve %d", c)
	}
	ev, _ = getEventByID(db, bal)
	if ev.RemoteImageURL != "https://cdn.example/m/1.jpg" || ev.RemoteImageAlt != "dancers" || ev.RemoteImageSource != n1 {
		t.Errorf("approved: %q %q", ev.RemoteImageURL, ev.RemoteImageAlt)
	}
	// Another actor can't take over the note.
	if got := call(remoteImagePayload{Action: "upsert", Actor: "https://evil.example/u", NoteID: n1, URL: "https://evil.example/x.jpg", Codes: []string{"aaaa1111"}}); got[:5] != "error" {
		t.Errorf("takeover: %s", got)
	}
	// Alt edit keeps approval; a new photo needs approval again.
	call(remoteImagePayload{Action: "upsert", Actor: actor, NoteID: n1, URL: "https://cdn.example/m/1.jpg", Alt: "new alt", Codes: []string{"aaaa1111"}})
	if ev, _ = getEventByID(db, bal); ev.RemoteImageAlt != "new alt" {
		t.Errorf("alt edit: %q", ev.RemoteImageAlt)
	}
	if got := up(n1, "https://cdn.example/m/2.jpg", "bbbb2222"); got != "pending" {
		t.Errorf("moved: %s", got)
	}
	<-notified
	if ev, _ = getEventByID(db, bal); ev.RemoteImageURL != "" {
		t.Error("moved image still on first event")
	}
	// Hashtag removed → detached; Delete of an unknown note is fine.
	if got := up(n1, "https://cdn.example/m/2.jpg"); got != "removed" {
		t.Errorf("hashtag removed: %s", got)
	}
	up(n1, "https://cdn.example/m/2.jpg", "bbbb2222")
	<-notified
	if got := call(remoteImagePayload{Action: "remove", Actor: actor, NoteID: n1}); got != "removed" {
		t.Errorf("remove: %s", got)
	}
	var n int
	if db.QueryRow("SELECT COUNT(*) FROM event_remote_images").Scan(&n); n != 0 {
		t.Errorf("%d images left", n)
	}
	db.QueryRow("SELECT COUNT(*) FROM events WHERE id = ?", other).Scan(&n)
	if n != 1 {
		t.Error("event deleted with the image")
	}
	// List + non-admin refused.
	rr := httptest.NewRecorder()
	listRemoteImagesHandler(rr, httptest.NewRequest("GET", "/api/v1/remote-images", nil))
	if rr.Code != http.StatusForbidden {
		t.Errorf("anonymous list: %d", rr.Code)
	}
}
