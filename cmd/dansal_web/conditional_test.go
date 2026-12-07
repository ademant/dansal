package main

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"
)

// #2000: sw.js, the logo (and favicon/raw banner via dynamicSVGHandler) and
// the manifest carry a content ETag and answer a matching If-None-Match —
// also nginx's weak form after gzip — with 304, keeping Cache-Control.
func TestStaticAssetsAnswerConditionalGET(t *testing.T) {
	cases := []struct {
		name, path, cacheControl string
		h                        http.HandlerFunc
	}{
		{"sw.js", "/sw.js", "no-cache", swHandler()},
		{"logo", "/logo.avif", "public, max-age=3600", dynamicSVGHandler("", "logo", []byte("<svg xmlns='http://www.w3.org/2000/svg'/>"))},
		{"manifest", "/manifest.json", "public, max-age=86400", manifestHandler(&Config{Domain: "example.test", SiteName: "Example"})},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c.h(rec, httptest.NewRequest(http.MethodGet, c.path, nil))
			etag := rec.Header().Get("ETag")
			if rec.Code != http.StatusOK || etag == "" || rec.Body.Len() == 0 {
				t.Fatalf("first GET: status %d, ETag %q, %d bytes", rec.Code, etag, rec.Body.Len())
			}
			if got := rec.Header().Get("Cache-Control"); got != c.cacheControl {
				t.Errorf("Cache-Control = %q, want %q", got, c.cacheControl)
			}
			for _, inm := range []string{etag, "W/" + etag, `"other", ` + etag} {
				req := httptest.NewRequest(http.MethodGet, c.path, nil)
				req.Header.Set("If-None-Match", inm)
				rec2 := httptest.NewRecorder()
				c.h(rec2, req)
				if rec2.Code != http.StatusNotModified || rec2.Body.Len() != 0 {
					t.Errorf("If-None-Match %s: status %d, %d bytes; want 304, empty", inm, rec2.Code, rec2.Body.Len())
				}
				if got := rec2.Header().Get("Cache-Control"); got != c.cacheControl {
					t.Errorf("304 Cache-Control = %q, want %q", got, c.cacheControl)
				}
			}
			req := httptest.NewRequest(http.MethodGet, c.path, nil)
			req.Header.Set("If-None-Match", `"stale"`)
			rec3 := httptest.NewRecorder()
			c.h(rec3, req)
			if rec3.Code != http.StatusOK {
				t.Errorf("stale If-None-Match: status %d, want 200", rec3.Code)
			}
		})
	}
}

// /offline is rendered through base.html (per-request CSP nonce), so it must
// never get a validator — a 304 would break it (conditional.go, #1367).
func TestOfflinePageHasNoValidator(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE site_settings (key TEXT PRIMARY KEY, value TEXT)`)
	old := siteCfg
	defer func() { siteCfg = old }()
	siteCfg = newSiteSettingsCache(db)
	h := htmlCacheControlMiddleware(offlineHandler(&Config{Domain: "example.test"}, loadTemplates(), loadI18n("")))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/offline", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if rec.Header().Get("ETag") != "" || rec.Header().Get("Last-Modified") != "" {
		t.Errorf("/offline must not carry a validator: ETag %q, Last-Modified %q", rec.Header().Get("ETag"), rec.Header().Get("Last-Modified"))
	}
	if got := rec.Header().Get("Cache-Control"); got != "private, no-cache" {
		t.Errorf("/offline Cache-Control = %q, want private, no-cache", got)
	}
}

func TestHTMLCacheControlMiddleware(t *testing.T) {
	cases := []struct {
		name string
		h    http.HandlerFunc
		want string
	}{
		{"html page", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Write([]byte("<!DOCTYPE html><p>hi</p>"))
		}, "private, no-cache"},
		{"html with explicit status", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte("<!DOCTYPE html><p>nope</p>"))
		}, "private, no-cache"},
		{"sniffed html", func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte("<!DOCTYPE html><p>hi</p>"))
		}, "private, no-cache"},
		{"handler's own choice kept", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.Write([]byte("<!DOCTYPE html>"))
		}, "no-store"},
		{"json untouched", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{}`))
		}, ""},
		{"calendar untouched", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/calendar")
			w.Write([]byte("BEGIN:VCALENDAR"))
		}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			htmlCacheControlMiddleware(c.h).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
			if got := rec.Header().Get("Cache-Control"); got != c.want {
				t.Errorf("Cache-Control = %q, want %q", got, c.want)
			}
		})
	}
	// http.ResponseController must still reach the real writer.
	var ok bool
	htmlCacheControlMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ok = http.NewResponseController(w).Flush() == nil
	})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	if !ok {
		t.Error("ResponseController.Flush failed through the wrapper")
	}
}
