package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/ademant/dansal/internal/backuparchive"
)

func tarBytes(t *testing.T, hdrs ...tar.Header) []byte {
	t.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for _, h := range hdrs {
		data := ""
		if h.PAXRecords != nil {
			data, h.PAXRecords = h.PAXRecords["DANSAL.data"], nil
		}
		if h.Typeflag == 0 {
			h.Typeflag = tar.TypeReg
			if data == "" {
				data = "x"
			}
			h.Size = int64(len(data))
		}
		h.Mode = 0o4777
		if err := w.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		io.WriteString(w, data)
	}
	w.Close()
	return b.Bytes()
}

// #2436: an archive with an unsafe entry is refused before anything is
// written or replaced, in both archive formats.
func TestRestoreRefusesUnsafeEntries(t *testing.T) {
	root, _, images := modeTestEnv(t)
	writeImage(t, images, "1.avif", "live")
	if _, err := db.Exec("INSERT INTO organizations(name) VALUES('live org')"); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "outside")
	os.Mkdir(outside, 0o750)
	full := `{"format":1,"kind":"full","images":{"1.avif":"x"}}`
	good := tar.Header{Name: "images/1.avif"}
	for name, bad := range map[string]tar.Header{
		"parent":    {Name: "images/../../escaped"},
		"absolute":  {Name: "/tmp/dansal-escaped"},
		"backslash": {Name: `images\..\x`},
		"symlink":   {Name: "images/link", Typeflag: tar.TypeSymlink, Linkname: outside},
		"hardlink":  {Name: "images/hard", Typeflag: tar.TypeLink, Linkname: "images/1.avif"},
		"fifo":      {Name: "images/fifo", Typeflag: tar.TypeFifo},
	} {
		t.Run(name, func(t *testing.T) {
			gz := filepath.Join(t.TempDir(), "b.tar.gz")
			var b bytes.Buffer
			zw := gzip.NewWriter(&b)
			zw.Write(tarBytes(t, good, bad))
			zw.Close()
			os.WriteFile(gz, b.Bytes(), 0o600)
			if _, err := restoreFromTar(gz, false); !errors.Is(err, backuparchive.ErrUnsafeEntry) {
				t.Errorf("tar.gz: err = %v, want ErrUnsafeEntry", err)
			}

			zst := filepath.Join(t.TempDir(), "b.tar.zst")
			b.Reset()
			enc, _ := zstd.NewWriter(&b)
			enc.Write(tarBytes(t, tar.Header{Name: backuparchive.ManifestName, PAXRecords: map[string]string{"DANSAL.data": full}}, good, bad))
			enc.Close()
			os.WriteFile(zst, b.Bytes(), 0o600)
			if _, err := restoreChain([]string{zst}, false, t.TempDir()); !errors.Is(err, backuparchive.ErrUnsafeEntry) {
				t.Errorf("tar.zst: err = %v, want ErrUnsafeEntry", err)
			}
		})
	}
	if got, _ := os.ReadFile(filepath.Join(images, "1.avif")); string(got) != "live" {
		t.Errorf("live image was replaced: %q", got)
	}
	if got := imageNames(t, root); len(got) != 2 { // the image and config.yaml
		t.Errorf("files below the instance root: %v", got)
	}
	var n int
	if db.QueryRow("SELECT COUNT(*) FROM organizations WHERE name='live org'").Scan(&n); n != 1 {
		t.Error("live database was replaced")
	}
}

func TestRestoreLimits(t *testing.T) {
	old := backuparchive.MaxEntries
	backuparchive.MaxEntries = 2
	defer func() { backuparchive.MaxEntries = old }()
	entry := func(i int) tar.Header { return tar.Header{Name: fmt.Sprintf("images/%d", i)} }
	if err := backuparchive.CheckTar(tar.NewReader(bytes.NewReader(tarBytes(t, entry(1), entry(2))))); err != nil {
		t.Errorf("at the limit: %v", err)
	}
	if err := backuparchive.CheckTar(tar.NewReader(bytes.NewReader(tarBytes(t, entry(1), entry(2), entry(3))))); !errors.Is(err, backuparchive.ErrUnsafeEntry) {
		t.Errorf("above the limit: %v", err)
	}
}

