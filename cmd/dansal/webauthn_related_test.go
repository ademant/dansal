package main

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

// #2333: a second domain becomes an extra WebAuthn origin only when
// dansal-web (internal caller) names it; the RP ID stays the main domain.
func TestWebAuthnRelatedOrigins(t *testing.T) {
	old, oldWA := conf(), wauthn
	defer func() {
		setConf(old)
		wauthn = oldWA
	}()
	setConf(&Config{Server: ServerConfig{BaseURL: "https://balfolk.jetzt/", InternalSharedSecret: "s3cr3t"}})
	initWebAuthn()
	if wauthn == nil {
		t.Fatal("webauthn not initialised")
	}
	req := func(base string, internal bool) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/auth/webauthn/login/begin", nil)
		r.Header.Set("X-Base-URL", base)
		if internal {
			r.RemoteAddr = "127.0.0.1:5555"
			r.Header.Set("X-Dansal-Internal", "s3cr3t")
		}
		return r
	}
	w := waFor(req("https://balfolk.today", true))
	if w == wauthn || w.Config.RPID != "balfolk.jetzt" || !slices.Equal(w.Config.RPOrigins, []string{"https://balfolk.jetzt", "https://balfolk.today"}) {
		t.Errorf("related origin RP = %+v %v", w.Config.RPID, w.Config.RPOrigins)
	}
	if waFor(req("https://BALFOLK.today/", true)) != w {
		t.Error("same origin must reuse the cached relying party")
	}
	for name, r := range map[string]*http.Request{
		"external caller": req("https://evil.example", false),
		"main origin":     req("https://balfolk.jetzt", true),
		"no header":       req("", true),
		"other scheme":    req("http://balfolk.today", true),
		"with path":       req("https://balfolk.today/x", true),
		"user info":       req("https://a@balfolk.today", true),
	} {
		if waFor(r) != wauthn {
			t.Errorf("%s: got an extra origin", name)
		}
	}
	if !slices.Equal(wauthn.Config.RPOrigins, []string{"https://balfolk.jetzt"}) {
		t.Errorf("main RP origins changed: %v", wauthn.Config.RPOrigins)
	}
}
