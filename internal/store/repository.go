package store

import (
	"context"
	"io"
	"reflect"
	"strings"
	"time"
)

// BackendDescriber exposes backend-agnostic storage identity and diagnostic details
// so upper layers (such as doctor) never depend on SQLite-specific methods like DBPath.
type BackendDescriber interface {
	BackendName() string
	BackendInfo() string
}

// GateStore manages persisted approval gate, pause switch, active executor, and radar policy state.
type GateStore interface {
	GetGateState(ctx context.Context) (GateState, error)
	SetGateMode(ctx context.Context, mode, actor string) (GateState, error)
	SetPaused(ctx context.Context, paused bool, actor string) (GateState, error)
	SetExecutorType(ctx context.Context, executorType, actor string) (GateState, error)
	SetRadarMode(ctx context.Context, radarMode, actor string) (GateState, error)
}

// TaskPatch specifies optional non-empty metadata fields to update on an existing task.
type TaskPatch struct {
	AgentName          string
	Status             string
	Repo               string
	PRNumber           int
	PRURL              string
	Worktree           string
	SourceRef          string
	ExternalID         string
	HopCount           *int
	CoderAgent         string
	ReviewedBy         string
	ReviewSHA          string
	ReviewVerdict      string
	PolicyVersion      string
	MandateBasisJSON   string
	PausedAt           *string
	PauseAccumulatedMS *int64
	DeadlineAt         *string
}

// TaskHandoffRequest specifies parameters for an atomic multi-agent task handoff.
type TaskHandoffRequest struct {
	TaskID     string
	ActorAgent string
	ToAgent    string
	Role       string // "implement" | "review"
	CommitSHA  string
	Verdict    string // "APPROVE" | "REQUEST_CHANGES" | "BLOCKED"
	Summary    string
	MaxHops    int
}

// TaskStore manages canonical work items tracked by XTwin.
type TaskStore interface {
	CreateTask(ctx context.Context, title, agentName, status, channel, externalID, requestID string) (Task, error)
	GetTask(ctx context.Context, taskID string) (Task, error)
	ListTasks(ctx context.Context, limit int) ([]Task, error)
	ListTasksByStatus(ctx context.Context, status string, limit int) ([]Task, error)
	UpdateTaskStatus(ctx context.Context, taskID, status, repo string, prNumber int, prURL, worktree string) error
	UpdateTask(ctx context.Context, taskID string, patch TaskPatch) (Task, error)
	HandoffTask(ctx context.Context, req TaskHandoffRequest) (Task, error)
}

// SlotStore manages exclusive concurrency locks over logical workspace resources.
type SlotStore interface {
	AcquireSlot(ctx context.Context, resource, holder, agentName, stage string) error
	ReleaseSlot(ctx context.Context, resource, holder string) error
}

// AuditFilter specifies optional conjunctive filters and pagination for QueryAudits / CountAudits.
type AuditFilter struct {
	RequestID string
	Target    string
	Actor     string
	Action    string
	Status    string
	Query     string
	Limit     int
	Offset    int
}

// AuditStore persists and queries immutable redacted audit log entries.
type AuditStore interface {
	RecordAudit(ctx context.Context, entry AuditEntry) error
	ListAudits(ctx context.Context, limit int) ([]AuditEntry, error)
	QueryAudits(ctx context.Context, filter AuditFilter) ([]AuditEntry, error)
}

// AuditCounter is an optional capability implemented by stores supporting total count queries for filtered audit pagination.
type AuditCounter interface {
	CountAudits(ctx context.Context, filter AuditFilter) (int, error)
}

// CursorStore tracks monotonic composite watermarks for incremental polling and sync jobs.
type CursorStore interface {
	AdvanceCursor(ctx context.Context, key, cursorTime, cursorID string) (bool, error)
	ListCursors(ctx context.Context) ([]SyncCursor, error)
}

