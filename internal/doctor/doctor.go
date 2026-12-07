// Package doctor aggregates actionable workspace, store, executor, plugin, MCP, and sync-freshness health checks.
package doctor

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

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
