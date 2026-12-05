package main

import (
	"crypto/subtle"
	"github.com/ademant/dansal/internal/logging"
	"net/http"
	"strings"
	"sync"
)

// certExtractCN parses the CN value from a DN string like "CN=alice,O=dansal"
func certExtractCN(dn string) string {
	for _, part := range strings.Split(dn, ",") {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(strings.ToUpper(part), "CN=") {
			return part[3:]
		}
	}
	return ""
}

var mtlsNoSecretWarn sync.Once

// certAuthMiddleware checks nginx-forwarded mTLS headers on /admin/ requests.
// If the cert is verified and the CN resolves to an admin user, a session is
// created transparently — the admin never sees the login page.
//
// SECURITY (#1971): these X-Client-* headers are client-forgeable — nginx
// forwards whatever the internet client sent unless it explicitly overwrites
// them. The middleware therefore trusts them only when ALL of these hold:
//   - cfg.MTLSAdmin is explicitly enabled (OFF by default), so an instance
//     that doesn't use mTLS can never be tricked into an auto-login;
//   - the request is under /admin/ (matching the documented scope);
//   - the request carries X-Dansal-Internal matching internal_shared_secret,
//     which only nginx can add on a genuinely verified-mTLS location — a
//     forging internet client cannot supply it. If the secret is unset we
//     fail closed (no auto-login) rather than trust the headers alone.
//
// With MTLSAdmin off (the default and the shipped config), forged X-Client-*
// headers are inert regardless of the nginx configuration.
func certAuthMiddleware(cfg *Config, client *DansalClient) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !cfg.MTLSAdmin {
				next.ServeHTTP(w, r)
				return
			}
			if !strings.HasPrefix(r.URL.Path, "/admin/") {
				next.ServeHTTP(w, r)
				return
			}
			if r.Header.Get("X-Client-Verified") != "SUCCESS" {
				next.ServeHTTP(w, r)
				return
			}
			// Fail closed when no shared secret is configured: without it we
			// cannot distinguish nginx-set headers from client-forged ones.
			if cfg.InternalSharedSecret == "" {
				mtlsNoSecretWarn.Do(func() {
					logging.Warnf("cert-auth: mtls_admin is enabled but internal_shared_secret is unset — refusing cert auto-login")
				})
				next.ServeHTTP(w, r)
				return
			}
			got := r.Header.Get("X-Dansal-Internal")
			if subtle.ConstantTimeCompare([]byte(got), []byte(cfg.InternalSharedSecret)) != 1 {
				logging.Warnf("cert-auth: X-Client-* present without a valid X-Dansal-Internal — ignoring (possible forged headers)")
				next.ServeHTTP(w, r)
				return
			}
			cn := certExtractCN(r.Header.Get("X-Client-DN"))
			if cn == "" {
				next.ServeHTTP(w, r)
				return
			}

			lr, err := client.CertLogin(r.Context(), cn)
			if err != nil {
				logging.Warnf("cert-auth: CertLogin for %q failed: %v", cn, err)
				next.ServeHTTP(w, r)
				return
			}

			su := &SessionUser{
				ID:          lr.User.ID,
				Email:       lr.User.Email,
				DisplayName: lr.User.DisplayName,
				Role:        lr.User.Role,
			}
			establishSession(w, lr)
			next.ServeHTTP(w, withSessionUser(r, su))
		})
	}
}
