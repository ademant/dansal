//go:build !linux

package main

import (
	"os"
	"time"
)

// tileLastServed falls back to the modification time where the access time
// isn't available; the idle sweep then works on fetch age instead (#2047).
func tileLastServed(fi os.FileInfo) time.Time {
	return fi.ModTime()
}
