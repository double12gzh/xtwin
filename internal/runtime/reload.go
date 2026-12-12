package runtime

import (
	"context"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"
	"weak"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/builtin"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/internal/web"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type runtimeReloadActorKey struct{}

// WithReloadActor attaches a caller actor identifier to ctx for runtime reload auditing.
func WithReloadActor(ctx context.Context, actor string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	trimmed := strings.TrimSpace(actor)
	if trimmed == "" {
		return ctx
	}
	return context.WithValue(ctx, runtimeReloadActorKey{}, trimmed)
}

func reloadActorFromContext(ctx context.Context) string {
	if ctx != nil {
		if actor, ok := ctx.Value(runtimeReloadActorKey{}).(string); ok && strings.TrimSpace(actor) != "" {
			return strings.TrimSpace(actor)
		}
		if actor := web.ReloadActorFromContext(ctx); actor != "" {
			return actor
		}
	}
	return "runtime"
}

// ReloadResult summarizes the outcome of an atomic Container.Reload operation.
type ReloadResult struct {
	Workspace             string `json:"workspace"`
	ReloadedAt            string `json:"reloaded_at"`
	PluginCount           int    `json:"plugin_count"`
	PackCount             int    `json:"pack_count"`
	AgentCount            int    `json:"agent_count"`
	PolicyChanged         bool   `json:"policy_changed"`
	PreviousPolicyVersion string `json:"previous_policy_version,omitempty"`
	PolicyVersion         string `json:"policy_version,omitempty"`
	AffectedTasks         int    `json:"affected_tasks,omitempty"`
	PreservedChannels     int    `json:"preserved_channels"`
}

func (r ReloadResult) toWebResult() web.RuntimeReloadResult {
	return web.RuntimeReloadResult{
		Workspace:             r.Workspace,
		ReloadedAt:            r.ReloadedAt,
		PluginCount:           r.PluginCount,
		PackCount:             r.PackCount,
		AgentCount:            r.AgentCount,
		PolicyChanged:         r.PolicyChanged,
		PreviousPolicyVersion: r.PreviousPolicyVersion,
		PolicyVersion:         r.PolicyVersion,
		AffectedTasks:         r.AffectedTasks,
		PreservedChannels:     r.PreservedChannels,
	}
}

// CurrentConfig returns the Container's active workspace Config snapshot.
func (c *Container) CurrentConfig() *config.Config {
	if c == nil {
		return nil
	}
	c.snapMu.RLock()
	cfg := c.Config
	c.snapMu.RUnlock()
	return cfg
}

// CurrentHost returns the Container's active plugin Host snapshot.
func (c *Container) CurrentHost() *pluginhost.Host {
	if c == nil {
		return nil
	}
	c.snapMu.RLock()
	host := c.Host
	c.snapMu.RUnlock()
	return host
}

func (c *Container) trackEngine(eng *kernel.Engine) {
	if c == nil || eng == nil {
		return
	}
	wp := weak.Make(eng)
	c.enginesMu.Lock()
	c.engines = append(c.engines, wp)
	c.enginesMu.Unlock()
}

func (c *Container) activeEngines() []*kernel.Engine {
	if c == nil {
		return nil
	}
	c.enginesMu.Lock()
	defer c.enginesMu.Unlock()
	if len(c.engines) == 0 {
		return nil
	}
	live := make([]*kernel.Engine, 0, len(c.engines))
	kept := c.engines[:0]
	for _, wp := range c.engines {
		if eng := wp.Value(); eng != nil {
			live = append(live, eng)
			kept = append(kept, wp)
		}
	}
	c.engines = kept
	return live
}

func (c *Container) registerReloadHook(fn func(*config.Config, *pluginhost.Host)) func() {
	if c == nil || fn == nil {
		return func() {}
	}
	c.reloadHooksMu.Lock()
	if c.reloadHooks == nil {
		c.reloadHooks = make(map[uint64]func(*config.Config, *pluginhost.Host))
	}
	c.nextHookID++
	id := c.nextHookID
	c.reloadHooks[id] = fn
	c.reloadHooksMu.Unlock()
	return func() {
		c.reloadHooksMu.Lock()
		delete(c.reloadHooks, id)
		c.reloadHooksMu.Unlock()
	}
}

func (c *Container) notifyReloadHooks(cfg *config.Config, host *pluginhost.Host) {
	if c == nil {
		return
	}
	c.reloadHooksMu.Lock()
	hooks := make([]func(*config.Config, *pluginhost.Host), 0, len(c.reloadHooks))
	for _, fn := range c.reloadHooks {
		if fn != nil {
			hooks = append(hooks, fn)
		}
	}
	c.reloadHooksMu.Unlock()
	for _, fn := range hooks {
		fn(cfg, host)
	}
}

// Reload atomically reloads workspace configuration, L1 plugins/packs (SOUL.md, SKILL.md,
// lockfile & security.enforce_on_load gates), and intake.Router rules while preserving active
// ServeableChannel listeners. On any pre-swap verification failure, the previous snapshot is retained.
func (c *Container) Reload(ctx context.Context) (ReloadResult, error) {
	if c == nil {
		return ReloadResult{}, errcode.ErrConfigInvalid.WithMsg("runtime container is not initialized")
	}

	c.reloadMu.Lock()
	defer c.reloadMu.Unlock()

	actor := reloadActorFromContext(ctx)
	recordReloadAudit := func(status, summary string) {
		if store.IsNil(c.Store) {
			return
		}
		_ = c.Store.RecordAudit(ctx, store.AuditEntry{
			RequestID: logger.RequestIDFromContext(ctx),
			Actor:     actor,
			Action:    "runtime.reload",
			Target:    "serve",
			Status:    status,
			Summary:   summary,
		})
	}

	oldCfg := c.CurrentConfig()
	oldHost := c.CurrentHost()

	newCfg, err := c.loadValidatedConfigForReload(oldCfg)
	if err != nil {
		recordReloadAudit("error", logger.RedactSecrets(err.Error()))
		return ReloadResult{}, err
	}
	if err := verifyWorkspaceAgentsBeforeReload(newCfg); err != nil {
		recordReloadAudit("error", logger.RedactSecrets(err.Error()))
		return ReloadResult{}, err
	}
	if _, err := intake.NewAdmissionFilter(newCfg.Admission, nil); err != nil {
		recordReloadAudit("error", logger.RedactSecrets(err.Error()))
		return ReloadResult{}, err
	}

	reg := c.registry
	if reg == nil {
		reg = sdk.DefaultRegistry()
	}
	newHost, err := pluginhost.LoadWithContext(ctx, newCfg, reg, builtin.DefaultExecutorsWithSessions(newCfg, c.Tools, c.Store)...)
	if err != nil {
		recordReloadAudit("error", logger.RedactSecrets(err.Error()))
		return ReloadResult{}, err
	}

	preserved := collectPreservedServeableChannels(oldHost)
	newClosers := mountConfiguredAdaptersWithPreserved(newCfg, c.Store, newHost, preserved, c.SubprocessBudget())
	c.wireNodeTaskRunner(newCfg, newHost)
	preservedCount := preserveCustomServeableChannels(oldHost, newHost, preserved)

	if err := intake.ValidateRouterConfig(newCfg, newHost); err != nil {
		closeAllQuietly(newClosers)
		recordReloadAudit("error", logger.RedactSecrets(err.Error()))
		return ReloadResult{}, err
	}
	agentSouls := snapshotWorkspaceAgentSouls(newCfg)

	var newVision *intake.VisionEnricher
	if visCfg := newCfg.EffectiveVision(); visCfg.Enabled {
		newVision = intake.NewVisionEnricher(visCfg, newCfg.Workspace.DataDir)
	}

	var gate store.GateState
	if !store.IsNil(c.Store) {
		gate, _ = c.Store.GetGateState(ctx)
	}
	prevPolicyVer := guard.ComputePolicyVersion(oldCfg, gate)
	currPolicyVer := guard.ComputePolicyVersion(newCfg, gate)

	engines := c.activeEngines()
	var (
		policyChanged bool
		affectedTasks int
	)
	for _, eng := range engines {
		report, engErr := eng.ReloadRuntimeWithSouls(ctx, newCfg, newHost, nil, newVision, agentSouls, "runtime_reload")
		if engErr != nil {
			closeAllQuietly(newClosers)
			recordReloadAudit("error", logger.RedactSecrets(engErr.Error()))
			return ReloadResult{}, engErr
		}
		if prevPolicyVer != currPolicyVer {
			policyChanged = true
		}
		affectedTasks += report.AffectedTasks
		if report.CurrentPolicyVersion != "" {
			currPolicyVer = report.CurrentPolicyVersion
		}
	}
	if len(engines) == 0 && prevPolicyVer != currPolicyVer {
		policyChanged = true
	}

	c.snapMu.Lock()
	c.Config = newCfg
	c.Host = newHost
	if len(newClosers) > 0 {
		c.closers = append(c.closers, newClosers...)
	}
	c.snapMu.Unlock()

	c.notifyReloadHooks(newCfg, newHost)

	res := ReloadResult{
		Workspace:             newCfg.Workspace.Name,
		ReloadedAt:            time.Now().UTC().Format(time.RFC3339),
		PluginCount:           len(newHost.List()),
		PackCount:             len(newHost.DeclarativePacks()),
		AgentCount:            len(newCfg.Agents) + len(newHost.DeclarativeAgents()),
		PolicyChanged:         policyChanged,
		PreviousPolicyVersion: prevPolicyVer,
		PolicyVersion:         currPolicyVer,
		AffectedTasks:         affectedTasks,
		PreservedChannels:     preservedCount,
	}
	recordReloadAudit("ok", fmt.Sprintf("plugins=%d packs=%d agents=%d policy_changed=%v affected_tasks=%d preserved_channels=%d",
		res.PluginCount, res.PackCount, res.AgentCount, res.PolicyChanged, res.AffectedTasks, res.PreservedChannels))
	return res, nil
}

func (c *Container) loadValidatedConfigForReload(oldCfg *config.Config) (*config.Config, error) {
	wsDir := strings.TrimSpace(c.workspaceDir)
	cfgPath := strings.TrimSpace(c.configPath)
	if wsDir == "" && oldCfg != nil {
		wsDir = strings.TrimSpace(oldCfg.WorkspaceRoot)
	}
	if cfgPath == "" && oldCfg != nil {
		cfgPath = strings.TrimSpace(oldCfg.ConfigPath)
	}
	if cfgPath != "" || wsDir != "" {
		return config.Load(wsDir, cfgPath)
	}
	if oldCfg == nil {
		return nil, errcode.ErrConfigNotFound.WithMsg("workspace config path is not configured")
	}
	cfgCopy := *oldCfg
	if err := cfgCopy.Validate(); err != nil {
		return nil, err
	}
	return &cfgCopy, nil
}

func snapshotWorkspaceAgentSouls(cfg *config.Config) map[string]string {
	if cfg == nil {
		return nil
	}
	out := make(map[string]string, len(cfg.Agents))
	for name := range cfg.Agents {
		out[strings.ToLower(strings.TrimSpace(name))] = cfg.ReadAgentSoul(name)
	}
	return out
}

func verifyWorkspaceAgentsBeforeReload(cfg *config.Config) error {
	if cfg == nil {
		return errcode.ErrConfigInvalid.WithMsg("config is nil")
	}
	if problems := cfg.ValidateAgentSoulFragments(); len(problems) > 0 {
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("invalid SOUL.md fragment directive(s): %s", strings.Join(problems, "; ")))
	}
	names := make([]string, 0, len(cfg.Agents))
	for name := range cfg.Agents {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		ag := cfg.Agents[name]
		for _, p := range []string{ag.SoulFile, ag.MemoryFile} {
			trimmed := strings.TrimSpace(p)
			if trimmed == "" {
				continue
			}
			fi, err := os.Lstat(trimmed)
			if err != nil {
				if os.IsNotExist(err) {
					continue
				}
				return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("failed inspecting agent %q file %q: %v", name, trimmed, err)).Wrap(err)
			}
			if fi.Mode()&os.ModeSymlink != 0 {
				return errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("agent %q file %q must not be a symlink", name, trimmed))
			}
			if !fi.Mode().IsRegular() {
				return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("agent %q file %q must be a regular file", name, trimmed))
			}
		}
	}
	return nil
}

