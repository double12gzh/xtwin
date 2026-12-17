package web

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

type approvalAllowRuleRevoker interface {
	RevokeApprovalAllowRule(ctx context.Context, id, actor string) (store.ApprovalAllowRule, error)
}

func (s *Server) handleApprovalRulesList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	includeRevoked := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("include_revoked")), "true")
	limit := parseLimit(r.URL.Query().Get("limit"), 50, 200)

	ruleStore, ok := s.opts.Store.(store.ApprovalAllowRuleStore)
	if !ok {
		writeJSON(ctx, w, http.StatusOK, map[string]any{
			"count": 0,
			"limit": limit,
			"items": []store.ApprovalAllowRule{},
		})
		return
	}
	items, err := ruleStore.ListApprovalAllowRules(ctx, includeRevoked, limit)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	if items == nil {
		items = []store.ApprovalAllowRule{}
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"count": len(items),
		"limit": limit,
		"items": items,
	})
}

func (s *Server) handleApprovalRuleRevoke(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ruleID := strings.TrimSpace(r.PathValue("id"))
	if ruleID == "" {
		writeFail(ctx, w, http.StatusBadRequest, errcode.ErrParamMissing.WithMsg("rule id is required"))
		return
	}
	actor := s.principalFromRequest(r)

	var (
		revoked store.ApprovalAllowRule
		err     error
	)
	if revoker, ok := s.opts.Engine.(approvalAllowRuleRevoker); ok {
		revoked, err = revoker.RevokeApprovalAllowRule(ctx, ruleID, actor)
	} else if ruleStore, ok := s.opts.Store.(store.ApprovalAllowRuleStore); ok {
		revoked, err = ruleStore.RevokeApprovalAllowRule(ctx, ruleID, actor)
		if err == nil {
			_ = s.opts.Store.RecordAudit(ctx, store.AuditEntry{
				RequestID: logger.RequestIDFromContext(ctx),
				Actor:     actor,
				Action:    "approval.allow_rule_revoke",
				Target:    revoked.ID,
				Status:    "ok",
				Summary: fmt.Sprintf("rule_id=%s agent=%s action_kind=%s tool_pattern=%s revoked_at=%s",
					revoked.ID, revoked.Agent, revoked.ActionKind, revoked.ToolPattern, revoked.RevokedAt),
			})
		}
	} else {
		err = errcode.ErrConfigInvalid.WithMsg("approval allowlist store is not configured")
	}
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"status": "revoked",
		"rule":   revoked,
	})
}
