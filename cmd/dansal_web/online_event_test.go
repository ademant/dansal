package main

import (
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

// renderEventPageForOnline renders event.html for e and returns the HTML and
// the Event node of its first JSON-LD block.
func renderEventPageForOnline(t *testing.T, e Event) (string, map[string]any) {
	t.Helper()
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	siteCfg = newSiteSettingsCache(db)

	tmpls := loadTemplates()
	req := httptest.NewRequest(http.MethodGet, "/events/1", nil)
	rec := httptest.NewRecorder()
	renderTemplate(rec, tmpls.event, tmplData(req, &Config{Domain: "example.test"}, loadI18n(""), "Test", EventData{Event: e}))
	body, _ := io.ReadAll(rec.Body)
	page := string(body)
	if strings.Contains(page, "template error") {
		t.Fatalf("template execution error: %s", page[max(0, len(page)-300):])
	}
	m := regexp.MustCompile(`(?s)<script type="application/ld\+json">(.*?)</script>`).FindStringSubmatch(page)
	if m == nil {
		t.Fatal("no JSON-LD")
	}
	var doc struct {
		Graph []map[string]any `json:"@graph"`
	}
	if err := json.Unmarshal([]byte(m[1]), &doc); err != nil {
		t.Fatalf("JSON-LD does not parse: %v\n%s", err, m[1])
	}
	return page, doc.Graph[0]
}

// TestEventPageOnlineJSONLD: eventAttendanceMode and the location shape for
// offline / online / mixed (#2044), plus badge and join link.
func TestEventPageOnlineJSONLD(t *testing.T) {
	lat, lon := 50.9, 6.9
	hall := &Location{Location: "Hall", Town: "Köln", Latitude: &lat, Longitude: &lon}
	future := time.Now().Add(48 * time.Hour).Format(time.RFC3339)
	later := time.Now().Add(50 * time.Hour).Format(time.RFC3339)

	t.Run("offline", func(t *testing.T) {
		page, ev := renderEventPageForOnline(t, Event{ID: 1, Title: "Bal", Location: hall, AttendanceMode: "offline", StartTime: future, EndTime: later})
		if ev["eventAttendanceMode"] != "https://schema.org/OfflineEventAttendanceMode" {
			t.Errorf("mode = %v", ev["eventAttendanceMode"])
		}
		if loc, ok := ev["location"].(map[string]any); !ok || loc["@type"] != "Place" {
			t.Errorf("location = %v", ev["location"])
		}
		if strings.Contains(page, `class="badge online"`) || strings.Contains(page, "btn-join-online") {
			t.Error("offline event shows online badge or join link")
		}
	})

	t.Run("online", func(t *testing.T) {
		page, ev := renderEventPageForOnline(t, Event{ID: 1, Title: "Class", AttendanceMode: "online", OnlineURL: "https://meet.example/abc", StartTime: future, EndTime: later})
		if ev["eventAttendanceMode"] != "https://schema.org/OnlineEventAttendanceMode" {
			t.Errorf("mode = %v", ev["eventAttendanceMode"])
		}
		loc, ok := ev["location"].(map[string]any)
		if !ok || loc["@type"] != "VirtualLocation" || loc["url"] != "https://meet.example/abc" {
			t.Errorf("location = %v", ev["location"])
		}
		for _, want := range []string{`class="badge online"`, `🌐`, `class="btn-join-online" href="https://meet.example/abc"`} {
			if !strings.Contains(page, want) {
				t.Errorf("page missing %s", want)
			}
		}
	})

	t.Run("mixed", func(t *testing.T) {
		_, ev := renderEventPageForOnline(t, Event{ID: 1, Title: "Bal", Location: hall, AttendanceMode: "mixed", OnlineURL: "https://stream.example/live", StartTime: future, EndTime: later})
		if ev["eventAttendanceMode"] != "https://schema.org/MixedEventAttendanceMode" {
			t.Errorf("mode = %v", ev["eventAttendanceMode"])
		}
		arr, ok := ev["location"].([]any)
		if !ok || len(arr) != 2 {
			t.Fatalf("location = %v, want [Place, VirtualLocation]", ev["location"])
		}
		if p, _ := arr[0].(map[string]any); p["@type"] != "Place" {
			t.Errorf("first = %v", arr[0])
		}
		if v, _ := arr[1].(map[string]any); v["@type"] != "VirtualLocation" || v["url"] != "https://stream.example/live" {
			t.Errorf("second = %v", arr[1])
		}
	})

	t.Run("online without link uses the event page", func(t *testing.T) {
		page, ev := renderEventPageForOnline(t, Event{ID: 1, Title: "Class", AttendanceMode: "online", StartTime: future, EndTime: later})
		if loc, _ := ev["location"].(map[string]any); loc["@type"] != "VirtualLocation" || !strings.HasPrefix(loc["url"].(string), "https://example.test/") {
			t.Errorf("location = %v", ev["location"])
		}
		if strings.Contains(page, "btn-join-online") {
			t.Error("join link without a link")
		}
	})

	t.Run("join link gone after the event", func(t *testing.T) {
		past := time.Now().Add(-48 * time.Hour).Format(time.RFC3339)
		pastEnd := time.Now().Add(-46 * time.Hour).Format(time.RFC3339)
		page, _ := renderEventPageForOnline(t, Event{ID: 1, Title: "Class", AttendanceMode: "online", OnlineURL: "https://meet.example/abc", StartTime: past, EndTime: pastEnd})
		if strings.Contains(page, "btn-join-online") {
			t.Error("join link shown for a past event")
		}
	})
}

// TestOnlineEventMapAndAP: online-only events get no map pin, hybrid ones
// carry the flag; the AP Event and Note carry the online part.
func TestOnlineEventMapAndAP(t *testing.T) {
	lat, lon := 50.9, 6.9
	hall := &Location{Location: "Hall", Town: "Köln", Latitude: &lat, Longitude: &lon}
	geo := eventsToGeo([]Event{
		{ID: 1, Title: "Online", AttendanceMode: "online", Location: hall},
		{ID: 2, Title: "Hybrid", AttendanceMode: "mixed", Location: hall},
		{ID: 3, Title: "Offline", AttendanceMode: "offline", Location: hall},
	})
	if len(geo) != 2 || geo[0].ID != 2 || geo[0].Hybrid != "mixed" || geo[1].Hybrid != "" {
		t.Errorf("geo = %+v", geo)
	}

	cfg := &Config{Domain: "example.test"}
	online := Event{ID: 5, Title: "Class", AttendanceMode: "online", OnlineURL: "https://meet.example/abc"}
	b, _ := json.Marshal(buildAPEvent(cfg, "org", online))
	if !strings.Contains(string(b), `"location":{"type":"VirtualLocation","url":"https://meet.example/abc"}`) ||
		!strings.Contains(string(b), `"eventAttendanceMode":"https://schema.org/OnlineEventAttendanceMode"`) {
		t.Errorf("AP online event: %s", b)
	}
	mixed := Event{ID: 6, Title: "Bal", AttendanceMode: "mixed", OnlineURL: "https://stream.example/", Location: hall}
	b, _ = json.Marshal(buildAPEvent(cfg, "org", mixed))
	if !strings.Contains(string(b), `"location":[{"type":"Place","name":"Hall"`) || !strings.Contains(string(b), `{"type":"VirtualLocation","url":"https://stream.example/"}]`) {
		t.Errorf("AP mixed event: %s", b)
	}
	b, _ = json.Marshal(buildAPEvent(cfg, "org", Event{ID: 7, Title: "Bal", Location: hall}))
	if strings.Contains(string(b), "VirtualLocation") || strings.Contains(string(b), "eventAttendanceMode") || !strings.Contains(string(b), `"location":{"type":"Place"`) {
		t.Errorf("AP offline event: %s", b)
	}

	note := buildNoteContent(cfg, online)
	if !strings.Contains(note, `🌐 Online: <a href="https://meet.example/abc"`) {
		t.Errorf("note: %s", note)
	}
	if strings.Contains(buildNoteContent(cfg, Event{ID: 7, Title: "Bal", Location: hall}), "Online") {
		t.Error("offline note mentions online")
	}
}

// TestEventFormAttendance: the form's mode decides whether the venue fields
// count; offline drops the link.
func TestEventFormAttendance(t *testing.T) {
	form := func(v url.Values) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/admin/events/new", strings.NewReader(v.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.ParseForm()
		return r
	}
	bundle := RefBundle{Locations: []Location{{ID: 4, Location: "Hall"}}}

	r := form(url.Values{"attendance_mode": {"online"}, "online_url": {" https://meet.example/a "}, "loc_choice": {"existing"}, "loc_id": {"4"}, "room_id": {"9"}})
	if m, u := attendanceFromForm(r); m != "online" || u != "https://meet.example/a" {
		t.Errorf("online: %q %q", m, u)
	}
	if loc, id := parseLocChoice(r, bundle); id != 0 || loc.Location != "" {
		t.Errorf("online event kept the venue: %d %+v", id, loc)
	}
	if roomIDFromForm(r) != nil {
		t.Error("online event kept the room")
	}

	r = form(url.Values{"attendance_mode": {"mixed"}, "online_url": {"https://s.example/"}, "loc_choice": {"existing"}, "loc_id": {"4"}})
	if _, id := parseLocChoice(r, bundle); id != 4 {
		t.Errorf("hybrid event lost the venue: %d", id)
	}
	r = form(url.Values{"attendance_mode": {"offline"}, "online_url": {"https://s.example/"}})
	if m, u := attendanceFromForm(r); m != "offline" || u != "" {
		t.Errorf("offline: %q %q", m, u)
	}
	if m, _ := attendanceFromForm(form(url.Values{})); m != "offline" {
		t.Errorf("no field: %q", m)
	}
}

// TestNoVenueInfoSkipsOnline: the admin list's "no venue" hint (#2003)
// leaves online-only events alone.
func TestNoVenueInfoSkipsOnline(t *testing.T) {
	got := noVenueInfo([]Event{{ID: 1, AttendanceMode: "online"}, {ID: 2, AttendanceMode: "offline"}}, nil, nil)
	if _, ok := got[1]; ok {
		t.Error("online event flagged as missing a venue")
	}
	if _, ok := got[2]; !ok {
		t.Error("offline event without venue not flagged")
	}
}
