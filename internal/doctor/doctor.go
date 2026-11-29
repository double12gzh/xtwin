// Package doctor aggregates actionable workspace, store, executor, plugin, MCP, and sync-freshness health checks.
package doctor

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// Summary is the full JSON health diagnosis returned by `xtwin doctor`.
type Summary struct {
	OK           bool               `json:"ok"`
	OverallState sdk.HealthState    `json:"overall_state"`
	Workspace    string             `json:"workspace"`
	Preset       string             `json:"preset"`
	ExecutorType string             `json:"executor_type"`
	GateMode     string             `json:"gate_mode"`
	Paused       bool               `json:"paused"`
	Checks       []sdk.HealthReport `json:"checks"`
	PluginCount  int                `json:"plugin_count"`
	MCPCount     int                `json:"mcp_count"`
	CheckedAt    string             `json:"checked_at"`
}

// Run evaluates all workspace components and returns a structured, actionable Summary.
func Run(ctx context.Context, cfg *config.Config, st *store.Store, host *pluginhost.Host) Summary {
	return RunWithTools(ctx, cfg, st, host, nil)
}

// RunWithTools evaluates all workspace components plus live MCP server probes when tools is non-nil.
func RunWithTools(ctx context.Context, cfg *config.Config, st *store.Store, host *pluginhost.Host, tools sdk.ToolProvider) Summary {
	checks := make([]sdk.HealthReport, 0, 8)

	// 1. Workspace config check.
	checks = append(checks, sdk.HealthReport{
		Name:   "workspace_config",
		Kind:   "core",
		State:  sdk.HealthHealthy,
		Detail: fmt.Sprintf("loaded %s (preset=%s, agents=%d)", cfg.ConfigPath, cfg.Preset, len(cfg.Agents)),
	})

	// 2. Agent SOUL files check.
	missingSouls := 0
	for _, agent := range cfg.Agents {
		if agent.SoulFile != "" {
			if _, err := os.Stat(agent.SoulFile); err != nil {
				missingSouls++
			}
		}
	}
	if missingSouls > 0 {
		checks = append(checks, sdk.HealthReport{
			Name:       "agent_souls",
			Kind:       "core",
			State:      sdk.HealthWarning,
			Detail:     fmt.Sprintf("%d configured SOUL.md file(s) not found", missingSouls),
			ActionHint: "verify soul_file paths in config.yaml or regenerate via 'xtwin init'",
		})
	} else {
		checks = append(checks, sdk.HealthReport{
			Name:   "agent_souls",
			Kind:   "core",
			State:  sdk.HealthHealthy,
			Detail: fmt.Sprintf("all %d agent persona file(s) verified", len(cfg.Agents)),
		})
	}

	// 3. SQLite store & gate check.
	gateMode := cfg.Gate.Mode
	paused := cfg.Gate.Paused
	if st != nil {
		if gs, err := st.GetGateState(ctx); err == nil {
			gateMode = gs.Mode
			paused = gs.Paused
			checks = append(checks, sdk.HealthReport{
				Name:   "sqlite_store",
				Kind:   "store",
				State:  sdk.HealthHealthy,
				Detail: fmt.Sprintf("SQLite ready at %s (gate=%s, paused=%v)", st.DBPath(), gs.Mode, gs.Paused),
			})
		} else {
			checks = append(checks, sdk.HealthReport{
				Name:       "sqlite_store",
				Kind:       "store",
				State:      sdk.HealthDanger,
				Detail:     err.Error(),
				ActionHint: "verify write permissions on workspace.data_dir",
			})
		}
		checks = append(checks,
			checkCursorFreshness(ctx, st),
			checkOutboxUncertain(ctx, st),
			checkDeferredQueue(ctx, cfg, st),
		)
		if cfg.Budget.MonthlyLimitUSD > 0 {
			checks = append(checks, checkBudgetHealth(ctx, cfg, st))
		}
	}

	// 4. Active workspace & per-agent executors + external hook plugins check.
	if host != nil {
		checkedExecutors := make(map[string]struct{}, len(cfg.Agents)+1)
		executorNames := make([]string, 0, len(cfg.Agents)+1)
		if defExec := strings.ToLower(strings.TrimSpace(cfg.Executor.Type)); defExec != "" {
			checkedExecutors[defExec] = struct{}{}
			executorNames = append(executorNames, defExec)
		}
		extraExecs := make([]string, 0, len(cfg.Agents))
		for _, agent := range cfg.Agents {
			if ae := strings.ToLower(strings.TrimSpace(agent.Executor)); ae != "" {
				if _, seen := checkedExecutors[ae]; !seen {
					checkedExecutors[ae] = struct{}{}
					extraExecs = append(extraExecs, ae)
				}
			}
		}
		sort.Strings(extraExecs)
		executorNames = append(executorNames, extraExecs...)

		for _, execName := range executorNames {
			if ex, ok := host.ResolveExecutor(execName); ok {
				checks = append(checks, ex.Health(ctx))
			} else {
				checks = append(checks, sdk.HealthReport{
					Name:       "executor:" + execName,
					Kind:       "executor",
					State:      sdk.HealthDanger,
					Detail:     fmt.Sprintf("configured executor %q is not registered", execName),
					ActionHint: "set executor.type / agents.<name>.executor to echo, openai, cli, pi, or install the matching plugin",
				})
			}
		}
		for _, rep := range host.HealthReports(ctx) {
			if rep.Kind == string(sdk.PluginKindExecutor) {
				continue // Active executors already checked above; avoid flagging unused built-ins.
			}
			checks = append(checks, rep)
		}
	}

	// 5. MCP servers live health probes (falls back to declaration count if no ToolProvider wired).
	if len(cfg.MCPServers) > 0 {
		if tools != nil {
			checks = append(checks, tools.Health(ctx)...)
		} else {
			checks = append(checks, sdk.HealthReport{
				Name:   "mcp_servers",
				Kind:   "mcp",
				State:  sdk.HealthHealthy,
				Detail: fmt.Sprintf("%d MCP server(s) declared in workspace config", len(cfg.MCPServers)),
			})
		}
	}

	overall := aggregateState(checks)
	pluginCount := 0
	if host != nil {
		pluginCount = len(host.List())
	}

	return Summary{
		OK:           overall != sdk.HealthDanger,
		OverallState: overall,
		Workspace:    cfg.Workspace.Name,
		Preset:       cfg.Preset,
		ExecutorType: cfg.Executor.Type,
		GateMode:     gateMode,
		Paused:       paused,
		Checks:       checks,
		PluginCount:  pluginCount,
		MCPCount:     len(cfg.MCPServers),
		CheckedAt:    time.Now().UTC().Format(time.RFC3339),
	}
}

