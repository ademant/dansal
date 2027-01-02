package main

import (
	"errors"
	"net/http"
	"testing"
	"time"
)

// #2418: the pure parts split out of createContactPost.
func TestNormalizeAndValidateBoardPost(t *testing.T) {
	lat := 50.0
	req := ContactPostCreateRequest{Type: " lost_item ", City: "Kassel", Lat: &lat, Persons: 4, Nickname: " A ", Telegram: " @anna "}
	normalizeBoardPost(&req)
	if req.Type != "lost_item" || req.City != "" || req.Lat != nil || req.Persons != 1 || req.Nickname != "A" || req.Telegram != "anna" {
		t.Fatalf("lost_item not normalised: %+v", req)
	}
	ride := ContactPostCreateRequest{Type: "ride_offer", City: " Kassel ", Lat: &lat, Persons: 0}
	normalizeBoardPost(&ride)
	if ride.City != "Kassel" || ride.Lat == nil || ride.Persons != 1 {
		t.Fatalf("ride_offer lost its place: %+v", ride)
	}

	for _, c := range []struct {
		name          string
		req           ContactPostCreateRequest
		field, status string
	}{
		{"ok", ContactPostCreateRequest{Type: "ride_offer", City: "Kassel"}, "", ""},
		{"no type", ContactPostCreateRequest{}, "type", ""},
		{"bad type", ContactPostCreateRequest{Type: "party"}, "", "400"},
		{"ride without city", ContactPostCreateRequest{Type: "ride_request"}, "city", ""},
		{"ticket needs no city", ContactPostCreateRequest{Type: "ticket_offer"}, "", ""},
		{"link", ContactPostCreateRequest{Type: "ticket_offer", Message: "see https://x.example"}, "", "400"},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := validateBoardPost(&c.req)
			var fe *fieldError
			var hr *httpRefusal
			switch {
			case c.field == "" && c.status == "":
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
			case c.field != "":
				if !errors.As(err, &fe) || fe.Field != c.field {
					t.Fatalf("got %v, want field %s", err, c.field)
				}
			default:
				if !errors.As(err, &hr) || hr.Status != http.StatusBadRequest {
					t.Fatalf("got %v, want 400", err)
				}
			}
		})
	}
}

// #2418: validateSuggestion refuses with the statuses suggestHandler used.
func TestValidateSuggestion(t *testing.T) {
	future := time.Now().Add(72 * time.Hour).Format("2006-01-02T15:04:05")
	status := func(err error) int {
		var hr *httpRefusal
		if errors.As(err, &hr) {
			return hr.Status
		}
		var fe *fieldError
		if errors.As(err, &fe) {
			return http.StatusBadRequest
		}
		return 0
	}
	for _, c := range []struct {
		name                  string
		req                   SuggestRequest
		needEmail, checkEmail bool
		want                  int
	}{
		{"ok", SuggestRequest{Title: "Bal", StartTime: future}, false, false, 0},
		{"no title", SuggestRequest{StartTime: future}, false, false, 400},
		{"no date", SuggestRequest{Title: "Bal"}, false, false, 400},
		{"email needed", SuggestRequest{Title: "Bal", StartTime: future}, true, false, 400},
		{"bad email", SuggestRequest{Title: "Bal", StartTime: future, Email: "nope"}, true, true, 400},
		{"link in title", SuggestRequest{Title: "Bal https://x.example", StartTime: future}, false, false, 400},
		{"past date", SuggestRequest{Title: "Bal", StartTime: "2001-01-01T20:00:00"}, false, false, 400},
	} {
		t.Run(c.name, func(t *testing.T) {
			spans, err := validateSuggestion(&c.req, c.needEmail, c.checkEmail)
			if got := status(err); got != c.want {
				t.Fatalf("status %d (%v), want %d", got, err, c.want)
			}
			if c.want == 0 && len(spans) != 1 {
				t.Fatalf("spans %v", spans)
			}
		})
	}

	// Text is sanitised after the link check, and type tags derived.
	req := SuggestRequest{Title: "Bal &amp; <b>Folk</b>", StartTime: future, Tags: []string{"bal-folk"}}
	if _, err := validateSuggestion(&req, false, false); err != nil {
		t.Fatal(err)
	}
	if req.Title != "Bal & Folk" || !req.HasBall {
		t.Fatalf("not normalised: title %q has_ball %v", req.Title, req.HasBall)
	}
}
