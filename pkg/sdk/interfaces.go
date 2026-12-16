package sdk

import (
	"context"
	"time"
)

// Executor runs a dispatched prompt against an AI model, CLI agent, or orchestration backend.
type Executor interface {
	Name() string
	Execute(ctx context.Context, req DispatchRequest) (DispatchResult, error)
	Health(ctx context.Context) HealthReport
}

// CapabilityExecutor is an optional extension of Executor that declares which
// runtime capabilities the executor supports so the kernel and diagnostics can
// adapt dispatch behavior without hardcoding executor names.
type CapabilityExecutor interface {
	Executor
	Capabilities() ExecutorCapabilities
}

// ResolveExecutorCapabilities returns the declared ExecutorCapabilities when ex
// implements CapabilityExecutor, or safe conservative defaults for legacy L2/L3
// executors that do not implement the optional interface.
func ResolveExecutorCapabilities(ex Executor) ExecutorCapabilities {
	if ex == nil {
		return ExecutorCapabilities{}
	}
	if ce, ok := ex.(CapabilityExecutor); ok {
		return ce.Capabilities()
	}
	var caps ExecutorCapabilities
	if _, isOrch := ex.(SessionOrchestrator); isOrch {
		caps.AsyncDispatch = true
	}
	return caps
}

// SessionOrchestrator is an optional extension for async multi-agent orchestration backends
// supporting follow-ups and specialist handoffs on already-dispatched external tasks.
type SessionOrchestrator interface {
	AppendFollowup(ctx context.Context, req FollowupRequest) (FollowupResult, error)
	HandoffTask(ctx context.Context, req HandoffRequest) (HandoffResult, error)
}

// DraftTicketOrchestrator is an optional extension of SessionOrchestrator supporting
// creating an unassigned/backlog external ticket prior to waking or assigning an agent.
type DraftTicketOrchestrator interface {
	SessionOrchestrator
	CreateDraftTicket(ctx context.Context, req DraftTicketRequest) (DraftTicketResult, error)
}

// Hook intercepts microkernel pipeline stages for security, compliance, or telemetry.
type Hook interface {
	Name() string
	Stages() []HookStage
	Evaluate(ctx context.Context, stage HookStage, payload HookPayload) (HookDecision, error)
	Health(ctx context.Context) HealthReport
}

// ChannelSender is the minimal write-only outbound messaging role interface.
type ChannelSender interface {
	Send(ctx context.Context, threadID, text string, meta map[string]string) error
}

// Channel connects an external messaging surface (Feishu, Slack, Telegram, CLI, Web) to XTwin.
type Channel interface {
	Name() string
	ChannelSender
	Health(ctx context.Context) HealthReport
}

// ActionDecider is the narrow role interface for external consumers (channels, web, CLI)
// submitting human-in-the-loop approval decisions.
type ActionDecider interface {
	HandleAction(ctx context.Context, act ActionEvent) (ActionOutcome, error)
}

// ApprovalCardSender is the narrow role interface for delivering and updating interactive approval cards.
type ApprovalCardSender interface {
	SendApprovalCard(ctx context.Context, threadID string, card ApprovalCard) (string, error)
	UpdateCallbackCard(ctx context.Context, callbackToken string, outcome ActionOutcome, operatorID string) error
}

// ExecutorResolver is a narrow read-only role interface for resolving mounted Executors by name.
type ExecutorResolver interface {
	ResolveExecutor(name string) (Executor, bool)
}

// HookEvaluator is a narrow role interface for evaluating mounted governance Hooks at a pipeline stage.
type HookEvaluator interface {
	EvaluateHooks(ctx context.Context, stage HookStage, payload HookPayload) (HookDecision, error)
}

// CapabilityChannel is an optional extension of Channel that declares which
// capability families and optional seams the channel supports so the kernel,
// scheduler, and diagnostics can discover capabilities declaratively.
type CapabilityChannel interface {
	Channel
	ChannelCapabilities() ChannelCapabilities
}

