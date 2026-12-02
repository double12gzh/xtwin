package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

func TestCLIStoreBackupRestoreAndDoctorSemanticExitCodes(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "store-ops-ws")
	if _, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatalf("init failed: %v", err)
	}
	if _, err := runCLIForTest(t, "task", "create", "--workspace", ws, "--title", "Critical task", "--agent", "assistant"); err != nil {
		t.Fatalf("task create failed: %v", err)
	}

	// 1. xtwin store backup creates verified SQLite backup.
	bkpDir := filepath.Join(ws, "backups")
	bkpOut, err := runCLIForTest(t, "store", "backup", "--workspace", ws, "--dir", bkpDir, "--keep", "5")
	if err != nil {
		t.Fatalf("store backup failed: %v\nout=%s", err, bkpOut)
	}
	entries, err := os.ReadDir(bkpDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 backup file, got %v err=%v", entries, err)
	}
	bkpFile := filepath.Join(bkpDir, entries[0].Name())

	// 2. Corrupt xtwin.db -> doctor returns ExitCode 3 + creates forensic snapshot; xtwin store restore recovers cleanly!
	dbPath := filepath.Join(ws, "data", "xtwin.db")
	if err := os.WriteFile(dbPath, []byte("CORRUPT_SQLITE_BYTES_NOT_A_DB_HEADER"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, docErr := runCLIForTest(t, "doctor", "--workspace", ws)
	if docErr == nil {
		t.Fatal("expected doctor to fail on corrupted xtwin.db")
	}
	var ec *errcode.ErrCode
	if !errors.As(docErr, &ec) || ec.EffectiveExitCode() != 3 {
		t.Fatalf("expected doctor corruption failure ExitCode=3, got %v", docErr)
	}

	resOut, err := runCLIForTest(t, "store", "restore", "--workspace", ws, bkpFile)
	if err != nil {
		t.Fatalf("store restore failed on corrupted workspace: %v\nout=%s", err, resOut)
	}
	docAfter, err := runCLIForTest(t, "doctor", "--workspace", ws)
	if err != nil || !strings.Contains(docAfter, `"healthy"`) {
		t.Fatalf("expected healthy doctor after restore, got err=%v\n%s", err, docAfter)
	}

	// 2b. Uncertain Outbox effect -> doctor returns ExitError with Code=2 while still emitting JSON!
	stLive, err := store.Open(context.Background(), filepath.Join(ws, "data"), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	eff, _, err := stLive.ReserveEffect(context.Background(), "channel.send", "doc-exit2-key", "{}", 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stLive.FinalizeEffect(context.Background(), eff.ID, store.EffectStatusUnknown, "timeout"); err != nil {
		t.Fatal(err)
	}
	_ = stLive.Close()

	docOut2, docErr2 := runCLIForTest(t, "doctor", "--workspace", ws)
	var exitErr2 *ExitError
	if !errors.As(docErr2, &exitErr2) || exitErr2.Code != 2 || !strings.Contains(docOut2, `"exit_code": 2`) {
		t.Fatalf("expected doctor ExitError Code=2 on uncertain outbox effect, got err=%v out=%s", docErr2, docOut2)
	}

	// 3. PostgreSQL workspace rejects xtwin store backup with ErrConfigInvalid + pg_dump hint!
	pgWS := filepath.Join(t.TempDir(), "pg-ws")
	if _, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", pgWS); err != nil {
		t.Fatal(err)
	}
	pgCfg := `version: "1"
preset: team
workspace:
  name: pg-ws
  task_id_prefix: T
  data_dir: data
  log_dir: logs
  plugins_dir: plugins
store:
  driver: postgres
  dsn_env: XTWIN_POSTGRES_DSN
identity:
  display_name: XTwin
  reply_prefix: "[XTwin]"
gate:
  mode: AUTO
roles:
  default: assistant
agents:
  assistant:
    route_prefix: /ask
executor:
  type: echo
`
	if err := os.WriteFile(filepath.Join(pgWS, "config.yaml"), []byte(pgCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	_, pgErr := runCLIForTest(t, "store", "backup", "--workspace", pgWS)
	if !errors.Is(pgErr, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid on postgres store backup, got %v", pgErr)
	}
	var pgEC *errcode.ErrCode
	if !errors.As(pgErr, &pgEC) || !strings.Contains(pgEC.ActionHint, "pg_dump") {
		t.Fatalf("expected pg_dump ActionHint on postgres store backup, got %#v", pgEC)
	}
}
