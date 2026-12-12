package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

const (
	defaultPGFTSSearchLimit = 20
	maxPGFTSSearchLimit     = 200
)

func backfillTasksAuditFTSTx(ctx context.Context, tx *sql.Tx) error {
	taskRows, err := tx.QueryContext(
		ctx,
		`SELECT t.id, t.title, t.agent_name, t.status, t.channel, t.external_id, t.request_id,
		        t.repo, t.pr_number, t.pr_url, t.worktree, t.source_ref, t.hop_count,
		        t.coder_agent, t.reviewed_by, t.review_sha, t.review_verdict, t.created_at, t.updated_at
		 FROM tasks t
		 WHERE NOT EXISTS (SELECT 1 FROM tasks_fts f WHERE f.task_id = t.id)`,
	)
	if err != nil {
		return errcode.ErrInternal.WithMsg(pgMigrationErrMsg).Wrap(err)
	}
	var pendingTasks []store.Task
	for taskRows.Next() {
		var t store.Task
		var prNum, hopCnt int32
		if scanErr := taskRows.Scan(
			&t.ID, &t.Title, &t.AgentName, &t.Status, &t.Channel, &t.ExternalID, &t.RequestID,
			&t.Repo, &prNum, &t.PRURL, &t.Worktree, &t.SourceRef, &hopCnt,
			&t.CoderAgent, &t.ReviewedBy, &t.ReviewSHA, &t.ReviewVerdict, &t.CreatedAt, &t.UpdatedAt,
		); scanErr != nil {
			_ = taskRows.Close()
			return errcode.ErrInternal.WithMsg(pgMigrationErrMsg).Wrap(scanErr)
		}
		t.PRNumber = int(prNum)
		t.HopCount = int(hopCnt)
		pendingTasks = append(pendingTasks, t)
	}
	if closeErr := taskRows.Close(); closeErr != nil {
		return errcode.ErrInternal.WithMsg(pgMigrationErrMsg).Wrap(closeErr)
	}
	if err := taskRows.Err(); err != nil {
		return errcode.ErrInternal.WithMsg(pgMigrationErrMsg).Wrap(err)
	}
	for _, t := range pendingTasks {
		if err := upsertTaskFTSTx(ctx, tx, t); err != nil {
			return err
		}
	}

	auditRows, err := tx.QueryContext(
		ctx,
		`SELECT a.id, a.request_id, a.actor, a.action, a.target, a.status, a.summary, a.duration_ms, a.created_at
		 FROM audit_logs a
		 WHERE NOT EXISTS (SELECT 1 FROM audit_logs_fts f WHERE f.audit_id = a.id)`,
	)
	if err != nil {
		return errcode.ErrInternal.WithMsg(pgMigrationErrMsg).Wrap(err)
	}
	var pendingAudits []store.AuditEntry
	for auditRows.Next() {
		var a store.AuditEntry
		if scanErr := auditRows.Scan(
			&a.ID, &a.RequestID, &a.Actor, &a.Action, &a.Target, &a.Status, &a.Summary, &a.DurationMS, &a.CreatedAt,
		); scanErr != nil {
			_ = auditRows.Close()
			return errcode.ErrInternal.WithMsg(pgMigrationErrMsg).Wrap(scanErr)
		}
		pendingAudits = append(pendingAudits, a)
	}
	if closeErr := auditRows.Close(); closeErr != nil {
		return errcode.ErrInternal.WithMsg(pgMigrationErrMsg).Wrap(closeErr)
	}
	if err := auditRows.Err(); err != nil {
		return errcode.ErrInternal.WithMsg(pgMigrationErrMsg).Wrap(err)
	}
	for _, a := range pendingAudits {
		if err := upsertAuditFTSTx(ctx, tx, a); err != nil {
			return err
		}
	}
	return nil
}

