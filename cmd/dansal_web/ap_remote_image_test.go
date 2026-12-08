package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEventHashtagOutbound(t *testing.T) {
	cfg := &Config{Domain: "example.test", EventHashtagPrefix: "dansal"}
	// Far more topic tags than the cap: the event hashtag still comes along.
	tags := []string{"bal-folk", "fest-noz", "session", "concert", "festival", "open-air", "workshop", "music-course", "dance-workshop", "musician-workshop", "beginners", "intermediate", "advanced"}
	e := Event{ID: 7, Title: "Bal", ShortCode: "4f3a9c21", Tags: tags}
	note := buildNoteFromEvent(cfg, "folk", e)
	found := false
	for _, h := range note.Tag {
		if h.Name == "#dansal_4f3a9c21" && h.Href == "https://example.test/events/7" {
			found = true
		}
	}
	if !found {
		t.Errorf("Note tags lack the event hashtag: %+v", note.Tag)
	}
	if !strings.Contains(note.Content, "#<span>dansal_4f3a9c21</span>") {
		t.Error("Note content lacks the inline event hashtag")
	}
	ev := buildAPEvent(cfg, "folk", e)
	if b, _ := json.Marshal(ev); !strings.Contains(string(b), `"#dansal_4f3a9c21"`) {
		t.Error("Event object lacks the event hashtag")
	}
	// Off, or no short code: nothing.
	if _, ok := apEventHashtag(&Config{}, e); ok {
		t.Error("empty prefix still tags")
	}
	if _, ok := apEventHashtag(cfg, Event{ID: 1}); ok {
		t.Error("event without short code tagged")
	}
	if got := shortCodesFromHashtags(cfg, []string{"#Dansal_4F3A9C21", "dansal_4f3a9c21", "#balfolk", "#dansal_", "#dansal_x/y"}); len(got) != 1 || got[0] != "4f3a9c21" {
		t.Errorf("codes %v", got)
	}
}

func TestRemoteImageInbound(t *testing.T) {
	db := initDB(":memory:")
	defer db.Close()
	cfg := &Config{Domain: "example.test", EventHashtagPrefix: "dansal", AdminSocket: "/nonexistent"}
	var sent []apRemoteImageFrame
	oldSock := apSocketCall
	t.Cleanup(func() { apSocketCall = oldSock })
	apSocketCall = func(_ string, req apSocketRequest, _ any) error {
		if req.Cmd != "remote-image" || req.RemoteImage == nil {
			t.Errorf("unexpected socket call %s", req.Cmd)
			return nil
		}
		sent = append(sent, *req.RemoteImage)
		return nil
	}
	// The image is never fetched.
	oldHTTP := fedHTTPClient
	t.Cleanup(func() { fedHTTPClient = oldHTTP })
	fedHTTPClient = &http.Client{Transport: noFetch{t}}

	const ann = "https://pixel.example/users/ann"
	addFollow(db, 1, ann, "https://pixel.example/inbox", "f1")
	updateFollowStateByActivityID(db, "f1", "accepted")

	note := func(actor, id, img string, tags ...string) map[string]any {
		var tag []any
		for _, n := range tags {
			tag = append(tag, map[string]any{"type": "Hashtag", "name": n})
		}
		return map[string]any{"type": "Note", "id": id, "attributedTo": actor, "tag": tag,
			"attachment": []any{map[string]any{"type": "Image", "mediaType": "image/jpeg", "url": img, "name": "dancers"}}}
	}
	act := func(typ, actor string, obj any) bool {
		return handleRemoteImageActivity(cfg, db, actor, map[string]any{"type": typ, "actor": actor, "object": obj})
	}
	n1 := "https://pixel.example/p/ann/1"
	if !act("Create", ann, note(ann, n1, "https://cdn.pixel.example/1.jpg", "#dansal_4f3a9c21", "#balfolk")) {
		t.Error("matching Note not handled")
	}
	if len(sent) != 1 || sent[0].Action != "upsert" || sent[0].URL != "https://cdn.pixel.example/1.jpg" || sent[0].Alt != "dancers" || sent[0].Codes[0] != "4f3a9c21" || sent[0].NoteID != n1 {
		t.Fatalf("sent %+v", sent)
	}
	sent = nil
	for name, c := range map[string]struct {
		actor string
		obj   any
	}{
		"no hashtag":         {ann, note(ann, n1, "https://cdn.pixel.example/1.jpg", "#balfolk")},
		"not followed":       {"https://pixel.example/users/bob", note("https://pixel.example/users/bob", "https://pixel.example/p/bob/1", "https://cdn.pixel.example/1.jpg", "#dansal_4f3a9c21")},
		"someone else's":     {ann, note("https://pixel.example/users/bob", n1, "https://cdn.pixel.example/1.jpg", "#dansal_4f3a9c21")},
		"note on other host": {ann, note(ann, "https://evil.example/p/1", "https://cdn.pixel.example/1.jpg", "#dansal_4f3a9c21")},
		"http image":         {ann, note(ann, n1, "http://cdn.pixel.example/1.jpg", "#dansal_4f3a9c21")},
		"javascript image":   {ann, note(ann, n1, "javascript:alert(1)", "#dansal_4f3a9c21")},
	} {
		if act("Create", c.actor, c.obj) || len(sent) > 0 {
			t.Errorf("%s: handled/sent %+v", name, sent)
		}
		sent = nil
	}
	// Update without the hashtag: sent so the API can detach, not swallowed.
	if act("Update", ann, note(ann, n1, "https://cdn.pixel.example/1.jpg")) || len(sent) != 1 || len(sent[0].Codes) != 0 {
		t.Errorf("Update without hashtag: %+v", sent)
	}
	sent = nil
	// Delete: remove sent, normal handling continues.
	if act("Delete", ann, map[string]any{"type": "Tombstone", "id": n1}) || len(sent) != 1 || sent[0].Action != "remove" {
		t.Errorf("Delete: %+v", sent)
	}
	sent = nil
	act("Delete", ann, ann) // self-Delete isn't a photo
	if len(sent) != 0 {
		t.Error("self-Delete sent")
	}
}

