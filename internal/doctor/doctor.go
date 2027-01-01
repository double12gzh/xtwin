// Package doctor aggregates actionable workspace, store, executor, plugin, MCP, and sync-freshness health checks.
package doctor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/double12gzh/xtwin/internal/capabilities"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/orchsync"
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
	doctorProgressTotalSteps    = 8
)

// RunOptions customizes optional execution hooks for doctor diagnostics.
type RunOptions struct {
	OnProgress func(done, total int, stage string)
}

// Summary is the full JSON health diagnosis returned by `xtwin doctor`.
type Summary struct {
	OK                   bool                                `json:"ok"`
	ExitCode             int                                 `json:"exit_code"`
	OverallState         sdk.HealthState                     `json:"overall_state"`
	Workspace            string                              `json:"workspace"`
	Preset               string                              `json:"preset"`
	ExecutorType         string                              `json:"executor_type"`
	ExecutorCapabilities map[string]sdk.ExecutorCapabilities `json:"executor_capabilities,omitempty"`
	ChannelCapabilities  map[string]sdk.ChannelCapabilities  `json:"channel_capabilities,omitempty"`
	Capabilities         *capabilities.Report                `json:"capabilities,omitempty"`
	GateMode             string                              `json:"gate_mode"`
	Paused               bool                                `json:"paused"`
	Checks               []sdk.HealthReport                  `json:"checks"`
	PluginCount          int                                 `json:"plugin_count"`
	MCPCount             int                                 `json:"mcp_count"`
	CheckedAt            string                              `json:"checked_at"`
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
	return RunWithOptions(ctx, cfg, st, host, tools, RunOptions{})
}

