package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ademant/dansal/internal/bg"
	"github.com/ademant/dansal/internal/logging"

	"github.com/ademant/dansal/internal/backuparchive"
	"github.com/ademant/dansal/internal/backupcrypt"
	sqlite3 "github.com/mattn/go-sqlite3"
)

type backupResult struct {
	Path        string `json:"path"`
	Size        int64  `json:"size"`
	Kind        string `json:"kind"`
	Incremental bool   `json:"incremental"`
}

// Plain backups (adminModeBackup) always strip credentials. Only
// adminBackupWithCredentials, reachable through the dedicated
// "backup-with-credentials" admin command, keeps them.
// adminBackupWithCredentials is used only by cmdPasswordBackup, which
// immediately encrypts the resulting plaintext archive client-side and
// deletes the unencrypted temp file — see cmdPasswordBackup for the full
// handoff. This is the only path allowed to include password_hash/totp_secret.
func adminBackupWithCredentials(req adminRequest) adminResponse {
	return createBackup(req.Path, true)
}

// resolveBackupPath returns a full file path for the backup archive.
// If outputPath is empty or a directory, a timestamped filename is generated
// inside the configured backup_dir (empty) or the given directory.
func resolveBackupPath(outputPath string) string {
	filename := fmt.Sprintf("dansal-backup-%s.tar.gz", time.Now().Format("20060102-150405"))

	if outputPath == "" {
		dir := "/var/lib/dansal/backups"
		if conf() != nil && conf().Server.BackupDir != "" {
			dir = conf().Server.BackupDir
		}
		return filepath.Join(dir, filename)
	}

	// If it looks like a directory (trailing slash or existing dir), put file inside.
	if strings.HasSuffix(outputPath, "/") || strings.HasSuffix(outputPath, string(os.PathSeparator)) {
		return filepath.Join(outputPath, filename)
	}
	if info, err := os.Stat(outputPath); err == nil && info.IsDir() {
		return filepath.Join(outputPath, filename)
	}
	return outputPath
}

// createBackup writes the legacy single-file archive (calendar.db and images
// as tar.gz). Only the password-backup path uses it now (keepCredentials);
// plain and mode-based backups go through createModeBackup (#1765).
func createBackup(outputPath string, keepCredentials bool) adminResponse {
	outputPath = resolveBackupPath(outputPath)

	// Consistent DB snapshot via VACUUM INTO a temp file.
	tmpDB, err := os.CreateTemp("", "dansal-db-*.db")
	if err != nil {
		return adminResponse{OK: false, Error: "temp file: " + err.Error()}
	}
	tmpDB.Close()
	defer os.Remove(tmpDB.Name())

	// Fail closed: a snapshot whose credentials can't be stripped aborts the
	// backup rather than shipping an archive with them still in it.
	if err := snapshotCalendarDB(tmpDB.Name(), !keepCredentials); err != nil {
		return adminResponse{OK: false, Error: "db snapshot: " + err.Error()}
	}

	if err := os.MkdirAll(filepath.Dir(outputPath), 0750); err != nil {
		return adminResponse{OK: false, Error: "mkdir: " + err.Error()}
	}

	f, err := os.Create(outputPath)
	if err != nil {
		return adminResponse{OK: false, Error: "create archive: " + err.Error()}
	}

	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)

	// Database snapshot is always included.
	archiveErr := addFileToTar(tw, tmpDB.Name(), "calendar.db")

	// Images — all for full backup, only changed files for incremental.
	if archiveErr == nil {
		archiveErr = addDirToTar(tw, conf().Server.ImagesDir, "images", time.Time{})
	}

	tw.Close()
	gz.Close()
	f.Close()

	if archiveErr != nil {
		os.Remove(outputPath)
		return adminResponse{OK: false, Error: archiveErr.Error()}
	}

	// #1492 (compliance G13): encrypt the archive at rest when a key file
	// is configured. Gated to !keepCredentials — the credentials-included
	// path (adminBackupWithCredentials) is only ever reached via
	// cmd/dansal_admin's password-backup, which fetches this plaintext
	// file over the admin socket and encrypts it itself with a
	// human-typed password; auto-encrypting it here too would double-
	// encrypt an archive password-backup then can't decrypt.
	if !keepCredentials && conf().Server.BackupEncryptionKeyFile != "" {
		encPath, err := encryptBackupInPlace(outputPath, conf().Server.BackupEncryptionKeyFile)
		if err != nil {
			os.Remove(outputPath)
			return adminResponse{OK: false, Error: "encrypt backup: " + err.Error()}
		}
		outputPath = encPath
	}

	info, _ := os.Stat(outputPath)
	var size int64
	if info != nil {
		size = info.Size()
	}

	pruneBackupsIfConfigured(outputPath)

	return adminResponse{OK: true, Data: backupResult{
		Path: outputPath,
		Size: size,
		Kind: "full",
	}}
}

