package capabilities

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"sort"
	"strings"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/logger"
)

// ProbeOptions injects host inspection functions for deterministic, race-free probing and testing.
type ProbeOptions struct {
	LookPath  func(file string) (string, error)
	LookupEnv func(key string) (string, bool)
	Stat      func(path string) (os.FileInfo, error)
}

type probeEnv struct {
	lookPath  func(file string) (string, error)
	lookupEnv func(key string) (string, bool)
	stat      func(path string) (os.FileInfo, error)
}

func newProbeEnv(opts ProbeOptions) probeEnv {
	lp := opts.LookPath
	if lp == nil {
		lp = exec.LookPath
	}
	le := opts.LookupEnv
	if le == nil {
		le = os.LookupEnv
	}
	st := opts.Stat
	if st == nil {
		st = os.Stat
	}
	return probeEnv{
		lookPath:  lp,
		lookupEnv: le,
		stat:      st,
	}
}

func (p probeEnv) hasCLI(bin string) (bool, string) {
	name := strings.TrimSpace(bin)
	if name == "" {
		return false, ""
	}
	resolved, err := p.lookPath(name)
	if err != nil {
		return false, logger.RedactSecrets(err.Error())
	}
	return strings.TrimSpace(resolved) != "", ""
}

// hasEnv inspects only presence of an environment variable and never retains or returns its value.
func (p probeEnv) hasEnv(key string) bool {
	name := strings.TrimSpace(key)
	if name == "" {
		return false
	}
	val, ok := p.lookupEnv(name)
	return ok && strings.TrimSpace(val) != ""
}

// Probe evaluates every capability in the unified catalog against the host environment and
// optional workspace configuration (cfg may be nil for pre-init Day-0 host discovery).
// Secret values are never stored or returned in Report.
func Probe(ctx context.Context, cfg *config.Config, opts ProbeOptions) Report {
	env := newProbeEnv(opts)

	report := Report{
		Capabilities: make([]Status, 0, len(catalogSpecs)),
		ByGroup:      make(map[Group][]Status, len(AllGroups())),
	}
	if cfg != nil {
		report.Workspace = strings.TrimSpace(cfg.Workspace.Name)
	}
	for _, g := range AllGroups() {
		report.ByGroup[g] = []Status{}
	}

	for _, spec := range catalogSpecs {
		st := probeSpec(ctx, cfg, spec, env)
		report.Capabilities = append(report.Capabilities, st)
		report.ByGroup[st.Group] = append(report.ByGroup[st.Group], st)
		accumulateSummary(&report.Summary, st)
	}

	return report
}

func accumulateSummary(sum *Summary, st Status) {
	sum.Total++
	switch st.State {
	case StateEnabled:
		sum.Enabled++
		if st.Healthy {
			sum.EnabledHealthy++
		} else {
			sum.EnabledUnhealthy++
		}
	case StateReady:
		sum.Ready++
	case StateMissingPrereq:
		sum.MissingPrereq++
	case StateExplicitlyDisabled:
		sum.ExplicitlyDisabled++
	}
}

func probeSpec(ctx context.Context, cfg *config.Config, spec Spec, env probeEnv) Status {
	status := Status{
		ID:             spec.ID,
		Group:          spec.Group,
		Name:           spec.Name,
		ValueSummary:   spec.ValueSummary,
		InstallHint:    spec.InstallHint,
		ConfigPathHint: spec.ConfigPathHint,
		HotReloadable:  spec.HotReloadable,
	}

	enabled := isCapabilityEnabled(cfg, spec.ID)
	dismissed := cfg != nil && cfg.Capabilities.IsDismissed(spec.ID)

	if ctx != nil && ctx.Err() != nil {
		status.HealthDetail = logger.RedactSecrets(ctx.Err().Error())
		switch {
		case enabled:
			status.State = StateEnabled
			status.Healthy = false
		case dismissed:
			status.State = StateExplicitlyDisabled
		default:
			status.State = StateMissingPrereq
		}
		return status
	}

	eval := evaluatePrereqs(cfg, spec, enabled, env)
	status.DetectedCLIs = eval.detectedCLIs
	status.EnvPresent = eval.envPresent
	status.MissingCLIs = eval.missingCLIs
	status.MissingEnvVars = eval.missingEnvVars

	if enabled {
		status.State = StateEnabled
		status.Healthy = eval.healthy
		status.HealthDetail = logger.RedactSecrets(eval.healthDetail)
		return status
	}

	if dismissed {
		status.State = StateExplicitlyDisabled
		return status
	}

	if len(eval.missingCLIs) > 0 || len(eval.missingEnvVars) > 0 {
		status.State = StateMissingPrereq
		return status
	}

	status.State = StateReady
	return status
}