func upsertTaskFTSTx(ctx context.Context, tx *sql.Tx, t store.Task) error {
	tok := store.BuildTaskFTSTokens(t)
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO tasks_fts (task_id, title_tok, agent_tok, repo_tok, meta_tok, search_tsv)
		 VALUES (
			$1, $2, $3, $4, $5,
			setweight(to_tsvector('simple', $2), 'A') ||
			setweight(to_tsvector('simple', $4), 'B') ||
			setweight(to_tsvector('simple', $3), 'C') ||
			setweight(to_tsvector('simple', $5), 'D')
		 )
		 ON CONFLICT (task_id) DO UPDATE SET
			title_tok = EXCLUDED.title_tok,
			agent_tok = EXCLUDED.agent_tok,
			repo_tok = EXCLUDED.repo_tok,
			meta_tok = EXCLUDED.meta_tok,
			search_tsv = EXCLUDED.search_tsv`,
		t.ID, tok.TitleTok, tok.AgentTok, tok.RepoTok, tok.MetaTok,
	); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

func upsertAuditFTSTx(ctx context.Context, tx *sql.Tx, entry store.AuditEntry) error {
	tok := store.BuildAuditFTSTokens(entry)
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO audit_logs_fts (audit_id, action_tok, actor_tok, target_tok, summary_tok, search_tsv)
		 VALUES (
			$1, $2, $3, $4, $5,
			setweight(to_tsvector('simple', $5), 'A') ||
			setweight(to_tsvector('simple', $4), 'B') ||
			setweight(to_tsvector('simple', $2), 'C') ||
			setweight(to_tsvector('simple', $3), 'D')
		 )
		 ON CONFLICT (audit_id) DO UPDATE SET
			action_tok = EXCLUDED.action_tok,
			actor_tok = EXCLUDED.actor_tok,
			target_tok = EXCLUDED.target_tok,
			summary_tok = EXCLUDED.summary_tok,
			search_tsv = EXCLUDED.search_tsv`,
		entry.ID, tok.ActionTok, tok.ActorTok, tok.TargetTok, tok.SummaryTok,
	); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