// RunWithOptions evaluates all workspace components with optional progress callbacks and parallelized external probes.
func RunWithOptions(ctx context.Context, cfg *config.Config, st Store, host *pluginhost.Host, tools sdk.ToolProvider, opts RunOptions) Summary {
	if store.IsNil(st) {
		st = nil
	}
	reportProgress := func(done int, stage string) {
		if opts.OnProgress != nil {
			opts.OnProgress(done, doctorProgressTotalSteps, stage)
		}
	}

	checks := make([]sdk.HealthReport, 0, 12)
	reportProgress(0, "checking workspace config & agent personas")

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
	reportProgress(1, "checking store, gate & queues")

	// 3. Primary store & gate check.
	gateMode := cfg.Gate.Mode
	paused := cfg.Gate.Paused
	storeExecType := ""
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
			storeExecType = gs.ExecutorType
			checks = append(checks, sdk.HealthReport{
				Name:   storeCheckName,
				Kind:   "store",
				State:  sdk.HealthHealthy,
				Detail: fmt.Sprintf("%s (gate=%s, paused=%v)", st.BackendInfo(), gs.Mode, gs.Paused),
			})
			if driftRep, hasDrift := checkGateStateDrift(cfg, gs); hasDrift {
				checks = append(checks, driftRep)
			}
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
	reportProgress(2, "probing executors, plugins, remote nodes & capabilities")

	// 4 & 5. Run external probes (executors, non-executor plugins, MCP/remote-node tools, capabilities) concurrently.
	var (
		execCaps    map[string]sdk.ExecutorCapabilities
		channelCaps map[string]sdk.ChannelCapabilities
		execChecks  []sdk.HealthReport
		plugChecks  []sdk.HealthReport
		toolChecks  []sdk.HealthReport
		capReport   *capabilities.Report
	)

	probeTasks := []struct {
		label string
		done  bool
	}{
		{label: "executors"},
		{label: "plugins & channels"},
		{label: "remote nodes & MCP"},
		{label: "capabilities"},
	}
	var (
		progMu    sync.Mutex
		completed = 2
	)
	finishTask := func(idx int) {
		progMu.Lock()
		defer progMu.Unlock()
		probeTasks[idx].done = true
		completed++
		doneCount := completed
		remaining := make([]string, 0, len(probeTasks))
		for _, pt := range probeTasks {
			if !pt.done {
				remaining = append(remaining, pt.label)
			}
		}

		stage := "checking knowledge vaults & runtime models"
		if len(remaining) > 0 {
			stage = "waiting on " + strings.Join(remaining, ", ")
		}
		reportProgress(doneCount, stage)
	}

	var probeWG sync.WaitGroup
	probeWG.Add(4)

	go func() {
		defer probeWG.Done()
		defer finishTask(0)
		if host == nil {
			return
		}
		execChecks, execCaps = probeActiveExecutors(ctx, cfg, host, storeExecType)
	}()

	go func() {
		defer probeWG.Done()
		defer finishTask(1)
		if host == nil {
			return
		}
		plugChecks, channelCaps = probeNonExecutorPlugins(ctx, host)
	}()

	go func() {
		defer probeWG.Done()
		defer finishTask(2)
		if cfg == nil || (len(cfg.MCPServers) == 0 && len(cfg.RemoteNodes) == 0) {
			return
		}
		toolChecks = probeConfiguredTools(ctx, cfg, tools)
	}()

	go func() {
		defer probeWG.Done()
		defer finishTask(3)
		if cfg == nil {
			return
		}
		rep := capabilities.Probe(ctx, cfg, capabilities.ProbeOptions{
			LookupEnv: workspaceEnvLookupForDoctor(cfg.WorkspaceRoot),
		})
		capReport = &rep
	}()

	probeWG.Wait()

	checks = append(checks, execChecks...)
	checks = append(checks, plugChecks...)
	checks = append(checks, toolChecks...)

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

	// 9. Unresolved ${ENV_VAR} placeholders or empty expanded match_threads entries.
	if envRep, hasEnvWarn := checkUnresolvedEnvPlaceholders(cfg); hasEnvWarn {
		checks = append(checks, envRep)
	}

	// 10. DingTalk owner_dm_thread_id group-cid mismatch check.
	if cfg != nil && cfg.Channels.DingTalk != nil && cfg.Channels.DingTalk.Enabled && config.IsInvalidDingTalkDMTarget(cfg.Gate.OwnerDMThreadID) {
		checks = append(checks, sdk.HealthReport{
			Name:       "dingtalk_owner_dm",
			Kind:       "channel",
			State:      sdk.HealthWarning,
			Detail:     fmt.Sprintf("gate.owner_dm_thread_id (%q) appears to be a group cid instead of a direct openDingTalkId", strings.TrimSpace(cfg.Gate.OwnerDMThreadID)),
			ActionHint: "set gate.owner_dm_thread_id to dm:<openDingTalkId> (from 'dws auth status' or 'dws contact')",
		})
	}

	// 11. Declarative orchestrator sync manifest offline preflight check.
	if syncRep, hasSync := checkOrchestratorSync(cfg, host); hasSync {
		checks = append(checks, syncRep)
	}
	reportProgress(7, "finalizing diagnostics")

	overall := aggregateState(checks)
	exitCode := ClassifyExitCode(checks, uncertainEffectsCount, deadLetterDeferredCount)
	pluginCount := 0
	if host != nil {
		pluginCount = len(host.List())
	}

	summary := Summary{
		OK:                   overall != sdk.HealthDanger,
		ExitCode:             exitCode,
		OverallState:         overall,
		Workspace:            cfg.Workspace.Name,
		Preset:               cfg.Preset,
		ExecutorType:         cfg.Executor.Type,
		ExecutorCapabilities: execCaps,
		ChannelCapabilities:  channelCaps,
		Capabilities:         capReport,
		GateMode:             gateMode,
		Paused:               paused,
		Checks:               checks,
		PluginCount:          pluginCount,
		MCPCount:             len(cfg.MCPServers),
		CheckedAt:            time.Now().UTC().Format(time.RFC3339),
	}
	reportProgress(8, "done")
	return summary
}