func checkCursorFreshness(ctx context.Context, st *store.Store) sdk.HealthReport {
	cursors, err := st.ListCursors(ctx)
	if err != nil {
		return sdk.HealthReport{
			Name:       "sync_freshness",
			Kind:       "sync",
			State:      sdk.HealthWarning,
			Detail:     fmt.Sprintf("failed reading sync cursors: %v", err),
			ActionHint: "inspect SQLite sync_cursors table",
		}
	}
	return evaluateCursorFreshness(cursors, time.Now().UTC())
}

func evaluateCursorFreshness(cursors []store.SyncCursor, now time.Time) sdk.HealthReport {
	if len(cursors) == 0 {
		return sdk.HealthReport{
			Name:   "sync_freshness",
			Kind:   "sync",
			State:  sdk.HealthHealthy,
			Detail: "no background sync watchers active yet",
		}
	}
	checked := 0
	stale := 0
	for _, c := range cursors {
		// One-shot row deduplication markers only advance when row content changes; skip from heartbeat staleness checks.
		if strings.HasPrefix(c.Key, "tracker_row:") {
			continue
		}
		checked++
		if ts, parseErr := time.Parse(time.RFC3339, c.UpdatedAt); parseErr == nil {
			if now.Sub(ts) > 60*time.Minute {
				stale++
			}
		}
	}
	if checked == 0 {
		return sdk.HealthReport{
			Name:   "sync_freshness",
			Kind:   "sync",
			State:  sdk.HealthHealthy,
			Detail: "no periodic sync heartbeat cursors recorded yet",
		}
	}
	if stale > 0 {
		return sdk.HealthReport{
			Name:       "sync_freshness",
			Kind:       "sync",
			State:      sdk.HealthWarning,
			Detail:     fmt.Sprintf("%d/%d sync cursor(s) have not updated in >60m", stale, checked),
			ActionHint: "check background daemon and external connector logs",
		}
	}
	return sdk.HealthReport{
		Name:   "sync_freshness",
		Kind:   "sync",
		State:  sdk.HealthHealthy,
		Detail: fmt.Sprintf("all %d sync cursor(s) fresh (<60m)", checked),
	}
}