// ResolveChannelCapabilities returns the declared ChannelCapabilities when ch
// implements CapabilityChannel, or derives conservative capabilities from the
// optional channel interfaces implemented by legacy L2/L3 channels.
func ResolveChannelCapabilities(ch Channel) ChannelCapabilities {
	if ch == nil {
		return ChannelCapabilities{}
	}
	if cc, ok := ch.(CapabilityChannel); ok {
		return cc.ChannelCapabilities()
	}
	var caps ChannelCapabilities
	if _, ok := ch.(ServeableChannel); ok {
		caps.SupportsInboundListen = true
	}
	if _, ok := ch.(OwnerDMChannel); ok {
		caps.SupportsOwnerDM = true
	}
	if _, ok := ch.(StreamStatusChannel); ok {
		caps.SupportsStreamStatus = true
	}
	if _, ok := ch.(InteractiveChannel); ok {
		caps.SupportsInteractiveCards = true
	}
	if _, ok := ch.(MenuCardContextChannel); ok {
		caps.SupportsMenuCardContext = true
	}
	if _, ok := ch.(CardRefChannel); ok {
		caps.SupportsCardRef = true
	}
	if _, ok := ch.(ProgressChannel); ok {
		caps.SupportsProgressCards = true
	}
	if _, ok := ch.(EventEnricher); ok {
		caps.SupportsEventEnrichment = true
	}
	if _, ok := ch.(AttachmentDownloader); ok {
		caps.SupportsAttachments = true
	}
	if _, ok := ch.(CommentReplyChannel); ok {
		caps.SupportsCommentReplies = true
	}
	if _, ok := ch.(ThreadActivityReader); ok {
		caps.SupportsThreadActivity = true
	}
	return caps
}

// MessagingChannel is the converged capability-family interface for channels that
// combine real-time inbound event listening (ServeableChannel) with operator DM
// and default thread routing (OwnerDMChannel).
type MessagingChannel interface {
	ServeableChannel
	OwnerDMChannel
}

// InteractiveCardChannel is the converged capability-family interface for channels
// supporting interactive approval/menu cards, callback reference normalization,
// and menu card update context.
type InteractiveCardChannel interface {
	InteractiveChannel
	MenuCardContextChannel
	CardRefChannel
}

// MediaEnrichmentChannel is the converged capability-family interface for channels
// supporting pre-dispatch event context enrichment and inbound attachment downloads.
type MediaEnrichmentChannel interface {
	Channel
	EventEnricher
	AttachmentDownloader
}

// ThreadContextChannel is the converged capability-family interface for channels
// supporting 0-Token thread activity polling and external comment thread replies.
type ThreadContextChannel interface {
	Channel
	ThreadActivityReader
	CommentReplyChannel
}

// StreamStatusChannel is an optional Channel extension reporting live stream connectivity
// purely from in-memory atomic state without spawning a child subprocess.
type StreamStatusChannel interface {
	IsStreamConnected() bool
}

// ServeableChannel is an optional extension of Channel for real-time inbound event listeners.
type ServeableChannel interface {
	Channel
	Listen(ctx context.Context, onEvent func(context.Context, Event)) error
}

// InteractiveChannel is an optional extension of Channel for rich approval cards and button callbacks.
type InteractiveChannel interface {
	Channel
	SendApprovalCard(ctx context.Context, threadID string, card ApprovalCard) (string, error)
	UpdateCallbackCard(ctx context.Context, callbackToken string, outcome ActionOutcome, operatorID string) error
}

// MenuCardContextChannel is an optional Channel extension that contributes the
// channel-specific metadata (vendor IDs, existing card references) needed to
// deliver or update an interactive menu card on that channel.
type MenuCardContextChannel interface {
	MenuCardContext(ev Event) map[string]string
}

// OwnerDMChannel is an optional Channel extension that resolves direct-message
// threads for operators instead of relying on channel-vendor knowledge in the kernel.
type OwnerDMChannel interface {
	// OwnerDMThreadID maps a configured owner ID to a DM thread; ok=false means
	// the ID is not a DM-able destination on this channel.
	OwnerDMThreadID(ownerID string) (threadID string, ok bool)
	// DefaultThreadID returns the channel fallback thread (its default chat), or "".
	DefaultThreadID() string
}

// CardRefChannel is an optional Channel extension that normalizes a stored
// approval card reference for later in-place updates.
type CardRefChannel interface {
	// ResolveCallbackRef maps a stored external ref plus thread context to the
	// token UpdateCallbackCard expects.
	ResolveCallbackRef(externalRef, threadID string) string
}

