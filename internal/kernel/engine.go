package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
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

// DeclarativeProvider is an optional interface implemented by PluginResolver to contribute
// L1 declarative pack routes, SOUL.md personas, and SKILL.md prompt instructions.
type DeclarativeProvider interface {
	DeclarativeAgents() map[string]config.AgentConfig
	SystemPromptAddendum(agentName string) string
}

// ChannelProvider is an optional interface implemented by PluginResolver to expose mounted Channels
// for proactive interactive approval cards when ALL_MANUAL gates an incoming event.
type ChannelProvider interface {
	Channels() []sdk.Channel
}

// KnowledgeRetriever retrieves bounded, formatted knowledge context for Pre-Dispatch prompt injection.
type KnowledgeRetriever interface {
	RetrieveForDispatch(ctx context.Context, query string, topK, maxChars int, includeCuratedDrafts bool) (string, error)
}

// KBPromoteRequest captures the verified approval target parameters for promoting a knowledge draft.
type KBPromoteRequest struct {
	ApprovalID        string
	TargetFingerprint string
	ActorID           string
	VaultID           string
	DraftID           string
	DraftRelPath      string
	TargetRelPath     string
	DraftSHA256       string
	Prompt            string
	AllowOverwrite    bool
}

// KBPromoteResult summarizes the outcome of promoting a governed knowledge draft.
type KBPromoteResult struct {
	DraftID        string `json:"draft_id"`
	VaultID        string `json:"vault_id"`
	DraftRelPath   string `json:"draft_rel_path"`
	TargetRelPath  string `json:"target_rel_path"`
	Status         string `json:"status"`
	RewrittenFiles int    `json:"rewritten_files"`
	Ref            string `json:"ref,omitempty"`
	Mode           string `json:"mode,omitempty"`
	DeepLink       string `json:"deep_link,omitempty"`
}

// KBPromoter verifies and executes kb_promote approvals without importing internal/knowledge.
type KBPromoter interface {
	VerifyDraft(ctx context.Context, req KBPromoteRequest) error
	Promote(ctx context.Context, req KBPromoteRequest) (KBPromoteResult, error)
}

// KBDraftProposeRequest carries parameters for deterministic zero-token knowledge draft capture (e.g. /remember).
type KBDraftProposeRequest struct {
	Title        string
	MarkdownBody string
	CreatedBy    string
	Tags         []string
}

// KBDraftProposeResult summarizes a newly proposed knowledge draft awaiting kb_promote approval.
type KBDraftProposeResult struct {
	DraftID       string `json:"draft_id"`
	VaultID       string `json:"vault_id"`
	DraftRelPath  string `json:"draft_rel_path"`
	TargetRelPath string `json:"target_rel_path,omitempty"`
	ApprovalID    string `json:"approval_id,omitempty"`
	Status        string `json:"status"`
	OverlapCount  int    `json:"overlap_count,omitempty"`
}

// KBDraftProposer creates governed knowledge drafts without importing internal/knowledge.
type KBDraftProposer interface {
	ProposeDraft(ctx context.Context, req KBDraftProposeRequest) (KBDraftProposeResult, error)
}

// KBGraduateRequest carries verified approval target parameters for graduating a knowledge note to an L1 SKILL.md pack.
type KBGraduateRequest struct {
	ApprovalID     string
	ActorID        string
	VaultID        string
	NoteID         string
	RelPath        string
	NoteSHA256     string
	PackSlug       string
	PluginsDir     string
	Prompt         string
	AllowOverwrite bool
}

// KBGraduateResult summarizes the L1 declarative plugin pack created by a kb_graduate approval.
type KBGraduateResult struct {
	VaultID      string `json:"vault_id,omitempty"`
	NoteID       string `json:"note_id"`
	RelPath      string `json:"rel_path,omitempty"`
	PackSlug     string `json:"pack_slug"`
	PackDir      string `json:"pack_dir"`
	ManifestPath string `json:"manifest_path"`
	SkillPath    string `json:"skill_path"`
}

// KBGraduator verifies and executes kb_graduate approvals without importing internal/knowledge.
type KBGraduator interface {
	VerifyGraduation(ctx context.Context, req KBGraduateRequest) error
	Graduate(ctx context.Context, req KBGraduateRequest) (KBGraduateResult, error)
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
	outboxSentOKJSON            = `{"sent":true}`
)

type deferredReplayContextKey struct{}

// ErrEventInFlight indicates an inbound event is currently being processed by another active worker.
var ErrEventInFlight = errcode.ErrSlotLocked.WithMsg("inbound event is currently in flight")

// WithDeferredReplay marks ctx as originating from DeferredReplayerJob so in-flight
// dedup collisions return ErrEventInFlight instead of a silent "duplicate" status.
func WithDeferredReplay(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, deferredReplayContextKey{}, true)
}

func isDeferredReplayContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(deferredReplayContextKey{}).(bool)
	return v
}

// EventMetricKey identifies a low-cardinality (channel, status) runtime counter bucket.
type EventMetricKey struct {
	Channel string
	Status  string
}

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
	Route               RouteResult         `json:"route"`
	Reply               string              `json:"reply"`
	SuppressSourceReply bool                `json:"suppress_source_reply,omitempty"`
	Dispatch            *sdk.DispatchResult `json:"dispatch,omitempty"`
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
	cfg                 *config.Config
	store               EngineStore
	router              *Router
	admission           *AdmissionFilter
	vision              *VisionEnricher
	classifierMu        sync.RWMutex
	classifier          IntentClassifier
	plugins             PluginResolver
	dedup               *IdempotencyCache
	outbox              *EffectRunner
	knowledgeMu         sync.RWMutex
	knowledge           KnowledgeRetriever
	kbPromoterMu        sync.RWMutex
	kbPromoter          KBPromoter
	kbDraftProposer     KBDraftProposer
	kbGraduator         KBGraduator
	procBudgetMu        sync.RWMutex
	procBudget          *SubprocessBudget
	actConfirmMu        sync.RWMutex
	actConfirmMinter    ActionConfirmURLMinter
	stormCoalescer      *StormCoalescer
	resourceTools       *ResourceToolProvider
	taskTools           *TaskHandbackToolProvider
	handoffTools        *TaskHandoffToolProvider
	skillRefTools       *pluginhost.SkillReferenceToolProvider
	menuRegistry        *MenuIntentRegistry
	metricsMu           sync.Mutex
	eventCounts         map[EventMetricKey]int64
	admissionDropCounts map[string]int64
	observeShadowCount  int64
}

// NewEngine creates an Engine wired with workspace config, persistence store, and plugin host.
func NewEngine(cfg *config.Config, st EngineStore, plugins PluginResolver) *Engine {
	if store.IsNil(st) {
		st = nil
	}
	r := NewRouter(cfg)
	if dp, ok := plugins.(DeclarativeProvider); ok && dp != nil {
		r.RegisterAgents(dp.DeclarativeAgents())
	}
	var (
		admFilter  *AdmissionFilter
		classifier IntentClassifier
		vision     *VisionEnricher
	)
	if cfg != nil {
		var admErr error
		admFilter, admErr = NewAdmissionFilter(cfg.Admission, r)
		if admErr != nil {
			logger.Warn(context.Background(), "failed to initialize admission filter; falling back to pass-through", zap.Error(admErr))
			admFilter, _ = NewAdmissionFilter(config.AdmissionConfig{Enabled: false}, r)
		}
		if cfg.Admission.Classifier.Enabled {
			classifier = NewHTTPIntentClassifier(cfg.Admission.Classifier)
		}
		if visCfg := cfg.EffectiveVision(); visCfg.Enabled {
			vision = NewVisionEnricher(visCfg, cfg.Workspace.DataDir)
		}
	}
	var outbox *EffectRunner
	if st != nil {
		outbox = NewEffectRunner(st)
	}
	var (
		resTools       *ResourceToolProvider
		skillRefTools  *pluginhost.SkillReferenceToolProvider
		stormCoalescer *StormCoalescer
		defaultAgent   string
	)
	if cfg != nil {
		if strings.TrimSpace(cfg.Workspace.DataDir) != "" {
			resTools = NewResourceToolProvider(cfg.Workspace.DataDir)
		}
		if strings.TrimSpace(cfg.Workspace.PluginsDir) != "" {
			skillRefTools = pluginhost.NewSkillReferenceToolProvider(cfg.Workspace.PluginsDir)
		}
		stormCoalescer = NewStormCoalescer(cfg.Admission.StormWindowDuration())
		defaultAgent = cfg.Roles.Default
	}
	var maxHops int
	if cfg != nil {
		maxHops = cfg.Gate.EffectiveMaxHandoffHops()
	}
	taskTools := NewTaskHandbackToolProvider(st, defaultAgent, st)
	handoffTools := NewTaskHandoffToolProvider(st, st, maxHops)
	return &Engine{
		cfg:                 cfg,
		store:               st,
		router:              r,
		admission:           admFilter,
		vision:              vision,
		classifier:          classifier,
		plugins:             plugins,
		dedup:               NewIdempotencyCache(2000),
		outbox:              outbox,
		stormCoalescer:      stormCoalescer,
		resourceTools:       resTools,
		taskTools:           taskTools,
		handoffTools:        handoffTools,
		skillRefTools:       skillRefTools,
		menuRegistry:        NewMenuIntentRegistry(),
		eventCounts:         make(map[EventMetricKey]int64),
		admissionDropCounts: make(map[string]int64),
	}
}

// VisionEnricher returns the Engine's optional VisionEnricher (may be nil when disabled).
func (e *Engine) VisionEnricher() *VisionEnricher {
	if e == nil {
		return nil
	}
	return e.vision
}

// SetIntentClassifier attaches an optional Stage-2 IntentClassifier override to Engine.
func (e *Engine) SetIntentClassifier(c IntentClassifier) {
	if e == nil {
		return
	}
	e.classifierMu.Lock()
	e.classifier = c
	e.classifierMu.Unlock()
}

func (e *Engine) intentClassifier() IntentClassifier {
	if e == nil {
		return nil
	}
	e.classifierMu.RLock()
	c := e.classifier
	e.classifierMu.RUnlock()
	return c
}

// ResourceToolProvider returns the built-in resource__read_chunk ToolProvider when DataDir is configured.
func (e *Engine) ResourceToolProvider() sdk.ToolProvider {
	if e == nil || e.resourceTools == nil {
		return nil
	}
	return e.resourceTools
}

// StormCoalescer returns Engine's active group alert StormCoalescer (may be nil when disabled).
func (e *Engine) StormCoalescer() *StormCoalescer {
	if e == nil {
		return nil
	}
	return e.stormCoalescer
}

