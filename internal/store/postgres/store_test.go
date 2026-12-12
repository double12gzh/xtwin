package postgres

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/store/storetest"
)

func TestRedactDSN(t *testing.T) {
	cases := []struct {
		name      string
		input     string
		wantSub   string
		forbidSub string
	}{
		{
			name:      "url with password",
			input:     "postgres://xtwin_user:superSecret123@db.internal:5432/xtwin?sslmode=require",
			wantSub:   "REDACTED",
			forbidSub: "superSecret123",
		},
		{
			name:      "url with query password",
			input:     "postgresql://db.internal:5432/xtwin?user=xtwin&password=querySecret456",
			wantSub:   "REDACTED",
			forbidSub: "querySecret456",
		},
		{
			name:      "kv dsn with unquoted password",
			input:     "host=db.internal port=5432 user=xtwin password=kvSecret789 dbname=xtwin",
			wantSub:   "password=REDACTED",
			forbidSub: "kvSecret789",
		},
		{
			name:      "kv dsn with single quoted password",
			input:     "host=db.internal user=xtwin password='quoted secret!' dbname=xtwin",
			wantSub:   "password=REDACTED",
			forbidSub: "quoted secret!",
		},
		{
			name:      "empty",
			input:     "   ",
			wantSub:   "",
			forbidSub: "REDACTED",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactDSN(tc.input)
			if tc.wantSub != "" && !strings.Contains(got, tc.wantSub) {
				t.Fatalf("expected %q to contain %q", got, tc.wantSub)
			}
			if tc.forbidSub != "" && strings.Contains(got, tc.forbidSub) {
				t.Fatalf("expected %q NOT to leak %q", got, tc.forbidSub)
			}
		})
	}
}

func TestEmbeddedMigrationsAndOpenValidation(t *testing.T) {
	files, err := EmbeddedMigrationFiles()
	if err != nil {
		t.Fatalf("EmbeddedMigrationFiles failed: %v", err)
	}
	if len(files) < 2 || files[0] != "001_schema.sql" || files[1] != "002_deferred_lease.sql" {
		t.Fatalf("unexpected embedded postgres migrations: %v", files)
	}
	if files[len(files)-1] != "010_sessions_instructions_hash.sql" {
		t.Fatalf("expected latest postgres migration 010_sessions_instructions_hash.sql, got %v", files)
	}
	rawMig, readErr := embeddedMigrationsFS.ReadFile("sql/migrations/010_sessions_instructions_hash.sql")
	if readErr != nil {
		t.Fatalf("read 010_sessions_instructions_hash.sql: %v", readErr)
	}
	if !strings.Contains(string(rawMig), "ADD COLUMN IF NOT EXISTS instructions_hash TEXT NOT NULL DEFAULT ''") {
		t.Fatalf("expected idempotent instructions_hash migration, got %q", string(rawMig))
	}

	ctx := context.Background()
	if _, err := Open(ctx, Options{}); err == nil {
		t.Fatal("expected Open with empty DSN to fail")
	}
	if _, err := Open(ctx, Options{
		DSN:           "postgres://localhost:5432/xtwin",
		NotifyChannel: "xtwin_events; DROP TABLE tasks;--",
	}); err == nil {
		t.Fatal("expected Open with invalid notify_channel to fail")
	}
}

func TestLivePostgresConformance(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("XTWIN_TEST_POSTGRES_DSN"))
	if dsn == "" {
		t.Skip("set XTWIN_TEST_POSTGRES_DSN to run live PostgreSQL conformance tests")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	st, err := Open(ctx, Options{
		DSN:              dsn,
		TaskIDPrefix:     "PG",
		DefaultGateMode:  "AUTO",
		DefaultExecutor:  "echo",
		DeferredLeaseTTL: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("postgres.Open failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	if st.BackendName() != "postgres" {
		t.Fatalf("expected BackendName postgres, got %q", st.BackendName())
	}
	if !strings.HasPrefix(st.BackendInfo(), "PostgreSQL ready at ") {
		t.Fatalf("unexpected BackendInfo: %q", st.BackendInfo())
	}
	applied, err := st.AppliedMigrations(ctx)
	if err != nil || len(applied) < 2 {
		t.Fatalf("expected applied migrations >= 2, got %v err=%v", applied, err)
	}

	storetest.RunRepositoryConformance(t, st)
}