// CardLifecycleChannel is an optional Channel extension for creating and updating
// mutable in-place status cards programmatically (such as release or workflow cards).
type CardLifecycleChannel interface {
	CreateStatusCard(ctx context.Context, spec StatusCardSpec) (string, error)
	UpdateStatusCard(ctx context.Context, cardRef string, spec StatusCardSpec) error
}

// EventEnricher is an optional Channel extension that fetches external context
// (such as linked cloud documents or comment threads) before microkernel dispatch.
// Returning ok=false drops self-reply loops or ignored notices safely.
type EventEnricher interface {
	EnrichEvent(ctx context.Context, ev Event) (Event, bool)
}

// AttachmentDownloader is an optional Channel extension for fetching raw attachment bytes
// (such as Feishu image_key, DingTalk downloadCode/mediaId, or Telegram file_id) bounded by maxBytes.
type AttachmentDownloader interface {
	DownloadAttachment(ctx context.Context, ev Event, att AttachmentRef, maxBytes int64) (data []byte, mimeType string, err error)
}

// ProgressChannel is an optional Channel extension for live in-place progress cards
// during long-running agent dispatches.
type ProgressChannel interface {
	StartProgress(ctx context.Context, ev Event, agentName, summary string) (string, error)
	FinishProgress(ctx context.Context, ev Event, cardRef, agentName string, res DispatchResult, dispatchErr error) error
}

// ProgressUpdateChannel is an optional extension of ProgressChannel for updating an
// active in-place progress card while a streaming executor reports live status.
type ProgressUpdateChannel interface {
	ProgressChannel
	UpdateProgress(ctx context.Context, ev Event, cardRef, agentName, status string) error
}

// ProgressFunc receives live status lines emitted by streaming executors (such as Pi / OMP).
type ProgressFunc func(status string)

type progressFuncKey struct{}

// WithProgressFunc attaches an optional streaming progress callback to ctx.
func WithProgressFunc(ctx context.Context, fn ProgressFunc) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, progressFuncKey{}, fn)
}

// ReportProgress invokes any ProgressFunc attached to ctx.
func ReportProgress(ctx context.Context, status string) {
	if ctx == nil || status == "" {
		return
	}
	if fn, ok := ctx.Value(progressFuncKey{}).(ProgressFunc); ok && fn != nil {
		fn(status)
	}
}

// CommentReplyChannel is an optional Channel extension for posting replies directly back
// to external document or table comment threads (e.g. Feishu Drive/Doc/Bitable comments).
type CommentReplyChannel interface {
	ReplyComment(ctx context.Context, fileToken, fileType, commentID, text string) error
}

// ThreadActivityReader is an optional Channel extension for 0-Token read-only history polling
// to detect whether specified actors have posted in a conversation thread since a reference point.
type ThreadActivityReader interface {
	HasActorActivitySince(ctx context.Context, threadID, afterMessageID string, afterTime time.Time, actorIDs []string) (bool, string, error)
}

// Tracker synchronizes XTwin tasks with an external ledger (Feishu Base, Linear, Jira, Notion).
type Tracker interface {
	Name() string
	SyncTask(ctx context.Context, taskID, status string, fields map[string]any) error
	Health(ctx context.Context) HealthReport
}

// WatchableTracker is an optional extension of Tracker that supports 0-Token incremental polling.
type WatchableTracker interface {
	Tracker
	PollRecords(ctx context.Context, limit int) ([]TrackerRecord, error)
}

// TargetedWatchableTracker is an optional extension of WatchableTracker supporting direct
// point-lookup polling for locally tracked non-terminal external IDs.
type TargetedWatchableTracker interface {
	WatchableTracker
	PollTrackedRecords(ctx context.Context, externalIDs []string, limit int) ([]TrackerRecord, error)
}

// Job is a periodic 0-Token background reconciler, watcher, or watchdog managed by XTwin's Scheduler.
type Job interface {
	Name() string
	Interval() time.Duration
	Run(ctx context.Context, dryRun bool) (JobResult, error)
}