// ApprovalAllowRule persists a scoped auto-allow rule created when an operator approves
// a low- or medium-risk action and chooses to allow similar future actions.
type ApprovalAllowRule struct {
	ID               string `json:"id"`
	Agent            string `json:"agent"`
	ActionKind       string `json:"action_kind"`
	ToolPattern      string `json:"tool_pattern,omitempty"`
	MaxRisk          string `json:"max_risk"` // low | medium
	CreatedBy        string `json:"created_by,omitempty"`
	SourceApprovalID string `json:"source_approval_id,omitempty"`
	ExpiresAt        string `json:"expires_at,omitempty"`
	RevokedAt        string `json:"revoked_at,omitempty"`
	CreatedAt        string `json:"created_at"`
}

// ApprovalAllowRuleStore manages scoped auto-allow rules for low/medium-risk approvals.
type ApprovalAllowRuleStore interface {
	CreateApprovalAllowRule(ctx context.Context, rule ApprovalAllowRule) (ApprovalAllowRule, error)
	ListApprovalAllowRules(ctx context.Context, includeRevoked bool, limit int) ([]ApprovalAllowRule, error)
	MatchApprovalAllowRule(ctx context.Context, agent, actionKind, toolName, risk string, now time.Time) (ApprovalAllowRule, bool, error)
	RevokeApprovalAllowRule(ctx context.Context, id, actor string) (ApprovalAllowRule, error)
}

// ApprovalStore manages human-in-the-loop approval records and atomic state transitions.
type ApprovalStore interface {
	CreateApproval(ctx context.Context, req Approval) (Approval, error)
	GetApproval(ctx context.Context, id string) (Approval, error)
	ListApprovals(ctx context.Context, status string, limit int) ([]Approval, error)
	TransitionApproval(ctx context.Context, id, newStatus, actor string) (Approval, bool, error)
	SetApprovalExternalRef(ctx context.Context, id, externalRef string) error
	MarkApprovalUncertain(ctx context.Context, id, actor, externalRef string) (Approval, error)
	ReopenApproval(ctx context.Context, id string) error
}

// AlertCooldownStore tracks alert deduplication and cooldown windows for background jobs.
type AlertCooldownStore interface {
	ShouldSendAlert(ctx context.Context, alertKey string, cooldown time.Duration) (bool, error)
	MarkAlertSent(ctx context.Context, alertKey, summary string) error
}

// UsageStore records and aggregates LLM/executor token consumption and USD budget spend.
type UsageStore interface {
	RecordUsage(ctx context.Context, entry UsageEntry) error
	MonthlyUsageSummary(ctx context.Context, yearMonth string, limitUSD, warnPct float64) (UsageSummary, error)
	AgentUsageProfiles(ctx context.Context, yearMonth string) ([]AgentUsageProfile, error)
}

// UsageWindowStore is an optional capability implemented by stores supporting
// arbitrary UTC time-window aggregations over usage_logs (e.g. 24h daily or 7d weekly digests).
type UsageWindowStore interface {
	UsageSummaryWindow(ctx context.Context, start, end time.Time) (UsageWindowSummary, error)
}

// SessionStore persists conversation thread bindings, bounded multi-turn message history,
// and rolling compaction summaries for stateful CLI/executor sessions.
type SessionStore interface {
	GetSession(ctx context.Context, sessionKey string) (AgentSession, bool, error)
	UpsertSession(ctx context.Context, sess AgentSession) error
	DeleteSession(ctx context.Context, sessionKey string) error
	DeleteSessionsByThread(ctx context.Context, channel, threadID string) (int64, error)
	ListSessions(ctx context.Context, limit int) ([]AgentSession, error)
	GetSessionMemory(ctx context.Context, sessionKey string, limit int) (SessionMemory, error)
	AppendSessionMessages(ctx context.Context, sessionKey string, msgs []SessionMessage, maxMessages int) error
	CompactSessionMemory(ctx context.Context, sessionKey, summary string, keepFromID int64, compactedTurns int) error
}

