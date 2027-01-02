package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func mustLocation(name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return loc
}

// #2414: requests run while the configuration is reloaded and changed through
// the admin socket. Meaningful with -race; also checks that no goroutine is
// left behind per reload and that no change is lost.
func TestConfigReloadWhileServing(t *testing.T) {
	setupLoginTest(t)
	oldPath, oldTZ := configFilePath, instanceTZ.Load()
	t.Cleanup(func() { configFilePath = oldPath; setInstanceLoc(oldTZ) })
	configFilePath = filepath.Join(t.TempDir(), "config.yaml")
	cfg := *conf()
	applyDefaults(&cfg)
	cfg.Server.RateLimit, cfg.Server.MaxConnsPerIP = 1e6, 1000
	setConf(&cfg)
	setInstanceLoc(time.UTC)
	if err := saveConfig(configFilePath, &cfg); err != nil {
		t.Fatal(err)
	}
	initLimiters(&cfg.Server)

	h := ConnLimitMiddleware(RateLimitMiddleware(http.HandlerFunc(getInfo)))
	var served atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				r := httptest.NewRequest("GET", "/api/v1/info", nil)
				r.RemoteAddr = "192.0.2.1:5"
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				if w.Code != http.StatusOK {
					t.Errorf("request during a reload = %d", w.Code)
					return
				}
				served.Add(1)
			}
		})
	}
	before := runtime.NumGoroutine()
	var writers sync.WaitGroup
	writers.Go(func() {
		for range 30 {
			reloadConfig(configFilePath)
		}
	})
	writers.Go(func() {
		for _, tz := range []string{"Europe/Berlin", "Europe/Paris", "America/New_York"} {
			if r := adminTimezoneSet(adminRequest{Timezone: tz}); !r.OK {
				t.Error(r.Error)
			}
		}
	})
	writers.Go(func() {
		for i := range 20 {
			if r := adminSMTPSet(adminRequest{SMTPHost: "mail.example", SMTPPort: 1000 + i}); !r.OK {
				t.Error(r.Error)
			}
		}
	})
	writers.Wait()
	for served.Load() < 50 && !t.Failed() {
		time.Sleep(time.Millisecond)
	}
	close(stop)
	wg.Wait()
	if c := conf(); c.Server.Timezone != "America/New_York" || c.SMTP.Port != 1019 || instanceLoc().String() != "America/New_York" {
		t.Errorf("a change was lost: timezone %q (%s), smtp port %d", c.Server.Timezone, instanceLoc(), c.SMTP.Port)
	}
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > before {
		t.Errorf("%d goroutines after 30 reloads, %d before", n, before)
	}
}

func TestFailedConfigSaveChangesNothing(t *testing.T) {
	setupLoginTest(t)
	oldPath := configFilePath
	t.Cleanup(func() { configFilePath = oldPath })
	configFilePath = filepath.Join(t.TempDir(), "missing", "config.yaml")
	before := *conf()
	if r := adminHeartbeatSet(adminRequest{HeartbeatIntervalMins: 77}); r.OK {
		t.Error("a change that can't be saved was accepted")
	}
	if conf().Server.HeartbeatIntervalMins != before.Server.HeartbeatIntervalMins {
		t.Error("an unsaved change was applied")
	}
	if _, err := os.Stat(configFilePath); err == nil {
		t.Error("file exists")
	}
}
