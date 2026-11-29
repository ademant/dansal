package main

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"
)

// #1911: /api/v1/info reports the instance time zone, so the web front end
// can bucket dates in the same zone the API formats event times in.
func TestGetInfoReportsTimezone(t *testing.T) {
	setupDedupTestDB(t)
	la, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Skipf("no tzdata: %v", err)
	}
	oldTZ, oldCfg := instanceTimezone, config
	instanceTimezone = la
	config = &Config{Server: ServerConfig{DBPath: t.TempDir() + "/none.db", ImagesDir: t.TempDir()}}
	t.Cleanup(func() { instanceTimezone, config = oldTZ, oldCfg })

	w := httptest.NewRecorder()
	getInfo(w, httptest.NewRequest("GET", "/api/v1/info", nil))
	if w.Code != 200 {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	var info ServiceInfo
	if err := json.Unmarshal(w.Body.Bytes(), &info); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if info.Timezone != "America/Los_Angeles" {
		t.Errorf("timezone = %q, want America/Los_Angeles", info.Timezone)
	}
}
