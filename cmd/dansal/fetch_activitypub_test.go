package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func apTestSource(t *testing.T, orgID int, filter string) FetchSource {
	t.Helper()
	if filter == "" {
		filter = "[]"
	}
	res, err := db.Exec(`INSERT INTO fetch_sources (url, type, tags, organization_id, category_filter) VALUES ('https://cal.example/users/folk', 'activitypub', '["concert"]', ?, ?)`, orgID, filter)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	src, err := scanFetchSource(db.QueryRow("SELECT "+fetchSourceCols+" FROM fetch_sources WHERE id = ?", id))
	if err != nil {
		t.Fatal(err)
	}
	return src
}

func apTestEvent(title string, start time.Time) *EventCreateRequest {
	return &EventCreateRequest{
		EventWriteRequest: EventWriteRequest{
			Title: title, Description: "<p>Live <b>music</b></p>",
			StartTime: start.Format(time.RFC3339), EndTime: start.Add(3 * time.Hour).Format(time.RFC3339),
			Tags:     []string{"bal-folk"},
			Location: EventLocationRequest{Location: "Kulturhaus", Town: "Bremen", Country: "Germany"},
		},
	}
}

// #2024: Create → event with the source's org, tags and venue; Update →
// updated; Delete → unpublished.
func TestAPIngestLifecycle(t *testing.T) {
	setupDedupTestDB(t)
	db.Exec("INSERT INTO organizations (id, name) VALUES (4, 'Folk e.V.')")
	src := apTestSource(t, 4, "")
	ctx := context.Background()
	start := time.Now().Add(72 * time.Hour).Truncate(time.Hour).UTC()

	ev := apTestEvent("Bal im Kulturhaus", start)
	ev.SourceLastModified = 1000
	res, err := apIngest(ctx, src, apIngestPayload{Action: "upsert", UID: "https://cal.example/events/1", Event: ev})
	if err != nil || res.Outcome != "new" {
		t.Fatalf("create: %+v %v", res, err)
	}
	got, err := getEventByID(db, res.EventID)
	if err != nil {
		t.Fatal(err)
	}
	if got.OrganizationID == nil || *got.OrganizationID != 4 || !got.IsPublished || got.Location == nil || got.Location.Town != "Bremen" {
		t.Errorf("created event: org %v published %v location %+v", got.OrganizationID, got.IsPublished, got.Location)
	}
	if !sliceHas(got.Tags, "bal-folk") || !sliceHas(got.Tags, "concert") {
		t.Errorf("tags = %v, want feed + source tags", got.Tags)
	}

	// Same delivery again (retry): unchanged, no second event.
	res, _ = apIngest(ctx, src, apIngestPayload{Action: "upsert", UID: "https://cal.example/events/1", Event: ev})
	if res.Outcome != "unchanged" {
		t.Errorf("repeat: %s", res.Outcome)
	}

	// Update with a newer `updated`.
	db.Exec("UPDATE events SET changed_at = 0 WHERE id = ?", got.ID)
	ev2 := apTestEvent("Bal im Kulturhaus – mit Band", start)
	ev2.SourceLastModified = 2000
	if res, _ = apIngest(ctx, src, apIngestPayload{Action: "upsert", UID: "https://cal.example/events/1", Event: ev2}); res.Outcome != "updated" {
		t.Errorf("update: %s", res.Outcome)
	}
	// An older Update afterwards changes nothing.
	ev3 := apTestEvent("Stale title", start)
	ev3.SourceLastModified = 1500
	apIngest(ctx, src, apIngestPayload{Action: "upsert", UID: "https://cal.example/events/1", Event: ev3})
	var title string
	db.QueryRow("SELECT title FROM events WHERE id = ?", got.ID).Scan(&title)
	if title != "Bal im Kulturhaus – mit Band" {
		t.Errorf("title after stale update = %q", title)
	}

	// Delete unpublishes.
	if res, _ = apIngest(ctx, src, apIngestPayload{Action: "unpublish", UID: "https://cal.example/events/1"}); res.Outcome != "unpublished" {
		t.Errorf("delete: %s", res.Outcome)
	}
	var published bool
	db.QueryRow("SELECT is_published FROM events WHERE id = ?", got.ID).Scan(&published)
	if published {
		t.Error("event still published after Delete")
	}
}

// The same event from an iCal source of the same org is deduplicated.
func TestAPIngestDedupWithICalSource(t *testing.T) {
	setupDedupTestDB(t)
	db.Exec("INSERT INTO organizations (id, name) VALUES (4, 'Folk e.V.')")
	src := apTestSource(t, 4, "")
	start := time.Now().Add(96 * time.Hour).Truncate(time.Hour).UTC()
	db.Exec(`INSERT INTO fetch_sources (id, url, type, organization_id) VALUES (50, 'https://folk.example/cal.ics', 'ical', 4)`)
	ical := *apTestEvent("Bal im Kulturhaus", start)
	ical.UID, ical.FetchSourceID, ical.Source = "ical-uid-1@folk", 50, "https://folk.example/cal.ics"
	var counts ImportCounts
	var all []Event
	first, err := importSingleEvent(db, ical, nil, "", &counts, &all)
	if err != nil {
		t.Fatal(err)
	}
	res, err := apIngest(context.Background(), src, apIngestPayload{Action: "upsert", UID: "https://cal.example/events/9", Event: apTestEvent("Bal im Kulturhaus", start)})
	if err != nil {
		t.Fatal(err)
	}
	if res.EventID != first[0].ID {
		t.Errorf("AP copy created event %d, want dedup onto %d (outcome %s)", res.EventID, first[0].ID, res.Outcome)
	}
}

