package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const approvalAllowRulesMigrationErrMsg = "sqlite approval_allow_rules migration failed"

func migrateApprovalAllowRulesTx(ctx context.Context, tx *sql.Tx) error {
	return execEmbeddedMigrationTx(ctx, tx, migrationApprovalAllowRules, approvalAllowRulesMigrationErrMsg)
}

// NormalizeAndValidateApprovalAllowRule enforces the low/medium risk and forbidden-kind
// invariants before persisting an approval_allow_rules record.
func NormalizeAndValidateApprovalAllowRule(rule ApprovalAllowRule) (ApprovalAllowRule, error) {
	rule.ID = strings.TrimSpace(rule.ID)
	rule.Agent = strings.TrimSpace(rule.Agent)
	rule.ActionKind = strings.ToLower(strings.TrimSpace(rule.ActionKind))
	rule.ToolPattern = strings.TrimSpace(rule.ToolPattern)
	rule.MaxRisk = strings.ToLower(strings.TrimSpace(rule.MaxRisk))
	rule.CreatedBy = strings.TrimSpace(rule.CreatedBy)
	rule.SourceApprovalID = strings.TrimSpace(rule.SourceApprovalID)
	rule.ExpiresAt = strings.TrimSpace(rule.ExpiresAt)
	rule.RevokedAt = strings.TrimSpace(rule.RevokedAt)

	if err := sdk.ValidateApprovalAllowRule(rule.Agent, rule.ActionKind, rule.ToolPattern, rule.MaxRisk); err != nil {
		return ApprovalAllowRule{}, errcode.ErrSecurityHighRisk.WithMsg(err.Error())
	}
	if rule.ExpiresAt != "" {
		parsedExp, err := ParseTimestampFlexible(rule.ExpiresAt)
		if err != nil {
			return ApprovalAllowRule{}, errcode.ErrParamInvalid.WithMsg("invalid expires_at timestamp").Wrap(err)
		}
		rule.ExpiresAt = FormatTimestampFlexible(parsedExp)
	}
	if rule.ID == "" {
		rule.ID = fmt.Sprintf("ALR-%s", uuid.NewString()[:8])
	}
	if strings.TrimSpace(rule.CreatedAt) == "" {
		rule.CreatedAt = nowRFC3339()
	}
	return rule, nil
}

// ApprovalAllowRuleMatches evaluates whether a single persisted rule is active, unexpired,
// and covers the requested (agent, actionKind, toolName, risk) tuple at now.
func ApprovalAllowRuleMatches(rule ApprovalAllowRule, agent, actionKind, toolName, risk string, now time.Time) bool {
	if strings.TrimSpace(rule.RevokedAt) != "" {
		return false
	}
	if !sdk.AllowRuleRiskCovers(rule.MaxRisk, risk) {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(rule.Agent), strings.TrimSpace(agent)) {
		return false
	}
	normKind := strings.ToLower(strings.TrimSpace(actionKind))
	if !strings.EqualFold(strings.TrimSpace(rule.ActionKind), normKind) {
		return false
	}
	if exp := strings.TrimSpace(rule.ExpiresAt); exp != "" {
		parsedExp, err := ParseTimestampFlexible(exp)
		if err != nil || !parsedExp.After(now) {
			return false
		}
	}
	pat := strings.TrimSpace(rule.ToolPattern)
	tool := strings.TrimSpace(toolName)
	if normKind == sdk.ApprovalKindToolApproval {
		return sdk.MatchAllowToolPattern(pat, tool)
	}
	if pat == "" {
		return tool == ""
	}
	return sdk.MatchAllowToolPattern(pat, tool)
}

