package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// #2010: the site-config page shows the relay mode and the organizations
// that opted out, as reported by dansal-web.
func TestSiteConfigRelayStatus(t *testing.T) {
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/relay/status" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`{"mode":"broadcast","configured":false,"opted_out_orgs":["Folk A","Folk B"]}`))
	}))
	defer web.Close()
	st := fetchRelayStatus(context.Background(), &Config{WebURL: web.URL})
	if st == nil || st.Mode != "broadcast" || len(st.OptedOutOrgs) != 2 {
		t.Fatalf("status = %+v", st)
	}

	render := func(st *relayStatus) string {
		req := httptest.NewRequest(http.MethodGet, "/site-config", nil)
		rec := httptest.NewRecorder()
		renderTemplate(rec, loadTemplates().siteConfig, tmplData(req, &Config{}, "Site configuration", siteConfigData{Relay: st}))
		return rec.Body.String()
	}
	body := render(st)
	for _, want := range []string{"<strong>Broadcast</strong>", "derived from <code>show_federated_events</code>", "Opted out: Folk A, Folk B."} {
		if !strings.Contains(body, want) {
			t.Errorf("page misses %q", want)
		}
	}
	if body := render(nil); !strings.Contains(body, "Could not ask dansal-web for the relay status") {
		t.Error("page lacks the unreachable notice")
	}
}
