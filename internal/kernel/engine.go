package kernel

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/kernel/tools"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// PluginResolver provides Executors and Hooks from the unified L1/L2/L3 plugin host.
type PluginResolver interface {
	ResolveExecutor(name string) (sdk.Executor, bool)
	EvaluateHooks(ctx context.Context, stage sdk.HookStage, payload sdk.HookPayload) (sdk.HookDecision, error)
}

// ChannelProvider is an optional interface implemented by PluginResolver to expose mounted Channels
// for proactive interactive approval cards when ALL_MANUAL gates an incoming event.
type ChannelProvider interface {
	Channels() []sdk.Channel
}

const (
	defaultShortCircuitStatus   = "fast_reply"
	auditActionBeforeRoute      = "event.before_route"
	auditActionBeforeDispatch   = "event.before_dispatch"
	auditActionRouteOverride    = "event.route_override"
	metricOtherLabel            = "other"
	metricStatusDenied          = "denied"
	metricStatusDuplicate       = "duplicate"
	metricStatusError           = "error"
	metricStatusPendingApproval = "pending_approval"
	metricStatusGateBlocked     = "gate_blocked"
	metricStatusInFlight        = "in_flight"
)

// EngineMetricsSnapshot holds zero-PII runtime counters captured by Engine.
type EngineMetricsSnapshot struct {
	EventsByChannelStatus  map[EventMetricKey]int64
	AdmissionDropsByReason map[string]int64
	ObserveShadowTotal     int64
}

// HandleResult summarizes the outcome of processing one Event through the microkernel.
type HandleResult struct {
	RequestID           string              `json:"request_id"`
	Status              string              `json:"status"` // ok | control | pending_approval | gate_blocked | ignored | duplicate | fast_reply | observe_shadow
	Route               intake.RouteResult  `json:"route"`
	Reply               string              `json:"reply"`
	SuppressSourceReply bool                `json:"suppress_source_reply,omitempty"`
	Dispatch            *sdk.DispatchResult `json:"dispatch,omitempty"`
	Attention           *sdk.Attention      `json:"attention,omitempty"`
	GateState           *store.GateState    `json:"gate_state,omitempty"`
	Approval            *store.Approval     `json:"approval,omitempty"`
	MenuCard            *MenuCardView       `json:"menu_card,omitempty"`
	DurationMS          int64               `json:"duration_ms"`
}

// EngineStore defines the minimal persistence contract required by the microkernel Engine.
// It is composed from store subdomain interfaces and contains zero storage-engine specifics.
type EngineStore interface {
	store.GateStore
	store.TaskStore
	store.AuditStore
	store.ApprovalStore
	store.UsageStore
	store.SessionStore
	store.InboundDedupStore
	store.EffectStore
	store.KBDraftStore
}

type engineSnapshot struct {
	cfg        *config.Config
	plugins    PluginResolver
	admission  *intake.AdmissionFilter
	vision     *intake.VisionEnricher
	agentSouls map[string]string
}

// Engine executes the end-to-end XTwin microkernel pipeline.
type Engine struct {
	cfg            *config.Config
	store          EngineStore
	router         *intake.Router
	admission      *intake.AdmissionFilter
	vision         *intake.VisionEnricher
	classifierMu   sync.RWMutex
	classifier     intake.IntentClassifier
	plugins        PluginResolver
	snapshot       atomic.Pointer[engineSnapshot]
	reloadMu       sync.Mutex
	dedup          *intake.IdempotencyCache
	outbox         *execrt.EffectRunner
	stormCoalescer *intake.StormCoalescer
	procBudgetMu   sync.RWMutex
	procBudget     *execrt.SubprocessBudget
	knowledge      knowledgeDeps
	actions        actionDeps
	menuMu         sync.RWMutex
	menu           *MenuService
	radarMu        sync.RWMutex
	radar          *RadarService
	tools          toolDeps
	metrics        metricsState
	contextNotes   contextOnlyNotesState
	sideEffects    sideEffectRunner
	clockMu        sync.RWMutex
	nowFunc        func() time.Time
	mandateState   mandateRuntimeState
	extMu          sync.RWMutex
	pluginPolicies []sdk.DispatchPolicy
	customPolicies []sdk.DispatchPolicy
	pluginHandlers []sdk.ApprovalHandler
	customHandlers []sdk.ApprovalHandler
}

