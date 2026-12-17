package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/double12gzh/xtwin/internal/capabilities"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/discovery"
	"github.com/double12gzh/xtwin/internal/doctor"
	"github.com/double12gzh/xtwin/internal/runtime"
	"github.com/double12gzh/xtwin/internal/service"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/response"
)

const (
	presetRDTeam         = "rd-team"
	localOverlayFileName = "config.local.yaml"
	dotEnvFileName       = ".env"

	defaultOpenAIModel   = "gpt-4o-mini"
	defaultLocalVaultDir = "./vault"

	envKeyOpenAI   = "OPENAI_API_KEY"     //nolint:gosec // G101: environment variable name, not a secret
	envKeyTelegram = "TELEGRAM_BOT_TOKEN" //nolint:gosec // G101: environment variable name, not a secret
	envKeyGitHub   = "GITHUB_TOKEN"       //nolint:gosec // G101: environment variable name, not a secret
	envKeyGitCode  = "GITCODE_TOKEN"      //nolint:gosec // G101: environment variable name, not a secret
	envKeyGitLab   = "GITLAB_TOKEN"       //nolint:gosec // G101: environment variable name, not a secret

	execChoiceEcho    = "echo"
	execChoiceOpenAI  = "openai"
	execChoiceACP     = "acp"
	execChoicePi      = "pi"
	execChoiceMultica = "multica"
	execChoiceOrca    = "orca"

	channelKeyWeb      = "web"
	channelKeyTelegram = "telegram"
	channelKeyFeishu   = "feishu"
	channelKeyDingTalk = "dingtalk"

	prereqActionConfigure    = "configure"
	prereqActionLeavePending = "leave_pending"
	prereqActionDismiss      = "dismiss"
)

var (
	interactiveIn        io.Reader = os.Stdin
	interactiveOut       io.Writer = os.Stderr
	interactiveTTYCheck            = isReaderTTY
	interactiveProbeOpts           = capabilities.ProbeOptions{}
)

type interactiveIO struct {
	In        io.Reader
	Out       io.Writer
	IsTTY     func(io.Reader) bool
	ProbeOpts capabilities.ProbeOptions
}

func currentInteractiveIO() interactiveIO {
	in := interactiveIn
	if in == nil {
		in = os.Stdin
	}
	out := interactiveOut
	if out == nil {
		out = os.Stderr
	}
	ttyFn := interactiveTTYCheck
	if ttyFn == nil {
		ttyFn = isReaderTTY
	}
	return interactiveIO{
		In:        in,
		Out:       out,
		IsTTY:     ttyFn,
		ProbeOpts: interactiveProbeOpts,
	}
}

func (ioCfg interactiveIO) checkTTY() bool {
	if ioCfg.IsTTY == nil {
		return isReaderTTY(ioCfg.In)
	}
	return ioCfg.IsTTY(ioCfg.In)
}

func isReaderTTY(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok || f == nil {
		return false
	}
	return isatty.IsTerminal(f.Fd()) || isatty.IsCygwinTerminal(f.Fd())
}

type onboardOptions struct {
	Preset         string
	PresetExplicit bool
	Dir            string
	Name           string
	Force          bool
	AllowTCCSource bool
}

type onboardState struct {
	preset         string
	workspaceName  string
	absDir         string
	tccPaths       []string
	executorType   string
	enabledCaps    []string
	pendingCaps    []string
	dismissedCaps  []string
	envUpdates     map[string]string
	overlay        *localOverlayDoc
	vaultDirsToMk  []string
	createdFiles   []string
	envKeysWritten []string
}

func (s *onboardState) addEnabled(id string) {
	s.enabledCaps = appendUniqueString(s.enabledCaps, id)
	s.pendingCaps = removeStringFold(s.pendingCaps, id)
	s.dismissedCaps = removeStringFold(s.dismissedCaps, id)
}

func (s *onboardState) addPending(id string) {
	s.pendingCaps = appendUniqueString(s.pendingCaps, id)
}

func (s *onboardState) addDismissed(id string) {
	s.dismissedCaps = appendUniqueString(s.dismissedCaps, id)
	s.pendingCaps = removeStringFold(s.pendingCaps, id)
}

func (a *app) newOnboardCmd() *cobra.Command {
	var opts onboardOptions
	cmd := &cobra.Command{
		Use:   "onboard",
		Short: "Interactive scenario-driven setup wizard for a new XTwin workspace",
		RunE: func(cmd *cobra.Command, _ []string) error {
			opts.PresetExplicit = cmd.Flags().Changed("preset")
			return a.runOnboard(cmd, opts)
		},
	}
	cmd.Flags().StringVar(&opts.Preset, "preset", "", "Default workspace scenario: solo | team | rd-team")
	cmd.Flags().StringVar(&opts.Dir, "dir", "", "Target directory for the new workspace (defaults to ~/.xtwin/<name>)")
	cmd.Flags().StringVar(&opts.Name, "name", "", "Workspace name under ~/.xtwin/<name> (defaults to preset name)")
	cmd.Flags().BoolVar(&opts.Force, "force", false, "Overwrite existing config.yaml if present")
	cmd.Flags().BoolVar(&opts.AllowTCCSource, "allow-tcc-source", false, "Allow initializing inside a macOS TCC-protected directory as a Git SSOT source")
	return cmd
}

func (a *app) runOnboard(cmd *cobra.Command, opts onboardOptions) error {
	return a.runOnboardWithIO(cmd.Context(), opts, currentInteractiveIO())
}