type prereqEval struct {
	detectedCLIs   map[string]bool
	envPresent     map[string]bool
	missingCLIs    []string
	missingEnvVars []string
	healthy        bool
	healthDetail   string
}

func evaluatePrereqs(cfg *config.Config, spec Spec, enabled bool, env probeEnv) prereqEval {
	switch spec.ID {
	case IDExecutorOpenAI:
		return evalExecutorOpenAI(cfg, enabled, env)
	case IDExecutorACP:
		return evalExecutorACP(cfg, spec, enabled, env)
	case IDExecutorPi:
		return evalExecutorPi(cfg, spec, enabled, env)
	case IDExecutorMultica:
		return evalSingleCLICapability(resolveMulticaBin(cfg), enabled, env, "multica executor")
	case IDExecutorOrca:
		return evalSingleCLICapability(resolveOrcaBin(cfg), enabled, env, "orca executor")
	case IDExecutorCLI:
		return evalExecutorCLI(cfg, enabled, env)
	case IDChannelWeb:
		return evalChannelWeb(cfg, enabled, env)
	case IDChannelTelegram:
		return evalChannelTelegram(cfg, enabled, env)
	case IDChannelFeishu:
		return evalSingleCLICapability(resolveFeishuBin(cfg), enabled, env, "feishu channel")
	case IDChannelDingTalk:
		return evalSingleCLICapability(resolveDingTalkBin(cfg), enabled, env, "dingtalk channel")
	case IDKnowledgeLocalVault:
		return evalKnowledgeLocalVault(cfg, enabled, env)
	case IDKnowledgeGitVault:
		return evalKnowledgeGitVault(cfg, enabled, env)
	case IDKnowledgeEmbeddings:
		return evalKnowledgeEmbeddings(cfg, enabled, env)
	case IDIntegrationForge:
		return evalIntegrationForge(cfg, spec, enabled, env)
	case IDIntegrationMCP:
		return evalIntegrationMCP(cfg, enabled, env)
	case IDIntegrationPlugins:
		return evalIntegrationPlugins(cfg, enabled, env)
	case IDGovernanceGate:
		return evalGovernanceGate(cfg, enabled)
	case IDGovernanceBudget:
		return evalGovernanceBudget(cfg, enabled)
	case IDGovernanceSecurityScan:
		return evalGovernanceSecurityScan(cfg, enabled, env)
	default:
		return evalGenericSpec(spec, enabled, env)
	}
}

