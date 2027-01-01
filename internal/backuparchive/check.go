package backuparchive

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
)

// ErrUnsafeEntry marks an archive entry that a restore must not write.
var ErrUnsafeEntry = errors.New("unsafe archive entry")

// Limits for one archive, far above any real instance; they stop a damaged or
// crafted archive from filling the disk.
var (
	MaxEntries         = 1_000_000
	MaxTotalSize int64 = 100 << 30
)

// Checker validates the entries of one archive (#2436): only regular files and
// directories, only relative names that stay inside the target directory, and
// not more than the limits. Run it over the whole archive before writing.
type Checker struct {
	entries int
	size    int64
}

// Check validates the next entry.
func (c *Checker) Check(hdr *tar.Header) error {
	name := strings.TrimSuffix(hdr.Name, "/")
	if strings.Contains(name, `\`) || !filepath.IsLocal(filepath.FromSlash(name)) {
		return fmt.Errorf("%w: %q leaves the target directory", ErrUnsafeEntry, hdr.Name)
	}
	if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeDir {
		return fmt.Errorf("%w: %q is not a regular file", ErrUnsafeEntry, hdr.Name)
	}
	c.entries++
	c.size += hdr.Size
	if c.entries > MaxEntries || c.size > MaxTotalSize {
		return fmt.Errorf("%w: more than %d entries or %d bytes", ErrUnsafeEntry, MaxEntries, MaxTotalSize)
	}
	return nil
}

// CheckTar reads tr to its end and validates every entry.
func CheckTar(tr *tar.Reader) error {
	var c Checker
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err := c.Check(hdr); err != nil {
			return err
		}
	}
}

// CheckPlain validates every entry of a decrypted archive file.
func CheckPlain(path string) error {
	var c Checker
	return ReadPlain(path, func(hdr *tar.Header, _ *tar.Reader) error { return c.Check(hdr) })
}
