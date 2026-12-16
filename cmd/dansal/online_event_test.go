package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	ics "github.com/arran4/golang-ical"
)

// TestEventAttendanceRoundTrip covers #2044's API side: the migration is
// idempotent, attendance_mode/online_url round-trip through PUT and PATCH,
// invalid values are refused, PATCH without the fields and PUT without a
// mode keep them, an offline event keeps no link, and an online event
// without venue saves and is not on the "no venue" worklist.
func TestEventAttendanceRoundTrip(t *testing.T) {
	setupDedupTestDB(t)
	migrateDB() // second run: migration 61 and its safety net are idempotent
	db.Exec("INSERT INTO users (id, email, display_name, role) VALUES (1, 'admin@example.test', 'Admin', 'admin')")

	read := func(id int) Event {
		t.Helper()
		e, err := getEventByID(db, id)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	send := func(method string, id int, body string) *httptest.ResponseRecorder {
		r := entityReq(method, "/api/v1/events/x", body)
		r.SetPathValue("id", strconv.Itoa(id))
		if method == "PATCH" {
			r.Header.Set("Content-Type", "application/merge-patch+json")
		}
		w := httptest.NewRecorder()
		if method == "PUT" {
			updateEvent(w, r)
		} else {
			patchEvent(w, r)
		}
		return w
	}

	id, _, _, err := insertEvent(db, EventInput{Title: "Session", StartTime: 1900000000, EndTime: 1900003600, IsPublished: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := read(id).AttendanceMode; got != "offline" {
		t.Fatalf("default attendance_mode = %q, want offline", got)
	}

	putBody := func(extra string) string {
		return `{"title":"Session","start_time":"2030-03-01T20:00:00Z","end_time":"2030-03-01T23:00:00Z"` + extra + `}`
	}
	if w := send("PUT", id, putBody(`,"attendance_mode":"mixed","online_url":" https://stream.example/live "`)); w.Code != http.StatusOK {
		t.Fatalf("PUT status = %d, body=%s", w.Code, w.Body.String())
	}
	if e := read(id); e.AttendanceMode != "mixed" || e.OnlineURL != "https://stream.example/live" {
		t.Fatalf("after PUT: mode=%q url=%q", e.AttendanceMode, e.OnlineURL)
	}
	// An older client's PUT without the fields keeps them.
	if w := send("PUT", id, putBody("")); w.Code != http.StatusOK {
		t.Fatalf("PUT status = %d", w.Code)
	}
	if e := read(id); e.AttendanceMode != "mixed" || e.OnlineURL != "https://stream.example/live" {
		t.Errorf("PUT without mode changed it: mode=%q url=%q", e.AttendanceMode, e.OnlineURL)
	}
	// PATCH without the fields keeps them, too.
	if w := send("PATCH", id, `{"title":"Session 2"}`); w.Code != http.StatusOK {
		t.Fatalf("PATCH status = %d, body=%s", w.Code, w.Body.String())
	}
	if e := read(id); e.AttendanceMode != "mixed" || e.OnlineURL == "" {
		t.Errorf("PATCH without fields changed them: mode=%q url=%q", e.AttendanceMode, e.OnlineURL)
	}
	// Invalid values.
	for _, body := range []string{`{"attendance_mode":"virtual"}`, `{"attendance_mode":""}`, `{"online_url":"http://insecure.example"}`, `{"online_url":"javascript:alert(1)"}`} {
		if w := send("PATCH", id, body); w.Code != http.StatusBadRequest {
			t.Errorf("PATCH %s: status = %d, want 400", body, w.Code)
		}
	}
	if w := send("PUT", id, putBody(`,"attendance_mode":"online","online_url":"ftp://x"`)); w.Code != http.StatusBadRequest {
		t.Errorf("PUT bad url: status = %d, want 400", w.Code)
	}
	// Back to offline: the link goes.
	if w := send("PATCH", id, `{"attendance_mode":"offline"}`); w.Code != http.StatusOK {
		t.Fatalf("PATCH status = %d", w.Code)
	}
	if e := read(id); e.AttendanceMode != "offline" || e.OnlineURL != "" {
		t.Errorf("offline kept a link: mode=%q url=%q", e.AttendanceMode, e.OnlineURL)
	}

	// Create an online event without any venue.
	body := `{"title":"Online class","start_time":"2033-06-01T20:00:00Z","end_time":"2033-06-01T21:00:00Z","attendance_mode":"online","online_url":"https://meet.example/abc"}`
	r := entityReq("POST", "/api/v1/events", body)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	createEvent(w, r)
	if w.Code != 201 && w.Code != 200 {
		t.Fatalf("create status = %d, body=%s", w.Code, w.Body.String())
	}
	var created []Event
	json.Unmarshal(w.Body.Bytes(), &created)
	if len(created) != 1 || created[0].AttendanceMode != "online" || created[0].OnlineURL != "https://meet.example/abc" || created[0].LocationID != nil {
		t.Fatalf("created = %+v", created)
	}
	// An offline event without venue for comparison.
	insertEvent(db, EventInput{Title: "Venue unknown", StartTime: 2001000000, EndTime: 2001003600, IsPublished: true})

	list := func(q string) []Event {
		t.Helper()
		r := entityReq("GET", "/api/v1/events?"+q, "")
		w := httptest.NewRecorder()
		getEvents(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", q, w.Code, w.Body.String())
		}
		var out []Event
		json.Unmarshal(w.Body.Bytes(), &out)
		return out
	}
	titles := func(evs []Event) string {
		var s []string
		for _, e := range evs {
			s = append(s, e.Title)
		}
		return strings.Join(s, "|")
	}
	if got := titles(list("no_location=true&include_past=true")); strings.Contains(got, "Online class") || !strings.Contains(got, "Venue unknown") {
		t.Errorf("no-venue worklist = %q: online event listed, or offline one missing", got)
	}
	if got := titles(list("online=online&include_past=true")); got != "Online class" {
		t.Errorf("online=online gives %q", got)
	}
	if got := titles(list("online=offline&include_past=true")); strings.Contains(got, "Online class") || !strings.Contains(got, "Venue unknown") {
		t.Errorf("online=offline gives %q", got)
	}
}

// TestFeedUpdateKeepsManualAttendance: a feed re-import without online
// information must not reset a mode set by hand; one with it updates it.
func TestFeedUpdateKeepsManualAttendance(t *testing.T) {
	setupDedupTestDB(t)
	in := EventInput{Title: "Stream", UID: "u1@feed", Source: "https://feed.example/cal.ics", StartTime: 1900000000, EndTime: 1900003600, IsPublished: true}
	id, _, _, err := insertEvent(db, in)
	if err != nil {
		t.Fatal(err)
	}
	db.Exec("UPDATE events SET attendance_mode='online', online_url='https://a.example/x', changed_at=0 WHERE id=?", id)

	in.Title = "Stream (new title)"
	in.SourceLastModified = 1950000000
	if _, _, _, err := insertEvent(db, in); err != nil {
		t.Fatal(err)
	}
	e, _ := getEventByID(db, id)
	if e.AttendanceMode != "online" || e.OnlineURL != "https://a.example/x" {
		t.Errorf("feed update without online info reset it: mode=%q url=%q", e.AttendanceMode, e.OnlineURL)
	}

	in.AttendanceMode, in.OnlineURL = "mixed", "https://b.example/y"
	in.SourceLastModified = 1960000000
	if _, _, _, err := insertEvent(db, in); err != nil {
		t.Fatal(err)
	}
	if e, _ := getEventByID(db, id); e.AttendanceMode != "mixed" || e.OnlineURL != "https://b.example/y" {
		t.Errorf("feed update with online info not applied: mode=%q url=%q", e.AttendanceMode, e.OnlineURL)
	}
}

// TestICalExportConference: CONFERENCE (RFC 7986) for online/mixed events,
// LOCATION "Online" for an online event without venue, nothing for offline.
func TestICalExportConference(t *testing.T) {
	render := func(e Event) string {
		cal := ics.NewCalendar()
		addEventToCalendar(cal, e)
		return cal.Serialize()
	}
	on := render(Event{ID: 1, Title: "Class", AttendanceMode: "online", OnlineURL: "https://meet.example/abc"})
	conf := ""
	for _, l := range strings.Split(on, "\n") {
		if strings.HasPrefix(l, "CONFERENCE;") {
			conf = strings.TrimSpace(l)
		}
	}
	if !strings.Contains(conf, "VALUE=URI") || !strings.Contains(conf, "FEATURE=VIDEO") || !strings.HasSuffix(conf, ":https://meet.example/abc") {
		t.Errorf("online: no CONFERENCE in\n%s", on)
	}
	if !strings.Contains(on, "LOCATION:Online") {
		t.Errorf("online: no LOCATION:Online in\n%s", on)
	}
	mixed := render(Event{ID: 2, Title: "Bal", AttendanceMode: "mixed", OnlineURL: "https://stream.example/", Location: &Location{Location: "Hall"}})
	if !strings.Contains(mixed, "CONFERENCE;") || !strings.Contains(mixed, "LOCATION:Hall") {
		t.Errorf("mixed:\n%s", mixed)
	}
	if off := render(Event{ID: 3, Title: "Bal", AttendanceMode: "offline", Location: &Location{Location: "Hall"}}); strings.Contains(off, "CONFERENCE") {
		t.Errorf("offline has CONFERENCE:\n%s", off)
	}
}

// TestImportOnlineInformation: iCal CONFERENCE / X-GOOGLE-CONFERENCE /
// URL-only LOCATION, JSON-LD eventAttendanceMode + VirtualLocation and
// Gancio online locations set the mode and link; a URL never becomes a venue.
func TestImportOnlineInformation(t *testing.T) {
	withInstanceZone(t)
	ical := func(props string) EventCreateRequest {
		t.Helper()
		body := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\nBEGIN:VEVENT\r\nUID:x1\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:20311101T200000Z\r\nDTEND:20311101T230000Z\r\nSUMMARY:Bal\r\n" + props + "END:VEVENT\r\nEND:VCALENDAR\r\n"
		cal, zones, err := parseICalendar(strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		reqs := parseICalToRequests(cal, zones, FetchSource{URL: "https://example.org/cal.ics", ID: 1}, nil)
		if len(reqs) != 1 {
			t.Fatalf("got %d requests", len(reqs))
		}
		return reqs[0]
	}
	cases := []struct {
		name, props, mode, url, loc string
	}{
		{"conference + venue", "LOCATION:Folkhaus\r\nCONFERENCE;VALUE=URI;FEATURE=VIDEO:https://meet.example/a\r\n", "mixed", "https://meet.example/a", "Folkhaus"},
		{"google conference only", "X-GOOGLE-CONFERENCE:https://meet.google.com/abc-defg-hij\r\n", "online", "https://meet.google.com/abc-defg-hij", ""},
		{"URL as location", "LOCATION:https://zoom.example/j/123\r\n", "online", "https://zoom.example/j/123", ""},
		{"location online", "LOCATION:Online\r\n", "online", "", ""},
		{"plain venue", "LOCATION:Folkhaus\r\n", "", "", "Folkhaus"},
		{"http conference ignored", "LOCATION:Folkhaus\r\nCONFERENCE;VALUE=URI:http://insecure.example\r\n", "", "", "Folkhaus"},
	}
	for _, c := range cases {
		t.Run("ical "+c.name, func(t *testing.T) {
			r := ical(c.props)
			if r.AttendanceMode != c.mode || r.OnlineURL != c.url || r.Location.Location != c.loc {
				t.Errorf("mode=%q url=%q loc=%q, want %q %q %q", r.AttendanceMode, r.OnlineURL, r.Location.Location, c.mode, c.url, c.loc)
			}
		})
	}

	jsonld := func(event string) EventCreateRequest {
		t.Helper()
		body := []byte(`<html><script type="application/ld+json">` + event + `</script></html>`)
		reqs, err := parseJSONLDBody(body, FetchSource{URL: "https://example.org/e/1"}, nil)
		if err != nil || len(reqs) != 1 {
			t.Fatalf("reqs=%v err=%v", reqs, err)
		}
		return reqs[0]
	}
	start := time.Now().AddDate(0, 1, 0).Format("2006-01-02T15:04:05Z")
	base := `{"@context":"https://schema.org","@type":"Event","name":"Class","startDate":"` + start + `"`
	r := jsonld(base + `,"eventAttendanceMode":"https://schema.org/OnlineEventAttendanceMode","location":{"@type":"VirtualLocation","url":"https://meet.example/x"}}`)
	if r.AttendanceMode != "online" || r.OnlineURL != "https://meet.example/x" || r.Location.Location != "" {
		t.Errorf("jsonld online: %q %q %q", r.AttendanceMode, r.OnlineURL, r.Location.Location)
	}
	r = jsonld(base + `,"eventAttendanceMode":"https://schema.org/MixedEventAttendanceMode","location":[{"@type":"Place","name":"Hall"},{"@type":"VirtualLocation","url":"https://stream.example/"}]}`)
	if r.AttendanceMode != "mixed" || r.OnlineURL != "https://stream.example/" || r.Location.Location != "Hall" {
		t.Errorf("jsonld mixed: %q %q %q", r.AttendanceMode, r.OnlineURL, r.Location.Location)
	}
	r = jsonld(base + `,"location":{"@type":"Place","name":"Hall"}}`)
	if r.AttendanceMode != "" || r.Location.Location != "Hall" {
		t.Errorf("jsonld plain: %q %q", r.AttendanceMode, r.Location.Location)
	}

	ge := gancioEvent{ID: 7, Title: "Stream", StartDatetime: time.Now().Add(48 * time.Hour).Unix(), EndDatetime: time.Now().Add(50 * time.Hour).Unix()}
	ge.OnlineLocations = gancioStringOrSlice{"https://live.example/s"}
	ge.Place.Name, ge.Place.Address = "online", "online"
	reqs := gancioEventsToRequests([]gancioEvent{ge}, FetchSource{URL: "https://gancio.example/api/events", ID: 2})
	if len(reqs) != 1 || reqs[0].AttendanceMode != "online" || reqs[0].OnlineURL != "https://live.example/s" || reqs[0].Location.Location != "" || reqs[0].Location.Address != "" || reqs[0].BookingURL != "" {
		t.Errorf("gancio online: %+v", reqs)
	}
}