// CreateApprovalAllowRule validates and persists a scoped auto-allow rule in SQLite.
func (s *Store) CreateApprovalAllowRule(ctx context.Context, rule ApprovalAllowRule) (ApprovalAllowRule, error) {
	norm, err := NormalizeAndValidateApprovalAllowRule(rule)
	if err != nil {
		return ApprovalAllowRule{}, err
	}
	db, err := s.openDB()
	if err != nil {
		return ApprovalAllowRule{}, err
	}
	if _, err := db.ExecContext(
		ctx,
		`INSERT INTO approval_allow_rules (
			id, agent, action_kind, tool_pattern, max_risk,
			created_by, source_approval_id, expires_at, revoked_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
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
		return ApprovalAllowRule{}, s.wrapSQLiteErr(err)
	}
	return norm, nil
}

// ListApprovalAllowRules returns approval allowlist rules ordered newest first.
// When includeRevoked is false, revoked rules are omitted.
func (s *Store) ListApprovalAllowRules(ctx context.Context, includeRevoked bool, limit int) ([]ApprovalAllowRule, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	db, err := s.openDB()
	if err != nil {
		return nil, err
	}
	query := `SELECT id, agent, action_kind, tool_pattern, max_risk, created_by, source_approval_id, expires_at, revoked_at, created_at
		FROM approval_allow_rules`
	if !includeRevoked {
		query += ` WHERE revoked_at = ''`
	}
	query += ` ORDER BY created_at DESC, id DESC LIMIT ?`

	rows, err := db.QueryContext(ctx, query, limit)
	if err != nil {
		return nil, s.wrapSQLiteErr(err)
	}
	defer rows.Close()

	out := make([]ApprovalAllowRule, 0)
	for rows.Next() {
		var r ApprovalAllowRule
		if scanErr := rows.Scan(
			&r.ID, &r.Agent, &r.ActionKind, &r.ToolPattern, &r.MaxRisk,
			&r.CreatedBy, &r.SourceApprovalID, &r.ExpiresAt, &r.RevokedAt, &r.CreatedAt,
		); scanErr != nil {
			return nil, s.wrapSQLiteErr(scanErr)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, s.wrapSQLiteErr(err)
	}
	return out, nil
}

// MatchApprovalAllowRule returns the newest active, non-expired rule covering (agent, actionKind, toolName, risk).
func (s *Store) MatchApprovalAllowRule(ctx context.Context, agent, actionKind, toolName, risk string, now time.Time) (ApprovalAllowRule, bool, error) {
	if _, ok := sdk.NormalizeAllowRuleRisk(risk); !ok {
		return ApprovalAllowRule{}, false, nil
	}
	if strings.TrimSpace(agent) == "" || strings.TrimSpace(actionKind) == "" {
		return ApprovalAllowRule{}, false, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	db, err := s.openDB()
	if err != nil {
		return ApprovalAllowRule{}, false, err
	}
	rows, err := db.QueryContext(
		ctx,
		`SELECT id, agent, action_kind, tool_pattern, max_risk, created_by, source_approval_id, expires_at, revoked_at, created_at
		 FROM approval_allow_rules
		 WHERE LOWER(agent) = LOWER(?) AND LOWER(action_kind) = LOWER(?) AND revoked_at = ''
		 ORDER BY created_at DESC, id DESC`,
		strings.TrimSpace(agent),
		strings.TrimSpace(actionKind),
	)
	if err != nil {
		return ApprovalAllowRule{}, false, s.wrapSQLiteErr(err)
	}
	defer rows.Close()

	for rows.Next() {
		var r ApprovalAllowRule
		if scanErr := rows.Scan(
			&r.ID, &r.Agent, &r.ActionKind, &r.ToolPattern, &r.MaxRisk,
			&r.CreatedBy, &r.SourceApprovalID, &r.ExpiresAt, &r.RevokedAt, &r.CreatedAt,
		); scanErr != nil {
			return ApprovalAllowRule{}, false, s.wrapSQLiteErr(scanErr)
		}
		if ApprovalAllowRuleMatches(r, agent, actionKind, toolName, risk, now) {
			return r, true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return ApprovalAllowRule{}, false, s.wrapSQLiteErr(err)
	}
	return ApprovalAllowRule{}, false, nil
}

// RevokeApprovalAllowRule marks an approval allowlist rule as revoked by setting revoked_at.
func (s *Store) RevokeApprovalAllowRule(ctx context.Context, id, _ string) (ApprovalAllowRule, error) {
	ruleID := strings.TrimSpace(id)
	if ruleID == "" {
		return ApprovalAllowRule{}, errcode.ErrParamMissing.WithMsg("rule id is required")
	}
	db, err := s.openDB()
	if err != nil {
		return ApprovalAllowRule{}, err
	}
	now := nowRFC3339()
	res, err := db.ExecContext(
		ctx,
		`UPDATE approval_allow_rules
		 SET revoked_at = CASE WHEN TRIM(revoked_at) = '' THEN ? ELSE revoked_at END
		 WHERE id = ?`,
		now,
		ruleID,
	)
	if err != nil {
		return ApprovalAllowRule{}, s.wrapSQLiteErr(err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return ApprovalAllowRule{}, s.wrapSQLiteErr(err)
	}
	if affected == 0 {
		return ApprovalAllowRule{}, errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("approval allow rule %q not found", ruleID))
	}
	var out ApprovalAllowRule
	err = db.QueryRowContext(
		ctx,
		`SELECT id, agent, action_kind, tool_pattern, max_risk, created_by, source_approval_id, expires_at, revoked_at, created_at
		 FROM approval_allow_rules WHERE id = ?`,
		ruleID,
	).Scan(
		&out.ID, &out.Agent, &out.ActionKind, &out.ToolPattern, &out.MaxRisk,
		&out.CreatedBy, &out.SourceApprovalID, &out.ExpiresAt, &out.RevokedAt, &out.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return ApprovalAllowRule{}, errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("approval allow rule %q not found", ruleID))
	}
	if err != nil {
		return ApprovalAllowRule{}, s.wrapSQLiteErr(err)
	}
	return out, nil
}
