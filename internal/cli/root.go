// Package cli organizes XTwin's Cobra command tree and runtime wiring.
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	acpadapter "github.com/double12gzh/xtwin/internal/adapters/acp"
	"github.com/double12gzh/xtwin/internal/adapters/dingtalk"
	"github.com/double12gzh/xtwin/internal/adapters/feishu"
	"github.com/double12gzh/xtwin/internal/adapters/forge"
	"github.com/double12gzh/xtwin/internal/adapters/multica"
	"github.com/double12gzh/xtwin/internal/adapters/orca"
	piadapter "github.com/double12gzh/xtwin/internal/adapters/pi"
	"github.com/double12gzh/xtwin/internal/adapters/telegram"
	"github.com/double12gzh/xtwin/internal/builtin"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/kernel/tools"
	"github.com/double12gzh/xtwin/internal/knowledge"
	"github.com/double12gzh/xtwin/internal/mcp"
	"github.com/double12gzh/xtwin/internal/node"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	pgstore "github.com/double12gzh/xtwin/internal/store/postgres"
	"github.com/double12gzh/xtwin/internal/web"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/sdk"
	"github.com/double12gzh/xtwin/pkg/version"
)

// ExitError signals a non-zero exit code to main after structured JSON output has already been emitted.
type ExitError struct {
	Code    int
	Printed bool
	Err     error
}

// Error implements the error interface.
func (e *ExitError) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

