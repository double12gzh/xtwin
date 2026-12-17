package kernel

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	auditActionApprovalAutoAllowed = "approval.auto_allowed"
	auditActionAllowRuleCreate     = "approval.allow_rule_create"
	auditActionAllowRuleRevoke     = "approval.allow_rule_revoke"
	auditActionAllowRuleDenied     = "approval.allow_rule_denied"
	maxAutoAllowToolHops           = 8
)

// EvaluateApprovalAllowSimilarForApproval evaluates whether a persisted or pending approval
// satisfies the strict low/medium-risk scoped allowlist eligibility invariant.
func EvaluateApprovalAllowSimilarForApproval(apr store.Approval, payload ApprovalPayload) sdk.ApprovalAllowEligibility {
	var toolName, riskLevel string
	if payload.Metadata != nil {
		toolName = strings.TrimSpace(payload.Metadata[store.ApprovalMetaToolName])
		riskLevel = strings.TrimSpace(payload.Metadata[sdk.MetaKeyRiskLevel])
	}
	return sdk.EvaluateApprovalAllowSimilar(sdk.ApprovalAllowCandidate{
		Kind:      apr.Kind,
		AgentName: apr.TargetAgent,
		Subject:   apr.Subject,
		Prompt:    guard.NonEmpty(payload.Prompt, payload.OriginalText),
		ToolName:  toolName,
		RiskLevel: riskLevel,
		Options:   payload.Options,
		Metadata:  payload.Metadata,
	})
}

func annotateApprovalAllowMetadata(kind, targetAgent, subject string, payload *ApprovalPayload) sdk.ApprovalAllowEligibility {
	if payload == nil {
		return sdk.ApprovalAllowEligibility{Eligible: false, RiskLevel: sdk.ApprovalRiskHigh}
	}
	if payload.Metadata == nil {
		payload.Metadata = make(map[string]string, 2)
	}
	elig := EvaluateApprovalAllowSimilarForApproval(store.Approval{
		Kind:        kind,
		TargetAgent: targetAgent,
		Subject:     subject,
	}, *payload)
	if strings.TrimSpace(payload.Metadata[sdk.MetaKeyRiskLevel]) == "" && elig.RiskLevel != "" {
		payload.Metadata[sdk.MetaKeyRiskLevel] = elig.RiskLevel
	}
	payload.Metadata[sdk.MetaKeyAllowSimilarEligible] = strconv.FormatBool(elig.Eligible)
	return elig
}

func (e *Engine) approvalAllowRuleStore() (store.ApprovalAllowRuleStore, bool) {
	if e == nil || store.IsNil(e.store) {
		return nil, false
	}
	rs, ok := e.store.(store.ApprovalAllowRuleStore)
	return rs, ok
}

// MatchApprovalAllowRule looks up an active, non-expired allow rule matching (agent, actionKind, toolName, risk).
func (e *Engine) MatchApprovalAllowRule(ctx context.Context, agent, actionKind, toolName, risk string) (store.ApprovalAllowRule, bool, error) {
	rs, ok := e.approvalAllowRuleStore()
	if !ok {
		return store.ApprovalAllowRule{}, false, nil
	}
	return rs.MatchApprovalAllowRule(ctx, agent, actionKind, toolName, risk, e.now())
}

// ListApprovalAllowRules returns persisted allowlist rules from the workspace store.
func (e *Engine) ListApprovalAllowRules(ctx context.Context, includeRevoked bool, limit int) ([]store.ApprovalAllowRule, error) {
	rs, ok := e.approvalAllowRuleStore()
	if !ok {
		return []store.ApprovalAllowRule{}, nil
	}
	return rs.ListApprovalAllowRules(ctx, includeRevoked, limit)
}

// CreateApprovalAllowRule validates and persists a scoped allowlist rule and writes an audit_logs entry.
func (e *Engine) CreateApprovalAllowRule(ctx context.Context, rule store.ApprovalAllowRule) (store.ApprovalAllowRule, error) {
	rs, ok := e.approvalAllowRuleStore()
	if !ok {
		return store.ApprovalAllowRule{}, errcode.ErrConfigInvalid.WithMsg("approval allowlist store is not configured")
	}
	created, err := rs.CreateApprovalAllowRule(ctx, rule)
	if err != nil {
		e.recordAudit(ctx, guard.NonEmpty(rule.CreatedBy, "operator"), auditActionAllowRuleDenied,
			guard.NonEmpty(rule.SourceApprovalID, rule.Agent), approvalAuditDenied, logger.RedactSecrets(err.Error()), 0)
		return store.ApprovalAllowRule{}, err
	}
	e.recordAudit(ctx, guard.NonEmpty(created.CreatedBy, "operator"), auditActionAllowRuleCreate, created.ID, "ok",
		fmt.Sprintf("rule_id=%s source_approval_id=%s agent=%s action_kind=%s tool_pattern=%s max_risk=%s",
			created.ID, created.SourceApprovalID, created.Agent, created.ActionKind, created.ToolPattern, created.MaxRisk),
		0)
	return created, nil
}

