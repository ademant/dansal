package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func stubReactionEvents(t *testing.T, ids ...int) {
	t.Helper()
	old := reactionEventExists
	t.Cleanup(func() { reactionEventExists = old })
	reactionEventExists = func(_ context.Context, _ *DansalClient, id int) bool {
		for _, x := range ids {
			if x == id {
				return true
			}
		}
		return false
	}
}

func TestEventReactions(t *testing.T) {
	db, actor := inboxTestDB(t)
	stubReactionEvents(t, 42)
	const alice, bob = "https://remote.example/users/alice", "https://other.example/users/bob"
	note := "https://example.com/events/42"
	counts := func() (int, int) { return eventReactionCounts(db, 42) }

	like := map[string]any{"type": "Like", "id": alice + "#likes/1", "actor": alice, "object": note}
	if c := runInbox(t, db, actor, like); c != http.StatusAccepted {
		t.Fatalf("Like: %d", c)
	}
	runInbox(t, db, actor, like) // repeat
	if b, l := counts(); b != 0 || l != 1 {
		t.Errorf("after Like twice: boosts %d likes %d", b, l)
	}
	// The Event object id counts for the same event; bob boosts it.
	runInbox(t, db, actor, map[string]any{"type": "Like", "id": bob + "#l", "actor": bob, "object": note + "/ap-event"})
	boost := map[string]any{"type": "Announce", "id": bob + "/statuses/9/activity", "actor": bob, "object": map[string]any{"id": note, "type": "Note"}}
	runInbox(t, db, actor, boost)
	if b, l := counts(); b != 1 || l != 2 {
		t.Errorf("boosts %d likes %d, want 1 2", b, l)
	}
	// Undo by id, and Undo with the embedded activity but no id.
	runInbox(t, db, actor, map[string]any{"type": "Undo", "actor": alice, "object": like})
	runInbox(t, db, actor, map[string]any{"type": "Undo", "actor": bob, "object": map[string]any{"type": "Announce", "actor": bob, "object": note}})
	if b, l := counts(); b != 0 || l != 1 {
		t.Errorf("after Undos: boosts %d likes %d, want 0 1", b, l)
	}
	// Someone else can't undo bob's like.
	runInbox(t, db, actor, map[string]any{"type": "Undo", "actor": alice, "object": bob + "#l"})
	if _, l := counts(); l != 1 {
		t.Error("foreign Undo removed a reaction")
	}
	// Unknown event, foreign object, our own relay: nothing stored.
	for _, raw := range []map[string]any{
		{"type": "Like", "id": "x1", "actor": alice, "object": "https://example.com/events/99"},
		{"type": "Like", "id": "x2", "actor": alice, "object": "https://elsewhere.example/notes/1"},
		{"type": "Announce", "id": "x3", "actor": "https://example.com/relay", "object": note},
	} {
		if c := runInbox(t, db, actor, raw); c != http.StatusAccepted {
			t.Errorf("%v: %d", raw["id"], c)
		}
	}
	if n := countRows(t, db, "SELECT COUNT(*) FROM event_reactions"); n != 1 {
		t.Errorf("%d rows, want 1", n)
	}
	// An actor deleting itself takes its reactions along.
	handleActorSelfDelete(db, bob)
	if _, l := counts(); l != 0 {
		t.Error("deleted actor's reaction kept")
	}
}

// An unsigned Like is refused like any other inbox activity.
func TestEventReactionUnsigned(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/inbox", strings.NewReader(`{"type":"Like","actor":"https://remote.example/users/a","object":"https://example.com/events/42"}`))
	rec := httptest.NewRecorder()
	if _, ok := readInboxActivity(rec, req); ok || rec.Code != http.StatusUnauthorized {
		t.Errorf("unsigned Like: ok=%v status=%d", ok, rec.Code)
	}
}

func TestEventReactionsOnPage(t *testing.T) {
	ev := Event{ID: 42, Title: "Bal"}
	body := renderEventPageForTest(t, ev, EventData{FediBoosts: 12, FediLikes: 30})
	if !strings.Contains(body, "🔁 Boosts 12 · ⭐ Favourites 30") {
		t.Error("counts missing")
	}
	if strings.Contains(body, "remote.example") {
		t.Error("actor in page")
	}
	if body := renderEventPageForTest(t, ev, EventData{}); strings.Contains(body, "evt-fedi-reactions") {
		t.Error("shown with zero counts")
	}
}
