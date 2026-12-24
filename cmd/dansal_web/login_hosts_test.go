package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// #2334: one list of sign-in domains — main first, ui_variants without
// "page" ones; a page host in ui_variant_oidc_providers is a config error.
func TestLoginHosts(t *testing.T) {
	cfg := &Config{Domain: "Balfolk.jetzt", UIVariants: map[string]string{"balfolk.today": "v2", "dev2.balfolk.jetzt": "v1", "balfolk.page": "page"}}
	if err := cfg.validateUIVariants(); err != nil {
		t.Fatal(err)
	}
	if got := cfg.loginHosts(); !slices.Equal(got, []string{"balfolk.jetzt", "balfolk.today", "dev2.balfolk.jetzt"}) {
		t.Errorf("loginHosts = %v", got)
	}
	if got := cfg.loginBaseURLs(); got[0] != strings.TrimRight(cfg.publicBaseURL(), "/") || got[1] != "https://balfolk.today" || len(got) != 3 {
		t.Errorf("loginBaseURLs = %v", got)
	}
	bad := &Config{Domain: "balfolk.jetzt", UIVariants: map[string]string{"balfolk.page": "page"}, UIVariantOIDCProviders: map[string][]int{"balfolk.page": {1}}}
	if err := bad.validateUIVariants(); err == nil || !strings.Contains(err.Error(), "no login") {
		t.Errorf("page host in ui_variant_oidc_providers: err = %v", err)
	}
}

// The provider create call carries the sign-in domains for Mastodon.
func TestCreateOIDCProviderSendsLoginBaseURLs(t *testing.T) {
	var got []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			LoginBaseURLs []string `json:"login_base_urls"`
		}
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &body)
		got = body.LoginBaseURLs
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"id":3}`)
	}))
	defer api.Close()
	client := &DansalClient{BaseURL: api.URL, HTTP: api.Client()}
	want := []string{"https://balfolk.jetzt", "https://balfolk.today"}
	if _, err := client.CreateOIDCProvider(t.Context(), nil, "mastodon", "https://m.example", "", "", "M", want, "tok"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		t.Errorf("login_base_urls = %v, want %v", got, want)
	}
}
