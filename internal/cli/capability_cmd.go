package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/double12gzh/xtwin/internal/capabilities"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	defaultBudgetLimitUSD = 50.0
	defaultForgeRepoSlug  = "your-org/sample-service"
	doctorFixFlagName     = "fix"
)

type enableOptions struct {
	list        bool
	envPairs    []string
	model       string
	baseURL     string
	vaultPath   string
	repoSlug    string
	forge       string
	budgetLimit float64
}

func (a *app) newEnableCmd() *cobra.Command {
	var opts enableOptions
	cmd := &cobra.Command{
		Use:   "enable [capability-id]",
		Short: "Enable a workspace capability in config.local.yaml or list all capabilities",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.list || len(args) == 0 {
				return a.runCapabilityList(cmd.Context())
			}
			return a.runCapabilityEnable(cmd.Context(), args[0], opts)
		},
	}

	cmd.Flags().BoolVar(&opts.list, "list", false, "List all capability IDs and their 4-state readiness")
	cmd.Flags().StringArrayVar(&opts.envPairs, "env", nil, "Set workspace secret/env var in .env (0600) as KEY=VALUE (repeatable; value is never printed)")
	cmd.Flags().StringVar(&opts.model, "model", "", "Optional model override when enabling executor.openai")
	cmd.Flags().StringVar(&opts.baseURL, "base-url", "", "Optional base URL override when enabling executor.openai")
	cmd.Flags().StringVar(&opts.vaultPath, "vault-path", "", "Optional local vault directory when enabling knowledge.local_vault (default ./vault)")
	cmd.Flags().StringVar(&opts.repoSlug, "repo", "", "Optional owner/repo slug when enabling integration.forge")
	cmd.Flags().StringVar(&opts.forge, "forge", "", "Optional forge provider (github|gitcode|gitlab) when enabling integration.forge")
	cmd.Flags().Float64Var(&opts.budgetLimit, "budget-limit", 0, "Optional monthly USD limit when enabling governance.budget (default 50)")
	return cmd
}

func (a *app) newDisableCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "disable <capability-id>",
		Short: "Dismiss and disable a workspace capability in config.local.yaml",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.runCapabilityDisable(cmd.Context(), args[0])
		},
	}
}

func (a *app) runCapabilityList(ctx context.Context) error {
	var cfg *config.Config
	loaded, err := config.LoadIsolated(a.workspaceDir, a.configPath)
	if err == nil {
		cfg = loaded
	} else if strings.TrimSpace(a.workspaceDir) != "" || strings.TrimSpace(a.configPath) != "" {
		return err
	}

	probeOpts := currentInteractiveIO().ProbeOpts
	if cfg != nil && strings.TrimSpace(cfg.WorkspaceRoot) != "" {
		probeOpts.LookupEnv = buildWorkspaceEnvLookup(cfg.WorkspaceRoot, probeOpts.LookupEnv)
	}
	rep := capabilities.Probe(ctx, cfg, probeOpts)
	return response.OK(ctx, map[string]any{
		"workspace":    rep.Workspace,
		"summary":      rep.Summary,
		"capabilities": rep.Capabilities,
		"by_group":     rep.ByGroup,
	})
}