// NewEngine creates an Engine wired with workspace config, persistence store, and plugin host.
func NewEngine(cfg *config.Config, st EngineStore, plugins PluginResolver) *Engine {
	if store.IsNil(st) {
		st = nil
	}
	r := intake.NewRouter(cfg)
	if dp, ok := plugins.(intake.DeclarativeProvider); ok && dp != nil {
		r.RegisterAgents(dp.DeclarativeAgents())
	}
	syncRouterAutoReplyOverrides(context.Background(), r, st)
	var (
		admFilter  *intake.AdmissionFilter
		classifier intake.IntentClassifier
		vision     *intake.VisionEnricher
	)
	if cfg != nil {
		var admErr error
		admFilter, admErr = intake.NewAdmissionFilter(cfg.Admission, r)
		if admErr != nil {
			logger.Warn(context.Background(), "failed to initialize admission filter; falling back to pass-through", zap.Error(admErr))
			admFilter, _ = intake.NewAdmissionFilter(config.AdmissionConfig{Enabled: false}, r)
		}
		if cfg.Admission.Classifier.Enabled {
			classifier = intake.NewHTTPIntentClassifier(cfg.Admission.Classifier)
		}
		if visCfg := cfg.EffectiveVision(); visCfg.Enabled {
			vision = intake.NewVisionEnricher(visCfg, cfg.Workspace.DataDir)
		}
	}
	var outbox *execrt.EffectRunner
	if st != nil {
		outbox = execrt.NewEffectRunner(st)
	}
	var (
		resTools       *tools.ResourceToolProvider
		skillRefTools  *pluginhost.SkillReferenceToolProvider
		stormCoalescer *intake.StormCoalescer
		defaultAgent   string
	)
	if cfg != nil {
		if strings.TrimSpace(cfg.Workspace.DataDir) != "" {
			resTools = tools.NewResourceToolProvider(cfg.Workspace.DataDir)
		}
		if strings.TrimSpace(cfg.Workspace.PluginsDir) != "" {
			skillRefTools = pluginhost.NewSkillReferenceToolProvider(cfg.Workspace.PluginsDir)
		}
		if stormSt, ok := st.(store.StormFlightStore); ok && !store.IsNil(stormSt) {
			stormCoalescer = intake.NewStormCoalescerWithCoordinator(
				cfg.Admission.StormWindowDuration(),
				intake.NewStoreStormCoordinator(stormSt),
			)
		} else {
			stormCoalescer = intake.NewStormCoalescer(cfg.Admission.StormWindowDuration())
		}
		defaultAgent = cfg.Roles.Default
	}
	var maxHops int
	if cfg != nil {
		maxHops = cfg.Gate.EffectiveMaxHandoffHops()
	}
	taskTools := intake.NewTaskHandbackToolProvider(st, defaultAgent, st)
	handoffTools := execrt.NewTaskHandoffToolProvider(st, st, maxHops)
	eng := &Engine{
		cfg:            cfg,
		store:          st,
		router:         r,
		admission:      admFilter,
		vision:         vision,
		classifier:     classifier,
		plugins:        plugins,
		dedup:          intake.NewIdempotencyCache(2000),
		outbox:         outbox,
		stormCoalescer: stormCoalescer,
		actions:        actionDeps{},
		tools: toolDeps{
			resource:  resTools,
			tasks:     taskTools,
			handoffs:  handoffTools,
			skillRefs: skillRefTools,
		},
		metrics: metricsState{
			eventCounts:    make(map[EventMetricKey]int64),
			admissionDrops: make(map[string]int64),
		},
	}
	eng.snapshot.Store(&engineSnapshot{
		cfg:       cfg,
		plugins:   plugins,
		admission: admFilter,
		vision:    vision,
	})
	eng.syncPluginExtensions(plugins)
	eng.menu = eng.newMenuService()
	eng.radar = eng.newRadarService()
	return eng
}

