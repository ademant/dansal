package main

import (
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
)

// validNumericPathID rejects a path-value id that isn't a plain non-negative
// integer, writing a 400 with "Invalid <label> ID" and returning false — the
// path-traversal guard every id-keyed image handler needs before using idStr
// directly in a filename lookup (#1010). label is e.g. "event"/"series"; pass
// "" for the bare "Invalid ID" wording avatar images uses.
func validNumericPathID(w http.ResponseWriter, idStr, label string) bool {
	for _, c := range idStr {
		if c < '0' || c > '9' {
			msg := "Invalid ID"
			if label != "" {
				msg = "Invalid " + label + " ID"
			}
			writeError(w, msg, http.StatusBadRequest)
			return false
		}
	}
	return true
}

// scanIDFiles scans dir for files named "{id}{suffix}" and calls fn for each
// numeric id found. Shared by every id-keyed image/avatar cache's startup
// scan (#1010) — silently returns if dir doesn't exist yet.
func scanIDFiles(dir, suffix string, fn func(id int)) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(name, suffix) {
			continue
		}
		if id, err := strconv.Atoi(strings.TrimSuffix(name, suffix)); err == nil {
			fn(id)
		}
	}
}

// scanImageIDs scans dir for files with either configured image extension
// (".avif" or ".jpeg") and calls fn with each numeric id and the extension
// it was found under.
func scanImageIDs(dir string, fn func(id int, ext string)) {
	scanIDFiles(dir, ".avif", func(id int) { fn(id, ".avif") })
	scanIDFiles(dir, ".jpeg", func(id int) { fn(id, ".jpeg") })
}

// imageIDCache is an in-memory set of entity IDs that have an image file on
// disk. It avoids an os.Stat syscall per row when building list responses.
// Shared by event/musician/location image caches (#1010); org images and
// avatars layer their own value type (mimeType, dir/urlBase) on top of the
// same scan/lock pattern rather than reusing this type directly, since they
// need per-id data beyond presence.
type imageIDCache struct {
	mu  sync.RWMutex
	ids map[int]struct{}
}

func newImageIDCache() *imageIDCache {
	return &imageIDCache{ids: make(map[int]struct{})}
}

// init (re)populates the cache by scanning dir. Called once at startup;
// the cache is kept up-to-date afterwards via add/remove.
func (c *imageIDCache) init(dir string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	scanImageIDs(dir, func(id int, _ string) { c.ids[id] = struct{}{} })
}

func (c *imageIDCache) has(id int) bool {
	c.mu.RLock()
	_, ok := c.ids[id]
	c.mu.RUnlock()
	return ok
}

func (c *imageIDCache) add(id int) {
	c.mu.Lock()
	c.ids[id] = struct{}{}
	c.mu.Unlock()
}

func (c *imageIDCache) remove(id int) {
	c.mu.Lock()
	delete(c.ids, id)
	c.mu.Unlock()
}

// fingerprint identifies the set of IDs; see idSetFingerprint.
func (c *imageIDCache) fingerprint() uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return idSetFingerprint(c.ids)
}

// idSetFingerprint hashes the key set of m, independent of order. List ETags
// include it, as an image upload or removal changes a payload without a table
// write (#2421).
func idSetFingerprint[V any](m map[int]V) uint64 {
	var sum uint64
	for id := range m {
		// SplitMix64, so that the sums of different sets don't collide.
		x := uint64(id) + 0x9e3779b97f4a7c15
		x = (x ^ x>>30) * 0xbf58476d1ce4e5b9
		x = (x ^ x>>27) * 0x94d049bb133111eb
		sum += x ^ x>>31
	}
	return sum
}