func (a *app) runCapabilityEnable(ctx context.Context, rawID string, opts enableOptions) error {
	spec, ok := capabilities.Find(rawID)
	if !ok {
		return errcode.ErrParamInvalid.
			WithMsg(fmt.Sprintf("unknown capability ID %q", rawID)).
			WithHint("run 'xtwin enable --list' to inspect all supported capability IDs")
	}

	cfg, err := config.LoadIsolated(a.workspaceDir, a.configPath)
	if err != nil {
		return err
	}

	envUpdates, err := parseEnvPairs(opts.envPairs)
	if err != nil {
		return err
	}

	localPath := filepath.Join(filepath.Dir(cfg.ConfigPath), localOverlayFileName)
	overlay, err := loadLocalOverlayDoc(localPath)
	if err != nil {
		return err
	}

	// Remove from effective dismissed list and persist capabilities.dismissed in local overlay.
	updatedDismissed := removeStringFold(cfg.Capabilities.Dismissed, spec.ID)
	if len(cfg.Capabilities.Dismissed) != len(updatedDismissed) {
		overlay.setStringList([]string{"capabilities", "dismissed"}, updatedDismissed)
	}

	if err := applyCapabilityEnableOverlay(cfg, overlay, spec.ID, opts); err != nil {
		return err
	}

	envPath := filepath.Join(cfg.WorkspaceRoot, dotEnvFileName)
	var updatedEnvKeys []string
	if len(envUpdates) > 0 {
		updatedEnvKeys, err = upsertDotEnvFile(envPath, envUpdates)
		if err != nil {
			return err
		}
	}

	if err := overlay.saveAtomic(localPath); err != nil {
		return err
	}

	// Reload and probe; if interactive TTY and env vars are still missing, prompt cleanly without echoing values.
	ioCfg := currentInteractiveIO()
	reloaded, err := config.LoadIsolated(cfg.WorkspaceRoot, cfg.ConfigPath)
	if err != nil {
		return err
	}
	probeOpts := ioCfg.ProbeOpts
	probeOpts.LookupEnv = buildWorkspaceEnvLookup(reloaded.WorkspaceRoot, probeOpts.LookupEnv)
	rep := capabilities.Probe(ctx, reloaded, probeOpts)
	st, _ := rep.Find(spec.ID)

	if len(st.MissingEnvVars) > 0 && ioCfg.checkTTY() {
		prompter := newTerminalPrompter(ioCfg.In, ioCfg.Out)
		promptedEnv := make(map[string]string)
		for _, envKey := range st.MissingEnvVars {
			val, askErr := prompter.askLine(fmt.Sprintf("Enter value for %s to save in .env (0600), or press Enter to skip", envKey), "")
			if askErr != nil {
				return askErr
			}
			if strings.TrimSpace(val) != "" {
				promptedEnv[envKey] = strings.TrimSpace(val)
				prompter.printf("  -> Saved %s to .env (mode 0600, value hidden).\n", envKey)
			}
		}
		if len(promptedEnv) > 0 {
			moreKeys, upErr := upsertDotEnvFile(envPath, promptedEnv)
			if upErr != nil {
				return upErr
			}
			for _, k := range moreKeys {
				updatedEnvKeys = appendUniqueEnvKey(updatedEnvKeys, k)
			}
			probeOpts.LookupEnv = buildWorkspaceEnvLookup(reloaded.WorkspaceRoot, ioCfg.ProbeOpts.LookupEnv)
			rep = capabilities.Probe(ctx, reloaded, probeOpts)
			st, _ = rep.Find(spec.ID)
		}
	}

	return response.OK(ctx, map[string]any{
		"action":           "enable",
		"workspace":        reloaded.WorkspaceRoot,
		"capability_id":    spec.ID,
		"state":            st.State,
		"healthy":          st.Healthy,
		"health_detail":    st.HealthDetail,
		"missing_clis":     nonNilStrings(st.MissingCLIs),
		"missing_env_vars": nonNilStrings(st.MissingEnvVars),
		"install_hint":     st.InstallHint,
		"env_keys_updated": nonNilStrings(updatedEnvKeys),
		"overlay_path":     localPath,
		"status":           st,
	})
}

func (a *app) runCapabilityDisable(ctx context.Context, rawID string) error {
	spec, ok := capabilities.Find(rawID)
	if !ok {
		return errcode.ErrParamInvalid.
			WithMsg(fmt.Sprintf("unknown capability ID %q", rawID)).
			WithHint("run 'xtwin enable --list' to inspect all supported capability IDs")
	}

	cfg, err := config.LoadIsolated(a.workspaceDir, a.configPath)
	if err != nil {
		return err
	}

	localPath := filepath.Join(filepath.Dir(cfg.ConfigPath), localOverlayFileName)
	overlay, err := loadLocalOverlayDoc(localPath)
	if err != nil {
		return err
	}

	applyCapabilityDisableOverlay(cfg, overlay, spec.ID)

	updatedDismissed := appendUniqueString(cfg.Capabilities.Dismissed, spec.ID)
	overlay.setStringList([]string{"capabilities", "dismissed"}, updatedDismissed)

	if err := overlay.saveAtomic(localPath); err != nil {
		return err
	}

	reloaded, err := config.LoadIsolated(cfg.WorkspaceRoot, cfg.ConfigPath)
	if err != nil {
		return err
	}
	probeOpts := currentInteractiveIO().ProbeOpts
	probeOpts.LookupEnv = buildWorkspaceEnvLookup(reloaded.WorkspaceRoot, probeOpts.LookupEnv)
	rep := capabilities.Probe(ctx, reloaded, probeOpts)
	st, _ := rep.Find(spec.ID)

	return response.OK(ctx, map[string]any{
		"action":        "disable",
		"workspace":     reloaded.WorkspaceRoot,
		"capability_id": spec.ID,
		"state":         st.State,
		"dismissed":     nonNilStrings(reloaded.Capabilities.Dismissed),
		"overlay_path":  localPath,
		"status":        st,
	})
}

