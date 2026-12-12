// Package runtime provides XTwin's unified composition root, assembling workspace
// configuration, storage, plugin hosts, tool providers, knowledge vaults,
// kernel engines, ingress dispatchers, background schedulers, and daemon lifecycle.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"weak"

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
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// Options configures runtime container bootstrap.
type Options struct {
	WorkspaceDir string
	ConfigPath   string
	// Config optionally supplies a pre-loaded Config, skipping config.Load when non-nil.
	Config      *config.Config
	LogLevel    string
	ConsoleLogs bool
	SkipLogger  bool
	// Registry optionally overrides sdk.DefaultRegistry() for isolated compositions and tests.
	Registry *sdk.Registry
}

// Container owns the assembled runtime dependencies and their shutdown lifecycle.
type Container struct {
	Config          *config.Config
	Store           store.Repository
	Host            *pluginhost.Host
	MCP             *mcp.Manager
	Tools           sdk.ToolProvider
	Handoffs        *execrt.TaskHandoffToolProvider
	NodeTasks       *execrt.NodeTaskManager
	KBVaults        []knowledge.VaultProvider
	KBRetriever     kernel.KnowledgeRetriever
	KBPromoter      kernel.KBPromoter
	KBDraftProposer kernel.KBDraftProposer
	KBGraduator     kernel.KBGraduator

	registry      *sdk.Registry
	workspaceDir  string
	configPath    string
	budgetMu      sync.Mutex
	budget        *execrt.SubprocessBudget
	reloadMu      sync.Mutex
	snapMu        sync.RWMutex
	enginesMu     sync.Mutex
	engines       []weak.Pointer[kernel.Engine]
	reloadHooksMu sync.Mutex
	reloadHooks   map[uint64]func(*config.Config, *pluginhost.Host)
	nextHookID    uint64
	closers       []io.Closer
	closeOnce     sync.Once
	closeErr      error
}

// DaemonConsoleLogs resolves whether long-lived daemon mode should emit console logs
// based on XTWIN_LOG_CONSOLE (defaulting to true unless explicitly disabled).
func DaemonConsoleLogs() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("XTWIN_LOG_CONSOLE"))) {
	case "0", "false", "no", "off":
		return false
	default:
		return true
	}
}

// Bootstrap loads configuration, initializes logging and storage, constructs MCP and built-in
// tool providers, initializes optional knowledge subsystems, and mounts L1/L2/L3 plugins and adapters.
// If any step fails, resources opened earlier in bootstrap are closed before returning the error.
func Bootstrap(ctx context.Context, opts Options) (*Container, error) {
	cfg := opts.Config
	if cfg == nil {
		var err error
		cfg, err = config.Load(opts.WorkspaceDir, opts.ConfigPath)
		if err != nil {
			return nil, err
		}
	}
	if !opts.SkipLogger {
		_ = logger.InitForRuntime(cfg.Workspace.LogDir, opts.ConsoleLogs, logger.LogLevel(strings.ToLower(strings.TrimSpace(opts.LogLevel))))
	}

	st, err := OpenWorkspaceStore(ctx, cfg)
	if err != nil {
		return nil, err
	}

	reg := opts.Registry
	if reg == nil {
		reg = sdk.DefaultRegistry()
	}

	wsDir := opts.WorkspaceDir
	cfgPath := opts.ConfigPath
	if strings.TrimSpace(wsDir) == "" && strings.TrimSpace(cfg.WorkspaceRoot) != "" {
		wsDir = cfg.WorkspaceRoot
	}
	if strings.TrimSpace(cfgPath) == "" && strings.TrimSpace(cfg.ConfigPath) != "" {
		cfgPath = cfg.ConfigPath
	}

	c := &Container{
		Config:       cfg,
		Store:        st,
		registry:     reg,
		workspaceDir: wsDir,
		configPath:   cfgPath,
	}

	var toolProviders []sdk.ToolProvider
	success := false
	defer func() {
		if success {
			return
		}
		if c.Tools == nil {
			for _, p := range toolProviders {
				if p != nil {
					_ = p.Close()
				}
			}
		}
		_ = c.Close()
	}()

	mcpMgr := mcp.NewManager(cfg.MCPServers)
	c.MCP = mcpMgr
	toolProvider := sdk.ToolProvider(mcpMgr)
	toolProviders = []sdk.ToolProvider{mcpMgr}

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
		c.Handoffs = hoTools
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
		vaults, _, kbErr := knowledge.BuildVaults(cfg.Knowledge, BuildGitVaultOptions(cfg, st)...)
		if kbErr != nil {
			return nil, kbErr
		}
		c.KBVaults = vaults
		syncer := knowledge.NewConfiguredSyncer(st, cfg.Knowledge)
		searcher := knowledge.NewConfiguredSearcher(st, cfg.Knowledge, vaults...)
		searcher.SetCodeRoots(cfg.CodeRoots()...)
		kbTools := knowledge.NewToolProvider(cfg.Knowledge, st, searcher, vaults...)
		gov := knowledge.NewGovernor(cfg.Knowledge, st, searcher, syncer, vaults...)
		gov.SetPluginsDir(cfg.Workspace.PluginsDir)
		kbTools.SetDraftProposer(gov.ProposeDraft)
		toolProviders = append(toolProviders, kbTools)
		c.KBRetriever = knowledge.NewPreDispatchRetriever(searcher, st)
		c.KBPromoter = &kernelKBPromoterAdapter{gov: gov, pluginsDir: cfg.Workspace.PluginsDir}
		c.KBDraftProposer = &kernelKBDraftProposerAdapter{gov: gov}
		c.KBGraduator = &kernelKBGraduatorAdapter{gov: gov, pluginsDir: cfg.Workspace.PluginsDir}
	}
	if len(toolProviders) > 1 {
		toolProvider = mcp.NewCompositeToolProvider(toolProviders...)
	}
	c.Tools = toolProvider

	host, err := pluginhost.LoadWithContext(ctx, cfg, reg, builtin.DefaultExecutorsWithSessions(cfg, toolProvider, st)...)
	if err != nil {
		return nil, err
	}
	c.Host = host
	c.closers = append(c.closers, mountConfiguredAdaptersWithClosers(cfg, st, host, c.SubprocessBudget())...)
	if len(cfg.RemoteNodes) > 0 {
		c.NodeTasks = execrt.NewNodeTaskManager(execrt.NodeTaskManagerOptions{
			Nodes:    cfg.RemoteNodes,
			Sessions: st,
			Tasks:    st,
			Usage:    st,
			Audit:    st,
			Budget:   cfg.Budget,
		})
		c.closers = append(c.closers, c.NodeTasks)
		c.wireNodeTaskRunner(cfg, host)
	}

	success = true
	return c, nil
}