// BuiltinToolProvider composes Engine's built-in resource__read_chunk, task__handback_followup,
// and task__handoff providers with optional extra providers (e.g. KB + MCP).
func (e *Engine) BuiltinToolProvider(extra ...sdk.ToolProvider) sdk.ToolProvider {
	all := make([]sdk.ToolProvider, 0, len(extra)+4)
	if e != nil {
		if e.resourceTools != nil {
			all = append(all, e.resourceTools)
		}
		if e.taskTools != nil {
			all = append(all, e.taskTools)
		}
		if e.handoffTools != nil {
			all = append(all, e.handoffTools)
		}
		if e.skillRefTools != nil {
			all = append(all, e.skillRefTools)
		}
	}
	all = append(all, extra...)
	return ComposeToolProviders(all...)
}

// SetKnowledgeRetriever attaches an optional Pre-Dispatch knowledge retriever to Engine.
func (e *Engine) SetKnowledgeRetriever(kr KnowledgeRetriever) {
	if e == nil {
		return
	}
	e.knowledgeMu.Lock()
	e.knowledge = kr
	e.knowledgeMu.Unlock()
}

func (e *Engine) knowledgeRetriever() KnowledgeRetriever {
	if e == nil {
		return nil
	}
	e.knowledgeMu.RLock()
	kr := e.knowledge
	e.knowledgeMu.RUnlock()
	return kr
}

// SetKBPromoter attaches an optional governed knowledge draft promoter to Engine.
func (e *Engine) SetKBPromoter(p KBPromoter) {
	if e == nil {
		return
	}
	e.kbPromoterMu.Lock()
	e.kbPromoter = p
	e.kbPromoterMu.Unlock()
}

func (e *Engine) getKBPromoter() KBPromoter {
	if e == nil {
		return nil
	}
	e.kbPromoterMu.RLock()
	p := e.kbPromoter
	e.kbPromoterMu.RUnlock()
	return p
}

// SetKBDraftProposer attaches an optional governed knowledge draft proposer to Engine (for /remember).
func (e *Engine) SetKBDraftProposer(p KBDraftProposer) {
	if e == nil {
		return
	}
	e.kbPromoterMu.Lock()
	e.kbDraftProposer = p
	e.kbPromoterMu.Unlock()
}

func (e *Engine) getKBDraftProposer() KBDraftProposer {
	if e == nil {
		return nil
	}
	e.kbPromoterMu.RLock()
	p := e.kbDraftProposer
	e.kbPromoterMu.RUnlock()
	return p
}

// SetKBGraduator attaches an optional governed knowledge L1 skill graduator to Engine.
func (e *Engine) SetKBGraduator(g KBGraduator) {
	if e == nil {
		return
	}
	e.kbPromoterMu.Lock()
	e.kbGraduator = g
	e.kbPromoterMu.Unlock()
}

func (e *Engine) getKBGraduator() KBGraduator {
	if e == nil {
		return nil
	}
	e.kbPromoterMu.RLock()
	g := e.kbGraduator
	e.kbPromoterMu.RUnlock()
	return g
}

// MetricsSnapshot returns a zero-PII defensive copy of Engine runtime counters.
func (e *Engine) MetricsSnapshot() EngineMetricsSnapshot {
	if e == nil {
		return EngineMetricsSnapshot{}
	}
	e.metricsMu.Lock()
	defer e.metricsMu.Unlock()

	evCopy := make(map[EventMetricKey]int64, len(e.eventCounts))
	for k, v := range e.eventCounts {
		evCopy[k] = v
	}
	dropCopy := make(map[string]int64, len(e.admissionDropCounts))
	for k, v := range e.admissionDropCounts {
		dropCopy[k] = v
	}
	return EngineMetricsSnapshot{
		EventsByChannelStatus:  evCopy,
		AdmissionDropsByReason: dropCopy,
		ObserveShadowTotal:     e.observeShadowCount,
	}
}

func (e *Engine) recordEventMetric(channel, status string) {
	if e == nil {
		return
	}
	key := EventMetricKey{
		Channel: sanitizeMetricChannel(channel),
		Status:  sanitizeMetricStatus(status),
	}
	e.metricsMu.Lock()
	if e.eventCounts == nil {
		e.eventCounts = make(map[EventMetricKey]int64)
	}
	e.eventCounts[key]++
	e.metricsMu.Unlock()
}

func (e *Engine) recordAdmissionDropMetric(reason string) {
	if e == nil {
		return
	}
	r := sanitizeAdmissionReason(reason)
	e.metricsMu.Lock()
	if e.admissionDropCounts == nil {
		e.admissionDropCounts = make(map[string]int64)
	}
	e.admissionDropCounts[r]++
	e.metricsMu.Unlock()
}

// RecordObserveShadow increments Engine's observe-shadow runtime counter for external ingress shadow rollouts.
func (e *Engine) RecordObserveShadow() {
	e.recordObserveShadowMetric()
}

func (e *Engine) recordObserveShadowMetric() {
	if e == nil {
		return
	}
	e.metricsMu.Lock()
	e.observeShadowCount++
	e.metricsMu.Unlock()
}

// reMetricChannelLabel bounds metric label cardinality without enumerating vendors:
// registered channel names are short lowercase identifiers, anything else collapses
// to the generic "other" bucket.
var reMetricChannelLabel = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

func sanitizeMetricChannel(ch string) string {
	lower := strings.ToLower(strings.TrimSpace(ch))
	if lower == "" {
		return RouteModeDefault
	}
	if reMetricChannelLabel.MatchString(lower) {
		return lower
	}
	return metricOtherLabel
}

func sanitizeMetricStatus(st string) string {
	switch strings.ToLower(strings.TrimSpace(st)) {
	case "ok", RouteModeControl, metricStatusPendingApproval, metricStatusGateBlocked, AdmissionDecisionIgnored, metricStatusDuplicate, defaultShortCircuitStatus, AdmissionDecisionObserveShadow, metricStatusDenied, metricStatusError, metricStatusCoalesced:
		return strings.ToLower(strings.TrimSpace(st))
	default:
		return metricOtherLabel
	}
}

func sanitizeAdmissionReason(reason string) string {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "empty_message", "pure_ack", "pure_cc", "deferred_provide", "exclusive_thread", "stage2_ignore", "min_length", "ignore_pattern":
		return strings.ToLower(strings.TrimSpace(reason))
	default:
		return metricOtherLabel
	}
}

// Outbox returns the Engine's 3-phase EffectRunner (may be nil if constructed without a store).
func (e *Engine) Outbox() *EffectRunner {
	return e.outbox
}

// EffectRunner returns the Engine's 3-phase EffectRunner (alias for Outbox).
func (e *Engine) EffectRunner() *EffectRunner {
	return e.outbox
}

// Router returns the Engine's deterministic Router.
func (e *Engine) Router() *Router {
	if e == nil {
		return nil
	}
	return e.router
}

// SetSubprocessBudget attaches an optional SubprocessBudget semaphore for OS child subprocess call sites.
func (e *Engine) SetSubprocessBudget(b *SubprocessBudget) {
	if e == nil {
		return
	}
	e.procBudgetMu.Lock()
	e.procBudget = b
	e.procBudgetMu.Unlock()
}

// SubprocessBudget returns the Engine's configured SubprocessBudget, or nil when unset.
func (e *Engine) SubprocessBudget() *SubprocessBudget {
	if e == nil {
		return nil
	}
	e.procBudgetMu.RLock()
	b := e.procBudget
	e.procBudgetMu.RUnlock()
	return b
}

func (e *Engine) withSubprocessContext(ctx context.Context, interactive bool) context.Context {
	ctx = sdk.WithInteractiveExecution(ctx, interactive)
	if b := e.SubprocessBudget(); b != nil {
		ctx = sdk.WithSubprocessLimiter(ctx, b.Acquire)
	}
	return ctx
}

// AttachSubprocessContext attaches the Engine's SubprocessBudget limiter (when unset on ctx)
// and classifies interactive vs background execution for ev when ctx has no explicit flag.
func (e *Engine) AttachSubprocessContext(ctx context.Context, ev sdk.Event) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if b := e.SubprocessBudget(); b != nil && sdk.SubprocessLimiterFromContext(ctx) == nil {
		ctx = sdk.WithSubprocessLimiter(ctx, b.Acquire)
	}
	if isDeferredReplayContext(ctx) {
		return sdk.WithInteractiveExecution(ctx, false)
	}
	if !sdk.HasInteractiveExecution(ctx) {
		var r *Router
		if e != nil {
			r = e.router
		}
		interactive := IsInteractiveEvent(ev) || ClassifyEventLane(r, ev) != LaneWork
		ctx = sdk.WithInteractiveExecution(ctx, interactive)
	}
	return ctx
}

func (e *Engine) executeWithSubprocessBudget(ctx context.Context, execImpl sdk.Executor, req sdk.DispatchRequest, interactive bool) (sdk.DispatchResult, error) {
	if strings.TrimSpace(req.AgentName) != "" {
		ctx = sdk.WithAgentName(ctx, req.AgentName)
	}
	ctx = e.withSubprocessContext(ctx, interactive)
	return execImpl.Execute(ctx, req)
}

// ParseRoute exposes deterministic zero-token routing preview for channel progress hooks.
func (e *Engine) ParseRoute(text string) RouteResult {
	return e.router.Parse(text)
}

// RouteEvent exposes event-aware 6-layer deterministic routing.
func (e *Engine) RouteEvent(ev sdk.Event) RouteMatch {
	if e == nil || e.router == nil {
		return (&Router{}).RouteEvent(ev)
	}
	return e.router.RouteEvent(ev)
}

// PreviewAdmission evaluates Stage-1 admission, routing, and observe mode without side effects.
func (e *Engine) PreviewAdmission(ev sdk.Event) (AdmissionPreview, error) {
	if e == nil || e.cfg == nil {
		return AdmissionPreview{}, nil
	}
	var dp DeclarativeProvider
	if d, ok := e.plugins.(DeclarativeProvider); ok {
		dp = d
	}
	return EvaluateAdmissionPreview(*e.cfg, e.router, dp, ev)
}

// ShouldSkipProgress returns true when Stage-1 AdmissionFilter, observe shadow mode,
// or mention-radar DM_DRAFT / passive owner activity will not post a reply in the source thread.
func (e *Engine) ShouldSkipProgress(ev sdk.Event) bool {
	return e.ShouldSkipProgressContext(context.Background(), ev)
}

