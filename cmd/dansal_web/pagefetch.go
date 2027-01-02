package main

import (
	"errors"
	"sync"
)

// fetchParallel runs fns concurrently and waits for all of them, returning all
// non-nil errors joined (errors.Join). Best-effort fetches whose failure should
// not fail the page return nil from their closure.
func fetchParallel(fns ...func() error) error {
	var errs []error
	var mu sync.Mutex
	var wg sync.WaitGroup
	wg.Add(len(fns))
	for _, fn := range fns {
		go func(f func() error) {
			defer wg.Done()
			if err := f(); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		}(fn)
	}
	wg.Wait()
	return errors.Join(errs...)
}

// orgMapByID indexes organizations by ID for looking up names during render.
func orgMapByID(orgs []Organization) map[int]Organization {
	m := make(map[int]Organization, len(orgs))
	for _, o := range orgs {
		m[o.ID] = o
	}
	return m
}

// perItemParallel caps the concurrent API calls of a per-item loop (#2425):
// the API's connection pool (db_max_conns) is shared with every other
// request, so one page must not take all of it.
const perItemParallel = 4

// fetchEach runs fn(0..n-1) with at most perItemParallel at a time and
// returns all non-nil errors joined. Each call should write only its own
// slot of a result slice.
func fetchEach(n int, fn func(i int) error) error {
	var errs []error
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, perItemParallel)
	for i := range n {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			if err := fn(i); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}
