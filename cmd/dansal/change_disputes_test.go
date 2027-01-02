package main

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type sentNotice struct {
	to            int
	subject, body string
}

// stubDisputeNotice records notices instead of sending; every user counts
// as reachable except those in unreachable.
func stubDisputeNotice(t *testing.T, unreachable ...int) *[]sentNotice {
	t.Helper()
	var mu sync.Mutex
	var sent []sentNotice
	old := disputeNotice
	disputeNotice = func(uid int, msg func(lang string) (string, string)) bool {
		for _, u := range unreachable {
			if u == uid {
				return false
			}
		}
		var lang string
		db.QueryRow("SELECT lang FROM users WHERE id=?", uid).Scan(&lang)
		s, b := msg(lang)
		mu.Lock()
		sent = append(sent, sentNotice{uid, s, b})
		mu.Unlock()
		return true
	}
	t.Cleanup(func() { disputeNotice = old })
	return &sent
}

// #2439: a venue edited by Ulla (user, member of the venue's org) and
// reported by Paul (publisher, member too); Ada is admin.
func disputeFixture(t *testing.T) (locID, changeID int) {
	t.Helper()
	setupDedupTestDB(t)
	old := conf()
	c := &Config{}
	if old != nil {
		*c = *old
	}
	c.Server.BaseURL = "https://cal.example"
	setConf(c)
	t.Cleanup(func() { setConf(old) })
	seedChangeUsers(t)
	db.Exec("INSERT INTO users (id, email, password_hash, role, display_name) VALUES (4, 'x@example.org', 'x', 'user', 'Xaver')")
	db.Exec("UPDATE users SET lang='fr' WHERE id=2")
	db.Exec("INSERT INTO organizations (id, name) VALUES (7, 'Org')")
	db.Exec("INSERT INTO organization_members (organization_id, user_id) VALUES (7, 2), (7, 3)")
	db.Exec("INSERT INTO locations (id, location, town) VALUES (10, 'Saal', 'Alt')")
	db.Exec("INSERT INTO location_organizations (location_id, organization_id) VALUES (10, 7)")
	rec := phase22Request(t, putLocation, http.MethodPut, RoleUser, 2, map[string]any{"location": "Saal", "town": "Falsch", "organization_ids": []int{7}}, map[string]string{"id": "10"})
	if rec.Code != http.StatusOK {
		t.Fatalf("edit: %d %s", rec.Code, rec.Body)
	}
	db.QueryRow("SELECT MAX(id) FROM entity_changes WHERE entity_id=10").Scan(&changeID)
	return 10, changeID
}

func disputeReq(t *testing.T, h http.HandlerFunc, role string, caller, loc, change int, body any) (int, string) {
	rec := phase22Request(t, h, http.MethodPost, role, caller, body, map[string]string{"id": strconv.Itoa(loc), "change_id": strconv.Itoa(change)})
	return rec.Code, rec.Body.String()
}