// ShouldSkipProgressContext evaluates ShouldSkipProgress using the caller's context.
func (e *Engine) ShouldSkipProgressContext(ctx context.Context, ev sdk.Event) bool {
	if strings.EqualFold(strings.TrimSpace(ev.Kind), "reaction") {
		return true
	}
	ctx = e.AttachSubprocessContext(ctx, ev)
	preview, err := e.PreviewAdmission(ev)
	if err == nil && (preview.Decision == AdmissionDecisionIgnored || preview.ObserveShadow) {
		return true
	}
	if e != nil && e.stormCoalescer != nil && e.stormCoalescer.Enabled() &&
		ev.Metadata != nil && strings.EqualFold(strings.TrimSpace(ev.Metadata[sdk.MetaKeyChatType]), sdk.ChatTypeGroup) {
		symptom := composeUntrustedWithQuoted(ev.UntrustedPayload, preview.Route.Body, ev.Metadata[sdk.MetaKeyQuotedText])
		if e.stormCoalescer.MatchesActiveFlight(ev, preview.Route.AgentName, symptom, ev.Metadata) {
			return true
		}
	}
	return e.shouldSkipRadarGroupProgress(ctx, ev)
}

// HasSeenEvent returns true if an event ID has already been recorded in persistent inbound_dedup (or fallback cache).
func (e *Engine) HasSeenEvent(id string) bool {
	return e.HasSeenEventFor(context.Background(), "", id)
}

// HasSeenEventFor returns true if (channel, id) has already been recorded in persistent inbound_dedup (or fallback cache).
func (e *Engine) HasSeenEventFor(ctx context.Context, channel, id string) bool {
	evID := strings.TrimSpace(id)
	if evID == "" {
		return false
	}
	if e.store != nil {
		chkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		seen, err := e.store.HasInboundDedup(chkCtx, channel, evID)
		if err == nil {
			return seen
		}
		logger.Warn(ctx, "persistent inbound dedup lookup failed; falling back to memory cache", zap.Error(err))
	}
	if strings.TrimSpace(channel) != "" {
		return e.dedup.Has(dedupFallbackKey(channel, evID))
	}
	return e.dedup.Has(evID) || e.dedup.Has(dedupFallbackKey("", evID))
}

func dedupFallbackKey(channel, id string) string {
	ch := strings.TrimSpace(channel)
	if ch == "" {
		ch = "default"
	}
	return ch + ":" + strings.TrimSpace(id)
}

func archiveOversizedResource(ctx context.Context, dataDir, resID, raw string) (string, bool) {
	if strings.TrimSpace(dataDir) == "" || strings.TrimSpace(resID) == "" {
		return "", false
	}
	archiveDir := filepath.Clean(filepath.Join(dataDir, "resources"))
	if dirInfo, statErr := os.Lstat(archiveDir); statErr == nil && dirInfo.Mode()&os.ModeSymlink != 0 {
		logger.Warn(ctx, "refusing to archive resource inside symlinked resources directory")
		return "", false
	}
	if mkErr := os.MkdirAll(archiveDir, 0o750); mkErr != nil {
		logger.Warn(ctx, "failed to create admission archive directory", zap.Error(mkErr))
		return "", false
	}
	archivePath := filepath.Join(archiveDir, resID+".txt")
	if filepath.Dir(archivePath) != archiveDir {
		return "", false
	}
	if fi, statErr := os.Lstat(archivePath); statErr == nil && (fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular()) {
		logger.Warn(ctx, "refusing to overwrite non-regular resource archive file")
		return "", false
	}
	if writeErr := os.WriteFile(archivePath, []byte(raw), 0o600); writeErr != nil {
		logger.Warn(ctx, "failed to archive oversized admission text", zap.Error(writeErr))
		return "", false
	}
	return archivePath, true
}

// SendChannelReply delivers an outbound channel message protected by the Outbox EffectRunner.
func (e *Engine) SendChannelReply(ctx context.Context, ch sdk.Channel, ev sdk.Event, text string, meta map[string]string) error {
	if ch == nil {
		return errcode.ErrParamMissing.WithMsg("channel is required")
	}
	ctx = e.AttachSubprocessContext(ctx, ev)
	if e.outbox == nil {
		return ch.Send(ctx, ev.ThreadID, text, meta)
	}
	chName := nonEmpty(strings.TrimSpace(ev.Channel), ch.Name())
	msgID := nonEmpty(strings.TrimSpace(ev.ID), nonEmpty(strings.TrimSpace(ev.RequestID), logger.RequestIDFromContext(ctx)))
	if msgID == "" {
		return ch.Send(ctx, ev.ThreadID, text, meta)
	}
	idemKey := "reply:" + chName + ":" + msgID
	payload := map[string]string{
		"channel":   chName,
		"thread_id": ev.ThreadID,
		"event_id":  ev.ID,
	}
	_, err := e.outbox.Run(ctx, "channel.send", idemKey, payload, func(runCtx context.Context) (string, error) {
		if sendErr := ch.Send(runCtx, ev.ThreadID, text, meta); sendErr != nil {
			return "", sendErr
		}
		return outboxSentOKJSON, nil
	})
	return err
}

