package store

import (
	"context"
	"database/sql"
	"strconv"
	"strings"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

const (
	tasksAuditFTSMigrationErrMsg = "tasks and audit fts5 migration failed"
	defaultFTSSearchLimit        = 20
	maxFTSSearchLimit            = 200
)

// TaskFTSTokens holds pre-tokenized text fields indexed into tasks_fts.
type TaskFTSTokens struct {
	TitleTok string
	AgentTok string
	RepoTok  string
	MetaTok  string
}

// AuditFTSTokens holds pre-tokenized text fields indexed into audit_logs_fts.
type AuditFTSTokens struct {
	ActionTok  string
	ActorTok   string
	TargetTok  string
	SummaryTok string
}

// BuildTaskFTSTokens derives deterministic tokenized fields for a Task.
func BuildTaskFTSTokens(t Task) TaskFTSTokens {
	metaParts := []string{
		t.ID, t.Status, t.Channel, t.ExternalID, t.RequestID,
		t.PRURL, t.SourceRef, t.CoderAgent, t.ReviewedBy, t.ReviewVerdict,
	}
	return TaskFTSTokens{
		TitleTok: TokenizeFTS(t.Title),
		AgentTok: TokenizeFTS(t.AgentName),
		RepoTok:  TokenizeFTS(t.Repo),
		MetaTok:  TokenizeFTS(strings.Join(metaParts, " ")),
	}
}

// BuildAuditFTSTokens derives deterministic tokenized fields for an AuditEntry.
func BuildAuditFTSTokens(e AuditEntry) AuditFTSTokens {
	summaryParts := []string{e.Summary, e.Status, e.RequestID}
	return AuditFTSTokens{
		ActionTok:  TokenizeFTS(e.Action),
		ActorTok:   TokenizeFTS(e.Actor),
		TargetTok:  TokenizeFTS(e.Target),
		SummaryTok: TokenizeFTS(strings.Join(summaryParts, " ")),
	}
}

func migrateTasksAuditFTS5Tx(ctx context.Context, tx *sql.Tx) error {
	if err := execEmbeddedMigrationTx(ctx, tx, migrationTasksAuditFTS5, tasksAuditFTSMigrationErrMsg); err != nil {
		return err
	}
	return backfillTasksAuditFTSTx(ctx, tx)
}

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
		return errcode.ErrInternal.WithMsg(tasksAuditFTSMigrationErrMsg).Wrap(err)
	}
	var pendingTasks []Task
	for taskRows.Next() {
		var t Task
		if scanErr := taskRows.Scan(
			&t.ID, &t.Title, &t.AgentName, &t.Status, &t.Channel, &t.ExternalID, &t.RequestID,
			&t.Repo, &t.PRNumber, &t.PRURL, &t.Worktree, &t.SourceRef, &t.HopCount,
			&t.CoderAgent, &t.ReviewedBy, &t.ReviewSHA, &t.ReviewVerdict, &t.CreatedAt, &t.UpdatedAt,
		); scanErr != nil {
			_ = taskRows.Close()
			return errcode.ErrInternal.WithMsg(tasksAuditFTSMigrationErrMsg).Wrap(scanErr)
		}
		pendingTasks = append(pendingTasks, t)
	}
	if closeErr := taskRows.Close(); closeErr != nil {
		return errcode.ErrInternal.WithMsg(tasksAuditFTSMigrationErrMsg).Wrap(closeErr)
	}
	if err := taskRows.Err(); err != nil {
		return errcode.ErrInternal.WithMsg(tasksAuditFTSMigrationErrMsg).Wrap(err)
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
		 WHERE NOT EXISTS (SELECT 1 FROM audit_logs_fts f WHERE CAST(f.audit_id AS INTEGER) = a.id)`,
	)
	if err != nil {
		return errcode.ErrInternal.WithMsg(tasksAuditFTSMigrationErrMsg).Wrap(err)
	}
	var pendingAudits []AuditEntry
	for auditRows.Next() {
		var a AuditEntry
		if scanErr := auditRows.Scan(
			&a.ID, &a.RequestID, &a.Actor, &a.Action, &a.Target, &a.Status, &a.Summary, &a.DurationMS, &a.CreatedAt,
		); scanErr != nil {
			_ = auditRows.Close()
			return errcode.ErrInternal.WithMsg(tasksAuditFTSMigrationErrMsg).Wrap(scanErr)
		}
		pendingAudits = append(pendingAudits, a)
	}
	if closeErr := auditRows.Close(); closeErr != nil {
		return errcode.ErrInternal.WithMsg(tasksAuditFTSMigrationErrMsg).Wrap(closeErr)
	}
	if err := auditRows.Err(); err != nil {
		return errcode.ErrInternal.WithMsg(tasksAuditFTSMigrationErrMsg).Wrap(err)
	}
	for _, a := range pendingAudits {
		if err := upsertAuditFTSTx(ctx, tx, a); err != nil {
			return err
		}
	}
	return nil
}

func upsertTaskFTSTx(ctx context.Context, tx *sql.Tx, t Task) error {
	tok := BuildTaskFTSTokens(t)
	if _, err := tx.ExecContext(ctx, `DELETE FROM tasks_fts WHERE task_id = ?`, t.ID); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO tasks_fts (task_id, title_tok, agent_tok, repo_tok, meta_tok) VALUES (?, ?, ?, ?, ?)`,
		t.ID, tok.TitleTok, tok.AgentTok, tok.RepoTok, tok.MetaTok,
	); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