// InboundDedupStore manages idempotent inbound event deduplication claims and TTL expiry.
type InboundDedupStore interface {
	RecordInboundDedup(ctx context.Context, channel, eventID, decision string, ttl time.Duration) (bool, error)
	ClaimInboundDedup(ctx context.Context, channel, eventID, decision string, ttl time.Duration) (bool, string, error)
	PromoteInboundDedup(ctx context.Context, channel, eventID, decision string, ttl time.Duration) error
	HasInboundDedup(ctx context.Context, channel, eventID string) (bool, error)
	DeleteInboundDedup(ctx context.Context, channel, eventID string) error
	PruneExpiredDedup(ctx context.Context) (int64, error)
}

// EffectStore manages the transactional Outbox ledger for external side effects.
type EffectStore interface {
	ReserveEffect(ctx context.Context, effectKind, idempotencyKey, payloadJSON string, maxAttempts int, allowRetryDropped bool) (Effect, bool, error)
	FinalizeEffect(ctx context.Context, id, newStatus, resultJSON string) (Effect, error)
	GetEffect(ctx context.Context, id string) (Effect, error)
	ListEffects(ctx context.Context, statusFilter string, limit int) ([]Effect, error)
	ReconcileEffect(ctx context.Context, id, targetStatus, evidence, reconciledBy string) (Effect, error)
	PruneTerminalEffects(ctx context.Context, olderThan time.Duration) (int64, error)
}

// DeferredEventStore manages the persistent retry queue for transiently deferred inbound events.
type DeferredEventStore interface {
	EnqueueDeferredEvent(ctx context.Context, source, externalEventID, eventJSON, deferReason string, ttl time.Duration, maxItems int) (DeferredEvent, bool, error)
	ListPendingDeferredEvents(ctx context.Context, limit int) ([]DeferredEvent, error)
	ListDeadLetterDeferredEvents(ctx context.Context, limit int) ([]DeferredEvent, error)
	MarkDeferredReplayed(ctx context.Context, id string) error
	IncrementDeferredAttempt(ctx context.Context, id, reason string) error
	PruneExpiredDeferredEvents(ctx context.Context) (int64, error)
}

// DeferredBackoffStore is an optional capability implemented by stores supporting
// per-event not_before_at rate-limit backoff scheduling on deferred_events.
type DeferredBackoffStore interface {
	ScheduleDeferredRetry(ctx context.Context, id, reason string, notBeforeAt time.Time) error
	SetDeferredNotBefore(ctx context.Context, id string, notBeforeAt time.Time) error
}

// WebControlStore manages one-time Web Console login tickets and aggregated runtime metrics.
type WebControlStore interface {
	CreateWebLoginTicket(ctx context.Context, ttl time.Duration) (rawTicket, expiresAt string, err error)
	ConsumeWebLoginTicket(ctx context.Context, rawTicket string) (bool, error)
	ReadWebMetrics(ctx context.Context) (WebMetricsSnapshot, error)
}

// KBDraftStore manages knowledge curation draft lifecycle transitions.
type KBDraftStore interface {
	InsertKBDraft(ctx context.Context, draft KBDraft) (KBDraft, error)
	GetKBDraft(ctx context.Context, id string) (KBDraft, error)
	ListKBDrafts(ctx context.Context, vaultID, status string, limit int) ([]KBDraft, error)
	UpdateKBDraft(ctx context.Context, id, status, targetRelPath, approvalID, reviewedBy string) (KBDraft, error)
}