// HandleEvent runs Event through: dedup -> before_route hooks -> router -> control/gate ->
// before_dispatch hooks -> fenced prompt -> executor -> after_result hooks -> audit log -> on_audit hooks.
func (e *Engine) HandleEvent(ctx context.Context, ev sdk.Event) (res HandleResult, retErr error) {
	start := time.Now()
	var (
		claimedDedupID    string
		claimedStoreDedup bool
		claimedMemDedup   bool
		executed          bool
		dedupTTL          time.Duration
	)
	defer func() {
		if claimedDedupID != "" {
			shouldCommitDedup := executed || res.Approval != nil || retErr == nil
			if shouldCommitDedup {
				if claimedStoreDedup && e.store != nil {
					promCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), outboxFinalizeTimeout)
					if promErr := e.store.PromoteInboundDedup(promCtx, ev.Channel, claimedDedupID, store.InboundDedupAccepted, dedupTTL); promErr != nil {
						logger.Warn(ctx, "failed promoting inbound dedup claim to accepted", zap.Error(promErr))
					}
					cancel()
				}
			} else {
				if claimedStoreDedup && e.store != nil {
					delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), outboxFinalizeTimeout)
					if delErr := e.store.DeleteInboundDedup(delCtx, ev.Channel, claimedDedupID); delErr != nil {
						logger.Warn(ctx, "failed releasing inbound dedup claim after error", zap.Error(delErr))
					}
					cancel()
				}
				if claimedMemDedup && e.dedup != nil {
					e.dedup.Delete(dedupFallbackKey(ev.Channel, claimedDedupID))
				}
			}
		}
		status := res.Status
		if status == "" {
			if retErr != nil {
				if errors.Is(retErr, errcode.ErrHookDenied) || errors.Is(retErr, errcode.ErrUnauthorized) {
					status = metricStatusDenied
				} else {
					status = metricStatusError
				}
			} else {
				status = metricOtherLabel
			}
		}
		e.recordEventMetric(ev.Channel, status)
	}()
	ctx, reqID := logger.EnsureRequestID(ctx, "evt")
	ctx = e.AttachSubprocessContext(ctx, ev)
	if ev.RequestID == "" {
		ev.RequestID = reqID
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}

	if evID := strings.TrimSpace(ev.ID); evID != "" {
		var (
			isDup            bool
			existingDecision string
		)
		if e.store != nil {
			if e.cfg != nil {
				dedupTTL = e.cfg.Outbox.DedupTTLDuration()
			}
			dup, prevDec, dupErr := e.store.ClaimInboundDedup(ctx, ev.Channel, evID, store.InboundDedupInFlight, dedupTTL)
			if dupErr != nil {
				logger.Warn(ctx, "persistent inbound dedup failed; falling back to memory cache", zap.Error(dupErr))
				isDup = e.dedup.HasOrAdd(dedupFallbackKey(ev.Channel, evID))
				if !isDup {
					claimedDedupID = evID
					claimedMemDedup = true
				}
			} else {
				isDup = dup
				existingDecision = prevDec
				if !isDup {
					claimedDedupID = evID
					claimedStoreDedup = true
				}
			}
		} else {
			isDup = e.dedup.HasOrAdd(dedupFallbackKey(ev.Channel, evID))
			if !isDup {
				claimedDedupID = evID
				claimedMemDedup = true
			}
		}
		if isDup {
			if isDeferredReplayContext(ctx) && existingDecision == store.InboundDedupInFlight {
				return HandleResult{
					RequestID:  ev.RequestID,
					Status:     metricStatusInFlight,
					DurationMS: time.Since(start).Milliseconds(),
				}, ErrEventInFlight
			}
			return HandleResult{
				RequestID:  ev.RequestID,
				Status:     metricStatusDuplicate,
				DurationMS: time.Since(start).Milliseconds(),
			}, nil
		}
	}

	if strings.TrimSpace(ev.Text) == "" && len(ev.Attachments) > 0 {
		ev.Text = sdk.PlaceholderImageAttachment
	}
	if !isVisionEnriched(ctx) && e.vision != nil && e.vision.Enabled() && len(ev.Attachments) > 0 {
		ev = e.vision.EnrichEvent(ctx, e.resolveChannelWithContext(ctx, ev.Channel), ev)
		ctx = withVisionEnriched(ctx)
	}

	text := ev.Text
	meta := cloneMap(ev.Metadata)
	delete(meta, MetaTrustedControlPlane)

	// Track A passive stream observation: auto-resolve pending group draft_reply items when owner replies or reacts in group.
	if strings.EqualFold(strings.TrimSpace(ev.Kind), "reaction") {
		if e.isConfiguredOwner(ev.ActorID) {
			if _, obsErr := e.ObserveOwnerGroupActivity(ctx, ev); obsErr != nil {
				logger.Warn(ctx, "failed observing owner reaction for radar auto-resolve", zap.Error(obsErr))
			}
		}
		return HandleResult{
			RequestID:           ev.RequestID,
			Status:              "ignored",
			SuppressSourceReply: true,
			DurationMS:          time.Since(start).Milliseconds(),
		}, nil
	}
	if strings.EqualFold(strings.TrimSpace(meta[sdk.MetaKeyChatType]), sdk.ChatTypeGroup) && e.isConfiguredOwner(ev.ActorID) {
		if _, obsErr := e.ObserveOwnerGroupActivity(ctx, ev); obsErr != nil {
			logger.Warn(ctx, "failed observing owner group activity for radar auto-resolve", zap.Error(obsErr))
		}
	}
	meta["request_id"] = ev.RequestID
	if ev.Channel != "" {
		meta["channel"] = ev.Channel
	}
	if ev.ActorID != "" {
		meta["actor_id"] = ev.ActorID
	}
	if ev.ThreadID != "" && meta["thread_id"] == "" {
		meta["thread_id"] = ev.ThreadID
	}
	if e.cfg.Identity.ReplyPrefix != "" && meta["reply_prefix"] == "" {
		meta["reply_prefix"] = e.cfg.Identity.ReplyPrefix
	}
	if e.cfg.Trackers.FeishuBase != nil && e.cfg.Trackers.FeishuBase.Enabled {
		// Never place live credentials (base tokens) into model-visible prompt metadata.
		if e.cfg.Trackers.FeishuBase.TableID != "" && meta["default_table_id"] == "" {
			meta["default_table_id"] = e.cfg.Trackers.FeishuBase.TableID
		}
	}

	_, extractedQuote := SplitQuotedUtterance(ev)
	if extractedQuote != "" && strings.TrimSpace(meta[sdk.MetaKeyQuotedText]) == "" {
		meta[sdk.MetaKeyQuotedText] = extractedQuote
	}

	// Stage 1a: deterministic pure-Go RE2 admission filter (before any hooks or LLM execution).
	if e.admission != nil {
		adm := e.admission.EvaluateEvent(ev)
		if adm.Decision == AdmissionDecisionIgnore {
			durationMS := time.Since(start).Milliseconds()
			e.recordAdmissionDropMetric(adm.Reason)
			e.recordAudit(ctx, ev.ActorID, auditActionAdmissionIgnored, nonEmpty(ev.Channel, "cli"), "ignored",
				fmt.Sprintf("reason=%s matched_rule=%s", adm.Reason, adm.MatchedRule), durationMS)
			return HandleResult{
				RequestID:  ev.RequestID,
				Status:     "ignored",
				Route:      adm.Route,
				DurationMS: durationMS,
			}, nil
		}
		if adm.Truncated {
			inlineOut := adm.Text
			if e.cfg != nil && strings.TrimSpace(e.cfg.Workspace.DataDir) != "" {
				resID := sanitizeRequestID(ev.RequestID)
				if archivePath, ok := archiveOversizedResource(ctx, e.cfg.Workspace.DataDir, resID, text); ok {
					meta["admission_archive_path"] = archivePath
					meta["admission_resource_id"] = resID
					inlineOut = e.admission.TruncateWithResource(text, adm.Route, resID)
				}
			}
			text = inlineOut
			ev.Text = inlineOut
			meta["admission_truncated"] = metaFlagTrue
		}
	}
	if e.cfg != nil && e.cfg.Admission.Enabled && ev.UntrustedPayload != "" {
		maxInline := e.cfg.Admission.MaxInlineChars
		if maxInline <= 0 {
			maxInline = defaultAdmissionMaxInlineChars
		}
		if bounded, payloadTrunc, _, _ := TruncateInlineText(ev.UntrustedPayload, maxInline); payloadTrunc {
			if strings.TrimSpace(e.cfg.Workspace.DataDir) != "" {
				payloadResID := sanitizeRequestID(ev.RequestID) + "-payload"
				if archivePath, ok := archiveOversizedResource(ctx, e.cfg.Workspace.DataDir, payloadResID, ev.UntrustedPayload); ok {
					meta["admission_payload_archive_path"] = archivePath
					meta["admission_payload_resource_id"] = payloadResID
					bounded, _, _, _ = TruncateInlineTextWithResource(ev.UntrustedPayload, maxInline, payloadResID)
				}
			}
			ev.UntrustedPayload = bounded
			meta["admission_payload_truncated"] = metaFlagTrue
		}
	}

	// Stage 1b: before_route governance hooks.
	var overrideAgent string
	if e.plugins != nil {
		dec, err := e.plugins.EvaluateHooks(ctx, sdk.HookStageBeforeRoute, sdk.HookPayload{
			Stage:     sdk.HookStageBeforeRoute,
			RequestID: ev.RequestID,
			Channel:   ev.Channel,
			ActorID:   ev.ActorID,
			Text:      text,
			Metadata:  meta,
		})
		if err != nil {
			return HandleResult{}, err
		}
		if !dec.Allow {
			reason := nonEmpty(dec.DenyReason, "blocked at before_route")
			e.recordAudit(ctx, ev.ActorID, auditActionBeforeRoute, ev.Channel, "denied", reason, time.Since(start).Milliseconds())
			return HandleResult{}, errcode.ErrHookDenied.WithMsg(reason)
		}
		if dec.MutatedText != "" {
			text = dec.MutatedText
		}
		mergeMap(meta, dec.ExtraMeta)
		overrideAgent = strings.TrimSpace(dec.OverrideAgent)
		if dec.ShortCircuit {
			status := nonEmpty(strings.TrimSpace(dec.ShortCircuitStatus), defaultShortCircuitStatus)
			durationMS := time.Since(start).Milliseconds()
			e.recordAudit(ctx, ev.ActorID, auditActionBeforeRoute, nonEmpty(ev.Channel, "cli"), status, "short-circuited by before_route hook", durationMS)
			return HandleResult{
				RequestID:  ev.RequestID,
				Status:     status,
				Reply:      dec.ShortCircuitReply,
				DurationMS: durationMS,
			}, nil
		}
	}

	// Stage 2: deterministic zero-token event-aware routing.
	evForRoute := ev
	evForRoute.Text = text
	evForRoute.Metadata = meta
	route := e.router.RouteEvent(evForRoute)
	if route.Mode == RouteModeIgnore {
		return HandleResult{
			RequestID:  ev.RequestID,
			Status:     "ignored",
			Route:      route,
			DurationMS: time.Since(start).Milliseconds(),
		}, nil
	}

	// Stage 3: deterministic control commands (/status, /help, /digest, /gate, /pause, /resume).
	if route.Mode == RouteModeControl {
		return e.handleControl(ctx, ev, route, start)
	}

	// Suppress unwanted bot replies when a configured owner replies to colleagues in a group without addressing XTwin.
	if strings.EqualFold(strings.TrimSpace(meta[sdk.MetaKeyChatType]), sdk.ChatTypeGroup) && e.isConfiguredOwner(ev.ActorID) && !e.isBotAddressedInGroup(ev, route) {
		return HandleResult{
			RequestID:           ev.RequestID,
			Status:              "ignored",
			Route:               route,
			Reply:               "",
			SuppressSourceReply: true,
			DurationMS:          time.Since(start).Milliseconds(),
		}, nil
	}

	if overrideAgent != "" {
		if resolvedName, resolvedLabel, ok := e.resolveKnownAgent(overrideAgent); ok {
			prevAgent := route.AgentName
			route.AgentName = resolvedName
			route.Label = resolvedLabel
			e.recordAudit(ctx, ev.ActorID, auditActionRouteOverride, route.AgentName, "ok",
				fmt.Sprintf("before_route hook overrode agent from %q to %q", prevAgent, route.AgentName),
				time.Since(start).Milliseconds())
		} else {
			logger.Warn(ctx, "ignoring unknown override_agent from before_route hook",
				zap.String("override_agent", overrideAgent),
				zap.String("fallback_agent", route.AgentName),
			)
			e.recordAudit(ctx, ev.ActorID, auditActionRouteOverride, overrideAgent, "ignored",
				fmt.Sprintf("unknown override_agent %q; keeping %q", overrideAgent, route.AgentName),
				time.Since(start).Milliseconds())
		}
	}

	// Stage 3b: route-level observe shadow mode (zero LLM execution, zero approvals, zero external reply).
	if e.resolveAgentAdmissionMode(route.AgentName) == config.AdmissionModeObserve {
		durationMS := time.Since(start).Milliseconds()
		e.recordObserveShadowMetric()
		matchedRule := "agent.admission_mode=observe"
		if meta["admission_truncated"] == metaFlagTrue {
			matchedRule = "max_inline_chars,agent.admission_mode=observe"
		}
		summary := fmt.Sprintf("agent=%s channel=%s reason=admission_mode_observe matched_rule=%s",
			route.AgentName, nonEmpty(ev.Channel, "cli"), matchedRule)
		e.recordAudit(ctx, ev.ActorID, auditActionObserveShadow, route.AgentName, "observe_shadow", summary, durationMS)
		return HandleResult{
			RequestID:  ev.RequestID,
			Status:     "observe_shadow",
			Route:      route,
			Reply:      "",
			DurationMS: durationMS,
		}, nil
	}

	// Stage 4: approval gate & pause enforcement.
	gate, err := e.store.GetGateState(ctx)
	if err != nil {
		return HandleResult{}, err
	}
	if gate.Paused {
		e.recordAudit(ctx, ev.ActorID, "event.dispatch", route.AgentName, "blocked", "workspace is paused", time.Since(start).Milliseconds())
		return HandleResult{
			RequestID:  ev.RequestID,
			Status:     metricStatusGateBlocked,
			Route:      route,
			Reply:      fmt.Sprintf("%s Workspace is currently paused. Run '/resume' to continue.", e.cfg.Identity.ReplyPrefix),
			GateState:  &gate,
			DurationMS: time.Since(start).Milliseconds(),
		}, errcode.ErrGateBlocked.WithMsg("workspace is paused")
	}
	if gate.RadarMode != "" && meta["radar_mode"] == "" {
		meta["radar_mode"] = gate.RadarMode
	}

	// Stage 4b: optional Stage-2 lightweight intent gate (ambiguous non-command group messages, Fail-Open).
	// Runs after pause check and before ALL_MANUAL approval queueing so off-topic chatter (`ignore`) and
	// incomplete reports (`missing_clue`) never spam operators with manual task_dispatch approvals.
	utteranceOnly, _ := SplitQuotedUtterance(evForRoute)
	if cls := e.intentClassifier(); cls != nil && cls.Enabled() &&
		strings.EqualFold(strings.TrimSpace(meta[sdk.MetaKeyChatType]), sdk.ChatTypeGroup) &&
		route.Prefix == "" {
		hasClue := strings.TrimSpace(ev.UntrustedPayload) != "" || len(ev.Attachments) > 0
		clsInput := utteranceOnly
		if ocrSnippet := strings.TrimSpace(meta[metaVisionOCRText]); ocrSnippet != "" && !strings.Contains(clsInput, ocrSnippet) {
			clsInput = strings.TrimSpace(clsInput) + "\n[Image OCR]\n" + truncateRunes(ocrSnippet, 1000)
		}
		verdict := cls.Classify(ctx, clsInput, hasClue)
		if !verdict.FellOpen {
			switch verdict.Intent {
			case IntentIgnore:
				durationMS := time.Since(start).Milliseconds()
				e.recordAdmissionDropMetric("stage2_ignore")
				e.recordAudit(ctx, ev.ActorID, "event.admission_stage2", nonEmpty(ev.Channel, "cli"), "admission_stage2_ignore",
					fmt.Sprintf("intent=ignore confidence=%.2f", verdict.Confidence), durationMS)
				route.Action = "admission_stage2_ignore"
				return HandleResult{
					RequestID:           ev.RequestID,
					Status:              "ignored",
					Route:               route,
					SuppressSourceReply: true,
					GateState:           &gate,
					DurationMS:          durationMS,
				}, nil
			case IntentMissingClue:
				durationMS := time.Since(start).Milliseconds()
				fastPrompt := fmt.Sprintf("%s Could you share the concrete error log, screenshot, or request ID so I can investigate?", e.cfg.Identity.ReplyPrefix)
				e.recordAudit(ctx, ev.ActorID, "event.admission_stage2", route.AgentName, defaultShortCircuitStatus,
					fmt.Sprintf("intent=missing_clue confidence=%.2f", verdict.Confidence), durationMS)
				return HandleResult{
					RequestID:  ev.RequestID,
					Status:     defaultShortCircuitStatus,
					Route:      route,
					Reply:      fastPrompt,
					GateState:  &gate,
					DurationMS: durationMS,
				}, nil
			default:
				meta["intent"] = verdict.Intent
			}
		}
	}

	if gate.Mode == config.GateAllManual && !e.isConfiguredOwner(ev.ActorID) {
		subject := truncateRunes(nonEmpty(route.Body, ev.Text), 120)
		prompt := composeUntrustedWithQuoted(ev.UntrustedPayload, route.Body, meta[sdk.MetaKeyQuotedText], meta[sdk.MetaKeyContextWindow])
		apr, aprErr := e.RequestApproval(ctx, store.ApprovalKindTaskDispatch, route.AgentName, subject, ApprovalPayload{
			Prompt:   prompt,
			Metadata: meta,
		}, ev.Channel, ev.ThreadID)
		if aprErr != nil {
			e.recordAudit(ctx, ev.ActorID, "event.dispatch", route.AgentName, "blocked", "manual approval required", time.Since(start).Milliseconds())
			return HandleResult{
				RequestID:  ev.RequestID,
				Status:     metricStatusGateBlocked,
				Route:      route,
				Reply:      fmt.Sprintf("%s Execution gated by ALL_MANUAL policy; operator approval required.", e.cfg.Identity.ReplyPrefix),
				GateState:  &gate,
				DurationMS: time.Since(start).Milliseconds(),
			}, errcode.ErrGateBlocked.WithMsg("manual approval required by ALL_MANUAL gate")
		}
		e.deliverApprovalCard(ctx, apr, ev, prompt)
		e.recordAudit(ctx, ev.ActorID, "event.dispatch", route.AgentName, metricStatusPendingApproval, fmt.Sprintf("queued approval %s (%s)", apr.ID, apr.Subject), time.Since(start).Milliseconds())
		return HandleResult{
			RequestID:  ev.RequestID,
			Status:     metricStatusPendingApproval,
			Route:      route,
			Reply:      fmt.Sprintf("%s Queued approval %s for %s; operator confirmation required.", e.cfg.Identity.ReplyPrefix, apr.ID, route.AgentName),
			GateState:  &gate,
			Approval:   &apr,
			DurationMS: time.Since(start).Milliseconds(),
		}, errcode.ErrGateBlocked.WithMsg(fmt.Sprintf("manual approval required (%s queued)", apr.ID))
	}

	// Stage 5: before_dispatch governance hooks.

	untrusted := composeUntrustedWithQuoted(ev.UntrustedPayload, route.Body, meta[sdk.MetaKeyQuotedText], meta[sdk.MetaKeyContextWindow])
	if e.plugins != nil {
		dec, err := e.plugins.EvaluateHooks(ctx, sdk.HookStageBeforeDispatch, sdk.HookPayload{
			Stage:     sdk.HookStageBeforeDispatch,
			RequestID: ev.RequestID,
			Channel:   ev.Channel,
			ActorID:   ev.ActorID,
			AgentName: route.AgentName,
			Text:      untrusted,
			Metadata:  meta,
		})
		if err != nil {
			return HandleResult{}, err
		}
		if !dec.Allow {
			reason := nonEmpty(dec.DenyReason, "blocked at before_dispatch")
			e.recordAudit(ctx, ev.ActorID, auditActionBeforeDispatch, route.AgentName, "denied", reason, time.Since(start).Milliseconds())
			return HandleResult{}, errcode.ErrHookDenied.WithMsg(reason)
		}
		if dec.MutatedText != "" {
			untrusted = dec.MutatedText
		}
		mergeMap(meta, dec.ExtraMeta)
		if dec.ShortCircuit {
			status := nonEmpty(strings.TrimSpace(dec.ShortCircuitStatus), defaultShortCircuitStatus)
			durationMS := time.Since(start).Milliseconds()
			e.recordAudit(ctx, ev.ActorID, auditActionBeforeDispatch, route.AgentName, status, "short-circuited by before_dispatch hook", durationMS)
			return HandleResult{
				RequestID:  ev.RequestID,
				Status:     status,
				Route:      route,
				Reply:      dec.ShortCircuitReply,
				GateState:  &gate,
				DurationMS: durationMS,
			}, nil
		}
	}

	// Stage 6: budget hard-stop guardrail, secure prompt composition & executor resolution.
	if err := e.checkBudget(ctx, ev.ActorID, route.AgentName, start); err != nil {
		return HandleResult{
			RequestID:  ev.RequestID,
			Status:     metricStatusGateBlocked,
			Route:      route,
			Reply:      fmt.Sprintf("%s %s", e.cfg.Identity.ReplyPrefix, err.Error()),
			GateState:  &gate,
			DurationMS: time.Since(start).Milliseconds(),
		}, err
	}

	execName := e.resolveExecutorName(route.AgentName, gate.ExecutorType)
	if e.plugins == nil {
		return HandleResult{}, errcode.ErrExecutorFailed.
			WithMsg("executor plugin host is not configured").
			WithHint("initialize the kernel with a plugin host or register a builtin executor")
	}
	execImpl, ok := e.plugins.ResolveExecutor(execName)
	if !ok {
		return HandleResult{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("executor %q is not registered", execName)).
			WithHint("configure executor.type to echo, openai, cli, pi, or a loaded plugin name")
	}

	var knowledgeCtx string
	if kr := e.knowledgeRetriever(); kr != nil && e.cfg != nil && e.cfg.Knowledge.Enabled && e.cfg.Knowledge.Inject.IsEnabled() {
		kbQuery := buildKBRetrievalQuery(route.Body, meta[sdk.MetaKeyQuotedText], meta[metaVisionOCRText], untrusted)
		if meta["intent"] == IntentKBQA {
			if pubHit, pubErr := kr.RetrieveForDispatch(
				ctx,
				kbQuery,
				e.cfg.Knowledge.Inject.TopK,
				e.cfg.Knowledge.Inject.MaxChars,
				false,
			); pubErr == nil && strings.TrimSpace(pubHit) != "" {
				knowledgeCtx = pubHit
				meta["kb_published_hit"] = metaFlagTrue
			}
		}
		if knowledgeCtx == "" {
			retrieved, kbErr := kr.RetrieveForDispatch(
				ctx,
				kbQuery,
				e.cfg.Knowledge.Inject.TopK,
				e.cfg.Knowledge.Inject.MaxChars,
				e.cfg.Knowledge.Inject.IncludeCuratedDrafts,
			)
			if kbErr != nil {
				logger.Warn(ctx, "fail-open pre-dispatch knowledge retrieval failed",
					zap.String("error", logger.RedactSecrets(kbErr.Error())),
				)
			} else {
				knowledgeCtx = retrieved
			}
		}
	}

	instruction := fmt.Sprintf("Respond concisely as agent %q following your SOUL.md boundaries.", route.AgentName)
	payload := PromptPayload{
		SourceLabel:      nonEmpty(ev.Channel, "cli"),
		UntrustedContent: untrusted,
		KnowledgeContext: knowledgeCtx,
		Instruction:      instruction,
		Meta:             meta,
	}
	rendered := payload.Render(e.cfg.Executor.RenderMode)
	canonicalAgent, agentCfg := e.lookupAgentConfig(route.AgentName)
	systemPrompt := e.cfg.ReadAgentSoul(canonicalAgent)
	if dp, ok := e.plugins.(DeclarativeProvider); ok && dp != nil {
		if addendum := strings.TrimSpace(dp.SystemPromptAddendum(canonicalAgent)); addendum != "" {
			if systemPrompt != "" {
				systemPrompt = systemPrompt + "\n\n---\n\n" + addendum
			} else {
				systemPrompt = addendum
			}
		}
	}
	var (
		stormFlight *StormFlight
		isLeader    bool
	)
	if e.stormCoalescer != nil &&
		e.stormCoalescer.Enabled() &&
		strings.EqualFold(strings.TrimSpace(meta[sdk.MetaKeyChatType]), sdk.ChatTypeGroup) &&
		!e.shouldInterceptIntoDMDraft(ev, route, gate, meta) {
		var coalesced bool
		stormFlight, isLeader, coalesced = e.stormCoalescer.AcquireOrCoalesce(ev, route.AgentName, untrusted, meta)
		if coalesced && stormFlight != nil {
			if waitErr := stormFlight.Wait(ctx); waitErr != nil {
				return HandleResult{}, waitErr
			}
			leaderDisp, leaderReply, leaderThreadID, leaderErr := stormFlight.Outcome()
			if leaderErr != nil {
				return HandleResult{}, errcode.ErrExecutorFailed.
					WithMsg(logger.RedactSecrets(leaderErr.Error())).
					Wrap(leaderErr)
			}
			executed = true
			durationMS := time.Since(start).Milliseconds()
			sameThread := strings.TrimSpace(ev.ThreadID) != "" && ev.ThreadID == leaderThreadID
			followerReply := leaderReply
			if !sameThread {
				followerReply = formatCrossThreadFollowerReply(leaderDisp.Output, ev)
			}
			e.recordAudit(ctx, ev.ActorID, "event.storm_coalesced", route.AgentName, metricStatusCoalesced,
				fmt.Sprintf("leader_thread=%s same_thread=%v", leaderThreadID, sameThread), durationMS)
			return HandleResult{
				RequestID:           ev.RequestID,
				Status:              metricStatusCoalesced,
				Route:               route,
				Reply:               followerReply,
				SuppressSourceReply: sameThread,
				Dispatch:            &leaderDisp,
				GateState:           &gate,
				DurationMS:          durationMS,
			}, nil
		}
		if isLeader && stormFlight != nil {
			defer func() {
				e.stormCoalescer.CompleteFlight(stormFlight, sdk.DispatchResult{}, "", retErr)
			}()
		}
	}

	resolvedCWD, releaseWT, wtErr := e.prepareAgentIsolatedWorktree(ctx, route.AgentName, agentCfg, nonEmpty(route.Body, ev.Text), ev.Channel, ev.RequestID, meta)
	if wtErr != nil {
		e.recordAudit(ctx, ev.ActorID, "event.worktree", route.AgentName, "error", logger.RedactSecrets(wtErr.Error()), time.Since(start).Milliseconds())
		return HandleResult{}, wtErr
	}
	defer releaseWT()

	req := sdk.DispatchRequest{
		RequestID:        ev.RequestID,
		AgentName:        route.AgentName,
		Channel:          ev.Channel,
		ThreadID:         ev.ThreadID,
		CWD:              resolvedCWD,
		Model:            agentCfg.Model,
		ToolsAllowlist:   agentCfg.Tools,
		SystemPrompt:     systemPrompt,
		Instruction:      instruction,
		UntrustedContent: untrusted,
		RenderedPrompt:   rendered,
		RenderMode:       e.cfg.Executor.RenderMode,
		Metadata:         meta,
	}

	logger.Info(ctx, "dispatching event to executor",
		zap.String("agent", route.AgentName),
		zap.String("executor", execImpl.Name()),
		zap.String("channel", ev.Channel),
	)

	interactiveExec := IsInteractiveExecution(ctx) && !isDeferredReplayContext(ctx)
	dispRes, err := e.executeWithSubprocessBudget(sdk.WithAgentName(ctx, route.AgentName), execImpl, req, interactiveExec)
	if err != nil {
		e.recordAudit(ctx, ev.ActorID, "event.execute", route.AgentName, "error", err.Error(), time.Since(start).Milliseconds())
		return HandleResult{}, errcode.ErrExecutorFailed.WithMsg(err.Error()).Wrap(err)
	}
	executed = true
	e.recordUsage(ctx, ev.ActorID, route.AgentName, dispRes)

	output := dispRes.Output

	// Stage 7: after_result hooks.
	if e.plugins != nil {
		dec, hookErr := e.plugins.EvaluateHooks(ctx, sdk.HookStageAfterResult, sdk.HookPayload{
			Stage:      sdk.HookStageAfterResult,
			RequestID:  ev.RequestID,
			Channel:    ev.Channel,
			ActorID:    ev.ActorID,
			AgentName:  route.AgentName,
			Output:     output,
			Metadata:   meta,
			DurationMS: time.Since(start).Milliseconds(),
		})
		if hookErr != nil {
			return HandleResult{}, hookErr
		}
		if !dec.Allow {
			reason := nonEmpty(dec.DenyReason, "response blocked by after_result hook")
			e.recordAudit(ctx, ev.ActorID, "event.after_result", route.AgentName, "denied", reason, time.Since(start).Milliseconds())
			return HandleResult{}, errcode.ErrHookDenied.WithMsg(reason)
		}
		if dec.MutatedText != "" {
			output = dec.MutatedText
			dispRes.Output = output
		}
	}

	if isLeader && stormFlight != nil {
		consolidated, followers := e.stormCoalescer.CompleteFlight(stormFlight, dispRes, output, nil)
		output = consolidated
		if len(followers) > 0 {
			if dispRes.Metadata == nil {
				dispRes.Metadata = make(map[string]string, 2)
			}
			dispRes.Metadata["storm_coalesced_count"] = fmt.Sprintf("%d", len(followers))
			dispRes.Output = output
		}
	}

	if e.shouldInterceptIntoDMDraft(ev, route, gate, meta) {
		return e.interceptRadarDMDraft(ctx, ev, route, gate, dispRes, output, meta, start)
	}

	durationMS := time.Since(start).Milliseconds()
	e.recordAudit(ctx, ev.ActorID, "event.execute", route.AgentName, "ok", fmt.Sprintf("executor=%s", dispRes.Executor), durationMS)

	return HandleResult{
		RequestID:  ev.RequestID,
		Status:     "ok",
		Route:      route,
		Reply:      output,
		Dispatch:   &dispRes,
		GateState:  &gate,
		DurationMS: durationMS,
	}, nil
}

