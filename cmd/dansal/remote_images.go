package main

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

// Remote images (#2034): a Pixelfed (or any fediverse) photo whose post
// carries an event's hashtag, from an account dansal follows. dansal-web's
// inbox finds the event codes in the post and hands it over the admin
// socket ("remote-image"); here it's matched and staged as pending. An
// admin approves it; the newest approved one shows where the event has no
// local image. Only the URL is stored — the image is never downloaded.

// remoteImagePayload is the "remote-image" admin-socket body.
type remoteImagePayload struct {
	// Action: "upsert" (Create/Update) or "remove" (Delete).
	Action string `json:"action"`
	// Codes are the event short codes found in the post's hashtags.
	Codes  []string `json:"codes,omitempty"`
	URL    string   `json:"url,omitempty"`
	Alt    string   `json:"alt,omitempty"`
	Actor  string   `json:"actor"`
	NoteID string   `json:"note_id"`
}

// RemoteImage is one staged or approved remote image.
type RemoteImage struct {
	ID         int    `json:"id"`
	EventID    int    `json:"event_id"`
	EventTitle string `json:"event_title"`
	EventStart string `json:"event_start"`
	URL        string `json:"url"`
	Alt        string `json:"alt"`
	Actor      string `json:"actor"`
	NoteID     string `json:"note_id"`
	Status     string `json:"status"`
	CreatedAt  int64  `json:"created_at"`
}

const remoteImageAltMax = 1500

// validRemoteImageURL: absolute https, no credentials. Media often lives
// on a CDN, so the host isn't compared with the post's.
func validRemoteImageURL(raw, noteID string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || len(raw) > 2000 {
		return false
	}
	n, err := url.Parse(noteID)
	return err == nil && n.Host != ""
}

// matchRemoteImageEvent returns the one published event whose short code is
// among codes; 0 when none or several match.
func matchRemoteImageEvent(codes []string) int {
	found := 0
	seen := map[string]bool{}
	for _, c := range codes {
		c = strings.ToLower(c)
		if c == "" || seen[c] {
			continue
		}
		seen[c] = true
		var id int
		if db.QueryRow("SELECT id FROM events WHERE short_code = ? AND is_published = 1", c).Scan(&id) != nil {
			continue
		}
		if found != 0 && found != id {
			return 0 // ambiguous
		}
		found = id
	}
	return found
}

// notifyRemoteImage is a var so tests can stub it.
var notifyRemoteImage = func(eventID int, actor string) {
	var title string
	db.QueryRow("SELECT title FROM events WHERE id = ?", eventID).Scan(&title)
	msg := fmt.Sprintf("%s posted a photo for \"%s\". It is shown only once approved.", actor, title)
	forEachAdmin(func(id int, email, chatID, matrixID string, matrixVerified bool) {
		notifyUser(chatID, matrixID, matrixVerified, email, "Fediverse photo to review",
			msg+"\n\n"+adminReviewLink(id, "/admin/remote-images"))
	})
}

