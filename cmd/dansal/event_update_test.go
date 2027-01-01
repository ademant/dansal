package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// #2412: PUT and PATCH of an event read, check and write in one transaction.

func editServer(t *testing.T) (http.Handler, string) {
	t.Helper()
	mux, _ := newAuthzServer(t)
	// Drafts: edits of a published event start webhook goroutines.
	mustExecSQL(t, "UPDATE events SET changed_at=1000, is_published=0")
	return mux, testSession(t, 1) // admin
}

// PATCH of a has_* flag rewrites the tags; when they can't be read, they stay.
func TestPatchKeepsTagsWhenReadFails(t *testing.T) {
	mux, admin := editServer(t)
	// A view in the table's place fails to read at the first row; the rename
	// keeps the real rows comparable afterwards.
	mustExecSQL(t, "INSERT INTO event_tags(event_id,tag) VALUES(1,'concert'),(1,'beginners')")
	mustExecSQL(t, "ALTER TABLE event_tags RENAME TO real_tags")
	mustExecSQL(t, "CREATE VIEW event_tags AS SELECT event_id, CASE WHEN tag='beginners' THEN json('broken') ELSE tag END AS tag FROM real_tags")
	mustExecSQL(t, "CREATE TRIGGER view_del INSTEAD OF DELETE ON event_tags BEGIN DELETE FROM real_tags WHERE event_id=old.event_id; END")
	mustExecSQL(t, "CREATE TRIGGER view_ins INSTEAD OF INSERT ON event_tags BEGIN INSERT INTO real_tags VALUES(new.event_id,new.tag); END")
	if w := authzCall(mux, admin, "PATCH", "/api/v1/events/1", `{"has_ball":true}`); w.Code != http.StatusInternalServerError {
		t.Errorf("PATCH with unreadable tags = %d %s", w.Code, w.Body)
	}
	var n int
	db.QueryRow("SELECT COUNT(*) FROM real_tags WHERE event_id=1").Scan(&n)
	if n != 2 {
		t.Errorf("%d tags left, want 2", n)
	}
}

// Concurrent edits of different fields all survive.
func TestConcurrentPatches(t *testing.T) {
	mux, admin := editServer(t)
	fields := []string{"title", "description", "contact_name", "contact_email", "url", "booking_url"}
	for range 5 {
		mustExecSQL(t, "UPDATE events SET contact_name='',contact_email='',url=NULL,booking_url=NULL,description='',title='E' WHERE id=1")
		var wg sync.WaitGroup
		for _, f := range fields {
			wg.Go(func() {
				if w := authzCall(mux, admin, "PATCH", "/api/v1/events/1", fmt.Sprintf(`{%q:"https://new.example/"}`, f)); w.Code != http.StatusOK {
					t.Errorf("PATCH %s = %d %s", f, w.Code, w.Body)
				}
			})
		}
		wg.Wait()
		for _, f := range fields {
			var got string
			db.QueryRow("SELECT COALESCE(" + f + ",'') FROM events WHERE id=1").Scan(&got)
			if got == "" || got == "E" {
				t.Fatalf("the change of %s was lost", f)
			}
		}
	}
}

// Of several edits based on the same version exactly one is accepted, also
// within one second.
func TestIfMatchAcceptsOneEdit(t *testing.T) {
	mux, admin := editServer(t)
	put := `{"title":"P","start_time":"2037-09-01T20:00:00Z"}`
	for round := range 3 {
		r := httptest.NewRequest("GET", "/api/v1/events/1", nil)
		r.RemoteAddr = "192.0.2.1:5"
		w := httptest.NewRecorder()
		r.Header.Set("Authorization", "Bearer "+admin)
		mux.ServeHTTP(w, r)
		etag := w.Header().Get("ETag")
		var mu sync.Mutex
		codes := map[int]int{}
		var wg sync.WaitGroup
		for i := range 6 {
			wg.Go(func() {
				method, body, ct := "PATCH", fmt.Sprintf(`{"title":"T%d"}`, i), "application/merge-patch+json"
				if i%2 == 0 {
					method, body, ct = "PUT", put, "application/json"
				}
				r := httptest.NewRequest(method, "/api/v1/events/1", strings.NewReader(body))
				r.RemoteAddr = "192.0.2.1:5"
				r.Header.Set("Authorization", "Bearer "+admin)
				r.Header.Set("Content-Type", ct)
				r.Header.Set("If-Match", etag)
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, r)
				mu.Lock()
				codes[w.Code]++
				mu.Unlock()
			})
		}
		wg.Wait()
		if codes[http.StatusOK] != 1 || codes[http.StatusPreconditionFailed] != 5 {
			t.Errorf("round %d with %s: %v, want one 200 and five 412", round, etag, codes)
		}
	}
}

func TestEventEndTimeValidation(t *testing.T) {
	mux, admin := editServer(t)
	for _, c := range []struct {
		method, body string
		code         int
		zeroLength   bool
	}{
		{"PATCH", `{"end_time":"soon"}`, 400, false},
		{"PUT", `{"title":"E","start_time":"2037-09-01T20:00:00Z","end_time":"soon"}`, 400, false},
		{"PATCH", `{"end_time":""}`, 200, true},
		{"PUT", `{"title":"E","start_time":"2037-09-01T20:00:00Z"}`, 200, true},
		{"PUT", `{"title":"E","start_time":"2037-09-01T20:00:00Z","end_time":"2037-09-01T22:00:00Z"}`, 200, false},
	} {
		w := authzCall(mux, admin, c.method, "/api/v1/events/1", c.body)
		if w.Code != c.code {
			t.Errorf("%s %s = %d %s", c.method, c.body, w.Code, w.Body)
		}
		if c.code == 400 && (!strings.Contains(w.Body.String(), `"end_time"`) || !strings.Contains(w.Body.String(), `"invalid"`)) {
			t.Errorf("%s %s doesn't name the field: %s", c.method, c.body, w.Body)
		}
		if c.code == 200 {
			var length int
			db.QueryRow("SELECT end_time-start_time FROM events WHERE id=1").Scan(&length)
			if (length == 0) != c.zeroLength {
				t.Errorf("%s %s: length %d", c.method, c.body, length)
			}
		}
	}
}