// Unwrap returns the underlying error.
func (e *ExitError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

type app struct {
	workspaceDir string
	configPath   string
	requestID    string
	logLevel     string
	serverURL    string
}

type runtimeDeps struct {
	cfg             *config.Config
	store           store.Repository
	host            *pluginhost.Host
	mcp             *mcp.Manager
	tools           sdk.ToolProvider
	handoffs        *execrt.TaskHandoffToolProvider
	kbVaults        []knowledge.VaultProvider
	kbRetriever     kernel.KnowledgeRetriever
	kbPromoter      kernel.KBPromoter
	kbDraftProposer kernel.KBDraftProposer
	kbGraduator     kernel.KBGraduator
}

func (r *runtimeDeps) toolProvider() sdk.ToolProvider {
	if r == nil {
		return nil
	}
	if r.tools != nil {
		return r.tools
	}
	return r.mcp
}

func (r *runtimeDeps) newEngine() *kernel.Engine {
	eng := kernel.NewEngine(r.cfg, r.store, r.host)
	if r.kbRetriever != nil {
		eng.SetKnowledgeRetriever(r.kbRetriever)
	}
	if r.kbPromoter != nil {
		eng.SetKBPromoter(r.kbPromoter)
	}
	if r.kbDraftProposer != nil {
		eng.SetKBDraftProposer(r.kbDraftProposer)
	}
	if r.kbGraduator != nil {
		eng.SetKBGraduator(r.kbGraduator)
	}
	if r.handoffs != nil {
		cfgRef := r.cfg
		r.handoffs.SetWakeupFunc(func(wakeCtx context.Context, receipt execrt.HandoffDispatchReceipt) error {
			text := fmt.Sprintf("Task %s handed off from %s (role=%s): %s", receipt.TaskID, receipt.FromAgent, receipt.Role, receipt.Summary)
			if cfgRef != nil {
				if ag, ok := cfgRef.Agents[receipt.ToAgent]; ok && strings.TrimSpace(ag.RoutePrefix) != "" {
					text = strings.TrimSpace(ag.RoutePrefix) + " " + text
				}
			}
			ch := strings.TrimSpace(receipt.Channel)
			if ch == "" {
				ch = "handoff"
			}
			actor := strings.TrimSpace(receipt.FromAgent)
			if actor == "" {
				actor = "handoff"
			}
			_, hErr := eng.HandleEvent(wakeCtx, sdk.Event{
				ID:        "handoff:" + receipt.ReceiptID,
				RequestID: receipt.RequestID,
				Channel:   ch,
				ActorID:   actor,
				Kind:      "trigger",
				Text:      text,
				Metadata: map[string]string{
					"task_id":            receipt.TaskID,
					"handoff_receipt_id": receipt.ReceiptID,
					"from_agent":         receipt.FromAgent,
					"to_agent":           receipt.ToAgent,
					"handoff_role":       receipt.Role,
				},
				Timestamp: time.Now().UTC(),
			})
			return hErr
		})
	}
	if r.cfg != nil && (r.cfg.Web.Enabled || strings.TrimSpace(r.cfg.Web.PublicURL) != "") {
		cfgRef := r.cfg
		eng.SetActionConfirmURLMinter(func(apr store.Approval, ttl time.Duration) string {
			return web.MintWorkspaceActionConfirmURL(cfgRef, apr, ttl)
		})
	}
	return eng
}

func (r *runtimeDeps) close() {
	if r == nil {
		return
	}
	if r.tools != nil {
		_ = r.tools.Close()
	} else if r.mcp != nil {
		_ = r.mcp.Close()
	}
	if r.store != nil {
		_ = r.store.Close()
	}
}

// Run executes the root Cobra command and returns the process exit code.
func Run() int {
	ctx := context.Background()
	cmd := NewRootCmd()
	err := cmd.ExecuteContext(ctx)
	if err == nil {
		return 0
	}
	failCtx := cmd.Context()
	if failCtx == nil {
		failCtx = ctx
	}
	var exitErr *ExitError
	if errors.As(err, &exitErr) {
		if !exitErr.Printed && exitErr.Err != nil {
			_ = response.Fail(failCtx, exitErr.Err)
		}
		if exitErr.Code > 0 {
			return exitErr.Code
		}
		return 1
	}
	_ = response.Fail(failCtx, err)
	var ec *errcode.ErrCode
	if errors.As(err, &ec) {
		return ec.EffectiveExitCode()
	}
	return 1
}

// NewRootCmd constructs the complete XTwin Cobra command tree.
func NewRootCmd() *cobra.Command {
	a := &app{}
	root := &cobra.Command{
		Use:           "xtwin",
		Short:         "XTwin — lightweight, pluggable AI Twin & Digital Workforce Hub",
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRun: func(cmd *cobra.Command, _ []string) {
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			if strings.TrimSpace(a.requestID) != "" {
				ctx = logger.WithRequestID(ctx, a.requestID)
			} else {
				ctx, _ = logger.EnsureRequestID(ctx, "cli")
			}
			cmd.SetContext(ctx)
			cmd.Root().SetContext(ctx)
		},
	}

	root.PersistentFlags().StringVarP(&a.workspaceDir, "workspace", "w", "", "Workspace directory containing config.yaml (or env XTWIN_WORKSPACE)")
	root.PersistentFlags().StringVarP(&a.configPath, "config", "c", "", "Explicit path to config.yaml")
	root.PersistentFlags().StringVar(&a.requestID, "request-id", "", "Trace X-Request-Id propagated across logs, hooks, and audit entries")
	root.PersistentFlags().StringVar(&a.logLevel, "log-level", "info", "Structured log level: debug|info|warn|error")
	root.PersistentFlags().StringVar(&a.serverURL, "server-url", "", "Forward supported control queries/actions to a remote XTwin Web API (http(s)://host:port)")

	root.AddCommand(
		a.newVersionCmd(),
		a.newInitCmd(),
		a.newDoctorCmd(),
		a.newChatCmd(),
		a.newServeCmd(),
		a.newAdmissionCmd(),
		a.newChannelCmd(),
		a.newPluginCmd(),
		a.newMCPCmd(),
		a.newGateCmd(),
		a.newApprovalCmd(),
		a.newEffectCmd(),
		a.newDeferredCmd(),
		a.newJobCmd(),
		a.newServiceCmd(),
		a.newWorkspaceCmd(),
		a.newWebCmd(),
		a.newAuditCmd(),
		a.newUsageCmd(),
		a.newSecurityCmd(),
		a.newTaskCmd(),
		a.newForgeCmd(),
		a.newKBCmd(),
		a.newNodeCmd(),
		a.newWhyCmd(),
		a.newRouteCmd(),
		a.newStoreCmd(),
	)
	a.installServerURLForwarder(root)
	return root
}

func (a *app) loadRuntime(ctx context.Context) (*runtimeDeps, error) {
	return a.loadRuntimeWithConsole(ctx, false)
}

func (a *app) loadRuntimeForDaemon(ctx context.Context) (*runtimeDeps, error) {
	consoleLogs := true
	switch strings.ToLower(strings.TrimSpace(os.Getenv("XTWIN_LOG_CONSOLE"))) {
	case "0", "false", "no", "off":
		consoleLogs = false
	}
	return a.loadRuntimeWithConsole(ctx, consoleLogs)
}

func (a *app) loadRuntimeWithConsole(ctx context.Context, consoleLogs bool) (*runtimeDeps, error) {
	cfg, err := config.Load(a.workspaceDir, a.configPath)
	if err != nil {
		return nil, err
	}
	_ = logger.InitForRuntime(cfg.Workspace.LogDir, consoleLogs, logger.LogLevel(strings.ToLower(a.logLevel)))

	st, err := openWorkspaceStore(ctx, cfg)
	if err != nil {
		return nil, err
	}

	mcpMgr := mcp.NewManager(cfg.MCPServers)
	var (
		toolProvider    sdk.ToolProvider = mcpMgr
		toolProviders                    = []sdk.ToolProvider{mcpMgr}
		handoffs        *execrt.TaskHandoffToolProvider
		kbVaults        []knowledge.VaultProvider
		kbRetriever     kernel.KnowledgeRetriever
		kbPromoter      kernel.KBPromoter
		kbDraftProposer kernel.KBDraftProposer
		kbGraduator     kernel.KBGraduator
	)
	if strings.TrimSpace(cfg.Workspace.DataDir) != "" {
		execrt.DefaultSubprocessBudget().SetCrossProcessLockDir(filepath.Join(cfg.Workspace.DataDir, "locks"))
		toolProviders = append(toolProviders, tools.NewResourceToolProvider(cfg.Workspace.DataDir))
	}
	if searchSt, ok := st.(store.TaskAuditSearchStore); ok {
		if tsTools := tools.NewTaskSearchToolProvider(searchSt); tsTools != nil {
			toolProviders = append(toolProviders, tsTools)
		}
	}
	if schTools := tools.NewScheduleToolProvider(st, st, intake.NewRouter(cfg), cfg); schTools != nil {
		toolProviders = append(toolProviders, schTools)
	}
	if hbTools := intake.NewTaskHandbackToolProvider(st, cfg.Roles.Default, st); hbTools != nil {
		toolProviders = append(toolProviders, hbTools)
	}
	if hoTools := execrt.NewTaskHandoffToolProvider(st, st, cfg.Gate.EffectiveMaxHandoffHops()); hoTools != nil {
		hoTools.SetDataDir(cfg.Workspace.DataDir)
		handoffs = hoTools
		toolProviders = append(toolProviders, hoTools)
	}
	if srTools := pluginhost.NewSkillReferenceToolProvider(cfg.Workspace.PluginsDir); srTools != nil {
		toolProviders = append(toolProviders, srTools)
	}
	if len(cfg.RemoteNodes) > 0 {
		if nodeTools := node.NewToolProvider(cfg.RemoteNodes); nodeTools != nil {
			toolProviders = append(toolProviders, nodeTools)
		}
	}
	if cfg.Knowledge.Enabled {
		vaults, _, kbErr := knowledge.BuildVaults(cfg.Knowledge, buildGitVaultOptions(cfg, st)...)
		if kbErr != nil {
			_ = mcpMgr.Close()
			_ = st.Close()
			return nil, kbErr
		}
		kbVaults = vaults
		syncer := knowledge.NewConfiguredSyncer(st, cfg.Knowledge)
		searcher := knowledge.NewConfiguredSearcher(st, cfg.Knowledge, vaults...)
		searcher.SetCodeRoots(cfg.CodeRoots()...)
		kbTools := knowledge.NewToolProvider(cfg.Knowledge, st, searcher, vaults...)
		gov := knowledge.NewGovernor(cfg.Knowledge, st, searcher, syncer, vaults...)
		gov.SetPluginsDir(cfg.Workspace.PluginsDir)
		kbTools.SetDraftProposer(gov.ProposeDraft)
		toolProviders = append(toolProviders, kbTools)
		kbRetriever = knowledge.NewPreDispatchRetriever(searcher, st)
		kbPromoter = &promptAwareKBPromoterAdapter{inner: &kernelKBPromoterAdapter{gov: gov, pluginsDir: cfg.Workspace.PluginsDir}}
		kbDraftProposer = &kernelKBDraftProposerAdapter{gov: gov}
		kbGraduator = &kernelKBGraduatorAdapter{gov: gov, pluginsDir: cfg.Workspace.PluginsDir}
	}
	if len(toolProviders) > 1 {
		toolProvider = mcp.NewCompositeToolProvider(toolProviders...)
	}

	host, err := pluginhost.LoadWithContext(ctx, cfg, sdk.DefaultRegistry(), builtin.DefaultExecutorsWithSessions(cfg, toolProvider, st)...)
	if err != nil {
		_ = toolProvider.Close()
		_ = st.Close()
		return nil, err
	}
	mountConfiguredAdapters(cfg, st, host)

	return &runtimeDeps{
		cfg:             cfg,
		store:           st,
		host:            host,
		mcp:             mcpMgr,
		tools:           toolProvider,
		handoffs:        handoffs,
		kbVaults:        kbVaults,
		kbRetriever:     kbRetriever,
		kbPromoter:      kbPromoter,
		kbDraftProposer: kbDraftProposer,
		kbGraduator:     kbGraduator,
	}, nil
}

func openWorkspaceStore(ctx context.Context, cfg *config.Config) (store.Repository, error) {
	switch strings.ToLower(strings.TrimSpace(cfg.Store.Driver)) {
	case "", config.StoreDriverSQLite:
		return store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	case config.StoreDriverPostgres:
		dsnEnv := strings.TrimSpace(cfg.Store.DSNEnv)
		if dsnEnv == "" {
			dsnEnv = config.DefaultPostgresDSNEnv
		}
		dsn := strings.TrimSpace(os.Getenv(dsnEnv))
		if dsn == "" {
			return nil, errcode.ErrConfigInvalid.
				WithMsg(fmt.Sprintf("store.driver=postgres requires %s to be set", dsnEnv)).
				WithHint(fmt.Sprintf("export %s=postgres://user:pass@host:5432/xtwin?sslmode=require in workspace .env", dsnEnv))
		}
		return pgstore.Open(ctx, pgstore.Options{
			DSN:             dsn,
			TaskIDPrefix:    cfg.Workspace.TaskIDPrefix,
			DefaultGateMode: cfg.Gate.Mode,
			DefaultExecutor: cfg.Executor.Type,
			MaxOpenConns:    cfg.Store.MaxOpenConns,
			MaxIdleConns:    cfg.Store.MaxIdleConns,
			NotifyChannel:   cfg.Store.NotifyChannel,
		})
	default:
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("unsupported store.driver %q", cfg.Store.Driver))
	}
}