func adminRemoteImage(req adminRequest) adminResponse {
	p := req.RemoteImage
	if p == nil || p.Actor == "" || p.NoteID == "" {
		return adminResponse{OK: false, Error: "remote_image with actor and note_id required"}
	}
	var (
		id                int
		oldActor, oldURL  string
		oldEvent          int
		existing          = true
		now               = time.Now().Unix()
		eventID, newEvent int
	)
	err := db.QueryRow("SELECT id, actor, url, event_id FROM event_remote_images WHERE note_id = ?", p.NoteID).Scan(&id, &oldActor, &oldURL, &oldEvent)
	if errors.Is(err, sql.ErrNoRows) {
		existing = false
	} else if err != nil {
		return adminResponse{OK: false, Error: err.Error()}
	}
	if existing && oldActor != p.Actor {
		return adminResponse{OK: false, Error: "note belongs to another actor"}
	}
	if p.Action == "remove" {
		if existing {
			db.Exec("DELETE FROM event_remote_images WHERE id = ?", id)
			touchEvent(oldEvent, 0)
		}
		return adminResponse{OK: true, Data: map[string]any{"status": "removed"}}
	}
	if p.Action != "upsert" {
		return adminResponse{OK: false, Error: "action must be upsert or remove"}
	}
	eventID = matchRemoteImageEvent(p.Codes)
	if eventID == 0 || !validRemoteImageURL(p.URL, p.NoteID) {
		// The hashtag was edited away (or never matched): detach.
		if existing {
			db.Exec("DELETE FROM event_remote_images WHERE id = ?", id)
			touchEvent(oldEvent, 0)
			return adminResponse{OK: true, Data: map[string]any{"status": "removed"}}
		}
		return adminResponse{OK: true, Data: map[string]any{"status": "ignored"}}
	}
	alt := p.Alt
	if r := []rune(alt); len(r) > remoteImageAltMax {
		alt = string(r[:remoteImageAltMax])
	}
	if !existing {
		if _, err := db.Exec(`INSERT INTO event_remote_images (event_id, url, alt, actor, note_id, status, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, 'pending', ?, ?)`, eventID, p.URL, alt, p.Actor, p.NoteID, now, now); err != nil {
			return adminResponse{OK: false, Error: err.Error()}
		}
		go notifyRemoteImage(eventID, p.Actor)
		logging.Infof("remote-image: staged %s for event %d", p.NoteID, eventID)
		return adminResponse{OK: true, Data: map[string]any{"status": "pending", "event_id": eventID}}
	}
	// Update: a new photo or another event needs approval again; an
	// alt-text edit doesn't.
	if p.URL != oldURL || eventID != oldEvent {
		db.Exec("UPDATE event_remote_images SET event_id = ?, url = ?, alt = ?, status = 'pending', updated_at = ? WHERE id = ?", eventID, p.URL, alt, now, id)
		newEvent = eventID
	} else {
		db.Exec("UPDATE event_remote_images SET alt = ?, updated_at = ? WHERE id = ?", alt, now, id)
	}
	touchEvent(oldEvent, 0)
	if newEvent != 0 {
		touchEvent(newEvent, 0)
		go notifyRemoteImage(newEvent, p.Actor)
	}
	var status string
	db.QueryRow("SELECT status FROM event_remote_images WHERE id = ?", id).Scan(&status)
	return adminResponse{OK: true, Data: map[string]any{"status": status, "event_id": eventID}}
}

// GET /api/v1/remote-images?status=pending|approved|all — admin only.
func listRemoteImagesHandler(w http.ResponseWriter, r *http.Request) {
	if !requireAdminCaller(w, r) {
		return
	}
	q := `SELECT ri.id, ri.event_id, e.title, e.start_time, ri.url, ri.alt, ri.actor, ri.note_id, ri.status, ri.created_at
		FROM event_remote_images ri JOIN events e ON e.id = ri.event_id`
	var args []any
	switch st := r.URL.Query().Get("status"); st {
	case "", "pending", "approved":
		if st == "" {
			st = "pending"
		}
		q += " WHERE ri.status = ?"
		args = append(args, st)
	case "all":
	default:
		writeError(w, "status must be pending, approved or all", http.StatusBadRequest)
		return
	}
	rows, err := db.Query(q+" ORDER BY ri.created_at DESC LIMIT 500", args...)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	defer rows.Close()
	out := []RemoteImage{}
	for rows.Next() {
		var ri RemoteImage
		var start int64
		if err := rows.Scan(&ri.ID, &ri.EventID, &ri.EventTitle, &start, &ri.URL, &ri.Alt, &ri.Actor, &ri.NoteID, &ri.Status, &ri.CreatedAt); err != nil {
			writeInternalError(w, err)
			return
		}
		ri.EventStart = time.Unix(start, 0).UTC().Format(time.RFC3339)
		out = append(out, ri)
	}
	writeJSON(w, out)
}

// POST /api/v1/remote-images/{id}/approve, DELETE /api/v1/remote-images/{id}
// — admin only. A rejected image is deleted; the same post would only be
// staged again by an edit.
func remoteImageActionHandler(w http.ResponseWriter, r *http.Request) {
	if !requireAdminCaller(w, r) {
		return
	}
	id, ok := requireIntPathValue(w, r, "id", "invalid id")
	if !ok {
		return
	}
	var eventID int
	if err := db.QueryRow("SELECT event_id FROM event_remote_images WHERE id = ?", id).Scan(&eventID); errors.Is(err, sql.ErrNoRows) {
		writeError(w, "Remote image not found", http.StatusNotFound)
		return
	} else if err != nil {
		writeInternalError(w, err)
		return
	}
	var err error
	if r.Method == http.MethodDelete {
		_, err = db.Exec("DELETE FROM event_remote_images WHERE id = ?", id)
	} else {
		_, err = db.Exec("UPDATE event_remote_images SET status = 'approved', updated_at = ? WHERE id = ?", time.Now().Unix(), id)
	}
	if err != nil {
		writeInternalError(w, err)
		return
	}
	callerID, _ := callerFromRequest(r)
	touchEvent(eventID, callerID)
	w.WriteHeader(http.StatusNoContent)
}