func applyCapabilityEnableOverlay(cfg *config.Config, overlay *localOverlayDoc, id string, opts enableOptions) error {
	switch id {
	case capabilities.IDExecutorOpenAI:
		overlay.setScalar([]string{"executor", "type"}, execChoiceOpenAI)
		if m := strings.TrimSpace(opts.model); m != "" {
			overlay.setScalar([]string{"executor", "model"}, m)
		} else if strings.TrimSpace(cfg.Executor.Model) == "" {
			overlay.setScalar([]string{"executor", "model"}, defaultOpenAIModel)
		}
		if u := strings.TrimSpace(opts.baseURL); u != "" {
			overlay.setScalar([]string{"executor", "base_url"}, u)
		} else if strings.TrimSpace(cfg.Executor.BaseURL) == "" {
			overlay.setScalar([]string{"executor", "base_url"}, defaultOpenAIBaseURL)
		}
		if strings.TrimSpace(cfg.Executor.APIKeyEnv) == "" {
			overlay.setScalar([]string{"executor", "api_key_env"}, envKeyOpenAI)
		}

	case capabilities.IDExecutorACP:
		overlay.setBool([]string{"executors", execChoiceACP, "enabled"}, true)

	case capabilities.IDExecutorPi:
		overlay.setBool([]string{"executors", execChoicePi, "enabled"}, true)

	case capabilities.IDExecutorMultica:
		overlay.setBool([]string{"executors", execChoiceMultica, "enabled"}, true)

	case capabilities.IDExecutorOrca:
		overlay.setBool([]string{"executors", execChoiceOrca, "enabled"}, true)

	case capabilities.IDExecutorCLI:
		overlay.setScalar([]string{"executor", "type"}, "cli")

	case capabilities.IDChannelWeb:
		overlay.setBool([]string{"web", "enabled"}, true)

	case capabilities.IDChannelTelegram:
		overlay.setBool([]string{"channels", channelKeyTelegram, "enabled"}, true)
		if cfg.Channels.Telegram == nil || strings.TrimSpace(cfg.Channels.Telegram.TokenEnv) == "" {
			overlay.setScalar([]string{"channels", channelKeyTelegram, "token_env"}, envKeyTelegram)
		}

	case capabilities.IDChannelFeishu:
		overlay.setBool([]string{"channels", channelKeyFeishu, "enabled"}, true)

	case capabilities.IDChannelDingTalk:
		overlay.setBool([]string{"channels", channelKeyDingTalk, "enabled"}, true)

	case capabilities.IDKnowledgeLocalVault:
		vaultPath := strings.TrimSpace(opts.vaultPath)
		if vaultPath == "" {
			vaultPath = defaultLocalVaultDir
		}
		vaultAbs := vaultPath
		if !filepath.IsAbs(vaultAbs) {
			vaultAbs = filepath.Join(cfg.WorkspaceRoot, vaultAbs)
		}
		if err := os.MkdirAll(vaultAbs, 0o750); err != nil {
			return errcode.ErrInternal.Wrap(err)
		}
		overlay.setBool([]string{"knowledge", "enabled"}, true)
		if !hasLocalVaultConfigured(cfg) {
			overlay.setLocalVault(vaultPath)
		}

	case capabilities.IDKnowledgeGitVault:
		if !hasGitVaultConfigured(cfg) {
			return errcode.ErrParamInvalid.
				WithMsg("cannot enable knowledge.git_vault without a mode: git vault in knowledge.vaults").
				WithHint("add a mode: git vault with git_remote_url under knowledge.vaults in config.local.yaml, then re-run 'xtwin enable knowledge.git_vault'")
		}
		overlay.setBool([]string{"knowledge", "enabled"}, true)

	case capabilities.IDKnowledgeEmbeddings:
		overlay.setBool([]string{"knowledge", "enabled"}, true)
		overlay.setBool([]string{"knowledge", "embedding", "enabled"}, true)
		if len(cfg.Knowledge.Vaults) == 0 {
			vaultAbs := filepath.Join(cfg.WorkspaceRoot, defaultLocalVaultDir)
			if err := os.MkdirAll(vaultAbs, 0o750); err != nil {
				return errcode.ErrInternal.Wrap(err)
			}
			overlay.setLocalVault(defaultLocalVaultDir)
		}

	case capabilities.IDIntegrationForge:
		if len(cfg.Repos) == 0 || strings.TrimSpace(opts.repoSlug) != "" {
			provider := strings.ToLower(strings.TrimSpace(opts.forge))
			tokenEnv := envKeyGitHub
			switch provider {
			case config.ForgeGitCode:
				tokenEnv = envKeyGitCode
			case config.ForgeGitLab:
				tokenEnv = envKeyGitLab
			default:
				provider = config.ForgeGitHub
			}
			slug := strings.TrimSpace(opts.repoSlug)
			if slug == "" {
				slug = defaultForgeRepoSlug
			}
			owner, repoName := splitOwnerRepo(slug)
			overlay.setForgeRepo(repoName, provider, owner, repoName, tokenEnv)
		}

	case capabilities.IDIntegrationMCP, capabilities.IDIntegrationPlugins:
		// Removed from capabilities.dismissed; server/plugin entries are declared explicitly in config.

	case capabilities.IDGovernanceGate:
		if strings.TrimSpace(cfg.Gate.Mode) == "" {
			overlay.setScalar([]string{"gate", "mode"}, config.GateAutoLowRisk)
		}

	case capabilities.IDGovernanceBudget:
		limit := opts.budgetLimit
		if limit <= 0 {
			if cfg.Budget.MonthlyLimitUSD > 0 {
				limit = cfg.Budget.MonthlyLimitUSD
			} else {
				limit = defaultBudgetLimitUSD
			}
		}
		overlay.setFloat([]string{"budget", "monthly_limit_usd"}, limit)

	case capabilities.IDGovernanceSecurityScan:
		overlay.setBool([]string{"security", "enforce_on_load"}, true)
	}
	return nil
}