func upsertAuditFTSTx(ctx context.Context, tx *sql.Tx, entry AuditEntry) error {
	tok := BuildAuditFTSTokens(entry)
	idText := strconv.FormatInt(entry.ID, 10)
	if _, err := tx.ExecContext(ctx, `DELETE FROM audit_logs_fts WHERE audit_id = ?`, idText); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO audit_logs_fts (audit_id, action_tok, actor_tok, target_tok, summary_tok) VALUES (?, ?, ?, ?, ?)`,
		idText, tok.ActionTok, tok.ActorTok, tok.TargetTok, tok.SummaryTok,
	); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

func normalizeFTSSearchLimit(raw int) int {
	if raw <= 0 {
		return defaultFTSSearchLimit
	}
	if raw > maxFTSSearchLimit {
		return maxFTSSearchLimit
	}
	return raw
}

// SearchTasksFTS searches local tasks using pure-Go SQLite FTS5 BM25 ranking
// (title=6, repo=3, agent=2, meta=2) with syntax-safe tokenization and pre-LIMIT SQL filters.
func (s *Store) SearchTasksFTS(ctx context.Context, query string, filter TaskSearchFilter) ([]TaskSearchMatch, error) {
	ftsExpr := BuildSafeFTS5Query(query)
	if ftsExpr == "" {
		return []TaskSearchMatch{}, nil
	}
	limit := normalizeFTSSearchLimit(filter.Limit)

	b := &sqlParamBuilder{isPG: false}
	clauses := []string{`tasks_fts MATCH ` + b.add(ftsExpr)}
	if v := strings.TrimSpace(filter.Status); v != "" {
		clauses = append(clauses, `t.status = `+b.add(v))
	}
	if v := strings.TrimSpace(filter.Repo); v != "" {
		clauses = append(clauses, `t.repo = `+b.add(v))
	}
	if v := strings.TrimSpace(filter.AgentName); v != "" {
		clauses = append(clauses, `t.agent_name = `+b.add(v))
	}

	// #nosec G202 -- static column list and static WHERE predicates; all runtime values use ? bindings
	sqlQuery := `SELECT t.id, t.title, t.agent_name, t.status, t.channel, t.external_id, t.request_id,
	                    t.repo, t.pr_number, t.pr_url, t.worktree, t.source_ref, t.hop_count,
	                    t.coder_agent, t.reviewed_by, t.review_sha, t.review_verdict,
	                    t.policy_version, t.mandate_basis_json, t.paused_at, t.pause_accumulated_ms, t.deadline_at,
	                    t.created_at, t.updated_at,
	                    -bm25(tasks_fts, 0.0, 6.0, 2.0, 3.0, 2.0) AS bm25_score
	             FROM tasks_fts
	             JOIN tasks t ON t.id = tasks_fts.task_id
	             WHERE ` + strings.Join(clauses, ` AND `) + `
	             ORDER BY bm25_score DESC, t.updated_at DESC, t.id DESC
	             LIMIT ` + b.add(limit)

	db, err := s.openDB()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, sqlQuery, b.args...)
	if err != nil {
		return nil, s.wrapSQLiteErr(err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]TaskSearchMatch, 0, min(limit, 16))
	for rows.Next() {
		var m TaskSearchMatch
		if scanErr := rows.Scan(
			&m.Task.ID, &m.Task.Title, &m.Task.AgentName, &m.Task.Status, &m.Task.Channel,
			&m.Task.ExternalID, &m.Task.RequestID, &m.Task.Repo, &m.Task.PRNumber, &m.Task.PRURL,
			&m.Task.Worktree, &m.Task.SourceRef, &m.Task.HopCount, &m.Task.CoderAgent,
			&m.Task.ReviewedBy, &m.Task.ReviewSHA, &m.Task.ReviewVerdict,
			&m.Task.PolicyVersion, &m.Task.MandateBasisJSON, &m.Task.PausedAt, &m.Task.PauseAccumulatedMS, &m.Task.DeadlineAt,
			&m.Task.CreatedAt, &m.Task.UpdatedAt,
			&m.Score,
		); scanErr != nil {
			return nil, s.wrapSQLiteErr(scanErr)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, s.wrapSQLiteErr(err)
	}
	return out, nil
}

// SearchAuditsFTS searches local audit_logs using pure-Go SQLite FTS5 BM25 ranking
// (summary=6, target=4, action=3, actor=2) with syntax-safe tokenization and pre-LIMIT SQL filters.
func (s *Store) SearchAuditsFTS(ctx context.Context, query string, filter AuditSearchFilter) ([]AuditSearchMatch, error) {
	ftsExpr := BuildSafeFTS5Query(query)
	if ftsExpr == "" {
		return []AuditSearchMatch{}, nil
	}
	limit := normalizeFTSSearchLimit(filter.Limit)

	b := &sqlParamBuilder{isPG: false}
	clauses := []string{`audit_logs_fts MATCH ` + b.add(ftsExpr)}
	if v := strings.TrimSpace(filter.Action); v != "" {
		clauses = append(clauses, `a.action = `+b.add(v))
	}
	if v := strings.TrimSpace(filter.Actor); v != "" {
		clauses = append(clauses, `a.actor = `+b.add(v))
	}
	if v := strings.TrimSpace(filter.Target); v != "" {
		clauses = append(clauses, `a.target = `+b.add(v))
	}

	// #nosec G202 -- static column list and static WHERE predicates; all runtime values use ? bindings
	sqlQuery := `SELECT a.id, a.request_id, a.actor, a.action, a.target, a.status, a.summary, a.duration_ms, a.created_at,
	                    -bm25(audit_logs_fts, 0.0, 3.0, 2.0, 4.0, 6.0) AS bm25_score
	             FROM audit_logs_fts
	             JOIN audit_logs a ON a.id = CAST(audit_logs_fts.audit_id AS INTEGER)
	             WHERE ` + strings.Join(clauses, ` AND `) + `
	             ORDER BY bm25_score DESC, a.created_at DESC, a.id DESC
	             LIMIT ` + b.add(limit)

	db, err := s.openDB()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, sqlQuery, b.args...)
	if err != nil {
		return nil, s.wrapSQLiteErr(err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]AuditSearchMatch, 0, min(limit, 16))
	for rows.Next() {
		var m AuditSearchMatch
		if scanErr := rows.Scan(
			&m.Audit.ID, &m.Audit.RequestID, &m.Audit.Actor, &m.Audit.Action, &m.Audit.Target,
			&m.Audit.Status, &m.Audit.Summary, &m.Audit.DurationMS, &m.Audit.CreatedAt, &m.Score,
		); scanErr != nil {
			return nil, s.wrapSQLiteErr(scanErr)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, s.wrapSQLiteErr(err)
	}
	return out, nil
}

func (s *Store) recordAuditWithFTSTx(ctx context.Context, entry AuditEntry) error {
	if entry.CreatedAt == "" {
		entry.CreatedAt = nowRFC3339()
	}
	if entry.RequestID == "" {
		entry.RequestID = logger.RequestIDFromContext(ctx)
	}
	entry.Summary = logger.RedactSecrets(entry.Summary)

	db, err := s.openDB()
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return s.wrapSQLiteErr(err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(
		ctx,
		`INSERT INTO audit_logs (request_id, actor, action, target, status, summary, duration_ms, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		entry.RequestID,
		entry.Actor,
		entry.Action,
		entry.Target,
		entry.Status,
		entry.Summary,
		entry.DurationMS,
		entry.CreatedAt,
	)
	if err != nil {
		return s.wrapSQLiteErr(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	entry.ID = id
	if err := upsertAuditFTSTx(ctx, tx, entry); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return s.wrapSQLiteErr(err)
	}
	return nil
}