func (e *Engine) currentSnapshot() *engineSnapshot {
	if e == nil {
		return &engineSnapshot{}
	}
	if snap := e.snapshot.Load(); snap != nil {
		return snap
	}
	return &engineSnapshot{
		cfg:       e.cfg,
		plugins:   e.plugins,
		admission: e.admission,
		vision:    e.vision,
	}
}

func (e *Engine) currentPlugins() PluginResolver {
	return e.currentSnapshot().plugins
}

func (e *Engine) currentAdmission() *intake.AdmissionFilter {
	return e.currentSnapshot().admission
}

// SetAgentSoulSnapshot sets an immutable in-memory map of normalized agent_name -> SOUL.md content
// on Engine's active snapshot so live dispatches never read partially-written files from disk.
func (e *Engine) SetAgentSoulSnapshot(souls map[string]string) {
	if e == nil {
		return
	}
	e.reloadMu.Lock()
	defer e.reloadMu.Unlock()
	cur := e.currentSnapshot()
	e.snapshot.Store(&engineSnapshot{
		cfg:        cur.cfg,
		plugins:    cur.plugins,
		admission:  cur.admission,
		vision:     cur.vision,
		agentSouls: cloneSoulSnapshot(souls),
	})
}

func cloneSoulSnapshot(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[strings.ToLower(strings.TrimSpace(k))] = v
	}
	return out
}

// ReloadRuntime atomically validates and swaps workspace config, plugin host, admission filter,
// vision enricher, and routing rules without interrupting active requests or channel listeners.
// When the workspace policy version changes across the reload, NotifyPolicyChanged is invoked.
func (e *Engine) ReloadRuntime(
	ctx context.Context,
	newCfg *config.Config,
	newPlugins PluginResolver,
	newAdmission *intake.AdmissionFilter,
	newVision *intake.VisionEnricher,
	reason string,
) (PolicyChangeReport, error) {
	return e.ReloadRuntimeWithSouls(ctx, newCfg, newPlugins, newAdmission, newVision, nil, reason)
}

// ReloadRuntimeWithSouls atomically validates and swaps workspace config, plugin host, admission filter,
// vision enricher, cached workspace SOUL.md snapshot, and routing rules without interrupting active work.
func (e *Engine) ReloadRuntimeWithSouls(
	ctx context.Context,
	newCfg *config.Config,
	newPlugins PluginResolver,
	newAdmission *intake.AdmissionFilter,
	newVision *intake.VisionEnricher,
	agentSouls map[string]string,
	reason string,
) (PolicyChangeReport, error) {
	if e == nil {
		return PolicyChangeReport{}, nil
	}
	if newCfg == nil {
		return PolicyChangeReport{}, errcode.ErrConfigInvalid.WithMsg("config is nil")
	}

	e.reloadMu.Lock()
	defer e.reloadMu.Unlock()

	var decl intake.DeclarativeProvider
	if dp, ok := newPlugins.(intake.DeclarativeProvider); ok && dp != nil {
		decl = dp
	}
	if err := intake.ValidateRouterConfig(newCfg, decl); err != nil {
		return PolicyChangeReport{}, err
	}
	if newAdmission == nil {
		adm, err := intake.NewAdmissionFilter(newCfg.Admission, e.router)
		if err != nil {
			return PolicyChangeReport{}, err
		}
		newAdmission = adm
	}

	prevPolicyVer := e.CurrentPolicyVersion(ctx)

	if e.router != nil {
		if err := e.router.Reload(newCfg, decl); err != nil {
			return PolicyChangeReport{}, err
		}
		syncRouterAutoReplyOverrides(ctx, e.router, e.store)
	}

	e.snapshot.Store(&engineSnapshot{
		cfg:        newCfg,
		plugins:    newPlugins,
		admission:  newAdmission,
		vision:     newVision,
		agentSouls: cloneSoulSnapshot(agentSouls),
	})
	e.syncPluginExtensions(newPlugins)
	e.updatePolicyConfigs(newCfg)
	e.InvalidateMenuCache()

	currPolicyVer := e.CurrentPolicyVersion(ctx)
	if prevPolicyVer != currPolicyVer {
		return e.NotifyPolicyChanged(ctx, guard.NonEmpty(strings.TrimSpace(reason), "runtime_reload")), nil
	}
	return PolicyChangeReport{CurrentPolicyVersion: currPolicyVer}, nil
}