func (e *Engine) handleControl(ctx context.Context, ev sdk.Event, route RouteResult, start time.Time) (HandleResult, error) {
	authorized := e.isConfiguredOwner(ev.ActorID) ||
		(IsTrustedControlPlane(ctx) && strings.TrimSpace(ev.ActorID) != "" && (ev.Channel == controlChannelWeb || ev.Channel == controlChannelCLI))
	if route.Action != ActionStatus && route.Action != ActionHelp && !authorized {
		e.recordAudit(ctx, ev.ActorID, "control."+route.Action, "gate", "denied", "unauthorized operator", time.Since(start).Milliseconds())
		return HandleResult{}, errcode.ErrUnauthorized
	}

	var (
		gate  store.GateState
		reply string
		err   error
	)
	switch route.Action {
	case ActionStatus:
		gate, err = e.store.GetGateState(ctx)
		if err != nil {
			return HandleResult{}, err
		}
		activeExec := nonEmpty(gate.ExecutorType, e.cfg.Executor.Type)
		radar := nonEmpty(gate.RadarMode, store.RadarModeDMDraft)
		reply = fmt.Sprintf("%s gate=%s paused=%v executor=%s radar=%s", e.cfg.Identity.ReplyPrefix, gate.Mode, gate.Paused, activeExec, radar)
	case ActionHelp:
		routes := e.formattedAgentRoutes()
		reply = fmt.Sprintf("%s commands: /status, /help, /menu, /digest, /edit <APR-ID> <reply>, /gate <AUTO|AUTO_LOW_RISK|ALL_MANUAL>, /engine <name>, /radar <DM_DRAFT|AUTO_LOW_RISK|OFF>, /pause, /resume, /reset, /remember <note>%s",
			e.cfg.Identity.ReplyPrefix, routes)
	case ActionMenu:
		return e.handleMenu(ctx, ev, route, start)
	case ActionDigest:
		if e.store != nil {
			gate, _ = e.store.GetGateState(ctx)
		}
		reply, _, err = BuildApprovalDigest(ctx, e.cfg.Identity.ReplyPrefix, e.store)
		if err != nil {
			return HandleResult{}, err
		}
	case ActionGateSet:
		gate, err = e.store.SetGateMode(ctx, route.GateMode, ev.ActorID)
		if err != nil {
			return HandleResult{}, err
		}
		e.InvalidateMenuCache()
		reply = fmt.Sprintf("%s gate mode updated to %s", e.cfg.Identity.ReplyPrefix, gate.Mode)
		e.recordAudit(ctx, ev.ActorID, "gate.set_mode", gate.Mode, "ok", reply, time.Since(start).Milliseconds())
	case ActionEngineSet:
		if e.plugins != nil {
			if _, ok := e.plugins.ResolveExecutor(route.ExecutorType); !ok {
				return HandleResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("executor %q is not registered", route.ExecutorType))
			}
		}
		gate, err = e.store.SetExecutorType(ctx, route.ExecutorType, ev.ActorID)
		if err != nil {
			return HandleResult{}, err
		}
		e.InvalidateMenuCache()
		reply = fmt.Sprintf("%s active executor switched to %s", e.cfg.Identity.ReplyPrefix, gate.ExecutorType)
		e.recordAudit(ctx, ev.ActorID, "gate.set_executor", gate.ExecutorType, "ok", reply, time.Since(start).Milliseconds())
	case ActionRadarSet:
		gate, err = e.store.SetRadarMode(ctx, route.RadarMode, ev.ActorID)
		if err != nil {
			return HandleResult{}, err
		}
		e.InvalidateMenuCache()
		reply = fmt.Sprintf("%s mention radar mode updated to %s", e.cfg.Identity.ReplyPrefix, gate.RadarMode)
		e.recordAudit(ctx, ev.ActorID, "gate.set_radar", gate.RadarMode, "ok", reply, time.Since(start).Milliseconds())
	case ActionPause:
		gate, err = e.store.SetPaused(ctx, true, ev.ActorID)
		if err != nil {
			return HandleResult{}, err
		}
		e.InvalidateMenuCache()
		reply = fmt.Sprintf("%s workspace paused", e.cfg.Identity.ReplyPrefix)
		e.recordAudit(ctx, ev.ActorID, "gate.pause", "workspace", "ok", reply, time.Since(start).Milliseconds())
	case ActionResume:
		gate, err = e.store.SetPaused(ctx, false, ev.ActorID)
		if err != nil {
			return HandleResult{}, err
		}
		e.InvalidateMenuCache()
		reply = fmt.Sprintf("%s workspace resumed", e.cfg.Identity.ReplyPrefix)
		e.recordAudit(ctx, ev.ActorID, "gate.resume", "workspace", "ok", reply, time.Since(start).Milliseconds())
	case ActionReset:
		cleared, resetErr := e.store.DeleteSessionsByThread(ctx, nonEmpty(ev.Channel, "default"), ev.ThreadID)
		if resetErr != nil {
			return HandleResult{}, resetErr
		}
		gate, _ = e.store.GetGateState(ctx)
		if cleared > 0 {
			reply = fmt.Sprintf("%s cleared %d active session(s) for this thread; next message starts fresh", e.cfg.Identity.ReplyPrefix, cleared)
		} else {
			reply = fmt.Sprintf("%s no active session found for this thread; next message starts fresh", e.cfg.Identity.ReplyPrefix)
		}
		e.recordAudit(ctx, ev.ActorID, "session.reset", nonEmpty(ev.ThreadID, "thread"), "ok", reply, time.Since(start).Milliseconds())
	case ActionRemember:
		gate, _ = e.store.GetGateState(ctx)
		note := strings.TrimSpace(route.Body)
		if note == "" {
			reply = fmt.Sprintf("%s usage: /remember <note> or /remember <title> | <body...>", e.cfg.Identity.ReplyPrefix)
			break
		}
		proposer := e.getKBDraftProposer()
		if proposer == nil {
			reply = fmt.Sprintf("%s knowledge base is not enabled; set knowledge.enabled: true in config.yaml to use /remember", e.cfg.Identity.ReplyPrefix)
			break
		}
		title, body := parseRememberNote(note)
		draftRes, propErr := proposer.ProposeDraft(ctx, KBDraftProposeRequest{
			Title:        title,
			MarkdownBody: body,
			CreatedBy:    nonEmpty(ev.ActorID, "remember"),
		})
		if propErr != nil {
			return HandleResult{}, propErr
		}
		e.InvalidateMenuCache()
		overlapNote := ""
		if draftRes.OverlapCount > 0 {
			overlapNote = fmt.Sprintf(" (overlap_candidates=%d)", draftRes.OverlapCount)
		}
		reply = fmt.Sprintf("%s captured knowledge draft %s (%s -> %s); approval=%s%s",
			e.cfg.Identity.ReplyPrefix, draftRes.DraftID, draftRes.DraftRelPath, draftRes.TargetRelPath, nonEmpty(draftRes.ApprovalID, "-"), overlapNote)
		e.recordAudit(ctx, ev.ActorID, "kb.remember", draftRes.DraftID, "ok", reply, time.Since(start).Milliseconds())
	case ActionEditDraft:
		aprID := strings.TrimSpace(route.Arg)
		revisedText := strings.TrimSpace(route.Body)
		if aprID == "" || revisedText == "" {
			return HandleResult{}, errcode.ErrParamInvalid.WithMsg("usage: /edit <APR-ID> <revised reply text>")
		}
		if e.store == nil {
			return HandleResult{}, errcode.ErrConfigInvalid.WithMsg("workspace store is required for /edit")
		}
		apr, getErr := e.store.GetApproval(ctx, aprID)
		if getErr != nil {
			return HandleResult{}, getErr
		}
		if !strings.EqualFold(strings.TrimSpace(apr.Kind), store.ApprovalKindDraftReply) {
			return HandleResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("approval %s has kind %q; /edit only supports %s", apr.ID, apr.Kind, store.ApprovalKindDraftReply))
		}
		var actMeta map[string]string
		if IsTrustedControlPlane(ctx) && (ev.Channel == controlChannelWeb || ev.Channel == controlChannelCLI) {
			actMeta = map[string]string{MetaTrustedControlPlane: metaFlagTrue}
		}
		outcome, actErr := e.HandleAction(ctx, sdk.ActionEvent{
			ApprovalID:       apr.ID,
			Action:           actionSendDraftReply,
			ActorID:          ev.ActorID,
			Channel:          ev.Channel,
			ThreadID:         ev.ThreadID,
			EditedDraftReply: revisedText,
			Metadata:         actMeta,
		})
		if actErr != nil {
			return HandleResult{}, actErr
		}
		e.updateExternalApprovalCard(ctx, apr, ev.Channel, outcome, ev.ActorID)
		gate, _ = e.store.GetGateState(ctx)
		reply = fmt.Sprintf("%s %s (%s)", e.cfg.Identity.ReplyPrefix, outcome.Title, outcome.Status)
	default:
		return HandleResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown control argument %q", route.Arg))
	}

	return HandleResult{
		RequestID:  ev.RequestID,
		Status:     "control",
		Route:      route,
		Reply:      reply,
		GateState:  &gate,
		DurationMS: time.Since(start).Milliseconds(),
	}, nil
}

