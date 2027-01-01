package main

import (
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// accountLimiter is an in-memory per-account rate limiter keyed by user ID.
// It tracks requests within a fixed sliding window and rejects once the limit
// is reached. Unlike the IP-based RateLimitMiddleware, this applies per
// authenticated account regardless of source IP — so a compromised account
// calling the API directly is capped the same as one using the web UI.
type accountLimiter struct {
	mu      sync.Mutex
	counts  map[int]int
	windows map[int]time.Time
	limit   int
	period  time.Duration
}

func newAccountLimiter(limit int, period time.Duration) *accountLimiter {
	return &accountLimiter{
		counts:  make(map[int]int),
		windows: make(map[int]time.Time),
		limit:   limit,
		period:  period,
	}
}

func (l *accountLimiter) Allow(userID int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if t, ok := l.windows[userID]; !ok || now.Sub(t) > l.period {
		l.counts[userID] = 1
		l.windows[userID] = now
		return true
	}
	l.counts[userID]++
	return l.counts[userID] <= l.limit
}

// RetryAfter returns the seconds until this account's current window resets,
// i.e. until Allow would succeed again (#1969). Falls back to the whole
// period when no window is open yet.
func (l *accountLimiter) RetryAfter(userID int) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	t, ok := l.windows[userID]
	if !ok {
		return int(l.period.Seconds())
	}
	wait := l.period - time.Since(t)
	secs := int(wait.Seconds())
	if time.Duration(secs)*time.Second < wait {
		secs++
	}
	if secs < 1 {
		secs = 1
	}
	return secs
}

// createUpdateLimiter caps authenticated create/update mutations per account
// per minute. Bulk import and fetch-source paths are excluded — they have
// separate, already-reviewed flows. The 30 default here only covers tests
// and any other path that never calls main(): real startup and config
// reload both immediately overwrite it from config.Server
// .AccountMutationRateLimit (applyDefaults fills in 30 when that's unset
// too), the same way rateLimiter/loginRateLimiter are rebuilt from their own
// config values in main() and reloadConfig() — so a dev/test instance can
// raise this independently of prod without a code change.
var createUpdateLimiter atomic.Pointer[accountLimiter]

func init() { createUpdateLimiter.Store(newAccountLimiter(30, time.Minute)) }

// accountMutationLimit rejects create/update requests once the per-account
// mutation ceiling is reached. Applied on top of auth() for individual-item
// create and update endpoints.
func accountMutationLimit(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		callerID, _ := callerFromRequest(r)
		limiter := createUpdateLimiter.Load()
		if callerID > 0 && !limiter.Allow(callerID) {
			writeRateLimited(w, limiter.RetryAfter(callerID), "Rate limit exceeded for this account. Please slow down.")
			return
		}
		next(w, r)
	}
}