func (a *app) runOnboardWithIO(ctx context.Context, opts onboardOptions, ioCfg interactiveIO) error {
	if !ioCfg.checkTTY() {
		return errcode.ErrParamInvalid.
			WithMsg("interactive onboarding requires a terminal (TTY)").
			WithHint("run 'xtwin onboard' in an interactive terminal, or use non-interactive 'xtwin init --preset solo --name <name>'")
	}

	prompter := newTerminalPrompter(ioCfg.In, ioCfg.Out)
	state := &onboardState{
		executorType: execChoiceEcho,
		envUpdates:   make(map[string]string),
		overlay:      newEmptyLocalOverlayDoc(),
	}

	prompter.writeln("")
	prompter.writeln("Welcome to XTwin Setup — let's create a ready-to-run AI Twin workspace.")
	prompter.writeln("Press Enter to accept the default value shown in brackets.")

	// Step 1: Choose scenario preset & workspace location (with macOS TCC guard).
	if err := onboardStepPresetAndLocation(prompter, a.workspaceDir, opts, state); err != nil {
		return err
	}

	// Step 2: Host Day-0 capability probe & 4-state readiness matrix.
	probeReport := capabilities.Probe(ctx, nil, ioCfg.ProbeOpts)
	prompter.writeln("")
	prompter.writeln("Step 2/4 — Host Capability Readiness")
	renderCapabilityMatrix(ioCfg.Out, probeReport)

	// Step 3: Choose AI Brain / Executor.
	if err := onboardStepExecutor(prompter, probeReport, state); err != nil {
		return err
	}

	// Step 4: Choose Channels & Optional Features.
	if err := onboardStepChannels(prompter, probeReport, state); err != nil {
		return err
	}
	if err := onboardStepOptionalFeatures(prompter, probeReport, state); err != nil {
		return err
	}

	// Step 5: Atomically write files, register default workspace, and run doctor verification.
	return a.finalizeOnboard(ctx, prompter, opts, state)
}

func onboardStepPresetAndLocation(p *terminalPrompter, flagWorkspace string, opts onboardOptions, state *onboardState) error {
	p.writeln("")
	p.writeln("Step 1/4 — Choose Workspace Scenario & Location")
	p.writeln("  1) solo    — Personal AI Twin (1 personal assistant, auto mode, zero middleware)")
	p.writeln("  2) team    — Multi-Agent Workforce (front-desk triage + specialist worker, manual approval gate)")
	p.writeln("  3) rd-team — R&D Engineering Team (triage, PM coordinator, dev, QA + Git repo workflows)")

	defaultPreset := strings.ToLower(strings.TrimSpace(opts.Preset))
	if defaultPreset == "" {
		defaultPreset = config.PresetSolo
	}
	if defaultPreset != config.PresetSolo && defaultPreset != config.PresetTeam && defaultPreset != presetRDTeam {
		return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported preset %q (expected solo, team, or rd-team)", opts.Preset))
	}

	presetChoice, err := p.askLine(fmt.Sprintf("Scenario [1-3 or solo/team/rd-team, default: %s]", defaultPreset), defaultPreset)
	if err != nil {
		return err
	}
	chosenPreset, err := parsePresetChoice(presetChoice)
	if err != nil {
		return err
	}
	state.preset = chosenPreset

	defaultName := strings.TrimSpace(opts.Name)
	if defaultName == "" {
		defaultName = chosenPreset
	}
	wsName, err := p.askLine(fmt.Sprintf("Workspace name (default path: ~/.xtwin/<name>) [default: %s]", defaultName), defaultName)
	if err != nil {
		return err
	}
	wsName = strings.TrimSpace(wsName)
	if err := validateInitWorkspaceName(wsName); err != nil {
		return err
	}
	state.workspaceName = wsName

	homeDir, _ := initUserHomeDir()
	homeDir = strings.TrimSpace(homeDir)

	targetDir, err := resolveInitTargetDir(opts.Dir, flagWorkspace, os.Getenv("XTWIN_WORKSPACE"), wsName, true, homeDir)
	if err != nil {
		return err
	}
	absDir, err := filepath.Abs(targetDir)
	if err != nil {
		return errcode.ErrParamInvalid.Wrap(err)
	}

	tccPaths := service.CheckMacOSTCCPathsForOS(initGOOS, homeDir, absDir)
	if len(tccPaths) > 0 && !opts.AllowTCCSource {
		return errcode.ErrParamInvalid.
			WithMsg(fmt.Sprintf("refusing to initialize workspace inside macOS TCC-protected path %s (launchd agents fail with EX_NOPERM (126))", absDir)).
			WithHint(fmt.Sprintf("initialize under ~/.xtwin/%s instead (e.g. 'xtwin onboard --preset %s --name %s'), or pass --allow-tcc-source if this directory is only a Git SSOT source for 'xtwin workspace publish'", wsName, chosenPreset, wsName))
	}
	state.tccPaths = tccPaths

	cfgFile := filepath.Join(absDir, "config.yaml")
	if !opts.Force {
		if _, statErr := os.Stat(cfgFile); statErr == nil {
			return errcode.ErrParamInvalid.
				WithMsg(fmt.Sprintf("workspace already exists at %s", cfgFile)).
				WithHint("pass --force to overwrite, choose another --name, or specify --dir")
		}
	}

	state.absDir = absDir
	p.printf("  -> Target workspace directory: %s\n", absDir)
	return nil
}

func parsePresetChoice(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", config.PresetSolo:
		return config.PresetSolo, nil
	case "2", config.PresetTeam:
		return config.PresetTeam, nil
	case "3", presetRDTeam, "rd_team", "rd":
		return presetRDTeam, nil
	default:
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported preset %q (expected 1/solo, 2/team, or 3/rd-team)", raw))
	}
}

func renderCapabilityMatrix(w io.Writer, rep capabilities.Report) {
	groupLabels := map[capabilities.Group]string{
		capabilities.GroupExecutors:    "AI Brains / Executors",
		capabilities.GroupChannels:     "Chat Channels & Console",
		capabilities.GroupKnowledge:    "Knowledge & Memory",
		capabilities.GroupIntegrations: "Developer & Tool Integrations",
		capabilities.GroupGovernance:   "Safety & Governance",
	}

	for _, grp := range capabilities.AllGroups() {
		items := rep.FilterByGroup(grp)
		if len(items) == 0 {
			continue
		}
		label := groupLabels[grp]
		if label == "" {
			label = string(grp)
		}
		_, _ = fmt.Fprintf(w, "\n  %s:\n", label)
		for _, st := range items {
			badge := fmt.Sprintf("[%s]", st.State)
			extra := capabilityShortNote(st)
			if extra != "" {
				_, _ = fmt.Fprintf(w, "    %-22s %-34s (%s) — %s\n", badge, st.Name, st.ID, extra)
			} else {
				_, _ = fmt.Fprintf(w, "    %-22s %-34s (%s)\n", badge, st.Name, st.ID)
			}
		}
	}
	_, _ = fmt.Fprintf(w, "\n  Summary: %d enabled, %d ready, %d missing_prereq, %d explicitly_disabled (total %d)\n",
		rep.Summary.Enabled,
		rep.Summary.Ready,
		rep.Summary.MissingPrereq,
		rep.Summary.ExplicitlyDisabled,
		rep.Summary.Total,
	)
}

