package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

// A Mobilizon event as it arrives in a Create (shortened).
const mobilizonEvent = `{
  "type": "Event",
  "id": "https://mobilizon.example/events/abc",
  "name": "Bal folk im Hafen",
  "content": "<p>Mit <b>Band</b></p>",
  "startTime": "2027-03-06T19:30:00+01:00",
  "endTime": "2027-03-06T23:00:00+01:00",
  "timezone": "Europe/Berlin",
  "url": "https://mobilizon.example/events/abc",
  "updated": "2027-02-01T10:00:00Z",
  "ical:status": "CONFIRMED",
  "mz:draft": false,
  "isOnline": false,
  "remainingAttendeeCapacity": 0,
  "externalParticipationUrl": "https://tickets.example/bal",
  "category": "MUSIC",
  "location": {"type": "Place", "name": "Hafenhalle",
    "address": {"type": "PostalAddress", "streetAddress": "Kai 1", "postalCode": "28195", "addressLocality": "Bremen", "addressCountry": "Germany"},
    "latitude": 53.08, "longitude": 8.8},
  "attachment": [
    {"type": "Document", "mediaType": "image/jpeg", "url": "https://mobilizon.example/media/pic.jpg"},
    {"type": "PropertyValue", "name": "mz:accessibility:wheelchairAccessible", "value": "fully"}
  ],
  "tag": [{"type": "Hashtag", "name": "#BalFolk"}, {"type": "Hashtag", "name": "#Hafen"}]
}`