type configBackupResult struct {
	Path  string   `json:"path"`
	Size  int64    `json:"size"`
	Files []string `json:"files"`
}

func adminConfigBackup(req adminRequest) adminResponse {
	return createConfigBackup(req.Path)
}

// resolveConfigBackupPath mirrors resolveBackupPath but with its own
// filename prefix, so config-backup archives never collide with business
// data ones in the same directory.
func resolveConfigBackupPath(outputPath string) string {
	filename := fmt.Sprintf("dansal-config-backup-%s.tar.gz", time.Now().Format("20060102-150405"))
	if outputPath == "" {
		dir := "/var/lib/dansal/backups"
		if conf() != nil && conf().Server.BackupDir != "" {
			dir = conf().Server.BackupDir
		}
		return filepath.Join(dir, filename)
	}
	if strings.HasSuffix(outputPath, "/") || strings.HasSuffix(outputPath, string(os.PathSeparator)) {
		return filepath.Join(outputPath, filename)
	}
	if info, err := os.Stat(outputPath); err == nil && info.IsDir() {
		return filepath.Join(outputPath, filename)
	}
	return outputPath
}

// createConfigBackup packages deployment/reproducibility data — config files
// and this instance's nginx vhost configs — so a crashed server can be
// rebuilt on fresh hardware/OS. It deliberately excludes business data
// (calendar.db, images) and the Let's Encrypt certificate, which is
// re-issued against the restored nginx config rather than carried in the
// backup. Restoring one produces a working but empty instance: no users, no
// events — those come from a separate business-data restore.
func createConfigBackup(outputPath string) adminResponse {
	if configFilePath == "" {
		return adminResponse{OK: false, Error: "no config file path known"}
	}
	outputPath = resolveConfigBackupPath(outputPath)

	if err := os.MkdirAll(filepath.Dir(outputPath), 0750); err != nil {
		return adminResponse{OK: false, Error: "mkdir: " + err.Error()}
	}
	f, err := os.Create(outputPath)
	if err != nil {
		return adminResponse{OK: false, Error: "create archive: " + err.Error()}
	}

	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)

	confDir := filepath.Dir(configFilePath)
	instance := filepath.Base(confDir)

	candidates := []struct{ src, name string }{
		{configFilePath, "config.yaml"},
		{filepath.Join(confDir, "web.yaml"), "web.yaml"},
		{filepath.Join(confDir, "webmin.yaml"), "webmin.yaml"},
		{"/etc/nginx/conf.d/dansal-" + instance + ".conf", "nginx/dansal.conf"},
		{"/etc/nginx/conf.d/dansal-webmin-" + instance + ".conf", "nginx/dansal-webmin.conf"},
		{"/etc/nginx/conf.d/dansal-doc-" + instance + ".conf", "nginx/dansal-doc.conf"},
	}

	var included []string
	var archiveErr error
	for _, c := range candidates {
		if _, statErr := os.Stat(c.src); statErr != nil {
			continue // optional file, not present for this instance
		}
		if archiveErr = addFileToTar(tw, c.src, c.name); archiveErr != nil {
			break
		}
		included = append(included, c.name)
	}

	tw.Close()
	gz.Close()
	f.Close()

	if archiveErr != nil {
		os.Remove(outputPath)
		return adminResponse{OK: false, Error: archiveErr.Error()}
	}

	info, _ := os.Stat(outputPath)
	var size int64
	if info != nil {
		size = info.Size()
	}
	pruneBackupsIfConfigured(outputPath)

	return adminResponse{OK: true, Data: configBackupResult{Path: outputPath, Size: size, Files: included}}
}