func capabilityShortNote(st capabilities.Status) string {
	switch st.State {
	case capabilities.StateEnabled:
		if st.Healthy {
			return st.HealthDetail
		}
		if st.HealthDetail != "" {
			return "attention needed: " + st.HealthDetail
		}
		return "enabled (check prerequisites)"
	case capabilities.StateReady:
		if detected := detectedCLINames(st.DetectedCLIs); len(detected) > 0 {
			return "detected: " + strings.Join(detected, ", ")
		}
		return "ready to turn on"
	case capabilities.StateMissingPrereq:
		var parts []string
		if len(st.MissingCLIs) > 0 {
			parts = append(parts, "needs CLI: "+strings.Join(st.MissingCLIs, " or "))
		}
		if len(st.MissingEnvVars) > 0 {
			parts = append(parts, "needs env: "+strings.Join(st.MissingEnvVars, " / "))
		}
		return strings.Join(parts, "; ")
	case capabilities.StateExplicitlyDisabled:
		return "dismissed"
	default:
		return ""
	}
}

func detectedCLINames(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	names := make([]string, 0, len(m))
	for k, ok := range m {
		if ok {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	return names
}

type executorOption struct {
	key     string
	capID   string
	label   string
	status  capabilities.Status
	isLocal bool
}

func onboardStepExecutor(p *terminalPrompter, rep capabilities.Report, state *onboardState) error {
	p.writeln("")
	p.writeln("Step 3/4 — Choose Primary AI Brain (Executor)")

	lookup := func(id string) capabilities.Status {
		st, _ := rep.Find(id)
		return st
	}
	options := []executorOption{
		{key: execChoiceOpenAI, capID: capabilities.IDExecutorOpenAI, label: "OpenAI-Compatible LLM (OpenAI, DeepSeek, or local Ollama)", status: lookup(capabilities.IDExecutorOpenAI)},
		{key: execChoiceACP, capID: capabilities.IDExecutorACP, label: "Coding Agents via ACP (Claude Code / Codex / Gemini CLI)", status: lookup(capabilities.IDExecutorACP), isLocal: true},
		{key: execChoicePi, capID: capabilities.IDExecutorPi, label: "Pi / Oh-My-Pi Headless Agent", status: lookup(capabilities.IDExecutorPi), isLocal: true},
		{key: execChoiceMultica, capID: capabilities.IDExecutorMultica, label: "Multica Multi-Agent Orchestrator", status: lookup(capabilities.IDExecutorMultica), isLocal: true},
		{key: execChoiceOrca, capID: capabilities.IDExecutorOrca, label: "Orca Worktree Agent", status: lookup(capabilities.IDExecutorOrca), isLocal: true},
		{key: execChoiceEcho, capID: "", label: "Local Test Mode (echo — zero API key required)", status: capabilities.Status{State: capabilities.StateReady}},
	}

	defaultChoice := execChoiceEcho
	for _, opt := range options {
		if opt.capID != "" && opt.status.State == capabilities.StateReady {
			defaultChoice = opt.key
			break
		}
	}

	for i, opt := range options {
		note := capabilityShortNote(opt.status)
		if note != "" {
			p.printf("  %d) %-8s — %s [%s: %s]\n", i+1, opt.key, opt.label, opt.status.State, note)
		} else {
			p.printf("  %d) %-8s — %s [%s]\n", i+1, opt.key, opt.label, opt.status.State)
		}
	}

	raw, err := p.askLine(fmt.Sprintf("Executor [1-%d or name, default: %s]", len(options), defaultChoice), defaultChoice)
	if err != nil {
		return err
	}
	selected, err := parseExecutorChoice(raw, options)
	if err != nil {
		return err
	}

	switch selected.key {
	case execChoiceEcho:
		state.executorType = execChoiceEcho
		state.overlay.setScalar([]string{"executor", "type"}, execChoiceEcho)
		return nil

	case execChoiceOpenAI:
		return onboardConfigureOpenAI(p, selected.status, state)

	default:
		return onboardConfigureLocalAgentExecutor(p, selected, state)
	}
}

func parseExecutorChoice(raw string, options []executorOption) (executorOption, error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if idx, err := strconv.Atoi(trimmed); err == nil && idx >= 1 && idx <= len(options) {
		return options[idx-1], nil
	}
	for _, opt := range options {
		if trimmed == opt.key || (opt.capID != "" && trimmed == opt.capID) {
			return opt, nil
		}
	}
	return executorOption{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported executor choice %q", raw))
}

func onboardConfigureOpenAI(p *terminalPrompter, st capabilities.Status, state *onboardState) error {
	baseURL, err := p.askLine(fmt.Sprintf("API Base URL (use http://127.0.0.1:11434/v1 for local Ollama) [default: %s]", defaultOpenAIBaseURL), defaultOpenAIBaseURL)
	if err != nil {
		return err
	}
	model, err := p.askLine(fmt.Sprintf("Model name [default: %s]", defaultOpenAIModel), defaultOpenAIModel)
	if err != nil {
		return err
	}
	apiKeyEnv, err := p.askLine(fmt.Sprintf("API key environment variable name [default: %s]", envKeyOpenAI), envKeyOpenAI)
	if err != nil {
		return err
	}
	apiKeyEnv = strings.TrimSpace(apiKeyEnv)
	if apiKeyEnv == "" {
		apiKeyEnv = envKeyOpenAI
	}
	if !isValidEnvKeyName(apiKeyEnv) {
		return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid environment variable name %q", apiKeyEnv))
	}

	isLocal := isLocalOpenAIURL(baseURL)
	hasKey := st.EnvPresent[apiKeyEnv] || strings.TrimSpace(os.Getenv(apiKeyEnv)) != ""
	if !isLocal && !hasKey {
		p.printf("  %s is not currently set in your environment.\n", apiKeyEnv)
		secretVal, readErr := p.askLine(fmt.Sprintf("Enter value for %s to save in .env (0600), or press Enter to skip", apiKeyEnv), "")
		if readErr != nil {
			return readErr
		}
		if strings.TrimSpace(secretVal) != "" {
			state.envUpdates[apiKeyEnv] = strings.TrimSpace(secretVal)
			p.printf("  -> Will store %s in .env (mode 0600, value hidden).\n", apiKeyEnv)
		} else {
			action, actErr := promptMissingPrereqFallback(p, st.Name, st.InstallHint, "fallback to echo test mode and dismiss OpenAI")
			if actErr != nil {
				return actErr
			}
			if action == prereqActionDismiss {
				state.executorType = execChoiceEcho
				state.overlay.setScalar([]string{"executor", "type"}, execChoiceEcho)
				state.addDismissed(capabilities.IDExecutorOpenAI)
				return nil
			}
			state.addPending(capabilities.IDExecutorOpenAI)
		}
	}

	state.executorType = execChoiceOpenAI
	state.overlay.setScalar([]string{"executor", "type"}, execChoiceOpenAI)
	state.overlay.setScalar([]string{"executor", "base_url"}, strings.TrimSpace(baseURL))
	state.overlay.setScalar([]string{"executor", "model"}, strings.TrimSpace(model))
	state.overlay.setScalar([]string{"executor", "api_key_env"}, apiKeyEnv)
	state.addEnabled(capabilities.IDExecutorOpenAI)
	return nil
}

func onboardConfigureLocalAgentExecutor(p *terminalPrompter, opt executorOption, state *onboardState) error {
	if opt.status.State == capabilities.StateMissingPrereq {
		action, err := promptMissingCLIAction(p, opt.status)
		if err != nil {
			return err
		}
		switch action {
		case prereqActionLeavePending:
			state.executorType = execChoiceEcho
			state.overlay.setScalar([]string{"executor", "type"}, execChoiceEcho)
			state.addPending(opt.capID)
			return nil
		case prereqActionDismiss:
			state.executorType = execChoiceEcho
			state.overlay.setScalar([]string{"executor", "type"}, execChoiceEcho)
			state.addDismissed(opt.capID)
			return nil
		}
	}

	state.executorType = opt.key
	state.overlay.setScalar([]string{"executor", "type"}, opt.key)
	state.overlay.setBool([]string{"executors", opt.key, "enabled"}, true)
	if detected := detectedCLINames(opt.status.DetectedCLIs); len(detected) > 0 && (opt.key == execChoiceACP || opt.key == execChoicePi) {
		state.overlay.setScalar([]string{"executors", opt.key, "cli_bin"}, detected[0])
	}
	state.addEnabled(opt.capID)
	return nil
}

func onboardStepChannels(p *terminalPrompter, rep capabilities.Report, state *onboardState) error {
	p.writeln("")
	p.writeln("Step 4/4 — Choose Channels & Optional Features")
	p.writeln("  Channels (enter comma-separated numbers or names, or 'none'):")

	channelChoices := []struct {
		key   string
		capID string
		label string
	}{
		{key: channelKeyWeb, capID: capabilities.IDChannelWeb, label: "Embedded Web Console (browser dashboard)"},
		{key: channelKeyTelegram, capID: capabilities.IDChannelTelegram, label: "Telegram Bot (chat & mobile approvals)"},
		{key: channelKeyFeishu, capID: capabilities.IDChannelFeishu, label: "Feishu / Lark (group mentions & interactive cards)"},
		{key: channelKeyDingTalk, capID: capabilities.IDChannelDingTalk, label: "DingTalk (group chats & AI cards)"},
	}

	for i, ch := range channelChoices {
		st, _ := rep.Find(ch.capID)
		p.printf("    %d) %-9s — %s [%s]\n", i+1, ch.key, ch.label, st.State)
	}

	raw, err := p.askLine("Select channels [default: 1 (web)]", "1")
	if err != nil {
		return err
	}
	selectedKeys := parseMultiChoice(raw, []string{channelKeyWeb, channelKeyTelegram, channelKeyFeishu, channelKeyDingTalk})

	for _, key := range selectedKeys {
		switch key {
		case channelKeyWeb:
			state.overlay.setBool([]string{"web", "enabled"}, true)
			state.addEnabled(capabilities.IDChannelWeb)

		case channelKeyTelegram:
			st, _ := rep.Find(capabilities.IDChannelTelegram)
			if err := onboardConfigureEnvBackedCapability(p, st, envKeyTelegram, func() {
				state.overlay.setBool([]string{"channels", channelKeyTelegram, "enabled"}, true)
				state.overlay.setScalar([]string{"channels", channelKeyTelegram, "token_env"}, envKeyTelegram)
			}, state); err != nil {
				return err
			}

		case channelKeyFeishu:
			st, _ := rep.Find(capabilities.IDChannelFeishu)
			if err := onboardConfigureCLIBackedCapability(p, st, func() {
				state.overlay.setBool([]string{"channels", channelKeyFeishu, "enabled"}, true)
			}, state); err != nil {
				return err
			}

		case channelKeyDingTalk:
			st, _ := rep.Find(capabilities.IDChannelDingTalk)
			if err := onboardConfigureCLIBackedCapability(p, st, func() {
				state.overlay.setBool([]string{"channels", channelKeyDingTalk, "enabled"}, true)
			}, state); err != nil {
				return err
			}
		}
	}
	return nil
}

func onboardStepOptionalFeatures(p *terminalPrompter, rep capabilities.Report, state *onboardState) error {
	p.writeln("")
	p.writeln("  Optional Features (enter comma-separated numbers or names, or Enter to skip):")

	featureChoices := []struct {
		key   string
		capID string
		label string
	}{
		{key: "kb", capID: capabilities.IDKnowledgeLocalVault, label: "Local Knowledge Vault (Markdown / Obsidian notes)"},
		{key: "forge", capID: capabilities.IDIntegrationForge, label: "Git Forge (GitHub / GitCode / GitLab PRs & issues)"},
		{key: "mcp", capID: capabilities.IDIntegrationMCP, label: "MCP Tool Servers (external stdio or HTTP tools)"},
	}
	for i, feat := range featureChoices {
		st, _ := rep.Find(feat.capID)
		p.printf("    %d) %-6s — %s [%s]\n", i+1, feat.key, feat.label, st.State)
	}

	raw, err := p.askLine("Select optional features [default: none]", "none")
	if err != nil {
		return err
	}
	selected := parseMultiChoice(raw, []string{"kb", "forge", "mcp"})

	for _, key := range selected {
		switch key {
		case "kb":
			vaultPath, askErr := p.askLine(fmt.Sprintf("Local knowledge vault path [default: %s]", defaultLocalVaultDir), defaultLocalVaultDir)
			if askErr != nil {
				return askErr
			}
			vaultPath = strings.TrimSpace(vaultPath)
			if vaultPath == "" {
				vaultPath = defaultLocalVaultDir
			}
			state.overlay.setBool([]string{"knowledge", "enabled"}, true)
			state.overlay.setLocalVault(vaultPath)
			state.vaultDirsToMk = append(state.vaultDirsToMk, vaultPath)
			state.addEnabled(capabilities.IDKnowledgeLocalVault)

		case "forge":
			if err := onboardConfigureForge(p, rep, state); err != nil {
				return err
			}

		case "mcp":
			if err := onboardConfigureMCP(p, state); err != nil {
				return err
			}
		}
	}
	return nil
}

func onboardConfigureForge(p *terminalPrompter, rep capabilities.Report, state *onboardState) error {
	st, _ := rep.Find(capabilities.IDIntegrationForge)
	provider, err := p.askLine("Git forge provider [github/gitcode/gitlab, default: github]", config.ForgeGitHub)
	if err != nil {
		return err
	}
	provider = strings.ToLower(strings.TrimSpace(provider))
	tokenEnv := envKeyGitHub
	switch provider {
	case config.ForgeGitCode:
		tokenEnv = envKeyGitCode
	case config.ForgeGitLab:
		tokenEnv = envKeyGitLab
	default:
		provider = config.ForgeGitHub
		tokenEnv = envKeyGitHub
	}

	repoSlug, err := p.askLine("Repository (owner/repo) [default: your-org/sample-service]", "your-org/sample-service")
	if err != nil {
		return err
	}
	owner, repoName := splitOwnerRepo(repoSlug)

	return onboardConfigureEnvBackedCapability(p, st, tokenEnv, func() {
		state.overlay.setForgeRepo(repoName, provider, owner, repoName, tokenEnv)
	}, state)
}

func onboardConfigureMCP(p *terminalPrompter, state *onboardState) error {
	srvName, err := p.askLine("MCP server name (press Enter to leave pending)", "")
	if err != nil {
		return err
	}
	srvName = strings.TrimSpace(srvName)
	if srvName == "" {
		state.addPending(capabilities.IDIntegrationMCP)
		return nil
	}
	transport, err := p.askLine("MCP transport [stdio/http, default: stdio]", "stdio")
	if err != nil {
		return err
	}
	transport = strings.ToLower(strings.TrimSpace(transport))
	if transport == "http" {
		rawURL, urlErr := p.askLine("MCP server HTTP URL", "")
		if urlErr != nil {
			return urlErr
		}
		if strings.TrimSpace(rawURL) == "" {
			state.addPending(capabilities.IDIntegrationMCP)
			return nil
		}
		state.overlay.appendMCPServer(config.MCPServerConfig{
			Name:      srvName,
			Transport: "http",
			URL:       strings.TrimSpace(rawURL),
		})
		state.addEnabled(capabilities.IDIntegrationMCP)
		return nil
	}

	rawCmd, cmdErr := p.askLine("MCP stdio command (space-separated, e.g. npx @modelcontextprotocol/server-filesystem .)", "")
	if cmdErr != nil {
		return cmdErr
	}
	parts := strings.Fields(rawCmd)
	if len(parts) == 0 {
		state.addPending(capabilities.IDIntegrationMCP)
		return nil
	}
	state.overlay.appendMCPServer(config.MCPServerConfig{
		Name:      srvName,
		Transport: "stdio",
		Command:   parts,
	})
	state.addEnabled(capabilities.IDIntegrationMCP)
	return nil
}

func onboardConfigureEnvBackedCapability(p *terminalPrompter, st capabilities.Status, envKey string, enableFn func(), state *onboardState) error {
	present := st.EnvPresent[envKey] || strings.TrimSpace(os.Getenv(envKey)) != ""
	if !present {
		p.printf("\n  %s requires %s.\n", st.Name, envKey)
		if st.InstallHint != "" {
			p.printf("  Setup instructions: %s\n", st.InstallHint)
		}
		secretVal, err := p.askLine(fmt.Sprintf("Enter value for %s to save in .env (0600), or press Enter to skip", envKey), "")
		if err != nil {
			return err
		}
		if strings.TrimSpace(secretVal) != "" {
			state.envUpdates[envKey] = strings.TrimSpace(secretVal)
			p.printf("  -> Will store %s in .env (mode 0600, value hidden).\n", envKey)
		} else {
			action, actErr := promptMissingPrereqFallback(p, st.Name, st.InstallHint, "dismiss into capabilities.dismissed")
			if actErr != nil {
				return actErr
			}
			if action == prereqActionDismiss {
				state.addDismissed(st.ID)
				return nil
			}
			state.addPending(st.ID)
			return nil
		}
	}
	enableFn()
	state.addEnabled(st.ID)
	return nil
}

func onboardConfigureCLIBackedCapability(p *terminalPrompter, st capabilities.Status, enableFn func(), state *onboardState) error {
	if st.State == capabilities.StateMissingPrereq {
		action, err := promptMissingCLIAction(p, st)
		if err != nil {
			return err
		}
		switch action {
		case prereqActionLeavePending:
			state.addPending(st.ID)
			return nil
		case prereqActionDismiss:
			state.addDismissed(st.ID)
			return nil
		}
	}
	enableFn()
	state.addEnabled(st.ID)
	return nil
}

func promptMissingCLIAction(p *terminalPrompter, st capabilities.Status) (string, error) {
	p.printf("\n  Prerequisite missing for %s (%s).\n", st.Name, st.ID)
	if len(st.MissingCLIs) > 0 {
		p.printf("  Missing CLI: %s\n", strings.Join(st.MissingCLIs, " or "))
	}
	if st.InstallHint != "" {
		p.printf("  Install instructions: %s\n", st.InstallHint)
	}
	p.writeln("  XTwin never installs system packages silently.")
	p.writeln("  Choose what to do:")
	p.writeln("    1) Skip for now (leave pending — enable later with 'xtwin enable')")
	p.writeln("    2) Explicitly dismiss (hide from readiness prompts)")
	p.writeln("    3) Enable config anyway after confirming you will install the CLI manually")

	choice, err := p.askLine("Choice [1-3, default: 1]", "1")
	if err != nil {
		return "", err
	}
	switch strings.ToLower(strings.TrimSpace(choice)) {
	case "2", "dismiss", "d":
		return prereqActionDismiss, nil
	case "3", "enable", "confirm", "c":
		confirm, confErr := p.askLine("Confirm enabling config before CLI is installed? [y/N]", "n")
		if confErr != nil {
			return "", confErr
		}
		if isYesChoice(confirm) {
			return prereqActionConfigure, nil
		}
		return prereqActionLeavePending, nil
	default:
		return prereqActionLeavePending, nil
	}
}

func promptMissingPrereqFallback(p *terminalPrompter, name, hint, dismissDesc string) (string, error) {
	p.printf("  %s still needs credentials before it is ready.\n", name)
	if hint != "" {
		p.printf("  Hint: %s\n", hint)
	}
	p.writeln("    1) Skip for now (leave pending — configure later with 'xtwin enable' or 'xtwin doctor --fix')")
	p.printf("    2) Explicitly dismiss (%s)\n", dismissDesc)
	choice, err := p.askLine("Choice [1-2, default: 1]", "1")
	if err != nil {
		return "", err
	}
	switch strings.ToLower(strings.TrimSpace(choice)) {
	case "2", "dismiss", "d":
		return prereqActionDismiss, nil
	default:
		return prereqActionLeavePending, nil
	}
}

func (a *app) finalizeOnboard(ctx context.Context, p *terminalPrompter, opts onboardOptions, state *onboardState) error {
	created, err := scaffoldWorkspace(state.absDir, state.preset, state.workspaceName)
	if err != nil {
		return err
	}
	state.createdFiles = append(state.createdFiles, created...)

	for _, relVault := range state.vaultDirsToMk {
		vaultAbs := relVault
		if !filepath.IsAbs(vaultAbs) {
			vaultAbs = filepath.Join(state.absDir, relVault)
		}
		if mkErr := os.MkdirAll(vaultAbs, 0o750); mkErr != nil {
			return errcode.ErrInternal.Wrap(mkErr)
		}
	}

	if len(state.dismissedCaps) > 0 {
		state.overlay.setStringList([]string{"capabilities", "dismissed"}, state.dismissedCaps)
	}

	localPath := filepath.Join(state.absDir, localOverlayFileName)
	if err := state.overlay.saveAtomic(localPath); err != nil {
		return err
	}
	state.createdFiles = appendUniqueString(state.createdFiles, localPath)

	envPath := filepath.Join(state.absDir, dotEnvFileName)
	writtenKeys, err := upsertDotEnvFile(envPath, state.envUpdates)
	if err != nil {
		return err
	}
	state.envKeysWritten = writtenKeys
	state.createdFiles = appendUniqueString(state.createdFiles, envPath)

	homeDir, _ := initUserHomeDir()
	homeDir = strings.TrimSpace(homeDir)
	defaultSet := false
	if shouldPersistDefaultWorkspace(state.absDir, homeDir) {
		if written, defErr := discovery.SetDefaultWorkspaceIfUnset(homeDir, state.absDir); defErr == nil && written {
			defaultSet = true
		}
	}

	docSummary, docErr := a.runOnboardDoctorVerification(ctx, state.absDir)
	if docErr != nil {
		return docErr
	}

	p.writeln("")
	p.printf("Workspace created at %s (preset=%s, executor=%s, doctor=%s).\n",
		state.absDir, state.preset, state.executorType, docSummary.OverallState)

	nextSteps := []string{
		fmt.Sprintf("xtwin doctor --workspace %s", state.absDir),
		fmt.Sprintf("xtwin chat --workspace %s \"Hello XTwin!\"", state.absDir),
	}
	if containsStringFold(state.enabledCaps, capabilities.IDChannelWeb) {
		nextSteps = append(nextSteps, fmt.Sprintf("xtwin serve --workspace %s --web --open", state.absDir))
	}
	if len(state.pendingCaps) > 0 {
		nextSteps = append(nextSteps, fmt.Sprintf("xtwin doctor --fix --workspace %s", state.absDir))
	}

	payload := map[string]any{
		"preset":                 state.preset,
		"workspace":              state.absDir,
		"workspace_name":         state.workspaceName,
		"default_workspace_set":  defaultSet,
		"executor":               state.executorType,
		"enabled_capabilities":   nonNilStrings(state.enabledCaps),
		"pending_capabilities":   nonNilStrings(state.pendingCaps),
		"dismissed_capabilities": nonNilStrings(state.dismissedCaps),
		"env_keys_updated":       nonNilStrings(state.envKeysWritten),
		"files":                  state.createdFiles,
		"doctor": map[string]any{
			"ok":            docSummary.OK,
			"overall_state": docSummary.OverallState,
			"exit_code":     docSummary.ExitCode,
			"checks_count":  len(docSummary.Checks),
		},
		"next_steps": nextSteps,
	}
	if len(state.tccPaths) > 0 && opts.AllowTCCSource {
		payload["tcc_protected_paths"] = state.tccPaths
		payload["tcc_warning"] = "workspace initialized inside a macOS TCC-protected directory as SSOT source; publish to ~/.xtwin/<name> via 'xtwin workspace publish' before running 'xtwin service install'"
	}
	return response.OK(ctx, payload)
}

func (a *app) runOnboardDoctorVerification(ctx context.Context, wsDir string) (doctor.Summary, error) {
	cfg, err := config.LoadIsolated(wsDir, "")
	if err != nil {
		return doctor.Summary{}, err
	}
	rt, err := runtime.Bootstrap(ctx, runtime.Options{
		WorkspaceDir: wsDir,
		Config:       cfg,
		LogLevel:     a.logLevel,
		ConsoleLogs:  false,
		SkipLogger:   true,
	})
	if err != nil {
		return doctor.Summary{}, err
	}
	defer func() { _ = rt.Close() }()
	return doctor.RunWithTools(ctx, rt.Config, rt.Store, rt.Host, rt.Tools), nil
}

// --- Terminal prompt helpers ---

type terminalPrompter struct {
	reader *bufio.Reader
	out    io.Writer
}

func newTerminalPrompter(in io.Reader, out io.Writer) *terminalPrompter {
	return &terminalPrompter{
		reader: bufio.NewReader(in),
		out:    out,
	}
}

func (p *terminalPrompter) writeln(s string) {
	_, _ = fmt.Fprintln(p.out, s)
}

func (p *terminalPrompter) printf(format string, args ...any) {
	_, _ = fmt.Fprintf(p.out, format, args...)
}

func (p *terminalPrompter) askLine(prompt, defaultVal string) (string, error) {
	_, _ = fmt.Fprintf(p.out, "%s: ", prompt)
	line, err := p.reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", errcode.ErrInternal.Wrap(err)
	}
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return defaultVal, nil
	}
	return trimmed, nil
}

func parseMultiChoice(raw string, orderedKeys []string) []string {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" || trimmed == "none" || trimmed == "0" || trimmed == "skip" {
		return nil
	}
	if trimmed == "all" {
		out := make([]string, len(orderedKeys))
		copy(out, orderedKeys)
		return out
	}
	parts := strings.FieldsFunc(trimmed, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t'
	})
	seen := make(map[string]struct{}, len(parts))
	out := make([]string, 0, len(parts))
	for _, tok := range parts {
		var matched string
		if idx, err := strconv.Atoi(tok); err == nil && idx >= 1 && idx <= len(orderedKeys) {
			matched = orderedKeys[idx-1]
		} else {
			for _, k := range orderedKeys {
				if tok == k {
					matched = k
					break
				}
			}
		}
		if matched == "" {
			continue
		}
		if _, dup := seen[matched]; dup {
			continue
		}
		seen[matched] = struct{}{}
		out = append(out, matched)
	}
	return out
}

