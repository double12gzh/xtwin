package kernel

import (
	"context"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// Re-exported constants from internal/kernel/intake for backward compatibility.
const (
	// DefaultAdmissionMaxInlineChars is the default inline character budget before Stage-1 truncation triggers.
	DefaultAdmissionMaxInlineChars = intake.DefaultAdmissionMaxInlineChars
	// AdmissionDecisionAllow indicates an event passed Stage-1 admission (or offline preview admitted it).
	AdmissionDecisionAllow = intake.AdmissionDecisionAllow
	// AdmissionDecisionIgnore indicates Stage-1 AdmissionFilter dropped an inbound event.
	AdmissionDecisionIgnore = intake.AdmissionDecisionIgnore
	// AdmissionDecisionIgnored is the offline preview decision label for dropped/empty messages.
	AdmissionDecisionIgnored = intake.AdmissionDecisionIgnored
	// AdmissionDecisionControl is the offline preview decision label for deterministic control commands.
	AdmissionDecisionControl = intake.AdmissionDecisionControl
	// AdmissionDecisionObserveShadow is the offline preview decision label for observe shadow mode.
	AdmissionDecisionObserveShadow = intake.AdmissionDecisionObserveShadow
	// AuditActionAdmissionIgnored is the audit action emitted when Stage-1 admission drops an inbound event.
	AuditActionAdmissionIgnored = intake.AuditActionAdmissionIgnored
	// AuditActionObserveShadow is the audit action emitted when an event executes in observe shadow mode.
	AuditActionObserveShadow = intake.AuditActionObserveShadow

	// RouteModeIgnore classifies ignored events.
	RouteModeIgnore = intake.RouteModeIgnore
	// RouteModeControl classifies deterministic zero-token control commands.
	RouteModeControl = intake.RouteModeControl
	// RouteModeDirect classifies events routed directly to a specific agent.
	RouteModeDirect = intake.RouteModeDirect
	// RouteModeDefault classifies events routed to Roles.Default fallback.
	RouteModeDefault = intake.RouteModeDefault
	// MatchedLayerMentionAlias identifies Layer-3 @MentionAliases matches.
	MatchedLayerMentionAlias = intake.MatchedLayerMentionAlias

	// ActionStatus handles /status control commands.
	ActionStatus = intake.ActionStatus
	// ActionHelp handles /help control commands.
	ActionHelp = intake.ActionHelp
	// ActionDigest handles /digest control commands.
	ActionDigest = intake.ActionDigest
	// ControlDigest aliases ActionDigest.
	ControlDigest = intake.ControlDigest
	// ActionMenu handles /menu control commands.
	ActionMenu = intake.ActionMenu
	// ControlMenu aliases ActionMenu.
	ControlMenu = intake.ControlMenu
	// ActionGateSet handles /gate mode updates.
	ActionGateSet = intake.ActionGateSet
	// ActionEngineSet handles /engine and /executor updates.
	ActionEngineSet = intake.ActionEngineSet
	// ActionRadarSet handles /radar mode updates.
	ActionRadarSet = intake.ActionRadarSet
	// ActionPause handles /pause control commands.
	ActionPause = intake.ActionPause
	// ActionResume handles /resume control commands.
	ActionResume = intake.ActionResume
	// ActionReset handles /reset and /new control commands.
	ActionReset = intake.ActionReset
	// ActionRemember handles /remember control commands.
	ActionRemember = intake.ActionRemember
	// ActionEditDraft handles /edit draft reply commands.
	ActionEditDraft = intake.ActionEditDraft
	// ActionApprove handles /approve control commands.
	ActionApprove = intake.ActionApprove
	// ActionReject handles /reject control commands.
	ActionReject = intake.ActionReject
	// ActionReply handles /reply control commands.
	ActionReply = intake.ActionReply
	// ActionInvalid indicates an invalid control command argument.
	ActionInvalid = intake.ActionInvalid
	// ActionNoRouteMatch indicates an unmatched group event dropped by configuration.
	ActionNoRouteMatch = intake.ActionNoRouteMatch

	// IntentKBQA classifies operational/how-to Q&A messages.
	IntentKBQA = intake.IntentKBQA
	// IntentHelpOrStatus classifies assistant capability/status inquiries.
	IntentHelpOrStatus = intake.IntentHelpOrStatus
	// IntentMissingClue is the legacy compatibility alias for missing-clue classifications.
	IntentMissingClue = intake.IntentMissingClue
	// IntentIgnore classifies off-topic or self-resolved messages.
	IntentIgnore = intake.IntentIgnore

	// EvidenceSufficient indicates sufficient diagnostic evidence is present.
	EvidenceSufficient = intake.EvidenceSufficient
	// EvidenceMissingKeyClue indicates concrete diagnostic clues are missing.
	EvidenceMissingKeyClue = intake.EvidenceMissingKeyClue

	// ToolNameTaskHandbackFollowup splits a mis-grouped follow-up into an independent store.Task.
	ToolNameTaskHandbackFollowup = intake.ToolNameTaskHandbackFollowup
	// MetricStatusCoalesced is the dispatch/audit status recorded for coalesced storm followers.
	MetricStatusCoalesced = intake.MetricStatusCoalesced
	// FollowupVerdictSameTopic classifies a follow-up belonging to the candidate task.
	FollowupVerdictSameTopic = intake.FollowupVerdictSameTopic
	// FollowupVerdictNewTopic classifies a follow-up belonging to a distinct topic.
	FollowupVerdictNewTopic = intake.FollowupVerdictNewTopic
	// FollowupVerdictResolvedOrIgnore classifies a self-resolved or pure-ack follow-up.
	FollowupVerdictResolvedOrIgnore = intake.FollowupVerdictResolvedOrIgnore

	// DefaultImageMimeType is the fallback MIME type assumed for decoded images.
	DefaultImageMimeType = intake.DefaultImageMimeType

	// MaxUnreadFollowupIDsCap is the maximum number of unread or read followup message IDs retained per item.
	MaxUnreadFollowupIDsCap = intake.MaxUnreadFollowupIDsCap

	defaultAdmissionMaxInlineChars = intake.DefaultAdmissionMaxInlineChars
	auditActionAdmissionIgnored    = intake.AuditActionAdmissionIgnored
	auditActionObserveShadow       = intake.AuditActionObserveShadow
	matchedLayerMentionAlias       = intake.MatchedLayerMentionAlias
	metricStatusCoalesced          = intake.MetricStatusCoalesced
	defaultImageMimeType           = intake.DefaultImageMimeType
	maxUnreadFollowupIDsCap        = intake.MaxUnreadFollowupIDsCap
)

// Re-exported variables from internal/kernel/intake for backward compatibility.
var (
	// PureAckSet lists normalized pure acknowledgement/greeting utterances filtered by Stage-1 admission.
	PureAckSet = intake.PureAckSet
	// ReApprovalID matches approval IDs such as APR-123 or WS-APR-123 in control and quote commands.
	ReApprovalID = intake.ReApprovalID

	pureAckSet   = intake.PureAckSet
	reApprovalID = intake.ReApprovalID
)

// DeclarativeProvider is an optional interface implemented by PluginResolver to contribute
// L1 declarative pack routes, SOUL.md personas, and SKILL.md prompt instructions.
type DeclarativeProvider = intake.DeclarativeProvider

// RouteResult is the deterministic output of Router.RouteEvent / Router.Parse.
type RouteResult = intake.RouteResult

// RouteMatch aliases RouteResult for event-aware layered routing.
type RouteMatch = intake.RouteMatch

// Router classifies incoming events deterministically across 6 priority layers
// with Last-Known-Good (LKG) atomic reload safety and a persistent group directory cache.
type Router = intake.Router

// IdempotencyCache is a concurrency-safe bounded FIFO deduplication cache.
type IdempotencyCache = intake.IdempotencyCache

// AdmissionResult holds the pure, zero-side-effect Stage-1 AdmissionFilter verdict.
type AdmissionResult = intake.AdmissionResult

// AdmissionPreview combines Stage-1 admission, deterministic routing, and agent admission_mode
// without executing any DB writes, disk archives, channel calls, or LLM requests.
type AdmissionPreview = intake.AdmissionPreview

// AdmissionFilter evaluates inbound event text using pure-Go RE2 rules before routing or LLM execution.
type AdmissionFilter = intake.AdmissionFilter

// RouteDryRunResult captures a zero-side-effect single-event evaluation of Stage-1 admission,
// layered event routing, agent admission_mode, and optional Stage-2 IntentClassifier.
type RouteDryRunResult = intake.RouteDryRunResult

// DirectoryCache persists a concurrency-safe (channel, threadID) <-> threadName mapping.
type DirectoryCache = intake.DirectoryCache

// IntentClassification holds the normalized result of Stage-2 intent evaluation.
type IntentClassification = intake.IntentClassification

// IntentClassifyInput carries enriched, untrusted-fenced context for Stage-2 intent evaluation.
type IntentClassifyInput = intake.IntentClassifyInput

// IntentClassifier evaluates ambiguous non-command group messages with strict Fail-Open semantics.
type IntentClassifier = intake.IntentClassifier

// StructuredIntentClassifier is an optional extension of IntentClassifier that accepts enriched context.
type StructuredIntentClassifier = intake.StructuredIntentClassifier

// HTTPIntentClassifier calls a configured OpenAI Completions, OpenAI Responses, or Anthropic Messages
// endpoint with a clamped <=10s timeout and a thread-safe TTL LRU cache.
type HTTPIntentClassifier = intake.HTTPIntentClassifier

// IncidentSignature holds normalized symptom/service tokens and per-family instance IDs.
type IncidentSignature = intake.IncidentSignature

// StormParticipant identifies an actor/message attached to an active StormFlight.
type StormParticipant = intake.StormParticipant

// FollowupCandidateTask represents an active in-progress candidate task/issue evaluated by the followup gate.
type FollowupCandidateTask = intake.FollowupCandidateTask

// FollowupGateDecision captures the three-state deterministic followup classification verdict
// and any split or 0-token self-healing close side effect.
type FollowupGateDecision = intake.FollowupGateDecision

// StormFlight tracks an active in-flight leader incident execution and its coalesced followers.
type StormFlight = intake.StormFlight

// StormCoalescer deduplicates concurrent identical group alert bursts onto a single active leader execution.
type StormCoalescer = intake.StormCoalescer

// TaskHandbackToolProvider exposes the built-in `task__handback_followup` tool for idempotently
// splitting a mis-grouped follow-up out of a parent task into a fresh independent store.Task.
type TaskHandbackToolProvider = intake.TaskHandbackToolProvider

// FollowupWatermarkTracker tracks per-thread unread followup message IDs and timestamps so
// owner replies in a group do not prematurely auto-resolve pending items when new followups arrive.
type FollowupWatermarkTracker = intake.FollowupWatermarkTracker

// VisionEnricher extracts verbatim text from inbound image attachments using an OpenAI-compatible
// Vision endpoint, caching transcriptions by content SHA-256 in <DataDir>/resources/ocr_<sha256>.txt.
type VisionEnricher = intake.VisionEnricher

// NewRouter builds a dynamic Router directly from workspace configuration.
func NewRouter(cfg *config.Config) *Router {
	return intake.NewRouter(cfg)
}

// NewIdempotencyCache creates a bounded deduplication cache.
func NewIdempotencyCache(maxSize int) *IdempotencyCache {
	return intake.NewIdempotencyCache(maxSize)
}

// NewAdmissionFilter compiles AdmissionConfig patterns using Go's RE2 engine.
func NewAdmissionFilter(cfg config.AdmissionConfig, router *Router) (*AdmissionFilter, error) {
	return intake.NewAdmissionFilter(cfg, router)
}

// TruncateInlineText performs UTF-8 rune-safe Head (65%) + Tail (35%) truncation so stack-bottom
// panic and root-cause lines are preserved alongside leading context.
func TruncateInlineText(raw string, maxInline int) (truncatedText string, truncated bool, origRunes int, inlineRunes int) {
	return intake.TruncateInlineText(raw, maxInline)
}

// TruncateInlineTextWithResource performs UTF-8 rune-safe Head (65%) + Tail (35%) truncation,
// embedding resourceID in the middle marker when non-empty.
func TruncateInlineTextWithResource(raw string, maxInline int, resourceID string) (truncatedText string, truncated bool, origRunes int, inlineRunes int) {
	return intake.TruncateInlineTextWithResource(raw, maxInline, resourceID)
}

// EvaluateAdmissionPreview evaluates Stage-1 AdmissionFilter, Router.Parse, and agent admission_mode
// purely in-memory with zero DB writes, zero disk archives, zero channel calls, and zero LLM requests.
func EvaluateAdmissionPreview(cfg config.Config, router *Router, plugins DeclarativeProvider, ev sdk.Event) (AdmissionPreview, error) {
	return intake.EvaluateAdmissionPreview(cfg, router, plugins, ev)
}

// EvaluateRouteDryRun runs a strictly zero-side-effect dry-run of AdmissionFilter + Router + optional Stage-2 classifier.
func EvaluateRouteDryRun(
	ctx context.Context,
	cfg config.Config,
	router *Router,
	plugins DeclarativeProvider,
	classifier IntentClassifier,
	ev sdk.Event,
) (RouteDryRunResult, error) {
	return intake.EvaluateRouteDryRun(ctx, cfg, router, plugins, classifier, ev)
}

// NewDirectoryCache loads or initializes the workspace group directory cache at <dataDir>/directory_cache.json.
func NewDirectoryCache(dataDir string) *DirectoryCache {
	return intake.NewDirectoryCache(dataDir)
}

// MatchesThreadName checks whether candidateTitle matches pattern case-insensitively
// (exact or normalized substring match across spaces/hyphens/underscores).
func MatchesThreadName(candidateTitle, pattern string) bool {
	return intake.MatchesThreadName(candidateTitle, pattern)
}

// NewHTTPIntentClassifier constructs a Stage-2 HTTPIntentClassifier bound to cfg.
func NewHTTPIntentClassifier(cfg config.IntentClassifierConfig) *HTTPIntentClassifier {
	return intake.NewHTTPIntentClassifier(cfg)
}

// ExtractIncidentSignature extracts normalized error/service tokens and per-family instance IDs.
func ExtractIncidentSignature(text string, meta map[string]string) IncidentSignature {
	return intake.ExtractIncidentSignature(text, meta)
}

// ExtractIncidentSignatureWithHints extracts normalized error/service tokens, per-family instance IDs,
// and optional per-route domain keyword hints into the incident signature.
func ExtractIncidentSignatureWithHints(text string, meta map[string]string, hints []string) IncidentSignature {
	return intake.ExtractIncidentSignatureWithHints(text, meta, hints)
}

// ConflictingInstanceIDFamilies returns sorted instance-ID family names where a and b specify differing values.
func ConflictingInstanceIDFamilies(a, b map[string]string) []string {
	return intake.ConflictingInstanceIDFamilies(a, b)
}

// HasInstanceConflict returns true if a and b specify the same instance-ID family with different values.
func HasInstanceConflict(a, b map[string]string) bool {
	return intake.HasInstanceConflict(a, b)
}

// EvaluateFollowupGate evaluates an inbound followup event against an active candidate task across
// three deterministic states: same_topic_followup, new_topic, or resolved_or_ignore.
func EvaluateFollowupGate(ev sdk.Event, candidate FollowupCandidateTask) FollowupGateDecision {
	return intake.EvaluateFollowupGate(ev, candidate)
}

// ApplyFollowupGate evaluates the three-state followup gate and applies deterministic store actions.
func ApplyFollowupGate(
	ctx context.Context,
	tasks store.TaskStore,
	audits store.AuditStore,
	defaultAgent string,
	ev sdk.Event,
	candidate FollowupCandidateTask,
) (FollowupGateDecision, error) {
	return intake.ApplyFollowupGate(ctx, tasks, audits, defaultAgent, ev, candidate)
}

// ShouldCoalesceSignatures evaluates error signal presence, zero instance-ID conflict,
// shared target/component overlap, >= 2 shared normalized tokens, and Jaccard similarity >= 0.5.
func ShouldCoalesceSignatures(a, b IncidentSignature) bool {
	return intake.ShouldCoalesceSignatures(a, b)
}

// NewStormCoalescer creates a StormCoalescer with the given time window (disabled when window <= 0).
func NewStormCoalescer(window time.Duration) *StormCoalescer {
	return intake.NewStormCoalescer(window)
}

// NewTaskHandbackToolProvider constructs a concurrency-safe TaskHandbackToolProvider.
func NewTaskHandbackToolProvider(tasks store.TaskStore, defaultAgent string, audits store.AuditStore) *TaskHandbackToolProvider {
	return intake.NewTaskHandbackToolProvider(tasks, defaultAgent, audits)
}

// NewVisionEnricher constructs a VisionEnricher bound to cfg and workspace dataDir.
func NewVisionEnricher(cfg config.VisionConfig, dataDir string) *VisionEnricher {
	return intake.NewVisionEnricher(cfg, dataDir)
}

// NewFollowupWatermarkTracker constructs an empty FollowupWatermarkTracker.
func NewFollowupWatermarkTracker() *FollowupWatermarkTracker {
	return intake.NewFollowupWatermarkTracker()
}

// IsDeferredProvideAck reports whether utterance is a short "I'll grab logs/info in a moment" deferral.
func IsDeferredProvideAck(utterance string) bool {
	return intake.IsDeferredProvideAck(utterance)
}

// NormalizeAckText normalizes an acknowledgement utterance for deterministic PureAckSet matching.
func NormalizeAckText(trimmed string) string {
	return intake.NormalizeAckText(trimmed)
}

// ResolveAgentAdmissionMode resolves the effective admission_mode for agentName across cfg and optional plugins.
func ResolveAgentAdmissionMode(cfg *config.Config, plugins DeclarativeProvider, agentName string) string {
	return intake.ResolveAgentAdmissionMode(cfg, plugins, agentName)
}

// SanitizeRequestID normalizes reqID into a safe filename/resource identifier token.
func SanitizeRequestID(reqID string) string {
	return intake.SanitizeRequestID(reqID)
}

// ExtractClassifierFaultSignals detects concrete fault clues (stacktrace, trace/request/job IDs,
// dlid, HTTP 5xx, observability links) without firing on vague "broken/报错了" phrases in message bodies.
func ExtractClassifierFaultSignals(text string, meta map[string]string, includeQuotedErrorPhrases bool) []string {
	return intake.ExtractClassifierFaultSignals(text, meta, includeQuotedErrorPhrases)
}

// FormatClassifierPromptPayload formats all untrusted chat context, fault signals, active tasks,
// and repo hints inside PromptPayload + <UNTRUSTED_CHAT_DATA> with dynamic fence escaping.
func FormatClassifierPromptPayload(in IntentClassifyInput) string {
	return intake.FormatClassifierPromptPayload(in)
}

// FormatCrossThreadFollowerReply prefixes baseOutput with the follower's @mention handle when available.
func FormatCrossThreadFollowerReply(baseOutput string, ev sdk.Event) string {
	return intake.FormatCrossThreadFollowerReply(baseOutput, ev)
}

// WithVisionEnriched marks ctx as already having undergone Vision OCR enrichment.
func WithVisionEnriched(ctx context.Context) context.Context {
	return intake.WithVisionEnriched(ctx)
}

// IsVisionEnriched reports whether ctx already carries the Vision OCR enrichment marker.
func IsVisionEnriched(ctx context.Context) bool {
	return intake.IsVisionEnriched(ctx)
}

// DecodeDataURIImage decodes a base64 image data URI while bounding decoded output to maxBytes+1.
func DecodeDataURIImage(dataURI string, maxBytes int64) ([]byte, string, error) {
	return intake.DecodeDataURIImage(dataURI, maxBytes)
}

// SanitizeOCRText escapes untrusted OCR boundary markers and XML tags from transcribed text.
func SanitizeOCRText(raw string) string {
	return intake.SanitizeOCRText(raw)
}

// AppendBoundedUniqueID appends id to ids without duplicates and bounds the resulting slice to capLen.
func AppendBoundedUniqueID(ids []string, id string, capLen int) []string {
	return intake.AppendBoundedUniqueID(ids, id, capLen)
}

// ConsumeUnreadIDSlice removes unread IDs up to and including targetMsgID (or all IDs when targetMsgID is empty).
func ConsumeUnreadIDSlice(unread []string, targetMsgID string) []string {
	return intake.ConsumeUnreadIDSlice(unread, targetMsgID)
}

// EvaluateUnreadWatermark determines whether unread followup IDs or lastFollowup timestamp
// block owner auto-resolution for targetMsgID at ownerReplyTime.
func EvaluateUnreadWatermark(unread []string, lastFollowup time.Time, targetMsgID string, ownerReplyTime time.Time) (bool, []string) {
	return intake.EvaluateUnreadWatermark(unread, lastFollowup, targetMsgID, ownerReplyTime)
}

func isDeferredProvideAck(utterance string) bool {
	return intake.IsDeferredProvideAck(utterance)
}

func normalizeAckText(trimmed string) string {
	return intake.NormalizeAckText(trimmed)
}

func resolveAgentAdmissionMode(cfg *config.Config, plugins DeclarativeProvider, agentName string) string {
	return intake.ResolveAgentAdmissionMode(cfg, plugins, agentName)
}

func sanitizeRequestID(reqID string) string {
	return intake.SanitizeRequestID(reqID)
}

func extractClassifierFaultSignals(text string, meta map[string]string, includeQuotedErrorPhrases bool) []string {
	return intake.ExtractClassifierFaultSignals(text, meta, includeQuotedErrorPhrases)
}

func formatClassifierPromptPayload(in IntentClassifyInput) string {
	return intake.FormatClassifierPromptPayload(in)
}

func formatCrossThreadFollowerReply(baseOutput string, ev sdk.Event) string {
	return intake.FormatCrossThreadFollowerReply(baseOutput, ev)
}

func withVisionEnriched(ctx context.Context) context.Context {
	return intake.WithVisionEnriched(ctx)
}

func isVisionEnriched(ctx context.Context) bool {
	return intake.IsVisionEnriched(ctx)
}

func decodeDataURIImage(dataURI string, maxBytes int64) ([]byte, string, error) {
	return intake.DecodeDataURIImage(dataURI, maxBytes)
}

func sanitizeOCRText(raw string) string {
	return intake.SanitizeOCRText(raw)
}

func appendBoundedUniqueID(ids []string, id string, capLen int) []string {
	return intake.AppendBoundedUniqueID(ids, id, capLen)
}

func consumeUnreadIDSlice(unread []string, targetMsgID string) []string {
	return intake.ConsumeUnreadIDSlice(unread, targetMsgID)
}

func evaluateUnreadWatermark(unread []string, lastFollowup time.Time, targetMsgID string, ownerReplyTime time.Time) (bool, []string) {
	return intake.EvaluateUnreadWatermark(unread, lastFollowup, targetMsgID, ownerReplyTime)
}