func mountConfiguredAdapters(cfg *config.Config, st store.Repository, host *pluginhost.Host) {
	if cfg.Executors.Multica != nil && (cfg.Executors.Multica.Enabled || cfg.Executor.Type == "multica" || cfg.HasAgentUsingExecutor("multica")) {
		mc := multica.New(*cfg.Executors.Multica)
		mc.SetSubprocessLimiter(execrt.DefaultSubprocessBudget().Acquire)
		host.MountExecutor(mc, "adapter")
		host.MountTracker(mc, "adapter")
	}
	if cfg.Executors.Orca != nil && (cfg.Executors.Orca.Enabled || cfg.Executor.Type == "orca" || cfg.HasAgentUsingExecutor("orca")) {
		host.MountExecutor(orca.New(*cfg.Executors.Orca), "adapter")
	}
	if piCfg, mountPi := resolvePiMountConfig(cfg); mountPi {
		piExec := piadapter.New(piCfg, cfg.WorkspaceRoot, st)
		piExec.SetCallerTokenMinter(execrt.NewCallerTokenMinter(cfg.Workspace.DataDir))
		host.MountExecutor(piExec, "adapter")
	}
	if acpCfg, mountACP := resolveACPMountConfig(cfg); mountACP {
		acpExec := acpadapter.New(acpCfg, cfg.WorkspaceRoot, st)
		acpExec.SetCallerTokenMinter(execrt.NewCallerTokenMinter(cfg.Workspace.DataDir))
		host.MountExecutor(acpExec, "adapter")
	}
	if cfg.Channels.Feishu != nil && cfg.Channels.Feishu.Enabled {
		fc := feishu.NewChannel(*cfg.Channels.Feishu)
		fc.SetReplyPrefix(cfg.Identity.ReplyPrefix)
		fc.SetOwnerIDs(cfg.Gate.OwnerIDs)
		fc.SetSubprocessLimiter(execrt.DefaultSubprocessBudget().Acquire)
		host.MountChannel(fc, "adapter")
	}
	if cfg.Channels.Telegram != nil && cfg.Channels.Telegram.Enabled {
		tc := telegram.NewChannel(*cfg.Channels.Telegram)
		tc.SetOwnerIDs(cfg.Gate.OwnerIDs)
		host.MountChannel(tc, "adapter")
	}
	if cfg.Channels.DingTalk != nil && cfg.Channels.DingTalk.Enabled {
		dc := dingtalk.NewChannel(*cfg.Channels.DingTalk)
		dc.SetReplyPrefix(cfg.Identity.ReplyPrefix)
		dc.SetOwnerIDs(cfg.Gate.OwnerIDs)
		dc.SetAgents(cfg.Agents)
		if ownerDM := strings.TrimSpace(cfg.Gate.OwnerDMThreadID); ownerDM != "" {
			dc.SetOwnerDMConversationID(ownerDM)
		}
		dc.SetSubprocessLimiter(execrt.DefaultSubprocessBudget().Acquire)
		if st != nil {
			dc.SetAuditStore(st)
		}
		if dataDir := strings.TrimSpace(cfg.Workspace.DataDir); dataDir != "" {
			dc.SetCardPoolPath(filepath.Join(dataDir, "dingtalk_cards.json"))
			dc.SetPollStatePath(filepath.Join(dataDir, "dingtalk_poll_state.json"))
		}
		host.MountChannel(dc, "adapter")
	}
	if cfg.Trackers.FeishuBase != nil && cfg.Trackers.FeishuBase.Enabled {
		bt := feishu.NewBaseTracker(*cfg.Trackers.FeishuBase)
		bt.SetSubprocessLimiter(execrt.DefaultSubprocessBudget().Acquire)
		host.MountTracker(bt, "adapter")
	}
	seenForges := make(map[string]struct{})
	for _, repo := range cfg.Repos {
		key := strings.ToLower(strings.TrimSpace(repo.Forge))
		if key == "" {
			key = forge.KindGitHub
		}
		if _, ok := seenForges[key]; ok {
			continue
		}
		if fg, err := forge.ForRepo(repo); err == nil {
			host.MountForge(fg, "adapter")
			seenForges[key] = struct{}{}
		}
	}
}

