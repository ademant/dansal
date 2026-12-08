package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestPlaceAmenityJSON covers #2027's JSON-LD amenityFeature: only set
// attributes (yes or no) appear, unset ones are left out, the building note
// comes before the room's own, the free text is escaped for a <script>
// element, and a location with nothing gives "".
func TestPlaceAmenityJSON(t *testing.T) {
	if got := placeAmenityJSON(Location{}); got != "" {
		t.Fatalf("empty location: got %q, want empty", got)
	}

	loc := Location{
		Attributes:              map[string]bool{"wheelchair": true, "smoke_free": false},
		ParentAccessibilityNote: "Side door </script>",
		AccessibilityNote:       "Stairs to the gallery",
	}
	raw := string(placeAmenityJSON(loc))
	if strings.Contains(raw, "</script>") {
		t.Fatalf("free text not escaped for <script>: %s", raw)
	}
	var feats []struct {
		Type  string `json:"@type"`
		Name  string `json:"name"`
		Value any    `json:"value"`
	}
	if err := json.Unmarshal([]byte(raw), &feats); err != nil {
		t.Fatalf("invalid JSON %s: %v", raw, err)
	}
	if len(feats) != 3 {
		t.Fatalf("got %d features, want 3 (wheelchair, smoke-free, notes): %s", len(feats), raw)
	}
	want := []struct {
		name  string
		value any
	}{
		{"Wheelchair accessible", true},
		{"Smoke-free", false},
		{"Accessibility notes", "Side door </script>\n\nStairs to the gallery"},
	}
	for i, w := range want {
		if feats[i].Type != "LocationFeatureSpecification" || feats[i].Name != w.name || feats[i].Value != w.value {
			t.Errorf("feature %d = %+v, want %s=%v", i, feats[i], w.name, w.value)
		}
	}
	for _, k := range locAttrKeys {
		if placeAmenityNames[k] == "" {
			t.Errorf("attribute %q has no schema.org name", k)
		}
	}
}
