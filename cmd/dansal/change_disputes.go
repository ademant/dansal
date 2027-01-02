package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ademant/dansal/internal/sqlitedb"
)

// Disputed changes (#2439): a user who may edit a venue or musician reports
// a change in its log (#2438) as wrong. The person who made it is told —
// never the admins — and every signed-in user sees the entry marked until
// someone closes the report.

// changeDisputesDDL is the table (createTables and migration 82). The
// partial unique index allows one open report per change; the plain one
// serves the ON DELETE CASCADE from entity_changes and closed rows.
const changeDisputesDDL = `CREATE TABLE IF NOT EXISTS change_disputes (
	id             INTEGER PRIMARY KEY,
	change_id      INTEGER NOT NULL REFERENCES entity_changes(id) ON DELETE CASCADE,
	reporter_id    INTEGER REFERENCES users(id) ON DELETE SET NULL,
	reporter_name  TEXT    NOT NULL DEFAULT '',
	message        TEXT    NOT NULL,
	created_at     INTEGER NOT NULL,
	closed_at      INTEGER,
	closed_by_id   INTEGER REFERENCES users(id) ON DELETE SET NULL,
	closed_by_name TEXT    NOT NULL DEFAULT '',
	outcome        TEXT    NOT NULL DEFAULT '' CHECK(outcome IN ('','resolved','correct'))
) STRICT;
CREATE UNIQUE INDEX IF NOT EXISTS idx_change_disputes_open ON change_disputes(change_id) WHERE closed_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_change_disputes_change ON change_disputes(change_id);
CREATE INDEX IF NOT EXISTS idx_change_disputes_reporter ON change_disputes(reporter_id)`

// disputeMessageMax: plain text, in runes.
const disputeMessageMax = 500

// ChangeDispute is a report on one change, as the change list shows it.
// Message and ReporterName only for callers who may edit the entry.
type ChangeDispute struct {
	ID           int    `json:"id"`
	Open         bool   `json:"open"`
	CreatedAt    int64  `json:"created_at"`
	ReporterName string `json:"reporter_name,omitempty"`
	Message      string `json:"message,omitempty"`
	ClosedAt     int64  `json:"closed_at,omitempty"`
	ClosedByName string `json:"closed_by_name,omitempty"`
	Outcome      string `json:"outcome,omitempty"`
	reporterID   int
}

// OpenDispute is one open report, for the "disputed" marks (edit pages,
// recent changes); no message, no reporter.
type OpenDispute struct {
	ID             int    `json:"id"`
	ChangeID       int    `json:"change_id"`
	EntityType     string `json:"entity_type"`
	EntityID       int    `json:"entity_id"`
	CreatedAt      int64  `json:"created_at"`
	ChangedAt      int64  `json:"changed_at"`
	ChangeUserName string `json:"change_user_name"`
}

// loggedChange is the change a report is about.
type loggedChange struct {
	ID, EntityID int
	EntityType   string
	UserID       int // 0: automatic writer or deleted account
	UserName     string
	ChangedAt    int64
	Fields       []string
}

func loadLoggedChange(q querier, typ string, entityID, changeID int) (loggedChange, error) {
	c := loggedChange{ID: changeID}
	var uid sql.NullInt64
	var raw string
	err := q.QueryRow(`SELECT entity_type, entity_id, user_id, user_name, changed_at, changes FROM entity_changes WHERE id=?`, changeID).
		Scan(&c.EntityType, &c.EntityID, &uid, &c.UserName, &c.ChangedAt, &raw)
	if err != nil {
		return c, err
	}
	if c.EntityType != typ || c.EntityID != entityID {
		return c, sql.ErrNoRows
	}
	c.UserID = int(uid.Int64)
	var fs []fieldChange
	json.Unmarshal([]byte(raw), &fs)
	for _, f := range fs {
		c.Fields = append(c.Fields, f.Field)
	}
	return c, nil
}

// latestDisputes maps change id → its open report, else its newest closed one.
func latestDisputes(q querier, changeIDs []int) (map[int]ChangeDispute, error) {
	out := map[int]ChangeDispute{}
	if len(changeIDs) == 0 {
		return out, nil
	}
	ph := strings.TrimSuffix(strings.Repeat("?,", len(changeIDs)), ",")
	args := make([]any, len(changeIDs))
	for i, id := range changeIDs {
		args[i] = id
	}
	type row struct {
		changeID int
		d        ChangeDispute
	}
	rows, err := sqlitedb.QueryAll(context.Background(), q, func(rows *sql.Rows) (r row, err error) {
		var closed sql.NullInt64
		var rep sql.NullInt64
		err = rows.Scan(&r.changeID, &r.d.ID, &rep, &r.d.ReporterName, &r.d.Message, &r.d.CreatedAt, &closed, &r.d.ClosedByName, &r.d.Outcome)
		r.d.Open = !closed.Valid
		r.d.ClosedAt = closed.Int64
		r.d.reporterID = int(rep.Int64)
		return r, err
	}, `SELECT change_id, id, reporter_id, reporter_name, message, created_at, closed_at, closed_by_name, outcome
		FROM change_disputes WHERE change_id IN (`+ph+`) ORDER BY closed_at IS NULL, id`, args...)
	if err != nil {
		return nil, err
	}
	for _, r := range rows { // open rows sort last, so they win
		out[r.changeID] = r.d
	}
	return out, nil
}