func resolvePiMountConfig(cfg *config.Config) (config.PiExecutorConfig, bool) {
	wantsPi := cfg.Executor.Type == "pi" || cfg.HasAgentUsingExecutor("pi")
	if cfg.Executors.Pi != nil {
		if cfg.Executors.Pi.Enabled || wantsPi {
			return *cfg.Executors.Pi, true
		}
		return config.PiExecutorConfig{}, false
	}
	if wantsPi {
		return config.PiExecutorConfig{Enabled: true}, true
	}
	return config.PiExecutorConfig{}, false
}

func resolveACPMountConfig(cfg *config.Config) (config.ACPExecutorConfig, bool) {
	wantsACP := cfg.Executor.Type == "acp" || cfg.HasAgentUsingExecutor("acp")
	if cfg.Executors.ACP != nil {
		if cfg.Executors.ACP.Enabled || wantsACP {
			return *cfg.Executors.ACP, true
		}
		return config.ACPExecutorConfig{}, false
	}
	if wantsACP {
		return config.ACPExecutorConfig{Enabled: true}, true
	}
	return config.ACPExecutorConfig{}, false
}

func (a *app) newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print XTwin binary version and build metadata",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return response.OK(cmd.Context(), map[string]any{
				"binary":  "xtwin",
				"version": version.Get(),
			})
		},
	}
}

type promptAwareKBPromoterAdapter struct {
	inner *kernelKBPromoterAdapter
}

func (a *promptAwareKBPromoterAdapter) VerifyDraft(ctx context.Context, req kernel.KBPromoteRequest) error {
	if req.Prompt == "" {
		return a.inner.VerifyDraft(ctx, req)
	}
	pluginsDir := strings.TrimSpace(req.PluginsDir)
	if pluginsDir == "" && a.inner != nil {
		pluginsDir = a.inner.pluginsDir
	}
	return a.inner.gov.VerifyDraft(ctx, knowledge.PromoteRequest{
		ApprovalID:        req.ApprovalID,
		TargetFingerprint: req.TargetFingerprint,
		ActorID:           req.ActorID,
		VaultID:           req.VaultID,
		DraftID:           req.DraftID,
		DraftRelPath:      req.DraftRelPath,
		TargetRelPath:     req.TargetRelPath,
		DraftSHA256:       req.DraftSHA256,
		Prompt:            req.Prompt,
		AllowOverwrite:    req.AllowOverwrite,
		SelectedOption:    req.SelectedOption,
		ArchiveMode:       req.ArchiveMode,
		KBDir:             req.KBDir,
		RunbooksDir:       req.RunbooksDir,
		PluginsDir:        pluginsDir,
		TargetSkill:       req.TargetSkill,
		TargetRefFile:     req.TargetRefFile,
	})
}

