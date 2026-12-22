package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// #1972 regression: client methods that forward X-Base-URL must also send
// X-Dansal-Internal, otherwise the API's isInternalCaller gate ignores
// X-Base-URL and emailed token links fall back to the request Host.
func TestClientSendsInternalHeaderWithBaseURL(t *testing.T) {
	cases := []struct {
		name     string
		okStatus int
		call     func(c *DansalClient) error
	}{
		{
			name:     "SubmitFetchSuggestion",
			okStatus: http.StatusAccepted,
			call: func(c *DansalClient) error {
				return c.SubmitFetchSuggestion(t.Context(), FetchSuggestionReq{Email: "a@b.c", FeedURL: "https://x/f.ics"}, "https://web.example")
			},
		},
		{
			name:     "CreateBooking",
			okStatus: http.StatusCreated,
			call: func(c *DansalClient) error {
				return c.CreateBooking(t.Context(), 1, map[string]any{"name": "x"}, "https://web.example")
			},
		},
		{
			name:     "ContactPoster",
			okStatus: http.StatusNoContent,
			call: func(c *DansalClient) error {
				_, err := c.ContactPoster(t.Context(), 1, "a@b.c", "", "hi", "https://web.example", "")
				return err
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotSecret string
			var gotBaseURL string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotSecret = r.Header.Get("X-Dansal-Internal")
				gotBaseURL = r.Header.Get("X-Base-URL")
				w.WriteHeader(tc.okStatus)
			}))
			defer srv.Close()
			c := &DansalClient{BaseURL: srv.URL, HTTP: srv.Client(), InternalSecret: "s3cr3t"}
			if err := tc.call(c); err != nil {
				t.Fatalf("call: %v", err)
			}
			if gotBaseURL != "https://web.example" {
				t.Fatalf("X-Base-URL not forwarded: %q", gotBaseURL)
			}
			if gotSecret != "s3cr3t" {
				t.Fatalf("X-Dansal-Internal not sent — API would ignore X-Base-URL (#1972)")
			}
		})
	}
}

// #2300: the API honours a body base_url only from an internal caller, so
// the clients that send one must carry X-Dansal-Internal.
func TestClientSendsInternalHeaderWithBodyBaseURL(t *testing.T) {
	cases := []struct {
		name     string
		okStatus int
		call     func(c *DansalClient) error
	}{
		{"RequestMagicLogin", http.StatusNoContent, func(c *DansalClient) error {
			return c.RequestMagicLogin(t.Context(), "a@b.c", "email", "https://web.example")
		}},
		{"RequestBoardSessionRenew", http.StatusOK, func(c *DansalClient) error {
			return c.RequestBoardSessionRenew(t.Context(), "a@b.c", "https://web.example")
		}},
		{"SendEmailVerification", http.StatusNoContent, func(c *DansalClient) error {
			return c.SendEmailVerification(t.Context(), 1, "https://web.example", "tok")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotSecret string
			var body map[string]string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotSecret = r.Header.Get("X-Dansal-Internal")
				json.NewDecoder(r.Body).Decode(&body)
				w.WriteHeader(tc.okStatus)
			}))
			defer srv.Close()
			c := &DansalClient{BaseURL: srv.URL, HTTP: srv.Client(), InternalSecret: "s3cr3t"}
			if err := tc.call(c); err != nil {
				t.Fatalf("call: %v", err)
			}
			if body["base_url"] != "https://web.example" {
				t.Fatalf("base_url not sent: %v", body)
			}
			if gotSecret != "s3cr3t" {
				t.Fatal("X-Dansal-Internal not sent — the API would ignore base_url (#2300)")
			}
		})
	}
}
