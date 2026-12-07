// Package doctor aggregates actionable workspace, store, executor, plugin, MCP, and sync-freshness health checks.
package doctor

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/knowledge"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/service"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// Semantic CLI exit codes emitted by `xtwin doctor`.
const (
	ExitCodeHealthy             = 0
	ExitCodeRuntimeIssue        = 1
	ExitCodeReconcileNeed       = 2
	ExitCodeConfigOrStore       = 3
	DefaultMaxSystemPromptChars = 24000
)

// Summary is the full JSON health diagnosis returned by `xtwin doctor`.
type Summary struct {
	OK           bool               `json:"ok"`
	ExitCode     int                `json:"exit_code"`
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

// Store defines the persistence contract inspected by workspace health diagnostics.
// It avoids SQLite-specific methods such as DBPath so any storage backend can plug in cleanly.
type Store interface {
	store.BackendDescriber
	store.CursorStore
	store.KnowledgeStore
	GetGateState(ctx context.Context) (store.GateState, error)
	MonthlyUsageSummary(ctx context.Context, yearMonth string, limitUSD, warnPct float64) (store.UsageSummary, error)
	ListEffects(ctx context.Context, statusFilter string, limit int) ([]store.Effect, error)
	ListPendingDeferredEvents(ctx context.Context, limit int) ([]store.DeferredEvent, error)
	ListDeadLetterDeferredEvents(ctx context.Context, limit int) ([]store.DeferredEvent, error)
}

// Run evaluates all workspace components and returns a structured, actionable Summary.
func Run(ctx context.Context, cfg *config.Config, st Store, host *pluginhost.Host) Summary {
	return RunWithTools(ctx, cfg, st, host, nil)
}

// RunWithTools evaluates all workspace components plus live MCP server probes when tools is non-nil.
func RunWithTools(ctx context.Context, cfg *config.Config, st Store, host *pluginhost.Host, tools sdk.ToolProvider) Summary {
	if store.IsNil(st) {
		st = nil
	}
	checks := make([]sdk.HealthReport, 0, 8)

	// 1. Workspace config check.
	checks = append(checks, sdk.HealthReport{
		Name:   "workspace_config",
		Kind:   "core",
		State:  sdk.HealthHealthy,
		Detail: fmt.Sprintf("loaded %s (preset=%s, agents=%d)", cfg.ConfigPath, cfg.Preset, len(cfg.Agents)),
	})

	// 2. Agent SOUL files & prompt fragment check.
	missingSouls := 0
	for _, agent := range cfg.Agents {
		if agent.SoulFile != "" {
			if _, err := os.Stat(agent.SoulFile); err != nil {
				missingSouls++
			}
		}
	}
	soulFragProblems := cfg.ValidateAgentSoulFragments()
	switch {
	case missingSouls > 0:
		checks = append(checks, sdk.HealthReport{
			Name:       "agent_souls",
			Kind:       "core",
			State:      sdk.HealthWarning,
			Detail:     fmt.Sprintf("%d configured SOUL.md file(s) not found", missingSouls),
			ActionHint: "verify soul_file paths in config.yaml or regenerate via 'xtwin init'",
		})
	case len(soulFragProblems) > 0:
		checks = append(checks, sdk.HealthReport{
			Name:       "agent_souls",
			Kind:       "core",
			State:      sdk.HealthWarning,
			Detail:     fmt.Sprintf("invalid prompt fragment directive(s) in SOUL.md: %s", logger.RedactSecrets(strings.Join(soulFragProblems, "; "))),
			ActionHint: "ensure {{fragment:<name>}} files exist as regular .md files under agents/fragments/",
		})
	default:
		checks = append(checks, sdk.HealthReport{
			Name:   "agent_souls",
			Kind:   "core",
			State:  sdk.HealthHealthy,
			Detail: fmt.Sprintf("all %d agent persona file(s) verified", len(cfg.Agents)),
		})
	}

	// 2b. System prompt character budget check (SOUL.md + L1 SKILL.md).
	checks = append(checks, checkPromptCharBudget(cfg, host))

	// 3. Primary store & gate check.
	gateMode := cfg.Gate.Mode
	paused := cfg.Gate.Paused
	var (
		uncertainEffectsCount   int
		deadLetterDeferredCount int
	)
	if st != nil {
		backendName := strings.TrimSpace(st.BackendName())
		if backendName == "" {
			backendName = "primary"
		}
		storeCheckName := backendName + "_store"
		var integrityErr error
		if verifier, ok := st.(interface{ VerifyIntegrity(context.Context) error }); ok {
			integrityErr = verifier.VerifyIntegrity(ctx)
		}
		if integrityErr != nil {
			checks = append(checks, sdk.HealthReport{
				Name:       storeCheckName,
				Kind:       "store",
				State:      sdk.HealthDanger,
				Detail:     logger.RedactSecrets(integrityErr.Error()),
				ActionHint: "inspect .corrupt.<unix> snapshot and restore via 'xtwin store restore <backup.db>'",
			})
		} else if gs, err := st.GetGateState(ctx); err == nil {
			gateMode = gs.Mode
			paused = gs.Paused
			checks = append(checks, sdk.HealthReport{
				Name:   storeCheckName,
				Kind:   "store",
				State:  sdk.HealthHealthy,
				Detail: fmt.Sprintf("%s (gate=%s, paused=%v)", st.BackendInfo(), gs.Mode, gs.Paused),
			})
		} else {
			checks = append(checks, sdk.HealthReport{
				Name:       storeCheckName,
				Kind:       "store",
				State:      sdk.HealthDanger,
				Detail:     logger.RedactSecrets(err.Error()),
				ActionHint: "verify store connectivity and write permissions on workspace.data_dir",
			})
		}
		outboxRep, uncCount := checkOutboxUncertainWithCount(ctx, st)
		defRep, dlCount := checkDeferredQueueWithDeadLetters(ctx, cfg, st)
		uncertainEffectsCount = uncCount
		deadLetterDeferredCount = dlCount
		checks = append(checks,
			checkCursorFreshness(ctx, st),
			outboxRep,
			defRep,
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

	// 5. MCP servers & configured remote nodes live health probes (falls back to declaration count if no ToolProvider wired).
	if len(cfg.MCPServers) > 0 || len(cfg.RemoteNodes) > 0 {
		if tools != nil {
			for _, rep := range tools.Health(ctx) {
				if rep.Kind == doctorKindKnowledge && cfg != nil && cfg.Knowledge.Enabled {
					continue // Knowledge vaults are comprehensively probed in section 6 below.
				}
				if strings.TrimSpace(rep.Name) == "" {
					continue
				}
				checks = append(checks, rep)
			}
		} else if len(cfg.MCPServers) > 0 {
			checks = append(checks, sdk.HealthReport{
				Name:   "mcp_servers",
				Kind:   "mcp",
				State:  sdk.HealthHealthy,
				Detail: fmt.Sprintf("%d MCP server(s) declared in workspace config", len(cfg.MCPServers)),
			})
		}
	}

	// 6. Knowledge engine probes (omitted cleanly when knowledge.enabled == false).
	if cfg != nil && cfg.Knowledge.Enabled {
		checks = append(checks, checkKBIndexFreshness(ctx, cfg, st), checkKBHealth(ctx, cfg, st))
	}

	// 7. macOS TCC protected path check on darwin workspaces.
	if home, hErr := os.UserHomeDir(); hErr == nil {
		if tccRep, hasTCC := checkMacOSTCCForOS(runtime.GOOS, home, cfg); hasTCC {
			checks = append(checks, tccRep)
		}
	}

	// 8. Optional read-only Pi/OMP runtime model fallback & telemetry check.
	checks = append(checks, checkModelRuntimeHealth(cfg))

	overall := aggregateState(checks)
	exitCode := ClassifyExitCode(checks, uncertainEffectsCount, deadLetterDeferredCount)
	pluginCount := 0
	if host != nil {
		pluginCount = len(host.List())
	}

	return Summary{
		OK:           overall != sdk.HealthDanger,
		ExitCode:     exitCode,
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

func checkCursorFreshness(ctx context.Context, st Store) sdk.HealthReport {
	cursors, err := st.ListCursors(ctx)
	if err != nil {
		return sdk.HealthReport{
			Name:       "sync_freshness",
			Kind:       "sync",
			State:      sdk.HealthWarning,
			Detail:     fmt.Sprintf("failed reading sync cursors: %v", err),
			ActionHint: "inspect sync_cursors table in the workspace store",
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

func checkBudgetHealth(ctx context.Context, cfg *config.Config, st Store) sdk.HealthReport {
	summary, err := st.MonthlyUsageSummary(ctx, "", cfg.Budget.MonthlyLimitUSD, cfg.Budget.WarnPercent)
	if err != nil {
		return sdk.HealthReport{
			Name:       "budget",
			Kind:       "budget",
			State:      sdk.HealthWarning,
			Detail:     fmt.Sprintf("failed reading monthly usage summary: %v", err),
			ActionHint: "inspect usage_logs table via 'xtwin usage summary'",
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

// ClassifyExitCode maps doctor health checks and reconciliation backlogs to deterministic semantic exit codes:
//   - 3: configuration invalid or storage integrity/corruption danger
//   - 2: operator manual reconciliation required (uncertain Outbox effects > 0 or dead_letter deferred events > 0)
//   - 1: recoverable runtime danger (e.g. MCP server unreachable, channel CLI or executor offline)
//   - 0: all checks healthy or soft informational warnings
func ClassifyExitCode(checks []sdk.HealthReport, uncertainEffectsCount, deadLetterDeferredCount int) int {
	hasRuntimeDanger := false
	for _, c := range checks {
		if c.State != sdk.HealthDanger {
			continue
		}
		if c.Kind == "store" || c.Name == "workspace_config" {
			return ExitCodeConfigOrStore
		}
		hasRuntimeDanger = true
	}
	if uncertainEffectsCount > 0 || deadLetterDeferredCount > 0 {
		return ExitCodeReconcileNeed
	}
	if hasRuntimeDanger {
		return ExitCodeRuntimeIssue
	}
	return ExitCodeHealthy
}

func checkMacOSTCCForOS(goos, homeDir string, cfg *config.Config) (sdk.HealthReport, bool) {
	if cfg == nil {
		return sdk.HealthReport{}, false
	}
	candidates := make([]string, 0, 8)
	candidates = append(candidates, cfg.WorkspaceRoot, cfg.Workspace.DataDir, cfg.Workspace.LogDir, cfg.Workspace.PluginsDir)
	candidates = append(candidates, cfg.CodeRoots()...)
	for _, v := range cfg.Knowledge.Vaults {
		candidates = append(candidates, v.RootPath)
	}
	flagged := service.CheckMacOSTCCPathsForOS(goos, homeDir, candidates...)
	if len(flagged) == 0 {
		return sdk.HealthReport{}, false
	}
	return sdk.HealthReport{
		Name:       "macos_tcc_paths",
		Kind:       "service",
		State:      sdk.HealthWarning,
		Detail:     fmt.Sprintf("%d workspace path(s) inside macOS TCC-protected folders: %s", len(flagged), strings.Join(flagged, ", ")),
		ActionHint: "relocate workspace outside ~/Documents, ~/Desktop, and ~/Downloads (e.g. ~/.xtwin/<name>) or grant Full Disk Access to avoid launchd EX_NOPERM (126)",
	}, true
}

func checkPromptCharBudget(cfg *config.Config, host *pluginhost.Host) sdk.HealthReport {
	maxChars := DefaultMaxSystemPromptChars
	if cfg != nil && cfg.Executor.MaxSystemPromptChars > 0 {
		maxChars = cfg.Executor.MaxSystemPromptChars
	}
	seen := make(map[string]struct{}, 8)
	names := make([]string, 0, 8)
	if cfg != nil {
		for name := range cfg.Agents {
			seen[name] = struct{}{}
			names = append(names, name)
		}
	}
	if host != nil {
		for name := range host.DeclarativeAgents() {
			if _, ok := seen[name]; !ok {
				seen[name] = struct{}{}
				names = append(names, name)
			}
		}
	}
	sort.Strings(names)

	var exceeded []string
	maxObserved := 0
	for _, name := range names {
		var rendered string
		if cfg != nil {
			rendered = cfg.ReadAgentSoul(name)
		}
		if host != nil {
			if addendum := strings.TrimSpace(host.SystemPromptAddendum(name)); addendum != "" {
				if rendered != "" {
					rendered = rendered + "\n\n---\n\n" + addendum
				} else {
					rendered = addendum
				}
			}
		}
		runes := utf8.RuneCountInString(rendered)
		if runes > maxObserved {
			maxObserved = runes
		}
		if runes > maxChars {
			exceeded = append(exceeded, fmt.Sprintf("%s (%d>%d runes)", name, runes, maxChars))
		}
	}
	if len(exceeded) > 0 {
		return sdk.HealthReport{
			Name:       "prompt_budget",
			Kind:       "core",
			State:      sdk.HealthWarning,
			Detail:     fmt.Sprintf("%d agent system prompt(s) exceed budget: %s", len(exceeded), strings.Join(exceeded, ", ")),
			ActionHint: "move bulky runbook tables into plugins/<pack>/references/ and load on demand via skill__read_reference",
		}
	}
	return sdk.HealthReport{
		Name:   "prompt_budget",
		Kind:   "core",
		State:  sdk.HealthHealthy,
		Detail: fmt.Sprintf("all %d agent system prompt(s) within %d-rune budget (max=%d)", len(names), maxChars, maxObserved),
	}
}

const (
	doctorKindOutbox           = "outbox"
	doctorCheckOutboxUncertain = "outbox_uncertain"
	doctorCheckDeferredQueue   = "deferred_queue"
	outboxStallThreshold       = 5 * time.Minute
	outboxUncertainHint        = "inspect via 'xtwin effect list --status uncertain' and resolve with 'xtwin effect reconcile <id> --to succeeded|dropped --evidence \"...\"'"
	defaultDeferredCapacity    = 200
)

func checkOutboxUncertainWithCount(ctx context.Context, st Store) (sdk.HealthReport, int) {
	items, err := st.ListEffects(ctx, store.EffectFilterUncertain, 200)
	if err != nil {
		return sdk.HealthReport{
			Name:       doctorCheckOutboxUncertain,
			Kind:       doctorKindOutbox,
			State:      sdk.HealthWarning,
			Detail:     fmt.Sprintf("failed reading uncertain outbox effects: %s", logger.RedactSecrets(err.Error())),
			ActionHint: outboxUncertainHint,
		}, 0
	}
	if len(items) == 0 {
		return sdk.HealthReport{
			Name:   doctorCheckOutboxUncertain,
			Kind:   doctorKindOutbox,
			State:  sdk.HealthHealthy,
			Detail: "no uncertain outbox effects",
		}, 0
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
		}, len(items)
	}
	return sdk.HealthReport{
		Name:       doctorCheckOutboxUncertain,
		Kind:       doctorKindOutbox,
		State:      sdk.HealthHealthy,
		Detail:     fmt.Sprintf("%d recent uncertain outbox effect(s) (oldest=%s)", len(items), oldestAge.Round(time.Second)),
		ActionHint: outboxUncertainHint,
	}, len(items)
}

func checkDeferredQueueWithDeadLetters(ctx context.Context, cfg *config.Config, st Store) (sdk.HealthReport, int) {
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
		}, 0
	}
	deadLetters, dlErr := st.ListDeadLetterDeferredEvents(ctx, 200)
	if dlErr != nil {
		return sdk.HealthReport{
			Name:       doctorCheckDeferredQueue,
			Kind:       doctorKindOutbox,
			State:      sdk.HealthWarning,
			Detail:     fmt.Sprintf("failed reading dead-letter deferred events: %s", logger.RedactSecrets(dlErr.Error())),
			ActionHint: "inspect deferred_events table for poison-pill payloads",
		}, 0
	}
	if len(items) == 0 && len(deadLetters) == 0 {
		return sdk.HealthReport{
			Name:   doctorCheckDeferredQueue,
			Kind:   doctorKindOutbox,
			State:  sdk.HealthHealthy,
			Detail: fmt.Sprintf("no pending deferred events (capacity=%d)", capacity),
		}, 0
	}
	if len(items) == 0 && len(deadLetters) > 0 {
		return sdk.HealthReport{
			Name:       doctorCheckDeferredQueue,
			Kind:       doctorKindOutbox,
			State:      sdk.HealthWarning,
			Detail:     fmt.Sprintf("%d dead-letter deferred event(s) exhausted max retries (capacity=%d)", len(deadLetters), capacity),
			ActionHint: "inspect via 'xtwin deferred list --status dead_letter' and resolve upstream payload or handler failures",
		}, len(deadLetters)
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
	detail := fmt.Sprintf("%d pending deferred event(s) awaiting replay (capacity=%d, oldest=%s)", len(items), capacity, oldestAge.Round(time.Second))
	if len(deadLetters) > 0 {
		detail = fmt.Sprintf("%s; %d dead-letter event(s)", detail, len(deadLetters))
	}
	return sdk.HealthReport{
		Name:       doctorCheckDeferredQueue,
		Kind:       doctorKindOutbox,
		State:      sdk.HealthWarning,
		Detail:     detail,
		ActionHint: "inspect via 'xtwin deferred list' and replay via 'xtwin deferred replay'",
	}, len(deadLetters)
}

const (
	doctorKindKnowledge         = "knowledge"
	doctorCheckKBIndexFreshness = "kb_index_freshness"
	doctorCheckKBHealth         = "kb_health"
	kbIndexSyncHint             = "run 'xtwin kb sync' to refresh the knowledge index"
	kbLintHint                  = "run 'xtwin kb lint' for per-note remediation hints"
	kbSyncCursorKey             = "job:kb_vault_sync"
	kbSyncStaleThreshold        = 60 * time.Minute
)

func checkKBIndexFreshness(ctx context.Context, cfg *config.Config, st Store) sdk.HealthReport {
	if st == nil {
		return sdk.HealthReport{
			Name:       doctorCheckKBIndexFreshness,
			Kind:       doctorKindKnowledge,
			State:      sdk.HealthWarning,
			Detail:     "workspace store is not initialized",
			ActionHint: kbIndexSyncHint,
		}
	}

	vaults, _, err := knowledge.BuildVaults(
		cfg.Knowledge,
		knowledge.WithGitStore(st),
		knowledge.WithGitDataDir(cfg.Workspace.DataDir),
	)
	if err != nil {
		return sdk.HealthReport{
			Name:       doctorCheckKBIndexFreshness,
			Kind:       doctorKindKnowledge,
			State:      sdk.HealthWarning,
			Detail:     fmt.Sprintf("failed building knowledge vaults: %s", logger.RedactSecrets(err.Error())),
			ActionHint: kbIndexSyncHint,
		}
	}
	if len(vaults) == 0 {
		return sdk.HealthReport{
			Name:       doctorCheckKBIndexFreshness,
			Kind:       doctorKindKnowledge,
			State:      sdk.HealthWarning,
			Detail:     "knowledge.enabled is true but no vaults are configured",
			ActionHint: "configure knowledge.vaults in config.yaml",
		}
	}

	var (
		totalFiles     int
		totalIndexed   int
		pendingChanges int
		hardErrors     []string
		vaultWarnings  []string
		indexedNotes   []store.KBNote
	)

	for _, v := range vaults {
		if v == nil {
			continue
		}
		existingNotes, listErr := st.ListKBNotes(ctx, v.ID())
		if listErr != nil {
			return sdk.HealthReport{
				Name:       doctorCheckKBIndexFreshness,
				Kind:       doctorKindKnowledge,
				State:      sdk.HealthDanger,
				Detail:     fmt.Sprintf("failed reading kb_notes for vault %q: %s", v.ID(), logger.RedactSecrets(listErr.Error())),
				ActionHint: kbIndexSyncHint,
			}
		}
		totalIndexed += len(existingNotes)

		vh := v.Health(ctx)
		if vh.State == sdk.HealthDanger {
			hardErrors = append(hardErrors, fmt.Sprintf("%s: %s", v.ID(), vh.Detail))
			continue
		}
		if vh.State == sdk.HealthWarning || vh.State == sdk.HealthUnknown {
			vaultWarnings = append(vaultWarnings, fmt.Sprintf("%s: %s", v.ID(), vh.Detail))
			pendingChanges += len(existingNotes)
			continue
		}

		files, filesErr := v.ListFiles(ctx)
		if filesErr != nil {
			hardErrors = append(hardErrors, fmt.Sprintf("%s: %s", v.ID(), logger.RedactSecrets(filesErr.Error())))
			continue
		}

		existingMap := make(map[string]store.KBNote, len(existingNotes))
		for _, n := range existingNotes {
			existingMap[n.RelPath] = n
		}
		seen := make(map[string]struct{}, len(files))
		for _, vf := range files {
			if knowledge.IsCatalogIndexPath(vf.RelPath) {
				continue
			}
			totalFiles++
			seen[vf.RelPath] = struct{}{}
			prev, ok := existingMap[vf.RelPath]
			if !ok || prev.FileModTimeNS != vf.ModTimeNS || (vf.ContentSHA256 != "" && prev.ContentSHA256 != vf.ContentSHA256) {
				pendingChanges++
			}
		}
		for relPath := range existingMap {
			if _, ok := seen[relPath]; !ok {
				pendingChanges++
			}
		}
		indexedNotes = append(indexedNotes, existingNotes...)
	}

	if len(hardErrors) > 0 {
		return sdk.HealthReport{
			Name:       doctorCheckKBIndexFreshness,
			Kind:       doctorKindKnowledge,
			State:      sdk.HealthDanger,
			Detail:     strings.Join(hardErrors, "; "),
			ActionHint: kbIndexSyncHint,
		}
	}

	missingEmbeddings := 0
	if cfg.Knowledge.Embedding.Enabled && len(indexedNotes) > 0 {
		model := knowledge.NewEmbedder(cfg.Knowledge.Embedding, st).Model()
		embs, embErr := st.ListKBEmbeddings(ctx, "", model)
		if embErr != nil {
			return sdk.HealthReport{
				Name:       doctorCheckKBIndexFreshness,
				Kind:       doctorKindKnowledge,
				State:      sdk.HealthDanger,
				Detail:     fmt.Sprintf("failed reading kb_embeddings: %s", logger.RedactSecrets(embErr.Error())),
				ActionHint: kbIndexSyncHint,
			}
		}
		embByNote := make(map[string]store.KBEmbedding, len(embs))
		for _, e := range embs {
			if e.Dim > 0 && len(e.VectorBlob) == e.Dim*4 {
				embByNote[e.NoteID] = e
			}
		}
		for _, note := range indexedNotes {
			emb, ok := embByNote[note.ID]
			if !ok || emb.ContentSHA256 != note.ContentSHA256 {
				missingEmbeddings++
			}
		}
	}

	staleCursor := false
	if cfg.Scheduler.Enabled {
		cursors, curErr := st.ListCursors(ctx)
		if curErr != nil {
			return sdk.HealthReport{
				Name:       doctorCheckKBIndexFreshness,
				Kind:       doctorKindKnowledge,
				State:      sdk.HealthWarning,
				Detail:     fmt.Sprintf("failed reading sync_cursors for %s: %s", kbSyncCursorKey, logger.RedactSecrets(curErr.Error())),
				ActionHint: kbIndexSyncHint,
			}
		}
		now := time.Now().UTC()
		for _, c := range cursors {
			if c.Key != kbSyncCursorKey {
				continue
			}
			if ts, parseErr := time.Parse(time.RFC3339Nano, c.UpdatedAt); parseErr == nil {
				if now.Sub(ts) > kbSyncStaleThreshold {
					staleCursor = true
				}
			}
			break
		}
	}

	if len(vaultWarnings) > 0 || pendingChanges > 0 || missingEmbeddings > 0 || staleCursor {
		parts := []string{
			fmt.Sprintf("vaults=%d, files=%d, indexed=%d, pending_changes=%d", len(vaults), totalFiles, totalIndexed, pendingChanges),
		}
		if missingEmbeddings > 0 {
			parts = append(parts, fmt.Sprintf("missing_embeddings=%d", missingEmbeddings))
		}
		if staleCursor {
			parts = append(parts, fmt.Sprintf("%s stale (>60m)", kbSyncCursorKey))
		}
		if len(vaultWarnings) > 0 {
			parts = append(parts, strings.Join(vaultWarnings, "; "))
		}
		return sdk.HealthReport{
			Name:       doctorCheckKBIndexFreshness,
			Kind:       doctorKindKnowledge,
			State:      sdk.HealthWarning,
			Detail:     strings.Join(parts, "; "),
			ActionHint: kbIndexSyncHint,
		}
	}

	return sdk.HealthReport{
		Name:   doctorCheckKBIndexFreshness,
		Kind:   doctorKindKnowledge,
		State:  sdk.HealthHealthy,
		Detail: fmt.Sprintf("all %d vault(s) fresh (%d file(s), %d indexed note(s))", len(vaults), totalFiles, totalIndexed),
	}
}

func checkKBHealth(ctx context.Context, cfg *config.Config, st Store) sdk.HealthReport {
	if st == nil {
		return sdk.HealthReport{
			Name:       doctorCheckKBHealth,
			Kind:       doctorKindKnowledge,
			State:      sdk.HealthWarning,
			Detail:     "workspace store is not initialized",
			ActionHint: kbLintHint,
		}
	}

	vaults, _, err := knowledge.BuildVaults(
		cfg.Knowledge,
		knowledge.WithGitStore(st),
		knowledge.WithGitDataDir(cfg.Workspace.DataDir),
	)
	if err != nil {
		return sdk.HealthReport{
			Name:       doctorCheckKBHealth,
			Kind:       doctorKindKnowledge,
			State:      sdk.HealthWarning,
			Detail:     fmt.Sprintf("failed building knowledge vaults: %s", logger.RedactSecrets(err.Error())),
			ActionHint: kbLintHint,
		}
	}

	healthyVaults := make([]knowledge.VaultProvider, 0, len(vaults))
	var vaultWarnings []string
	for _, v := range vaults {
		if v == nil {
			continue
		}
		vh := v.Health(ctx)
		if vh.State != sdk.HealthHealthy {
			vaultWarnings = append(vaultWarnings, fmt.Sprintf("%s: %s", v.ID(), vh.Detail))
			continue
		}
		healthyVaults = append(healthyVaults, v)
	}

	var report knowledge.LintReport
	if len(healthyVaults) > 0 {
		var lintErr error
		report, lintErr = knowledge.NewLinter(
			st,
			knowledge.WithLintVaults(healthyVaults...),
			knowledge.WithLintCodeRoots(cfg.CodeRoots()...),
		).Run(ctx, "")
		if lintErr != nil {
			return sdk.HealthReport{
				Name:       doctorCheckKBHealth,
				Kind:       doctorKindKnowledge,
				State:      sdk.HealthWarning,
				Detail:     fmt.Sprintf("knowledge linter failed: %s", logger.RedactSecrets(lintErr.Error())),
				ActionHint: kbLintHint,
			}
		}
	}

	pendingDrafts, draftErr := st.ListKBDrafts(ctx, "", store.KBDraftStatusPendingReview, 200)
	detail := fmt.Sprintf(
		"scanned=%d issues=%d (broken_wikilinks=%d, invalid_frontmatter=%d, expired=%d, zombies=%d) pending_drafts=%d",
		report.Scanned,
		report.IssueCount,
		report.Summary.BrokenWikiLinks,
		report.Summary.InvalidFrontmatter,
		report.Summary.ExpiredNotes,
		report.Summary.ZombieNotes,
		len(pendingDrafts),
	)
	if report.Summary.CodeDrift > 0 {
		detail = fmt.Sprintf("%s code_drift=%d", detail, report.Summary.CodeDrift)
	}
	if report.Summary.ReadErrors > 0 {
		detail = fmt.Sprintf("%s read_errors=%d", detail, report.Summary.ReadErrors)
	}
	if len(vaultWarnings) > 0 {
		detail = fmt.Sprintf("%s; %s", detail, strings.Join(vaultWarnings, "; "))
	}
	if draftErr != nil {
		detail = fmt.Sprintf("%s; drafts_err=%s", detail, logger.RedactSecrets(draftErr.Error()))
	}

	if report.IssueCount > 0 || len(vaultWarnings) > 0 || draftErr != nil {
		return sdk.HealthReport{
			Name:       doctorCheckKBHealth,
			Kind:       doctorKindKnowledge,
			State:      sdk.HealthWarning,
			Detail:     detail,
			ActionHint: kbLintHint,
		}
	}

	return sdk.HealthReport{
		Name:   doctorCheckKBHealth,
		Kind:   doctorKindKnowledge,
		State:  sdk.HealthHealthy,
		Detail: detail,
	}
}

const (
	doctorKindModelRuntime        = "model_runtime"
	doctorCheckModelRuntime       = "model_runtime_fallbacks"
	envPiModelsPath               = "XTWIN_PI_MODELS_PATH"
	envOMPConfigPath              = "XTWIN_OMP_CONFIG_PATH"
	envOMPModelsPath              = "XTWIN_OMP_MODELS_PATH"
	envModelTelemetryPath         = "XTWIN_MODEL_TELEMETRY_PATH"
	modelRuntimeMinTelemetryCalls = 10
	modelRuntimeMaxErrorRatePct   = 15.0
	modelRuntimeHint              = "fix broken or cyclic fallbackChains in ~/.omp/agent/config.yml or ~/.pi/agent/models.json and inspect high-error models"
)

type runtimeModelCatalogState struct {
	knownModels    map[string]struct{}
	modelRoles     map[string]string
	fallbackChains map[string][]string
	telemetry      map[string]*modelTelemetryCounters
	sources        []string
	issues         []string
	hasCatalog     bool
}

type modelTelemetryCounters struct {
	calls           int
	errors          int
	explicitRatePct float64
	hasExplicitRate bool
}

type piModelsFile struct {
	Providers map[string]struct {
		Models         []json.RawMessage   `json:"models"`
		FallbackChains map[string][]string `json:"fallbackChains"`
	} `json:"providers"`
	FallbackChains map[string][]string `json:"fallbackChains"`
	Retry          struct {
		FallbackChains map[string][]string `json:"fallbackChains"`
	} `json:"retry"`
	Telemetry json.RawMessage `json:"telemetry"`
}

type ompModelsFile struct {
	Providers map[string]struct {
		Models []yaml.Node `yaml:"models"`
	} `yaml:"providers"`
}

type ompConfigFile struct {
	ModelRoles map[string]string `yaml:"modelRoles"`
	Retry      struct {
		FallbackChains map[string][]string `yaml:"fallbackChains"`
	} `yaml:"retry"`
	FallbackChains map[string][]string `yaml:"fallbackChains"`
	Telemetry      any                 `yaml:"telemetry"`
}

func checkModelRuntimeHealth(cfg *config.Config) sdk.HealthReport {
	piModelsPath, ompConfigPath, ompModelsPath, telemetryPath := resolveRuntimeConfigPaths(cfg)
	piExists := isRegularFile(piModelsPath)
	ompCfgExists := isRegularFile(ompConfigPath)
	ompModelsExists := isRegularFile(ompModelsPath)
	telExists := isRegularFile(telemetryPath)

	if !piExists && !ompCfgExists && !ompModelsExists && !telExists {
		return sdk.HealthReport{
			Name:   doctorCheckModelRuntime,
			Kind:   doctorKindModelRuntime,
			State:  sdk.HealthHealthy,
			Detail: "no pi/omp runtime model config found (skipped)",
		}
	}

	state := &runtimeModelCatalogState{
		knownModels:    make(map[string]struct{}),
		modelRoles:     make(map[string]string),
		fallbackChains: make(map[string][]string),
		telemetry:      make(map[string]*modelTelemetryCounters),
	}

	if piExists {
		state.loadPiModelsJSON(piModelsPath)
	}
	if ompModelsExists {
		state.loadOMPModelsYAML(ompModelsPath)
	}
	if ompCfgExists {
		state.loadOMPConfigYAML(ompConfigPath)
	}
	state.inspectRuntimeTelemetry(piModelsPath, ompConfigPath, telemetryPath)
	state.validateFallbackChains()
	state.evaluateTelemetryRates()

	if len(state.issues) > 0 {
		return sdk.HealthReport{
			Name:       doctorCheckModelRuntime,
			Kind:       doctorKindModelRuntime,
			State:      sdk.HealthWarning,
			Detail:     logger.RedactSecrets(strings.Join(state.issues, "; ")),
			ActionHint: modelRuntimeHint,
		}
	}

	return sdk.HealthReport{
		Name:   doctorCheckModelRuntime,
		Kind:   doctorKindModelRuntime,
		State:  sdk.HealthHealthy,
		Detail: fmt.Sprintf("verified %d runtime model(s) and %d fallback chain(s) across %s", len(state.knownModels), len(state.fallbackChains), strings.Join(state.sources, ", ")),
	}
}

func resolveRuntimeConfigPaths(cfg *config.Config) (piModelsPath, ompConfigPath, ompModelsPath, telemetryPath string) {
	homeDir, _ := os.UserHomeDir()
	var ok bool

	if piModelsPath, ok = lookupRuntimePathOverride(cfg, envPiModelsPath); !ok && homeDir != "" {
		piModelsPath = filepath.Join(homeDir, ".pi", "agent", "models.json")
	}
	if ompConfigPath, ok = lookupRuntimePathOverride(cfg, envOMPConfigPath); !ok && homeDir != "" {
		ompConfigPath = filepath.Join(homeDir, ".omp", "agent", "config.yml")
	}
	if ompModelsPath, ok = lookupRuntimePathOverride(cfg, envOMPModelsPath); !ok {
		switch {
		case ompConfigPath != "":
			ompModelsPath = filepath.Join(filepath.Dir(ompConfigPath), "models.yml")
		case homeDir != "":
			ompModelsPath = filepath.Join(homeDir, ".omp", "agent", "models.yml")
		}
	}
	telemetryPath, _ = lookupRuntimePathOverride(cfg, envModelTelemetryPath)
	return piModelsPath, ompConfigPath, ompModelsPath, telemetryPath
}

func lookupRuntimePathOverride(cfg *config.Config, key string) (string, bool) {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v, true
	}
	if cfg != nil {
		if cfg.Executors.Pi != nil {
			if v := strings.TrimSpace(cfg.Executors.Pi.Env[key]); v != "" {
				return v, true
			}
		}
		if v := strings.TrimSpace(cfg.Executor.Env[key]); v != "" {
			return v, true
		}
	}
	if _, ok := os.LookupEnv(key); ok {
		return "", true
	}
	return "", false
}

func isRegularFile(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func (s *runtimeModelCatalogState) registerModel(provider, rawID string) {
	base, _ := splitModelAndEffort(strings.TrimSpace(rawID))
	if base == "" {
		return
	}
	s.knownModels[base] = struct{}{}
	prov := strings.TrimSpace(provider)
	if prov == "" {
		return
	}
	prefix := prov + "/"
	if strings.HasPrefix(base, prefix) {
		if trimmed := strings.TrimPrefix(base, prefix); trimmed != "" {
			s.knownModels[trimmed] = struct{}{}
		}
	} else {
		s.knownModels[prefix+base] = struct{}{}
	}
}

func (s *runtimeModelCatalogState) mergeFallbackChains(chains map[string][]string) {
	for k, targets := range chains {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		cleaned := make([]string, 0, len(targets))
		for _, t := range targets {
			if trimmed := strings.TrimSpace(t); trimmed != "" {
				cleaned = append(cleaned, trimmed)
			}
		}
		s.fallbackChains[key] = append(s.fallbackChains[key], cleaned...)
	}
}

func (s *runtimeModelCatalogState) loadPiModelsJSON(path string) {
	s.sources = append(s.sources, "pi:models.json")
	raw, err := os.ReadFile(filepath.Clean(path)) // #nosec G304 -- user-configured or standard ~/.pi/agent/models.json path
	if err != nil {
		s.issues = append(s.issues, fmt.Sprintf("failed reading %s: %v", path, err))
		return
	}
	var parsed piModelsFile
	if err := json.Unmarshal(raw, &parsed); err != nil {
		s.issues = append(s.issues, fmt.Sprintf("invalid JSON in %s: %v", path, err))
		return
	}
	if parsed.Providers != nil {
		s.hasCatalog = true
	}
	for prov, pcfg := range parsed.Providers {
		for _, item := range pcfg.Models {
			var strID string
			if err := json.Unmarshal(item, &strID); err == nil {
				s.registerModel(prov, strID)
				continue
			}
			var obj struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(item, &obj); err == nil {
				s.registerModel(prov, obj.ID)
			}
		}
		s.mergeFallbackChains(pcfg.FallbackChains)
	}
	s.mergeFallbackChains(parsed.FallbackChains)
	s.mergeFallbackChains(parsed.Retry.FallbackChains)
	if len(bytes.TrimSpace(parsed.Telemetry)) > 0 {
		s.ingestTelemetryJSON(parsed.Telemetry)
	}
}

func (s *runtimeModelCatalogState) loadOMPModelsYAML(path string) {
	s.sources = append(s.sources, "omp:models.yml")
	raw, err := os.ReadFile(filepath.Clean(path)) // #nosec G304 -- standard ~/.omp/agent/models.yml path
	if err != nil {
		s.issues = append(s.issues, fmt.Sprintf("failed reading %s: %v", path, err))
		return
	}
	var parsed ompModelsFile
	if err := yaml.Unmarshal(raw, &parsed); err != nil {
		s.issues = append(s.issues, fmt.Sprintf("invalid YAML in %s: %v", path, err))
		return
	}
	if parsed.Providers != nil {
		s.hasCatalog = true
	}
	for prov, pcfg := range parsed.Providers {
		for _, node := range pcfg.Models {
			switch node.Kind {
			case yaml.ScalarNode:
				s.registerModel(prov, node.Value)
			case yaml.MappingNode:
				var obj struct {
					ID string `yaml:"id"`
				}
				if decErr := node.Decode(&obj); decErr == nil {
					s.registerModel(prov, obj.ID)
				}
			}
		}
	}
}

func (s *runtimeModelCatalogState) loadOMPConfigYAML(path string) {
	s.sources = append(s.sources, "omp:config.yml")
	raw, err := os.ReadFile(filepath.Clean(path)) // #nosec G304 -- user-configured or standard ~/.omp/agent/config.yml path
	if err != nil {
		s.issues = append(s.issues, fmt.Sprintf("failed reading %s: %v", path, err))
		return
	}
	var parsed ompConfigFile
	if err := yaml.Unmarshal(raw, &parsed); err != nil {
		s.issues = append(s.issues, fmt.Sprintf("invalid YAML in %s: %v", path, err))
		return
	}
	for role, target := range parsed.ModelRoles {
		r := strings.TrimSpace(role)
		t := strings.TrimSpace(target)
		if r != "" && t != "" {
			s.modelRoles[r] = t
		}
	}
	s.mergeFallbackChains(parsed.FallbackChains)
	s.mergeFallbackChains(parsed.Retry.FallbackChains)
	if parsed.Telemetry != nil {
		if rawJSON, mErr := json.Marshal(parsed.Telemetry); mErr == nil {
			s.ingestTelemetryJSON(rawJSON)
		}
	}
}

func (s *runtimeModelCatalogState) validateFallbackChains() {
	if len(s.fallbackChains) == 0 {
		return
	}

	chainKeys := make([]string, 0, len(s.fallbackChains))
	for k := range s.fallbackChains {
		chainKeys = append(chainKeys, k)
	}
	sort.Strings(chainKeys)

	// 1. Validate target references against loaded model catalog when available.
	if s.hasCatalog {
		for _, key := range chainKeys {
			for _, rawTarget := range s.fallbackChains[key] {
				base, _ := splitModelAndEffort(rawTarget)
				if base == "" {
					continue
				}
				if _, ok := s.knownModels[base]; ok {
					continue
				}
				if roleTarget, isRole := s.modelRoles[base]; isRole {
					roleBase, _ := splitModelAndEffort(roleTarget)
					if _, ok := s.knownModels[roleBase]; ok {
						continue
					}
				}
				s.issues = append(s.issues, fmt.Sprintf("broken fallbackChains[%s] target %q not found in runtime model catalog", key, rawTarget))
			}
		}
	}

	// 2. Detect self-loops, role-primary loops, and multi-hop dependency cycles in fallbackChains.
	adj := make(map[string][]string)
	seenSelf := make(map[string]struct{})
	for _, src := range chainKeys {
		srcTrimmed := strings.TrimSpace(src)
		srcBase, srcEffort := splitModelAndEffort(srcTrimmed)
		rolePrimary, isRole := s.modelRoles[srcTrimmed]
		rolePrimaryBase, rolePrimaryEffort := splitModelAndEffort(rolePrimary)

		for _, rawTarget := range s.fallbackChains[src] {
			tgtTrimmed := strings.TrimSpace(rawTarget)
			tgtBase, tgtEffort := splitModelAndEffort(tgtTrimmed)
			if tgtBase == "" {
				continue
			}
			// Self-loop when target matches chain key (identical effort or no effort change).
			if tgtBase == srcBase && tgtEffort == srcEffort {
				sig := srcBase + "->" + tgtBase
				if _, seen := seenSelf[sig]; !seen {
					seenSelf[sig] = struct{}{}
					s.issues = append(s.issues, fmt.Sprintf("cyclic fallbackChains self-reference: %s -> %s", srcTrimmed, tgtTrimmed))
				}
				continue
			}
			// Self-loop when a role's fallback chain points directly back to its own primary model+effort.
			if isRole && rolePrimaryBase != "" && tgtBase == rolePrimaryBase && tgtEffort == rolePrimaryEffort {
				sig := rolePrimaryBase + "->" + tgtBase
				if _, seen := seenSelf[sig]; !seen {
					seenSelf[sig] = struct{}{}
					s.issues = append(s.issues, fmt.Sprintf("cyclic fallbackChains self-reference via role %s: %s -> %s", srcTrimmed, rolePrimary, tgtTrimmed))
				}
				continue
			}
			if srcBase != tgtBase {
				adj[srcBase] = appendUniqueString(adj[srcBase], tgtBase)
			}
		}
	}

	for _, cycle := range detectDirectedCycles(adj) {
		s.issues = append(s.issues, fmt.Sprintf("cyclic fallbackChains dependency: %s", strings.Join(cycle, " -> ")))
	}
}

func appendUniqueString(items []string, val string) []string {
	for _, item := range items {
		if item == val {
			return items
		}
	}
	return append(items, val)
}

func detectDirectedCycles(adj map[string][]string) [][]string {
	nodes := make([]string, 0, len(adj))
	for k := range adj {
		nodes = append(nodes, k)
		sort.Strings(adj[k])
	}
	sort.Strings(nodes)

	const (
		unvisited = 0
		visiting  = 1
		visited   = 2
	)
	color := make(map[string]int, len(nodes))
	stack := make([]string, 0, len(nodes))
	seenCycles := make(map[string]struct{})
	var cycles [][]string

	var dfs func(u string)
	dfs = func(u string) {
		color[u] = visiting
		stack = append(stack, u)
		for _, v := range adj[u] {
			switch color[v] {
			case visiting:
				idx := -1
				for i, n := range stack {
					if n == v {
						idx = i
						break
					}
				}
				if idx >= 0 {
					cyc := make([]string, 0, len(stack)-idx+1)
					cyc = append(cyc, stack[idx:]...)
					cyc = append(cyc, v)
					sig := canonicalCycleSignature(stack[idx:])
					if _, ok := seenCycles[sig]; !ok {
						seenCycles[sig] = struct{}{}
						cycles = append(cycles, cyc)
					}
				}
			case unvisited:
				dfs(v)
			}
		}
		stack = stack[:len(stack)-1]
		color[u] = visited
	}

	for _, n := range nodes {
		if color[n] == unvisited {
			dfs(n)
		}
	}
	return cycles
}

func canonicalCycleSignature(ring []string) string {
	if len(ring) == 0 {
		return ""
	}
	minIdx := 0
	for i := 1; i < len(ring); i++ {
		if ring[i] < ring[minIdx] {
			minIdx = i
		}
	}
	rotated := make([]string, 0, len(ring))
	rotated = append(rotated, ring[minIdx:]...)
	rotated = append(rotated, ring[:minIdx]...)
	return strings.Join(rotated, "->")
}

func splitModelAndEffort(selector string) (base, effort string) {
	s := strings.TrimSpace(selector)
	idx := strings.LastIndex(s, ":")
	if idx < 0 {
		return s, ""
	}
	tail := strings.ToLower(strings.TrimSpace(s[idx+1:]))
	switch tail {
	case "off", "none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra":
		return strings.TrimSpace(s[:idx]), tail
	default:
		return s, ""
	}
}

func (s *runtimeModelCatalogState) inspectRuntimeTelemetry(piModelsPath, ompConfigPath, explicitTelemetryPath string) {
	candidates := make([]string, 0, 7)
	seen := make(map[string]struct{}, 7)
	addCandidate := func(p string) {
		if strings.TrimSpace(p) == "" {
			return
		}
		clean := filepath.Clean(p)
		if _, ok := seen[clean]; ok {
			return
		}
		seen[clean] = struct{}{}
		candidates = append(candidates, clean)
	}

	addCandidate(explicitTelemetryPath)
	for _, basePath := range []string{piModelsPath, ompConfigPath} {
		if strings.TrimSpace(basePath) == "" {
			continue
		}
		dir := filepath.Dir(basePath)
		addCandidate(filepath.Join(dir, "telemetry.jsonl"))
		addCandidate(filepath.Join(dir, "telemetry.json"))
		addCandidate(filepath.Join(dir, "usage.jsonl"))
	}

	for _, p := range candidates {
		if !isRegularFile(p) {
			continue
		}
		s.sources = appendUniqueString(s.sources, "telemetry:"+filepath.Base(p))
		s.loadTelemetryFile(p)
	}
}

func (s *runtimeModelCatalogState) loadTelemetryFile(path string) {
	raw, err := os.ReadFile(filepath.Clean(path)) // #nosec G304 -- explicit or sibling runtime telemetry path
	if err != nil {
		s.issues = append(s.issues, fmt.Sprintf("failed reading telemetry %s: %v", path, err))
		return
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		if s.ingestTelemetryJSON(trimmed) {
			return
		}
	}
	scanner := bufio.NewScanner(bytes.NewReader(trimmed))
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		s.ingestTelemetryRecord([]byte(line))
	}
}

func (s *runtimeModelCatalogState) ingestTelemetryJSON(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false
	}
	if trimmed[0] == '[' {
		var rows []json.RawMessage
		if err := json.Unmarshal(trimmed, &rows); err != nil {
			return false
		}
		for _, r := range rows {
			s.ingestTelemetryRecord(r)
		}
		return true
	}
	if trimmed[0] != '{' {
		return false
	}

	var obj struct {
		Models     map[string]telemetrySummaryItem `json:"models"`
		ByModel    map[string]telemetrySummaryItem `json:"by_model"`
		Providers  map[string]telemetrySummaryItem `json:"providers"`
		ByProvider map[string]telemetrySummaryItem `json:"by_provider"`
	}
	if err := json.Unmarshal(trimmed, &obj); err == nil {
		matched := false
		for _, m := range []map[string]telemetrySummaryItem{obj.Models, obj.ByModel, obj.Providers, obj.ByProvider} {
			if len(m) == 0 {
				continue
			}
			matched = true
			for k, item := range m {
				s.addTelemetrySummary(k, item)
			}
		}
		if matched {
			return true
		}
	}
	return s.ingestTelemetryRecord(trimmed)
}

type telemetrySummaryItem struct {
	Calls        int     `json:"calls"`
	Errors       int     `json:"errors"`
	ErrorRatePct float64 `json:"error_rate_pct"`
	ErrorRate    float64 `json:"error_rate"`
}

func (s *runtimeModelCatalogState) addTelemetrySummary(key string, item telemetrySummaryItem) {
	name := strings.TrimSpace(key)
	if name == "" {
		return
	}
	c := s.ensureTelemetryCounter(name)
	c.calls += item.Calls
	c.errors += item.Errors
	switch {
	case item.ErrorRatePct > 0:
		c.explicitRatePct = item.ErrorRatePct
		c.hasExplicitRate = true
	case item.ErrorRate > 0:
		rate := item.ErrorRate
		if rate <= 1.0 {
			rate *= 100.0
		}
		c.explicitRatePct = rate
		c.hasExplicitRate = true
	}
}

func (s *runtimeModelCatalogState) ingestTelemetryRecord(raw []byte) bool {
	var rec struct {
		Model    string `json:"model"`
		Req      string `json:"req"`
		Provider string `json:"provider"`
		Status   *int   `json:"status"`
		OK       *bool  `json:"ok"`
		Error    any    `json:"error"`
		Err      string `json:"err"`
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		return false
	}
	key := strings.TrimSpace(rec.Model)
	if key == "" {
		key = strings.TrimSpace(rec.Req)
	}
	if key == "" {
		key = strings.TrimSpace(rec.Provider)
	}
	if key == "" {
		return false
	}

	isErr := false
	if rec.Status != nil && *rec.Status >= 400 && *rec.Status != 499 {
		isErr = true
	}
	if rec.OK != nil && !*rec.OK {
		isErr = true
	}
	if strings.TrimSpace(rec.Err) != "" {
		isErr = true
	}
	switch v := rec.Error.(type) {
	case string:
		if strings.TrimSpace(v) != "" {
			isErr = true
		}
	case bool:
		if v {
			isErr = true
		}
	}

	c := s.ensureTelemetryCounter(key)
	c.calls++
	if isErr {
		c.errors++
	}
	return true
}

func (s *runtimeModelCatalogState) ensureTelemetryCounter(key string) *modelTelemetryCounters {
	c, ok := s.telemetry[key]
	if !ok {
		c = &modelTelemetryCounters{}
		s.telemetry[key] = c
	}
	return c
}

func (s *runtimeModelCatalogState) evaluateTelemetryRates() {
	if len(s.telemetry) == 0 {
		return
	}
	keys := make([]string, 0, len(s.telemetry))
	for k := range s.telemetry {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, key := range keys {
		c := s.telemetry[key]
		if c.calls > 0 {
			if c.calls < modelRuntimeMinTelemetryCalls {
				continue
			}
			errPct := (float64(c.errors) / float64(c.calls)) * 100.0
			if errPct >= modelRuntimeMaxErrorRatePct {
				s.issues = append(s.issues, fmt.Sprintf("abnormal error rate for %q: %d/%d (%.1f%% >= %.1f%%)", key, c.errors, c.calls, errPct, modelRuntimeMaxErrorRatePct))
			}
			continue
		}
		if c.hasExplicitRate && c.explicitRatePct >= modelRuntimeMaxErrorRatePct {
			s.issues = append(s.issues, fmt.Sprintf("abnormal error rate for %q: %.1f%% >= %.1f%%", key, c.explicitRatePct, modelRuntimeMaxErrorRatePct))
		}
	}
}