// ToolProvider returns the composite ToolProvider if initialized, falling back to MCP.
func (c *Container) ToolProvider() sdk.ToolProvider {
	if c == nil {
		return nil
	}
	if c.Tools != nil {
		return c.Tools
	}
	return c.MCP
}

// ResolveKBVaults returns cached knowledge vaults or builds them on demand from Config and Store.
func (c *Container) ResolveKBVaults() ([]knowledge.VaultProvider, error) {
	if c != nil && c.KBVaults != nil {
		return c.KBVaults, nil
	}
	if c == nil || c.Config == nil {
		return nil, nil
	}
	vaults, _, err := knowledge.BuildVaults(c.Config.Knowledge, BuildGitVaultOptions(c.Config, c.Store)...)
	return vaults, err
}

// SubprocessBudget lazily constructs and caches a single SubprocessBudget per Container.
// When c.Store implements store.BudgetLeaseStore (e.g. PostgreSQL), it uses a distributed
// StoreBudgetCoordinator; otherwise it returns the process-wide default singleton for SQLite.
func (c *Container) SubprocessBudget() *execrt.SubprocessBudget {
	if c == nil {
		return execrt.DefaultSubprocessBudget()
	}
	c.budgetMu.Lock()
	defer c.budgetMu.Unlock()
	if c.budget != nil {
		return c.budget
	}
	if !store.IsNil(c.Store) {
		if leaseSt, ok := c.Store.(store.BudgetLeaseStore); ok {
			c.budget = execrt.NewSubprocessBudgetWithCoordinator(
				execrt.NewStoreBudgetCoordinator(leaseSt, execrt.StoreBudgetCoordinatorOptions{
					Total:               execrt.DefaultSubprocessTotal,
					ReservedInteractive: execrt.DefaultSubprocessReservedInteractive,
				}),
			)
			return c.budget
		}
	}
	c.budget = execrt.DefaultSubprocessBudget()
	return c.budget
}

// NewSubprocessBudget returns the Container's SubprocessBudget (delegating to SubprocessBudget).
func (c *Container) NewSubprocessBudget() *execrt.SubprocessBudget {
	return c.SubprocessBudget()
}

func (c *Container) wireNodeTaskRunner(cfg *config.Config, host *pluginhost.Host) {
	if c == nil || c.NodeTasks == nil || cfg == nil || host == nil {
		return
	}
	if strings.TrimSpace(cfg.Executor.NodeHost) == "" {
		return
	}
	if ex, ok := host.ResolveExecutor("cli"); ok {
		if cliExec, isCLI := ex.(*builtin.CLIExecutor); isCLI {
			cliExec.SetNodeTaskRunner(&runtimeNodeTaskRunner{mgr: c.NodeTasks})
		}
	}
}

type runtimeNodeTaskRunner struct {
	mgr *execrt.NodeTaskManager
}