func (a *promptAwareKBPromoterAdapter) Promote(ctx context.Context, req kernel.KBPromoteRequest) (kernel.KBPromoteResult, error) {
	if req.Prompt == "" {
		return a.inner.Promote(ctx, req)
	}
	pluginsDir := strings.TrimSpace(req.PluginsDir)
	if pluginsDir == "" && a.inner != nil {
		pluginsDir = a.inner.pluginsDir
	}
	res, err := a.inner.gov.PromoteDraft(ctx, knowledge.PromoteRequest{
		ApprovalID:        req.ApprovalID,
		TargetFingerprint: req.TargetFingerprint,
		ActorID:           req.ActorID,
		VaultID:           req.VaultID,
		DraftID:           req.DraftID,
		DraftRelPath:      req.DraftRelPath,
		TargetRelPath:     req.TargetRelPath,
		DraftSHA256:       req.DraftSHA256,
		Prompt:            req.Prompt,
		AllowOverwrite:    req.AllowOverwrite,
		SelectedOption:    req.SelectedOption,
		ArchiveMode:       req.ArchiveMode,
		KBDir:             req.KBDir,
		RunbooksDir:       req.RunbooksDir,
		PluginsDir:        pluginsDir,
		TargetSkill:       req.TargetSkill,
		TargetRefFile:     req.TargetRefFile,
	})
	if err != nil {
		return kernel.KBPromoteResult{}, err
	}
	return kernel.KBPromoteResult{
		DraftID:        res.DraftID,
		VaultID:        res.VaultID,
		DraftRelPath:   res.DraftRelPath,
		TargetRelPath:  res.TargetRelPath,
		Status:         res.Status,
		ArchiveMode:    res.ArchiveMode,
		TargetSkill:    res.TargetSkill,
		SkillRefPath:   res.SkillRefPath,
		RewrittenFiles: res.RewrittenFiles,
		Ref:            res.Ref,
		Mode:           res.Mode,
		DeepLink:       res.DeepLink,
	}, nil
}

type kernelKBDraftProposerAdapter struct {
	gov *knowledge.Governor
}

type kernelKBGraduatorAdapter struct {
	gov        *knowledge.Governor
	pluginsDir string
}

func (a *kernelKBGraduatorAdapter) VerifyGraduation(ctx context.Context, req kernel.KBGraduateRequest) error {
	if a == nil || a.gov == nil {
		return errcode.ErrConfigInvalid.WithMsg("knowledge governor is not configured")
	}
	pluginsDir := strings.TrimSpace(req.PluginsDir)
	if pluginsDir == "" {
		pluginsDir = a.pluginsDir
	}
	return a.gov.VerifyGraduation(ctx, knowledge.ExecuteGraduateRequest{
		ApprovalID:     req.ApprovalID,
		VaultID:        req.VaultID,
		NoteID:         req.NoteID,
		RelPath:        req.RelPath,
		NoteSHA256:     req.NoteSHA256,
		PackSlug:       req.PackSlug,
		PluginsDir:     pluginsDir,
		PromptFallback: req.Prompt,
		ActorID:        req.ActorID,
		AllowOverwrite: req.AllowOverwrite,
		SelectedOption: req.SelectedOption,
		ArchiveMode:    req.ArchiveMode,
		KBDir:          req.KBDir,
		RunbooksDir:    req.RunbooksDir,
		TargetSkill:    req.TargetSkill,
		TargetRefFile:  req.TargetRefFile,
	})
}

func (a *kernelKBGraduatorAdapter) Graduate(ctx context.Context, req kernel.KBGraduateRequest) (kernel.KBGraduateResult, error) {
	if a == nil || a.gov == nil {
		return kernel.KBGraduateResult{}, errcode.ErrConfigInvalid.WithMsg("knowledge governor is not configured")
	}
	pluginsDir := strings.TrimSpace(req.PluginsDir)
	if pluginsDir == "" {
		pluginsDir = a.pluginsDir
	}
	res, err := a.gov.ExecuteGraduation(ctx, knowledge.ExecuteGraduateRequest{
		ApprovalID:     req.ApprovalID,
		VaultID:        req.VaultID,
		NoteID:         req.NoteID,
		RelPath:        req.RelPath,
		NoteSHA256:     req.NoteSHA256,
		PackSlug:       req.PackSlug,
		PluginsDir:     pluginsDir,
		PromptFallback: req.Prompt,
		ActorID:        req.ActorID,
		AllowOverwrite: req.AllowOverwrite,
		SelectedOption: req.SelectedOption,
		ArchiveMode:    req.ArchiveMode,
		KBDir:          req.KBDir,
		RunbooksDir:    req.RunbooksDir,
		TargetSkill:    req.TargetSkill,
		TargetRefFile:  req.TargetRefFile,
	})
	if err != nil {
		return kernel.KBGraduateResult{}, err
	}
	return kernel.KBGraduateResult{
		VaultID:      res.VaultID,
		NoteID:       res.NoteID,
		RelPath:      res.RelPath,
		ArchiveMode:  res.ArchiveMode,
		PackSlug:     res.PackSlug,
		PackDir:      res.PackDir,
		ManifestPath: res.ManifestPath,
		SkillPath:    res.SkillPath,
		TargetPath:   res.TargetPath,
		DeepLink:     res.DeepLink,
	}, nil
}

func (a *kernelKBDraftProposerAdapter) ProposeDraft(ctx context.Context, req kernel.KBDraftProposeRequest) (kernel.KBDraftProposeResult, error) {
	if a == nil || a.gov == nil {
		return kernel.KBDraftProposeResult{}, errcode.ErrConfigInvalid.WithMsg("knowledge governor is not configured")
	}
	res, err := a.gov.ProposeDraft(ctx, knowledge.DraftProposeRequest{
		Title:        req.Title,
		MarkdownBody: req.MarkdownBody,
		Tags:         req.Tags,
		CreatedBy:    req.CreatedBy,
	})
	if err != nil {
		return kernel.KBDraftProposeResult{}, err
	}
	return kernel.KBDraftProposeResult{
		DraftID:       res.DraftID,
		VaultID:       res.VaultID,
		DraftRelPath:  res.DraftRelPath,
		TargetRelPath: res.TargetRelPath,
		ApprovalID:    res.ApprovalID,
		Status:        res.Status,
		OverlapCount:  len(res.Overlap),
	}, nil
}