func mustObj(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestAPEventToIngestMobilizon(t *testing.T) {
	setTagVocab([]Tag{{Slug: "bal-folk", Name: "Bal folk", Hashtags: []string{"Balfolk"}}})
	f, err := apEventToIngest(mustObj(t, mobilizonEvent))
	if err != nil {
		t.Fatal(err)
	}
	ev := f.Event
	if f.Action != "upsert" || f.UID != "https://mobilizon.example/events/abc" {
		t.Errorf("frame %+v", f)
	}
	if ev.Title != "Bal folk im Hafen" || ev.StartTime != "2027-03-06T19:30:00+01:00" || ev.EndTime != "2027-03-06T23:00:00+01:00" {
		t.Errorf("title/time %+v", ev)
	}
	if ev.Location.Location != "Hafenhalle" || ev.Location.Town != "Bremen" || ev.Location.Zipcode != "28195" || ev.Location.Latitude == nil {
		t.Errorf("location %+v", ev.Location)
	}
	if ev.Availability != "sold_out" || ev.BookingURL != "https://tickets.example/bal" || !ev.Attributes["wheelchair"] {
		t.Errorf("availability/booking/attributes %+v", ev)
	}
	if ev.IsCancelled || ev.AttendanceMode != "" || ev.OnlineURL != "" {
		t.Errorf("cancel/online %+v", ev)
	}
	if f.ImageURL != "https://mobilizon.example/media/pic.jpg" {
		t.Errorf("image %q", f.ImageURL)
	}
	if len(ev.Tags) != 1 || ev.Tags[0] != "bal-folk" {
		t.Errorf("tags %v", ev.Tags)
	}
	if len(f.Categories) != 3 || f.Categories[2] != "MUSIC" {
		t.Errorf("categories %v", f.Categories)
	}
	if ev.SourceLastModified != time.Date(2027, 2, 1, 10, 0, 0, 0, time.UTC).Unix() {
		t.Errorf("updated %d", ev.SourceLastModified)
	}
}

func TestAPEventToIngestVariants(t *testing.T) {
	// Draft → unpublish.
	f, err := apEventToIngest(mustObj(t, `{"type":"Event","id":"https://m.example/e/1","name":"x","startTime":"2027-01-01T10:00:00Z","mz:draft":true}`))
	if err != nil || f.Action != "unpublish" {
		t.Errorf("draft: %+v %v", f, err)
	}
	// Cancelled, online with a link, local time + timezone.
	f, err = apEventToIngest(mustObj(t, `{"type":"Event","id":"https://m.example/e/2","name":"Online session",
		"startTime":"2027-01-01T10:00:00","timezone":"Europe/Paris","ical:status":"CANCELLED","isOnline":true,
		"attachment":{"type":"Link","name":"Website","href":"https://meet.example/room"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !f.Event.IsCancelled || f.Event.AttendanceMode != "online" || f.Event.OnlineURL != "https://meet.example/room" {
		t.Errorf("online/cancelled %+v", f.Event)
	}
	if f.Event.StartTime != "2027-01-01T10:00:00+01:00" {
		t.Errorf("timezone start %q", f.Event.StartTime)
	}
	// Missing start, missing name: errors, not panics.
	for _, s := range []string{`{"type":"Event","id":"https://m.example/e/3","name":"x"}`, `{"type":"Event","id":"https://m.example/e/4","startTime":"2027-01-01T10:00:00Z"}`, `{"type":"Event"}`} {
		if _, err := apEventToIngest(mustObj(t, s)); err == nil {
			t.Errorf("want error for %s", s)
		}
	}
}

// processAPSourceActivity: ownership, loop protection, Announce
// dereferencing, Delete.
func TestProcessAPSourceActivity(t *testing.T) {
	cfg := &Config{Domain: "events.example", AdminSocket: "/nonexistent"}
	src := apSource{ID: 7, URL: "https://mobilizon.example/@folk"}
	var sent []apIngestFrame
	oldCall, oldDeref := apSocketCall, apDeref
	t.Cleanup(func() { apSocketCall, apDeref = oldCall, oldDeref })
	apSocketCall = func(_ string, req apSocketRequest, _ any) error {
		if req.Cmd == "ap-ingest" {
			sent = append(sent, *req.APIngest)
		}
		return nil
	}
	remote := map[string]string{
		"https://other.example/events/9": `{"type":"Event","id":"https://other.example/events/9","name":"Boosted bal","startTime":"2027-05-01T20:00:00Z"}`,
	}
	apDeref = func(_ context.Context, _ *http.Client, id string) (map[string]any, error) {
		if s, ok := remote[id]; ok {
			return mustObj(t, s), nil
		}
		return nil, errAPObjectGone
	}
	run := func(raw string) {
		t.Helper()
		if err := processAPSourceActivity(context.Background(), cfg, nil, src, mustObj(t, raw)); err != nil {
			t.Errorf("%s: %v", raw, err)
		}
	}
	actor := `"actor":"https://mobilizon.example/@folk"`

	run(`{"type":"Create",` + actor + `,"object":` + mobilizonEvent + `}`)
	run(`{"type":"Create",` + actor + `,"object":{"type":"Event","id":"https://elsewhere.example/e/1","name":"x","startTime":"2027-01-01T10:00:00Z"}}`)
	run(`{"type":"Create",` + actor + `,"object":{"type":"Note","id":"https://mobilizon.example/n/1"}}`)
	run(`{"type":"Announce",` + actor + `,"object":"https://other.example/events/9"}`)
	run(`{"type":"Announce",` + actor + `,"object":"https://events.example/events/5"}`) // our own: gone in the stub, skipped
	run(`{"type":"Delete",` + actor + `,"object":{"type":"Tombstone","id":"https://mobilizon.example/events/abc"}}`)
	run(`{"type":"Delete",` + actor + `,"object":"https://elsewhere.example/e/1"}`)

	if len(sent) != 3 {
		t.Fatalf("sent %d frames: %+v", len(sent), sent)
	}
	if sent[0].Action != "upsert" || sent[0].UID != "https://mobilizon.example/events/abc" {
		t.Errorf("create: %+v", sent[0])
	}
	if sent[1].UID != "https://other.example/events/9" || sent[1].Event.Title != "Boosted bal" {
		t.Errorf("announce: %+v", sent[1])
	}
	if sent[2].Action != "unpublish" || sent[2].UID != "https://mobilizon.example/events/abc" {
		t.Errorf("delete: %+v", sent[2])
	}

	// Loop protection: an object on our own domain is never ingested.
	sent = nil
	cfgOwn := &Config{Domain: "mobilizon.example"}
	processAPSourceActivity(context.Background(), cfgOwn, nil, src, mustObj(t, `{"type":"Create",`+actor+`,"object":`+mobilizonEvent+`}`))
	if len(sent) != 0 {
		t.Errorf("own-domain object ingested: %+v", sent)
	}
}

func TestClaimInboxActivity(t *testing.T) {
	db := initDB(":memory:")
	defer db.Close()
	if !claimInboxActivity(db, "https://m.example/a/1", "x") {
		t.Fatal("first claim refused")
	}
	if claimInboxActivity(db, "https://m.example/a/1", "x") {
		t.Error("pending redelivery claimed again")
	}
	db.Exec("UPDATE processed_inbox_activities SET status='failed'")
	if !claimInboxActivity(db, "https://m.example/a/1", "x") {
		t.Error("failed activity not retried")
	}
	db.Exec("UPDATE processed_inbox_activities SET status='ok', received_at=?", time.Now().AddDate(0, 0, -31).Unix())
	cleanupProcessedInbox(db, time.Now())
	var n int
	db.QueryRow("SELECT COUNT(*) FROM processed_inbox_activities").Scan(&n)
	if n != 0 {
		t.Errorf("cleanup left %d rows", n)
	}
}

// An activitypub source's activities bypass federated_events.
func TestInboxRoutesAPSource(t *testing.T) {
	// A file, not ":memory:": the status update runs in a goroutine, and with
	// a pool every in-memory connection is its own empty database.
	db := initDB(filepath.Join(t.TempDir(), "web.db"))
	defer db.Close()
	oldCall := apSocketCall
	t.Cleanup(func() { apSocketCall = oldCall; invalidateAPSources() })
	ingested := make(chan string, 1)
	apSocketCall = func(_ string, req apSocketRequest, out any) error {
		switch req.Cmd {
		case "ap-sources":
			*(out.(*[]apSource)) = []apSource{{ID: 3, URL: "https://mobilizon.example/@folk"}}
		case "ap-ingest":
			ingested <- req.APIngest.UID
		}
		return nil
	}
	invalidateAPSources()
	cfg := &Config{Domain: "events.example", RelayMode: relayModeBroadcast}
	raw := mustObj(t, `{"id":"https://mobilizon.example/act/1","type":"Create","actor":"https://mobilizon.example/@folk","object":`+mobilizonEvent+`}`)
	w := httptest.NewRecorder()
	processInboxActivity(w, nil, cfg, db, &DansalClient{HTTP: http.DefaultClient}, &ActorRecord{OrgID: 1}, raw)
	if w.Code != http.StatusAccepted {
		t.Errorf("status %d", w.Code)
	}
	select {
	case uid := <-ingested:
		if uid != "https://mobilizon.example/events/abc" {
			t.Errorf("ingested %q", uid)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("not ingested")
	}
	var n int
	db.QueryRow("SELECT COUNT(*) FROM federated_events").Scan(&n)
	if n != 0 {
		t.Errorf("federated_events has %d rows", n)
	}
	waitStatus(t, db, "https://mobilizon.example/act/1", "ok")
}

func waitStatus(t *testing.T, db *sql.DB, id, want string) {
	t.Helper()
	for range 50 {
		var s string
		db.QueryRow("SELECT status FROM processed_inbox_activities WHERE activity_id=?", id).Scan(&s)
		if s == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Errorf("activity %s never reached status %s", id, want)
}

func TestDefaultAdminSocketAndHandle(t *testing.T) {
	if got := defaultAdminSocket("/var/lib/dansal-web/prod/web.db"); got != "/var/lib/dansal/prod/dansal.sock" {
		t.Errorf("instance: %s", got)
	}
	if got := defaultAdminSocket("web.db"); got != "/var/lib/dansal/dansal.sock" {
		t.Errorf("default: %s", got)
	}
	for in, want := range map[string]string{
		"https://mobilizon.example/@folk":         "@folk@mobilizon.example",
		"https://mastodon.example/users/bal":      "@bal@mastodon.example",
		"https://gancio.example/federation/u/cal": "@cal@gancio.example",
	} {
		if got := apHandleFromURL(in); got != want {
			t.Errorf("%s → %s, want %s", in, got, want)
		}
	}
}
