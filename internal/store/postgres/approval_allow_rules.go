package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

var _ store.ApprovalAllowRuleStore = (*Store)(nil)

// CreateApprovalAllowRule validates and persists a scoped auto-allow rule in PostgreSQL.
func (s *Store) CreateApprovalAllowRule(ctx context.Context, rule store.ApprovalAllowRule) (store.ApprovalAllowRule, error) {
	if s == nil || s.db == nil {
		return store.ApprovalAllowRule{}, errcode.ErrConfigInvalid.WithMsg("postgres store is not initialized")
	}
	norm, err := store.NormalizeAndValidateApprovalAllowRule(rule)
	if err != nil {
		return store.ApprovalAllowRule{}, err
	}
	if _, err := s.db.ExecContext(
		ctx,
		`INSERT INTO approval_allow_rules (
			id, agent, action_kind, tool_pattern, max_risk,
			created_by, source_approval_id, expires_at, revoked_at, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		norm.ID,
		norm.Agent,
		norm.ActionKind,
		norm.ToolPattern,
		norm.MaxRisk,
		norm.CreatedBy,
		norm.SourceApprovalID,
		norm.ExpiresAt,
		norm.RevokedAt,
		norm.CreatedAt,
	); err != nil {
		return store.ApprovalAllowRule{}, errcode.ErrInternal.Wrap(err)
	}
	return norm, nil
}

// ListApprovalAllowRules returns approval allowlist rules ordered newest first from PostgreSQL.
func (s *Store) ListApprovalAllowRules(ctx context.Context, includeRevoked bool, limit int) ([]store.ApprovalAllowRule, error) {
	if s == nil || s.db == nil {
		return nil, errcode.ErrConfigInvalid.WithMsg("postgres store is not initialized")
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	query := `SELECT id, agent, action_kind, tool_pattern, max_risk, created_by, source_approval_id, expires_at, revoked_at, created_at
		FROM approval_allow_rules`
	if !includeRevoked {
		query += ` WHERE revoked_at = ''`
	}
	query += ` ORDER BY created_at DESC, id DESC LIMIT $1`

	rows, err := s.db.QueryContext(ctx, query, limit)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	out := make([]store.ApprovalAllowRule, 0)
	for rows.Next() {
		var r store.ApprovalAllowRule
		if scanErr := rows.Scan(
			&r.ID, &r.Agent, &r.ActionKind, &r.ToolPattern, &r.MaxRisk,
			&r.CreatedBy, &r.SourceApprovalID, &r.ExpiresAt, &r.RevokedAt, &r.CreatedAt,
		); scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	return out, nil
}

// MatchApprovalAllowRule returns the newest active, non-expired rule covering (agent, actionKind, toolName, risk).
func (s *Store) MatchApprovalAllowRule(ctx context.Context, agent, actionKind, toolName, risk string, now time.Time) (store.ApprovalAllowRule, bool, error) {
	if s == nil || s.db == nil {
		return store.ApprovalAllowRule{}, false, errcode.ErrConfigInvalid.WithMsg("postgres store is not initialized")
	}
	if _, ok := sdk.NormalizeAllowRuleRisk(risk); !ok {
		return store.ApprovalAllowRule{}, false, nil
	}
	if strings.TrimSpace(agent) == "" || strings.TrimSpace(actionKind) == "" {
		return store.ApprovalAllowRule{}, false, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT id, agent, action_kind, tool_pattern, max_risk, created_by, source_approval_id, expires_at, revoked_at, created_at
		 FROM approval_allow_rules
		 WHERE LOWER(agent) = LOWER($1) AND LOWER(action_kind) = LOWER($2) AND revoked_at = ''
		 ORDER BY created_at DESC, id DESC`,
		strings.TrimSpace(agent),
		strings.TrimSpace(actionKind),
	)
	if err != nil {
		return store.ApprovalAllowRule{}, false, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	for rows.Next() {
		var r store.ApprovalAllowRule
		if scanErr := rows.Scan(
			&r.ID, &r.Agent, &r.ActionKind, &r.ToolPattern, &r.MaxRisk,
			&r.CreatedBy, &r.SourceApprovalID, &r.ExpiresAt, &r.RevokedAt, &r.CreatedAt,
		); scanErr != nil {
			return store.ApprovalAllowRule{}, false, errcode.ErrInternal.Wrap(scanErr)
		}
		if store.ApprovalAllowRuleMatches(r, agent, actionKind, toolName, risk, now) {
			return r, true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return store.ApprovalAllowRule{}, false, errcode.ErrInternal.Wrap(err)
	}
	return store.ApprovalAllowRule{}, false, nil
}

// RevokeApprovalAllowRule marks an approval allowlist rule as revoked by setting revoked_at in PostgreSQL.
func (s *Store) RevokeApprovalAllowRule(ctx context.Context, id, _ string) (store.ApprovalAllowRule, error) {
	if s == nil || s.db == nil {
		return store.ApprovalAllowRule{}, errcode.ErrConfigInvalid.WithMsg("postgres store is not initialized")
	}
	ruleID := strings.TrimSpace(id)
	if ruleID == "" {
		return store.ApprovalAllowRule{}, errcode.ErrParamMissing.WithMsg("rule id is required")
	}
	now := nowRFC3339()
	res, err := s.db.ExecContext(
		ctx,
		`UPDATE approval_allow_rules
		 SET revoked_at = CASE WHEN BTRIM(revoked_at) = '' THEN $1 ELSE revoked_at END
		 WHERE id = $2`,
		now,
		ruleID,
	)
	if err != nil {
		return store.ApprovalAllowRule{}, errcode.ErrInternal.Wrap(err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return store.ApprovalAllowRule{}, errcode.ErrInternal.Wrap(err)
	}
	if affected == 0 {
		return store.ApprovalAllowRule{}, errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("approval allow rule %q not found", ruleID))
	}
	var out store.ApprovalAllowRule
	err = s.db.QueryRowContext(
		ctx,
		`SELECT id, agent, action_kind, tool_pattern, max_risk, created_by, source_approval_id, expires_at, revoked_at, created_at
		 FROM approval_allow_rules WHERE id = $1`,
		ruleID,
	).Scan(
		&out.ID, &out.Agent, &out.ActionKind, &out.ToolPattern, &out.MaxRisk,
		&out.CreatedBy, &out.SourceApprovalID, &out.ExpiresAt, &out.RevokedAt, &out.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return store.ApprovalAllowRule{}, errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("approval allow rule %q not found", ruleID))
	}
	if err != nil {
		return store.ApprovalAllowRule{}, errcode.ErrInternal.Wrap(err)
	}
	return out, nil
}