// KnowledgeStore manages indexed knowledge notes, full-text search, embeddings, telemetry, and curation drafts.
type KnowledgeStore interface {
	UpsertKBNote(ctx context.Context, note KBNote, tokens KBNoteFTSTokens) (KBNote, error)
	GetKBNote(ctx context.Context, vaultID, relPath string) (KBNote, bool, error)
	GetKBNoteByID(ctx context.Context, noteID string) (KBNote, bool, error)
	ListKBNotes(ctx context.Context, vaultID string) ([]KBNote, error)
	SearchKBNotesFTS(ctx context.Context, ftsQuery string, filter KBSearchFilter) ([]KBNoteFTSMatch, error)
	ListEligibleKBNotes(ctx context.Context, filter KBSearchFilter) ([]KBNote, error)
	DeleteMissingKBNotes(ctx context.Context, vaultID string, activeRelPaths []string) (int64, error)
	ClearKBNotesFTS(ctx context.Context, vaultID string) error
	SaveKBEmbedding(ctx context.Context, emb KBEmbedding) error
	GetKBEmbedding(ctx context.Context, noteID, model string) (KBEmbedding, bool, error)
	GetKBEmbeddingByHash(ctx context.Context, contentSHA256, model string) (KBEmbedding, bool, error)
	ListKBEmbeddings(ctx context.Context, vaultID, model string) ([]KBEmbedding, error)
	RecordKBTelemetry(ctx context.Context, entries ...KBTelemetryEntry) error
	ListKBTelemetryCounts(ctx context.Context, vaultID string, since time.Time) (map[string]int64, error)
	ListKBNoteDistinctRequestHits(ctx context.Context, vaultID string) (map[string]int64, error)
	KBDraftStore
}

// KBEmbeddingPresenceStore is an optional fast-path capability implemented by stores that can
// check whether at least one cached embedding exists for (vaultID, model) without loading
// vector BLOB payloads into memory.
type KBEmbeddingPresenceStore interface {
	HasKBEmbeddings(ctx context.Context, vaultID, model string) (bool, error)
}

// Canonical real-time control-plane change event names emitted over ChangeNotifier (LISTEN/NOTIFY).
const (
	ChangeEventGateModeChanged           = "gate.mode_changed"
	ChangeEventGatePausedChanged         = "gate.paused_changed"
	ChangeEventGateExecutorChanged       = "gate.executor_changed"
	ChangeEventGateRadarChanged          = "gate.radar_changed"
	ChangeEventApprovalCreated           = "approval.created"
	ChangeEventApprovalTransitioned      = "approval.transitioned"
	ChangeEventApprovalReopened          = "approval.reopened"
	ChangeEventEffectReconciled          = "effect.reconciled"
	ChangeEventDeferredEnqueued          = "deferred.enqueued"
	ChangeEventStormFlightCompleted      = "coordination.storm_completed"
	ChangeEventCoordinationLeaseReleased = "coordination.lease_released"
)

// ChangeNotification represents a lightweight real-time state change broadcast emitted
// by multi-node storage backends (e.g., PostgreSQL LISTEN/NOTIFY) without requiring Redis or a message broker.
type ChangeNotification struct {
	Channel   string `json:"channel"`
	Event     string `json:"event"`
	Target    string `json:"target,omitempty"`
	Actor     string `json:"actor,omitempty"`
	Timestamp string `json:"timestamp"`
}

// ChangeNotifier is an optional capability implemented by multi-node backends (such as PostgreSQL)
// to push real-time control-plane updates across horizontally scaled instances.
type ChangeNotifier interface {
	NotifyChange(ctx context.Context, event, target, actor string) error
	ListenChanges(ctx context.Context, handler func(ChangeNotification)) error
}

// DistributedDeferredClaimer is an optional capability implemented by multi-node backends
// that claim batches of pending deferred events using row-level locking (FOR UPDATE SKIP LOCKED)
// so concurrent workers never replay the same deferred event simultaneously.
type DistributedDeferredClaimer interface {
	ClaimPendingDeferredEvents(ctx context.Context, limit int) ([]DeferredEvent, error)
}

// DistributedJobLocker is an optional capability implemented by multi-node backends
// (such as PostgreSQL via session-level pg_try_advisory_lock) so horizontally scaled
// scheduler instances never execute the same named background job concurrently.
type DistributedJobLocker interface {
	TryAcquireJobLock(ctx context.Context, jobName string) (release func(context.Context) error, acquired bool, err error)
}