func addFileToTar(tw *tar.Writer, srcPath, name string) error {
	f, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return err
	}

	hdr, err := tar.FileInfoHeader(info, "")
	if err != nil {
		return err
	}
	hdr.Name = name

	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err = io.Copy(tw, f)
	return err
}

func adminRestore(req adminRequest) adminResponse {
	if req.Path == "" {
		return adminResponse{OK: false, Error: "path is required"}
	}
	paths := req.Paths
	if len(paths) == 0 {
		paths = []string{req.Path}
	}
	for i, p := range paths {
		// If only a filename was given (no directory component), resolve it against backup_dir.
		if !strings.ContainsAny(p, "/\\") {
			paths[i] = filepath.Join(backupDirPath(), p)
		}
	}
	for _, p := range paths {
		if strings.HasSuffix(p, ".age") || strings.HasSuffix(p, ".enc") {
			return adminResponse{OK: false, Error: filepath.Base(p) + " is encrypted: restore it with dansal_admin restore"}
		}
	}
	// A single incremental or cumulative archive is never restored alone: its
	// bases are applied first, or images that are not in it would be removed.
	if len(paths) == 1 && isChainArchive(paths[0]) {
		if _, err := os.Stat(backuparchive.SidecarPath(paths[0])); err == nil {
			chain, err := backuparchive.ResolveChain(filepath.Dir(paths[0]), paths[0])
			if err != nil {
				return adminResponse{OK: false, Error: "backup chain: " + err.Error()}
			}
			paths = paths[:0]
			for _, a := range chain {
				paths = append(paths, a.Path)
			}
		}
	}
	var restored restoreResult
	var err error
	if isChainArchive(paths[0]) || isZstdFile(paths[0]) {
		restored, err = restoreChain(paths, req.WipeCredentials, req.StageDir)
	} else {
		if len(paths) != 1 {
			return adminResponse{OK: false, Error: "a chain restore needs .tar.zst archives"}
		}
		restored, err = restoreFromTar(paths[0], req.WipeCredentials)
	}
	if err != nil {
		return adminResponse{OK: false, Error: err.Error()}
	}
	if restored.Config && configFilePath != "" {
		reloadConfig(configFilePath)
	}
	return adminResponse{OK: true, Data: restored}
}

type restoreResult struct {
	Config         bool     `json:"config"`
	DB             bool     `json:"db"`
	Images         int      `json:"images"`
	PreservedUsers int      `json:"preserved_users"`
	Archives       int      `json:"archives,omitempty"`
	Deleted        int      `json:"deleted,omitempty"`
	Staged         []string `json:"staged,omitempty"`
	Skipped        []string `json:"skipped,omitempty"`
}

// userSnapshotRow holds one pre-restore live users row, generically — every
// column is captured so restoreLiveUserCredentials can restore the whole
// row, not just password_hash, without needing to track the users schema
// here as it evolves.
type userSnapshotRow struct {
	id      int64
	email   sql.NullString
	columns []string
	values  []any
}

// snapshotLiveUsers captures the live users table before a restore swaps
// the database file out from under it, so existing accounts can be
// preserved afterward unless the caller opted into wiping credentials.
func snapshotLiveUsers() ([]userSnapshotRow, error) {
	rows, err := db.Query("SELECT * FROM users")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	idIdx, emailIdx := -1, -1
	for i, c := range cols {
		switch c {
		case "id":
			idIdx = i
		case "email":
			emailIdx = i
		}
	}
	if idIdx < 0 {
		return nil, fmt.Errorf("users table has no id column")
	}

	var snapshot []userSnapshotRow
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}

		id, _ := vals[idIdx].(int64)
		var email sql.NullString
		if emailIdx >= 0 {
			if s, ok := vals[emailIdx].(string); ok {
				email = sql.NullString{String: s, Valid: true}
			}
		}

		var ucols []string
		var uvals []any
		for i, c := range cols {
			if i == idIdx {
				continue
			}
			ucols = append(ucols, c)
			uvals = append(uvals, vals[i])
		}
		snapshot = append(snapshot, userSnapshotRow{id: id, email: email, columns: ucols, values: uvals})
	}
	return snapshot, rows.Err()
}

