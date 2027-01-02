// Package bg runs a program's background work (#2420): goroutines that log
// a panic instead of ending the process, periodic loops that recover per
// tick and stop on shutdown, and a Shutdown that waits for them before the
// databases close.
//
// One set per process (package state): dansal and dansal-web each call
// Shutdown once, after the HTTP server has stopped.
package bg

import (
	"context"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

// Group is one set of background work. The package functions use the
// process-wide Default; tests make their own with NewGroup.
type Group struct {
	wg     sync.WaitGroup
	ctx    context.Context
	cancel context.CancelFunc
	panics atomic.Int64
}

// NewGroup returns a group whose Context is live until Shutdown.
func NewGroup() *Group {
	g := &Group{}
	g.ctx, g.cancel = context.WithCancel(context.Background())
	return g
}

// Default is the process's group.
var Default = NewGroup()

// Context is cancelled when Shutdown starts. Background work passes it to
// its DB and HTTP calls instead of a request's context.
func Context() context.Context { return Default.ctx }

// Go runs fn on the Default group (see Group.Go).
func Go(name string, fn func()) { Default.Go(name, fn) }

// Loop runs fn periodically on the Default group (see Group.Loop).
func Loop(name string, interval time.Duration, immediate bool, fn func(ctx context.Context)) {
	Default.Loop(name, interval, immediate, fn)
}

// Shutdown stops the Default group (see Group.Shutdown).
func Shutdown(wait context.Context) bool { return Default.Shutdown(wait) }

// Context is cancelled when Shutdown starts.
func (g *Group) Context() context.Context { return g.ctx }

// Panics counts the panics recovered so far.
func (g *Group) Panics() int64 { return g.panics.Load() }

// Go runs fn in a goroutine that Shutdown waits for. A panic is logged with
// its stack and the goroutine ends; the process keeps running.
func (g *Group) Go(name string, fn func()) {
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		defer g.recoverAs(name)
		fn()
	}()
}

// Loop calls fn every interval until Shutdown (first call at once when
// immediate). A panic in one call is logged and the next tick runs as
// usual.
func (g *Group) Loop(name string, interval time.Duration, immediate bool, fn func(ctx context.Context)) {
	g.Go(name, func() {
		tick := func() {
			defer g.recoverAs(name)
			fn(g.ctx)
		}
		if immediate {
			tick()
		}
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-g.ctx.Done():
				return
			case <-t.C:
				tick()
			}
		}
	})
}

func (g *Group) recoverAs(name string) {
	if r := recover(); r != nil {
		g.panics.Add(1)
		logging.Errorf("background %s: panic: %v\n%s", name, r, debug.Stack())
	}
}

// Shutdown cancels Context and waits for every goroutine started with Go
// or Loop, at most until wait's deadline. It reports whether all ended.
func (g *Group) Shutdown(wait context.Context) bool {
	g.cancel()
	done := make(chan struct{})
	go func() { g.wg.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-wait.Done():
		logging.Warnf("shutdown: background work still running after the deadline")
		return false
	}
}