func isCapabilityEnabled(cfg *config.Config, id string) bool {
	if cfg == nil {
		return false
	}
	switch id {
	case IDExecutorOpenAI:
		return usesExecutor(cfg, executorTypeOpenAI)
	case IDExecutorACP:
		return (cfg.Executors.ACP != nil && cfg.Executors.ACP.Enabled) || usesExecutor(cfg, executorTypeACP)
	case IDExecutorPi:
		return (cfg.Executors.Pi != nil && cfg.Executors.Pi.Enabled) || usesExecutor(cfg, executorTypePi)
	case IDExecutorMultica:
		return (cfg.Executors.Multica != nil && cfg.Executors.Multica.Enabled) || usesExecutor(cfg, defaultCLIMultica)
	case IDExecutorOrca:
		return (cfg.Executors.Orca != nil && cfg.Executors.Orca.Enabled) || usesExecutor(cfg, defaultCLIOrca)
	case IDExecutorCLI:
		return usesExecutor(cfg, executorTypeCLI)
	case IDChannelWeb:
		return cfg.Web.Enabled
	case IDChannelTelegram:
		return cfg.Channels.Telegram != nil && cfg.Channels.Telegram.Enabled
	case IDChannelFeishu:
		return cfg.Channels.Feishu != nil && cfg.Channels.Feishu.Enabled
	case IDChannelDingTalk:
		return cfg.Channels.DingTalk != nil && cfg.Channels.DingTalk.Enabled
	case IDKnowledgeLocalVault:
		return cfg.Knowledge.Enabled && hasVaultMode(cfg.Knowledge.Vaults, config.VaultModeLocal)
	case IDKnowledgeGitVault:
		return cfg.Knowledge.Enabled && hasVaultMode(cfg.Knowledge.Vaults, config.VaultModeGit)
	case IDKnowledgeEmbeddings:
		return cfg.Knowledge.Enabled && cfg.Knowledge.Embedding.Enabled
	case IDIntegrationForge:
		return len(cfg.Repos) > 0
	case IDIntegrationMCP:
		return len(cfg.MCPServers) > 0
	case IDIntegrationPlugins:
		return len(cfg.Plugins) > 0
	case IDGovernanceGate:
		return strings.TrimSpace(cfg.Gate.Mode) != ""
	case IDGovernanceBudget:
		return cfg.Budget.MonthlyLimitUSD > 0
	case IDGovernanceSecurityScan:
		return cfg.Security.EnforceOnLoad || strings.TrimSpace(cfg.Security.LockfilePath) != ""
	default:
		return false
	}
}

func usesExecutor(cfg *config.Config, name string) bool {
	if cfg == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(cfg.Executor.Type), name) {
		return true
	}
	if cfg.HasAgentUsingExecutor(name) {
		return true
	}
	if cfg.Executors.Hybrid != nil && cfg.Executors.Hybrid.Enabled {
		if strings.EqualFold(strings.TrimSpace(cfg.Executors.Hybrid.Default), name) {
			return true
		}
		for _, target := range cfg.Executors.Hybrid.KindRouting {
			if strings.EqualFold(strings.TrimSpace(target), name) {
				return true
			}
		}
	}
	return false
}

func hasVaultMode(vaults []config.VaultConfig, wantMode string) bool {
	for _, v := range vaults {
		mode := strings.ToLower(strings.TrimSpace(v.Mode))
		if mode == "" {
			mode = config.VaultModeLocal
		}
		if mode == wantMode {
			return true
		}
	}
	return false
}

func evalExecutorOpenAI(cfg *config.Config, enabled bool, env probeEnv) prereqEval {
	apiKeyEnv := envOpenAIAPIKey
	baseURL := ""
	model := ""
	if cfg != nil {
		if custom := strings.TrimSpace(cfg.Executor.APIKeyEnv); custom != "" {
			apiKeyEnv = custom
		}
		baseURL = strings.TrimSpace(cfg.Executor.BaseURL)
		model = strings.TrimSpace(cfg.Executor.Model)
	}
	present := env.hasEnv(apiKeyEnv)
	out := prereqEval{
		envPresent: map[string]bool{apiKeyEnv: present},
	}
	localEndpoint := isLocalEndpoint(baseURL)
	if !present && !localEndpoint {
		out.missingEnvVars = []string{apiKeyEnv}
		if enabled {
			out.healthy = false
			out.healthDetail = fmt.Sprintf("missing required environment variable %s", apiKeyEnv)
		}
		return out
	}
	if enabled {
		out.healthy = true
		switch {
		case model != "" && localEndpoint:
			out.healthDetail = fmt.Sprintf("configured for local endpoint with model %s", model)
		case model != "":
			out.healthDetail = fmt.Sprintf("configured with model %s (%s set)", model, apiKeyEnv)
		case localEndpoint:
			out.healthDetail = "configured for local OpenAI-compatible endpoint"
		default:
			out.healthDetail = fmt.Sprintf("%s present", apiKeyEnv)
		}
	}
	return out
}

func evalExecutorACP(cfg *config.Config, spec Spec, enabled bool, env probeEnv) prereqEval {
	if cfg != nil && cfg.Executors.ACP != nil && strings.TrimSpace(cfg.Executors.ACP.CLIBin) != "" {
		return evalSingleCLICapability(strings.TrimSpace(cfg.Executors.ACP.CLIBin), enabled, env, "acp executor")
	}
	return evalAnyOfCLICapability(spec.AnyOfCLIs, enabled, env, "acp executor")
}