func checkBudgetHealth(ctx context.Context, cfg *config.Config, st *store.Store) sdk.HealthReport {
	summary, err := st.MonthlyUsageSummary(ctx, "", cfg.Budget.MonthlyLimitUSD, cfg.Budget.WarnPercent)
	if err != nil {
		return sdk.HealthReport{
			Name:       "budget",
			Kind:       "budget",
			State:      sdk.HealthWarning,
			Detail:     fmt.Sprintf("failed reading monthly usage summary: %v", err),
			ActionHint: "inspect SQLite usage_logs table via 'xtwin usage summary'",
		}
	}
	detail := fmt.Sprintf("month=%s spend=$%.4f / $%.2f (%.1f%%, projected=$%.4f, hard_stop=%v)",
		summary.Month, summary.TotalCostUSD, summary.MonthlyLimitUSD, summary.UsedPercent, summary.ProjectedMonthUSD, cfg.Budget.HardStop)
	switch summary.RiskLevel {
	case store.BudgetRiskDanger:
		return sdk.HealthReport{
			Name:       "budget",
			Kind:       "budget",
			State:      sdk.HealthDanger,
			Detail:     detail,
			ActionHint: "inspect spend via 'xtwin usage summary' or adjust budget.monthly_limit_usd in config.yaml",
		}
	case store.BudgetRiskWarning:
		return sdk.HealthReport{
			Name:       "budget",
			Kind:       "budget",
			State:      sdk.HealthWarning,
			Detail:     detail,
			ActionHint: "monitor spend via 'xtwin usage summary' before monthly limit is hit",
		}
	default:
		return sdk.HealthReport{
			Name:   "budget",
			Kind:   "budget",
			State:  sdk.HealthHealthy,
			Detail: detail,
		}
	}
}

func aggregateState(checks []sdk.HealthReport) sdk.HealthState {
	overall := sdk.HealthHealthy
	for _, c := range checks {
		switch c.State {
		case sdk.HealthDanger:
			return sdk.HealthDanger
		case sdk.HealthWarning:
			overall = sdk.HealthWarning
		}
	}
	return overall
}

const (
	doctorKindOutbox           = "outbox"
	doctorCheckOutboxUncertain = "outbox_uncertain"
	doctorCheckDeferredQueue   = "deferred_queue"
	outboxStallThreshold       = 5 * time.Minute
	outboxUncertainHint        = "inspect via 'xtwin effect list --status uncertain' and resolve with 'xtwin effect reconcile <id> --to succeeded|dropped --evidence \"...\"'"
	defaultDeferredCapacity    = 200
)