func (e *Engine) newMenuService() *MenuService {
	if e == nil {
		return nil
	}
	return NewMenuService(MenuServiceDeps{
		Cfg:     e.currentConfig(),
		Plugins: e.currentPlugins(),
		GetCfg: func() *config.Config {
			return e.currentConfig()
		},
		GetPlugins: func() PluginResolver {
			return e.currentPlugins()
		},
		Store: e.store,
		HandleAction: func(ctx context.Context, act sdk.ActionEvent) (sdk.ActionOutcome, error) {
			if e == nil {
				return sdk.ActionOutcome{}, errcode.ErrConfigInvalid.WithMsg("engine is nil")
			}
			return e.HandleAction(ctx, act)
		},
		RecordAudit: func(ctx context.Context, actor, action, target, status, summary string, durationMS int64) {
			if e == nil {
				return
			}
			e.recordAudit(ctx, actor, action, target, status, summary, durationMS)
		},
		ResolveAgentAdmissionMode: func(agentName string) string {
			if e == nil {
				return ""
			}
			return e.resolveAgentAdmissionMode(agentName)
		},
		ResolveAgentAutoReply: func(ctx context.Context, agentName string) (bool, bool, string) {
			if e == nil {
				return false, false, autoReplySourceDefault
			}
			return e.Radar().ResolveAgentAutoReplyPolicy(ctx, agentName)
		},
		OnAutoReplyOverrideChanged: func(agentName, val string) {
			if e != nil && e.router != nil {
				e.router.SetRuntimeAutoReplyOverride(agentName, val)
			}
		},
		ResolveKnownAgent: func(name string) (string, string, bool) {
			if e == nil {
				return "", "", false
			}
			return e.resolveKnownAgent(name)
		},
		UpdateExternalApprovalCard: func(ctx context.Context, apr store.Approval, fallbackChannel string, outcome sdk.ActionOutcome, actorID string) {
			if e == nil {
				return
			}
			e.updateExternalApprovalCard(ctx, apr, fallbackChannel, outcome, actorID)
		},
	})
}

func syncRouterAutoReplyOverrides(ctx context.Context, r *intake.Router, st EngineStore) {
	if r == nil {
		return
	}
	ovStore, ok := st.(store.AgentRuntimeOverrideStore)
	if !ok || store.IsNil(ovStore) {
		return
	}
	qCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	items, err := ovStore.ListAgentRuntimeOverrides(qCtx)
	if err != nil {
		logger.Warn(ctx, "failed loading agent runtime overrides; keeping existing map", zap.Error(err))
		return
	}
	overrides := make(map[string]bool, len(items))
	for _, it := range items {
		if allowed, explicit := it.AutoReplyPolicy(); explicit {
			overrides[it.AgentName] = allowed
		}
	}
	r.SetRuntimeAutoReplyOverrides(overrides)
}

// Menu returns the Engine's MenuService, lazily initializing one for struct-literal test Engines.
func (e *Engine) Menu() *MenuService {
	if e == nil {
		return nil
	}
	e.menuMu.RLock()
	svc := e.menu
	e.menuMu.RUnlock()
	if svc != nil {
		return svc
	}
	e.menuMu.Lock()
	defer e.menuMu.Unlock()
	if e.menu == nil {
		e.menu = e.newMenuService()
	}
	return e.menu
}

