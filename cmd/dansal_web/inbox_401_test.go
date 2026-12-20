package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// #2259/#2260: an inbox 401 names the signature challenge, in the app and in
// nginx's pre-filter for unsigned shared-inbox POSTs.
func TestInbox401Challenge(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "https://example.com/inbox", strings.NewReader(`{"type":"Follow","actor":"https://remote.example/users/a","object":"https://example.com/org/relay"}`))
	rec := httptest.NewRecorder()
	if _, ok := readInboxActivity(rec, req); ok || rec.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned POST: ok=%v status=%d", ok, rec.Code)
	}
	if wa := rec.Header().Get("WWW-Authenticate"); wa != `Signature realm="example.com", headers="(request-target) host date digest"` {
		t.Errorf("WWW-Authenticate = %q", wa)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
}

// The shipped nginx config answers unsigned shared-inbox POSTs with the
// app's JSON error shape, not nginx's HTML page, in every server block.
func TestNginxInboxRejectIsJSON(t *testing.T) {
	b, err := os.ReadFile("../../deploy/nginx/dansal.conf")
	if err != nil {
		t.Skip("nginx config not found:", err)
	}
	conf := string(b)
	blocks := strings.Split(conf, "location = /inbox {")[1:]
	if len(blocks) == 0 {
		t.Fatal("no location = /inbox block")
	}
	for i, blk := range blocks {
		blk = blk[:strings.Index(blk, "proxy_pass")]
		if strings.Contains(blk, "return 401;") {
			t.Errorf("block %d: bare `return 401;` sends nginx's HTML page", i)
		}
		for _, want := range []string{"default_type application/json;", "add_header WWW-Authenticate", `"error_id":"$request_id"`} {
			if !strings.Contains(blk, want) {
				t.Errorf("block %d: missing %s", i, want)
			}
		}
	}
}