func (e *Engine) checkBudget(ctx context.Context, actor, target string, start time.Time) error {
	if e.store == nil || e.cfg.Budget.MonthlyLimitUSD <= 0 || !e.cfg.Budget.HardStop {
		return nil
	}
	summary, err := e.store.MonthlyUsageSummary(ctx, "", e.cfg.Budget.MonthlyLimitUSD, e.cfg.Budget.WarnPercent)
	if err != nil {
		return err
	}
	if summary.TotalCostUSD >= e.cfg.Budget.MonthlyLimitUSD {
		msg := fmt.Sprintf("monthly token budget limit exceeded ($%.4f / $%.2f USD)", summary.TotalCostUSD, e.cfg.Budget.MonthlyLimitUSD)
		e.recordAudit(ctx, actor, "budget.hard_stop", target, "blocked", msg, time.Since(start).Milliseconds())
		return errcode.ErrBudgetExceeded.WithMsg(msg)
	}
	return nil
}

// hasConfiguredOwners reports whether any non-empty gate.owner_ids entry exists.
func (e *Engine) hasConfiguredOwners() bool {
	if e == nil || e.cfg == nil {
		return false
	}
	return hasConfiguredOwnerIDs(e.cfg.Gate.OwnerIDs)
}

func hasConfiguredOwnerIDs(ids []string) bool {
	for _, id := range ids {
		if strings.TrimSpace(id) != "" {
			return true
		}
	}
	return false
}