func probeActiveExecutors(
	ctx context.Context,
	cfg *config.Config,
	host *pluginhost.Host,
	storeExecType string,
) ([]sdk.HealthReport, map[string]sdk.ExecutorCapabilities) {
	checkedExecutors := make(map[string]struct{}, len(cfg.Agents)+2)
	executorNames := make([]string, 0, len(cfg.Agents)+2)
	if defExec := strings.ToLower(strings.TrimSpace(cfg.Executor.Type)); defExec != "" {
		checkedExecutors[defExec] = struct{}{}
		executorNames = append(executorNames, defExec)
	}
	var extraExecs []string
	if storeExec := strings.ToLower(strings.TrimSpace(storeExecType)); storeExec != "" {
		if _, seen := checkedExecutors[storeExec]; !seen {
			checkedExecutors[storeExec] = struct{}{}
			extraExecs = append(extraExecs, storeExec)
		}
	}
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
	if len(executorNames) == 0 {
		return nil, nil
	}

	checks := make([]sdk.HealthReport, len(executorNames))
	capSlots := make([]*sdk.ExecutorCapabilities, len(executorNames))
	var wg sync.WaitGroup
	for i, execName := range executorNames {
		if ex, ok := host.ResolveExecutor(execName); ok {
			wg.Add(1)
			go func(idx int, executor sdk.Executor) {
				defer wg.Done()
				caps := sdk.ResolveExecutorCapabilities(executor)
				capSlots[idx] = &caps
				rep := executor.Health(ctx)
				rep.Detail = appendCapabilitiesDetail(rep.Detail, caps.EnabledNames())
				checks[idx] = rep
			}(i, ex)
		} else {
			checks[i] = sdk.HealthReport{
				Name:       "executor:" + execName,
				Kind:       "executor",
				State:      sdk.HealthDanger,
				Detail:     fmt.Sprintf("configured executor %q is not registered", execName),
				ActionHint: "set executor.type / agents.<name>.executor to a registered executor or install the matching plugin",
			}
		}
	}
	wg.Wait()

	execCaps := make(map[string]sdk.ExecutorCapabilities, len(executorNames))
	for i, execName := range executorNames {
		if capSlots[i] != nil {
			execCaps[execName] = *capSlots[i]
		}
	}
	return checks, execCaps
}

func probeNonExecutorPlugins(ctx context.Context, host *pluginhost.Host) ([]sdk.HealthReport, map[string]sdk.ChannelCapabilities) {
	var channelCaps map[string]sdk.ChannelCapabilities
	if channels := host.Channels(); len(channels) > 0 {
		channelCaps = make(map[string]sdk.ChannelCapabilities, len(channels))
		for _, ch := range channels {
			if ch == nil {
				continue
			}
			if key := strings.ToLower(strings.TrimSpace(ch.Name())); key != "" {
				channelCaps[key] = sdk.ResolveChannelCapabilities(ch)
			}
		}
	}
	reports := host.HealthReportsExcludingKind(ctx, sdk.PluginKindExecutor)
	for i := range reports {
		if reports[i].Kind == string(sdk.PluginKindChannel) {
			if caps, ok := channelCaps[strings.ToLower(strings.TrimSpace(reports[i].Name))]; ok {
				reports[i].Detail = appendCapabilitiesDetail(reports[i].Detail, caps.EnabledNames())
			}
		}
	}
	return reports, channelCaps
}

func probeConfiguredTools(ctx context.Context, cfg *config.Config, tools sdk.ToolProvider) []sdk.HealthReport {
	if tools == nil {
		if len(cfg.MCPServers) > 0 {
			return []sdk.HealthReport{{
				Name:   "mcp_servers",
				Kind:   "mcp",
				State:  sdk.HealthHealthy,
				Detail: fmt.Sprintf("%d MCP server(s) declared in workspace config", len(cfg.MCPServers)),
			}}
		}
		return nil
	}
	raw := tools.Health(ctx)
	checks := make([]sdk.HealthReport, 0, len(raw))
	for _, rep := range raw {
		if rep.Kind == doctorKindKnowledge && cfg != nil && cfg.Knowledge.Enabled {
			continue // Knowledge vaults are comprehensively probed in section 6 below.
		}
		if strings.TrimSpace(rep.Name) == "" {
			continue
		}
		checks = append(checks, rep)
	}
	return checks
}