// RefreshMenuHealth probes each channel's Health(ctx) under menuHealthProbeTimeout and updates
// MenuService's in-memory SWR health snapshot cache.
func (e *Engine) RefreshMenuHealth(ctx context.Context, channels ...sdk.Channel) {
	if e != nil {
		e.Menu().RefreshMenuHealth(ctx, channels...)
	}
}

// StartMenuHealthRefresher runs an immediate background channel health refresh and continues
// refreshing every interval until ctx is canceled.
func (e *Engine) StartMenuHealthRefresher(ctx context.Context, channels []sdk.Channel, interval time.Duration) {
	if e != nil {
		e.Menu().StartMenuHealthRefresher(ctx, channels, interval)
	}
}

// MenuRevision returns the Engine's current monotonic `/menu` projection revision.
func (e *Engine) MenuRevision() uint64 {
	if e == nil {
		return 0
	}
	return e.Menu().MenuRevision()
}

// InvalidateMenuCache increments Engine's `/menu` revision and drops any cached snapshot immediately.
func (e *Engine) InvalidateMenuCache() uint64 {
	if e == nil {
		return 0
	}
	return e.Menu().InvalidateMenuCache()
}

func (e *Engine) newRadarService() *RadarService {
	if e == nil {
		return nil
	}
	return NewRadarService(RadarServiceDeps{
		Cfg:       e.currentConfig(),
		Admission: e.currentAdmission(),
		GetCfg: func() *config.Config {
			return e.currentConfig()
		},
		GetAdmission: func() *intake.AdmissionFilter {
			return e.currentAdmission()
		},
		Store:  e.store,
		Router: e.router,
		Outbox: e.outbox,
		ResolveChannel: func(preferred string) sdk.Channel {
			if e == nil {
				return nil
			}
			return e.resolveChannel(preferred)
		},
		RouteEvent: func(ev sdk.Event) intake.RouteMatch {
			if e == nil {
				return (&intake.Router{}).RouteEvent(ev)
			}
			return e.RouteEvent(ev)
		},
		RequestApproval: func(ctx context.Context, kind, targetAgent, subject string, payload ApprovalPayload, channel, threadID string) (store.Approval, error) {
			if e == nil {
				return store.Approval{}, errcode.ErrConfigInvalid.WithMsg("engine is nil")
			}
			return e.RequestApproval(ctx, kind, targetAgent, subject, payload, channel, threadID)
		},
		MintActionConfirmURL: func(apr store.Approval) string {
			if e == nil {
				return ""
			}
			return e.MintActionConfirmURL(apr)
		},
		SendApprovalCardWithOutbox: func(ctx context.Context, targetCh sdk.InteractiveChannel, threadID string, card sdk.ApprovalCard) (string, error) {
			if e == nil {
				return "", errcode.ErrConfigInvalid.WithMsg("engine is nil")
			}
			return e.sendApprovalCardWithOutbox(ctx, targetCh, threadID, card)
		},
		FindActiveThreadExternalTask: func(ctx context.Context, channel, threadID, agentName string) (store.Task, asyncDispatchContext, bool) {
			if e == nil {
				return store.Task{}, asyncDispatchContext{}, false
			}
			return e.findActiveThreadExternalTask(ctx, channel, threadID, agentName)
		},
		CloseAndSyncExternalTask: func(ctx context.Context, taskID, externalID, reason, actorID string) {
			if e == nil {
				return
			}
			e.closeAndSyncExternalTask(ctx, taskID, externalID, reason, actorID)
		},
		RecordAudit: func(ctx context.Context, actor, action, target, status, summary string, durationMS int64) {
			if e == nil {
				return
			}
			e.recordAudit(ctx, actor, action, target, status, summary, durationMS)
		},
		InvalidateMenuCache: func() uint64 {
			if e == nil {
				return 0
			}
			return e.InvalidateMenuCache()
		},
	})
}