func evalExecutorPi(cfg *config.Config, spec Spec, enabled bool, env probeEnv) prereqEval {
	if cfg != nil && cfg.Executors.Pi != nil && strings.TrimSpace(cfg.Executors.Pi.CLIBin) != "" {
		return evalSingleCLICapability(strings.TrimSpace(cfg.Executors.Pi.CLIBin), enabled, env, "pi executor")
	}
	return evalAnyOfCLICapability(spec.AnyOfCLIs, enabled, env, "pi executor")
}

func evalExecutorCLI(cfg *config.Config, enabled bool, env probeEnv) prereqEval {
	if !enabled || cfg == nil {
		return prereqEval{}
	}
	if len(cfg.Executor.Command) == 0 || strings.TrimSpace(cfg.Executor.Command[0]) == "" {
		return prereqEval{
			healthy:      false,
			healthDetail: "executor.command is empty",
		}
	}
	bin := strings.TrimSpace(cfg.Executor.Command[0])
	if nodeHost := strings.TrimSpace(cfg.Executor.NodeHost); nodeHost != "" {
		return prereqEval{
			healthy:      true,
			healthDetail: fmt.Sprintf("delegated to remote node %q (%s)", nodeHost, bin),
		}
	}
	found, errDetail := env.hasCLI(bin)
	out := prereqEval{
		detectedCLIs: map[string]bool{bin: found},
	}
	if !found {
		out.missingCLIs = []string{bin}
		out.healthy = false
		out.healthDetail = formatMissingCLIDetail(bin, errDetail)
		return out
	}
	out.healthy = true
	out.healthDetail = fmt.Sprintf("command %s available", bin)
	return out
}

func evalChannelWeb(cfg *config.Config, enabled bool, env probeEnv) prereqEval {
	tokenEnv := config.DefaultWebAuthTokenEnv
	addr := "127.0.0.1:8080"
	allowUnauthLoopback := false
	if cfg != nil {
		if custom := strings.TrimSpace(cfg.Web.AuthTokenEnv); custom != "" {
			tokenEnv = custom
		}
		if customAddr := strings.TrimSpace(cfg.Web.Addr); customAddr != "" {
			addr = customAddr
		}
		allowUnauthLoopback = cfg.Web.AllowUnauthenticatedLoopback
	}
	tokenPresent := env.hasEnv(tokenEnv)
	out := prereqEval{
		envPresent: map[string]bool{tokenEnv: tokenPresent},
	}
	if !enabled {
		return out
	}
	if !isLoopbackAddr(addr) && !tokenPresent {
		out.missingEnvVars = []string{tokenEnv}
		out.healthy = false
		out.healthDetail = fmt.Sprintf("non-loopback web.addr %q requires %s", addr, tokenEnv)
		return out
	}
	out.healthy = true
	switch {
	case tokenPresent:
		out.healthDetail = fmt.Sprintf("listening on %s (%s set)", addr, tokenEnv)
	case allowUnauthLoopback:
		out.healthDetail = fmt.Sprintf("listening on loopback %s (unauthenticated loopback enabled)", addr)
	default:
		out.healthDetail = fmt.Sprintf("listening on loopback %s (managed local token)", addr)
	}
	return out
}

func evalChannelTelegram(cfg *config.Config, enabled bool, env probeEnv) prereqEval {
	tokenEnv := envTelegramToken
	if cfg != nil && cfg.Channels.Telegram != nil && strings.TrimSpace(cfg.Channels.Telegram.TokenEnv) != "" {
		tokenEnv = strings.TrimSpace(cfg.Channels.Telegram.TokenEnv)
	}
	present := env.hasEnv(tokenEnv)
	out := prereqEval{
		envPresent: map[string]bool{tokenEnv: present},
	}
	if !present {
		out.missingEnvVars = []string{tokenEnv}
		if enabled {
			out.healthy = false
			out.healthDetail = fmt.Sprintf("missing required environment variable %s", tokenEnv)
		}
		return out
	}
	if enabled {
		out.healthy = true
		out.healthDetail = fmt.Sprintf("%s present", tokenEnv)
	}
	return out
}

