package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// #1973: the webhook secret must be checked constant-time, case-sensitively,
// and fail closed when unset.
func TestTelegramWebhookProxy_SecretCheck(t *testing.T) {
	var forwarded atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer api.Close()

	call := func(cfg *Config, secretHeader string) (status int, didForward bool) {
		forwarded.Store(false)
		h := telegramWebhookProxyHandler(cfg)
		r := httptest.NewRequest(http.MethodPost, "/telegram/webhook", strings.NewReader(`{}`))
		if secretHeader != "" {
			r.Header.Set("X-Telegram-Bot-Api-Secret-Token", secretHeader)
		}
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Result().StatusCode, forwarded.Load()
	}

	t.Run("unset secret fails closed", func(t *testing.T) {
		cfg := &Config{DansalURL: api.URL}
		status, fwd := call(cfg, "whatever")
		if status != http.StatusForbidden || fwd {
			t.Fatalf("unset secret must reject (status=%d forwarded=%v)", status, fwd)
		}
	})

	t.Run("wrong case rejected", func(t *testing.T) {
		cfg := &Config{DansalURL: api.URL, TelegramWebhookSecret: "AbCdEf"}
		status, fwd := call(cfg, "abcdef")
		if status != http.StatusForbidden || fwd {
			t.Fatalf("case-different secret must reject (status=%d forwarded=%v)", status, fwd)
		}
	})

	t.Run("missing header rejected", func(t *testing.T) {
		cfg := &Config{DansalURL: api.URL, TelegramWebhookSecret: "AbCdEf"}
		status, fwd := call(cfg, "")
		if status != http.StatusForbidden || fwd {
			t.Fatalf("missing header must reject (status=%d forwarded=%v)", status, fwd)
		}
	})

	t.Run("exact secret forwards", func(t *testing.T) {
		cfg := &Config{DansalURL: api.URL, TelegramWebhookSecret: "AbCdEf"}
		status, fwd := call(cfg, "AbCdEf")
		if status != http.StatusOK || !fwd {
			t.Fatalf("exact secret must forward (status=%d forwarded=%v)", status, fwd)
		}
	})
}