// DistributedChannelLocker is an optional capability implemented by multi-node backends
// (such as PostgreSQL via session-level pg_try_advisory_lock) so horizontally scaled
// daemon replicas elect a single active consumer leader per ServeableChannel and fail over
// automatically when the leader exits or loses its database session.
type DistributedChannelLocker interface {
	TryAcquireChannelLock(ctx context.Context, channelName string) (release func(context.Context) error, acquired bool, err error)
}

// DistributedChannelLockVerifier is an optional extension of DistributedChannelLocker
// allowing the runtime HA supervisor to verify that the pinned advisory-lock session
// remains healthy and step down promptly on database disconnect.
type DistributedChannelLockVerifier interface {
	VerifyChannelLock(ctx context.Context, channelName string) error
}

// CoordinationLeaseRequest specifies parameters for acquiring a cluster-wide bounded slot lease.
type CoordinationLeaseRequest struct {
	Scope             string
	LeaseKey          string
	HolderID          string
	Tier              string // "interactive" | "background" | "background_poll"
	Total             int
	MaxBackground     int
	MaxBackgroundPoll int
	TTL               time.Duration
}

// CoordinationLeaseCounts summarizes currently active non-expired leases in a scope.
type CoordinationLeaseCounts struct {
	Total          int
	Background     int
	BackgroundPoll int
}

// BudgetLeaseStore is an optional multi-node capability for enforcing bounded slot budgets
// across horizontally scaled replicas using TTL-backed leases.
type BudgetLeaseStore interface {
	TryAcquireCoordinationLease(ctx context.Context, req CoordinationLeaseRequest) (acquired bool, err error)
	RenewCoordinationLease(ctx context.Context, scope, leaseKey string, ttl time.Duration) (bool, error)
	ReleaseCoordinationLease(ctx context.Context, scope, leaseKey string) error
	CountCoordinationLeases(ctx context.Context, scope string) (CoordinationLeaseCounts, error)
}

// StormFlightRecord persists an active or completed distributed storm coalescing flight.
type StormFlightRecord struct {
	FlightID         string    `json:"flight_id"`
	BucketKey        string    `json:"bucket_key"`
	LeaderJSON       string    `json:"leader_json"`
	SignatureJSON    string    `json:"signature_json"`
	ParticipantsJSON string    `json:"participants_json"`
	Completed        bool      `json:"completed"`
	ResultJSON       string    `json:"result_json"`
	Reply            string    `json:"reply"`
	ErrorText        string    `json:"error_text"`
	StartedAt        time.Time `json:"started_at"`
	ExpiresAt        time.Time `json:"expires_at"`
}

// StormFlightStore is an optional multi-node capability for sharing storm-coalescing
// leader flights across horizontally scaled replicas.
type StormFlightStore interface {
	AcquireOrJoinStormFlight(
		ctx context.Context,
		bucketKey string,
		now time.Time,
		candidate StormFlightRecord,
		participantJSON string,
		matchFn func(existingSignatureJSON string) bool,
	) (record StormFlightRecord, isLeader bool, coalesced bool, err error)
	CompleteStormFlight(
		ctx context.Context,
		flightID string,
		bucketKey string,
		finalizeFn func(participantsJSON string) (resultJSON, reply, errText string, err error),
	) (StormFlightRecord, error)
	GetStormFlight(ctx context.Context, flightID string) (StormFlightRecord, bool, error)
	ListActiveStormFlights(ctx context.Context, bucketKey string, now time.Time) ([]StormFlightRecord, error)
}

// CoordinationStore combines optional multi-node coordination capabilities for
// distributed subprocess budgets and cross-replica storm coalescing.
type CoordinationStore interface {
	BudgetLeaseStore
	StormFlightStore
}

// BackupResult summarizes one online local SQLite backup and retention pruning pass.
type BackupResult struct {
	BackupPath  string   `json:"backup_path"`
	SizeBytes   int64    `json:"size_bytes"`
	Kept        int      `json:"kept"`
	PrunedFiles []string `json:"pruned_files,omitempty"`
	CreatedAt   string   `json:"created_at"`
}