// RevokeApprovalAllowRule revokes an active allowlist rule and writes a structured audit_logs entry.
func (e *Engine) RevokeApprovalAllowRule(ctx context.Context, id, actor string) (store.ApprovalAllowRule, error) {
	rs, ok := e.approvalAllowRuleStore()
	if !ok {
		return store.ApprovalAllowRule{}, errcode.ErrConfigInvalid.WithMsg("approval allowlist store is not configured")
	}
	revoked, err := rs.RevokeApprovalAllowRule(ctx, id, actor)
	if err != nil {
		return store.ApprovalAllowRule{}, err
	}
	e.recordAudit(ctx, guard.NonEmpty(strings.TrimSpace(actor), "operator"), auditActionAllowRuleRevoke, revoked.ID, "ok",
		fmt.Sprintf("rule_id=%s agent=%s action_kind=%s tool_pattern=%s revoked_at=%s",
			revoked.ID, revoked.Agent, revoked.ActionKind, revoked.ToolPattern, revoked.RevokedAt),
		0)
	return revoked, nil
}

func (e *Engine) persistAllowRuleForApprovedAction(
	ctx context.Context,
	apr store.Approval,
	payload ApprovalPayload,
	actorID string,
	start time.Time,
) (store.ApprovalAllowRule, error) {
	elig := EvaluateApprovalAllowSimilarForApproval(apr, payload)
	if !elig.Eligible {
		e.recordAudit(ctx, actorID, auditActionAllowRuleDenied, apr.ID, approvalAuditDenied, elig.Reason, time.Since(start).Milliseconds())
		return store.ApprovalAllowRule{}, errcode.ErrSecurityHighRisk.WithMsg(
			fmt.Sprintf("approval %s is not eligible for allow_similar: %s", apr.ID, elig.Reason),
		)
	}
	return e.CreateApprovalAllowRule(ctx, store.ApprovalAllowRule{
		Agent:            apr.TargetAgent,
		ActionKind:       apr.Kind,
		ToolPattern:      elig.ToolPattern,
		MaxRisk:          elig.RiskLevel,
		CreatedBy:        actorID,
		SourceApprovalID: apr.ID,
	})
}

