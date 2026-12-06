package kernel

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func (e *Engine) recordAudit(ctx context.Context, actor, action, target, status, summary string, durationMS int64) {
	if e.store == nil {
		return
	}
	if actor == "" {
		actor = "anonymous"
	}
	entry := store.AuditEntry{
		RequestID:  logger.RequestIDFromContext(ctx),
		Actor:      actor,
		Action:     action,
		Target:     target,
		Status:     status,
		Summary:    summary,
		DurationMS: durationMS,
	}
	if err := e.store.RecordAudit(ctx, entry); err != nil {
		logger.Warn(ctx, "failed to record audit entry", zap.Error(err))
	}
	if e.plugins != nil {
		_, _ = e.plugins.EvaluateHooks(ctx, sdk.HookStageOnAudit, sdk.HookPayload{
			Stage:      sdk.HookStageOnAudit,
			RequestID:  entry.RequestID,
			ActorID:    actor,
			Action:     action,
			AgentName:  target,
			Status:     status,
			Text:       logger.RedactSecrets(summary),
			DurationMS: durationMS,
		})
	}
}

func (e *Engine) recordUsage(ctx context.Context, actor, agentName string, dispRes sdk.DispatchResult) {
	if e.store == nil || dispRes.Usage == nil {
		return
	}
	model := e.cfg.Executor.Model
	if dispRes.Metadata != nil && strings.TrimSpace(dispRes.Metadata["model"]) != "" {
		model = strings.TrimSpace(dispRes.Metadata["model"])
	}
	costUSD := e.cfg.Budget.CalculateCost(model, dispRes.Usage)
	if costUSD == 0 && dispRes.Usage.CostUSD > 0 {
		costUSD = dispRes.Usage.CostUSD
	}
	entry := store.UsageEntry{
		RequestID:           logger.RequestIDFromContext(ctx),
		Actor:               actor,
		AgentName:           agentName,
		Executor:            dispRes.Executor,
		Model:               model,
		PromptTokens:        dispRes.Usage.PromptTokens,
		CompletionTokens:    dispRes.Usage.CompletionTokens,
		CacheReadTokens:     dispRes.Usage.CacheReadTokens,
		CacheCreationTokens: dispRes.Usage.CacheCreationTokens,
		TotalTokens:         dispRes.Usage.TotalTokens,
		CostUSD:             costUSD,
	}
	if err := e.store.RecordUsage(ctx, entry); err != nil {
		logger.Warn(ctx, "failed to record usage entry", zap.Error(err))
		return
	}
	if e.cfg.Budget.MonthlyLimitUSD > 0 {
		if sum, err := e.store.MonthlyUsageSummary(ctx, "", e.cfg.Budget.MonthlyLimitUSD, e.cfg.Budget.WarnPercent); err == nil && sum.RiskLevel != store.BudgetRiskSafe {
			logger.Warn(ctx, "monthly budget threshold reached",
				zap.String("risk_level", sum.RiskLevel),
				zap.Float64("total_cost_usd", sum.TotalCostUSD),
				zap.Float64("projected_month_usd", sum.ProjectedMonthUSD),
				zap.Float64("monthly_limit_usd", sum.MonthlyLimitUSD),
			)
		}
	}
}

func (e *Engine) checkBudget(ctx context.Context, actor, target string, start time.Time) error {
	if e.store == nil || e.cfg.Budget.MonthlyLimitUSD <= 0 || !e.cfg.Budget.HardStop {
		return nil
	}
	summary, err := e.store.MonthlyUsageSummary(ctx, "", e.cfg.Budget.MonthlyLimitUSD, e.cfg.Budget.WarnPercent)
	if err != nil {
		return err
	}
	if summary.TotalCostUSD >= e.cfg.Budget.MonthlyLimitUSD {
		msg := fmt.Sprintf("monthly token budget limit exceeded ($%.4f / $%.2f USD)", summary.TotalCostUSD, e.cfg.Budget.MonthlyLimitUSD)
		e.recordAudit(ctx, actor, "budget.hard_stop", target, "blocked", msg, time.Since(start).Milliseconds())
		return errcode.ErrBudgetExceeded.WithMsg(msg)
	}
	return nil
}

func (e *Engine) executeWithSubprocessBudget(ctx context.Context, execImpl sdk.Executor, req sdk.DispatchRequest, interactive bool) (sdk.DispatchResult, error) {
	if strings.TrimSpace(req.AgentName) != "" {
		ctx = sdk.WithAgentName(ctx, req.AgentName)
	}
	ctx = e.withSubprocessContext(ctx, interactive)
	return execImpl.Execute(ctx, req)
}

// AttachSubprocessContext attaches the Engine's SubprocessBudget limiter (when unset on ctx)
// and classifies interactive vs background execution for ev when ctx has no explicit flag.
func (e *Engine) AttachSubprocessContext(ctx context.Context, ev sdk.Event) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if b := e.SubprocessBudget(); b != nil && sdk.SubprocessLimiterFromContext(ctx) == nil {
		ctx = sdk.WithSubprocessLimiter(ctx, b.Acquire)
	}
	if isDeferredReplayContext(ctx) {
		return sdk.WithInteractiveExecution(ctx, false)
	}
	if !sdk.HasInteractiveExecution(ctx) {
		var r *Router
		if e != nil {
			r = e.router
		}
		interactive := IsInteractiveEvent(ev) || ClassifyEventLane(r, ev) != LaneWork
		ctx = sdk.WithInteractiveExecution(ctx, interactive)
	}
	return ctx
}

func (e *Engine) withSubprocessContext(ctx context.Context, interactive bool) context.Context {
	ctx = sdk.WithInteractiveExecution(ctx, interactive)
	if b := e.SubprocessBudget(); b != nil {
		ctx = sdk.WithSubprocessLimiter(ctx, b.Acquire)
	}
	return ctx
}

// SubprocessBudget returns the Engine's configured SubprocessBudget, or nil when unset.
func (e *Engine) SubprocessBudget() *SubprocessBudget {
	if e == nil {
		return nil
	}
	e.procBudgetMu.RLock()
	b := e.procBudget
	e.procBudgetMu.RUnlock()
	return b
}

// SetSubprocessBudget attaches an optional SubprocessBudget semaphore for OS child subprocess call sites.
func (e *Engine) SetSubprocessBudget(b *SubprocessBudget) {
	if e == nil {
		return
	}
	e.procBudgetMu.Lock()
	e.procBudget = b
	e.procBudgetMu.Unlock()
}