// annotateDisputes adds reports and the caller's actions to a change list.
func annotateDisputes(q querier, typ string, entityID, callerID int, role string, list []EntityChange) error {
	ids := make([]int, len(list))
	for i := range list {
		ids[i] = list[i].ID
	}
	ds, err := latestDisputes(q, ids)
	if err != nil {
		return err
	}
	mayEdit := mayEditEntity(typ, entityID, callerID, role)
	for i := range list {
		c := &list[i]
		d, has := ds[c.ID]
		if has {
			own := d.reporterID == callerID
			c.CanClose = d.Open && (mayEdit || own || c.userID == callerID)
			if !mayEdit {
				d.Message, d.ReporterName = "", ""
			}
			c.Dispute = &d
		}
		c.CanDispute = mayEdit && (!has || !d.Open) && !(c.userID > 0 && c.userID == callerID)
	}
	return nil
}

// disputeNotice is how a report reaches a person: a var, stubbed in tests.
// It returns whether the person has any channel (the caller runs the send
// itself in a goroutine).
var disputeNotice = func(userID int, subject func(lang string) (string, string)) bool {
	var email, chatID, matrixID, lang string
	var matrixVerified bool
	if db.QueryRow(`SELECT COALESCE(email,''), COALESCE(telegram_chat_id,''), COALESCE(matrix,''), COALESCE(matrix_verified,0), COALESCE(lang,'')
		FROM users WHERE id=?`, userID).Scan(&email, &chatID, &matrixID, &matrixVerified, &lang) != nil {
		return false
	}
	smtp := conf() != nil && (conf().SMTP.Host != "" || conf().SMTP.Sendmail != "")
	if chatID == "" && !(matrixVerified && matrixID != "") && !(email != "" && smtp) {
		return false
	}
	subj, body := subject(lang)
	go notifyUser(chatID, matrixID, matrixVerified, email, subj, body)
	return true
}

// entityDisplayName is the name a notice uses for the entry.
func entityDisplayName(q querier, typ string, id int) string {
	snap, _ := snapshotEntity(q, typ, id)
	key := "location"
	if typ == entityMusician {
		key = "bandname"
	}
	if s, ok := snap[key].(string); ok {
		return s
	}
	return "#" + strconv.Itoa(id)
}

func entityEditURL(typ string, id int) string {
	return fmt.Sprintf("%s/admin/%ss/%d/edit#sec-history", publicBaseURL(), typ, id)
}

// cleanDisputeMessage: trimmed plain text, no control characters but line
// breaks, 1..disputeMessageMax runes.
func cleanDisputeMessage(s string) (string, bool) {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if r == '\n' || !unicode.IsControl(r) {
			return r
		}
		return -1
	}, strings.ReplaceAll(s, "\r\n", "\n")))
	n := utf8.RuneCountInString(s)
	return s, n > 0 && n <= disputeMessageMax
}

// disputePath reads {id} and {change_id} and the change they name.
func disputePath(w http.ResponseWriter, r *http.Request, typ string) (loggedChange, bool) {
	id, err1 := strconv.Atoi(r.PathValue("id"))
	cid, err2 := strconv.Atoi(r.PathValue("change_id"))
	if err1 != nil || err2 != nil || id <= 0 || cid <= 0 {
		writeError(w, "invalid id", http.StatusBadRequest)
		return loggedChange{}, false
	}
	c, err := loadLoggedChange(db, typ, id, cid)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, "Change not found", http.StatusNotFound)
		return c, false
	} else if err != nil {
		writeInternalError(w, err)
		return c, false
	}
	return c, true
}

