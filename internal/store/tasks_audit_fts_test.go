package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

func TestTasksAuditFTS5BackfillAndBM25Ranking(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "xtwin.db")

	// Seed a pre-010 database containing existing tasks and audit_logs rows without tasks_fts/audit_logs_fts.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = rawDB.ExecContext(ctx, `
CREATE TABLE schema_migrations (version TEXT PRIMARY KEY, applied_at TEXT NOT NULL);
CREATE TABLE gate_state (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	mode TEXT NOT NULL,
	paused INTEGER NOT NULL DEFAULT 0,
	executor_type TEXT NOT NULL,
	radar_mode TEXT NOT NULL DEFAULT 'DM_DRAFT',
	updated_at TEXT NOT NULL,
	updated_by TEXT NOT NULL DEFAULT 'system'
);
CREATE TABLE tasks (
	id TEXT PRIMARY KEY,
	title TEXT NOT NULL,
	agent_name TEXT NOT NULL,
	status TEXT NOT NULL,
	channel TEXT NOT NULL DEFAULT '',
	external_id TEXT NOT NULL DEFAULT '',
	request_id TEXT NOT NULL DEFAULT '',
	repo TEXT NOT NULL DEFAULT '',
	pr_number INTEGER NOT NULL DEFAULT 0,
	pr_url TEXT NOT NULL DEFAULT '',
	worktree TEXT NOT NULL DEFAULT '',
	source_ref TEXT NOT NULL DEFAULT '',
	hop_count INTEGER NOT NULL DEFAULT 0,
	coder_agent TEXT NOT NULL DEFAULT '',
	reviewed_by TEXT NOT NULL DEFAULT '',
	review_sha TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE TABLE audit_logs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	request_id TEXT NOT NULL DEFAULT '',
	actor TEXT NOT NULL,
	action TEXT NOT NULL,
	target TEXT NOT NULL,
	status TEXT NOT NULL,
	summary TEXT NOT NULL,
	duration_ms INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL
);
INSERT INTO tasks (id, title, agent_name, status, repo, created_at, updated_at) VALUES
	('T-001', 'Fix HTTP-502 bad gateway in worktree_gc', 'sre-bot', 'merged', 'edge-gateway', '2026-11-01T00:00:00Z', '2026-11-01T00:00:00Z'),
	('T-002', 'Minor typo in README for edge-gateway', 'docs-bot', 'closed', 'edge-gateway', '2026-11-02T00:00:00Z', '2026-11-02T00:00:00Z');
INSERT INTO audit_logs (request_id, actor, action, target, status, summary, duration_ms, created_at) VALUES
	('req-legacy-1', 'sre-bot', 'forge.pr_reconcile', 'T-001', 'merged', 'reconciled HTTP-502 worktree_gc panic', 12, '2026-11-01T00:01:00Z');
`)
	_ = rawDB.Close()
	if err != nil {
		t.Fatalf("seed legacy DB failed: %v", err)
	}

	st, err := Open(ctx, dataDir, "T", "AUTO", "echo")
	if err != nil {
		t.Fatalf("Open migrated DB failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Backfilled task should match hyphenated/underscored error tokens with positive BM25 score.
	taskMatches, err := st.SearchTasksFTS(ctx, "HTTP-502 worktree_gc", TaskSearchFilter{Limit: 10})
	if err != nil {
		t.Fatalf("SearchTasksFTS failed: %v", err)
	}
	if len(taskMatches) != 1 || taskMatches[0].Task.ID != "T-001" || taskMatches[0].Score <= 0 {
		t.Fatalf("expected backfilled T-001 match with positive BM25 score, got %+v", taskMatches)
	}

	// Title match (weight 6) should outrank repo-only match (weight 3) when searching "edge-gateway" + "bad gateway".
	ranked, err := st.SearchTasksFTS(ctx, "bad gateway edge-gateway", TaskSearchFilter{Limit: 10})
	if err != nil || len(ranked) < 2 || ranked[0].Task.ID != "T-001" {
		t.Fatalf("expected T-001 to outrank T-002 by BM25 weight, got %+v err=%v", ranked, err)
	}

	// Backfilled audit log should match cleanly.
	auditMatches, err := st.SearchAuditsFTS(ctx, "worktree-gc HTTP_502", AuditSearchFilter{Limit: 10})
	if err != nil {
		t.Fatalf("SearchAuditsFTS failed: %v", err)
	}
	if len(auditMatches) != 1 || auditMatches[0].Audit.Target != "T-001" || auditMatches[0].Score <= 0 {
		t.Fatalf("expected backfilled audit match for T-001, got %+v", auditMatches)
	}
}
