package main

import (
	"sync"
	"sync/atomic"
	"time"
)

// The configuration, time zone and limiters change while requests run (SIGHUP,
// restore, admin socket), so each is swapped as a whole behind an atomic
// pointer (#2414). A published Config is never modified: copy it, change the
// copy, publish that — updateConf does all three. Code that needs several
// settings to fit together reads conf() once.

var (
	confPtr atomic.Pointer[Config]
	confMu  sync.Mutex // held by writers, so that no change gets lost
)

// conf returns the current configuration; nil before start-up (tests only).
func conf() *Config { return confPtr.Load() }

// setConf publishes c, which must not be modified afterwards.
func setConf(c *Config) { confPtr.Store(c) }

// updateConf applies change to a copy of the configuration, saves that to the
// config file when one is in use, and publishes it. On an error nothing changes.
func updateConf(change func(c *Config) error) error {
	confMu.Lock()
	defer confMu.Unlock()
	c := *conf()
	if err := change(&c); err != nil {
		return err
	}
	if configFilePath != "" {
		if err := saveConfig(configFilePath, &c); err != nil {
			return err
		}
	}
	setConf(&c)
	return nil
}

// instanceTZ is the configured server.timezone (#1394): validated in main()
// before anything serves requests, and again on every change. Read it through
// instanceLoc.
var instanceTZ atomic.Pointer[time.Location]

func setInstanceLoc(loc *time.Location) { instanceTZ.Store(loc) }

// liveLimiter is a rate limiter that a reload replaces while it is in use.
type liveLimiter struct{ p atomic.Pointer[RateLimiter] }

// set installs rl and stops the limiter it replaces.
func (l *liveLimiter) set(rl *RateLimiter) {
	if old := l.p.Swap(rl); old != nil && old != rl {
		old.Stop()
	}
}

func (l *liveLimiter) Allow(key string) bool     { return l.p.Load().Allow(key) }
func (l *liveLimiter) RetryAfter(key string) int { return l.p.Load().RetryAfter(key) }

// initLimiters builds every limiter that depends on the configuration, at
// start-up and on reload.
func initLimiters(s *ServerConfig) {
	rateLimiter.set(NewRateLimiter(s.RateLimit, time.Minute))
	loginRateLimiter.set(NewRateLimiter(s.LoginRateLimit, time.Minute))
	passkeyBeginLimiter.set(NewRateLimiter(s.LoginRateLimit*passkeyBeginFactor, time.Minute))
	createUpdateLimiter.Store(newAccountLimiter(s.AccountMutationRateLimit, time.Minute))
	connLimiter.Store(NewConnLimiter(s.MaxConnsPerIP))
	initSuggestRateLimiters(s.SuggestRateLimit, s.SuggestPreviewRateLimit)
	initFetchSuggestRateLimiters(s.SuggestRateLimit, s.SuggestPreviewRateLimit)
	initRegisterRateLimiter(s.RegisterRateLimit)
}