// A symlink already present in the image directory can't redirect a restore,
// and restored files don't take over the archive's mode.
func TestRestoreStaysInImagesDir(t *testing.T) {
	root, _, images := modeTestEnv(t)
	os.MkdirAll(images, 0o750)
	outside := filepath.Join(root, "outside")
	os.Mkdir(outside, 0o750)
	if err := os.Symlink(outside, filepath.Join(images, "link")); err != nil {
		t.Skip(err)
	}
	dir, err := openImagesRoot()
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	if err := extractInRoot(dir, strings.NewReader("x"), "link/a", 0o640); err == nil {
		t.Error("wrote through a symlink")
	}
	if err := extractInRoot(dir, strings.NewReader("x"), "sub/b", 0o640); err != nil {
		t.Error(err)
	}
	if fi, err := os.Stat(filepath.Join(images, "sub", "b")); err != nil || fi.Mode().Perm()&^0o640 != 0 {
		t.Errorf("mode %v, err %v", fi, err)
	}
	if left, _ := os.ReadDir(outside); len(left) != 0 {
		t.Error("file written outside the image directory")
	}
}

// #2428: the raw bytes of a backup without credentials hold none of them, on
// either backup path; a backup with credentials keeps them.
func TestStrippedBackupHasNoCredentialBytes(t *testing.T) {
	_, backupDir, _ := modeTestEnv(t)
	for i := range 40 {
		if _, err := db.Exec("INSERT INTO users(email,password_hash,totp_secret) VALUES(?,?,?)", fmt.Sprintf("u%d@example.org", i),
			fmt.Sprintf("PWHASH-%d-%s", i, strings.Repeat("h", 90)), fmt.Sprintf("TOTPSEED-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	// extractDB returns the calendar.db inside an archive.
	extractDB := func(path string) []byte {
		t.Helper()
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		var r io.Reader
		if strings.HasSuffix(path, ".gz") {
			r, err = gzip.NewReader(f)
		} else {
			r, err = zstd.NewReader(f)
		}
		if err != nil {
			t.Fatal(err)
		}
		tr := tar.NewReader(r)
		for {
			hdr, err := tr.Next()
			if err != nil {
				t.Fatalf("no calendar.db in %s: %v", path, err)
			}
			if hdr.Name == "calendar.db" {
				data, err := io.ReadAll(tr)
				if err != nil {
					t.Fatal(err)
				}
				return data
			}
		}
	}
	webless := createBackup(filepath.Join(backupDir, "legacy.tar.gz"), false)
	if !webless.OK {
		t.Fatal(webless.Error)
	}
	for name, path := range map[string]string{
		"legacy": webless.Data.(backupResult).Path,
		"mode":   mustBackup(t, modeBackupOpts{}).Path,
	} {
		data := extractDB(path)
		for _, secret := range []string{"PWHASH-", "TOTPSEED-"} {
			if n := bytes.Count(data, []byte(secret)); n != 0 {
				t.Errorf("%s backup: %d copies of %s in the file", name, n, secret)
			}
		}
		if !bytes.Contains(data, []byte("u39@example.org")) {
			t.Errorf("%s backup: user rows are missing", name)
		}
	}
	with := createBackup(filepath.Join(backupDir, "with.tar.gz"), true)
	if !with.OK {
		t.Fatal(with.Error)
	}
	if data := extractDB(with.Data.(backupResult).Path); !bytes.Contains(data, []byte("PWHASH-39-")) || !bytes.Contains(data, []byte("TOTPSEED-39")) {
		t.Error("a backup with credentials must keep them")
	}
}
