package main

import (
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// #2245, #2246, #2249: software.homepage defaults to the software's
// repository, the version loses its "v", metadata.nodeName is the site name.
func TestNodeInfoHomepageVersionName(t *testing.T) {
	old := Version
	Version = "v1.8.9"
	t.Cleanup(func() { Version = old })

	cfg := &Config{Domain: "example.test", SiteName: "Balfolk Kalender"}
	m := nodeInfoJSON(t, "2.1", cfg, DansalInfo{})
	sw := m["software"].(map[string]any)
	if sw["homepage"] != "https://github.com/ademant/dansal" {
		t.Errorf("homepage = %v, want the repository", sw["homepage"])
	}
	if sw["version"] != "1.8.9" {
		t.Errorf("version = %v, want 1.8.9", sw["version"])
	}
	for _, schema := range []string{"2.0", "2.1"} {
		md := nodeInfoJSON(t, schema, cfg, DansalInfo{})["metadata"].(map[string]any)
		if md["nodeName"] != "Balfolk Kalender" {
			t.Errorf("%s: nodeName = %v", schema, md["nodeName"])
		}
	}
	// An explicit nodeinfo_homepage still wins; no site name → no nodeName.
	cfg = &Config{Domain: "example.test", NodeInfoHomepage: "https://dansal.example"}
	m = nodeInfoJSON(t, "2.1", cfg, DansalInfo{})
	if hp := m["software"].(map[string]any)["homepage"]; hp != "https://dansal.example" {
		t.Errorf("override homepage = %v", hp)
	}
	if _, ok := m["metadata"].(map[string]any)["nodeName"]; ok {
		t.Error("nodeName set without a site name")
	}
	if got := nodeinfoVersion("v1.8.8-56-gd1d24073"); got != "1.8.8-56-gd1d24073" {
		t.Errorf("untagged version = %q", got)
	}
}

// #2248, #2250: NodeInfo and WebFinger answers (errors included) carry
// Access-Control-Allow-Origin; NodeInfo is cacheable.
func TestDiscoveryCORSAndCache(t *testing.T) {
	cfg := &Config{Domain: "example.test", RelayActorName: "relay"}
	rec := httptest.NewRecorder()
	nodeinfoIndexHandler(cfg)(rec, httptest.NewRequest(http.MethodGet, "/.well-known/nodeinfo", nil))
	if rec.Header().Get("Access-Control-Allow-Origin") != "*" || rec.Header().Get("Cache-Control") != "public, max-age=1800" {
		t.Errorf("nodeinfo index headers = %v", rec.Header())
	}

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{}`)) }))
	defer api.Close()
	client := &DansalClient{BaseURL: api.URL, HTTP: api.Client()}
	rec = httptest.NewRecorder()
	nodeinfoHandler(cfg, client, "2.1")(rec, httptest.NewRequest(http.MethodGet, "/nodeinfo/2.1", nil))
	if rec.Header().Get("Access-Control-Allow-Origin") != "*" || rec.Header().Get("Cache-Control") != "public, max-age=1800" {
		t.Errorf("nodeinfo headers = %v", rec.Header())
	}

	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, target := range []string{"/.well-known/webfinger", "/.well-known/webfinger?resource=acct:x@other.test"} {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Origin", "https://client.example")
		rec = httptest.NewRecorder()
		webfingerHandler(cfg, db, client)(rec, req)
		if rec.Code < 400 {
			t.Fatalf("%s: status %d, want an error", target, rec.Code)
		}
		if rec.Header().Get("Access-Control-Allow-Origin") != "*" {
			t.Errorf("%s: no Access-Control-Allow-Origin on the error", target)
		}
	}
}

// #2251: negotiated routes say Vary: Accept, once.
func TestNegotiateAPVary(t *testing.T) {
	for _, accept := range []string{"application/activity+json", "text/html"} {
		rec := httptest.NewRecorder()
		rec.Header().Add("Vary", "Accept-Encoding")
		req := httptest.NewRequest(http.MethodGet, "/org/x", nil)
		req.Header.Set("Accept", accept)
		ap := negotiateAP(rec, req)
		negotiateAP(rec, req) // a second call must not duplicate it
		if ap != (accept != "text/html") {
			t.Errorf("%s: negotiateAP = %v", accept, ap)
		}
		if got := strings.Join(rec.Header().Values("Vary"), ","); got != "Accept-Encoding,Accept" {
			t.Errorf("%s: Vary = %q", accept, got)
		}
	}
}

// #2259: a 401 names the signature scheme; GET on an inbox is 405.
func TestAuthorizedFetch401AndInbox405(t *testing.T) {
	rec := httptest.NewRecorder()
	writeAuthorizedFetchRequired(rec, httptest.NewRequest(http.MethodGet, "/org/x/outbox", nil), &Config{Domain: "example.test"}, errors.New("missing Signature header"))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status %d", rec.Code)
	}
	if wa := rec.Header().Get("WWW-Authenticate"); !strings.HasPrefix(wa, `Signature realm="example.test"`) {
		t.Errorf("WWW-Authenticate = %q", wa)
	}
	if !strings.Contains(rec.Body.String(), "authorized fetch required: missing Signature header") {
		t.Errorf("body = %s", rec.Body)
	}

	rec = httptest.NewRecorder()
	inboxMethodNotAllowed(rec, httptest.NewRequest(http.MethodGet, "/inbox", nil))
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "POST" {
		t.Errorf("inbox GET: %d Allow=%q", rec.Code, rec.Header().Get("Allow"))
	}
}

// #2255: the org actor's banner (and the icon when there is no avatar)
// points at the JPEG variant and says image/jpeg; an avatar stays as is.
func TestOrgActorImagesJPEG(t *testing.T) {
	cfg := &Config{Domain: "example.test"}
	rec := &ActorRecord{OrgSlug: "folkclub"}
	a := actorFromOrg(cfg, Organization{ID: 1, Name: "Folkclub", ImageURL: "/api/v1/org-images/1", ImageMediaType: "image/avif"}, rec)
	want := "https://example.test/api/v1/org-images/1?format=jpeg"
	if a.Image == nil || a.Image.URL != want || a.Image.MediaType != "image/jpeg" {
		t.Errorf("image = %+v", a.Image)
	}
	if a.Icon == nil || a.Icon.URL != want || a.Icon.MediaType != "image/jpeg" {
		t.Errorf("icon (banner fallback) = %+v", a.Icon)
	}
	a = actorFromOrg(cfg, Organization{ID: 2, Name: "B", AvatarURL: "/api/v1/org-avatars/2", ImageURL: "/api/v1/org-images/2?v=3"}, rec)
	if a.Icon.URL != "https://example.test/api/v1/org-avatars/2" || a.Image.URL != "https://example.test/api/v1/org-images/2?v=3&format=jpeg" {
		t.Errorf("icon = %+v image = %+v", a.Icon, a.Image)
	}
	a = actorFromOrg(cfg, Organization{ID: 3, Name: "C"}, rec)
	if a.Icon != nil || a.Image != nil {
		t.Errorf("no images: icon=%+v image=%+v", a.Icon, a.Image)
	}
}