type kernelEffectExecutor struct {
	runner *execrt.EffectRunner
}

func (e *kernelEffectExecutor) RunEffect(
	ctx context.Context,
	kind, idempotencyKey string,
	payload any,
	fn func(context.Context) (string, error),
) (string, bool, error) {
	out, err := e.runner.Run(ctx, kind, idempotencyKey, payload, fn)
	return out.ResultJSON, out.Cached, err
}

func buildGitVaultOptions(cfg *config.Config, st store.Repository) []knowledge.GitVaultOption {
	var opts []knowledge.GitVaultOption
	if !store.IsNil(st) {
		opts = append(opts,
			knowledge.WithGitStore(st),
			knowledge.WithGitEffectExecutor(&kernelEffectExecutor{runner: execrt.NewEffectRunner(st)}),
		)
	}
	if cfg != nil {
		if dataDir := strings.TrimSpace(cfg.Workspace.DataDir); dataDir != "" {
			opts = append(opts, knowledge.WithGitDataDir(dataDir))
		}
		opts = append(opts, knowledge.WithGitForgeResolver(func(vCfg config.VaultConfig) (sdk.Forge, string, string, error) {
			repoCfg, ok := resolveVaultRepoConfig(cfg, vCfg)
			if !ok {
				return nil, "", "", nil
			}
			fg, err := forge.ForRepo(repoCfg)
			if err != nil {
				return nil, "", "", err
			}
			return fg, repoCfg.Owner, repoCfg.Repo, nil
		}))
	}
	return opts
}

func resolveVaultRepoConfig(cfg *config.Config, vCfg config.VaultConfig) (config.RepoConfig, bool) {
	if cfg == nil || len(cfg.Repos) == 0 {
		return config.RepoConfig{}, false
	}
	if _, repoCfg, ok := cfg.ResolveRepo(vCfg.ID); ok {
		return repoCfg, true
	}
	owner, repo := parseGitRemoteOwnerRepo(vCfg.GitRemoteURL)
	if owner == "" || repo == "" {
		return config.RepoConfig{}, false
	}
	for _, r := range cfg.Repos {
		if strings.EqualFold(strings.TrimSpace(r.Owner), owner) && strings.EqualFold(strings.TrimSpace(r.Repo), repo) {
			return r, true
		}
	}
	if _, repoCfg, ok := cfg.ResolveRepo(repo); ok {
		return repoCfg, true
	}
	return config.RepoConfig{}, false
}

func parseGitRemoteOwnerRepo(rawURL string) (owner, repo string) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", ""
	}
	var cleanPath string
	if u, err := url.Parse(trimmed); err == nil && u.Scheme != "" {
		if strings.EqualFold(u.Scheme, "file") || u.Host == "" {
			return "", ""
		}
		cleanPath = u.Path
	} else if atIdx := strings.IndexByte(trimmed, '@'); atIdx >= 0 {
		if colonIdx := strings.IndexByte(trimmed[atIdx+1:], ':'); colonIdx >= 0 {
			cleanPath = trimmed[atIdx+1+colonIdx+1:]
		}
	}
	cleanPath = strings.Trim(strings.TrimSuffix(strings.TrimSpace(cleanPath), ".git"), "/")
	if cleanPath == "" {
		return "", ""
	}
	slashIdx := strings.LastIndexByte(cleanPath, '/')
	if slashIdx <= 0 || slashIdx == len(cleanPath)-1 {
		return "", ""
	}
	return cleanPath[:slashIdx], cleanPath[slashIdx+1:]
}

func (a *app) installServerURLForwarder(cmd *cobra.Command) {
	if cmd == nil {
		return
	}
	if cmd.RunE != nil {
		origRunE := cmd.RunE
		cmd.RunE = func(c *cobra.Command, args []string) error {
			if strings.TrimSpace(a.serverURL) != "" {
				return a.forwardCommandToServer(c, args)
			}
			return origRunE(c, args)
		}
	}
	for _, sub := range cmd.Commands() {
		a.installServerURLForwarder(sub)
	}
}

