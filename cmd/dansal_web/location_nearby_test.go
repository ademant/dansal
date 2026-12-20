package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// #2238: CreateLocation sends allow_nearby only when set and reads the 409's
// reason, so the form can offer "save anyway" for a geohash conflict only.
func TestCreateLocationNearbyConflict(t *testing.T) {
	var sent []map[string]any
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		json.NewDecoder(r.Body).Decode(&b)
		sent = append(sent, b)
		if b["allow_nearby"] == true {
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode([]map[string]any{{"location": map[string]any{"id": 5}}})
			return
		}
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(map[string]any{"error": "location already exists", "existing_id": 3, "reason": "geohash"})
	}))
	defer api.Close()
	c := &DansalClient{BaseURL: api.URL, HTTP: api.Client()}

	_, err := c.CreateLocation(context.Background(), Location{Location: "Hall B"}, "tok")
	var ce *LocationConflictError
	if !errors.As(err, &ce) || ce.ExistingID != 3 || ce.Reason != "geohash" {
		t.Fatalf("err = %v, want geohash conflict with existing 3", err)
	}
	if _, ok := sent[0]["allow_nearby"]; ok {
		t.Errorf("allow_nearby sent without being set: %v", sent[0])
	}
	loc, err := c.CreateLocation(context.Background(), Location{Location: "Hall B", AllowNearby: true}, "tok")
	if err != nil || loc.ID != 5 {
		t.Fatalf("with allow_nearby: %v %v", loc, err)
	}
	if body := locationPatchBody(Location{AllowNearby: true}); !json.Valid(body) || !containsKey(body, "allow_nearby") {
		t.Errorf("patch body lacks allow_nearby: %s", body)
	}
}

func containsKey(body []byte, k string) bool {
	var m map[string]any
	json.Unmarshal(body, &m)
	_, ok := m[k]
	return ok
}
