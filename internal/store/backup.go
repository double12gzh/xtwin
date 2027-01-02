package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/double12gzh/xtwin/internal/store/sqlcgen"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

const (
	defaultBackupKeep = 14
	backupFilePrefix  = "xtwin-backup-"
	backupFileSuffix  = ".db"
	sqliteHeaderMagic = "SQLite format 3\x00"
	sqliteCorruptCode = 11
	sqliteNotADBCode  = 26
)

var (
	corruptSnapMu    sync.Mutex
	corruptSnappedAt = make(map[string]string)
)

// IsSQLiteCorruptError reports whether err represents SQLITE_CORRUPT (11) or SQLITE_NOTADB (26).
func IsSQLiteCorruptError(err error) bool {
	if err == nil {
		return false
	}
	var sqlErr interface{ Code() int }
	if errors.As(err, &sqlErr) {
		base := sqlErr.Code() & 0xff
		if base == sqliteCorruptCode || base == sqliteNotADBCode {
			return true
		}
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database disk image is malformed") ||
		strings.Contains(msg, "file is not a database") ||
		strings.Contains(msg, "sqlite_corrupt") ||
		strings.Contains(msg, "sqlite_notadb")
}

func inspectExistingSQLiteHeader(dbPath string) error {
	info, err := os.Lstat(dbPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return errcode.ErrInternal.Wrap(err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return errcode.ErrStoreCorrupt.WithMsg(fmt.Sprintf("sqlite path %s must not be a symlink", dbPath))
	}
	if info.Size() == 0 {
		return nil
	}
	if info.Size() < int64(len(sqliteHeaderMagic)) {
		_, _ = snapshotCorruptSQLiteFile(dbPath)
		return errcode.ErrStoreCorrupt.WithMsg(fmt.Sprintf("file is not a database (truncated sqlite header at %s)", dbPath))
	}
	f, err := os.Open(dbPath) // #nosec G304 -- lstat-verified regular sqlite file path
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	hdr := make([]byte, len(sqliteHeaderMagic))
	_, readErr := io.ReadFull(f, hdr)
	_ = f.Close()
	if readErr != nil || !bytes.Equal(hdr, []byte(sqliteHeaderMagic)) {
		_, _ = snapshotCorruptSQLiteFile(dbPath)
		return errcode.ErrStoreCorrupt.WithMsg(fmt.Sprintf("file is not a database (invalid sqlite header at %s)", dbPath))
	}
	return nil
}

func snapshotCorruptSQLiteFile(dbPath string) (string, error) {
	cleanDB := filepath.Clean(dbPath)
	info, err := os.Lstat(cleanDB)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return "", err
	}

	corruptSnapMu.Lock()
	defer corruptSnapMu.Unlock()

	sig := fmt.Sprintf("%d:%d", info.Size(), info.ModTime().UnixNano())
	if prev, ok := corruptSnappedAt[cleanDB]; ok && prev == sig {
		return "", nil
	}

	destPath := fmt.Sprintf("%s.corrupt.%d", cleanDB, time.Now().UTC().Unix())
	if _, lErr := os.Lstat(destPath); lErr == nil {
		destPath = fmt.Sprintf("%s.corrupt.%d", cleanDB, time.Now().UTC().UnixNano())
	}
	if _, lErr := os.Lstat(destPath); lErr == nil {
		return "", nil
	}

	src, err := os.Open(cleanDB) // #nosec G304 -- lstat-verified regular file
	if err != nil {
		return "", err
	}
	defer src.Close()

	dst, err := os.OpenFile(destPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- forensic snapshot sibling
	if err != nil {
		return "", err
	}
	if _, cpErr := io.Copy(dst, src); cpErr != nil {
		_ = dst.Close()
		_ = os.Remove(destPath)
		return "", cpErr
	}
	if closeErr := dst.Close(); closeErr != nil {
		_ = os.Remove(destPath)
		return "", closeErr
	}
	corruptSnappedAt[cleanDB] = sig
	return destPath, nil
}

// VerifyIntegrity runs PRAGMA integrity_check on the live SQLite database, snapshotting a forensic copy on corruption.
func (s *Store) VerifyIntegrity(ctx context.Context) error {
	db, err := s.openDB()
	if err != nil {
		return errcode.ErrConfigInvalid.WithMsg("sqlite store is not open")
	}
	return verifyIntegrityDB(ctx, db, s.dbPath)
}

func verifyIntegrityDB(ctx context.Context, db *sql.DB, dbPath string) error {
	if db == nil {
		return errcode.ErrConfigInvalid.WithMsg("sqlite store is not open")
	}
	var verdict string
	err := db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&verdict)
	if err != nil {
		if IsSQLiteCorruptError(err) {
			_, _ = snapshotCorruptSQLiteFile(dbPath)
			return errcode.ErrStoreCorrupt.WithMsg(fmt.Sprintf("sqlite integrity check failed at %s", dbPath)).Wrap(err)
		}
		return errcode.ErrInternal.Wrap(err)
	}
	if !strings.EqualFold(strings.TrimSpace(verdict), "ok") {
		_, _ = snapshotCorruptSQLiteFile(dbPath)
		return errcode.ErrStoreCorrupt.WithMsg(fmt.Sprintf("sqlite integrity_check reported: %s", verdict))
	}
	return nil
}

// Backup performs an online VACUUM INTO snapshot into destDir (0600, symlink-guarded),
// verifies PRAGMA integrity_check on the produced backup, and prunes older backups keeping newest keep.
func (s *Store) Backup(ctx context.Context, destDir string, keep int) (BackupResult, error) {
	db, err := s.openDB()
	if err != nil {
		return BackupResult{}, errcode.ErrConfigInvalid.WithMsg("sqlite store is not open")
	}
	if keep <= 0 {
		keep = defaultBackupKeep
	}
	targetDir := strings.TrimSpace(destDir)
	if targetDir == "" {
		targetDir = filepath.Join(filepath.Dir(s.dbPath), "backups")
	}
	absDir, err := filepath.Abs(targetDir)
	if err != nil {
		return BackupResult{}, errcode.ErrParamInvalid.Wrap(err)
	}

	if info, lErr := os.Lstat(absDir); lErr == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return BackupResult{}, errcode.ErrParamInvalid.WithMsg("backup destination must be a real directory, not a symlink or file")
		}
	} else if errors.Is(lErr, os.ErrNotExist) {
		if pInfo, pErr := os.Lstat(filepath.Dir(absDir)); pErr == nil && pInfo.Mode()&os.ModeSymlink != 0 {
			return BackupResult{}, errcode.ErrParamInvalid.WithMsg("backup destination parent must not be a symlink")
		}
		if mkErr := os.MkdirAll(absDir, 0o750); mkErr != nil {
			return BackupResult{}, errcode.ErrInternal.Wrap(mkErr)
		}
	} else {
		return BackupResult{}, errcode.ErrInternal.Wrap(lErr)
	}

	now := time.Now().UTC()
	var backupPath string
	for attempt := 0; attempt < 16; attempt++ {
		candTime := now.Add(time.Duration(attempt) * time.Nanosecond)
		fileName := fmt.Sprintf("%s%s%s", backupFilePrefix, candTime.Format("20060102T150405.000000000Z"), backupFileSuffix)
		candPath := filepath.Join(absDir, fileName)
		if _, lErr := os.Lstat(candPath); errors.Is(lErr, os.ErrNotExist) {
			backupPath = candPath
			now = candTime
			break
		}
	}
	if backupPath == "" {
		return BackupResult{}, errcode.ErrInternal.WithMsg("backup target file already exists")
	}

	if _, vacErr := db.ExecContext(ctx, `VACUUM INTO ?`, backupPath); vacErr != nil {
		_ = os.Remove(backupPath)
		if IsSQLiteCorruptError(vacErr) {
			_, _ = snapshotCorruptSQLiteFile(s.dbPath)
			return BackupResult{}, errcode.ErrStoreCorrupt.WithMsg("sqlite corruption detected during VACUUM INTO backup").Wrap(vacErr)
		}
		return BackupResult{}, errcode.ErrInternal.WithMsg("sqlite VACUUM INTO failed").Wrap(vacErr)
	}
	if chmodErr := os.Chmod(backupPath, 0o600); chmodErr != nil {
		_ = os.Remove(backupPath)
		return BackupResult{}, errcode.ErrInternal.Wrap(chmodErr)
	}
	if verifyErr := ValidateSQLiteBackupFile(ctx, backupPath); verifyErr != nil {
		_ = os.Remove(backupPath)
		return BackupResult{}, verifyErr
	}

	statInfo, err := os.Lstat(backupPath)
	if err != nil {
		return BackupResult{}, errcode.ErrInternal.Wrap(err)
	}

	keptCount, pruned, err := pruneBackupFiles(absDir, keep)
	if err != nil {
		return BackupResult{}, err
	}

	return BackupResult{
		BackupPath:  backupPath,
		SizeBytes:   statInfo.Size(),
		Kept:        keptCount,
		PrunedFiles: pruned,
		CreatedAt:   now.Format(time.RFC3339),
	}, nil
}