// Radar returns the Engine's RadarService, lazily initializing one for struct-literal test Engines.
func (e *Engine) Radar() *RadarService {
	if e == nil {
		return nil
	}
	e.radarMu.RLock()
	svc := e.radar
	e.radarMu.RUnlock()
	if svc != nil {
		return svc
	}
	e.radarMu.Lock()
	defer e.radarMu.Unlock()
	if e.radar == nil {
		e.radar = e.newRadarService()
	}
	return e.radar
}

// ObserveOwnerGroupActivity implements Track A passive owner auto-resolution for pending group drafts.
func (e *Engine) ObserveOwnerGroupActivity(ctx context.Context, ev sdk.Event) (int, error) {
	return e.Radar().ObserveOwnerGroupActivity(ctx, ev)
}

// RecordRadarFollowup records a newly arrived followup message ID onto the Engine's watermark tracker.
func (e *Engine) RecordRadarFollowup(threadID, followupMsgID string, at time.Time) {
	e.Radar().RecordRadarFollowup(threadID, followupMsgID, at)
}

// ConsumeRadarFollowup clears consumed followup IDs up to targetMsgID for threadID.
func (e *Engine) ConsumeRadarFollowup(threadID, targetMsgID string) {
	e.Radar().ConsumeRadarFollowup(threadID, targetMsgID)
}

// EvaluateTaskSLAAlerts evaluates open external tasks against configured SLA reminder thresholds.
func (e *Engine) EvaluateTaskSLAAlerts(ctx context.Context, now time.Time, sendFn func(context.Context, guard.SLAThresholdAlert) error) (guard.SLAEvalResult, error) {
	return e.Radar().EvaluateTaskSLAAlerts(ctx, now, sendFn)
}

// VisionEnricher returns the Engine's optional VisionEnricher (may be nil when disabled).
func (e *Engine) VisionEnricher() *intake.VisionEnricher {
	if e == nil {
		return nil
	}
	return e.currentSnapshot().vision
}

// SetIntentClassifier attaches an optional Stage-2 IntentClassifier override to Engine.
func (e *Engine) SetIntentClassifier(c intake.IntentClassifier) {
	if e == nil {
		return
	}
	e.classifierMu.Lock()
	e.classifier = c
	e.classifierMu.Unlock()
}

func (e *Engine) intentClassifier() intake.IntentClassifier {
	if e == nil {
		return nil
	}
	e.classifierMu.RLock()
	c := e.classifier
	e.classifierMu.RUnlock()
	return c
}

// StormCoalescer returns Engine's active group alert StormCoalescer (may be nil when disabled).
func (e *Engine) StormCoalescer() *intake.StormCoalescer {
	if e == nil {
		return nil
	}
	return e.stormCoalescer
}

// Router returns the Engine's deterministic Router.
func (e *Engine) Router() *intake.Router {
	if e == nil {
		return nil
	}
	return e.router
}

// ParseRoute exposes deterministic zero-token routing preview for channel progress hooks.
func (e *Engine) ParseRoute(text string) intake.RouteResult {
	return e.router.Parse(text)
}

// RouteEvent exposes event-aware 6-layer deterministic routing.
func (e *Engine) RouteEvent(ev sdk.Event) intake.RouteMatch {
	if e == nil || e.router == nil {
		return (&intake.Router{}).RouteEvent(ev)
	}
	return e.router.RouteEvent(ev)
}

// PreviewAdmission evaluates Stage-1 admission, routing, and observe mode without side effects.
func (e *Engine) PreviewAdmission(ev sdk.Event) (intake.AdmissionPreview, error) {
	cfg := e.currentConfig()
	if e == nil || cfg == nil {
		return intake.AdmissionPreview{}, nil
	}
	var dp intake.DeclarativeProvider
	if d, ok := e.currentPlugins().(intake.DeclarativeProvider); ok {
		dp = d
	}
	return intake.EvaluateAdmissionPreview(*cfg, e.router, dp, ev)
}

// hasConfiguredOwners reports whether any non-empty gate.owner_ids entry exists.
func (e *Engine) hasConfiguredOwners() bool {
	cfg := e.currentConfig()
	if e == nil || cfg == nil {
		return false
	}
	return guard.HasConfiguredOwnerIDs(cfg.Gate.OwnerIDs)
}