func applyCapabilityDisableOverlay(cfg *config.Config, overlay *localOverlayDoc, id string) {
	switch id {
	case capabilities.IDExecutorOpenAI:
		if strings.EqualFold(strings.TrimSpace(cfg.Executor.Type), execChoiceOpenAI) {
			overlay.setScalar([]string{"executor", "type"}, execChoiceEcho)
		}

	case capabilities.IDExecutorACP:
		overlay.setBool([]string{"executors", execChoiceACP, "enabled"}, false)
		if strings.EqualFold(strings.TrimSpace(cfg.Executor.Type), execChoiceACP) {
			overlay.setScalar([]string{"executor", "type"}, execChoiceEcho)
		}

	case capabilities.IDExecutorPi:
		overlay.setBool([]string{"executors", execChoicePi, "enabled"}, false)
		if strings.EqualFold(strings.TrimSpace(cfg.Executor.Type), execChoicePi) {
			overlay.setScalar([]string{"executor", "type"}, execChoiceEcho)
		}

	case capabilities.IDExecutorMultica:
		overlay.setBool([]string{"executors", execChoiceMultica, "enabled"}, false)
		if strings.EqualFold(strings.TrimSpace(cfg.Executor.Type), execChoiceMultica) {
			overlay.setScalar([]string{"executor", "type"}, execChoiceEcho)
		}

	case capabilities.IDExecutorOrca:
		overlay.setBool([]string{"executors", execChoiceOrca, "enabled"}, false)
		if strings.EqualFold(strings.TrimSpace(cfg.Executor.Type), execChoiceOrca) {
			overlay.setScalar([]string{"executor", "type"}, execChoiceEcho)
		}

	case capabilities.IDExecutorCLI:
		if strings.EqualFold(strings.TrimSpace(cfg.Executor.Type), "cli") {
			overlay.setScalar([]string{"executor", "type"}, execChoiceEcho)
		}

	case capabilities.IDChannelWeb:
		overlay.setBool([]string{"web", "enabled"}, false)

	case capabilities.IDChannelTelegram:
		overlay.setBool([]string{"channels", channelKeyTelegram, "enabled"}, false)

	case capabilities.IDChannelFeishu:
		overlay.setBool([]string{"channels", channelKeyFeishu, "enabled"}, false)

	case capabilities.IDChannelDingTalk:
		overlay.setBool([]string{"channels", channelKeyDingTalk, "enabled"}, false)

	case capabilities.IDKnowledgeLocalVault:
		if !hasGitVaultConfigured(cfg) {
			overlay.setBool([]string{"knowledge", "enabled"}, false)
		}

	case capabilities.IDKnowledgeGitVault:
		if !hasLocalVaultConfigured(cfg) {
			overlay.setBool([]string{"knowledge", "enabled"}, false)
		}

	case capabilities.IDKnowledgeEmbeddings:
		overlay.setBool([]string{"knowledge", "embedding", "enabled"}, false)

	case capabilities.IDIntegrationMCP:
		overlay.setStringList([]string{"mcp_servers"}, nil)

	case capabilities.IDIntegrationPlugins:
		overlay.setStringList([]string{"plugins"}, nil)

	case capabilities.IDGovernanceBudget:
		overlay.setFloat([]string{"budget", "monthly_limit_usd"}, 0)

	case capabilities.IDGovernanceSecurityScan:
		overlay.setBool([]string{"security", "enforce_on_load"}, false)
		overlay.setScalar([]string{"security", "lockfile_path"}, "")
	}
}