func TestChangeDisputeFlow(t *testing.T) {
	loc, cid := disputeFixture(t)
	sent := stubDisputeNotice(t)
	report := disputeChangeHandler(entityLocation)
	msg := map[string]string{"message": "Die Stadt heißt Alt."}

	// No edit right (Xaver is in no org of the venue) → 403.
	if c, b := disputeReq(t, report, RoleUser, 4, loc, cid, msg); c != http.StatusForbidden {
		t.Fatalf("stranger: %d %s", c, b)
	}
	// Own change → refused.
	if c, _ := disputeReq(t, report, RoleUser, 2, loc, cid, msg); c != http.StatusConflict {
		t.Fatalf("own change: %d", c)
	}
	// Empty / too long message.
	if c, _ := disputeReq(t, report, RolePublisher, 3, loc, cid, map[string]string{"message": "  "}); c != http.StatusBadRequest {
		t.Fatalf("empty message: %d", c)
	}
	if c, _ := disputeReq(t, report, RolePublisher, 3, loc, cid, map[string]string{"message": strings.Repeat("x", 501)}); c != http.StatusBadRequest {
		t.Fatalf("long message: %d", c)
	}
	// Change of another entity → 404.
	if c, _ := disputeReq(t, report, RolePublisher, 3, loc+1, cid, msg); c != http.StatusNotFound {
		t.Fatalf("wrong entity: %d", c)
	}
	// Paul reports.
	c, b := disputeReq(t, report, RolePublisher, 3, loc, cid, msg)
	if c != http.StatusCreated || !strings.Contains(b, `"notified":true`) {
		t.Fatalf("report: %d %s", c, b)
	}
	// Only the editor is told, in her language; no admin.
	if len(*sent) != 1 || (*sent)[0].to != 2 {
		t.Fatalf("notices: %+v", *sent)
	}
	if n := (*sent)[0]; !strings.Contains(n.subject, "signalée") || !strings.Contains(n.body, "Paul") || !strings.Contains(n.body, "Die Stadt heißt Alt.") || !strings.Contains(n.body, "town") || !strings.Contains(n.body, "/admin/locations/10/edit") {
		t.Fatalf("notice text: %+v", n)
	}
	// Second report on the same change → refused.
	if c, _ := disputeReq(t, report, RoleAdmin, 1, loc, cid, msg); c != http.StatusConflict {
		t.Fatalf("second report: %d", c)
	}

	// The change list: message and reporter for editors, not for others.
	rows := changeRows(t, entityLocation, loc, RoleUser, 2)
	if d := rows[0].Dispute; d == nil || !d.Open || d.Message == "" || d.ReporterName != "Paul" || !rows[0].CanClose || rows[0].CanDispute {
		t.Fatalf("editor's view: %+v %+v", rows[0], rows[0].Dispute)
	}
	rows = changeRows(t, entityLocation, loc, RoleUser, 4)
	if d := rows[0].Dispute; d == nil || !d.Open || d.Message != "" || d.ReporterName != "" || rows[0].CanClose || rows[0].CanDispute {
		t.Fatalf("stranger's view: %+v", rows[0])
	}
	// Open list for the marks.
	rec := phase22Request(t, listOpenDisputes, http.MethodGet, RoleUser, 4, nil, nil)
	var open []OpenDispute
	json.Unmarshal(rec.Body.Bytes(), &open)
	if len(open) != 1 || open[0].EntityID != loc || open[0].ChangeUserName != "Ulla" || strings.Contains(rec.Body.String(), "Alt.") {
		t.Fatalf("open list: %s", rec.Body)
	}

	// A later change keeps the mark on the disputed change.
	phase22Request(t, putLocation, http.MethodPut, RoleUser, 2, map[string]any{"location": "Saal", "town": "Alt", "organization_ids": []int{7}}, map[string]string{"id": "10"})
	rec = phase22Request(t, listOpenDisputes, http.MethodGet, RoleUser, 4, nil, nil)
	json.Unmarshal(rec.Body.Bytes(), &open)
	if len(open) != 1 || open[0].ChangeID != cid {
		t.Fatalf("after a later change: %s", rec.Body)
	}

	// Retention keeps a change with an open report.
	db.Exec("UPDATE entity_changes SET changed_at=?", time.Now().Add(-400*24*time.Hour).Unix())
	sweepRetentionData(time.Now().Unix())
	var kept int
	db.QueryRow("SELECT COUNT(*) FROM entity_changes WHERE id=?", cid).Scan(&kept)
	if kept != 1 {
		t.Fatal("retention deleted a change with an open report")
	}

	// Closing: not by a stranger; by the editor → the reporter is told once.
	closeH := closeDisputeHandler(entityLocation)
	if c, _ := disputeReq(t, closeH, RoleUser, 4, loc, cid, map[string]string{"outcome": "resolved"}); c != http.StatusForbidden {
		t.Fatalf("stranger closes: %d", c)
	}
	if c, _ := disputeReq(t, closeH, RoleUser, 2, loc, cid, map[string]string{"outcome": "maybe"}); c != http.StatusBadRequest {
		t.Fatalf("bad outcome: %d", c)
	}
	*sent = nil
	if c, b := disputeReq(t, closeH, RoleUser, 2, loc, cid, map[string]string{"outcome": "correct"}); c != http.StatusNoContent {
		t.Fatalf("close: %d %s", c, b)
	}
	if len(*sent) != 1 || (*sent)[0].to != 3 || !strings.Contains((*sent)[0].body, "Ulla") {
		t.Fatalf("close notices: %+v", *sent)
	}
	if c, _ := disputeReq(t, closeH, RoleUser, 2, loc, cid, map[string]string{"outcome": "correct"}); c != http.StatusNotFound {
		t.Fatalf("second close: %d", c)
	}
	rows = changeRows(t, entityLocation, loc, RoleUser, 4)
	var last EntityChange
	for _, r := range rows {
		if r.ID == cid {
			last = r
		}
	}
	if last.Dispute == nil || last.Dispute.Open || last.Dispute.Outcome != "correct" || last.Dispute.ClosedByName != "Ulla" {
		t.Fatalf("closed view: %+v", last.Dispute)
	}
	rec = phase22Request(t, listOpenDisputes, http.MethodGet, RoleUser, 4, nil, nil)
	if strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatalf("open list after close: %s", rec.Body)
	}

	// Account deletion removes the reporter's reports.
	if err := deleteUserByID(db, 3); err != nil {
		t.Fatal(err)
	}
	var n int
	db.QueryRow("SELECT COUNT(*) FROM change_disputes").Scan(&n)
	if n != 0 {
		t.Fatalf("%d reports of the deleted reporter left", n)
	}
}