func isYesChoice(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "y", "yes", metaValueTrue, "1":
		return true
	default:
		return false
	}
}

func splitOwnerRepo(slug string) (string, string) {
	clean := strings.TrimSpace(slug)
	owner, repo, ok := strings.Cut(clean, "/")
	owner = strings.TrimSpace(owner)
	repo = strings.TrimSpace(repo)
	if !ok || owner == "" || repo == "" {
		return "your-org", "sample-service"
	}
	return owner, repo
}

func isLocalOpenAIURL(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(lower, "http://127.0.0.1") ||
		strings.HasPrefix(lower, "http://localhost") ||
		strings.HasPrefix(lower, "http://[::1]")
}

// --- Atomic file, .env, and config.local.yaml overlay helpers ---

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("refusing to overwrite symlink %s", path))
	}
	tmp, err := os.CreateTemp(dir, ".xtwin-tmp-*")
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return errcode.ErrInternal.Wrap(err)
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return errcode.ErrInternal.Wrap(err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return errcode.ErrInternal.Wrap(err)
	}
	if err := tmp.Close(); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	cleanup = false
	return nil
}

var envKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func isValidEnvKeyName(k string) bool {
	return envKeyPattern.MatchString(strings.TrimSpace(k))
}

// upsertDotEnvFile atomically updates or creates a 0600 .env file, returning only sorted updated key names (never values).
func upsertDotEnvFile(path string, updates map[string]string) ([]string, error) {
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("refusing to write symlinked .env file %s", path))
	}

	cleanUpdates := make(map[string]string, len(updates))
	updatedKeys := make([]string, 0, len(updates))
	for rawK, rawV := range updates {
		k := strings.TrimSpace(rawK)
		if !isValidEnvKeyName(k) {
			return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid environment variable key %q", rawK))
		}
		if strings.ContainsAny(rawV, "\r\n\x00") {
			return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("environment variable %s value must not contain newline or NUL characters", k))
		}
		cleanUpdates[k] = rawV
		updatedKeys = append(updatedKeys, k)
	}
	sort.Strings(updatedKeys)

	var existingLines []string
	if raw, err := os.ReadFile(path); err == nil { // #nosec G304 -- workspace-scoped .env file
		existingLines = strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	} else if !os.IsNotExist(err) {
		return nil, errcode.ErrInternal.Wrap(err)
	}

	if len(existingLines) == 0 {
		existingLines = []string{"# XTwin workspace secrets (mode 0600; never commit to git)"}
	}

	written := make(map[string]bool, len(cleanUpdates))
	outLines := make([]string, 0, len(existingLines)+len(cleanUpdates))
	for _, line := range existingLines {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			if k, _, ok := strings.Cut(trimmed, "="); ok {
				k = strings.TrimSpace(k)
				if newVal, found := cleanUpdates[k]; found {
					outLines = append(outLines, formatDotEnvLine(k, newVal))
					written[k] = true
					continue
				}
			}
		}
		outLines = append(outLines, line)
	}

	for _, k := range updatedKeys {
		if written[k] {
			continue
		}
		outLines = append(outLines, formatDotEnvLine(k, cleanUpdates[k]))
	}

	content := strings.Join(outLines, "\n") + "\n"
	if err := atomicWriteFile(path, []byte(content), 0o600); err != nil {
		return nil, err
	}
	return updatedKeys, nil
}