func (e *Engine) resolveExecutorName(agentName, gateExecutor string) string {
	_, agentCfg := e.lookupAgentConfig(agentName)
	if ex := strings.ToLower(strings.TrimSpace(agentCfg.Executor)); ex != "" {
		return ex
	}
	return nonEmpty(gateExecutor, nonEmpty(e.cfg.Executor.Type, "echo"))
}

func (e *Engine) lookupAgentConfig(name string) (string, config.AgentConfig) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || e == nil {
		return name, config.AgentConfig{}
	}
	if e.cfg != nil {
		if ag, ok := e.cfg.Agents[name]; ok {
			return name, ag
		}
		if ag, ok := e.cfg.Agents[trimmed]; ok {
			return trimmed, ag
		}
		keys := make([]string, 0, len(e.cfg.Agents))
		for k := range e.cfg.Agents {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if strings.EqualFold(strings.TrimSpace(k), trimmed) {
				return k, e.cfg.Agents[k]
			}
		}
	}
	if dp, isDP := e.plugins.(DeclarativeProvider); isDP && dp != nil {
		decl := dp.DeclarativeAgents()
		if ag, ok := decl[trimmed]; ok {
			return trimmed, ag
		}
		keys := make([]string, 0, len(decl))
		for k := range decl {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if strings.EqualFold(strings.TrimSpace(k), trimmed) {
				return k, decl[k]
			}
		}
	}
	return trimmed, config.AgentConfig{}
}

func (e *Engine) resolveAgentAdmissionMode(agentName string) string {
	var dp DeclarativeProvider
	if d, ok := e.plugins.(DeclarativeProvider); ok {
		dp = d
	}
	return resolveAgentAdmissionMode(e.cfg, dp, agentName)
}

func (e *Engine) resolveKnownAgent(name string) (string, string, bool) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", "", false
	}
	if e.cfg != nil {
		if ag, exists := e.cfg.Agents[trimmed]; exists {
			return trimmed, nonEmpty(strings.TrimSpace(ag.RouteLabel), trimmed), true
		}
		keys := make([]string, 0, len(e.cfg.Agents))
		for k := range e.cfg.Agents {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if strings.EqualFold(k, trimmed) {
				ag := e.cfg.Agents[k]
				return k, nonEmpty(strings.TrimSpace(ag.RouteLabel), k), true
			}
		}
	}
	if e.router != nil {
		if resolved, label, exists := e.router.ResolveAgent(trimmed); exists {
			return resolved, label, true
		}
	}
	if dp, isDP := e.plugins.(DeclarativeProvider); isDP && dp != nil {
		decl := dp.DeclarativeAgents()
		if ag, exists := decl[trimmed]; exists {
			return trimmed, nonEmpty(strings.TrimSpace(ag.RouteLabel), trimmed), true
		}
		keys := make([]string, 0, len(decl))
		for k := range decl {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if strings.EqualFold(k, trimmed) {
				ag := decl[k]
				return k, nonEmpty(strings.TrimSpace(ag.RouteLabel), k), true
			}
		}
	}
	return "", "", false
}

func (e *Engine) recordUsage(ctx context.Context, actor, agentName string, dispRes sdk.DispatchResult) {
	if e.store == nil || dispRes.Usage == nil {
		return
	}
	model := e.cfg.Executor.Model
	if dispRes.Metadata != nil && strings.TrimSpace(dispRes.Metadata["model"]) != "" {
		model = strings.TrimSpace(dispRes.Metadata["model"])
	}
	costUSD := e.cfg.Budget.CalculateCost(model, dispRes.Usage)
	if costUSD == 0 && dispRes.Usage.CostUSD > 0 {
		costUSD = dispRes.Usage.CostUSD
	}
	entry := store.UsageEntry{
		RequestID:           logger.RequestIDFromContext(ctx),
		Actor:               actor,
		AgentName:           agentName,
		Executor:            dispRes.Executor,
		Model:               model,
		PromptTokens:        dispRes.Usage.PromptTokens,
		CompletionTokens:    dispRes.Usage.CompletionTokens,
		CacheReadTokens:     dispRes.Usage.CacheReadTokens,
		CacheCreationTokens: dispRes.Usage.CacheCreationTokens,
		TotalTokens:         dispRes.Usage.TotalTokens,
		CostUSD:             costUSD,
	}
	if err := e.store.RecordUsage(ctx, entry); err != nil {
		logger.Warn(ctx, "failed to record usage entry", zap.Error(err))
		return
	}
	if e.cfg.Budget.MonthlyLimitUSD > 0 {
		if sum, err := e.store.MonthlyUsageSummary(ctx, "", e.cfg.Budget.MonthlyLimitUSD, e.cfg.Budget.WarnPercent); err == nil && sum.RiskLevel != store.BudgetRiskSafe {
			logger.Warn(ctx, "monthly budget threshold reached",
				zap.String("risk_level", sum.RiskLevel),
				zap.Float64("total_cost_usd", sum.TotalCostUSD),
				zap.Float64("projected_month_usd", sum.ProjectedMonthUSD),
				zap.Float64("monthly_limit_usd", sum.MonthlyLimitUSD),
			)
		}
	}
}

func (e *Engine) recordAudit(ctx context.Context, actor, action, target, status, summary string, durationMS int64) {
	if e.store == nil {
		return
	}
	if actor == "" {
		actor = "anonymous"
	}
	entry := store.AuditEntry{
		RequestID:  logger.RequestIDFromContext(ctx),
		Actor:      actor,
		Action:     action,
		Target:     target,
		Status:     status,
		Summary:    summary,
		DurationMS: durationMS,
	}
	if err := e.store.RecordAudit(ctx, entry); err != nil {
		logger.Warn(ctx, "failed to record audit entry", zap.Error(err))
	}
	if e.plugins != nil {
		_, _ = e.plugins.EvaluateHooks(ctx, sdk.HookStageOnAudit, sdk.HookPayload{
			Stage:      sdk.HookStageOnAudit,
			RequestID:  entry.RequestID,
			ActorID:    actor,
			Action:     action,
			AgentName:  target,
			Status:     status,
			Text:       logger.RedactSecrets(summary),
			DurationMS: durationMS,
		})
	}
}