func (a *app) forwardCommandToServer(cmd *cobra.Command, args []string) error {
	ctx := cmd.Context()
	path := cmd.CommandPath()
	switch path {
	case "xtwin doctor":
		payload, err := a.forwardWebAPI(ctx, http.MethodGet, "/api/doctor", nil, nil)
		if err != nil {
			return err
		}
		if writeErr := response.JSON(ctx, payload); writeErr != nil {
			return writeErr
		}
		if codeNum, ok := jsonNumberInt(payload["exit_code"]); ok && codeNum != 0 {
			return &ExitError{Code: codeNum, Printed: true, Err: errcode.ErrDoctorFailed}
		}
		return nil

	case "xtwin gate status":
		return a.forwardAndEmitJSON(ctx, http.MethodGet, "/api/gate", nil, nil)

	case "xtwin gate set":
		mode := strings.ToUpper(strings.TrimSpace(args[0]))
		return a.forwardAndEmitJSON(ctx, http.MethodPost, "/api/gate", nil, map[string]any{"mode": mode})

	case "xtwin gate pause":
		return a.forwardAndEmitJSON(ctx, http.MethodPost, "/api/gate", nil, map[string]any{"paused": true})

	case "xtwin gate resume":
		return a.forwardAndEmitJSON(ctx, http.MethodPost, "/api/gate", nil, map[string]any{"paused": false})

	case "xtwin approval list":
		q := url.Values{}
		if v, _ := cmd.Flags().GetString("status"); strings.TrimSpace(v) != "" {
			q.Set("status", strings.TrimSpace(v))
		}
		if v, err := cmd.Flags().GetInt("limit"); err == nil && v > 0 {
			q.Set("limit", strconv.Itoa(v))
		}
		return a.forwardAndEmitJSON(ctx, http.MethodGet, "/api/approvals", q, nil)

	case "xtwin approval approve", "xtwin approval defer", "xtwin approval reject":
		verb := strings.TrimPrefix(path, "xtwin approval ")
		fp, _ := cmd.Flags().GetString(expectedFingerprintFlag)
		body := map[string]any{"action": verb}
		if strings.TrimSpace(fp) != "" {
			body[expectedFingerprintMeta] = strings.TrimSpace(fp)
		}
		return a.forwardAndEmitJSON(ctx, http.MethodPost, "/api/approvals/"+url.PathEscape(args[0])+"/decide", nil, body)

	case "xtwin approval decide":
		action, _ := cmd.Flags().GetString("action")
		fp, _ := cmd.Flags().GetString(expectedFingerprintFlag)
		editReply, _ := cmd.Flags().GetString("edit-reply")
		selectedOpt, _ := cmd.Flags().GetString("selected-option")
		body := map[string]any{
			"action":                strings.TrimSpace(action),
			expectedFingerprintMeta: strings.TrimSpace(fp),
			"edited_draft_reply":    editReply,
			"selected_option":       strings.TrimSpace(selectedOpt),
		}
		return a.forwardAndEmitJSON(ctx, http.MethodPost, "/api/approvals/"+url.PathEscape(args[0])+"/decide", nil, body)

	case "xtwin audit list":
		q := url.Values{}
		if v, err := cmd.Flags().GetInt("limit"); err == nil && v > 0 {
			q.Set("limit", strconv.Itoa(v))
		}
		return a.forwardAndEmitJSON(ctx, http.MethodGet, "/api/audit", q, nil)

	case "xtwin job list":
		return a.forwardAndEmitJSON(ctx, http.MethodGet, "/api/jobs", nil, nil)

	case "xtwin job run":
		dryRun, _ := cmd.Flags().GetBool("dry-run")
		return a.forwardAndEmitJSON(ctx, http.MethodPost, "/api/jobs/"+url.PathEscape(args[0])+"/run", nil, map[string]any{"dry_run": dryRun})

	case "xtwin effect list":
		q := url.Values{}
		if v, _ := cmd.Flags().GetString("status"); strings.TrimSpace(v) != "" {
			q.Set("status", strings.TrimSpace(v))
		}
		if v, err := cmd.Flags().GetInt("limit"); err == nil && v > 0 {
			q.Set("limit", strconv.Itoa(v))
		}
		return a.forwardAndEmitJSON(ctx, http.MethodGet, "/api/v1/effects", q, nil)

	case "xtwin effect reconcile":
		toVal, _ := cmd.Flags().GetString("to")
		evidence, _ := cmd.Flags().GetString("evidence")
		return a.forwardAndEmitJSON(ctx, http.MethodPost, "/api/v1/effects/"+url.PathEscape(args[0])+"/reconcile", nil, map[string]any{
			"to":       strings.TrimSpace(toVal),
			"evidence": strings.TrimSpace(evidence),
		})

	case "xtwin deferred list":
		q := url.Values{}
		if v, _ := cmd.Flags().GetString("status"); strings.TrimSpace(v) != "" {
			q.Set("status", strings.TrimSpace(v))
		}
		if v, err := cmd.Flags().GetInt("limit"); err == nil && v > 0 {
			q.Set("limit", strconv.Itoa(v))
		}
		return a.forwardAndEmitJSON(ctx, http.MethodGet, "/api/v1/deferred", q, nil)

	case "xtwin deferred replay":
		dryRun, _ := cmd.Flags().GetBool("dry-run")
		return a.forwardAndEmitJSON(ctx, http.MethodPost, "/api/v1/deferred/replay", nil, map[string]any{"dry_run": dryRun})

	case "xtwin why":
		return a.forwardAndEmitJSON(ctx, http.MethodGet, "/api/v1/why/"+url.PathEscape(strings.TrimSpace(args[0])), nil, nil)

	case "xtwin usage summary":
		q := url.Values{}
		if v, _ := cmd.Flags().GetString("month"); strings.TrimSpace(v) != "" {
			q.Set("month", strings.TrimSpace(v))
		}
		return a.forwardAndEmitJSON(ctx, http.MethodGet, "/api/usage", q, nil)

	case "xtwin chat":
		return a.forwardAndEmitJSON(ctx, http.MethodPost, "/api/chat", nil, map[string]any{"text": args[0]})

	case "xtwin kb sync":
		vaultID, _ := cmd.Flags().GetString("vault")
		rebuild, _ := cmd.Flags().GetBool("rebuild")
		return a.forwardAndEmitJSON(ctx, http.MethodPost, "/api/v1/kb/sync", nil, map[string]any{
			"vault_id": strings.TrimSpace(vaultID),
			"rebuild":  rebuild,
		})

	case "xtwin kb search":
		vaultID, _ := cmd.Flags().GetString("vault")
		topK, _ := cmd.Flags().GetInt("top-k")
		includeDrafts, _ := cmd.Flags().GetBool("include-drafts")
		tags, _ := cmd.Flags().GetStringSlice("tags")
		return a.forwardAndEmitJSON(ctx, http.MethodPost, "/api/v1/kb/search", nil, map[string]any{
			"query":          strings.Join(args, " "),
			"vault_id":       strings.TrimSpace(vaultID),
			"top_k":          topK,
			"tags":           tags,
			"include_drafts": includeDrafts,
		})

	case "xtwin kb lint":
		q := url.Values{}
		if v, _ := cmd.Flags().GetString("vault"); strings.TrimSpace(v) != "" {
			q.Set("vault_id", strings.TrimSpace(v))
		}
		if v, err := cmd.Flags().GetInt("stale-days"); err == nil && v > 0 {
			q.Set("stale_days", strconv.Itoa(v))
		}
		return a.forwardAndEmitJSON(ctx, http.MethodGet, "/api/v1/kb/lint", q, nil)

	case "xtwin kb drafts":
		q := url.Values{}
		if v, _ := cmd.Flags().GetString("vault"); strings.TrimSpace(v) != "" {
			q.Set("vault_id", strings.TrimSpace(v))
		}
		if v, _ := cmd.Flags().GetString("status"); strings.TrimSpace(v) != "" {
			q.Set("status", strings.TrimSpace(v))
		}
		if v, err := cmd.Flags().GetInt("limit"); err == nil && v > 0 {
			q.Set("limit", strconv.Itoa(v))
		}
		return a.forwardAndEmitJSON(ctx, http.MethodGet, "/api/v1/kb/drafts", q, nil)

	case "xtwin admission test":
		ch, _ := cmd.Flags().GetString("channel")
		actor, _ := cmd.Flags().GetString("actor")
		return a.forwardAndEmitJSON(ctx, http.MethodPost, "/api/v1/route/dry-run", nil, map[string]any{
			"channel":  strings.TrimSpace(ch),
			"actor_id": strings.TrimSpace(actor),
			"text":     args[0],
		})

	default:
		return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("command %q does not support --server-url remote forwarding", path))
	}
}

