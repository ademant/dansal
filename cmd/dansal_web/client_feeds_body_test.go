package main

import (
	"encoding/json"
	"reflect"
	"testing"
)

// #2419: NewFetchSource sends the body the 13-parameter CreateFetchSource
// built by hand — optional fields only when set, template mode/data only
// with a template, the robots reason only with the ack.
func TestNewFetchSourceBody(t *testing.T) {
	org, tpl := 4, 9
	for _, c := range []struct {
		name string
		src  NewFetchSource
		want map[string]any
	}{
		{"minimal", NewFetchSource{URL: "https://x.example/f.ics", Type: "ical", Tags: []string{"bal-folk"}},
			map[string]any{"url": "https://x.example/f.ics", "type": "ical", "tags": []any{"bal-folk"}}},
		{"nil tags stay null", NewFetchSource{URL: "u", Type: "ical"},
			map[string]any{"url": "u", "type": "ical", "tags": nil}},
		{"all", NewFetchSource{URL: "u", Type: "kufer", OrganizationID: &org, PublishMode: "review",
			MissingAction: "cancel", SitemapPath: "/s.xml", FetchIntervalHours: 6, KuferConfig: "{}",
			RobotsAck: true, RobotsAckReason: "admin", TemplateID: &tpl, TemplateMode: "fill", TemplateData: "{}"},
			map[string]any{"url": "u", "type": "kufer", "tags": nil, "organization_id": 4.0, "publish_mode": "review",
				"missing_action": "cancel", "sitemap_path": "/s.xml", "fetch_interval_hours": 6.0, "kufer_config": "{}",
				"robots_ack": true, "robots_ack_reason": "admin", "template_id": 9.0, "template_mode": "fill", "template_data": "{}"}},
		{"template with empty mode", NewFetchSource{URL: "u", Type: "ical", TemplateID: &tpl},
			map[string]any{"url": "u", "type": "ical", "tags": nil, "template_id": 9.0, "template_mode": "", "template_data": ""}},
		{"reason without ack is dropped", NewFetchSource{URL: "u", Type: "ical", RobotsAckReason: "x", TemplateMode: "fill"},
			map[string]any{"url": "u", "type": "ical", "tags": nil}},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, err := json.Marshal(c.src)
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]any
			if err := json.Unmarshal(b, &got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("body\n got %v\nwant %v", got, c.want)
			}
		})
	}
}