func (e *Engine) formattedAgentRoutes() string {
	prefixes := make([]string, 0, len(e.cfg.Agents))
	for _, agent := range e.cfg.Agents {
		if p := strings.TrimSpace(agent.RoutePrefix); p != "" {
			prefixes = append(prefixes, p)
		}
	}
	if len(prefixes) == 0 {
		return ""
	}
	sort.Strings(prefixes)
	return " | agents: " + strings.Join(prefixes, ", ")
}

func (e *Engine) updateExternalApprovalCard(ctx context.Context, apr store.Approval, fallbackChannel string, outcome sdk.ActionOutcome, actorID string) {
	if e == nil || strings.TrimSpace(apr.ExternalRef) == "" {
		return
	}
	ch := e.resolveChannelWithContext(ctx, nonEmpty(apr.Channel, fallbackChannel))
	if ch == nil {
		return
	}
	ic, ok := ch.(sdk.InteractiveChannel)
	if !ok {
		return
	}
	tok := strings.TrimSpace(apr.ExternalRef)
	if ref, ok := ch.(sdk.CardRefChannel); ok {
		tok = ref.ResolveCallbackRef(tok, strings.TrimSpace(apr.ThreadID))
	}
	if err := ic.UpdateCallbackCard(ctx, tok, outcome, actorID); err != nil {
		logger.Warn(ctx, "failed updating interactive callback card after /edit",
			zap.String("approval_id", apr.ID),
			zap.String("channel", ch.Name()),
			zap.String("error", logger.RedactSecrets(err.Error())),
		)
	}
}

func (e *Engine) deliverApprovalCard(ctx context.Context, apr store.Approval, ev sdk.Event, summary string) {
	var payload ApprovalPayload
	_ = json.Unmarshal([]byte(apr.PayloadJSON), &payload)
	confirmURL := e.MintActionConfirmURL(apr)

	cardMeta := map[string]string{}
	if confirmURL != "" {
		cardMeta[sdk.MetaKeyConfirmURL] = confirmURL
	}
	if strings.TrimSpace(payload.Question) != "" {
		cardMeta["question"] = strings.TrimSpace(payload.Question)
	}

	var targetCh sdk.InteractiveChannel
	targetThread := strings.TrimSpace(ev.ThreadID)
	if cp, ok := e.plugins.(ChannelProvider); ok && cp != nil {
		for _, ch := range cp.Channels() {
			ic, isIC := ch.(sdk.InteractiveChannel)
			if !isIC {
				continue
			}
			if ch.Name() == ev.Channel {
				targetCh = ic
				break
			}
			if targetCh == nil {
				targetCh = ic
			}
		}
	}
	if targetCh == nil {
		if ctxCh, isIC := sourceChannelFromContext(ctx).(sdk.InteractiveChannel); isIC {
			targetCh = ctxCh
		}
	}
	if targetCh != nil {
		if targetCh.Name() != ev.Channel || targetThread == "" {
			targetThread = ""
			if len(e.cfg.Gate.OwnerIDs) > 0 {
				targetThread = strings.TrimSpace(e.cfg.Gate.OwnerIDs[0])
			}
		}
		var metaArg map[string]string
		if len(cardMeta) > 0 {
			metaArg = cardMeta
		}
		ref, err := e.sendApprovalCardWithOutbox(ctx, targetCh, targetThread, sdk.ApprovalCard{
			ApprovalID: apr.ID,
			Kind:       apr.Kind,
			Subject:    apr.Subject,
			AgentName:  apr.TargetAgent,
			Summary:    truncateRunes(summary, 400),
			Question:   payload.Question,
			Options:    payload.Options,
			Metadata:   metaArg,
		})
		if err != nil {
			logger.Warn(ctx, "failed sending approval card", zap.String("approval_id", apr.ID), zap.String("channel", targetCh.Name()), zap.Error(err))
			return
		}
		if ref != "" {
			_ = e.store.SetApprovalExternalRef(ctx, apr.ID, ref)
		}
		return
	}

	// Plain-text fallback for non-interactive channels when mounted.
	plainCh := e.resolveChannelWithContext(ctx, ev.Channel)
	if plainCh == nil {
		return
	}
	plainThread := e.resolveOwnerDMThread(ctx, plainCh.Name())
	if plainThread == "" {
		plainThread = targetThread
	}
	if plainThread == "" {
		return
	}
	lines := []string{
		fmt.Sprintf("%s Approval Pending | %s", e.cfg.Identity.ReplyPrefix, apr.ID),
		fmt.Sprintf("Subject: %s (%s)", apr.Subject, apr.TargetAgent),
	}
	if strings.TrimSpace(payload.Question) != "" {
		lines = append(lines, "Question: "+strings.TrimSpace(payload.Question))
	}
	if strings.TrimSpace(summary) != "" {
		lines = append(lines, "", truncateRunes(summary, 400))
	}
	if confirmURL != "" {
		lines = append(lines, "", "Confirm in Browser: "+confirmURL)
	}
	lines = append(lines, "", fmt.Sprintf("Run: xtwin approval approve %s", apr.ID))
	body := strings.Join(lines, "\n")

	if e.outbox != nil {
		idemKey := "approval_card:" + apr.ID
		effPayload := map[string]string{
			sdk.MetaKeyApprovalID: apr.ID,
			"channel":             plainCh.Name(),
			"thread_id":           plainThread,
		}
		if _, sendErr := e.outbox.Run(ctx, "channel.send_approval_notice", idemKey, effPayload, func(runCtx context.Context) (string, error) {
			if err := plainCh.Send(runCtx, plainThread, body, nil); err != nil {
				return "", err
			}
			return outboxSentOKJSON, nil
		}); sendErr != nil {
			logger.Warn(ctx, "failed sending plain approval notice",
				zap.String("approval_id", apr.ID),
				zap.String("channel", plainCh.Name()),
				zap.String("error", logger.RedactSecrets(sendErr.Error())),
			)
		}
		return
	}
	if sendErr := plainCh.Send(ctx, plainThread, body, nil); sendErr != nil {
		logger.Warn(ctx, "failed sending plain approval notice",
			zap.String("approval_id", apr.ID),
			zap.String("channel", plainCh.Name()),
			zap.String("error", logger.RedactSecrets(sendErr.Error())),
		)
	}
}

func (e *Engine) sendApprovalCardWithOutbox(ctx context.Context, targetCh sdk.InteractiveChannel, threadID string, card sdk.ApprovalCard) (string, error) {
	if e.outbox == nil {
		return targetCh.SendApprovalCard(ctx, threadID, card)
	}
	var externalRef string
	payload := map[string]string{
		sdk.MetaKeyApprovalID: card.ApprovalID,
		"kind":                card.Kind,
		"channel":             targetCh.Name(),
		"thread_id":           threadID,
	}
	out, err := e.outbox.Run(ctx, "channel.send_card", "approval_card:"+card.ApprovalID, payload, func(runCtx context.Context) (string, error) {
		ref, sendErr := targetCh.SendApprovalCard(runCtx, threadID, card)
		if sendErr != nil {
			return "", sendErr
		}
		externalRef = ref
		raw, _ := json.Marshal(map[string]string{"external_ref": ref})
		return string(raw), nil
	})
	if err != nil {
		return "", err
	}
	if out.Cached && externalRef == "" && out.ResultJSON != "" {
		var parsed struct {
			ExternalRef string `json:"external_ref"`
		}
		if json.Unmarshal([]byte(out.ResultJSON), &parsed) == nil {
			externalRef = parsed.ExternalRef
		}
	}
	return externalRef, nil
}

func truncateRunes(s string, maxLen int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= maxLen {
		return string(r)
	}
	return string(r[:maxLen]) + "..."
}

func parseRememberNote(raw string) (title, body string) {
	trimmed := strings.TrimSpace(strings.ReplaceAll(raw, "\r\n", "\n"))
	firstLine, rest, hasRest := strings.Cut(trimmed, "\n")
	firstLine = strings.TrimSpace(firstLine)
	if left, right, hasPipe := strings.Cut(firstLine, "|"); hasPipe {
		title = strings.TrimSpace(strings.TrimLeft(left, "#-* "))
		restBody := strings.TrimSpace(right)
		if hasRest && strings.TrimSpace(rest) != "" {
			if restBody != "" {
				restBody += "\n" + strings.TrimSpace(rest)
			} else {
				restBody = strings.TrimSpace(rest)
			}
		}
		if title == "" {
			title = truncateRunes(restBody, 64)
		}
		if restBody == "" {
			restBody = title
		}
		return truncateRunes(title, 80), restBody
	}
	if hasRest && strings.TrimSpace(rest) != "" {
		title = strings.TrimSpace(strings.TrimLeft(firstLine, "#-* "))
		if title == "" {
			title = truncateRunes(strings.TrimSpace(rest), 64)
		}
		return truncateRunes(title, 80), strings.TrimSpace(rest)
	}
	clean := strings.TrimSpace(strings.TrimLeft(trimmed, "#-* "))
	if clean == "" {
		clean = trimmed
	}
	return truncateRunes(clean, 64), trimmed
}

func cloneMap(src map[string]string) map[string]string {
	out := make(map[string]string, len(src)+4)
	for k, v := range src {
		out[k] = v
	}
	return out
}

func mergeMap(dst, extra map[string]string) {
	for k, v := range extra {
		if trimmed := strings.TrimSpace(k); trimmed != "" && trimmed != MetaTrustedControlPlane {
			dst[k] = v
		}
	}
}

func composeUntrustedWithQuoted(untrustedPayload, body, quoted string, extraContext ...string) string {
	base := nonEmpty(untrustedPayload, body)
	var sections []string
	if len(extraContext) > 0 {
		if cw := strings.TrimSpace(extraContext[0]); cw != "" && !strings.Contains(base, cw) {
			sections = append(sections, "[Recent Group Context]\n"+cw)
		}
	}
	if q := strings.TrimSpace(quoted); q != "" && !strings.Contains(base, q) {
		sections = append(sections, "[Quoted Context]\n"+q)
	}
	if len(sections) == 0 {
		return base
	}
	sections = append(sections, "[Message]\n"+base)
	return strings.Join(sections, "\n\n")
}

func buildKBRetrievalQuery(routeBody, quotedText, ocrPlain, untrustedFallback string) string {
	ocr := strings.TrimSpace(ocrPlain)
	if ocr == "" {
		return untrustedFallback
	}
	var parts []string
	if cleanBody := strings.TrimSpace(routeBody); cleanBody != "" && cleanBody != sdk.PlaceholderImageAttachment {
		parts = append(parts, cleanBody)
	}
	if q := strings.TrimSpace(quotedText); q != "" {
		parts = append(parts, q)
	}
	parts = append(parts, ocr)
	return strings.Join(parts, "\n")
}
