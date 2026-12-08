package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"
)

// fakeFediverse serves AP documents by id through apDeref and records ingests.
func fakeFediverse(t *testing.T, docs map[string]map[string]any) *[]apIngestFrame {
	t.Helper()
	var sent []apIngestFrame
	oldCall, oldDeref := apSocketCall, apDeref
	t.Cleanup(func() { apSocketCall, apDeref = oldCall, oldDeref })
	apSocketCall = func(_ string, req apSocketRequest, _ any) error {
		if req.Cmd == "ap-ingest" {
			sent = append(sent, *req.APIngest)
		}
		return nil
	}
	apDeref = func(_ context.Context, _ *http.Client, id string) (map[string]any, error) {
		if d, ok := docs[id]; ok {
			if d["__status"] != nil {
				return nil, fmt.Errorf("GET %s: HTTP %v", id, d["__status"])
			}
			return d, nil
		}
		return nil, errAPObjectGone
	}
	return &sent
}

func apEvt(id, name string, start time.Time) map[string]any {
	return map[string]any{"type": "Event", "id": id, "name": name,
		"startTime": start.Format(time.RFC3339), "endTime": start.Add(2 * time.Hour).Format(time.RFC3339)}
}

func TestReadAPOutbox(t *testing.T) {
	db := initDB(":memory:")
	defer db.Close()
	cfg := &Config{Domain: "events.example"}
	actor := "https://mobilizon.example/@folk"
	future := time.Now().Add(72 * time.Hour).UTC().Truncate(time.Second)
	past := time.Now().Add(-72 * time.Hour).UTC().Truncate(time.Second)
	docs := map[string]map[string]any{
		actor:             {"type": "Group", "id": actor, "outbox": actor + "/outbox"},
		actor + "/outbox": {"type": "OrderedCollection", "id": actor + "/outbox", "first": actor + "/outbox?page=1"},
		actor + "/outbox?page=1": {"type": "OrderedCollectionPage", "id": actor + "/outbox?page=1", "next": actor + "/outbox?page=2",
			"orderedItems": []any{
				map[string]any{"id": actor + "/act/1", "type": "Create", "actor": actor, "object": apEvt("https://mobilizon.example/events/1", "Bal", future)},
				map[string]any{"id": actor + "/act/2", "type": "Create", "actor": actor, "object": apEvt("https://mobilizon.example/events/2", "Old bal", past)},
				map[string]any{"id": actor + "/act/3", "type": "Announce", "actor": actor, "object": "https://other.example/events/9"},
				map[string]any{"id": actor + "/act/4", "type": "Create", "actor": actor, "object": map[string]any{"type": "Note", "id": actor + "/n/1"}},
			}},
		actor + "/outbox?page=2": {"type": "OrderedCollectionPage", "id": actor + "/outbox?page=2",
			"orderedItems": []any{"https://mobilizon.example/events/3"}},
		"https://other.example/events/9":     apEvt("https://other.example/events/9", "Boosted", future),
		"https://mobilizon.example/events/3": apEvt("https://mobilizon.example/events/3", "Bare object", future),
	}
	sent := fakeFediverse(t, docs)
	src := apSource{ID: 4, URL: actor}

	n, err := readAPOutbox(context.Background(), cfg, db, nil, src)
	if err != nil {
		t.Fatal(err)
	}
	var uids []string
	for _, f := range *sent {
		uids = append(uids, f.UID)
	}
	want := "[https://mobilizon.example/events/1 https://other.example/events/9 https://mobilizon.example/events/3]"
	if n != 3 || fmt.Sprint(uids) != want {
		t.Errorf("n=%d uids=%v, want %s", n, uids, want)
	}

	// A second read sends nothing for the activities already handled; the
	// bare object (no activity id) is idempotent through the API's UID dedup.
	*sent = nil
	readAPOutbox(context.Background(), cfg, db, nil, src)
	if len(*sent) != 1 || (*sent)[0].UID != "https://mobilizon.example/events/3" {
		t.Errorf("second read sent %+v", *sent)
	}

	// An event missing from a later read is not unpublished: nothing is sent.
	*sent = nil
	docs[actor+"/outbox?page=1"]["orderedItems"] = []any{}
	delete(docs[actor+"/outbox?page=1"], "next")
	readAPOutbox(context.Background(), cfg, db, nil, src)
	if len(*sent) != 0 {
		t.Errorf("empty outbox sent %+v", *sent)
	}
}

func TestReadAPOutboxCapAndErrors(t *testing.T) {
	db := initDB(":memory:")
	defer db.Close()
	cfg := &Config{Domain: "events.example"}
	actor := "https://gancio.example/u/cal"
	future := time.Now().Add(72 * time.Hour).UTC()
	var items []any
	for i := range apOutboxMaxItems + 50 {
		id := fmt.Sprintf("https://gancio.example/events/%d", i)
		items = append(items, map[string]any{"id": id + "/create", "type": "Create", "actor": actor, "object": apEvt(id, "Bal", future)})
	}
	docs := map[string]map[string]any{
		actor:             {"type": "Person", "id": actor, "outbox": actor + "/outbox"},
		actor + "/outbox": {"type": "OrderedCollection", "id": actor + "/outbox", "orderedItems": items},
	}
	sent := fakeFediverse(t, docs)
	n, err := readAPOutbox(context.Background(), cfg, db, nil, apSource{ID: 5, URL: actor})
	if err != nil || n != apOutboxMaxItems || len(*sent) != apOutboxMaxItems {
		t.Errorf("cap: n=%d sent=%d err=%v", n, len(*sent), err)
	}

	// 401 on the outbox: an error with the status, no crash.
	docs[actor+"/outbox"] = map[string]any{"__status": 401}
	if _, err := readAPOutbox(context.Background(), cfg, db, nil, apSource{ID: 5, URL: actor}); err == nil || err.Error() != "GET "+actor+"/outbox: HTTP 401" {
		t.Errorf("401: %v", err)
	}
	// Actor gone.
	delete(docs, actor)
	if _, err := readAPOutbox(context.Background(), cfg, db, nil, apSource{ID: 5, URL: actor}); !errors.Is(err, errAPObjectGone) {
		t.Errorf("gone actor: %v", err)
	}
}

// The backfill reports its result to the API.
func TestBackfillReportsResult(t *testing.T) {
	db := initDB(":memory:")
	defer db.Close()
	actor := "https://mobilizon.example/@folk"
	got := make(chan apOutboxResult, 1)
	oldCall, oldDeref := apSocketCall, apDeref
	t.Cleanup(func() { apSocketCall, apDeref = oldCall, oldDeref })
	apDeref = func(_ context.Context, _ *http.Client, id string) (map[string]any, error) {
		return nil, errors.New("GET " + id + ": HTTP 403")
	}
	apSocketCall = func(_ string, req apSocketRequest, _ any) error {
		if req.Cmd == "ap-source-result" {
			got <- *req.APResult
		}
		return nil
	}
	backfillAPSource(&Config{Domain: "events.example"}, db, nil, apSource{ID: 8, URL: actor}, "test")
	select {
	case r := <-got:
		if r.Error == "" || r.Items != 0 {
			t.Errorf("result %+v", r)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no result reported")
	}
}