// LocalBackupable is an optional capability implemented by embedded local stores (SQLite)
// supporting zero-downtime VACUUM INTO backups, verified restores, and PRAGMA integrity checks.
type LocalBackupable interface {
	Backup(ctx context.Context, destDir string, keep int) (BackupResult, error)
	Restore(ctx context.Context, srcFile string) error
	VerifyIntegrity(ctx context.Context) error
}

// CausalTraceStore resolves full chronological causal traces across tasks, approvals, outbox effects,
// knowledge telemetry, token usage, inbound dedup/deferred queues, and audit logs.
type CausalTraceStore interface {
	TraceWhy(ctx context.Context, ref string) (WhyTrace, error)
}

// ScheduledActionStore manages one-shot future actions and delayed post-execution verification checks.
type ScheduledActionStore interface {
	CreateScheduledAction(ctx context.Context, action ScheduledAction) (ScheduledAction, error)
	GetScheduledAction(ctx context.Context, id string) (ScheduledAction, error)
	ListScheduledActions(ctx context.Context, statusFilter string, limit int) ([]ScheduledAction, error)
	ClaimDueScheduledActions(ctx context.Context, now time.Time, limit int) ([]ScheduledAction, error)
	ExpireOverdueScheduledActions(ctx context.Context, now time.Time) (int64, error)
	CancelScheduledAction(ctx context.Context, id, actor string) (ScheduledAction, error)
	MarkScheduledActionFailed(ctx context.Context, id string) (ScheduledAction, error)
	BindScheduledActionCardRef(ctx context.Context, id, cardRef string) error
	ClaimDuePostChecks(ctx context.Context, now time.Time, limit int) ([]ScheduledAction, error)
	CompleteScheduledActionPostCheck(ctx context.Context, id, postCheckStatus string) (ScheduledAction, error)
}

// ScheduledActionExecutionStore extends ScheduledActionStore with idempotent lookup,
// explicit at-most-once claiming by ID, and persistent execution receipt recording.
type ScheduledActionExecutionStore interface {
	GetScheduledActionByIdempotencyKey(ctx context.Context, idempotencyKey string) (ScheduledAction, bool, error)
	ClaimScheduledActionByID(ctx context.Context, id string, now time.Time) (ScheduledAction, error)
	ClaimScheduledActionForExecution(ctx context.Context, id string, now time.Time, allowTimerClaimed bool) (ScheduledAction, error)
	RecordScheduledActionResult(ctx context.Context, id, status, resultJSON string) (ScheduledAction, error)
}

// AwaitingClueStore manages short-window pending requests waiting for follow-up troubleshooting clues.
type AwaitingClueStore interface {
	UpsertAwaitingClue(ctx context.Context, clue AwaitingClue) (AwaitingClue, error)
	GetPendingAwaitingClue(ctx context.Context, channel, threadID, actorID string, now time.Time) (AwaitingClue, bool, error)
	ClaimAwaitingClue(ctx context.Context, id string, now time.Time) (AwaitingClue, bool, error)
	PruneExpiredAwaitingClues(ctx context.Context, now time.Time) (int64, error)
}

// ThreadSubscriptionStore manages persistent thread-to-task subscription bindings
// (`owner` vs `context_only`) and permanent human `/stop` revocations.
type ThreadSubscriptionStore interface {
	UpsertThreadSubscription(ctx context.Context, sub ThreadSubscription) (ThreadSubscription, error)
	GetThreadSubscription(ctx context.Context, channel, threadID, taskID string) (ThreadSubscription, bool, error)
	ListThreadSubscriptions(ctx context.Context, channel, threadID string) ([]ThreadSubscription, error)
	ListThreadSubscriptionsByTask(ctx context.Context, taskID string) ([]ThreadSubscription, error)
	StopThreadSubscriptions(ctx context.Context, channel, threadID, taskID string) (int64, error)
	DeleteThreadSubscription(ctx context.Context, channel, threadID, taskID string) (int64, error)
}