func (r *runtimeNodeTaskRunner) RunDetached(ctx context.Context, req builtin.NodeTaskExecutionRequest) (sdk.DispatchResult, error) {
	if r == nil || r.mgr == nil {
		return sdk.DispatchResult{}, errcode.ErrConfigInvalid.WithMsg("node task manager is not configured")
	}
	if len(req.Command) == 0 || strings.TrimSpace(req.Command[0]) == "" {
		return sdk.DispatchResult{}, errcode.ErrConfigInvalid.WithMsg("node task command is required")
	}
	envMap := make(map[string]string, len(req.Env))
	for _, entry := range req.Env {
		if k, v, ok := strings.Cut(entry, "="); ok && k != "" {
			envMap[k] = v
		}
	}
	out, err := r.mgr.StartAndAttach(ctx, execrt.NodeTaskStartRequest{
		NodeName:  req.NodeName,
		TaskID:    req.TaskID,
		RequestID: req.RequestID,
		Actor:     req.Actor,
		AgentName: req.AgentName,
		Executor:  req.Executor,
		Channel:   req.Channel,
		ThreadID:  req.ThreadID,
		Title:     req.Title,
		Params: node.TaskStartParams{
			Command:    req.Command[0],
			Args:       req.Command[1:],
			CWD:        req.CWD,
			Stdin:      req.Stdin,
			Env:        envMap,
			TimeoutSec: req.TimeoutSec,
		},
	})
	if err != nil {
		return sdk.DispatchResult{}, err
	}
	if out.Status != node.TaskStateSucceeded {
		detail := logger.RedactSecrets(strings.TrimSpace(out.Error))
		if detail == "" {
			detail = logger.RedactSecrets(strings.TrimSpace(out.Stderr))
		}
		if detail == "" {
			detail = fmt.Sprintf("exit code %d (status=%s)", out.ExitCode, out.Status)
		}
		return sdk.DispatchResult{}, errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("node task %q on %q failed: %s", out.Handle, out.NodeName, detail))
	}
	output := strings.TrimSpace(out.Stdout)
	if output == "" {
		output = strings.TrimSpace(out.Output)
	}
	return sdk.DispatchResult{
		Executor:   req.Executor,
		AgentName:  req.AgentName,
		Output:     output,
		ExternalID: out.Handle,
		Usage:      out.Usage,
		DurationMS: out.DurationMS,
	}, nil
}

// NewEngine constructs a microkernel Engine wired with knowledge hooks, handoff wakeups,
// and action confirmation URL minting from the runtime container.
func (c *Container) NewEngine() *kernel.Engine {
	if c == nil {
		return nil
	}
	cfg := c.CurrentConfig()
	host := c.CurrentHost()
	eng := kernel.NewEngine(cfg, c.Store, host)
	if souls := snapshotWorkspaceAgentSouls(cfg); souls != nil {
		eng.SetAgentSoulSnapshot(souls)
	}
	c.trackEngine(eng)
	if c.KBRetriever != nil {
		eng.SetKnowledgeRetriever(c.KBRetriever)
	}
	if c.KBPromoter != nil {
		eng.SetKBPromoter(c.KBPromoter)
	}
	if c.KBDraftProposer != nil {
		eng.SetKBDraftProposer(c.KBDraftProposer)
	}
	if c.KBGraduator != nil {
		eng.SetKBGraduator(c.KBGraduator)
	}
	if c.Handoffs != nil {
		c.Handoffs.SetWakeupFunc(func(wakeCtx context.Context, receipt execrt.HandoffDispatchReceipt) error {
			text := fmt.Sprintf("Task %s handed off from %s (role=%s): %s", receipt.TaskID, receipt.FromAgent, receipt.Role, receipt.Summary)
			if cfgRef := c.CurrentConfig(); cfgRef != nil {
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
	if cfg != nil && (cfg.Web.Enabled || strings.TrimSpace(cfg.Web.PublicURL) != "") {
		eng.SetActionConfirmURLMinter(func(apr store.Approval, ttl time.Duration) string {
			return web.MintWorkspaceActionConfirmURL(c.CurrentConfig(), apr, ttl)
		})
	}
	return eng
}

// Close gracefully closes mounted tool providers, adapter closers, and the workspace store.
// Calling Close multiple times is safe and idempotent.
func (c *Container) Close() error {
	if c == nil {
		return nil
	}
	c.closeOnce.Do(func() {
		var errs []error
		if c.Tools != nil {
			if err := c.Tools.Close(); err != nil {
				errs = append(errs, err)
			}
		} else if c.MCP != nil {
			if err := c.MCP.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		for _, cl := range c.closers {
			if cl != nil {
				if err := cl.Close(); err != nil {
					errs = append(errs, err)
				}
			}
		}
		if !store.IsNil(c.Store) {
			if err := c.Store.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		c.closeErr = errors.Join(errs...)
	})
	return c.closeErr
}

// OpenWorkspaceStore opens the configured SQLite or PostgreSQL workspace repository.
func OpenWorkspaceStore(ctx context.Context, cfg *config.Config) (store.Repository, error) {
	if cfg == nil {
		return nil, errcode.ErrConfigInvalid.WithMsg("workspace config is required to open store")
	}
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