// POST /api/v1/{locations|musicians}/{id}/changes/{change_id}/dispute
// {"message": "..."} → 201 {"dispute": {...}, "notified": bool}.
func disputeChangeHandler(typ string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		callerID, role := callerFromRequest(r)
		c, ok := disputePath(w, r, typ)
		if !ok {
			return
		}
		if !mayEditEntity(typ, c.EntityID, callerID, role) {
			writeError(w, "Forbidden: only people who may edit this entry can report a change", http.StatusForbidden)
			return
		}
		if c.UserID > 0 && c.UserID == callerID {
			writeError(w, "You cannot report your own change", http.StatusConflict)
			return
		}
		var req struct {
			Message string `json:"message"`
		}
		if !decodeJSONBody(w, r, &req) {
			return
		}
		msg, ok := cleanDisputeMessage(req.Message)
		if !ok {
			writeFieldError(w, "message", fieldInvalid, fmt.Sprintf("message is required, at most %d characters", disputeMessageMax), http.StatusBadRequest)
			return
		}
		reporter := personActor(db, callerID)
		now := time.Now().Unix()
		var did int
		err := db.QueryRow(`INSERT INTO change_disputes (change_id, reporter_id, reporter_name, message, created_at)
			VALUES (?, ?, ?, ?, ?) RETURNING id`, c.ID, reporter.idArg(), reporter.Name, msg, now).Scan(&did)
		if sqlitedb.IsUnique(err) {
			writeError(w, "This change has already been reported", http.StatusConflict)
			return
		} else if err != nil {
			writeInternalError(w, err)
			return
		}
		notified := false
		if c.UserID > 0 {
			name := entityDisplayName(db, typ, c.EntityID)
			when := time.Unix(c.ChangedAt, 0).In(instanceLoc()).Format("2006-01-02 15:04")
			notified = disputeNotice(c.UserID, func(lang string) (string, string) {
				return emailMessage(lang, "subject_dispute", "dispute",
					reporter.Name, name, when, msg, strings.Join(c.Fields, ", "), entityEditURL(typ, c.EntityID))
			})
		}
		writeJSONStatus(w, http.StatusCreated, map[string]any{
			"dispute":  ChangeDispute{ID: did, Open: true, CreatedAt: now, ReporterName: reporter.Name, Message: msg},
			"notified": notified,
		})
	}
}

// POST …/changes/{change_id}/dispute/close {"outcome": "resolved"|"correct"}:
// someone who may edit the entry, the editor or the reporter. The other
// side is told once.
func closeDisputeHandler(typ string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		callerID, role := callerFromRequest(r)
		c, ok := disputePath(w, r, typ)
		if !ok {
			return
		}
		var req struct {
			Outcome string `json:"outcome"`
		}
		if !decodeJSONBody(w, r, &req) {
			return
		}
		if req.Outcome != "resolved" && req.Outcome != "correct" {
			writeFieldError(w, "outcome", fieldInvalid, "outcome must be resolved or correct", http.StatusBadRequest)
			return
		}
		var did int
		var rep sql.NullInt64
		err := db.QueryRow("SELECT id, reporter_id FROM change_disputes WHERE change_id=? AND closed_at IS NULL", c.ID).Scan(&did, &rep)
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, "No open report on this change", http.StatusNotFound)
			return
		} else if err != nil {
			writeInternalError(w, err)
			return
		}
		reporterID := int(rep.Int64)
		isEditor := c.UserID > 0 && c.UserID == callerID
		if !mayEditEntity(typ, c.EntityID, callerID, role) && !isEditor && reporterID != callerID {
			writeError(w, "Forbidden", http.StatusForbidden)
			return
		}
		closer := personActor(db, callerID)
		res, err := db.Exec(`UPDATE change_disputes SET closed_at=?, closed_by_id=?, closed_by_name=?, outcome=?
			WHERE id=? AND closed_at IS NULL`, time.Now().Unix(), closer.idArg(), closer.Name, req.Outcome, did)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			writeError(w, "No open report on this change", http.StatusNotFound)
			return
		}
		name := entityDisplayName(db, typ, c.EntityID)
		when := time.Unix(c.ChangedAt, 0).In(instanceLoc()).Format("2006-01-02 15:04")
		notified := map[int]bool{callerID: true}
		for _, uid := range []int{c.UserID, reporterID} {
			if uid <= 0 || notified[uid] {
				continue
			}
			notified[uid] = true
			disputeNotice(uid, func(lang string) (string, string) {
				return emailMessage(lang, "subject_dispute_closed", "dispute_"+req.Outcome, closer.Name, name, when, entityEditURL(typ, c.EntityID))
			})
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// GET /api/v1/change-disputes?entity_type=&entity_id= — the open reports,
// signed-in callers; both filters optional.
func listOpenDisputes(w http.ResponseWriter, r *http.Request) {
	q := "SELECT d.id, d.change_id, c.entity_type, c.entity_id, d.created_at, c.changed_at, c.user_name FROM change_disputes d JOIN entity_changes c ON c.id = d.change_id WHERE d.closed_at IS NULL"
	var args []any
	if t := r.URL.Query().Get("entity_type"); t != "" {
		if t != entityLocation && t != entityMusician {
			writeFieldError(w, "entity_type", fieldInvalid, "entity_type must be location or musician", http.StatusBadRequest)
			return
		}
		q += " AND c.entity_type = ?"
		args = append(args, t)
		if id, err := strconv.Atoi(r.URL.Query().Get("entity_id")); err == nil && id > 0 {
			q += " AND c.entity_id = ?"
			args = append(args, id)
		}
	}
	list, err := sqlitedb.QueryAll(r.Context(), db, func(rows *sql.Rows) (d OpenDispute, err error) {
		return d, rows.Scan(&d.ID, &d.ChangeID, &d.EntityType, &d.EntityID, &d.CreatedAt, &d.ChangedAt, &d.ChangeUserName)
	}, q+" ORDER BY d.created_at DESC", args...)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	if list == nil {
		list = []OpenDispute{}
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, list)
}