// restoreLiveUserCredentials writes each pre-restore live user row back over
// the just-restored data, so a routine restore never silently locks
// existing accounts out. Matched by id first, falling back to email in case
// ids shifted between the live and restored databases. Users present live
// before the restore but absent afterward (deleted in the backup) are left
// alone — only genuinely new users from the backup are ever inserted, and
// insertion itself is just "don't touch what restoreDB already added".
func restoreLiveUserCredentials(snapshot []userSnapshotRow) (int, error) {
	preserved := 0
	for _, u := range snapshot {
		targetID := u.id
		var exists int
		db.QueryRow("SELECT COUNT(*) FROM users WHERE id=?", targetID).Scan(&exists)
		if exists == 0 && u.email.Valid && u.email.String != "" {
			var altID int64
			if err := db.QueryRow("SELECT id FROM users WHERE email=?", u.email.String).Scan(&altID); err == nil {
				targetID = altID
				exists = 1
			}
		}
		if exists == 0 {
			continue
		}

		setClause := make([]string, len(u.columns))
		args := make([]any, 0, len(u.values)+1)
		for i, c := range u.columns {
			setClause[i] = c + " = ?"
			args = append(args, u.values[i])
		}
		args = append(args, targetID)

		query := "UPDATE users SET " + strings.Join(setClause, ", ") + " WHERE id = ?"
		if _, err := db.Exec(query, args...); err != nil {
			return preserved, err
		}
		preserved++
	}
	return preserved, nil
}

func restoreFromTar(tarPath string, wipeCredentials bool) (restoreResult, error) {
	var result restoreResult

	// Refuse an unsafe archive before anything is replaced (#2436).
	if err := checkLegacyArchive(tarPath); err != nil {
		return result, err
	}

	var liveUsers []userSnapshotRow
	if !wipeCredentials {
		var err error
		liveUsers, err = snapshotLiveUsers()
		if err != nil {
			return result, fmt.Errorf("snapshot live users: %w", err)
		}
	}

	f, err := os.Open(tarPath)
	if err != nil {
		return result, err
	}
	defer f.Close()

	gr, err := gzip.NewReader(f)
	if err != nil {
		return result, err
	}
	defer gr.Close()

	tr := tar.NewReader(gr)

	images, err := openImagesRoot()
	if err != nil {
		return result, err
	}
	defer images.Close()

	var dbRestorePath string

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return result, err
		}

		switch {
		case hdr.Name == "config.yaml":
			if configFilePath == "" {
				continue
			}
			if err := extractToFile(tr, configFilePath, 0600); err != nil {
				return result, fmt.Errorf("restore config: %w", err)
			}
			result.Config = true

		case hdr.Name == "calendar.db":
			tmp, err := os.CreateTemp("", "dansal-restore-*.db")
			if err != nil {
				return result, fmt.Errorf("temp db: %w", err)
			}
			if _, err := io.Copy(tmp, tr); err != nil {
				tmp.Close()
				os.Remove(tmp.Name())
				return result, fmt.Errorf("extract db: %w", err)
			}
			tmp.Close()
			dbRestorePath = tmp.Name()

		case strings.HasPrefix(hdr.Name, "images/"):
			rel := strings.TrimPrefix(hdr.Name, "images/")
			if rel == "" || hdr.Typeflag == tar.TypeDir {
				continue
			}
			if err := extractInRoot(images, tr, rel, 0640); err != nil {
				return result, fmt.Errorf("restore image %s: %w", rel, err)
			}
			result.Images++
		}
	}

	if dbRestorePath != "" {
		defer os.Remove(dbRestorePath)
		if err := restoreDB(dbRestorePath); err != nil {
			return result, fmt.Errorf("restore db: %w", err)
		}
		result.DB = true
		// A backup from before #2432 brings raw tokens back.
		if err := hashStoredTokens(); err != nil {
			return result, fmt.Errorf("hash restored tokens: %w", err)
		}

		if !wipeCredentials {
			preserved, err := restoreLiveUserCredentials(liveUsers)
			if err != nil {
				return result, fmt.Errorf("preserve live user credentials: %w", err)
			}
			result.PreservedUsers = preserved
		}
	}

	return result, nil
}

// checkLegacyArchive validates every entry of a tar.gz archive.
func checkLegacyArchive(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	gr, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gr.Close()
	return backuparchive.CheckTar(tar.NewReader(gr))
}

