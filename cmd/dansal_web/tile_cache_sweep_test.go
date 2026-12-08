package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// writeTile creates a cached tile file with the given size, "last served"
// (access) time and fetch (modification) time.
func writeTile(t *testing.T, path string, size int, served, fetched time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, size), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, served, fetched); err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// TestCleanupTilePNGCopies covers #2047's one-time cleanup: a PNG with an
// AVIF sibling goes, a PNG without one stays, and once the marker is written
// a later run keeps newly cached PNG copies.
func TestCleanupTilePNGCopies(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	both := filepath.Join(dir, "osm", "5", "10", "20")
	pngOnly := filepath.Join(dir, "osm", "5", "10", "21")
	writeTile(t, both+".png", 100, now, now)
	writeTile(t, both+".avif", 50, now, now)
	writeTile(t, pngOnly+".png", 100, now, now)

	removed, freed := cleanupTilePNGCopies(dir)
	if removed != 1 || freed != 100 {
		t.Fatalf("removed=%d freed=%d, want 1, 100", removed, freed)
	}
	if exists(both+".png") || !exists(both+".avif") || !exists(pngOnly+".png") {
		t.Fatal("wrong files removed")
	}
	if !exists(filepath.Join(dir, tilePNGCleanupMarker)) {
		t.Fatal("marker not written")
	}

	// After the marker: a PNG copy cached for a non-AVIF client is kept.
	writeTile(t, both+".png", 100, now, now)
	if removed, _ := cleanupTilePNGCopies(dir); removed != 0 || !exists(both+".png") {
		t.Fatalf("second run removed %d files, want 0", removed)
	}
}

// TestCleanupTilePNGCopiesMissingDir: no cache directory yet → nothing
// happens and no marker is created, so the cleanup still runs once the cache
// exists.
func TestCleanupTilePNGCopiesMissingDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tiles")
	if removed, _ := cleanupTilePNGCopies(dir); removed != 0 {
		t.Fatalf("removed=%d, want 0", removed)
	}
	if exists(dir) {
		t.Fatal("cleanup created the cache directory")
	}
}

// TestSweepTileCacheIdle: tiles not served for longer than maxIdle are
// deleted (by access time, even if fetched recently), others are kept, and
// directories left empty are removed while the cache root and the marker
// stay.
func TestSweepTileCacheIdle(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	old := now.Add(-200 * 24 * time.Hour)
	idle := filepath.Join(dir, "osm", "3", "1", "1.avif")
	idleRecentlyFetched := filepath.Join(dir, "osm", "3", "1", "2.avif")
	recent := filepath.Join(dir, "osm", "4", "2", "2.avif")
	marker := filepath.Join(dir, tilePNGCleanupMarker)
	writeTile(t, idle, 10, old, old)
	writeTile(t, idleRecentlyFetched, 10, old, now)
	writeTile(t, recent, 10, now.Add(-time.Hour), old)
	writeTile(t, marker, 5, old, old)

	res := sweepTileCache(dir, 180*24*time.Hour, 0, now)
	if res.Removed != 2 || res.Freed != 20 || res.Kept != 1 || res.KeptBytes != 10 {
		t.Fatalf("result = %+v, want 2 removed (20 B), 1 kept (10 B)", res)
	}
	if exists(idle) || exists(idleRecentlyFetched) || !exists(recent) {
		t.Fatal("wrong tiles removed")
	}
	if !exists(marker) {
		t.Fatal("marker removed")
	}
	if exists(filepath.Join(dir, "osm", "3")) {
		t.Fatal("empty directory osm/3 not pruned")
	}
	if !exists(filepath.Join(dir, "osm", "4", "2")) || !exists(dir) {
		t.Fatal("non-empty directory or cache root removed")
	}
}

// TestSweepTileCacheSizeCap: over the cap, the least recently served tiles
// go first until the cache fits; maxIdle 0 means no idle limit.
func TestSweepTileCacheSizeCap(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	var paths []string
	for i := range 4 {
		p := filepath.Join(dir, "osm", "5", "1", string(rune('a'+i))+".avif")
		writeTile(t, p, 100, now.Add(-time.Duration(4-i)*time.Hour), now) // a oldest … d newest
		paths = append(paths, p)
	}

	res := sweepTileCache(dir, 0, 250, now)
	if res.Removed != 2 || res.KeptBytes != 200 || res.Kept != 2 {
		t.Fatalf("result = %+v, want 2 removed, 2 kept (200 B)", res)
	}
	if exists(paths[0]) || exists(paths[1]) || !exists(paths[2]) || !exists(paths[3]) {
		t.Fatal("size cap did not remove the least recently served tiles")
	}
}

// TestTouchTileAccess: a cache hit moves the access time to now but keeps
// the modification time, which still drives tileCacheMaxAge freshness; a
// tile touched recently isn't written again.
func TestTouchTileAccess(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "t.avif")
	fetched := time.Now().Add(-10 * 24 * time.Hour).Truncate(time.Second)
	writeTile(t, p, 10, fetched, fetched)
	fi, _ := os.Stat(p)
	touchTileAccess(p, fi)
	fi2, _ := os.Stat(p)
	if !fi2.ModTime().Equal(fetched) {
		t.Fatalf("mtime changed to %v, want %v", fi2.ModTime(), fetched)
	}
	if served := tileLastServed(fi2); time.Since(served) > time.Minute {
		t.Fatalf("last served = %v, want about now", served)
	}

	recent := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(p, recent, fetched); err != nil {
		t.Fatal(err)
	}
	fi3, _ := os.Stat(p)
	touchTileAccess(p, fi3)
	fi4, _ := os.Stat(p)
	if !tileLastServed(fi4).Equal(recent) {
		t.Fatalf("recently served tile was touched again: %v", tileLastServed(fi4))
	}
}

// TestTileCacheMaxIdle covers the config defaults: 0 → 180 days, negative →
// disabled.
func TestTileCacheMaxIdle(t *testing.T) {
	for _, c := range []struct {
		days int
		want time.Duration
	}{{0, 180 * 24 * time.Hour}, {30, 30 * 24 * time.Hour}, {-1, 0}} {
		if got := (&Config{TileCacheMaxIdleDays: c.days}).tileCacheMaxIdle(); got != c.want {
			t.Errorf("days=%d: got %v, want %v", c.days, got, c.want)
		}
	}
}
