package kernel

import (
	"context"
	"strings"
	"sync"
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
	clockMu        sync.RWMutex
	nowFunc        func() time.Time
	mandateState   mandateRuntimeState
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
	eng.menu = eng.newMenuService()
	eng.radar = eng.newRadarService()
	return eng
}

func (e *Engine) newMenuService() *MenuService {
	if e == nil {
		return nil
	}
	return NewMenuService(MenuServiceDeps{
		Cfg:     e.cfg,
		Store:   e.store,
		Plugins: e.plugins,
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
		Cfg:       e.cfg,
		Store:     e.store,
		Router:    e.router,
		Admission: e.admission,
		Outbox:    e.outbox,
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
	return e.vision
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
	if e == nil || e.cfg == nil {
		return intake.AdmissionPreview{}, nil
	}
	var dp intake.DeclarativeProvider
	if d, ok := e.plugins.(intake.DeclarativeProvider); ok {
		dp = d
	}
	return intake.EvaluateAdmissionPreview(*e.cfg, e.router, dp, ev)
}

// hasConfiguredOwners reports whether any non-empty gate.owner_ids entry exists.
func (e *Engine) hasConfiguredOwners() bool {
	if e == nil || e.cfg == nil {
		return false
	}
	return guard.HasConfiguredOwnerIDs(e.cfg.Gate.OwnerIDs)
}