// openImagesRoot opens the image directory, creating it if needed. Writes
// through the root can't leave it, not even through a symlink inside it.
func openImagesRoot() (*os.Root, error) {
	if err := os.MkdirAll(conf().Server.ImagesDir, 0750); err != nil {
		return nil, err
	}
	return os.OpenRoot(conf().Server.ImagesDir)
}

// extractInRoot writes r to the slash-separated name below root.
func extractInRoot(root *os.Root, r io.Reader, name string, mode os.FileMode) error {
	name = filepath.FromSlash(name)
	if dir := filepath.Dir(name); dir != "." {
		if err := root.MkdirAll(dir, 0750); err != nil {
			return err
		}
	}
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	return copyAndClose(f, r)
}

func extractToFile(r io.Reader, destPath string, mode os.FileMode) error {
	f, err := os.OpenFile(destPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	return copyAndClose(f, r)
}

// copyAndClose reports a failed Close too: a full disk may only show there.
func copyAndClose(f *os.File, r io.Reader) error {
	_, err := io.Copy(f, r)
	return errors.Join(err, f.Close())
}

// restoreDB uses SQLite's online backup API to replace the live database
// contents with those from srcPath without interrupting other connections.
func restoreDB(srcPath string) error {
	srcDB, err := sql.Open("sqlite3", srcPath)
	if err != nil {
		return err
	}
	defer srcDB.Close()

	srcConn, err := srcDB.Conn(context.Background())
	if err != nil {
		return err
	}
	defer srcConn.Close()

	destConn, err := db.Conn(context.Background())
	if err != nil {
		return err
	}
	defer destConn.Close()

	return srcConn.Raw(func(srcRaw any) error {
		src, ok := unwrapDriverConn(srcRaw).(*sqlite3.SQLiteConn)
		if !ok {
			return fmt.Errorf("unexpected driver type")
		}
		return destConn.Raw(func(destRaw any) error {
			dst, ok := unwrapDriverConn(destRaw).(*sqlite3.SQLiteConn)
			if !ok {
				return fmt.Errorf("unexpected driver type")
			}
			bk, err := dst.Backup("main", src, "main")
			if err != nil {
				return err
			}
			if _, err = bk.Step(-1); err != nil {
				return err
			}
			return bk.Finish()
		})
	})
}

type backupFileInfo struct {
	Name    string    `json:"name"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mod_time"`
}

func listBackups() ([]backupFileInfo, error) {
	dir := "/var/lib/dansal/backups"
	if conf() != nil && conf().Server.BackupDir != "" {
		dir = conf().Server.BackupDir
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return []backupFileInfo{}, nil
		}
		return nil, err
	}
	var files []backupFileInfo
	for _, e := range entries {
		if e.IsDir() || !isBackupArchiveName(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, backupFileInfo{
			Name:    e.Name(),
			Size:    info.Size(),
			ModTime: info.ModTime(),
		})
	}
	sort.Slice(files, func(i, j int) bool {
		return files[i].ModTime.After(files[j].ModTime)
	})
	return files, nil
}

func adminListBackups(_ adminRequest) adminResponse {
	files, err := listBackups()
	if err != nil {
		return adminResponse{OK: false, Error: err.Error()}
	}
	return adminResponse{OK: true, Data: files}
}

// backupPrefixes are the three archive "kinds" #1407 retention applies to,
// matching resolveBackupPath/resolveConfigBackupPath's generated filenames.
// Retention is counted per kind so a burst of incremental backups can't
// evict full backups (or vice versa) — any other file in backup_dir
// (manually placed, or from an unrelated tool) is never touched.
var backupPrefixes = []string{"dansal-backup-", "dansal-incremental-", "dansal-config-backup-"}

// isBackupArchiveName reports whether name is a dansal-generated backup
// archive — plaintext (.tar.gz) or, since #1492, encrypted in place
// (.tar.gz.enc). Shared by listBackups and pruneBackups so both recognize
// an encrypted nightly backup identically.
func isBackupArchiveName(name string) bool {
	return strings.HasSuffix(name, ".tar.gz") || strings.HasSuffix(name, ".tar.gz.enc") ||
		strings.HasSuffix(name, ".tar.zst") || strings.HasSuffix(name, ".tar.zst.age") || strings.HasSuffix(name, ".tar.zst.enc")
}