// Restore validates srcFile is a regular, non-corrupt SQLite file before atomically replacing s.dbPath and reopening s.db.
func (s *Store) Restore(ctx context.Context, srcFile string) error {
	if s == nil || strings.TrimSpace(s.dbPath) == "" {
		return errcode.ErrConfigInvalid.WithMsg("sqlite store is not initialized")
	}
	if err := ValidateSQLiteBackupFile(ctx, srcFile); err != nil {
		return err
	}

	unlock := acquireOpenLock(s.dbPath)
	defer unlock()

	s.dbMu.Lock()
	defer s.dbMu.Unlock()

	if s.controlReadDB != nil {
		_ = s.controlReadDB.Close()
		s.controlReadDB = nil
		s.controlReadQueries = nil
	}
	if s.readDB != nil {
		_ = s.readDB.Close()
		s.readDB = nil
		s.readQueries = nil
	}
	if s.db != nil {
		_ = s.db.Close()
		s.db = nil
		s.queries = nil
	}

	if err := replaceSQLiteFileAtomically(srcFile, s.dbPath); err != nil {
		return err
	}

	dsn := sqliteWriteDSN(s.dbPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	db.SetMaxOpenConns(1)
	q := sqlcgen.New(&corruptDetectingDBTX{db: db, dbPath: s.dbPath})
	if err := verifyIntegrityDB(ctx, db, s.dbPath); err != nil {
		_ = db.Close()
		return err
	}
	if err := migrateDB(ctx, db, q, "", ""); err != nil {
		_ = db.Close()
		return err
	}
	readDB, err := openSQLiteReadPool(s.dbPath)
	if err != nil {
		_ = db.Close()
		return err
	}
	controlReadDB, err := openSQLiteControlReadPool(s.dbPath)
	if err != nil {
		_ = readDB.Close()
		_ = db.Close()
		return err
	}
	s.db = db
	s.queries = q
	s.readDB = readDB
	s.readQueries = sqlcgen.New(&corruptDetectingDBTX{db: readDB, dbPath: s.dbPath})
	s.controlReadDB = controlReadDB
	s.controlReadQueries = sqlcgen.New(&corruptDetectingDBTX{db: controlReadDB, dbPath: s.dbPath})
	return nil
}

// RestoreSQLiteDatabaseFile validates srcFile and atomically replaces `<dataDir>/xtwin.db` even when the existing DB is corrupt.
func RestoreSQLiteDatabaseFile(ctx context.Context, dataDir, srcFile string) (string, error) {
	if err := ValidateSQLiteBackupFile(ctx, srcFile); err != nil {
		return "", err
	}
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return "", errcode.ErrInternal.Wrap(err)
	}
	dbPath := filepath.Join(dataDir, "xtwin.db")
	unlock := acquireOpenLock(dbPath)
	defer unlock()

	_ = inspectExistingSQLiteHeader(dbPath)
	if err := replaceSQLiteFileAtomically(srcFile, dbPath); err != nil {
		return "", err
	}
	return dbPath, nil
}

