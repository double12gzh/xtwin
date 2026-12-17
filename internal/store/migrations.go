package store

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"sort"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

//go:embed sql/migrations/*.sql
var embeddedMigrationsFS embed.FS

const (
	migrationCore                     = "001_core.sql"
	migrationControlLoop              = "002_control_loop.sql"
	migrationUsage                    = "003_usage.sql"
	migrationSessions                 = "004_sessions.sql"
	migrationReliability              = "005_reliability.sql"
	migrationKnowledge                = "006_knowledge.sql"
	migrationAwaitingClues            = "007_awaiting_clues.sql"
	migrationReviewVerdict            = "008_review_verdict.sql"
	migrationScheduledActionExpiry    = "009_scheduled_action_expiry.sql"
	migrationTasksAuditFTS5           = "010_tasks_audit_fts5.sql"
	migrationSessionsInstructionsHash = "011_sessions_instructions_hash.sql"
	migrationThreadSubscriptions      = "012_thread_subscriptions.sql"
	migrationSessionMemory            = "013_session_memory.sql"
	migrationMandatePause             = "014_mandate_pause.sql"
	migrationDeferredNotBefore        = "015_deferred_not_before.sql"
	migrationAgentRuntimeOverrides    = "016_agent_runtime_overrides.sql"
	migrationForgeIssueLinks          = "017_forge_issue_links.sql"
	migrationCardSessions             = "018_card_sessions.sql"
	migrationScheduledActionsExec     = "019_scheduled_actions_exec.sql"
	migrationApprovalAllowRules       = "020_approval_allow_rules.sql"
)

const schemaMigrationsDDL = `
CREATE TABLE IF NOT EXISTS schema_migrations (
	version TEXT PRIMARY KEY,
	applied_at TEXT NOT NULL
);
`

// EmbeddedMigrationFiles returns the sorted filenames of all embedded SQL migration files.
func EmbeddedMigrationFiles() ([]string, error) {
	entries, err := fs.ReadDir(embeddedMigrationsFS, "sql/migrations")
	if err != nil {
		return nil, errcode.ErrInternal.WithMsg("read embedded migrations failed").Wrap(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names, nil
}

// AppliedMigrations returns the sorted list of migration versions recorded in schema_migrations.
func (s *Store) AppliedMigrations(ctx context.Context) ([]string, error) {
	db, err := s.openDB()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT version FROM schema_migrations ORDER BY version ASC`)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	var versions []string
	for rows.Next() {
		var v string
		if scanErr := rows.Scan(&v); scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		versions = append(versions, v)
	}
	return versions, rows.Err()
}

func execEmbeddedMigrationTx(ctx context.Context, tx *sql.Tx, filename, errMsg string) error {
	if _, err := tx.ExecContext(ctx, schemaMigrationsDDL); err != nil {
		return errcode.ErrInternal.WithMsg(errMsg).Wrap(err)
	}
	var applied int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(1) FROM schema_migrations WHERE version = ?`, filename,
	).Scan(&applied); err != nil {
		return errcode.ErrInternal.WithMsg(errMsg).Wrap(err)
	}
	if applied > 0 {
		// Already applied: never replay the DDL, so a future non-idempotent
		// statement inside a migration file cannot brick startup.
		return nil
	}
	raw, err := embeddedMigrationsFS.ReadFile("sql/migrations/" + filename)
	if err != nil {
		return errcode.ErrInternal.WithMsg(fmt.Sprintf("%s: read %s", errMsg, filename)).Wrap(err)
	}
	if _, err := tx.ExecContext(ctx, string(raw)); err != nil {
		return errcode.ErrInternal.WithMsg(errMsg).Wrap(err)
	}
	if _, err := tx.ExecContext(
		ctx,
		`INSERT OR IGNORE INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
		filename,
		nowRFC3339(),
	); err != nil {
		return errcode.ErrInternal.WithMsg(errMsg).Wrap(err)
	}
	return nil
}