// TaskReviewStore manages persisted three-state task review verdict records.
type TaskReviewStore interface {
	ListTaskReviews(ctx context.Context, taskID string, limit int) ([]TaskReview, error)
}

// PauseLifecycleStore is an optional capability implemented by stores that record
// pause timestamps and shift active task, approval, and scheduled deadlines upon resume.
type PauseLifecycleStore interface {
	SetPausedAt(ctx context.Context, paused bool, actor string, at time.Time) (GateState, error)
}

// DeadlineExpiryStore is an optional capability implemented by stores supporting
// deterministic expiry scanning for tasks and approvals with deadlines.
type DeadlineExpiryStore interface {
	ExpireOverdueTasks(ctx context.Context, now time.Time) (int64, error)
	ExpireOverdueApprovals(ctx context.Context, now time.Time) (int64, error)
}

// TaskSearchMatch pairs a matched Task with its relevance score (BM25 on SQLite, ts_rank_cd on PostgreSQL).
type TaskSearchMatch struct {
	Task  Task    `json:"task"`
	Score float64 `json:"score"`
}

// AuditSearchMatch pairs a matched AuditEntry with its relevance score.
type AuditSearchMatch struct {
	Audit AuditEntry `json:"audit"`
	Score float64    `json:"score"`
}

// TaskSearchFilter narrows SearchTasksFTS results.
type TaskSearchFilter struct {
	Status    string `json:"status,omitempty"`
	Repo      string `json:"repo,omitempty"`
	AgentName string `json:"agent_name,omitempty"`
	Limit     int    `json:"limit,omitempty"`
}

// AuditSearchFilter narrows SearchAuditsFTS results.
type AuditSearchFilter struct {
	Action string `json:"action,omitempty"`
	Actor  string `json:"actor,omitempty"`
	Target string `json:"target,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

// TaskAuditSearchStore provides BM25 / full-text search over persisted tasks and audit_logs.
type TaskAuditSearchStore interface {
	SearchTasksFTS(ctx context.Context, query string, filter TaskSearchFilter) ([]TaskSearchMatch, error)
	SearchAuditsFTS(ctx context.Context, query string, filter AuditSearchFilter) ([]AuditSearchMatch, error)
}

// Per-agent runtime auto_reply override constants.
const (
	AutoReplyOverrideInherit = ""
	AutoReplyOverrideTrue    = "true"
	AutoReplyOverrideFalse   = "false"
)

// AgentRuntimeOverride stores persisted runtime control overrides for a named agent.
type AgentRuntimeOverride struct {
	AgentName string `json:"agent_name"`
	AutoReply string `json:"auto_reply"` // "" (inherit config) | "true" | "false"
	UpdatedAt string `json:"updated_at"`
	UpdatedBy string `json:"updated_by,omitempty"`
}

// AutoReplyPolicy interprets the persisted override as (allowed, explicit).
func (o AgentRuntimeOverride) AutoReplyPolicy() (allowed bool, explicit bool) {
	switch strings.ToLower(strings.TrimSpace(o.AutoReply)) {
	case AutoReplyOverrideTrue:
		return true, true
	case AutoReplyOverrideFalse:
		return false, true
	default:
		return false, false
	}
}

// AgentRuntimeOverrideStore persists runtime per-agent overrides across restarts.
type AgentRuntimeOverrideStore interface {
	ListAgentRuntimeOverrides(ctx context.Context) ([]AgentRuntimeOverride, error)
	GetAgentRuntimeOverride(ctx context.Context, agentName string) (AgentRuntimeOverride, bool, error)
	SetAgentAutoReplyOverride(ctx context.Context, agentName, autoReply, actor string) (AgentRuntimeOverride, error)
}

// ForgeIssueLink records an idempotent bidirectional link between an XTwin task and a Forge issue.
type ForgeIssueLink struct {
	ID             string `json:"id"`
	TaskID         string `json:"task_id,omitempty"`
	RepoKey        string `json:"repo_key"`
	ForgeKind      string `json:"forge_kind"`
	Owner          string `json:"owner"`
	Repo           string `json:"repo"`
	IssueNumber    int    `json:"issue_number"`
	IssueURL       string `json:"issue_url"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	Status         string `json:"status"`
	CreatedAt      string `json:"created_at"`
	UpdatedAt      string `json:"updated_at"`
}

