//go:build linux

package main

import (
	"os"
	"syscall"
	"time"
)

// tileLastServed returns when a cached tile was last served: its access
// time, which touchTileAccess sets explicitly on every cache hit (#2047), so
// it works on noatime/relatime mounts too.
func tileLastServed(fi os.FileInfo) time.Time {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return time.Unix(st.Atim.Sec, st.Atim.Nsec)
	}
	return fi.ModTime()
}