func formatDotEnvLine(key, value string) string {
	if strings.ContainsAny(value, " \t#\"'") {
		return fmt.Sprintf("%s=%q", key, value)
	}
	return fmt.Sprintf("%s=%s", key, value)
}

// localOverlayDoc manages surgical edits to config.local.yaml without ever modifying config.yaml.
type localOverlayDoc struct {
	doc yaml.Node
}

func newEmptyLocalOverlayDoc() *localOverlayDoc {
	return &localOverlayDoc{
		doc: yaml.Node{
			Kind: yaml.DocumentNode,
			Content: []*yaml.Node{
				{
					Kind: yaml.MappingNode,
					Tag:  "!!map",
				},
			},
		},
	}
}

func (d *localOverlayDoc) rootMap() *yaml.Node {
	if d.doc.Kind != yaml.DocumentNode || len(d.doc.Content) == 0 {
		d.doc = newEmptyLocalOverlayDoc().doc
	}
	if d.doc.Content[0].Kind != yaml.MappingNode {
		d.doc.Content[0] = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	}
	return d.doc.Content[0]
}

func (d *localOverlayDoc) ensureMap(path []string) *yaml.Node {
	cur := d.rootMap()
	for _, key := range path {
		var next *yaml.Node
		for i := 0; i+1 < len(cur.Content); i += 2 {
			if cur.Content[i].Value == key {
				next = cur.Content[i+1]
				if next.Kind != yaml.MappingNode {
					next = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
					cur.Content[i+1] = next
				}
				break
			}
		}
		if next == nil {
			next = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			cur.Content = append(cur.Content,
				&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
				next,
			)
		}
		cur = next
	}
	return cur
}