func evalKnowledgeLocalVault(cfg *config.Config, enabled bool, env probeEnv) prereqEval {
	if !enabled || cfg == nil {
		return prereqEval{}
	}
	count := 0
	var missing []string
	for _, v := range cfg.Knowledge.Vaults {
		mode := strings.ToLower(strings.TrimSpace(v.Mode))
		if mode != "" && mode != config.VaultModeLocal {
			continue
		}
		count++
		root := strings.TrimSpace(v.RootPath)
		if root == "" {
			missing = append(missing, fmt.Sprintf("vault %q has empty root_path", v.ID))
			continue
		}
		info, err := env.stat(root)
		if err != nil {
			missing = append(missing, fmt.Sprintf("vault %q path unavailable: %s", v.ID, logger.RedactSecrets(err.Error())))
			continue
		}
		if !info.IsDir() {
			missing = append(missing, fmt.Sprintf("vault %q path is not a directory", v.ID))
		}
	}
	if len(missing) > 0 {
		return prereqEval{
			healthy:      false,
			healthDetail: strings.Join(missing, "; "),
		}
	}
	return prereqEval{
		healthy:      true,
		healthDetail: fmt.Sprintf("%d local vault(s) ready", count),
	}
}

func evalKnowledgeGitVault(cfg *config.Config, enabled bool, env probeEnv) prereqEval {
	foundGit, errDetail := env.hasCLI(defaultCLIGit)
	out := prereqEval{
		detectedCLIs: map[string]bool{defaultCLIGit: foundGit},
	}
	if !foundGit {
		out.missingCLIs = []string{defaultCLIGit}
		if enabled {
			out.healthy = false
			out.healthDetail = formatMissingCLIDetail(defaultCLIGit, errDetail)
		}
		return out
	}
	if !enabled || cfg == nil {
		return out
	}
	gitCount := 0
	var problems []string
	for _, v := range cfg.Knowledge.Vaults {
		if strings.ToLower(strings.TrimSpace(v.Mode)) != config.VaultModeGit {
			continue
		}
		gitCount++
		if strings.TrimSpace(v.GitRemoteURL) == "" {
			problems = append(problems, fmt.Sprintf("git vault %q missing git_remote_url", v.ID))
		}
	}
	if len(problems) > 0 {
		out.healthy = false
		out.healthDetail = strings.Join(problems, "; ")
		return out
	}
	out.healthy = true
	out.healthDetail = fmt.Sprintf("%d git vault(s) configured (git available)", gitCount)
	return out
}

func evalKnowledgeEmbeddings(cfg *config.Config, enabled bool, env probeEnv) prereqEval {
	apiKeyEnv := envOpenAIAPIKey
	baseURL := ""
	model := ""
	if cfg != nil {
		if custom := strings.TrimSpace(cfg.Knowledge.Embedding.APIKeyEnv); custom != "" {
			apiKeyEnv = custom
		}
		baseURL = strings.TrimSpace(cfg.Knowledge.Embedding.BaseURL)
		model = strings.TrimSpace(cfg.Knowledge.Embedding.Model)
	}
	present := env.hasEnv(apiKeyEnv)
	out := prereqEval{
		envPresent: map[string]bool{apiKeyEnv: present},
	}
	localEndpoint := isLocalEndpoint(baseURL)
	if !present && !localEndpoint {
		out.missingEnvVars = []string{apiKeyEnv}
		if enabled {
			out.healthy = false
			out.healthDetail = fmt.Sprintf("missing required environment variable %s", apiKeyEnv)
		}
		return out
	}
	if enabled {
		out.healthy = true
		if model != "" {
			out.healthDetail = fmt.Sprintf("embeddings active (model=%s)", model)
		} else {
			out.healthDetail = "embeddings active"
		}
	}
	return out
}

