package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

func TestEmbeddedMigrationSkipsAlreadyAppliedVersion(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "gate.db")
	db, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, schemaMigrationsDDL); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, migrationCore, "sentinel",
	); err != nil {
		t.Fatal(err)
	}
	if err := execEmbeddedMigrationTx(ctx, tx, migrationCore, "test migration"); err != nil {
		t.Fatal(err)
	}
	var gateTables int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(1) FROM sqlite_master WHERE type = 'table' AND name = 'gate_state'`,
	).Scan(&gateTables); err != nil {
		t.Fatal(err)
	}
	if gateTables != 0 {
		t.Fatalf("expected applied migration to be skipped, but gate_state was created")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}

	// Control: without a recorded version the same file must execute.
	tx2, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx2.Rollback() }()
	if err := execEmbeddedMigrationTx(ctx, tx2, migrationCore, "test migration"); err != nil {
		t.Fatal(err)
	}
	if err := tx2.QueryRowContext(ctx,
		`SELECT COUNT(1) FROM sqlite_master WHERE type = 'table' AND name = 'gate_state'`,
	).Scan(&gateTables); err != nil {
		t.Fatal(err)
	}
	if gateTables != 1 {
		t.Fatalf("expected unapplied migration to execute, gate_state count=%d", gateTables)
	}
}
