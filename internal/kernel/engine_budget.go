package kernel

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"weak"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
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
	if plugins := e.currentPlugins(); plugins != nil {
		_, _ = plugins.EvaluateHooks(ctx, sdk.HookStageOnAudit, sdk.HookPayload{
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
	cfg := e.currentConfig()
	model := ""
	if cfg != nil {
		model = cfg.Executor.Model
	}
	if dispRes.Metadata != nil && strings.TrimSpace(dispRes.Metadata["model"]) != "" {
		model = strings.TrimSpace(dispRes.Metadata["model"])
	} else if strings.TrimSpace(dispRes.Usage.Model) != "" {
		model = strings.TrimSpace(dispRes.Usage.Model)
	}
	var costUSD float64
	if cfg != nil {
		costUSD = cfg.Budget.CalculateCost(model, dispRes.Usage)
	}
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
	if cfg != nil && cfg.Budget.MonthlyLimitUSD > 0 {
		if sum, err := e.store.MonthlyUsageSummary(ctx, "", cfg.Budget.MonthlyLimitUSD, cfg.Budget.WarnPercent); err == nil && sum.RiskLevel != store.BudgetRiskSafe {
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
	cfg := e.currentConfig()
	if e.store == nil || cfg == nil || cfg.Budget.MonthlyLimitUSD <= 0 || !cfg.Budget.HardStop {
		return nil
	}
	summary, err := e.store.MonthlyUsageSummary(ctx, "", cfg.Budget.MonthlyLimitUSD, cfg.Budget.WarnPercent)
	if err != nil {
		return err
	}
	if summary.TotalCostUSD >= cfg.Budget.MonthlyLimitUSD {
		msg := fmt.Sprintf("monthly token budget limit exceeded ($%.4f / $%.2f USD)", summary.TotalCostUSD, cfg.Budget.MonthlyLimitUSD)
		e.recordAudit(ctx, actor, "budget.hard_stop", target, "blocked", msg, time.Since(start).Milliseconds())
		return errcode.ErrBudgetExceeded.WithMsg(msg)
	}
	return nil
}

func (e *Engine) executeWithSubprocessBudget(ctx context.Context, execImpl sdk.Executor, req sdk.DispatchRequest, interactive bool) (sdk.DispatchResult, error) {
	if strings.TrimSpace(req.AgentName) != "" {
		ctx = sdk.WithAgentName(ctx, req.AgentName)
	}
	if limiter := e.AgentConcurrencyLimiter(); limiter != nil && config.AgentConcurrencyLimiterFromContext(ctx) == nil {
		ctx = config.WithAgentConcurrencyLimiter(ctx, limiter.Acquire)
	}
	ctx = e.withSubprocessContext(ctx, interactive)

	var (
		guardMgr *guard.CommandGuardManager
		minted   string
	)
	_, hasDeclaredCaps := execImpl.(sdk.CapabilityExecutor)
	caps := sdk.ResolveExecutorCapabilities(execImpl)
	if !hasDeclaredCaps || caps.RequiresSubprocess {
		if mgr := e.commandGuardManager(ctx); mgr != nil {
			if err := mgr.EnsureShims(); err != nil {
				return sdk.DispatchResult{}, err
			}
			guardMgr = mgr
			req.Metadata = cloneMetadataMap(req.Metadata)
			req.Metadata[config.MetaKeyWorkerBinDir] = mgr.WorkerBinDir()
			if guard.IsOutboxCommandAuthorized(ctx) {
				tok, err := mgr.MintOutboxAuthToken()
				if err != nil {
					return sdk.DispatchResult{}, err
				}
				minted = tok
				req.Metadata[config.MetaKeyOutboxAuthToken] = tok
			}
		}
	}

	res, err := execImpl.Execute(ctx, req)
	if minted != "" && guardMgr != nil {
		_ = guardMgr.RevokeOutboxAuthToken(minted)
	}
	return res, err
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
	if guard.IsDeferredReplayContext(ctx) {
		ctx = execrt.WithHumanPriority(ctx, false)
		return sdk.WithInteractiveExecution(ctx, false)
	}
	if !sdk.HasInteractiveExecution(ctx) {
		var r *intake.Router
		if e != nil {
			r = e.router
		}
		humanPriority := execrt.IsHumanPriorityEvent(ev) || execrt.ClassifyEventLane(r, ev) != execrt.LaneWork
		if !humanPriority && !execrt.IsAutomatedBackgroundEvent(ev) && e != nil && e.HasActiveThreadTask(ctx, ev.Channel, ev.ThreadID) {
			humanPriority = true
		}
		interactive := execrt.IsInteractiveEvent(ev) || humanPriority || execrt.ClassifyEventLane(r, ev) != execrt.LaneWork
		ctx = sdk.WithInteractiveExecution(ctx, interactive)
		if !config.HasHumanPriority(ctx) {
			ctx = execrt.WithHumanPriority(ctx, humanPriority)
		}
	} else if !config.HasHumanPriority(ctx) {
		ctx = execrt.WithHumanPriority(ctx, sdk.IsInteractiveExecution(ctx))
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
func (e *Engine) SubprocessBudget() *execrt.SubprocessBudget {
	if e == nil {
		return nil
	}
	e.procBudgetMu.RLock()
	b := e.procBudget
	e.procBudgetMu.RUnlock()
	return b
}

// SetSubprocessBudget attaches an optional SubprocessBudget semaphore for OS child subprocess call sites.
func (e *Engine) SetSubprocessBudget(b *execrt.SubprocessBudget) {
	if e == nil {
		return
	}
	e.procBudgetMu.Lock()
	e.procBudget = b
	e.procBudgetMu.Unlock()
}

type engineBudgetExtras struct {
	mu           sync.Mutex
	agentLimiter *execrt.AgentConcurrencyLimiter
	commandGuard *guard.CommandGuardManager
	tempGuardDir string
}

var (
	engineExtrasMu sync.Mutex
	engineExtras   = make(map[weak.Pointer[Engine]]*engineBudgetExtras)
)

func getEngineBudgetExtras(e *Engine) *engineBudgetExtras {
	if e == nil {
		return nil
	}
	wp := weak.Make(e)
	engineExtrasMu.Lock()
	defer engineExtrasMu.Unlock()
	if ex, ok := engineExtras[wp]; ok {
		return ex
	}
	ex := &engineBudgetExtras{}
	engineExtras[wp] = ex
	runtime.AddCleanup(e, func(target weak.Pointer[Engine]) {
		engineExtrasMu.Lock()
		removed := engineExtras[target]
		delete(engineExtras, target)
		engineExtrasMu.Unlock()
		if removed != nil && removed.tempGuardDir != "" {
			_ = os.RemoveAll(removed.tempGuardDir)
		}
	}, wp)
	return ex
}

// AgentConcurrencyLimiter returns the Engine's per-agent concurrency limiter,
// lazily initializing one from e.cfg when unset.
func (e *Engine) AgentConcurrencyLimiter() *execrt.AgentConcurrencyLimiter {
	if e == nil {
		return nil
	}
	ex := getEngineBudgetExtras(e)
	ex.mu.Lock()
	defer ex.mu.Unlock()
	if ex.agentLimiter == nil {
		ex.agentLimiter = execrt.NewAgentConcurrencyLimiterFromConfig(e.currentConfig())
	}
	return ex.agentLimiter
}

// SetAgentConcurrencyLimiter attaches a custom per-agent concurrency limiter to Engine.
func (e *Engine) SetAgentConcurrencyLimiter(l *execrt.AgentConcurrencyLimiter) {
	if e == nil {
		return
	}
	ex := getEngineBudgetExtras(e)
	ex.mu.Lock()
	ex.agentLimiter = l
	ex.mu.Unlock()
}

// CommandGuardManager returns the Engine's declarative command-guard shim manager,
// lazily initializing it when workspace paths or explicit command_guards are configured.
func (e *Engine) CommandGuardManager() *guard.CommandGuardManager {
	return e.commandGuardManager(context.Background())
}

func (e *Engine) commandGuardManager(ctx context.Context) *guard.CommandGuardManager {
	if e == nil {
		return nil
	}
	ex := getEngineBudgetExtras(e)
	ex.mu.Lock()
	defer ex.mu.Unlock()
	if ex.commandGuard != nil {
		return ex.commandGuard
	}
	cfg := e.currentConfig()
	if cfg == nil {
		return nil
	}

	var dataDir string
	if d := strings.TrimSpace(cfg.Workspace.DataDir); d != "" {
		dataDir = d
	} else if ws := strings.TrimSpace(cfg.WorkspaceRoot); ws != "" {
		dataDir = filepath.Join(ws, "data")
	}

	if dataDir == "" {
		if len(cfg.CommandGuards) == 0 {
			return nil
		}
		tmpDir, err := os.MkdirTemp("", "xtwin-command-guard-*")
		if err != nil {
			logger.Warn(ctx, "failed to create temporary command guard directory", zap.Error(err))
			return nil
		}
		ex.tempGuardDir = tmpDir
		dataDir = tmpDir
	}

	mgr, err := guard.NewCommandGuardManager(
		filepath.Join(dataDir, "worker-bin"),
		filepath.Join(dataDir, "worker-tokens"),
		cfg.CommandGuards,
	)
	if err != nil {
		logger.Warn(ctx, "failed to initialize command guard manager", zap.Error(err))
		return nil
	}
	ex.commandGuard = mgr
	return mgr
}

// SetCommandGuardManager attaches a custom CommandGuardManager to Engine.
func (e *Engine) SetCommandGuardManager(m *guard.CommandGuardManager) {
	if e == nil {
		return
	}
	ex := getEngineBudgetExtras(e)
	ex.mu.Lock()
	ex.commandGuard = m
	ex.mu.Unlock()
}

func cloneMetadataMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return make(map[string]string, 2)
	}
	out := make(map[string]string, len(in)+2)
	for k, v := range in {
		out[k] = v
	}
	return out
}