func collectPreservedServeableChannels(host *pluginhost.Host) map[string]sdk.ServeableChannel {
	if host == nil {
		return nil
	}
	out := make(map[string]sdk.ServeableChannel)
	for _, ch := range host.Channels() {
		if sc, ok := ch.(sdk.ServeableChannel); ok && sc != nil {
			key := strings.ToLower(strings.TrimSpace(ch.Name()))
			if key != "" {
				out[key] = sc
			}
		}
	}
	return out
}

func preserveCustomServeableChannels(oldHost, newHost *pluginhost.Host, preserved map[string]sdk.ServeableChannel) int {
	if newHost == nil || len(preserved) == 0 {
		return 0
	}
	oldSources := make(map[string]string)
	if oldHost != nil {
		for _, info := range oldHost.List() {
			if info.Kind == sdk.PluginKindChannel {
				oldSources[strings.ToLower(strings.TrimSpace(info.Name))] = info.Source
			}
		}
	}
	newChannels := make(map[string]sdk.Channel)
	for _, ch := range newHost.Channels() {
		if ch != nil {
			newChannels[strings.ToLower(strings.TrimSpace(ch.Name()))] = ch
		}
	}

	keys := make([]string, 0, len(preserved))
	for k := range preserved {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	count := 0
	for _, key := range keys {
		sc := preserved[key]
		curCh, exists := newChannels[key]
		if exists && curCh == sdk.Channel(sc) {
			count++
			continue
		}
		src := oldSources[key]
		// Only keep non-adapter channels (such as L2/L3/custom test channels) or channels still present in newHost.
		if src == adapterPluginSource && !exists {
			continue
		}
		if src == "" {
			src = "preserved"
		}
		newHost.MountChannel(sc, src)
		count++
	}
	return count
}

func closeAllQuietly(closers []io.Closer) {
	for _, cl := range closers {
		if cl != nil {
			_ = cl.Close()
		}
	}
}

func (c *Container) runReloadSignalLoop(ctx context.Context, sigCh <-chan os.Signal) {
	if c == nil || sigCh == nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case sig, ok := <-sigCh:
			if !ok {
				return
			}
			sigName := "SIGHUP"
			if sig != nil {
				sigName = sig.String()
			}
			reloadCtx, _ := logger.EnsureRequestID(context.WithoutCancel(ctx), "sighup")
			res, err := c.Reload(WithReloadActor(reloadCtx, "signal:"+sigName))
			if err != nil {
				logger.Warn(reloadCtx, "runtime hot reload failed; keeping previous snapshot",
					zap.String("signal", sigName),
					zap.String("error", logger.RedactSecrets(err.Error())),
				)
				continue
			}
			logger.Info(reloadCtx, "runtime hot reload succeeded",
				zap.String("signal", sigName),
				zap.Int("plugins", res.PluginCount),
				zap.Int("packs", res.PackCount),
				zap.Int("agents", res.AgentCount),
				zap.Bool("policy_changed", res.PolicyChanged),
				zap.Int("preserved_channels", res.PreservedChannels),
			)
		}
	}
}
