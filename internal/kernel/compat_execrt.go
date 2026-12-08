package kernel

import (
	"context"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// Re-exported constants from internal/kernel/execrt for backward compatibility.
const (
	// OutboxFinalizeTimeout bounds Phase-3 Outbox finalization transactions.
	OutboxFinalizeTimeout = execrt.OutboxFinalizeTimeout

	// DefaultSubprocessTotal is the default process-wide cap on concurrent child subprocesses.
	DefaultSubprocessTotal = execrt.DefaultSubprocessTotal
	// DefaultSubprocessReservedInteractive is the default number of subprocess slots reserved for interactive callers.
	DefaultSubprocessReservedInteractive = execrt.DefaultSubprocessReservedInteractive

	// LaneControlRO executes read-only slash commands (/status, /help) without blocking behind agent work.
	LaneControlRO = execrt.LaneControlRO
	// LaneInteractive executes card action callbacks and state-mutating control commands (/pause, /resume, /gate, /engine, /executor, /radar).
	LaneInteractive = execrt.LaneInteractive
	// LaneWork executes normal agent/chat dispatch events.
	LaneWork = execrt.LaneWork

	// DefaultControlWorkers is the default worker count for the control_ro lane.
	DefaultControlWorkers = execrt.DefaultControlWorkers
	// DefaultControlQueueSize is the default bounded queue capacity for the control_ro lane.
	DefaultControlQueueSize = execrt.DefaultControlQueueSize
	// DefaultInteractiveWorkers is the default worker count for the interactive lane.
	DefaultInteractiveWorkers = execrt.DefaultInteractiveWorkers
	// DefaultInteractiveQueue is the default bounded queue capacity for the interactive lane.
	DefaultInteractiveQueue = execrt.DefaultInteractiveQueue
	// DefaultWorkWorkers is the default worker count for the work lane.
	DefaultWorkWorkers = execrt.DefaultWorkWorkers
	// DefaultWorkQueueSize is the default bounded queue capacity for the work lane.
	DefaultWorkQueueSize = execrt.DefaultWorkQueueSize
	// DefaultDispatcherSubmitTimeout is the fallback enqueue wait budget when no DeferredEventStore is configured.
	DefaultDispatcherSubmitTimeout = execrt.DefaultDispatcherSubmitTimeout
	// DefaultDispatcherEventTimeout is the per-event execution timeout when EventTimeout <= 0.
	DefaultDispatcherEventTimeout = execrt.DefaultDispatcherEventTimeout

	// ToolNameTaskHandoff is the qualified built-in tool name for guarded multi-agent task handoff.
	ToolNameTaskHandoff = execrt.ToolNameTaskHandoff
	// ExecStatusComplete marks a completed task handoff or review verdict execution.
	ExecStatusComplete = execrt.ExecStatusComplete
	// ExecStatusRejected marks a rejected task handoff or review verdict execution.
	ExecStatusRejected = execrt.ExecStatusRejected

	// ReviewRiskLow classifies docs-only changes as low review risk.
	ReviewRiskLow = execrt.ReviewRiskLow
	// ReviewRiskHigh classifies standard code changes as high review risk.
	ReviewRiskHigh = execrt.ReviewRiskHigh
	// ReviewRiskXHigh classifies sensitive security/infra/kernel changes as extra-high review risk.
	ReviewRiskXHigh = execrt.ReviewRiskXHigh

	// EnvTaskID carries the bound XTwin task ID into child agent subprocesses.
	EnvTaskID = execrt.EnvTaskID
	// EnvCallerAgent carries the caller agent identity into child agent subprocesses.
	EnvCallerAgent = execrt.EnvCallerAgent
	// EnvCallerToken carries the signed caller identity token into child agent subprocesses.
	EnvCallerToken = execrt.EnvCallerToken //nolint:gosec // G101: environment variable name, not a secret
	// EnvMCPTools carries the allowed MCP tool filter into child agent subprocesses.
	EnvMCPTools = execrt.EnvMCPTools
	// EnvWorkspace carries the resolved workspace path into child agent subprocesses.
	EnvWorkspace = execrt.EnvWorkspace

	// DefaultCallerTokenTTL is the lifetime of short-lived HMAC-signed caller identity tokens.
	DefaultCallerTokenTTL = execrt.DefaultCallerTokenTTL

	outboxFinalizeTimeout = execrt.OutboxFinalizeTimeout
	execStatusComplete    = execrt.ExecStatusComplete
	execStatusRejected    = execrt.ExecStatusRejected
)

// EffectFunc executes an external side effect outside any SQLite transaction and
// returns an optional JSON result payload.
type EffectFunc = execrt.EffectFunc

// EffectRunOptions configures per-call Outbox reservation and retry behavior.
type EffectRunOptions = execrt.EffectRunOptions

// EffectOutcome summarizes the result of executing or replaying an Outbox effect.
type EffectOutcome = execrt.EffectOutcome

// EffectRunner enforces the strict 3-phase Outbox transaction boundary:
// short ReserveEffect TX -> external I/O outside TX -> short FinalizeEffect TX.
type EffectRunner = execrt.EffectRunner

// SubprocessBudget bounds concurrent short-lived OS child processes (<30s leaf CLI calls)
// while reserving capacity for interactive requests and capping background polling concurrency.
type SubprocessBudget = execrt.SubprocessBudget

// AgentConcurrencyLimiter bounds concurrent long-running agent sessions (such as pi or omp)
// independently of short-lived leaf SubprocessBudget slots, honoring per-agent max_concurrent limits.
type AgentConcurrencyLimiter = execrt.AgentConcurrencyLimiter

// IngressLane identifies the priority/isolation lane for an inbound channel event.
type IngressLane = execrt.IngressLane

// IngressHandlerFunc processes one sanitized (and optionally enriched) inbound channel event.
type IngressHandlerFunc = execrt.IngressHandlerFunc

// IngressDispatcherOptions configures a bounded 3-lane IngressDispatcher.
type IngressDispatcherOptions = execrt.IngressDispatcherOptions

// IngressDispatcher schedules inbound channel events across bounded control_ro, interactive, and work lanes
// with pre-lock enrichment, per-(channel, threadID) FIFO serialization, overflow deferral, and graceful shutdown drain.
type IngressDispatcher = execrt.IngressDispatcher

// CallerTokenClaims represents the signed caller identity payload injected into child agent subprocesses.
type CallerTokenClaims = execrt.CallerTokenClaims

// HandoffDispatchReceipt captures the persistent dispatch record produced by local `task__handoff`.
type HandoffDispatchReceipt = execrt.HandoffDispatchReceipt

// HandoffWakeupFunc asynchronously wakes the downstream `to_agent` after local `task__handoff`.
type HandoffWakeupFunc = execrt.HandoffWakeupFunc

// TaskHandoffToolProvider exposes `task__handoff(task_id, to_agent, summary, commit_sha, role, verdict)`.
type TaskHandoffToolProvider = execrt.TaskHandoffToolProvider

// TaskHandoffOutput is the JSON payload returned by the task__handoff built-in tool.
type TaskHandoffOutput = execrt.TaskHandoffOutput

// ReviewVerdictOutcome captures the persisted terminal business result of recording a three-state review verdict.
type ReviewVerdictOutcome = execrt.ReviewVerdictOutcome

// ReviewRiskAssessment summarizes changed-file path-based review risk grading (`low | high | xhigh`).
type ReviewRiskAssessment = execrt.ReviewRiskAssessment

// BareGitDiffReview holds the output of a zero-checkout bare-Git `git log` / `git show <base>..<sha>` review.
type BareGitDiffReview = execrt.BareGitDiffReview

type taskHandoffOutput = execrt.TaskHandoffOutput

// NewEffectRunner constructs an EffectRunner backed by the given Outbox effect store.
func NewEffectRunner(st store.EffectStore) *EffectRunner {
	return execrt.NewEffectRunner(st)
}

// WithInteractiveExecution marks ctx as an interactive or background execution path for SubprocessBudget scheduling.
func WithInteractiveExecution(ctx context.Context, interactive bool) context.Context {
	return execrt.WithInteractiveExecution(ctx, interactive)
}

// IsInteractiveExecution reports whether ctx is marked as an interactive execution path.
func IsInteractiveExecution(ctx context.Context) bool {
	return execrt.IsInteractiveExecution(ctx)
}

// IsInteractiveEvent reports whether ev represents an interactive user/card/DM/control path
// eligible for reserved interactive SubprocessBudget slots.
func IsInteractiveEvent(ev sdk.Event) bool {
	return execrt.IsInteractiveEvent(ev)
}

// DefaultSubprocessBudget returns the process-wide shared SubprocessBudget singleton (Total=6, ReservedInteractive=2).
func DefaultSubprocessBudget() *SubprocessBudget {
	return execrt.DefaultSubprocessBudget()
}

// NewSubprocessBudget creates a bounded subprocess semaphore.
// Non-positive total falls back to DefaultSubprocessTotal (6); when both arguments are <= 0,
// reservedInteractive falls back to DefaultSubprocessReservedInteractive (2).
func NewSubprocessBudget(total, reservedInteractive int) *SubprocessBudget {
	return execrt.NewSubprocessBudget(total, reservedInteractive)
}

// AcquireCrossProcessLock acquires an exclusive cross-process advisory file lock on lockPath,
// polling until acquired or ctx is canceled, and returns an idempotent release function.
func AcquireCrossProcessLock(ctx context.Context, lockPath string) (func(), error) {
	return execrt.AcquireCrossProcessLock(ctx, lockPath)
}

// AcquireCrossProcessSlot acquires one slot out of a bounded cross-process advisory file-lock pool
// stored under lockDir (for example, to prevent CLI invocations and the daemon from thrashing subprocess budgets).
func AcquireCrossProcessSlot(ctx context.Context, lockDir, prefix string, slots int) (func(), error) {
	return execrt.AcquireCrossProcessSlot(ctx, lockDir, prefix, slots)
}

// NewAgentConcurrencyLimiter creates a per-agent concurrency limiter with defaultMax fallback
// (defaulting to config.DefaultAgentMaxConcurrent when <= 0).
func NewAgentConcurrencyLimiter(defaultMax int, perAgent map[string]int) *AgentConcurrencyLimiter {
	return execrt.NewAgentConcurrencyLimiter(defaultMax, perAgent)
}

// NewAgentConcurrencyLimiterFromConfig constructs an AgentConcurrencyLimiter using
// agents.<name>.max_concurrent from cfg and config.DefaultAgentMaxConcurrent as fallback.
func NewAgentConcurrencyLimiterFromConfig(cfg *config.Config) *AgentConcurrencyLimiter {
	return execrt.NewAgentConcurrencyLimiterFromConfig(cfg)
}

// IsEventPreEnriched reports whether IngressDispatcher has already run sdk.EventEnricher for ctx.
func IsEventPreEnriched(ctx context.Context) bool {
	return execrt.IsEventPreEnriched(ctx)
}

// SanitizeInboundMetadata returns a shallow copy of raw with MetaTrustedControlPlane stripped.
func SanitizeInboundMetadata(raw map[string]string) map[string]string {
	return execrt.SanitizeInboundMetadata(raw)
}

// ClassifyEventLane deterministically assigns an inbound event to control_ro, interactive, or work.
func ClassifyEventLane(router *Router, ev sdk.Event) IngressLane {
	return execrt.ClassifyEventLane(router, ev)
}

// NewIngressDispatcher constructs and starts worker pools for all three ingress lanes.
func NewIngressDispatcher(opts IngressDispatcherOptions) *IngressDispatcher {
	return execrt.NewIngressDispatcher(opts)
}

// WithCallerToken attaches a signed caller identity token to ctx for downstream verification.
func WithCallerToken(ctx context.Context, token string) context.Context {
	return execrt.WithCallerToken(ctx, token)
}

// CallerTokenFromContext extracts the signed caller identity token attached to ctx, or "".
func CallerTokenFromContext(ctx context.Context) string {
	return execrt.CallerTokenFromContext(ctx)
}

// WithCallerHMACKey attaches an explicit HMAC verification key to ctx for review/handoff gates.
func WithCallerHMACKey(ctx context.Context, key []byte) context.Context {
	return execrt.WithCallerHMACKey(ctx, key)
}

// ResolveCallerHMACKey returns the 32-byte HMAC signing key for dataDir (persisting
// `<dataDir>/.caller-hmac-key` with 0600 permissions) or a process-wide ephemeral key when dataDir is empty.
func ResolveCallerHMACKey(dataDir string) ([]byte, error) {
	return execrt.ResolveCallerHMACKey(dataDir)
}

// NewCallerTokenMinter returns a signer function bound to dataDir's HMAC key for child executor injection.
func NewCallerTokenMinter(dataDir string) func(agentName, taskID string) (string, error) {
	return execrt.NewCallerTokenMinter(dataDir)
}

// MintCallerToken creates a short-lived HMAC-SHA256 signed caller identity token for (agentName, taskID).
func MintCallerToken(key []byte, agentName, taskID string, ttl time.Duration) (string, error) {
	return execrt.MintCallerToken(key, agentName, taskID, ttl)
}

// VerifyCallerToken validates an HMAC-SHA256 signed caller identity token against key and now.
func VerifyCallerToken(key []byte, token string, now time.Time) (CallerTokenClaims, error) {
	return execrt.VerifyCallerToken(key, token, now)
}

// EnsureDispatchTask guarantees a persisted store.Task binding for an agent dispatch
// regardless of whether isolated worktrees are enabled (Solo or Team mode).
func EnsureDispatchTask(
	ctx context.Context,
	tasks store.TaskStore,
	agentName, title, channel, reqID string,
	meta map[string]string,
) (store.Task, error) {
	return execrt.EnsureDispatchTask(ctx, tasks, agentName, title, channel, reqID, meta)
}

// NewTaskHandoffToolProvider constructs a concurrency-safe TaskHandoffToolProvider.
func NewTaskHandoffToolProvider(tasks store.TaskStore, audits store.AuditStore, maxHops int) *TaskHandoffToolProvider {
	return execrt.NewTaskHandoffToolProvider(tasks, audits, maxHops)
}

// RecordReviewVerdictWithOutbox persists a three-state review verdict through the Outbox EffectRunner.
// Recording APPROVE, REQUEST_CHANGES, or BLOCKED is treated as an effective business terminal state
// (Outbox succeeded with VerdictRecorded=true), while deterministic validation/self-review rejections
// finalize as Outbox dropped — never Outbox unknown.
func RecordReviewVerdictWithOutbox(
	ctx context.Context,
	outbox *EffectRunner,
	tasks store.TaskStore,
	idempotencyKey string,
	req store.TaskHandoffRequest,
) (ReviewVerdictOutcome, EffectOutcome, error) {
	return execrt.RecordReviewVerdictWithOutbox(ctx, outbox, tasks, idempotencyKey, req)
}

// VerifyTaskReviewGate verifies that task has an explicit APPROVE verdict recorded by an agent
// distinct from coder_agent at the exact currentHeadSHA before allowing push, PR creation, or merge.
// All rejections wrap errcode.ErrEffectRejected inside errcode.ErrGateBlocked so Outbox callers never mark effects unknown.
func VerifyTaskReviewGate(task store.Task, currentHeadSHA string) error {
	return execrt.VerifyTaskReviewGate(task, currentHeadSHA)
}

// ClassifyReviewRiskTier grades changed file paths into `low`, `high`, or `xhigh` review risk tiers.
func ClassifyReviewRiskTier(paths []string) ReviewRiskAssessment {
	return execrt.ClassifyReviewRiskTier(paths)
}

// InspectBareGitDiffReview runs zero-checkout `git log`, `git diff --name-only`, and `git show <base>..<sha>`
// against repoPath (bare or normal repository) without checking out any branch or mutating working-tree files.
func InspectBareGitDiffReview(ctx context.Context, repoPath, baseRef, headRef string, maxPatchBytes int) (BareGitDiffReview, error) {
	return execrt.InspectBareGitDiffReview(ctx, repoPath, baseRef, headRef, maxPatchBytes)
}
