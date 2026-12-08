package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

// Tile cache housekeeping (#2047). The proxy (tiles.go) refreshes stale tiles
// on request via tileCacheMaxAge, but never deleted anything, so the cache
// only grew: every tile anyone ever panned past stayed on disk, and every
// tile had both a PNG and an AVIF copy. Now:
//   - the proxy stores the AVIF only, plus a PNG copy just for tiles a
//     non-AVIF client asked for;
//   - every cache hit records "last served" in the file's access time
//     (touchTileAccess), keeping the modification time, which still means
//     "fetched at" for tileCacheMaxAge;
//   - a daily sweep deletes tiles not served for tile_cache_max_idle_days and,
//     with tile_cache_max_mb set, the least recently served ones over the cap;
//   - once per cache directory, PNG copies with an AVIF sibling from before
//     this change are removed (cleanupTilePNGCopies).

// tileAccessTouchInterval limits the access-time update to one metadata write
// per tile per interval; the idle sweep works in days, so this is plenty.
const tileAccessTouchInterval = 12 * time.Hour

// tilePNGCleanupMarker is written into the cache directory once the one-time
// PNG cleanup has run, so later sweeps keep the PNG copies the proxy now only
// writes for clients that asked for PNG.
const tilePNGCleanupMarker = ".png-copies-cleaned"

// touchTileAccess records that a cached tile was just served, by setting its
// access time explicitly (works on noatime mounts) and keeping its mtime.
func touchTileAccess(path string, fi os.FileInfo) {
	now := time.Now()
	if now.Sub(tileLastServed(fi)) < tileAccessTouchInterval {
		return
	}
	if err := os.Chtimes(path, now, fi.ModTime()); err != nil {
		logging.Debugf("tiles: touch %s: %v", path, err)
	}
}

// isTileFile reports whether a path in the cache directory is a cached tile
// (and not e.g. the cleanup marker).
func isTileFile(path string) bool {
	return strings.HasSuffix(path, ".png") || strings.HasSuffix(path, ".avif")
}

// cleanupTilePNGCopies deletes every cached .png with an .avif sibling, then
// writes tilePNGCleanupMarker. A no-op when the marker already exists.
func cleanupTilePNGCopies(dir string) (removed int, freed int64) {
	marker := filepath.Join(dir, tilePNGCleanupMarker)
	if _, err := os.Stat(marker); err == nil {
		return 0, 0
	}
	if _, err := os.Stat(dir); err != nil {
		return 0, 0 // no cache yet; check again next sweep
	}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".png") {
			return nil
		}
		if _, err := os.Stat(strings.TrimSuffix(path, ".png") + ".avif"); err != nil {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if err := os.Remove(path); err == nil {
			removed++
			freed += info.Size()
		}
		return nil
	})
	if err != nil {
		logging.Warnf("tile cache: png cleanup: %v", err)
		return removed, freed
	}
	if err := os.WriteFile(marker, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0644); err != nil {
		logging.Warnf("tile cache: write %s: %v", marker, err)
	}
	return removed, freed
}

// tileSweepResult summarises one sweepTileCache run.
type tileSweepResult struct {
	Removed    int
	Freed      int64
	Kept       int
	KeptBytes  int64
	DirsPruned int
}

// sweepTileCache deletes tiles not served for maxIdle (0 = keep regardless of
// age) and, when maxBytes > 0, the least recently served tiles until the
// cache fits, then removes empty directories below dir.
func sweepTileCache(dir string, maxIdle time.Duration, maxBytes int64, now time.Time) tileSweepResult {
	var res tileSweepResult
	type tile struct {
		path       string
		size       int64
		lastServed time.Time
	}
	var tiles []tile
	var dirs []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if path != dir {
				dirs = append(dirs, path)
			}
			return nil
		}
		if !isTileFile(path) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		tiles = append(tiles, tile{path, info.Size(), tileLastServed(info)})
		return nil
	})
	if err != nil {
		logging.Warnf("tile cache sweep: %v", err)
	}

	remove := func(t tile) bool {
		if err := os.Remove(t.path); err != nil {
			return false
		}
		res.Removed++
		res.Freed += t.size
		return true
	}

	kept := tiles[:0]
	for _, t := range tiles {
		if maxIdle > 0 && now.Sub(t.lastServed) > maxIdle && remove(t) {
			continue
		}
		kept = append(kept, t)
		res.KeptBytes += t.size
	}
	if maxBytes > 0 && res.KeptBytes > maxBytes {
		sort.Slice(kept, func(i, j int) bool { return kept[i].lastServed.Before(kept[j].lastServed) })
		var survivors []tile
		for _, t := range kept {
			if res.KeptBytes > maxBytes && remove(t) {
				res.KeptBytes -= t.size
				continue
			}
			survivors = append(survivors, t)
		}
		kept = survivors
	}
	res.Kept = len(kept)

	// Deepest first, so a parent emptied by removing its children goes too.
	// os.Remove fails on a non-empty directory, which is what we want.
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
	for _, d := range dirs {
		if os.Remove(d) == nil {
			res.DirsPruned++
		}
	}
	return res
}

// runTileCacheMaintenance runs the one-time PNG cleanup and one sweep, and
// logs a summary.
func runTileCacheMaintenance(cfg *Config) {
	dir := cfg.TileCacheDir
	if dir == "" {
		dir = defaultTileCacheDir(cfg)
	}
	if n, freed := cleanupTilePNGCopies(dir); n > 0 {
		logging.Infof("tile cache: removed %d PNG copies with an AVIF sibling (%d MB)", n, freed>>20)
	}
	maxIdle := cfg.tileCacheMaxIdle()
	maxBytes := int64(cfg.TileCacheMaxMB) << 20
	if maxIdle == 0 && maxBytes == 0 {
		return
	}
	res := sweepTileCache(dir, maxIdle, maxBytes, time.Now())
	logging.Infof("tile cache sweep: removed %d tiles (%d MB), %d empty dirs; %d tiles (%d MB) kept",
		res.Removed, res.Freed>>20, res.DirsPruned, res.Kept, res.KeptBytes>>20)
}

// startTileCacheSweeper runs runTileCacheMaintenance shortly after startup
// and then daily.
func startTileCacheSweeper(cfg *Config) {
	go func() {
		time.Sleep(time.Minute)
		runTileCacheMaintenance(cfg)
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for range ticker.C {
			runTileCacheMaintenance(cfg)
		}
	}()
}
