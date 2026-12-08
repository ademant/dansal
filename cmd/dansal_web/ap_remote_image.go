package main

import (
	"database/sql"
	"net/url"
	"strings"

	"github.com/ademant/dansal/internal/logging"
)

// Photos for events from the fediverse (#2034). A Pixelfed (or any) post
// from an account an actor of ours follows, with an image and an event
// hashtag (event_hashtag.go), is handed to the API ("remote-image"), which
// matches the short code and stages it for admin approval. Update re-sends
// it (the API detaches it when the hashtag is gone), Delete removes it.
// Only the image URL travels; nothing is downloaded.

// apRemoteImageFrame mirrors the API's remoteImagePayload.
type apRemoteImageFrame struct {
	Action string   `json:"action"`
	Codes  []string `json:"codes,omitempty"`
	URL    string   `json:"url,omitempty"`
	Alt    string   `json:"alt,omitempty"`
	Actor  string   `json:"actor"`
	NoteID string   `json:"note_id"`
}

// isFollowedActor: an actor of ours has an accepted follow of actor.
func isFollowedActor(db *sql.DB, actor string) bool {
	var n int
	db.QueryRow("SELECT COUNT(*) FROM follows WHERE followee_ap_id = ? AND state = 'accepted'", actor).Scan(&n)
	return n > 0
}

// apHashtagNames returns the names of the Hashtag objects in obj["tag"].
func apHashtagNames(obj map[string]any) []string {
	var out []string
	for _, x := range apList(obj["tag"]) {
		if m, ok := x.(map[string]any); ok && m["type"] == "Hashtag" {
			if n, _ := m["name"].(string); n != "" {
				out = append(out, n)
			}
		}
	}
	return out
}

// apFirstImage returns the first image attachment's https URL and alt text.
func apFirstImage(obj map[string]any) (string, string) {
	for _, x := range apList(obj["attachment"]) {
		m, ok := x.(map[string]any)
		if !ok {
			continue
		}
		if t, _ := m["type"].(string); t != "Image" && t != "Document" {
			continue
		}
		if mt, _ := m["mediaType"].(string); mt != "" && !strings.HasPrefix(mt, "image/") {
			continue
		}
		u := apLinkHref(m["url"])
		if pu, err := url.Parse(u); err != nil || pu.Scheme != "https" || pu.Host == "" || pu.User != nil {
			continue
		}
		alt, _ := m["name"].(string)
		return u, strings.TrimSpace(alt)
	}
	return "", ""
}

// handleRemoteImageActivity looks at a verified Create/Update/Delete. It
// reports true when the activity was an event photo and is fully handled;
// false lets the inbox go on as before.
func handleRemoteImageActivity(cfg *Config, db *sql.DB, actor string, raw map[string]any) bool {
	if !validHashtagPrefix.MatchString(cfg.EventHashtagPrefix) || cfg.AdminSocket == "" {
		return false
	}
	activityType, _ := raw["type"].(string)
	switch activityType {
	case "Delete":
		noteID := apObjectID(raw["object"])
		if noteID == "" || noteID == actor || hostOf(noteID) != hostOf(actor) || !isFollowedActor(db, actor) {
			return false
		}
		sendRemoteImage(cfg, apRemoteImageFrame{Action: "remove", Actor: actor, NoteID: noteID})
		return false // the normal Delete handling still runs
	case "Create", "Update":
	default:
		return false
	}
	obj, _ := raw["object"].(map[string]any)
	if obj == nil {
		return false
	}
	if t, _ := obj["type"].(string); t != "Note" && t != "Image" {
		return false
	}
	noteID, _ := obj["id"].(string)
	// The post must be the actor's own: same host, attributed to it.
	if noteID == "" || hostOf(noteID) != hostOf(actor) {
		return false
	}
	if by := apObjectID(obj["attributedTo"]); by != "" && by != actor {
		return false
	}
	codes := shortCodesFromHashtags(cfg, apHashtagNames(obj))
	if len(codes) == 0 && activityType == "Create" {
		return false
	}
	if !isFollowedActor(db, actor) {
		return false
	}
	imgURL, alt := apFirstImage(obj)
	if imgURL == "" && activityType == "Create" {
		return false
	}
	// An Update without the hashtag (or the image) lets the API detach it.
	sendRemoteImage(cfg, apRemoteImageFrame{Action: "upsert", Codes: codes, URL: imgURL, Alt: alt, Actor: actor, NoteID: noteID})
	return len(codes) > 0
}

func sendRemoteImage(cfg *Config, f apRemoteImageFrame) {
	var res struct {
		Status  string `json:"status"`
		EventID int    `json:"event_id"`
	}
	if err := apSocketCall(cfg.AdminSocket, apSocketRequest{Cmd: "remote-image", RemoteImage: &f}, &res); err != nil {
		logging.Warnf("remote-image %s: %v", f.NoteID, err)
		return
	}
	if res.Status != "ignored" {
		logging.Infof("remote-image %s: %s (event %d)", f.NoteID, res.Status, res.EventID)
	}
}