func (s *Store) recordAuditWithFTSTx(ctx context.Context, entry store.AuditEntry) error {
	if entry.CreatedAt == "" {
		entry.CreatedAt = nowRFC3339()
	}
	if entry.RequestID == "" {
		entry.RequestID = logger.RequestIDFromContext(ctx)
	}
	entry.Summary = logger.RedactSecrets(entry.Summary)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := tx.QueryRowContext(
		ctx,
		`INSERT INTO audit_logs (request_id, actor, action, target, status, summary, duration_ms, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		 RETURNING id`,
		entry.RequestID,
		entry.Actor,
		entry.Action,
		entry.Target,
		entry.Status,
		entry.Summary,
		entry.DurationMS,
		entry.CreatedAt,
	).Scan(&entry.ID); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	if err := upsertAuditFTSTx(ctx, tx, entry); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

func normalizePGFTSSearchLimit(raw int) int {
	if raw <= 0 {
		return defaultPGFTSSearchLimit
	}
	if raw > maxPGFTSSearchLimit {
		return maxPGFTSSearchLimit
	}
	return raw
}

// SearchTasksFTS executes PostgreSQL weighted tsvector search over tasks with pre-LIMIT SQL filters.
func (s *Store) SearchTasksFTS(ctx context.Context, query string, filter store.TaskSearchFilter) ([]store.TaskSearchMatch, error) {
	ftsExpr := store.BuildSafeFTS5Query(query)
	if ftsExpr == "" {
		return []store.TaskSearchMatch{}, nil
	}
	limit := normalizePGFTSSearchLimit(filter.Limit)

	args := []any{ftsExpr}
	clauses := []string{`f.search_tsv @@ websearch_to_tsquery('simple', $1)`}
	if v := strings.TrimSpace(filter.Status); v != "" {
		args = append(args, v)
		clauses = append(clauses, fmt.Sprintf(`t.status = $%d`, len(args)))
	}
	if v := strings.TrimSpace(filter.Repo); v != "" {
		args = append(args, v)
		clauses = append(clauses, fmt.Sprintf(`t.repo = $%d`, len(args)))
	}
	if v := strings.TrimSpace(filter.AgentName); v != "" {
		args = append(args, v)
		clauses = append(clauses, fmt.Sprintf(`t.agent_name = $%d`, len(args)))
	}
	args = append(args, limit)
	limitPlaceholder := fmt.Sprintf(`$%d`, len(args))

	//nolint:gosec // Static column names and parameterized $N placeholders.
	sqlQuery := `SELECT t.id, t.title, t.agent_name, t.status, t.channel, t.external_id, t.request_id,
	                    t.repo, t.pr_number, t.pr_url, t.worktree, t.source_ref, t.hop_count,
	                    t.coder_agent, t.reviewed_by, t.review_sha, t.review_verdict,
	                    t.policy_version, t.mandate_basis_json, t.paused_at, t.pause_accumulated_ms, t.deadline_at,
	                    t.created_at, t.updated_at,
	                    ts_rank_cd(f.search_tsv, websearch_to_tsquery('simple', $1))::double precision AS rank_score
	             FROM tasks_fts f
	             JOIN tasks t ON t.id = f.task_id
	             WHERE ` + strings.Join(clauses, ` AND `) + `
	             ORDER BY rank_score DESC, t.updated_at DESC, t.id DESC
	             LIMIT ` + limitPlaceholder

	rows, err := s.db.QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	out := make([]store.TaskSearchMatch, 0, min(limit, 16))
	for rows.Next() {
		var m store.TaskSearchMatch
		var prNum, hopCnt int32
		if scanErr := rows.Scan(
			&m.Task.ID, &m.Task.Title, &m.Task.AgentName, &m.Task.Status, &m.Task.Channel,
			&m.Task.ExternalID, &m.Task.RequestID, &m.Task.Repo, &prNum, &m.Task.PRURL,
			&m.Task.Worktree, &m.Task.SourceRef, &hopCnt, &m.Task.CoderAgent,
			&m.Task.ReviewedBy, &m.Task.ReviewSHA, &m.Task.ReviewVerdict,
			&m.Task.PolicyVersion, &m.Task.MandateBasisJSON, &m.Task.PausedAt, &m.Task.PauseAccumulatedMS, &m.Task.DeadlineAt,
			&m.Task.CreatedAt, &m.Task.UpdatedAt,
			&m.Score,
		); scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		m.Task.PRNumber = int(prNum)
		m.Task.HopCount = int(hopCnt)
		out = append(out, m)
	}
	return out, rows.Err()
}

// SearchAuditsFTS executes PostgreSQL weighted tsvector search over audit_logs with pre-LIMIT SQL filters.
func (s *Store) SearchAuditsFTS(ctx context.Context, query string, filter store.AuditSearchFilter) ([]store.AuditSearchMatch, error) {
	ftsExpr := store.BuildSafeFTS5Query(query)
	if ftsExpr == "" {
		return []store.AuditSearchMatch{}, nil
	}
	limit := normalizePGFTSSearchLimit(filter.Limit)

	args := []any{ftsExpr}
	clauses := []string{`f.search_tsv @@ websearch_to_tsquery('simple', $1)`}
	if v := strings.TrimSpace(filter.Action); v != "" {
		args = append(args, v)
		clauses = append(clauses, fmt.Sprintf(`a.action = $%d`, len(args)))
	}
	if v := strings.TrimSpace(filter.Actor); v != "" {
		args = append(args, v)
		clauses = append(clauses, fmt.Sprintf(`a.actor = $%d`, len(args)))
	}
	if v := strings.TrimSpace(filter.Target); v != "" {
		args = append(args, v)
		clauses = append(clauses, fmt.Sprintf(`a.target = $%d`, len(args)))
	}
	args = append(args, limit)
	limitPlaceholder := fmt.Sprintf(`$%d`, len(args))

	//nolint:gosec // Static column names and parameterized $N placeholders.
	sqlQuery := `SELECT a.id, a.request_id, a.actor, a.action, a.target, a.status, a.summary, a.duration_ms, a.created_at,
	                    ts_rank_cd(f.search_tsv, websearch_to_tsquery('simple', $1))::double precision AS rank_score
	             FROM audit_logs_fts f
	             JOIN audit_logs a ON a.id = f.audit_id
	             WHERE ` + strings.Join(clauses, ` AND `) + `
	             ORDER BY rank_score DESC, a.created_at DESC, a.id DESC
	             LIMIT ` + limitPlaceholder

	rows, err := s.db.QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	out := make([]store.AuditSearchMatch, 0, min(limit, 16))
	for rows.Next() {
		var m store.AuditSearchMatch
		if scanErr := rows.Scan(
			&m.Audit.ID, &m.Audit.RequestID, &m.Audit.Actor, &m.Audit.Action, &m.Audit.Target,
			&m.Audit.Status, &m.Audit.Summary, &m.Audit.DurationMS, &m.Audit.CreatedAt, &m.Score,
		); scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