func TestRemoteImageRendering(t *testing.T) {
	cfg := &Config{Domain: "example.test"}
	remote := Event{ID: 3, Title: "Bal", RemoteImageURL: "https://cdn.pixel.example/1.webp", RemoteImageAlt: "dancers", RemoteImageSource: "https://pixel.example/p/ann/1"}
	note := buildNoteFromEvent(cfg, "folk", remote)
	if len(note.Attachment) != 1 || note.Attachment[0].URL != remote.RemoteImageURL || note.Attachment[0].Name != "dancers" || note.Attachment[0].MediaType != "image/webp" {
		t.Errorf("remote attachment %+v", note.Attachment)
	}
	local := remote
	local.ImageURL = "/api/v1/images/3"
	note = buildNoteFromEvent(cfg, "folk", local)
	if note.Attachment[0].URL != "https://example.test/api/v1/images/3?format=jpeg" || note.Attachment[0].Name != "Bal" {
		t.Errorf("local attachment %+v", note.Attachment)
	}
	if apContentHash(cfg, remote) == apContentHash(cfg, Event{ID: 3, Title: "Bal"}) {
		t.Error("remote image doesn't change the content hash")
	}

	body := renderEventPageForTest(t, remote, EventData{})
	for _, want := range []string{`src="https://cdn.pixel.example/1.webp"`, `alt="dancers"`, `href="https://pixel.example/p/ann/1"`, `"image": "https:\/\/cdn.pixel.example\/1.webp"`} {
		if !strings.Contains(body, want) {
			t.Errorf("event page lacks %s", want)
		}
	}
	if strings.Contains(body, "1.webp?") {
		t.Error("query appended to the remote URL")
	}
	body = renderEventPageForTest(t, local, EventData{})
	if strings.Contains(body, "cdn.pixel.example") {
		t.Error("remote image shown although the event has its own")
	}
}

type noFetch struct{ t *testing.T }

func (n noFetch) RoundTrip(r *http.Request) (*http.Response, error) {
	n.t.Errorf("fetched %s", r.URL)
	return nil, errors.New("no fetching")
}

func TestAdminRemoteImagesPage(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/admin/remote-images", nil)
	rec := httptest.NewRecorder()
	renderTemplate(rec, loadTemplates().adminRemoteImages, tmplData(req, &Config{Domain: "example.test"}, loadI18n(""), "test", AdminRemoteImagesData{
		Status: "pending",
		Images: []RemoteImage{{ID: 5, EventID: 9, EventTitle: "Bal A", URL: "https://cdn.example/1.jpg", Alt: "dancers", Actor: "https://pixel.example/users/ann", NoteID: "https://pixel.example/p/1", Status: "pending"}},
	}))
	body := rec.Body.String()
	for _, want := range []string{`action="/admin/remote-images/5/approve"`, `action="/admin/remote-images/5/delete"`, `src="https://cdn.example/1.jpg"`, "Bal A"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %s", want)
		}
	}
}