func (a *app) forwardAndEmitJSON(ctx context.Context, method, apiPath string, query url.Values, body any) error {
	payload, err := a.forwardWebAPI(ctx, method, apiPath, query, body)
	if err != nil {
		return err
	}
	return response.JSON(ctx, payload)
}

func (a *app) forwardWebAPI(ctx context.Context, method, apiPath string, query url.Values, body any) (map[string]any, error) {
	base, err := parseServerBaseURL(a.serverURL)
	if err != nil {
		return nil, err
	}
	target := *base
	target.Path = strings.TrimRight(base.Path, "/") + apiPath
	if len(query) > 0 {
		target.RawQuery = query.Encode()
	}

	var reqReader io.Reader
	if body != nil {
		rawBody, marshalErr := json.Marshal(body)
		if marshalErr != nil {
			return nil, errcode.ErrInternal.Wrap(marshalErr)
		}
		reqReader = bytes.NewReader(rawBody)
	}

	req, err := http.NewRequestWithContext(ctx, method, target.String(), reqReader)
	if err != nil {
		return nil, errcode.ErrParamInvalid.Wrap(err)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if reqID := logger.RequestIDFromContext(ctx); reqID != "" {
		req.Header.Set(logger.RequestIDHeader, reqID)
	}
	if tok := a.resolveServerAuthToken(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("remote server request failed: %s", logger.RedactSecrets(err.Error()))).Wrap(err)
	}
	defer func() { _ = resp.Body.Close() }()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return nil, errcode.ErrExecutorFailed.Wrap(err)
	}
	var payload map[string]any
	dec := json.NewDecoder(bytes.NewReader(rawResp))
	dec.UseNumber()
	if decErr := dec.Decode(&payload); decErr != nil || payload == nil {
		if resp.StatusCode >= http.StatusBadRequest {
			return nil, errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("remote server returned HTTP %d", resp.StatusCode))
		}
		return nil, errcode.ErrInternal.WithMsg("invalid JSON response from remote server")
	}

	okVal, hasOK := payload["ok"].(bool)
	if resp.StatusCode >= http.StatusBadRequest || (hasOK && !okVal && apiPath != "/api/doctor") {
		return nil, parseRemoteWebError(resp.StatusCode, payload)
	}
	return payload, nil
}

func (a *app) resolveServerAuthToken() string {
	if tok := strings.TrimSpace(os.Getenv(config.DefaultWebAuthTokenEnv)); tok != "" {
		return tok
	}
	if cfg, err := config.Load(a.workspaceDir, a.configPath); err == nil && cfg != nil {
		return strings.TrimSpace(web.ReadWorkspaceAuthToken(cfg))
	}
	return ""
}

func parseServerBaseURL(raw string) (*url.URL, error) {
	const (
		schemeHTTP  = "http"
		schemeHTTPS = "https"
	)
	trimmed := strings.TrimSpace(raw)
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != schemeHTTP && u.Scheme != schemeHTTPS) || strings.TrimSpace(u.Host) == "" {
		return nil, errcode.ErrParamInvalid.WithMsg("invalid --server-url (expected http(s)://host[:port])")
	}
	return u, nil
}

func parseRemoteWebError(status int, payload map[string]any) error {
	code := errcode.ErrExecutorFailed.Code
	if c, ok := jsonNumberInt(payload["code"]); ok && c > 0 {
		code = c
	} else if status == http.StatusUnauthorized || status == http.StatusForbidden {
		code = errcode.ErrUnauthorized.Code
	} else if status == http.StatusBadRequest {
		code = errcode.ErrParamInvalid.Code
	}
	cat, _ := payload["category"].(string)
	msg, _ := payload["error"].(string)
	if msg == "" {
		msg, _ = payload["msg"].(string)
	}
	if msg == "" {
		msg = fmt.Sprintf("remote server error (HTTP %d)", status)
	}
	hint, _ := payload["action_hint"].(string)
	return &errcode.ErrCode{
		Code:       code,
		Category:   cat,
		Msg:        logger.RedactSecrets(msg),
		ActionHint: logger.RedactSecrets(hint),
		ExitCode:   1,
	}
}

func jsonNumberInt(v any) (int, bool) {
	switch n := v.(type) {
	case json.Number:
		i, err := strconv.Atoi(n.String())
		return i, err == nil
	case float64:
		return int(n), true
	case int:
		return n, true
	default:
		return 0, false
	}
}