func (e *Engine) syncPluginExtensions(plugins PluginResolver) {
	if e == nil {
		return
	}
	var policies []sdk.DispatchPolicy
	if dp, ok := plugins.(DispatchPolicyProvider); ok && dp != nil {
		policies = dp.DispatchPolicies()
	}
	var handlers []sdk.ApprovalHandler
	if ah, ok := plugins.(ApprovalHandlerProvider); ok && ah != nil {
		handlers = ah.ApprovalHandlers()
	}
	e.extMu.Lock()
	e.pluginPolicies = append([]sdk.DispatchPolicy(nil), policies...)
	e.pluginHandlers = append([]sdk.ApprovalHandler(nil), handlers...)
	e.extMu.Unlock()
	e.refreshRouterPolicies()
}

func (e *Engine) refreshRouterPolicies() {
	if e == nil || e.router == nil {
		return
	}
	e.router.SetDispatchPolicies(e.dispatchPolicies()...)
}

// SetDispatchPolicies replaces explicitly attached DispatchPolicy extensions on Engine.
func (e *Engine) SetDispatchPolicies(policies ...sdk.DispatchPolicy) {
	if e == nil {
		return
	}
	clean := make([]sdk.DispatchPolicy, 0, len(policies))
	for _, p := range policies {
		if p != nil {
			clean = append(clean, p)
		}
	}
	e.extMu.Lock()
	e.customPolicies = clean
	e.extMu.Unlock()
	e.refreshRouterPolicies()
}

// RegisterDispatchPolicy appends an explicit DispatchPolicy extension onto Engine.
func (e *Engine) RegisterDispatchPolicy(p sdk.DispatchPolicy) {
	if e == nil || p == nil {
		return
	}
	e.extMu.Lock()
	e.customPolicies = append(e.customPolicies, p)
	e.extMu.Unlock()
	e.refreshRouterPolicies()
}

// SetApprovalHandlers replaces explicitly attached ApprovalHandler extensions on Engine.
func (e *Engine) SetApprovalHandlers(handlers ...sdk.ApprovalHandler) {
	if e == nil {
		return
	}
	clean := make([]sdk.ApprovalHandler, 0, len(handlers))
	for _, h := range handlers {
		if h != nil {
			clean = append(clean, h)
		}
	}
	e.extMu.Lock()
	e.customHandlers = clean
	e.extMu.Unlock()
}

// RegisterApprovalHandler appends an explicit ApprovalHandler extension onto Engine.
func (e *Engine) RegisterApprovalHandler(h sdk.ApprovalHandler) {
	if e == nil || h == nil {
		return
	}
	e.extMu.Lock()
	e.customHandlers = append(e.customHandlers, h)
	e.extMu.Unlock()
}

func (e *Engine) dispatchPolicies() []sdk.DispatchPolicy {
	if e == nil {
		return nil
	}
	e.extMu.RLock()
	defer e.extMu.RUnlock()
	out := make([]sdk.DispatchPolicy, 0, len(e.pluginPolicies)+len(e.customPolicies))
	out = append(out, e.pluginPolicies...)
	out = append(out, e.customPolicies...)
	return out
}

func (e *Engine) approvalHandlers() []sdk.ApprovalHandler {
	if e == nil {
		return nil
	}
	e.extMu.RLock()
	defer e.extMu.RUnlock()
	out := make([]sdk.ApprovalHandler, 0, len(e.pluginHandlers)+len(e.customHandlers))
	out = append(out, e.pluginHandlers...)
	out = append(out, e.customHandlers...)
	return out
}

func (e *Engine) updatePolicyConfigs(cfg *config.Config) {
	if e == nil || cfg == nil {
		return
	}
	for _, pol := range e.dispatchPolicies() {
		if updater, ok := pol.(interface{ SetConfig(*config.Config) }); ok {
			updater.SetConfig(cfg)
		}
	}
}
