package main

import (
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

var rateLimiter liveLimiter

var loginRateLimiter liveLimiter

// passkeyBeginLimiter caps passkey logins begun without an identifier per
// client IP (#2384). They reveal nothing about accounts, and several people
// can share an address, so the limit is passkeyBeginFactor times the login one.
var passkeyBeginLimiter liveLimiter

const passkeyBeginFactor = 6

var connLimiter atomic.Pointer[ConnLimiter]

type ConnLimiter struct {
	mu     sync.Mutex
	active map[string]int
	limit  int
}

func NewConnLimiter(limit int) *ConnLimiter {
	return &ConnLimiter{active: make(map[string]int), limit: limit}
}

func (cl *ConnLimiter) acquire(ip string) bool {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	if cl.active[ip] >= cl.limit {
		return false
	}
	cl.active[ip]++
	return true
}

func (cl *ConnLimiter) release(ip string) {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	cl.active[ip]--
	if cl.active[ip] <= 0 {
		delete(cl.active, ip)
	}
}

func ConnLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isInternalCaller(r) {
			next.ServeHTTP(w, r)
			return
		}
		ip := getClientIP(r)
		// One instance for both calls: a reload in between replaces the limiter.
		limiter := connLimiter.Load()
		if !limiter.acquire(ip) {
			// Concurrency cap, not a time window — suggest a brief retry (#1969).
			writeRateLimited(w, 1, "Too many concurrent connections")
			return
		}
		defer limiter.release(ip)
		next.ServeHTTP(w, r)
	})
}

type RateLimiter struct {
	mu       sync.Mutex
	requests map[string][]time.Time
	limit    int
	window   time.Duration
	stop     chan struct{}
	stopOnce sync.Once
}

func NewRateLimiter(limit int, window time.Duration) *RateLimiter {
	rl := &RateLimiter{
		requests: make(map[string][]time.Time),
		limit:    limit,
		window:   window,
		stop:     make(chan struct{}),
	}
	go rl.sweepLoop()
	return rl
}

// Stop ends the sweep goroutine. A request still holding the limiter may go on
// using it.
func (rl *RateLimiter) Stop() { rl.stopOnce.Do(func() { close(rl.stop) }) }

func (rl *RateLimiter) Allow(ip string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	now := time.Now()
	valid := rl.prune(rl.requests[ip], now)
	if len(valid) >= rl.limit {
		return false
	}
	rl.requests[ip] = append(valid, now)
	return true
}

// RetryAfter returns the seconds until this IP's oldest in-window request
// ages out, i.e. how long until Allow would succeed again. Falls back to the
// whole window when the bucket is empty (#1969).
func (rl *RateLimiter) RetryAfter(ip string) int {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	now := time.Now()
	valid := rl.prune(rl.requests[ip], now)
	if len(valid) == 0 {
		return int(rl.window.Seconds())
	}
	wait := rl.window - now.Sub(valid[0])
	secs := int(wait.Seconds())
	if time.Duration(secs)*time.Second < wait {
		secs++ // round up so the client doesn't retry a hair too early
	}
	return secs
}

// prune removes timestamps outside the window and deletes the map key when empty.
func (rl *RateLimiter) prune(times []time.Time, now time.Time) []time.Time {
	var valid []time.Time
	for _, t := range times {
		if now.Sub(t) < rl.window {
			valid = append(valid, t)
		}
	}
	return valid
}

// sweepLoop periodically removes stale IP entries from the map.
func (rl *RateLimiter) sweepLoop() {
	ticker := time.NewTicker(rl.window / 2)
	defer ticker.Stop()
	for {
		select {
		case <-rl.stop:
			return
		case <-ticker.C:
		}
		rl.mu.Lock()
		now := time.Now()
		for ip, times := range rl.requests {
			if valid := rl.prune(times, now); len(valid) == 0 {
				delete(rl.requests, ip)
			} else {
				rl.requests[ip] = valid
			}
		}
		rl.mu.Unlock()
	}
}

func RateLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isInternalCaller(r) {
			next.ServeHTTP(w, r)
			return
		}
		ip := getClientIP(r)
		if !rateLimiter.Allow(ip) {
			rateLimitRejectionsTotal.Inc()
			writeRateLimited(w, rateLimiter.RetryAfter(ip), "Rate limit exceeded")
			return
		}
		next.ServeHTTP(w, r)
	})
}