func TestAPIngestCategoryFilter(t *testing.T) {
	setupDedupTestDB(t)
	db.Exec("INSERT INTO organizations (id, name) VALUES (4, 'Folk e.V.')")
	src := apTestSource(t, 4, `["balfolk"]`)
	start := time.Now().Add(48 * time.Hour).UTC()
	res, _ := apIngest(context.Background(), src, apIngestPayload{Action: "upsert", UID: "https://cal.example/events/2", Event: apTestEvent("Yoga", start), Categories: []string{"yoga"}})
	if res.Outcome != "skipped" {
		t.Errorf("filtered event: %s", res.Outcome)
	}
	res, _ = apIngest(context.Background(), src, apIngestPayload{Action: "upsert", UID: "https://cal.example/events/3", Event: apTestEvent("Bal", start), Categories: []string{"BalFolk"}})
	if res.Outcome != "new" {
		t.Errorf("matching event: %s", res.Outcome)
	}
}

// Creating an activitypub source: admin only, organization required, no
// fetch; fetch-all leaves it out.
func TestCreateActivityPubSource(t *testing.T) {
	setupDedupTestDB(t)
	db.Exec("INSERT INTO organizations (id, name) VALUES (4, 'Folk e.V.')")
	db.Exec(`INSERT INTO users (id, email, role, email_verified) VALUES (1, 'admin@example.org', 'admin', 1)`)
	post := func(role, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/api/v1/feeds", bytes.NewBufferString(body))
		r.Header.Set("X-User-Role", role)
		r.Header.Set("X-User-ID", "1")
		w := httptest.NewRecorder()
		fetchURL(w, r)
		return w
	}
	if w := post(RoleUser, `{"url":"https://cal.example/users/a","type":"activitypub","organization_id":4}`); w.Code != http.StatusForbidden {
		t.Errorf("user: %d", w.Code)
	}
	if w := post(RoleAdmin, `{"url":"https://cal.example/users/a","type":"activitypub"}`); w.Code != http.StatusBadRequest {
		t.Errorf("no org: %d", w.Code)
	}
	if w := post(RoleAdmin, `{"url":"https://cal.example/users/a","type":"activitypub","organization_id":4}`); w.Code != http.StatusCreated {
		t.Fatalf("admin: %d %s", w.Code, w.Body)
	}
	if !skipScheduledFetch(FetchSource{Type: "activitypub"}) || skipScheduledFetch(FetchSource{Type: "ical"}) {
		t.Error("skipScheduledFetch")
	}
	if _, _, err := importFromSource(context.Background(), FetchSource{URL: "https://cal.example/users/a", Type: "activitypub"}); err != errActivityPubPushOnly {
		t.Errorf("importFromSource: %v", err)
	}
	if resp := adminAPSourceEnsure(adminRequest{URL: "https://cal.example/users/a", OrgID: 4}); !resp.OK || resp.Data.(map[string]any)["created"] != false {
		t.Errorf("ensure existing: %+v", resp)
	}
	if resp := adminAPSourceEnsure(adminRequest{URL: "https://cal.example/users/b", OrgID: 4}); !resp.OK || resp.Data.(map[string]any)["created"] != true {
		t.Errorf("ensure new: %+v", resp)
	}
	if resp := adminAPSources(); len(resp.Data.([]apSourceInfo)) != 2 {
		t.Errorf("ap-sources: %+v", resp.Data)
	}
}

func sliceHas(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// #2025: an outbox read's result is recorded like a fetch run.
func TestAPSourceResult(t *testing.T) {
	setupDedupTestDB(t)
	db.Exec("INSERT INTO organizations (id, name) VALUES (4, 'Folk e.V.')")
	src := apTestSource(t, 4, "")
	read := func() (string, int) {
		var lr string
		var fails int
		db.QueryRow("SELECT COALESCE(last_result,''), consecutive_failures FROM fetch_sources WHERE id = ?", src.ID).Scan(&lr, &fails)
		return lr, fails
	}
	if resp := adminAPSourceResult(adminRequest{FetchSourceID: src.ID, APResult: &apSourceResult{Error: "GET x: HTTP 401"}}); !resp.OK {
		t.Fatal(resp.Error)
	}
	if lr, fails := read(); lr != "error: outbox: GET x: HTTP 401" || fails != 1 {
		t.Errorf("error: %q %d", lr, fails)
	}
	adminAPSourceResult(adminRequest{FetchSourceID: src.ID, APResult: &apSourceResult{Items: 3}})
	if lr, fails := read(); lr != "3" || fails != 0 {
		t.Errorf("ok: %q %d", lr, fails)
	}
	if resp := adminAPSourceResult(adminRequest{FetchSourceID: 999, APResult: &apSourceResult{}}); resp.OK {
		t.Error("unknown source accepted")
	}
}