func (e *Engine) tryAutoApproveToolCall(
	ctx context.Context,
	p *dispatchPipeline,
	firstToolName, firstArgsJSON, firstToolCallID, executorName, firstContinuationJSON string,
	firstPayload ApprovalPayload,
	firstElig sdk.ApprovalAllowEligibility,
) (sdk.DispatchResult, bool, *stageExit) {
	if !firstElig.Eligible {
		return sdk.DispatchResult{}, false, nil
	}
	ev, route, start := p.ev, p.route, p.start
	rule, matched, err := e.MatchApprovalAllowRule(ctx, route.AgentName, store.ApprovalKindToolApproval, firstToolName, firstElig.RiskLevel)
	if err != nil || !matched {
		return sdk.DispatchResult{}, false, nil
	}

	stubApr := store.Approval{
		ID:          "auto:" + rule.ID,
		Kind:        store.ApprovalKindToolApproval,
		TargetAgent: route.AgentName,
		Channel:     ev.Channel,
		ThreadID:    ev.ThreadID,
	}
	resumer, resErr := e.resolveToolApprovalResumer(ctx, stubApr, firstPayload)
	if resErr != nil {
		return sdk.DispatchResult{}, false, nil
	}

	execCtx := ctx
	if cfg := e.currentConfig(); cfg != nil {
		if reqTools := cfg.EffectiveRequireApprovalTools(route.AgentName); len(reqTools) > 0 {
			execCtx = guard.WithRequireApprovalTools(execCtx, reqTools)
		}
	}

	curTool := firstToolName
	curArgs := firstArgsJSON
	curCallID := firstToolCallID
	curCont := firstContinuationJSON
	curRule := rule
	curElig := firstElig

	for hop := 0; hop < maxAutoAllowToolHops; hop++ {
		fp := guard.ComputeToolApprovalFingerprint(route.AgentName, ev.Channel, ev.ThreadID, curTool, curArgs)
		e.recordAudit(ctx, ev.ActorID, auditActionApprovalAutoAllowed, route.AgentName, "ok",
			fmt.Sprintf("rule_id=%s action_kind=%s tool=%s risk=%s fp=%s",
				curRule.ID, store.ApprovalKindToolApproval, curTool, curElig.RiskLevel, fp),
			time.Since(start).Milliseconds())

		resumeRes, callErr := resumer.ResumeApprovedTool(execCtx, guard.ToolApprovalResumeRequest{
			ApprovalID:        "auto:" + curRule.ID,
			TargetFingerprint: fp,
			AgentName:         route.AgentName,
			Channel:           ev.Channel,
			ThreadID:          ev.ThreadID,
			ToolName:          curTool,
			ArgsJSON:          curArgs,
			ToolCallID:        curCallID,
			ContinuationJSON:  curCont,
			ActorID:           ev.ActorID,
			RequestID:         ev.RequestID,
		})
		if callErr != nil {
			e.recordAudit(ctx, ev.ActorID, auditActionToolApproval, route.AgentName, approvalAuditError,
				logger.RedactSecrets(callErr.Error()), time.Since(start).Milliseconds())
			return sdk.DispatchResult{}, false, &stageExit{err: errcode.ErrExecutorFailed.WithMsg(logger.RedactSecrets(callErr.Error())).Wrap(callErr)}
		}
		if resumeRes.Dispatch.Usage != nil {
			e.recordUsage(ctx, ev.ActorID, route.AgentName, resumeRes.Dispatch)
		}
		next := resumeRes.NextApprovalRequired
		if next == nil || strings.TrimSpace(next.ToolName) == "" {
			p.executed = true
			if resumeRes.Dispatch.Metadata == nil {
				resumeRes.Dispatch.Metadata = make(map[string]string, 1)
			}
			resumeRes.Dispatch.Metadata[sdk.MetaKeyAllowRuleID] = curRule.ID
			return resumeRes.Dispatch, true, nil
		}

		nextSubject := fmt.Sprintf("Tool approval: %s", strings.TrimSpace(next.ToolName))
		nextPayload, nextSummary := buildToolApprovalPayloadAndSummary(
			ev.Channel,
			ev.ThreadID,
			route.AgentName,
			guard.TruncateRunes(p.untrusted, 1000),
			ev.Text,
			p.meta,
			next.ToolName,
			next.ArgsJSON,
			next.ToolCallID,
			executorName,
			next.ContinuationJSON,
			resumeRes.Dispatch.Attention,
		)
		nextElig := EvaluateApprovalAllowSimilarForApproval(store.Approval{
			Kind:        store.ApprovalKindToolApproval,
			TargetAgent: route.AgentName,
			Subject:     nextSubject,
		}, nextPayload)
		if nextElig.Eligible {
			if nextRule, nextOK, mErr := e.MatchApprovalAllowRule(ctx, route.AgentName, store.ApprovalKindToolApproval, next.ToolName, nextElig.RiskLevel); mErr == nil && nextOK {
				curTool = strings.TrimSpace(next.ToolName)
				curArgs = next.ArgsJSON
				curCallID = next.ToolCallID
				curCont = next.ContinuationJSON
				curRule = nextRule
				curElig = nextElig
				continue
			}
		}

		// Subsequent tool call is not covered by an active allow rule -> enqueue normal manual approval.
		apr, aprErr := e.RequestApproval(ctx, store.ApprovalKindToolApproval, route.AgentName, nextSubject, nextPayload, ev.Channel, ev.ThreadID)
		if aprErr != nil {
			e.recordAudit(ctx, ev.ActorID, auditActionToolApproval, route.AgentName, approvalAuditError, logger.RedactSecrets(aprErr.Error()), time.Since(start).Milliseconds())
			return sdk.DispatchResult{}, false, &stageExit{err: aprErr}
		}
		e.deliverApprovalCard(ctx, apr, ev, nextSummary)
		att := AttentionFromApproval(apr, e.MintActionConfirmURL(apr))
		durationMS := time.Since(start).Milliseconds()
		e.recordAudit(ctx, ev.ActorID, auditActionToolApproval, apr.ID, metricStatusPendingApproval,
			fmt.Sprintf("tool=%s agent=%s fp=%s", next.ToolName, route.AgentName, apr.TargetFingerprint), durationMS)
		reply := fmt.Sprintf("Tool %q requires approval (%s).", next.ToolName, apr.ID)
		if cfg := e.currentConfig(); cfg != nil {
			if pfx := strings.TrimSpace(cfg.Identity.ReplyPrefix); pfx != "" {
				reply = pfx + " " + reply
			}
		}
		return sdk.DispatchResult{}, false, &stageExit{
			result: HandleResult{
				RequestID:           ev.RequestID,
				Status:              metricStatusPendingApproval,
				Route:               route,
				Reply:               reply,
				SuppressSourceReply: true,
				Dispatch:            &resumeRes.Dispatch,
				Attention:           att,
				GateState:           &p.gate,
				Approval:            &apr,
				DurationMS:          durationMS,
			},
		}
	}

	return sdk.DispatchResult{}, false, nil
}