// Forge abstracts Git hosting platforms (GitHub, GitCode, GitLab, Gitee) for PR lifecycle operations.
type Forge interface {
	Name() string
	ListPRs(ctx context.Context, owner, repo, state string, limit int) ([]PRSummary, error)
	GetPR(ctx context.Context, owner, repo string, number int) (PRSummary, error)
	CreatePR(ctx context.Context, req CreatePRRequest) (PRSummary, error)
	ListComments(ctx context.Context, owner, repo string, number int) ([]PRComment, error)
	Health(ctx context.Context) HealthReport
}

// IssueForge is an optional Forge extension supporting issue lookup, cross-repo
// `Refs <proj>#<iid>` linking, and idempotent issue closing.
type IssueForge interface {
	GetIssue(ctx context.Context, owner, repo string, number int) (IssueSummary, error)
	LinkIssue(ctx context.Context, req LinkIssueRequest) error
	CloseIssue(ctx context.Context, req CloseIssueRequest) (IssueSummary, error)
}

// IssueTrackerForge extends Forge and IssueForge with full issue lifecycle operations (list, create/reuse, update, comment).
type IssueTrackerForge interface {
	Forge
	IssueForge
	ListIssues(ctx context.Context, owner, repo, state string, limit int) ([]IssueSummary, error)
	CreateIssue(ctx context.Context, req CreateIssueRequest) (IssueSummary, error)
	CreateOrReuseIssue(ctx context.Context, req CreateIssueRequest) (IssueCreateResult, error)
	UpdateIssue(ctx context.Context, req UpdateIssueRequest) (IssueSummary, error)
	AddIssueComment(ctx context.Context, owner, repo string, number int, body string) error
}

// ToolCatalog is the narrow read-only tool discovery role interface.
type ToolCatalog interface {
	ListTools(ctx context.Context) ([]ToolDefinition, error)
}

// ToolCaller is the narrow tool invocation role interface.
type ToolCaller interface {
	CallTool(ctx context.Context, qualifiedName string, argsJSON string) (ToolCallResult, error)
}

// ToolProvider exposes discoverable, callable external tools (such as MCP servers) to Executors.
type ToolProvider interface {
	ToolCatalog
	ToolCaller
	Health(ctx context.Context) []HealthReport
	Close() error
}

// DispatchPolicy is an optional microkernel extension point for domain-specific routing guards,
// intent downgrades, environment protections, and approval option vocabularies.
type DispatchPolicy interface {
	Name() string
	EvaluatePolicy(ctx context.Context, req DispatchPolicyRequest) (DispatchPolicyDecision, error)
}

// SyncDispatchPolicy is an optional narrow role interface for deterministic,
// context-free DispatchPolicy implementations used during synchronous routing and admission preview.
type SyncDispatchPolicy interface {
	EvaluatePolicySync(req DispatchPolicyRequest) (DispatchPolicyDecision, error)
}

// ApprovalExecutionHost exposes narrow post-commit execution capabilities to an ApprovalHandler
// after the kernel has atomically committed the approval state transition.
type ApprovalExecutionHost interface {
	VerifyExecutionAllowed(ctx context.Context, apr ApprovalRecord, actorID string) error
	CheckBudget(ctx context.Context, actorID, agentName string) error
	CoordinatorAgent(fallback string) string
	RunOutbox(ctx context.Context, effectKind, idempotencyKey string, payload map[string]string, fn func(context.Context) (string, error)) (cachedResultJSON string, cached bool, effectID string, err error)
	CreateTaskAndFollowupApproval(ctx context.Context, req FollowupApprovalRequest) (taskID string, followApprovalID string, err error)
	HandoffTask(ctx context.Context, req HandoffRequest) (HandoffResult, error)
	AppendFollowup(ctx context.Context, req FollowupRequest) (FollowupResult, error)
	RecordAudit(ctx context.Context, actor, action, target, status, summary string, durationMS int64)
}

// ApprovalHandler is an optional microkernel extension point for domain-specific approval
// transition classification and post-commit execution workflows.
type ApprovalHandler interface {
	Name() string
	PlanAction(ctx context.Context, apr ApprovalRecord, act ActionEvent) (ApprovalPlan, bool, error)
	ExecuteAction(ctx context.Context, host ApprovalExecutionHost, apr ApprovalRecord, act ActionEvent) (ActionOutcome, bool, error)
}