// encryptBackupInPlace (#1492, compliance G13) encrypts the plaintext
// archive at plainPath using the raw contents of keyFile as the key
// material, writing plainPath+".enc" and removing the plaintext. keyFile is
// a static secret (not a human-typed password) so the nightly/scheduled
// backup can run unattended; feeding it through the same PBKDF2-based
// EncryptFile as password-backup keeps both encrypted archive flavors
// readable by the same password-restore.
func encryptBackupInPlace(plainPath, keyFile string) (string, error) {
	key, err := os.ReadFile(keyFile)
	if err != nil {
		return "", fmt.Errorf("read backup_encryption_key_file: %w", err)
	}
	key = []byte(strings.TrimSpace(string(key)))
	if len(key) == 0 {
		return "", fmt.Errorf("backup_encryption_key_file %q is empty", keyFile)
	}

	encPath := plainPath + ".enc"
	if err := backupcrypt.EncryptFile(plainPath, encPath, key); err != nil {
		os.Remove(encPath)
		return "", err
	}
	if err := os.Remove(plainPath); err != nil {
		logging.Errorf("backup: encrypted %s but could not remove plaintext %s: %v", encPath, plainPath, err)
	}
	return encPath, nil
}

// pruneBackupsIfConfigured prunes backup_dir after a successful write at
// writtenPath, honoring the two guards #1407 requires: no-op when
// backup_keep is unset/0 (default: keep everything, matching pre-#1407
// behavior), and no-op when writtenPath isn't inside the configured
// backup_dir (an explicit --output elsewhere is a caller-managed location,
// never pruned).
func pruneBackupsIfConfigured(writtenPath string) {
	if conf() == nil || conf().Server.BackupKeep <= 0 || conf().Server.BackupDir == "" {
		return
	}
	if filepath.Clean(filepath.Dir(writtenPath)) != filepath.Clean(conf().Server.BackupDir) {
		return
	}
	pruneBackups(conf().Server.BackupDir, conf().Server.BackupKeep, filepath.Base(writtenPath))
}

// pruneBackups deletes old archives in dir, keeping the newest keep files
// of each kind in backupPrefixes. justWritten is always protected from
// deletion regardless of its mtime, so two archives landing in the same
// second (or any clock oddity) can never delete the backup that was just
// created by this very run.
func pruneBackups(dir string, keep int, justWritten string) {
	if keep <= 0 {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	removed, kept := 0, 0
	for _, prefix := range backupPrefixes {
		var files []backupFileInfo
		for _, e := range entries {
			if e.IsDir() || !strings.HasPrefix(e.Name(), prefix) || !isBackupArchiveName(e.Name()) {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			files = append(files, backupFileInfo{Name: e.Name(), ModTime: info.ModTime()})
		}
		sort.Slice(files, func(i, j int) bool { return files[i].ModTime.After(files[j].ModTime) })
		for i, f := range files {
			if i < keep || f.Name == justWritten {
				kept++
				continue
			}
			if rmErr := os.Remove(filepath.Join(dir, f.Name)); rmErr == nil {
				removed++
			}
		}
	}
	if removed > 0 {
		logging.Debugf("backup: pruned %d old archive(s), kept %d", removed, kept)
	}
}

func startScheduledBackup() {
	if conf() == nil || conf().Server.BackupIntervalHours <= 0 {
		return
	}
	interval := time.Duration(conf().Server.BackupIntervalHours) * time.Hour
	bg.Loop("scheduled backup", interval, false, func(context.Context) {
		resp := createModeBackup(modeBackupOpts{})
		if resp.OK {
			if r, ok := resp.Data.(backupResult); ok {
				logging.Infof("scheduled backup: %s (%s)", r.Path, fmtSize(r.Size))
			}
		} else {
			logging.Errorf("scheduled backup failed: %s", resp.Error)
		}
	})
}

func fmtSize(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}

func addDirToTar(tw *tar.Writer, srcDir, prefix string, since time.Time) error {
	return filepath.Walk(srcDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if info.IsDir() {
			return nil
		}
		if !since.IsZero() && !info.ModTime().After(since) {
			return nil
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil {
			return err
		}
		return addFileToTar(tw, path, filepath.Join(prefix, rel))
	})
}