// An automatic change: the report is stored, nobody is told.
func TestChangeDisputeNobodyToNotify(t *testing.T) {
	loc, _ := disputeFixture(t)
	sent := stubDisputeNotice(t)
	lat, lon := 1.0, 2.0
	ensureLocation(db, EventLocationRequest{Location: "Saal", Latitude: &lat, Longitude: &lon})
	var cid int
	db.QueryRow("SELECT MAX(id) FROM entity_changes WHERE entity_id=? AND user_name='system'", loc).Scan(&cid)
	c, b := disputeReq(t, disputeChangeHandler(entityLocation), RolePublisher, 3, loc, cid, map[string]string{"message": "Koordinaten falsch"})
	if c != http.StatusCreated || !strings.Contains(b, `"notified":false`) {
		t.Fatalf("report on automatic change: %d %s", c, b)
	}
	if len(*sent) != 0 {
		t.Fatalf("someone was notified: %+v", *sent)
	}
	// Deleting the venue removes its reports with the log.
	phase22Request(t, deleteLocation, http.MethodDelete, RoleAdmin, 1, nil, map[string]string{"id": strconv.Itoa(loc)})
	var n int
	db.QueryRow("SELECT COUNT(*) FROM change_disputes").Scan(&n)
	if n != 0 {
		t.Fatalf("delete left %d reports", n)
	}
}

// users.lang follows the X-Dansal-Lang header of signed-in calls.
func TestRememberUserLang(t *testing.T) {
	setupDedupTestDB(t)
	seedChangeUsers(t)
	for _, c := range []struct{ header, want string }{{"nl", "nl"}, {"xx", "nl"}, {"", "nl"}, {"uk", "uk"}} {
		r := httptestRequestWithCaller(2, c.header)
		rememberUserLang(r)
		var got string
		db.QueryRow("SELECT lang FROM users WHERE id=2").Scan(&got)
		if got != c.want {
			t.Fatalf("header %q: lang %q, want %q", c.header, got, c.want)
		}
	}
}

func httptestRequestWithCaller(id int, lang string) *http.Request {
	r, _ := http.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("X-User-ID", strconv.Itoa(id))
	r.Header.Set("X-User-Role", RoleUser)
	if lang != "" {
		r.Header.Set("X-Dansal-Lang", lang)
	}
	return r
}