func (d *localOverlayDoc) setNode(path []string, val *yaml.Node) {
	if len(path) == 0 {
		return
	}
	parent := d.ensureMap(path[:len(path)-1])
	leaf := path[len(path)-1]
	for i := 0; i+1 < len(parent.Content); i += 2 {
		if parent.Content[i].Value == leaf {
			parent.Content[i+1] = val
			return
		}
	}
	parent.Content = append(parent.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: leaf},
		val,
	)
}

func (d *localOverlayDoc) setScalar(path []string, value string) {
	d.setNode(path, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value})
}

func (d *localOverlayDoc) setBool(path []string, value bool) {
	d.setNode(path, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: strconv.FormatBool(value)})
}

func (d *localOverlayDoc) setStringList(path []string, items []string) {
	seq := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	for _, item := range items {
		seq.Content = append(seq.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: item})
	}
	d.setNode(path, seq)
}

func (d *localOverlayDoc) setLocalVault(rootPath string) {
	vaultNode := &yaml.Node{
		Kind: yaml.MappingNode,
		Tag:  "!!map",
		Content: []*yaml.Node{
			{Kind: yaml.ScalarNode, Tag: "!!str", Value: "id"},
			{Kind: yaml.ScalarNode, Tag: "!!str", Value: "default"},
			{Kind: yaml.ScalarNode, Tag: "!!str", Value: "mode"},
			{Kind: yaml.ScalarNode, Tag: "!!str", Value: config.VaultModeLocal},
			{Kind: yaml.ScalarNode, Tag: "!!str", Value: "root_path"},
			{Kind: yaml.ScalarNode, Tag: "!!str", Value: rootPath},
		},
	}
	seq := &yaml.Node{
		Kind:    yaml.SequenceNode,
		Tag:     "!!seq",
		Content: []*yaml.Node{vaultNode},
	}
	d.setNode([]string{"knowledge", "vaults"}, seq)
}