func appendCapabilitiesDetail(detail string, enabled []string) string {
	capLabel := "none"
	if len(enabled) > 0 {
		capLabel = strings.Join(enabled, ",")
	}
	trimmed := strings.TrimSpace(detail)
	if trimmed == "" {
		return fmt.Sprintf("[capabilities: %s]", capLabel)
	}
	return fmt.Sprintf("%s [capabilities: %s]", trimmed, capLabel)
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
	return checkMacOSTCCWithProbe(goos, homeDir, cfg, probeDirReadable)
}

func checkMacOSTCCWithProbe(
	goos, homeDir string,
	cfg *config.Config,
	probeDir func(string) error,
) (sdk.HealthReport, bool) {
	if cfg == nil {
		return sdk.HealthReport{}, false
	}
	runtimeCandidates := make([]string, 0, 4+len(cfg.Knowledge.Vaults))
	runtimeCandidates = append(runtimeCandidates, cfg.WorkspaceRoot, cfg.Workspace.DataDir, cfg.Workspace.LogDir, cfg.Workspace.PluginsDir)
	for _, v := range cfg.Knowledge.Vaults {
		runtimeCandidates = append(runtimeCandidates, v.RootPath)
	}
	flagged := service.CheckMacOSTCCPathsForOS(goos, homeDir, runtimeCandidates...)
	seen := make(map[string]struct{}, len(flagged))
	for _, p := range flagged {
		seen[p] = struct{}{}
	}

	if probeDir != nil {
		for _, p := range service.CheckMacOSTCCPathsForOS(goos, homeDir, cfg.CodeRoots()...) {
			if _, dup := seen[p]; dup {
				continue
			}
			if err := probeDir(p); err != nil && (errors.Is(err, fs.ErrPermission) || os.IsPermission(err)) {
				seen[p] = struct{}{}
				flagged = append(flagged, p)
			}
		}
	}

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

func probeDirReadable(dir string) error {
	f, err := os.Open(dir) // #nosec G304 -- configured local workspace code root
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Readdirnames(1); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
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

var unresolvedEnvPlaceholderRe = regexp.MustCompile(`\$\{[A-Za-z_][A-Za-z0-9_]*\}`)

func checkGateStateDrift(cfg *config.Config, gs store.GateState) (sdk.HealthReport, bool) {
	if cfg == nil {
		return sdk.HealthReport{}, false
	}
	var (
		diffs []string
		hints []string
	)
	cfgExec := strings.TrimSpace(cfg.Executor.Type)
	storeExec := strings.TrimSpace(gs.ExecutorType)
	if cfgExec != "" && storeExec != "" && !strings.EqualFold(cfgExec, storeExec) {
		diffs = append(diffs, fmt.Sprintf("executor_type mismatch (config=%q, store=%q)", cfgExec, storeExec))
		hints = append(hints, fmt.Sprintf("xtwin gate executor %s", cfgExec))
	}
	cfgMode := strings.TrimSpace(cfg.Gate.Mode)
	storeMode := strings.TrimSpace(gs.Mode)
	if strings.EqualFold(strings.TrimSpace(gs.UpdatedBy), "init") &&
		cfgMode != "" && storeMode != "" && !strings.EqualFold(cfgMode, storeMode) {
		diffs = append(diffs, fmt.Sprintf("gate_mode mismatch with initial store state (config=%q, store=%q, updated_by=init)", cfgMode, storeMode))
		hints = append(hints, fmt.Sprintf("xtwin gate mode %s", cfgMode))
	}
	if len(diffs) == 0 {
		return sdk.HealthReport{}, false
	}
	return sdk.HealthReport{
		Name:       "gate_state_drift",
		Kind:       "store",
		State:      sdk.HealthWarning,
		Detail:     strings.Join(diffs, "; "),
		ActionHint: fmt.Sprintf("align persisted gate_state with config.yaml via: %s", strings.Join(hints, " && ")),
	}, true
}

func checkUnresolvedEnvPlaceholders(cfg *config.Config) (sdk.HealthReport, bool) {
	if cfg == nil {
		return sdk.HealthReport{}, false
	}
	var findings []string
	inspectField := func(field, raw string) {
		matches := unresolvedEnvPlaceholderRe.FindAllString(raw, -1)
		if len(matches) == 0 {
			return
		}
		findings = append(findings, fmt.Sprintf("%s (%s)", field, strings.Join(matches, ",")))
	}

	inspectField("gate.owner_dm_thread_id", cfg.Gate.OwnerDMThreadID)
	inspectField("knowledge.embedding.base_url", cfg.Knowledge.Embedding.BaseURL)
	if cfg.Channels.DingTalk != nil {
		inspectField("channels.dingtalk.profile", cfg.Channels.DingTalk.Profile)
		inspectField("channels.dingtalk.default_chat_id", cfg.Channels.DingTalk.DefaultChatID)
		inspectField("channels.dingtalk.target_chat_id", cfg.Channels.DingTalk.TargetChatID)
	}
	if cfg.Channels.Feishu != nil {
		inspectField("channels.feishu.default_chat_id", cfg.Channels.Feishu.DefaultChatID)
	}

	nodeNames := make([]string, 0, len(cfg.RemoteNodes))
	for name := range cfg.RemoteNodes {
		nodeNames = append(nodeNames, name)
	}
	sort.Strings(nodeNames)
	for _, name := range nodeNames {
		inspectField("remote_nodes."+name+".host", cfg.RemoteNodes[name].Host)
	}

	agentNames := make([]string, 0, len(cfg.Agents))
	for name := range cfg.Agents {
		agentNames = append(agentNames, name)
	}
	sort.Strings(agentNames)
	for _, name := range agentNames {
		for idx, th := range cfg.Agents[name].MatchThreads {
			if strings.TrimSpace(th) == "" {
				findings = append(findings, fmt.Sprintf("agents.%s.match_threads[%d] (empty)", name, idx))
			} else {
				inspectField(fmt.Sprintf("agents.%s.match_threads[%d]", name, idx), th)
			}
		}
	}

	if len(findings) == 0 {
		return sdk.HealthReport{}, false
	}
	return sdk.HealthReport{
		Name:       "unresolved_env_vars",
		Kind:       "core",
		State:      sdk.HealthWarning,
		Detail:     fmt.Sprintf("%d config field(s) have unresolved env placeholders or empty entries: %s", len(findings), strings.Join(findings, "; ")),
		ActionHint: "define missing variables in .env (or shell environment) and remove empty match_threads entries",
	}, true
}

func workspaceEnvLookupForDoctor(wsRoot string) func(string) (string, bool) {
	if strings.TrimSpace(wsRoot) == "" {
		return os.LookupEnv
	}
	dotEnv := make(map[string]string)
	if raw, err := os.ReadFile(filepath.Join(wsRoot, ".env")); err == nil { // #nosec G304 -- workspace-scoped .env file
		for _, line := range strings.Split(string(raw), "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			k, v, ok := strings.Cut(trimmed, "=")
			if !ok {
				continue
			}
			k = strings.TrimSpace(k)
			v = strings.TrimSpace(v)
			if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
				v = v[1 : len(v)-1]
			}
			if k != "" {
				dotEnv[k] = v
			}
		}
	}
	return func(key string) (string, bool) {
		if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
			return v, true
		}
		if v, ok := dotEnv[key]; ok && strings.TrimSpace(v) != "" {
			return v, true
		}
		return "", false
	}
}

