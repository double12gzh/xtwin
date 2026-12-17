package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"testing"
)

func TestEmbeddedMigrationsTrackedAndIdempotent(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()

	embedded, err := EmbeddedMigrationFiles()
	if err != nil {
		t.Fatalf("EmbeddedMigrationFiles failed: %v", err)
	}
	wantFiles := []string{
		migrationCore,
		migrationControlLoop,
		migrationUsage,
		migrationSessions,
		migrationReliability,
		migrationKnowledge,
		migrationAwaitingClues,
		migrationReviewVerdict,
		migrationScheduledActionExpiry,
		migrationTasksAuditFTS5,
		migrationSessionsInstructionsHash,
		migrationThreadSubscriptions,
		migrationSessionMemory,
		migrationMandatePause,
		migrationDeferredNotBefore,
		migrationAgentRuntimeOverrides,
		migrationForgeIssueLinks,
		migrationCardSessions,
		migrationScheduledActionsExec,
		migrationApprovalAllowRules,
	}
	if !reflect.DeepEqual(embedded, wantFiles) {
		t.Fatalf("embedded migration files mismatch: got %v, want %v", embedded, wantFiles)
	}

	st, err := Open(ctx, dataDir, "T", "AUTO", "echo")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	applied, err := st.AppliedMigrations(ctx)
	if err != nil {
		_ = st.Close()
		t.Fatalf("AppliedMigrations failed: %v", err)
	}
	if !reflect.DeepEqual(applied, wantFiles) {
		_ = st.Close()
		t.Fatalf("applied migrations mismatch: got %v, want %v", applied, wantFiles)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	// Re-opening the same database must be completely idempotent.
	st2, err := Open(ctx, dataDir, "T", "AUTO", "echo")
	if err != nil {
		t.Fatalf("re-Open failed: %v", err)
	}
	defer func() { _ = st2.Close() }()

	applied2, err := st2.AppliedMigrations(ctx)
	if err != nil {
		t.Fatalf("AppliedMigrations after re-Open failed: %v", err)
	}
	if !reflect.DeepEqual(applied2, wantFiles) {
		t.Fatalf("applied migrations after re-Open mismatch: got %v, want %v", applied2, wantFiles)
	}
}

func TestLegacyCoreSchemaUpgradesAdditiveColumns(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "xtwin.db")

	// Seed an older v1 core database missing gate_state.radar_mode and tasks.{repo,pr_number,pr_url,worktree,source_ref}.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	_, err = rawDB.ExecContext(ctx, `
CREATE TABLE gate_state (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	mode TEXT NOT NULL,
	paused INTEGER NOT NULL DEFAULT 0,
	executor_type TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	updated_by TEXT NOT NULL DEFAULT 'system'
);
INSERT INTO gate_state (id, mode, paused, executor_type, updated_at, updated_by)
VALUES (1, 'MANUAL', 0, 'openai', '2026-11-01T00:00:00Z', 'legacy');

CREATE TABLE tasks (
	id TEXT PRIMARY KEY,
	title TEXT NOT NULL,
	agent_name TEXT NOT NULL,
	status TEXT NOT NULL,
	channel TEXT NOT NULL DEFAULT '',
	external_id TEXT NOT NULL DEFAULT '',
	request_id TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
INSERT INTO tasks (id, title, agent_name, status, created_at, updated_at)
VALUES ('T-001', 'Legacy task', 'assistant', 'open', '2026-11-01T00:00:00Z', '2026-11-01T00:00:00Z');
`)
	_ = rawDB.Close()
	if err != nil {
		t.Fatalf("seed legacy core DB: %v", err)
	}

	st, err := Open(ctx, dataDir, "T", "AUTO", "echo")
	if err != nil {
		t.Fatalf("Open legacy core DB failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	gs, err := st.GetGateState(ctx)
	if err != nil {
		t.Fatalf("GetGateState failed: %v", err)
	}
	if gs.Mode != "MANUAL" || gs.ExecutorType != "openai" || gs.RadarMode != "DM_DRAFT" {
		t.Fatalf("unexpected upgraded gate_state: %+v", gs)
	}

	if err := st.UpdateTaskStatus(ctx, "T-001", TaskStatusPROpen, "org/repo", 42, "https://example.com/pr/42", "/tmp/wt"); err != nil {
		t.Fatalf("UpdateTaskStatus on upgraded legacy task failed: %v", err)
	}
	tasks, err := st.ListTasksByStatus(ctx, TaskStatusPROpen, 10)
	if err != nil {
		t.Fatalf("ListTasksByStatus failed: %v", err)
	}
	if len(tasks) != 1 || tasks[0].ID != "T-001" || tasks[0].Repo != "org/repo" || tasks[0].PRNumber != 42 {
		t.Fatalf("unexpected upgraded tasks: %+v", tasks)
	}
}

func TestLegacySessionsSchemaUpgradesInstructionsHash(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "xtwin.db")

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	_, err = rawDB.ExecContext(ctx, `
CREATE TABLE schema_migrations (
	version TEXT PRIMARY KEY,
	applied_at TEXT NOT NULL
);
INSERT INTO schema_migrations (version, applied_at) VALUES ('004_sessions.sql', '2026-11-01T00:00:00Z');

CREATE TABLE agent_sessions (
	session_key TEXT PRIMARY KEY,
	executor TEXT NOT NULL,
	agent_name TEXT NOT NULL,
	session_id TEXT NOT NULL,
	cwd TEXT NOT NULL DEFAULT '',
	turn_count INTEGER NOT NULL DEFAULT 0,
	updated_at TEXT NOT NULL
);
INSERT INTO agent_sessions (session_key, executor, agent_name, session_id, cwd, turn_count, updated_at)
VALUES ('pi:cli:t1:dev', 'pi', 'dev', 'sess-legacy-1', '/tmp/ws', 3, '2026-11-01T00:00:00Z');
`)
	_ = rawDB.Close()
	if err != nil {
		t.Fatalf("seed legacy agent_sessions DB: %v", err)
	}

	st, err := Open(ctx, dataDir, "T", "AUTO", "pi")
	if err != nil {
		t.Fatalf("Open legacy sessions DB failed: %v", err)
	}

	legacy, found, err := st.GetSession(ctx, "pi:cli:t1:dev")
	if err != nil || !found {
		_ = st.Close()
		t.Fatalf("GetSession on upgraded legacy row failed: found=%v err=%v", found, err)
	}
	if legacy.SessionID != "sess-legacy-1" || legacy.TurnCount != 3 || legacy.InstructionsHash != "" {
		_ = st.Close()
		t.Fatalf("unexpected upgraded legacy session: %+v", legacy)
	}

	if err := st.UpsertSession(ctx, AgentSession{
		SessionKey:       "pi:cli:t1:dev",
		Executor:         "pi",
		AgentName:        "dev",
		SessionID:        "sess-legacy-1",
		CWD:              "/tmp/ws",
		InstructionsHash: "abc123",
	}); err != nil {
		_ = st.Close()
		t.Fatalf("UpsertSession with instructions_hash failed: %v", err)
	}
	updated, found, err := st.GetSession(ctx, "pi:cli:t1:dev")
	if err != nil || !found || updated.InstructionsHash != "abc123" || updated.TurnCount != 4 {
		_ = st.Close()
		t.Fatalf("unexpected updated session: %+v found=%v err=%v", updated, found, err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	// Re-opening must remain idempotent and preserve instructions_hash.
	st2, err := Open(ctx, dataDir, "T", "AUTO", "pi")
	if err != nil {
		t.Fatalf("re-Open failed: %v", err)
	}
	defer func() { _ = st2.Close() }()
	afterReopen, found, err := st2.GetSession(ctx, "pi:cli:t1:dev")
	if err != nil || !found || afterReopen.InstructionsHash != "abc123" {
		t.Fatalf("expected persisted instructions_hash after re-Open, got %+v found=%v err=%v", afterReopen, found, err)
	}
}

func TestAgentRuntimeOverridesCRUDAndRestartPersistence(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := Open(ctx, dataDir, "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := st.SetAgentAutoReplyOverride(ctx, "triage", "on", "owner-1"); err != nil {
		t.Fatalf("SetAgentAutoReplyOverride(on) failed: %v", err)
	}
	if _, err := st.SetAgentAutoReplyOverride(ctx, "ops", "off", "owner-1"); err != nil {
		t.Fatalf("SetAgentAutoReplyOverride(off) failed: %v", err)
	}
	items, err := st.ListAgentRuntimeOverrides(ctx)
	if err != nil || len(items) != 2 {
		t.Fatalf("expected 2 overrides, got %#v err=%v", items, err)
	}
	_ = st.Close()

	// Re-open database -> overrides persist across restart.
	st2, err := Open(ctx, dataDir, "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st2.Close() }()

	gotTriage, found, err := st2.GetAgentRuntimeOverride(ctx, "TRIAGE")
	if err != nil || !found {
		t.Fatalf("expected triage override persisted across restart, found=%v err=%v", found, err)
	}
	if allowed, explicit := gotTriage.AutoReplyPolicy(); !explicit || !allowed {
		t.Fatalf("expected explicit true policy, got allowed=%v explicit=%v", allowed, explicit)
	}

	// Reset clears the override row.
	if _, err := st2.SetAgentAutoReplyOverride(ctx, "triage", "reset", "owner-1"); err != nil {
		t.Fatalf("reset failed: %v", err)
	}
	if _, found, err := st2.GetAgentRuntimeOverride(ctx, "triage"); err != nil || found {
		t.Fatalf("expected reset override cleared, found=%v err=%v", found, err)
	}
}

func TestForgeIssueLinksStoreCRUDAndIdempotency(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, t.TempDir(), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	l1, err := st.UpsertForgeIssueLink(ctx, ForgeIssueLink{
		TaskID:         "T-10",
		RepoKey:        "acme-app",
		ForgeKind:      "gitlab",
		Owner:          "acme",
		Repo:           "app",
		IssueNumber:    42,
		IssueURL:       "https://gitlab.example.com/acme/app/-/issues/42",
		IdempotencyKey: "inc-42",
		Status:         "opened",
	})
	if err != nil || l1.ID == "" || l1.IssueNumber != 42 {
		t.Fatalf("UpsertForgeIssueLink failed: l1=%+v err=%v", l1, err)
	}

	// Re-upserting with the same (repo_key, idempotency_key) reuses the exact record idempotently.
	l2, err := st.UpsertForgeIssueLink(ctx, ForgeIssueLink{
		RepoKey:        "acme-app",
		IssueNumber:    42,
		IdempotencyKey: "inc-42",
		Status:         "closed",
	})
	if err != nil || l2.ID != l1.ID || l2.Status != "closed" {
		t.Fatalf("expected idempotent update on same idempotency_key, l2=%+v err=%v", l2, err)
	}

	got, found, err := st.GetForgeIssueLinkByIdempotencyKey(ctx, "acme-app", "inc-42")
	if err != nil || !found || got.Status != "closed" {
		t.Fatalf("GetForgeIssueLinkByIdempotencyKey failed: got=%+v found=%v err=%v", got, found, err)
	}
	byTask, err := st.ListForgeIssueLinksByTask(ctx, "T-10")
	if err != nil || len(byTask) != 1 || byTask[0].ID != l1.ID {
		t.Fatalf("ListForgeIssueLinksByTask failed: byTask=%+v err=%v", byTask, err)
	}
}
