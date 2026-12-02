package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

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