// ValidateSQLiteBackupFile checks that srcFile is a regular non-symlink SQLite 3 database passing PRAGMA integrity_check.
func ValidateSQLiteBackupFile(ctx context.Context, srcFile string) error {
	trimmed := strings.TrimSpace(srcFile)
	if trimmed == "" {
		return errcode.ErrParamMissing.WithMsg("backup source file path is required")
	}
	absSrc, err := filepath.Abs(trimmed)
	if err != nil {
		return errcode.ErrParamInvalid.Wrap(err)
	}
	info, err := os.Lstat(absSrc)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("backup file %q does not exist", absSrc))
		}
		return errcode.ErrInternal.Wrap(err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return errcode.ErrParamInvalid.WithMsg("backup source must be a regular file, not a symlink or directory")
	}
	if info.Size() < int64(len(sqliteHeaderMagic)) {
		return errcode.ErrParamInvalid.WithMsg("backup source is not a valid SQLite database (truncated header)")
	}

	f, err := os.Open(absSrc) // #nosec G304 -- lstat-verified regular backup file
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	hdr := make([]byte, len(sqliteHeaderMagic))
	_, readErr := io.ReadFull(f, hdr)
	_ = f.Close()
	if readErr != nil || !bytes.Equal(hdr, []byte(sqliteHeaderMagic)) {
		return errcode.ErrParamInvalid.WithMsg("backup source is not a valid SQLite database")
	}

	chkDB, err := sql.Open("sqlite", fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(3000)", absSrc))
	if err != nil {
		return errcode.ErrParamInvalid.Wrap(err)
	}
	defer chkDB.Close()

	var verdict string
	if qErr := chkDB.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&verdict); qErr != nil {
		return errcode.ErrParamInvalid.WithMsg("backup source failed PRAGMA integrity_check").Wrap(qErr)
	}
	if !strings.EqualFold(strings.TrimSpace(verdict), "ok") {
		return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("backup source failed PRAGMA integrity_check: %s", verdict))
	}
	return nil
}