func (a *app) runDoctorFix(cmd *cobra.Command) error {
	ctx := cmd.Context()
	ioCfg := currentInteractiveIO()
	if !ioCfg.checkTTY() {
		return errcode.ErrParamInvalid.
			WithMsg("interactive 'xtwin doctor --fix' requires a terminal (TTY)").
			WithHint("run 'xtwin doctor --fix' in an interactive terminal, or use 'xtwin enable <id> --env KEY=VAL' / 'xtwin disable <id>' for non-interactive fixes")
	}

	cfg, err := config.LoadIsolated(a.workspaceDir, a.configPath)
	if err != nil {
		return err
	}

	initialSummary, err := a.runOnboardDoctorVerification(ctx, cfg.WorkspaceRoot)
	if err != nil {
		return err
	}

	probeOpts := ioCfg.ProbeOpts
	probeOpts.LookupEnv = buildWorkspaceEnvLookup(cfg.WorkspaceRoot, probeOpts.LookupEnv)
	capReport := capabilities.Probe(ctx, cfg, probeOpts)

	prompter := newTerminalPrompter(ioCfg.In, ioCfg.Out)
	prompter.writeln("")
	prompter.printf("XTwin Doctor --fix (%s)\n", cfg.WorkspaceRoot)

	// Surface any non-healthy doctor checks first so operators see full context.
	for _, chk := range initialSummary.Checks {
		if chk.State == sdk.HealthWarning || chk.State == sdk.HealthDanger {
			prompter.printf("  [%s] %s: %s\n", chk.State, chk.Name, chk.Detail)
			if chk.ActionHint != "" {
				prompter.printf("       Hint: %s\n", chk.ActionHint)
			}
		}
	}

	actionable := make([]capabilities.Status, 0, len(capReport.Capabilities))
	for _, st := range capReport.Capabilities {
		if (st.State == capabilities.StateEnabled && !st.Healthy) || st.State == capabilities.StateMissingPrereq {
			actionable = append(actionable, st)
		}
	}

	if len(actionable) == 0 {
		prompter.writeln("All capabilities are healthy, ready, or explicitly dismissed. Nothing to fix.")
		return response.OK(ctx, map[string]any{
			"workspace":        cfg.WorkspaceRoot,
			"fixed":            []string{},
			"skipped":          []string{},
			"dismissed":        []string{},
			"env_keys_updated": []string{},
			"summary":          initialSummary,
		})
	}

	localPath := filepath.Join(filepath.Dir(cfg.ConfigPath), localOverlayFileName)
	overlay, err := loadLocalOverlayDoc(localPath)
	if err != nil {
		return err
	}
	envPath := filepath.Join(cfg.WorkspaceRoot, dotEnvFileName)

	dismissedList := append([]string(nil), cfg.Capabilities.Dismissed...)
	overlayDirty := false
	envUpdates := make(map[string]string)
	var fixedIDs, skippedIDs, dismissedIDs []string

	for idx, st := range actionable {
		prompter.writeln("")
		prompter.printf("[%d/%d] %s (%s) — state=%s\n", idx+1, len(actionable), st.Name, st.ID, st.State)
		if st.HealthDetail != "" {
			prompter.printf("  Detail: %s\n", st.HealthDetail)
		}
		if len(st.MissingCLIs) > 0 {
			prompter.printf("  Missing CLI: %s\n", strings.Join(st.MissingCLIs, " or "))
		}
		if len(st.MissingEnvVars) > 0 {
			prompter.printf("  Missing env: %s\n", strings.Join(st.MissingEnvVars, ", "))
		}
		if st.InstallHint != "" {
			prompter.printf("  Hint: %s\n", st.InstallHint)
		}
		prompter.writeln("  Choose an action:")
		prompter.writeln("    1) Configure now")
		prompter.writeln("    2) Skip for now")
		prompter.writeln("    3) Explicitly dismiss (write to capabilities.dismissed in config.local.yaml)")

		choice, askErr := prompter.askLine("Action [1-3 or c/s/d, default: 2]", "2")
		if askErr != nil {
			return askErr
		}

		switch parseDoctorFixChoice(choice) {
		case prereqActionConfigure:
			configured, cfgErr := doctorFixConfigureOne(prompter, cfg, overlay, st, envUpdates)
			if cfgErr != nil {
				return cfgErr
			}
			if configured {
				dismissedList = removeStringFold(dismissedList, st.ID)
				overlay.setStringList([]string{"capabilities", "dismissed"}, dismissedList)
				overlayDirty = true
				fixedIDs = appendUniqueString(fixedIDs, st.ID)
			} else {
				skippedIDs = appendUniqueString(skippedIDs, st.ID)
			}

		case prereqActionDismiss:
			applyCapabilityDisableOverlay(cfg, overlay, st.ID)
			dismissedList = appendUniqueString(dismissedList, st.ID)
			overlay.setStringList([]string{"capabilities", "dismissed"}, dismissedList)
			overlayDirty = true
			dismissedIDs = appendUniqueString(dismissedIDs, st.ID)

		default:
			skippedIDs = appendUniqueString(skippedIDs, st.ID)
		}
	}

	var updatedEnvKeys []string
	if len(envUpdates) > 0 {
		updatedEnvKeys, err = upsertDotEnvFile(envPath, envUpdates)
		if err != nil {
			return err
		}
	}
	if overlayDirty {
		if err := overlay.saveAtomic(localPath); err != nil {
			return err
		}
	}

	finalSummary, err := a.runOnboardDoctorVerification(ctx, cfg.WorkspaceRoot)
	if err != nil {
		return err
	}

	return response.OK(ctx, map[string]any{
		"workspace":        cfg.WorkspaceRoot,
		"fixed":            nonNilStrings(fixedIDs),
		"skipped":          nonNilStrings(skippedIDs),
		"dismissed":        nonNilStrings(dismissedIDs),
		"env_keys_updated": nonNilStrings(updatedEnvKeys),
		"overlay_path":     localPath,
		"summary":          finalSummary,
	})
}

