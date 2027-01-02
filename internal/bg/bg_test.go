package bg

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestGoRecoversPanic(t *testing.T) {
	g := NewGroup()
	done := make(chan struct{})
	g.Go("boom", func() { defer close(done); panic("x") })
	<-done
	if !g.Shutdown(context.Background()) {
		t.Fatal("shutdown did not finish")
	}
	if g.Panics() != 1 {
		t.Fatalf("panics %d, want 1", g.Panics())
	}
}

func TestLoopSurvivesPanickingTick(t *testing.T) {
	g := NewGroup()
	var calls atomic.Int32
	g.Loop("tick", time.Millisecond, true, func(context.Context) {
		if calls.Add(1) == 1 {
			panic("first tick")
		}
	})
	deadline := time.Now().Add(2 * time.Second)
	for calls.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	g.Shutdown(context.Background())
	if calls.Load() < 3 || g.Panics() != 1 {
		t.Fatalf("calls %d panics %d", calls.Load(), g.Panics())
	}
}

func TestShutdownWaitsAndCancels(t *testing.T) {
	g := NewGroup()
	var finished atomic.Bool
	g.Go("worker", func() {
		<-g.Context().Done() // work that ends once shutdown starts
		time.Sleep(20 * time.Millisecond)
		finished.Store(true)
	})
	if !g.Shutdown(context.Background()) || !finished.Load() {
		t.Fatal("shutdown returned before the worker ended")
	}
}

func TestShutdownDeadline(t *testing.T) {
	g := NewGroup()
	release := make(chan struct{})
	defer close(release)
	g.Go("stuck", func() { <-release })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if g.Shutdown(ctx) {
		t.Fatal("shutdown reported done with a stuck goroutine")
	}
}
