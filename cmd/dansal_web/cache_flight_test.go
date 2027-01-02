package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// #2426: N parallel misses on an empty entry → one fetch, all get its value.
func TestCachedOneRefreshForParallelMisses(t *testing.T) {
	var mu sync.Mutex
	var entry cacheEntry[int]
	var calls atomic.Int32
	release := make(chan struct{})
	fetch := func(context.Context) (int, error) {
		calls.Add(1)
		<-release
		return 42, nil
	}
	const n = 20
	var wg sync.WaitGroup
	got := make([]int, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i], _ = cached(context.Background(), &mu, &entry, time.Minute, fetch)
		}()
	}
	time.Sleep(50 * time.Millisecond) // let all arrive while the fetch runs
	close(release)
	wg.Wait()
	if c := calls.Load(); c != 1 {
		t.Fatalf("%d fetches, want 1", c)
	}
	for i, v := range got {
		if v != 42 {
			t.Fatalf("caller %d got %d", i, v)
		}
	}
}

// The refresh runs on a context detached from the first caller: it leaving
// doesn't fail the fetch or the callers waiting on it.
func TestCachedFirstCallerCancelled(t *testing.T) {
	var mu sync.Mutex
	var entry cacheEntry[int]
	started, release := make(chan struct{}), make(chan struct{})
	fetch := func(ctx context.Context) (int, error) {
		close(started)
		<-release
		return 7, ctx.Err() // an inherited cancellation would show here
	}
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { _, err := cached(ctx, &mu, &entry, time.Minute, fetch); first <- err }()
	<-started
	second := make(chan int, 1)
	go func() { v, _ := cached(context.Background(), &mu, &entry, time.Minute, fetch); second <- v }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	close(release)
	if err := <-first; err != nil {
		t.Fatalf("first caller: %v", err)
	}
	if v := <-second; v != 7 {
		t.Fatalf("waiting caller got %d", v)
	}
}

// An invalidation during a refresh: that result isn't stored as fresh, so
// the next call fetches again.
func TestCachedInvalidateDuringRefresh(t *testing.T) {
	var mu sync.Mutex
	var entry cacheEntry[int]
	var calls atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	fetch := func(context.Context) (int, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
			return 1, nil // read before the change
		}
		return 2, nil
	}
	done := make(chan struct{})
	go func() { cached(context.Background(), &mu, &entry, time.Minute, fetch); close(done) }()
	<-started
	mu.Lock()
	entry.etag = "old"
	entry.invalidate()
	mu.Unlock()
	close(release)
	<-done
	mu.Lock()
	if entry.etag != "" {
		t.Errorf("etag of the fenced refresh kept: %q", entry.etag)
	}
	mu.Unlock()
	if v, _ := cached(context.Background(), &mu, &entry, time.Minute, fetch); v != 2 {
		t.Fatalf("after invalidate got %d, want a refetch (2)", v)
	}
}

// After an error with a stale value, refreshes back off instead of hitting
// the API on every request.
func TestCachedErrorBackoff(t *testing.T) {
	var mu sync.Mutex
	entry := cacheEntry[int]{val: 5, fetchedAt: time.Now().Add(-time.Hour)}
	var calls atomic.Int32
	fail := func(context.Context) (int, error) { calls.Add(1); return 0, errors.New("down") }
	for range 5 {
		if v, err := cached(context.Background(), &mu, &entry, time.Second, fail); v != 5 || err != nil {
			t.Fatalf("got %d %v, want the stale 5", v, err)
		}
	}
	if c := calls.Load(); c != 1 {
		t.Fatalf("%d fetches during the backoff, want 1", c)
	}
	// No stale value: the error is returned.
	var empty cacheEntry[int]
	if _, err := cached(context.Background(), &mu, &empty, time.Second, fail); err == nil {
		t.Fatal("error swallowed without a stale value")
	}
}