func doctorFixConfigureOne(p *terminalPrompter, cfg *config.Config, overlay *localOverlayDoc, st capabilities.Status, envUpdates map[string]string) (bool, error) {
	if len(st.MissingCLIs) > 0 {
		p.printf("  Install instructions: %s\n", st.InstallHint)
		p.writeln("  XTwin never installs system packages silently.")
		confirm, err := p.askLine("Enable config overlay anyway after confirming manual CLI install? [y/N]", "n")
		if err != nil {
			return false, err
		}
		if !isYesChoice(confirm) {
			return false, nil
		}
	}

	enteredAnyEnv := false
	for _, envKey := range st.MissingEnvVars {
		val, err := p.askLine(fmt.Sprintf("Enter value for %s to save in .env (0600), or press Enter to skip", envKey), "")
		if err != nil {
			return false, err
		}
		if strings.TrimSpace(val) != "" {
			envUpdates[envKey] = strings.TrimSpace(val)
			enteredAnyEnv = true
			p.printf("  -> Queued %s for .env (mode 0600, value hidden).\n", envKey)
		}
	}
	if len(st.MissingEnvVars) > 0 && !enteredAnyEnv {
		return false, nil
	}

	if err := applyCapabilityEnableOverlay(cfg, overlay, st.ID, enableOptions{}); err != nil {
		p.printf("  Could not auto-configure %s: %s\n", st.ID, err.Error())
		return false, nil
	}
	return true, nil
}