func evalIntegrationForge(cfg *config.Config, spec Spec, enabled bool, env probeEnv) prereqEval {
	if !enabled || cfg == nil {
		envMap := make(map[string]bool, len(spec.AnyOfEnv))
		anyPresent := false
		for _, k := range spec.AnyOfEnv {
			ok := env.hasEnv(k)
			envMap[k] = ok
			if ok {
				anyPresent = true
			}
		}
		out := prereqEval{envPresent: envMap}
		if !anyPresent {
			out.missingEnvVars = cloneStrings(spec.AnyOfEnv)
		}
		return out
	}

	requiredSet := make(map[string]struct{}, len(cfg.Repos))
	for _, repo := range cfg.Repos {
		tokenEnv := defaultForgeTokenEnv(repo)
		requiredSet[tokenEnv] = struct{}{}
	}
	keys := make([]string, 0, len(requiredSet))
	for k := range requiredSet {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	envMap := make(map[string]bool, len(keys))
	var missing []string
	for _, k := range keys {
		ok := env.hasEnv(k)
		envMap[k] = ok
		if !ok {
			missing = append(missing, k)
		}
	}
	out := prereqEval{
		envPresent:     envMap,
		missingEnvVars: missing,
	}
	if len(missing) > 0 {
		out.healthy = false
		out.healthDetail = fmt.Sprintf("missing forge token environment variable(s): %s", strings.Join(missing, ", "))
		return out
	}
	out.healthy = true
	out.healthDetail = fmt.Sprintf("%d repository forge target(s) ready", len(cfg.Repos))
	return out
}

func defaultForgeTokenEnv(repo config.RepoConfig) string {
	if custom := strings.TrimSpace(repo.TokenEnv); custom != "" {
		return custom
	}
	switch strings.ToLower(strings.TrimSpace(repo.Forge)) {
	case config.ForgeGitCode:
		return envGitCodeToken
	case config.ForgeGitLab:
		return envGitLabToken
	default:
		return envGitHubToken
	}
}

func evalIntegrationMCP(cfg *config.Config, enabled bool, env probeEnv) prereqEval {
	if !enabled || cfg == nil {
		return prereqEval{}
	}
	detected := make(map[string]bool)
	missingSet := make(map[string]struct{})
	var problems []string

	for _, srv := range cfg.MCPServers {
		transport := strings.ToLower(strings.TrimSpace(srv.Transport))
		switch transport {
		case "", "stdio":
			if len(srv.Command) == 0 || strings.TrimSpace(srv.Command[0]) == "" {
				problems = append(problems, fmt.Sprintf("mcp server %q missing stdio command", srv.Name))
				continue
			}
			bin := strings.TrimSpace(srv.Command[0])
			found, errDetail := env.hasCLI(bin)
			detected[bin] = found
			if !found {
				missingSet[bin] = struct{}{}
				problems = append(problems, fmt.Sprintf("mcp server %q %s", srv.Name, formatMissingCLIDetail(bin, errDetail)))
			}
		case "http", "sse":
			if strings.TrimSpace(srv.URL) == "" {
				problems = append(problems, fmt.Sprintf("mcp server %q missing url", srv.Name))
			}
		default:
			problems = append(problems, fmt.Sprintf("mcp server %q has unsupported transport %q", srv.Name, srv.Transport))
		}
	}

	out := prereqEval{}
	if len(detected) > 0 {
		out.detectedCLIs = detected
	}
	if len(missingSet) > 0 {
		missing := make([]string, 0, len(missingSet))
		for k := range missingSet {
			missing = append(missing, k)
		}
		sort.Strings(missing)
		out.missingCLIs = missing
	}
	if len(problems) > 0 {
		out.healthy = false
		out.healthDetail = strings.Join(problems, "; ")
		return out
	}
	out.healthy = true
	out.healthDetail = fmt.Sprintf("%d MCP server(s) configured", len(cfg.MCPServers))
	return out
}

func evalIntegrationPlugins(cfg *config.Config, enabled bool, env probeEnv) prereqEval {
	if !enabled || cfg == nil {
		return prereqEval{}
	}
	detected := make(map[string]bool)
	missingSet := make(map[string]struct{})
	var problems []string
	for _, p := range cfg.Plugins {
		if len(p.Command) == 0 || strings.TrimSpace(p.Command[0]) == "" {
			continue
		}
		bin := strings.TrimSpace(p.Command[0])
		found, errDetail := env.hasCLI(bin)
		detected[bin] = found
		if !found {
			missingSet[bin] = struct{}{}
			problems = append(problems, fmt.Sprintf("plugin %q %s", p.Name, formatMissingCLIDetail(bin, errDetail)))
		}
	}
	out := prereqEval{}
	if len(detected) > 0 {
		out.detectedCLIs = detected
	}
	if len(missingSet) > 0 {
		missing := make([]string, 0, len(missingSet))
		for k := range missingSet {
			missing = append(missing, k)
		}
		sort.Strings(missing)
		out.missingCLIs = missing
	}
	if len(problems) > 0 {
		out.healthy = false
		out.healthDetail = strings.Join(problems, "; ")
		return out
	}
	out.healthy = true
	out.healthDetail = fmt.Sprintf("%d plugin(s) configured", len(cfg.Plugins))
	return out
}

func evalGovernanceGate(cfg *config.Config, enabled bool) prereqEval {
	if !enabled || cfg == nil {
		return prereqEval{}
	}
	mode := strings.ToUpper(strings.TrimSpace(cfg.Gate.Mode))
	switch mode {
	case config.GateAuto, config.GateAutoLowRisk, config.GateAllManual:
		return prereqEval{
			healthy:      true,
			healthDetail: fmt.Sprintf("mode=%s, paused=%v", mode, cfg.Gate.Paused),
		}
	default:
		return prereqEval{
			healthy:      false,
			healthDetail: fmt.Sprintf("unsupported gate mode %q", cfg.Gate.Mode),
		}
	}
}

func evalGovernanceBudget(cfg *config.Config, enabled bool) prereqEval {
	if !enabled || cfg == nil {
		return prereqEval{}
	}
	warn := cfg.Budget.WarnPercent
	if warn <= 0 {
		warn = 80
	}
	return prereqEval{
		healthy:      true,
		healthDetail: fmt.Sprintf("monthly_limit=$%.2f, warn=%.0f%%, hard_stop=%v", cfg.Budget.MonthlyLimitUSD, warn, cfg.Budget.HardStop),
	}
}

func evalGovernanceSecurityScan(cfg *config.Config, enabled bool, env probeEnv) prereqEval {
	if !enabled || cfg == nil {
		return prereqEval{}
	}
	lockPath := strings.TrimSpace(cfg.Security.LockfilePath)
	if lockPath != "" {
		info, err := env.stat(lockPath)
		if err != nil {
			return prereqEval{
				healthy:      false,
				healthDetail: fmt.Sprintf("security lockfile unavailable: %s", logger.RedactSecrets(err.Error())),
			}
		}
		if info.IsDir() {
			return prereqEval{
				healthy:      false,
				healthDetail: "security lockfile path points to a directory",
			}
		}
	}
	return prereqEval{
		healthy:      true,
		healthDetail: fmt.Sprintf("enforce_on_load=%v", cfg.Security.EnforceOnLoad),
	}
}

func evalSingleCLICapability(bin string, enabled bool, env probeEnv, label string) prereqEval {
	found, errDetail := env.hasCLI(bin)
	out := prereqEval{
		detectedCLIs: map[string]bool{bin: found},
	}
	if !found {
		out.missingCLIs = []string{bin}
		if enabled {
			out.healthy = false
			out.healthDetail = formatMissingCLIDetail(bin, errDetail)
		}
		return out
	}
	if enabled {
		out.healthy = true
		out.healthDetail = fmt.Sprintf("%s ready (%s found)", label, bin)
	}
	return out
}

func evalAnyOfCLICapability(bins []string, enabled bool, env probeEnv, label string) prereqEval {
	detected := make(map[string]bool, len(bins))
	var foundBins []string
	for _, b := range bins {
		ok, _ := env.hasCLI(b)
		detected[b] = ok
		if ok {
			foundBins = append(foundBins, b)
		}
	}
	out := prereqEval{detectedCLIs: detected}
	if len(foundBins) == 0 {
		out.missingCLIs = cloneStrings(bins)
		if enabled {
			out.healthy = false
			out.healthDetail = fmt.Sprintf("none of required CLIs found in PATH: %s", strings.Join(bins, ", "))
		}
		return out
	}
	if enabled {
		out.healthy = true
		out.healthDetail = fmt.Sprintf("%s ready (%s found)", label, strings.Join(foundBins, ", "))
	}
	return out
}

func evalGenericSpec(spec Spec, enabled bool, env probeEnv) prereqEval {
	var out prereqEval
	if len(spec.RequiredCLIs) > 0 || len(spec.AnyOfCLIs) > 0 {
		out.detectedCLIs = make(map[string]bool, len(spec.RequiredCLIs)+len(spec.AnyOfCLIs))
	}
	for _, b := range spec.RequiredCLIs {
		ok, _ := env.hasCLI(b)
		out.detectedCLIs[b] = ok
		if !ok {
			out.missingCLIs = append(out.missingCLIs, b)
		}
	}
	if len(spec.AnyOfCLIs) > 0 {
		anyOK := false
		for _, b := range spec.AnyOfCLIs {
			ok, _ := env.hasCLI(b)
			out.detectedCLIs[b] = ok
			if ok {
				anyOK = true
			}
		}
		if !anyOK {
			out.missingCLIs = append(out.missingCLIs, spec.AnyOfCLIs...)
		}
	}
	if len(spec.RequiredEnv) > 0 || len(spec.AnyOfEnv) > 0 {
		out.envPresent = make(map[string]bool, len(spec.RequiredEnv)+len(spec.AnyOfEnv))
	}
	for _, k := range spec.RequiredEnv {
		ok := env.hasEnv(k)
		out.envPresent[k] = ok
		if !ok {
			out.missingEnvVars = append(out.missingEnvVars, k)
		}
	}
	if len(spec.AnyOfEnv) > 0 {
		anyOK := false
		for _, k := range spec.AnyOfEnv {
			ok := env.hasEnv(k)
			out.envPresent[k] = ok
			if ok {
				anyOK = true
			}
		}
		if !anyOK {
			out.missingEnvVars = append(out.missingEnvVars, spec.AnyOfEnv...)
		}
	}
	if enabled {
		out.healthy = len(out.missingCLIs) == 0 && len(out.missingEnvVars) == 0
	}
	return out
}

func resolveMulticaBin(cfg *config.Config) string {
	if cfg != nil && cfg.Executors.Multica != nil && strings.TrimSpace(cfg.Executors.Multica.CLIBin) != "" {
		return strings.TrimSpace(cfg.Executors.Multica.CLIBin)
	}
	return defaultCLIMultica
}

func resolveOrcaBin(cfg *config.Config) string {
	if cfg != nil && cfg.Executors.Orca != nil && strings.TrimSpace(cfg.Executors.Orca.CLIBin) != "" {
		return strings.TrimSpace(cfg.Executors.Orca.CLIBin)
	}
	return defaultCLIOrca
}

func resolveFeishuBin(cfg *config.Config) string {
	if cfg != nil && cfg.Channels.Feishu != nil && strings.TrimSpace(cfg.Channels.Feishu.CLIBin) != "" {
		return strings.TrimSpace(cfg.Channels.Feishu.CLIBin)
	}
	return defaultCLILark
}

func resolveDingTalkBin(cfg *config.Config) string {
	if cfg != nil && cfg.Channels.DingTalk != nil && strings.TrimSpace(cfg.Channels.DingTalk.CLIBin) != "" {
		return strings.TrimSpace(cfg.Channels.DingTalk.CLIBin)
	}
	return defaultCLIDWS
}

func formatMissingCLIDetail(bin, errDetail string) string {
	if errDetail == "" {
		return fmt.Sprintf("CLI binary %q not found in PATH", bin)
	}
	return fmt.Sprintf("CLI binary %q unavailable: %s", bin, errDetail)
}

func isLocalEndpoint(baseURL string) bool {
	trimmed := strings.TrimSpace(baseURL)
	if trimmed == "" {
		return false
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func isLoopbackAddr(addr string) bool {
	trimmed := strings.TrimSpace(addr)
	if trimmed == "" {
		return true
	}
	host := trimmed
	if h, _, err := net.SplitHostPort(trimmed); err == nil {
		host = h
	}
	host = strings.Trim(strings.ToLower(strings.TrimSpace(host)), "[]")
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
