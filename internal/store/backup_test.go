package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

func OpenRawSQLiteForTest(path string) (*sql.DB, error) {
	return sql.Open("sqlite", "file:"+path)
}

func TestSQLiteOnlineBackupRestoreAndCorruptionSnapshot(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	backupDir := filepath.Join(tmp, "backups")

	st, err := Open(ctx, dataDir, "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	var lb LocalBackupable = st

	task1, err := st.CreateTask(ctx, "Before backup", "assistant", TaskStatusOpen, "cli", "", "req-bkp-1")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Create 3 backups with keep=2 -> oldest pruned, 0600 permissions, integrity verified.
	var lastRes BackupResult
	for i := 0; i < 3; i++ {
		res, bErr := lb.Backup(ctx, backupDir, 2)
		if bErr != nil {
			t.Fatalf("Backup #%d failed: %v", i+1, bErr)
		}
		lastRes = res
	}
	entries, err := os.ReadDir(backupDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected keep=2 to retain 2 backups, got %d", len(entries))
	}
	info, err := os.Lstat(lastRes.BackupPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 mode on backup file, got %v err=%v", info.Mode().Perm(), err)
	}

	// Reject symlink backupDir.
	symDir := filepath.Join(tmp, "sym-backups")
	if err := os.Symlink(backupDir, symDir); err != nil {
		t.Fatal(err)
	}
	if _, err := lb.Backup(ctx, symDir, 2); err == nil {
		t.Fatal("expected Backup into symlink directory to be rejected")
	}

	// 2. Mutate live DB, then Restore from backup -> post-backup task disappears, pre-backup task preserved!
	if _, err := st.CreateTask(ctx, "After backup", "assistant", TaskStatusOpen, "cli", "", "req-bkp-2"); err != nil {
		t.Fatal(err)
	}
	badSrc := filepath.Join(tmp, "not-a-db.db")
	if err := os.WriteFile(badSrc, []byte("not a valid sqlite database"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := lb.Restore(ctx, badSrc); err == nil {
		t.Fatal("expected Restore from non-SQLite file to fail closed")
	}

	if err := lb.Restore(ctx, lastRes.BackupPath); err != nil {
		t.Fatalf("Restore failed: %v", err)
	}
	tasks, err := st.ListTasks(ctx, 10)
	if err != nil || len(tasks) != 1 || tasks[0].ID != task1.ID {
		t.Fatalf("expected restored DB to contain only %s, got %+v err=%v", task1.ID, tasks, err)
	}
	if err := lb.VerifyIntegrity(ctx); err != nil {
		t.Fatalf("VerifyIntegrity on restored DB failed: %v", err)
	}

	// 3. Corrupt the SQLite file on disk -> Open snapshots `<dbPath>.corrupt.<unix>` (0600) once and fails with ExitCode 3!
	dbPath := st.DBPath()
	_ = st.Close()
	if err := os.WriteFile(dbPath, []byte("CORRUPTED_NOT_SQLITE_HEADER_BYTES_1234567890"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, openErr := Open(ctx, dataDir, "T", "AUTO", "echo")
	if openErr == nil {
		t.Fatal("expected Open on corrupted SQLite file to fail")
	}
	var ec *errcode.ErrCode
	if !errors.As(openErr, &ec) || ec.EffectiveExitCode() != 3 {
		t.Fatalf("expected structured error with ExitCode=3 on corruption, got %v (type %T)", openErr, openErr)
	}

	dataEntries, err := os.ReadDir(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	var snapshots []string
	for _, e := range dataEntries {
		if strings.HasPrefix(e.Name(), "xtwin.db.corrupt.") {
			snapshots = append(snapshots, filepath.Join(dataDir, e.Name()))
		}
	}
	if len(snapshots) != 1 {
		t.Fatalf("expected exactly 1 forensic snapshot xtwin.db.corrupt.<unix>, got %v", snapshots)
	}
	snapInfo, err := os.Lstat(snapshots[0])
	if err != nil || snapInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions on forensic snapshot, got %v err=%v", snapInfo.Mode().Perm(), err)
	}
}

func TestLegacyAuditLogsMigrationAndMidQueryCorruptionSnapshot(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	// 1. Pre-create a legacy SQLite DB whose audit_logs table lacks request_id; Open must migrate cleanly!
	legacyDir := filepath.Join(tmp, "legacy")
	if err := os.MkdirAll(legacyDir, 0o750); err != nil {
		t.Fatal(err)
	}
	legacyDBPath := filepath.Join(legacyDir, "xtwin.db")
	rawLegacy, err := OpenRawSQLiteForTest(legacyDBPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = rawLegacy.ExecContext(ctx, `
		CREATE TABLE audit_logs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			actor TEXT NOT NULL,
			action TEXT NOT NULL,
			target TEXT NOT NULL,
			status TEXT NOT NULL,
			summary TEXT NOT NULL,
			duration_ms INTEGER NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL
		);
	`)
	_ = rawLegacy.Close()
	if err != nil {
		t.Fatal(err)
	}
	migrated, err := Open(ctx, legacyDir, "T", "AUTO", "echo")
	if err != nil {
		t.Fatalf("expected legacy audit_logs DB without request_id to migrate cleanly, got %v", err)
	}
	_ = migrated.Close()

	// 2. Open a healthy SQLite DB, insert enough rows to span multiple B-tree pages, then corrupt page 2..N at runtime
	// while header (page 1) remains intact, and verify query-time SQLITE_CORRUPT snapshots .corrupt.<unix> with ExitCode=3!
	liveDir := filepath.Join(tmp, "live")
	st, err := Open(ctx, liveDir, "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	for i := 0; i < 120; i++ {
		if _, cErr := st.CreateTask(ctx, strings.Repeat("payload-task-", 25), "assistant", TaskStatusOpen, "cli", "", "req-p"); cErr != nil {
			t.Fatal(cErr)
		}
	}
	// Checkpoint WAL into main db file so B-tree pages reside in xtwin.db, then corrupt bytes after page 1 (4096..).
	_, _ = st.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	dbBytes, err := os.ReadFile(st.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	if len(dbBytes) <= 8192 {
		t.Fatalf("expected multi-page sqlite db (>8192 bytes), got %d", len(dbBytes))
	}
	for i := 4096; i < len(dbBytes); i++ {
		dbBytes[i] = 0xff
	}
	if err := os.WriteFile(st.DBPath(), dbBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	_, _ = st.db.ExecContext(ctx, `PRAGMA shrink_memory`)

	_, qErr := st.ListTasks(ctx, 200)
	if qErr == nil {
		t.Fatal("expected ListTasks on mid-file B-tree corrupted SQLite DB to fail")
	}
	var ec *errcode.ErrCode
	if !errors.As(qErr, &ec) || ec.EffectiveExitCode() != 3 {
		t.Fatalf("expected query-time SQLite corruption to return ExitCode=3 (ErrStoreCorrupt), got %v", qErr)
	}
	entries, _ := os.ReadDir(liveDir)
	snapCount := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "xtwin.db.corrupt.") {
			snapCount++
		}
	}
	if snapCount != 1 {
		t.Fatalf("expected 1 forensic .corrupt.<unix> snapshot on query-time corruption, got %d", snapCount)
	}
}