func parseDoctorFixChoice(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "c", prereqActionConfigure, doctorFixFlagName:
		return prereqActionConfigure
	case "3", "d", prereqActionDismiss, "disable":
		return prereqActionDismiss
	default:
		return prereqActionLeavePending
	}
}

func parseEnvPairs(rawPairs []string) (map[string]string, error) {
	out := make(map[string]string, len(rawPairs))
	for _, pair := range rawPairs {
		k, v, ok := strings.Cut(pair, "=")
		if !ok {
			return nil, errcode.ErrParamInvalid.
				WithMsg("invalid --env flag format (expected KEY=VALUE)").
				WithHint("pass --env KEY=VALUE (e.g. --env TELEGRAM_BOT_TOKEN=<token>)")
		}
		k = strings.TrimSpace(k)
		if !isValidEnvKeyName(k) {
			return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid environment variable key %q", k))
		}
		if strings.ContainsAny(v, "\r\n\x00") {
			return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("value for %s must not contain newline or NUL characters", k))
		}
		out[k] = v
	}
	return out, nil
}

func hasLocalVaultConfigured(cfg *config.Config) bool {
	if cfg == nil {
		return false
	}
	for _, v := range cfg.Knowledge.Vaults {
		mode := strings.ToLower(strings.TrimSpace(v.Mode))
		if mode == "" || mode == config.VaultModeLocal {
			return true
		}
	}
	return false
}

func hasGitVaultConfigured(cfg *config.Config) bool {
	if cfg == nil {
		return false
	}
	for _, v := range cfg.Knowledge.Vaults {
		if strings.EqualFold(strings.TrimSpace(v.Mode), config.VaultModeGit) {
			return true
		}
	}
	return false
}

func appendUniqueEnvKey(keys []string, key string) []string {
	for _, k := range keys {
		if k == key {
			return keys
		}
	}
	return append(keys, key)
}

func parseDotEnvMap(path string) map[string]string {
	out := make(map[string]string)
	raw, err := os.ReadFile(path) // #nosec G304 -- workspace-scoped .env file
	if err != nil {
		return out
	}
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
			out[k] = v
		}
	}
	return out
}

func buildWorkspaceEnvLookup(wsRoot string, base func(string) (string, bool)) func(string) (string, bool) {
	if base == nil {
		base = os.LookupEnv
	}
	dotEnv := parseDotEnvMap(filepath.Join(wsRoot, dotEnvFileName))
	return func(key string) (string, bool) {
		if v, ok := dotEnv[key]; ok && strings.TrimSpace(v) != "" {
			return v, true
		}
		return base(key)
	}
}

func loadLocalOverlayDoc(path string) (*localOverlayDoc, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return newEmptyLocalOverlayDoc(), nil
		}
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("failed inspecting %s: %v", path, err)).Wrap(err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("refusing to edit symlinked overlay %s", path))
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- Lstat-verified workspace config.local.yaml
	if err != nil {
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("failed reading %s: %v", path, err)).Wrap(err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("invalid YAML in %s: %v", path, err)).Wrap(err)
	}
	if doc.Kind == 0 || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return newEmptyLocalOverlayDoc(), nil
	}
	return &localOverlayDoc{doc: doc}, nil
}

func (d *localOverlayDoc) setFloat(path []string, value float64) {
	d.setNode(path, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!float", Value: strconv.FormatFloat(value, 'f', -1, 64)})
}
