package main

import (
	"bytes"
	"crypto/subtle"
	"github.com/ademant/dansal/internal/logging"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

var telegramClient = &http.Client{Timeout: 10 * time.Second}

// telegramNoSecretWarn throttles the "secret unset" warning to once per
// process so public POSTs to the endpoint can't grow the log unbounded.
var telegramNoSecretWarn sync.Once

// telegramWebhookProxyHandler forwards Telegram webhook calls to the dansal API
// on loopback, keeping port 8000 off the internet.
func telegramWebhookProxyHandler(cfg *Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// #1973: fail closed. An unset secret must not mean "accept anything" —
		// that would leave the webhook open to forged Telegram updates. The
		// compare is constant-time and case-sensitive (Telegram's secret_token
		// is case-sensitive; EqualFold both weakened it and leaked timing).
		if cfg.TelegramWebhookSecret == "" {
			telegramNoSecretWarn.Do(func() {
				logging.Warnf("telegram proxy: telegram_webhook_secret is unset — rejecting webhook (set it and pass secret_token to setWebhook)")
			})
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		got := r.Header.Get("X-Telegram-Bot-Api-Secret-Token")
		if subtle.ConstantTimeCompare([]byte(got), []byte(cfg.TelegramWebhookSecret)) != 1 {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}

		body, err := io.ReadAll(io.LimitReader(r.Body, maxInboundJSONBody))
		if err != nil {
			logging.Errorf("telegram proxy: read body: %v", err)
			w.WriteHeader(http.StatusOK)
			return
		}

		target := strings.TrimRight(cfg.DansalURL, "/") + "/telegram/webhook"
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, target, bytes.NewReader(body))
		if err != nil {
			logging.Errorf("telegram proxy: build request: %v", err)
			w.WriteHeader(http.StatusOK)
			return
		}
		req.Header.Set("Content-Type", r.Header.Get("Content-Type"))

		resp, err := telegramClient.Do(req)
		if err != nil {
			logging.Errorf("telegram proxy: forward: %v", err)
		} else {
			resp.Body.Close()
		}

		// Always return 200 so Telegram does not retry.
		w.WriteHeader(http.StatusOK)
	}
}