func replaceSQLiteFileAtomically(srcFile, destDBPath string) error {
	dir := filepath.Dir(destDBPath)
	if dInfo, err := os.Lstat(destDBPath); err == nil && dInfo.Mode()&os.ModeSymlink != 0 {
		return errcode.ErrStoreCorrupt.WithMsg("refusing to overwrite symlinked sqlite database path")
	}
	src, err := os.Open(srcFile) // #nosec G304 -- validated backup file
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	defer src.Close()

	tmp, err := os.CreateTemp(dir, ".xtwin-restore-*.tmp")
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if chmodErr := tmp.Chmod(0o600); chmodErr != nil {
		_ = tmp.Close()
		return errcode.ErrInternal.Wrap(chmodErr)
	}
	if _, cpErr := io.Copy(tmp, src); cpErr != nil {
		_ = tmp.Close()
		return errcode.ErrInternal.Wrap(cpErr)
	}
	if syncErr := tmp.Sync(); syncErr != nil {
		_ = tmp.Close()
		return errcode.ErrInternal.Wrap(syncErr)
	}
	if closeErr := tmp.Close(); closeErr != nil {
		return errcode.ErrInternal.Wrap(closeErr)
	}

	_ = os.Remove(destDBPath + "-wal")
	_ = os.Remove(destDBPath + "-shm")
	_ = os.Remove(destDBPath + "-journal")
	if renameErr := os.Rename(tmpName, destDBPath); renameErr != nil {
		return errcode.ErrInternal.Wrap(renameErr)
	}
	_ = os.Remove(destDBPath + "-wal")
	_ = os.Remove(destDBPath + "-shm")
	_ = os.Remove(destDBPath + "-journal")
	cleanup = false
	return nil
}

func pruneBackupFiles(absDir string, keep int) (int, []string, error) {
	entries, err := os.ReadDir(absDir)
	if err != nil {
		return 0, nil, errcode.ErrInternal.Wrap(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, backupFilePrefix) || !strings.HasSuffix(name, backupFileSuffix) {
			continue
		}
		full := filepath.Join(absDir, name)
		info, lErr := os.Lstat(full)
		if lErr != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			continue
		}
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		return names[i] > names[j]
	})
	if len(names) <= keep {
		return len(names), nil, nil
	}
	pruned := make([]string, 0, len(names)-keep)
	for _, oldName := range names[keep:] {
		full := filepath.Join(absDir, oldName)
		if rmErr := os.Remove(full); rmErr == nil {
			pruned = append(pruned, full)
		}
	}
	return keep, pruned, nil
}