func (d *localOverlayDoc) setForgeRepo(key, forge, owner, repo, tokenEnv string) {
	d.setScalar([]string{"repos", key, "forge"}, forge)
	d.setScalar([]string{"repos", key, "owner"}, owner)
	d.setScalar([]string{"repos", key, "repo"}, repo)
	d.setScalar([]string{"repos", key, "token_env"}, tokenEnv)
	d.setScalar([]string{"repos", key, "default_branch"}, "main")
}

func (d *localOverlayDoc) appendMCPServer(srv config.MCPServerConfig) {
	var encoded yaml.Node
	if err := encoded.Encode(srv); err != nil {
		return
	}
	root := d.rootMap()
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == "mcp_servers" && root.Content[i+1].Kind == yaml.SequenceNode {
			root.Content[i+1].Content = append(root.Content[i+1].Content, &encoded)
			return
		}
	}
	seq := &yaml.Node{
		Kind:    yaml.SequenceNode,
		Tag:     "!!seq",
		Content: []*yaml.Node{&encoded},
	}
	d.setNode([]string{"mcp_servers"}, seq)
}

func (d *localOverlayDoc) saveAtomic(path string) error {
	var buf bytes.Buffer
	buf.WriteString("# Machine-local XTwin workspace overrides (mode 0600; preserved across workspace publish)\n")
	if len(d.rootMap().Content) > 0 {
		enc := yaml.NewEncoder(&buf)
		enc.SetIndent(2)
		if err := enc.Encode(&d.doc); err != nil {
			_ = enc.Close()
			return errcode.ErrInternal.Wrap(err)
		}
		if err := enc.Close(); err != nil {
			return errcode.ErrInternal.Wrap(err)
		}
	}
	return atomicWriteFile(path, buf.Bytes(), 0o600)
}

func appendUniqueString(slice []string, item string) []string {
	norm := strings.ToLower(strings.TrimSpace(item))
	if norm == "" {
		return slice
	}
	for _, existing := range slice {
		if strings.EqualFold(existing, norm) {
			return slice
		}
	}
	return append(slice, norm)
}

func removeStringFold(slice []string, target string) []string {
	if len(slice) == 0 {
		return slice
	}
	out := make([]string, 0, len(slice))
	for _, s := range slice {
		if !strings.EqualFold(strings.TrimSpace(s), strings.TrimSpace(target)) {
			out = append(out, s)
		}
	}
	return out
}

func containsStringFold(slice []string, target string) bool {
	for _, s := range slice {
		if strings.EqualFold(strings.TrimSpace(s), strings.TrimSpace(target)) {
			return true
		}
	}
	return false
}

func nonNilStrings(slice []string) []string {
	if slice == nil {
		return []string{}
	}
	return slice
}
