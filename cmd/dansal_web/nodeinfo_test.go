package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// #2017: both NodeInfo documents satisfy their schema's structural rules
// (http://nodeinfo.diaspora.software/ns/schema/2.0 and 2.1): exactly the
// allowed top-level keys, all required ones present, 2.1-only software keys
// absent from 2.0, and the active-user counts passed through.

func nodeInfoJSON(t *testing.T, schema string, cfg *Config, info DansalInfo) map[string]any {
	t.Helper()
	b, err := json.Marshal(buildNodeInfo(cfg, schema, info))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func keysOf(m map[string]any) string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return strings.Join(ks, ",")
}

func TestNodeInfoSchemaShape(t *testing.T) {
	info := DansalInfo{TotalUsers: 11, ActiveUsersMonth: 3, ActiveUsersHalfyear: 7, PublishedEvents: 1112, BoardEntries: 1}
	for _, cfg := range []*Config{
		{Domain: "example.test"}, // nothing configured: metadata must still be there
		{Domain: "example.test", NodeInfoDescription: "Calendar", NodeInfoMaintainerName: "Ops", NodeInfoMaintainerEmail: "ops@example.test"},
	} {
		for _, schema := range []string{"2.0", "2.1"} {
			m := nodeInfoJSON(t, schema, cfg, info)
			if got := keysOf(m); got != "metadata,openRegistrations,protocols,services,software,usage,version" {
				t.Errorf("%s: top-level keys %s", schema, got)
			}
			if m["version"] != schema {
				t.Errorf("%s: version %v", schema, m["version"])
			}
			sw := m["software"].(map[string]any)
			want := "name,version"
			if schema == "2.1" {
				want = "homepage,name,repository,version"
			}
			if got := keysOf(sw); got != want {
				t.Errorf("%s: software keys %s, want %s", schema, got, want)
			}
			if !regexp.MustCompile(`^[a-z0-9-]+$`).MatchString(sw["name"].(string)) {
				t.Errorf("%s: software.name %q violates the schema pattern", schema, sw["name"])
			}
			svc, ok := m["services"].(map[string]any)
			if !ok || keysOf(svc) != "inbound,outbound" {
				t.Errorf("%s: services = %v", schema, m["services"])
			}
			for _, k := range []string{"inbound", "outbound"} {
				if _, isList := svc[k].([]any); !isList {
					t.Errorf("%s: services.%s is not a list (null?): %v", schema, k, svc[k])
				}
			}
			if _, ok := m["metadata"].(map[string]any); !ok {
				t.Errorf("%s: metadata = %v, want an object", schema, m["metadata"])
			}
			users := m["usage"].(map[string]any)["users"].(map[string]any)
			if users["total"] != 11.0 || users["activeMonth"] != 3.0 || users["activeHalfyear"] != 7.0 {
				t.Errorf("%s: usage.users = %v", schema, users)
			}
		}
	}
	// Configured description/maintainer reach both versions' metadata.
	for _, schema := range []string{"2.0", "2.1"} {
		md := nodeInfoJSON(t, schema, &Config{Domain: "example.test", NodeInfoDescription: "Calendar", NodeInfoMaintainerName: "Ops"}, info)["metadata"].(map[string]any)
		if md["nodeDescription"] != "Calendar" || md["maintainer"].(map[string]any)["name"] != "Ops" {
			t.Errorf("%s: metadata = %v", schema, md)
		}
	}
	// Zero active users are reported as 0, not omitted.
	users := nodeInfoJSON(t, "2.1", &Config{Domain: "example.test"}, DansalInfo{TotalUsers: 2})["usage"].(map[string]any)["users"].(map[string]any)
	if _, ok := users["activeMonth"]; !ok {
		t.Error("activeMonth omitted when 0")
	}
}

// The handler serves the counts from the API's service info.
func TestNodeInfoHandlerActiveUsers(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"total_users":11,"active_users_month":4,"active_users_halfyear":9,"published_events":5}`))
	}))
	defer api.Close()
	client := &DansalClient{BaseURL: api.URL, HTTP: api.Client()}
	rec := httptest.NewRecorder()
	nodeinfoHandler(&Config{Domain: "example.test"}, client, "2.1")(rec, httptest.NewRequest(http.MethodGet, "/nodeinfo/2.1", nil))
	if !strings.Contains(rec.Body.String(), `"activeMonth":4,"activeHalfyear":9`) {
		t.Errorf("body = %s", rec.Body)
	}
}