// ForgeIssueLinkStore manages idempotent Forge issue links and cross-repo bindings.
type ForgeIssueLinkStore interface {
	UpsertForgeIssueLink(ctx context.Context, link ForgeIssueLink) (ForgeIssueLink, error)
	GetForgeIssueLinkByIdempotencyKey(ctx context.Context, repoKey, idempotencyKey string) (ForgeIssueLink, bool, error)
	ListForgeIssueLinksByTask(ctx context.Context, taskID string) ([]ForgeIssueLink, error)
}

// CardSession tracks a mutable outbound status card or notification batch keyed by correlation_key.
type CardSession struct {
	ID             string `json:"id"`
	Channel        string `json:"channel"`
	CorrelationKey string `json:"correlation_key"`
	CardID         string `json:"card_id,omitempty"`
	SurfaceID      string `json:"surface_id,omitempty"`
	Target         string `json:"target,omitempty"`
	Status         string `json:"status"`
	Title          string `json:"title,omitempty"`
	MetadataJSON   string `json:"metadata_json"`
	CreatedAt      string `json:"created_at"`
	UpdatedAt      string `json:"updated_at"`
}

// CardSessionFilter defines structured query filters for card_sessions.
type CardSessionFilter struct {
	Channel    string
	Status     string
	Prefix     string
	OpenOnly   bool
	MetaEquals map[string]string
	Limit      int
}

// CardSessionStore persists interactive/status card sessions and metadata by correlation_key.
type CardSessionStore interface {
	UpsertCardSession(ctx context.Context, sess CardSession) (CardSession, error)
	GetCardSessionByCorrelation(ctx context.Context, channel, correlationKey string) (CardSession, bool, error)
	GetCardSessionByCardID(ctx context.Context, channel, cardID string) (CardSession, bool, error)
	ListCardSessions(ctx context.Context, channel, status, prefix string, limit int) ([]CardSession, error)
	QueryCardSessions(ctx context.Context, filter CardSessionFilter) ([]CardSession, error)
	UpdateCardSessionStatus(ctx context.Context, channel, keyOrCardID, status, title, metadataJSON string) (CardSession, bool, error)
}

// Repository is the full XTwin persistence contract composed of all subdomain interfaces.
// Alternative storage engines (such as PostgreSQL for multi-node deployments) implement this contract.
type Repository interface {
	io.Closer
	BackendDescriber
	GateStore
	TaskStore
	SlotStore
	AuditStore
	CursorStore
	ApprovalStore
	AlertCooldownStore
	UsageStore
	SessionStore
	InboundDedupStore
	EffectStore
	DeferredEventStore
	WebControlStore
	KnowledgeStore
	CausalTraceStore
	ScheduledActionStore
	AwaitingClueStore
	ThreadSubscriptionStore
}

// IsNil reports whether a store interface value is nil or holds a typed nil pointer.
func IsNil(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Ptr, reflect.Interface, reflect.Slice, reflect.Map, reflect.Func, reflect.Chan:
		return rv.IsNil()
	default:
		return false
	}
}

var (
	_ Repository             = (*Store)(nil)
	_ LocalBackupable        = (*Store)(nil)
	_ TaskReviewStore        = (*Store)(nil)
	_ TaskAuditSearchStore   = (*Store)(nil)
	_ PauseLifecycleStore    = (*Store)(nil)
	_ DeadlineExpiryStore    = (*Store)(nil)
	_ DeferredBackoffStore   = (*Store)(nil)
	_ UsageWindowStore       = (*Store)(nil)
	_ ApprovalAllowRuleStore = (*Store)(nil)
)