func checkOutboxUncertain(ctx context.Context, st *store.Store) sdk.HealthReport {
	items, err := st.ListEffects(ctx, store.EffectFilterUncertain, 200)
	if err != nil {
		return sdk.HealthReport{
			Name:       doctorCheckOutboxUncertain,
			Kind:       doctorKindOutbox,
			State:      sdk.HealthWarning,
			Detail:     fmt.Sprintf("failed reading uncertain outbox effects: %s", logger.RedactSecrets(err.Error())),
			ActionHint: outboxUncertainHint,
		}
	}
	if len(items) == 0 {
		return sdk.HealthReport{
			Name:   doctorCheckOutboxUncertain,
			Kind:   doctorKindOutbox,
			State:  sdk.HealthHealthy,
			Detail: "no uncertain outbox effects",
		}
	}

	now := time.Now().UTC()
	stalled := 0
	var oldestAge time.Duration
	for _, eff := range items {
		if ts, parseErr := time.Parse(time.RFC3339, eff.UpdatedAt); parseErr == nil {
			age := now.Sub(ts)
			if age < 0 {
				age = 0
			}
			if age > oldestAge {
				oldestAge = age
			}
			if age > outboxStallThreshold {
				stalled++
			}
		}
	}
	if stalled > 0 {
		return sdk.HealthReport{
			Name:       doctorCheckOutboxUncertain,
			Kind:       doctorKindOutbox,
			State:      sdk.HealthWarning,
			Detail:     fmt.Sprintf("%d stalled (>5m) of %d uncertain outbox effect(s) (oldest=%s)", stalled, len(items), oldestAge.Round(time.Second)),
			ActionHint: outboxUncertainHint,
		}
	}
	return sdk.HealthReport{
		Name:       doctorCheckOutboxUncertain,
		Kind:       doctorKindOutbox,
		State:      sdk.HealthHealthy,
		Detail:     fmt.Sprintf("%d recent uncertain outbox effect(s) (oldest=%s)", len(items), oldestAge.Round(time.Second)),
		ActionHint: outboxUncertainHint,
	}
}

func checkDeferredQueue(ctx context.Context, cfg *config.Config, st *store.Store) sdk.HealthReport {
	capacity := defaultDeferredCapacity
	if cfg != nil && cfg.Outbox.DeferredMaxItems > 0 {
		capacity = cfg.Outbox.DeferredMaxItems
	}
	items, err := st.ListPendingDeferredEvents(ctx, 200)
	if err != nil {
		return sdk.HealthReport{
			Name:       doctorCheckDeferredQueue,
			Kind:       doctorKindOutbox,
			State:      sdk.HealthWarning,
			Detail:     fmt.Sprintf("failed reading deferred event queue: %s", logger.RedactSecrets(err.Error())),
			ActionHint: "inspect via 'xtwin deferred list' and replay via 'xtwin deferred replay'",
		}
	}
	if len(items) == 0 {
		return sdk.HealthReport{
			Name:   doctorCheckDeferredQueue,
			Kind:   doctorKindOutbox,
			State:  sdk.HealthHealthy,
			Detail: fmt.Sprintf("no pending deferred events (capacity=%d)", capacity),
		}
	}

	now := time.Now().UTC()
	var oldestAge time.Duration
	for _, ev := range items {
		if ts, parseErr := time.Parse(time.RFC3339, ev.CreatedAt); parseErr == nil {
			age := now.Sub(ts)
			if age < 0 {
				age = 0
			}
			if age > oldestAge {
				oldestAge = age
			}
		}
	}
	return sdk.HealthReport{
		Name:       doctorCheckDeferredQueue,
		Kind:       doctorKindOutbox,
		State:      sdk.HealthWarning,
		Detail:     fmt.Sprintf("%d pending deferred event(s) awaiting replay (capacity=%d, oldest=%s)", len(items), capacity, oldestAge.Round(time.Second)),
		ActionHint: "inspect via 'xtwin deferred list' and replay via 'xtwin deferred replay'",
	}
}
