// Package cli organizes XTwin's Cobra command tree and runtime wiring.
package cli

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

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
}

type runtimeDeps struct {
	cfg             *config.Config
	store           store.Repository
	host            *pluginhost.Host
	mcp             *mcp.Manager
	tools           sdk.ToolProvider
	kbVaults        []knowledge.VaultProvider
	kbRetriever     kernel.KnowledgeRetriever
	kbPromoter      kernel.KBPromoter
	kbDraftProposer kernel.KBDraftProposer
	kbGraduator     kernel.KBGraduator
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
		tools           sdk.ToolProvider = mcpMgr
		toolProviders                    = []sdk.ToolProvider{mcpMgr}
		kbVaults        []knowledge.VaultProvider
		kbRetriever     kernel.KnowledgeRetriever
		kbPromoter      kernel.KBPromoter
		kbDraftProposer kernel.KBDraftProposer
		kbGraduator     kernel.KBGraduator
	)
	if strings.TrimSpace(cfg.Workspace.DataDir) != "" {
		toolProviders = append(toolProviders, kernel.NewResourceToolProvider(cfg.Workspace.DataDir))
	}
	if hbTools := kernel.NewTaskHandbackToolProvider(st, cfg.Roles.Default, st); hbTools != nil {
		toolProviders = append(toolProviders, hbTools)
	}
	if hoTools := kernel.NewTaskHandoffToolProvider(st, st, cfg.Gate.EffectiveMaxHandoffHops()); hoTools != nil {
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
		kbTools.SetDraftProposer(gov.ProposeDraft)
		toolProviders = append(toolProviders, kbTools)
		kbRetriever = knowledge.NewPreDispatchRetriever(searcher, st)
		kbPromoter = &promptAwareKBPromoterAdapter{inner: &kernelKBPromoterAdapter{gov: gov}}
		kbDraftProposer = &kernelKBDraftProposerAdapter{gov: gov}
		kbGraduator = &kernelKBGraduatorAdapter{gov: gov, pluginsDir: cfg.Workspace.PluginsDir}
	}
	if len(toolProviders) > 1 {
		tools = mcp.NewCompositeToolProvider(toolProviders...)
	}

	host, err := pluginhost.Load(cfg, sdk.DefaultRegistry(), builtin.DefaultExecutorsWithTools(cfg, tools)...)
	if err != nil {
		_ = tools.Close()
		_ = st.Close()
		return nil, err
	}
	mountConfiguredAdapters(cfg, st, host)

	return &runtimeDeps{
		cfg:             cfg,
		store:           st,
		host:            host,
		mcp:             mcpMgr,
		tools:           tools,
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
		mc.SetSubprocessLimiter(kernel.DefaultSubprocessBudget().Acquire)
		host.MountExecutor(mc, "adapter")
		host.MountTracker(mc, "adapter")
	}
	if cfg.Executors.Orca != nil && (cfg.Executors.Orca.Enabled || cfg.Executor.Type == "orca" || cfg.HasAgentUsingExecutor("orca")) {
		host.MountExecutor(orca.New(*cfg.Executors.Orca), "adapter")
	}
	if piCfg, mountPi := resolvePiMountConfig(cfg); mountPi {
		host.MountExecutor(piadapter.New(piCfg, cfg.WorkspaceRoot, st), "adapter")
	}
	if cfg.Channels.Feishu != nil && cfg.Channels.Feishu.Enabled {
		fc := feishu.NewChannel(*cfg.Channels.Feishu)
		fc.SetReplyPrefix(cfg.Identity.ReplyPrefix)
		fc.SetOwnerIDs(cfg.Gate.OwnerIDs)
		fc.SetSubprocessLimiter(kernel.DefaultSubprocessBudget().Acquire)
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
		dc.SetSubprocessLimiter(kernel.DefaultSubprocessBudget().Acquire)
		if st != nil {
			dc.SetAuditStore(st)
		}
		if dataDir := strings.TrimSpace(cfg.Workspace.DataDir); dataDir != "" {
			dc.SetCardPoolPath(filepath.Join(dataDir, "dingtalk_cards.json"))
		}
		host.MountChannel(dc, "adapter")
	}
	if cfg.Trackers.FeishuBase != nil && cfg.Trackers.FeishuBase.Enabled {
		bt := feishu.NewBaseTracker(*cfg.Trackers.FeishuBase)
		bt.SetSubprocessLimiter(kernel.DefaultSubprocessBudget().Acquire)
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
	})
}

func (a *promptAwareKBPromoterAdapter) Promote(ctx context.Context, req kernel.KBPromoteRequest) (kernel.KBPromoteResult, error) {
	if req.Prompt == "" {
		return a.inner.Promote(ctx, req)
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
	})
	if err != nil {
		return kernel.KBGraduateResult{}, err
	}
	return kernel.KBGraduateResult{
		VaultID:      res.VaultID,
		NoteID:       res.NoteID,
		RelPath:      res.RelPath,
		PackSlug:     res.PackSlug,
		PackDir:      res.PackDir,
		ManifestPath: res.ManifestPath,
		SkillPath:    res.SkillPath,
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
	runner *kernel.EffectRunner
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
			knowledge.WithGitEffectExecutor(&kernelEffectExecutor{runner: kernel.NewEffectRunner(st)}),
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