func checkOrchestratorSync(cfg *config.Config, host *pluginhost.Host) (sdk.HealthReport, bool) {
	if cfg == nil || strings.TrimSpace(cfg.WorkspaceRoot) == "" {
		return sdk.HealthReport{}, false
	}
	manifestPath := filepath.Join(cfg.WorkspaceRoot, filepath.FromSlash(orchsync.DefaultManifestRel))
	fi, err := os.Lstat(manifestPath)
	if err != nil {
		if os.IsNotExist(err) {
			return sdk.HealthReport{}, false
		}
		return sdk.HealthReport{
			Name:       "orchestrator_sync",
			Kind:       "sync",
			State:      sdk.HealthWarning,
			Detail:     fmt.Sprintf("failed inspecting %s: %s", orchsync.DefaultManifestRel, logger.RedactSecrets(err.Error())),
			ActionHint: "verify sync/orchestrator-sync.yaml permissions and rerun 'xtwin sync verify-drift'",
		}, true
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return sdk.HealthReport{
			Name:       "orchestrator_sync",
			Kind:       "sync",
			State:      sdk.HealthWarning,
			Detail:     fmt.Sprintf("%s must be a regular non-symlink file", orchsync.DefaultManifestRel),
			ActionHint: "replace symlinked manifest with a regular file",
		}, true
	}
	bundle, err := orchsync.Load(cfg.WorkspaceRoot, orchsync.DefaultManifestRel)
	if err != nil {
		return sdk.HealthReport{
			Name:       "orchestrator_sync",
			Kind:       "sync",
			State:      sdk.HealthWarning,
			Detail:     fmt.Sprintf("failed loading %s: %s", orchsync.DefaultManifestRel, logger.RedactSecrets(err.Error())),
			ActionHint: "fix sync/orchestrator-sync.yaml and validate via 'xtwin sync verify-drift'",
		}, true
	}
	localDrifts := bundle.LocalDrifts()
	targetPlugin := bundle.TargetPlugin()
	if len(localDrifts) > 0 {
		return sdk.HealthReport{
			Name:       "orchestrator_sync",
			Kind:       "sync",
			State:      sdk.HealthWarning,
			Detail:     fmt.Sprintf("%s has %d local SSOT drift(s) (target_plugin=%s)", orchsync.DefaultManifestRel, len(localDrifts), targetPlugin),
			ActionHint: "inspect local manifest issues via 'xtwin sync verify-drift' before applying",
		}, true
	}
	targetReady := false
	if host != nil && targetPlugin != "" {
		if ex, ok := host.ResolveExecutor(targetPlugin); ok {
			_, targetReady = ex.(sdk.SyncTarget)
		}
	}
	if targetReady {
		return sdk.HealthReport{
			Name:       "orchestrator_sync",
			Kind:       "sync",
			State:      sdk.HealthHealthy,
			Detail:     fmt.Sprintf("manifest valid (target=%s, agents=%d, skills=%d, squads=%d); live remote drift is not probed by doctor", targetPlugin, len(bundle.Plan.Agents), len(bundle.Plan.Skills), len(bundle.Plan.Squads)),
			ActionHint: "run 'xtwin sync verify-drift --live' (and 'xtwin sync apply --apply' after review) to reconcile remote orchestrator state",
		}, true
	}
	return sdk.HealthReport{
		Name:       "orchestrator_sync",
		Kind:       "sync",
		State:      sdk.HealthHealthy,
		Detail:     fmt.Sprintf("manifest valid (target=%s, agents=%d, skills=%d); target plugin is not currently enabled", targetPlugin, len(bundle.Plan.Agents), len(bundle.Plan.Skills)),
		ActionHint: fmt.Sprintf("enable executors.%s.enabled to reconcile via 'xtwin sync verify-drift --live'", targetPlugin),
	}, true
}
