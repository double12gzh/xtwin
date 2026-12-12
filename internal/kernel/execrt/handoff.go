package execrt

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// ToolNameTaskHandoff is the qualified built-in tool name for guarded multi-agent task handoff.
	ToolNameTaskHandoff = "task__handoff"
	toolActionHandoff   = "handoff"

	handoffRoleImplement = "implement"
	handoffRoleReview    = "review"

	// ExecStatusComplete marks a completed task handoff or review verdict execution.
	ExecStatusComplete = "complete"
	// ExecStatusRejected marks a rejected task handoff or review verdict execution.
	ExecStatusRejected = "rejected"

	defaultWakeupTimeout = 5 * time.Minute
)

// EnsureDispatchTask guarantees a persisted store.Task binding for an agent dispatch
// regardless of whether isolated worktrees are enabled (Solo or Team mode).
func EnsureDispatchTask(
	ctx context.Context,
	tasks store.TaskStore,
	agentName, title, channel, reqID string,
	meta map[string]string,
) (store.Task, error) {
	if store.IsNil(tasks) {
		return store.Task{}, errcode.ErrConfigInvalid.WithMsg("task store is not configured")
	}
	existingID := ""
	if meta != nil {
		existingID = strings.TrimSpace(meta[sdk.MetaKeyTaskID])
	}
	if existingID != "" {
		task, err := tasks.GetTask(ctx, existingID)
		if err == nil {
			return task, nil
		}
		if !errcode.ErrTaskNotFound.Is(err) {
			return store.Task{}, err
		}
	}
	taskTitle := guard.TruncateRunes(guard.NonEmpty(strings.TrimSpace(title), "Agent dispatch: "+guard.NonEmpty(strings.TrimSpace(agentName), "default")), 96)
	created, err := tasks.CreateTask(
		ctx,
		taskTitle,
		guard.NonEmpty(strings.TrimSpace(agentName), "default"),
		store.TaskStatusInProgress,
		guard.NonEmpty(strings.TrimSpace(channel), "cli"),
		"",
		strings.TrimSpace(reqID),
	)
	if err != nil {
		return store.Task{}, err
	}
	if meta != nil {
		meta[sdk.MetaKeyTaskID] = created.ID
	}
	return created, nil
}

// HandoffDispatchReceipt captures the persistent dispatch record produced by local `task__handoff`.
type HandoffDispatchReceipt struct {
	ReceiptID  string `json:"receipt_id"`
	TaskID     string `json:"task_id"`
	FromAgent  string `json:"from_agent"`
	ToAgent    string `json:"to_agent"`
	Role       string `json:"role"`
	CommitSHA  string `json:"commit_sha,omitempty"`
	Verdict    string `json:"verdict,omitempty"`
	HopCount   int    `json:"hop_count"`
	Summary    string `json:"summary"`
	Channel    string `json:"channel,omitempty"`
	RequestID  string `json:"request_id,omitempty"`
	CreatedAt  string `json:"created_at"`
	WakeupMode string `json:"wakeup_mode"`
}

// HandoffWakeupFunc asynchronously wakes the downstream `to_agent` after local `task__handoff`.
type HandoffWakeupFunc func(ctx context.Context, receipt HandoffDispatchReceipt) error

// TaskHandoffToolProvider exposes `task__handoff(task_id, to_agent, summary, commit_sha, role, verdict)`.
type TaskHandoffToolProvider struct {
	tasks              store.TaskStore
	audits             store.AuditStore
	effects            store.EffectStore
	schedules          store.ScheduledActionStore
	maxHops            int
	mu                 sync.RWMutex
	dataDir            string
	hmacKey            []byte
	requireCallerToken bool
	wakeup             HandoffWakeupFunc
	wg                 sync.WaitGroup
}

// NewTaskHandoffToolProvider constructs a concurrency-safe TaskHandoffToolProvider.
func NewTaskHandoffToolProvider(tasks store.TaskStore, audits store.AuditStore, maxHops int) *TaskHandoffToolProvider {
	if store.IsNil(tasks) {
		return nil
	}
	if maxHops <= 0 {
		maxHops = 8
	}
	p := &TaskHandoffToolProvider{
		tasks:   tasks,
		audits:  audits,
		maxHops: maxHops,
	}
	if es, ok := tasks.(store.EffectStore); ok && !store.IsNil(es) {
		p.effects = es
	}
	if ss, ok := tasks.(store.ScheduledActionStore); ok && !store.IsNil(ss) {
		p.schedules = ss
	}
	return p
}

// SetDataDir sets the workspace data directory used to load `<dataDir>/.caller-hmac-key`.
func (p *TaskHandoffToolProvider) SetDataDir(dataDir string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.dataDir = strings.TrimSpace(dataDir)
	p.mu.Unlock()
}

// SetHMACKey overrides the HMAC verification key (primarily for testing).
func (p *TaskHandoffToolProvider) SetHMACKey(key []byte) {
	if p == nil {
		return
	}
	p.mu.Lock()
	if len(key) > 0 {
		p.hmacKey = append([]byte(nil), key...)
	} else {
		p.hmacKey = nil
	}
	p.mu.Unlock()
}

// SetRequireCallerToken configures whether `task__handoff` rejects calls lacking a signed caller token.
func (p *TaskHandoffToolProvider) SetRequireCallerToken(required bool) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.requireCallerToken = required
	p.mu.Unlock()
}

// SetWakeupFunc configures the asynchronous downstream `to_agent` wakeup handler.
func (p *TaskHandoffToolProvider) SetWakeupFunc(fn HandoffWakeupFunc) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.wakeup = fn
	p.mu.Unlock()
}

// WaitWakeups blocks until all in-flight asynchronous wakeup goroutines finish.
func (p *TaskHandoffToolProvider) WaitWakeups() {
	if p == nil {
		return
	}
	p.wg.Wait()
}

// ListTools returns the `task__handoff` tool definition.
func (p *TaskHandoffToolProvider) ListTools(_ context.Context) ([]sdk.ToolDefinition, error) {
	if p == nil || p.tasks == nil {
		return nil, nil
	}
	return []sdk.ToolDefinition{
		{
			Server:        guard.ToolServerTask,
			Name:          toolActionHandoff,
			QualifiedName: ToolNameTaskHandoff,
			Description:   "Hand off a task to another agent with loop-bounded hop_count, distinct-reviewer commit SHA, three-state verdict tracking, persistent dispatch receipt, and async downstream wakeup.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task_id": map[string]any{
						"type":        "string",
						"description": "Target task identifier (e.g. T-001).",
					},
					"to_agent": map[string]any{
						"type":        "string",
						"description": "Destination agent name receiving the handoff.",
					},
					"summary": map[string]any{
						"type":        "string",
						"description": "Concise handoff summary describing changes or review findings.",
					},
					"commit_sha": map[string]any{
						"type":        "string",
						"description": "Git commit SHA implemented or reviewed in this handoff.",
					},
					"role": map[string]any{
						"type":        "string",
						"enum":        []string{handoffRoleImplement, handoffRoleReview},
						"description": "Handoff stage role: 'implement' or 'review'.",
					},
					"verdict": map[string]any{
						"type":        "string",
						"enum":        []string{store.ReviewVerdictApprove, store.ReviewVerdictRequestChanges, store.ReviewVerdictBlocked},
						"description": "Three-state review verdict when role='review': 'APPROVE', 'REQUEST_CHANGES', or 'BLOCKED' (defaults to 'APPROVE').",
					},
					"caller_agent": map[string]any{
						"type":        "string",
						"description": "Optional asserted caller agent name (must match signed caller_token).",
					},
					"caller_token": map[string]any{
						"type":        "string",
						"description": "Optional HMAC-signed caller identity token from XTWIN_CALLER_TOKEN.",
					},
				},
				"required": []string{"task_id", "to_agent", "summary", "role"},
			},
		},
	}, nil
}

type taskHandoffArgs struct {
	TaskID      string `json:"task_id"`
	ToAgent     string `json:"to_agent"`
	Summary     string `json:"summary"`
	CommitSHA   string `json:"commit_sha"`
	Role        string `json:"role"`
	Verdict     string `json:"verdict"`
	CallerAgent string `json:"caller_agent"`
	CallerToken string `json:"caller_token"`
}

// TaskHandoffOutput is the JSON payload returned by the task__handoff built-in tool.
type TaskHandoffOutput struct {
	TaskID          string `json:"task_id"`
	FromAgent       string `json:"from_agent"`
	ToAgent         string `json:"to_agent"`
	Role            string `json:"role"`
	HopCount        int    `json:"hop_count"`
	MaxHops         int    `json:"max_hops"`
	CoderAgent      string `json:"coder_agent,omitempty"`
	ReviewedBy      string `json:"reviewed_by,omitempty"`
	ReviewSHA       string `json:"review_sha,omitempty"`
	Verdict         string `json:"verdict,omitempty"`
	ReviewRecorded  bool   `json:"review_recorded"`
	VerdictRecorded bool   `json:"verdict_recorded"`
	Approved        bool   `json:"approved"`
	ExecutionStatus string `json:"execution_status,omitempty"`
	ReceiptID       string `json:"receipt_id,omitempty"`
	WakeupMode      string `json:"wakeup_mode,omitempty"`
	WakeupActionID  string `json:"wakeup_action_id,omitempty"`
	Summary         string `json:"summary"`
}

func (p *TaskHandoffToolProvider) resolveHMACKey(ctx context.Context) ([]byte, error) {
	if ctxKey := callerHMACKeyFromContext(ctx); len(ctxKey) > 0 {
		return ctxKey, nil
	}
	p.mu.RLock()
	key := append([]byte(nil), p.hmacKey...)
	dataDir := p.dataDir
	p.mu.RUnlock()
	if len(key) > 0 {
		return key, nil
	}
	return ResolveCallerHMACKey(dataDir)
}

func (p *TaskHandoffToolProvider) verifyCallerIdentity(ctx context.Context, taskID, claimedAgent, explicitToken, fallbackAgent string) (string, error) {
	p.mu.RLock()
	requireToken := p.requireCallerToken
	p.mu.RUnlock()

	token := guard.NonEmpty(strings.TrimSpace(explicitToken), CallerTokenFromContext(ctx))
	claimed := strings.TrimSpace(claimedAgent)
	ctxAgent := sdk.AgentNameFromContext(ctx)

	if claimed != "" && token == "" {
		return "", errcode.ErrUnauthorized.WithMsg("caller_agent spoofing rejected: signed caller_token is required when caller_agent is specified")
	}
	if requireToken && token == "" {
		return "", errcode.ErrUnauthorized.WithMsg("task__handoff requires a valid signed caller_token")
	}
	if token != "" {
		key, keyErr := p.resolveHMACKey(ctx)
		if keyErr != nil {
			return "", keyErr
		}
		claims, vErr := VerifyCallerToken(key, token, time.Now().UTC())
		if vErr != nil {
			return "", vErr
		}
		if claims.TaskID != "" && claims.TaskID != taskID {
			return "", errcode.ErrUnauthorized.WithMsg(fmt.Sprintf("caller_token task_id %q does not match %q", claims.TaskID, taskID))
		}
		if claimed != "" && claimed != claims.AgentName {
			return "", errcode.ErrUnauthorized.WithMsg(fmt.Sprintf("caller_agent %q does not match signed caller_token identity %q", claimed, claims.AgentName))
		}
		if ctxAgent != "" && ctxAgent != claims.AgentName {
			return "", errcode.ErrUnauthorized.WithMsg(fmt.Sprintf("context agent %q does not match signed caller_token identity %q", ctxAgent, claims.AgentName))
		}
		return claims.AgentName, nil
	}

	return guard.NonEmpty(ctxAgent, fallbackAgent), nil
}

// CallTool executes `task__handoff`, atomically enforcing max_handoff_hops, distinct-agent review,
// three-state review verdict invariants, persistent dispatch receipt recording, and async downstream wakeup.
func (p *TaskHandoffToolProvider) CallTool(ctx context.Context, qualifiedName, argsJSON string) (sdk.ToolCallResult, error) {
	if p == nil || p.tasks == nil {
		return sdk.ToolCallResult{}, errcode.ErrConfigInvalid.WithMsg("task store is not configured for task__handoff")
	}
	if qualifiedName != ToolNameTaskHandoff {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown task handoff tool %q", qualifiedName))
	}

	var args taskHandoffArgs
	if err := json.Unmarshal([]byte(strings.TrimSpace(argsJSON)), &args); err != nil {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg("invalid JSON arguments for task__handoff").Wrap(err)
	}
	taskID := strings.TrimSpace(args.TaskID)
	toAgent := strings.TrimSpace(args.ToAgent)
	summary := strings.TrimSpace(args.Summary)
	role := strings.ToLower(strings.TrimSpace(args.Role))
	commitSHA := strings.TrimSpace(args.CommitSHA)

	if taskID == "" || toAgent == "" || summary == "" {
		return sdk.ToolCallResult{}, errcode.ErrParamMissing.WithMsg("task_id, to_agent, and summary are required")
	}
	if role != handoffRoleImplement && role != handoffRoleReview {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg("role must be 'implement' or 'review'")
	}

	verdict := ""
	if role == handoffRoleReview {
		if strings.TrimSpace(args.Verdict) != "" {
			var vErr error
			verdict, vErr = store.NormalizeReviewVerdict(args.Verdict)
			if vErr != nil {
				return sdk.ToolCallResult{}, vErr
			}
		} else {
			verdict = store.ReviewVerdictApprove
		}
	}

	before, err := p.tasks.GetTask(ctx, taskID)
	if err != nil {
		return sdk.ToolCallResult{}, err
	}
	currentAgent, authErr := p.verifyCallerIdentity(ctx, taskID, args.CallerAgent, args.CallerToken, before.AgentName)
	if authErr != nil {
		if !store.IsNil(p.audits) {
			_ = p.audits.RecordAudit(ctx, store.AuditEntry{
				RequestID: logger.RequestIDFromContext(ctx),
				Actor:     guard.NonEmpty(guard.NonEmpty(strings.TrimSpace(args.CallerAgent), sdk.AgentNameFromContext(ctx)), "agent"),
				Action:    "task.handoff",
				Target:    taskID,
				Status:    "unauthorized",
				Summary:   logger.RedactSecrets(authErr.Error()),
			})
		}
		return sdk.ToolCallResult{}, authErr
	}

	updated, err := p.tasks.HandoffTask(ctx, store.TaskHandoffRequest{
		TaskID:     taskID,
		ActorAgent: currentAgent,
		ToAgent:    toAgent,
		Role:       role,
		CommitSHA:  commitSHA,
		Verdict:    verdict,
		Summary:    summary,
		MaxHops:    p.maxHops,
	})
	if err != nil {
		if !store.IsNil(p.audits) {
			_ = p.audits.RecordAudit(ctx, store.AuditEntry{
				RequestID: logger.RequestIDFromContext(ctx),
				Actor:     guard.NonEmpty(currentAgent, "agent"),
				Action:    "task.handoff",
				Target:    taskID,
				Status:    "blocked",
				Summary:   logger.RedactSecrets(err.Error()),
			})
		}
		return sdk.ToolCallResult{}, err
	}

	reviewRecorded := role == handoffRoleReview &&
		updated.ReviewedBy != "" &&
		updated.ReviewSHA != "" &&
		updated.ReviewVerdict != "" &&
		updated.ReviewedBy == currentAgent &&
		updated.ReviewedBy != updated.CoderAgent
	outVerdict := ""
	approved := false
	execStatus := ExecStatusComplete
	if role == handoffRoleReview {
		if reviewRecorded {
			outVerdict = updated.ReviewVerdict
			approved = updated.ReviewVerdict == store.ReviewVerdictApprove
		} else {
			execStatus = ExecStatusRejected
		}
	}

	receipt, receiptID, wakeupActionID := p.recordReceiptAndWakeup(ctx, updated, currentAgent, toAgent, role, commitSHA, outVerdict, summary)

	if !store.IsNil(p.audits) {
		_ = p.audits.RecordAudit(ctx, store.AuditEntry{
			RequestID: logger.RequestIDFromContext(ctx),
			Actor:     guard.NonEmpty(currentAgent, "agent"),
			Action:    "task.handoff",
			Target:    updated.ID,
			Status:    "ok",
			Summary:   logger.RedactSecrets(fmt.Sprintf("role=%s from=%s to=%s hop=%d/%d sha=%s verdict=%s receipt=%s wakeup=%s: %s", role, currentAgent, toAgent, updated.HopCount, p.maxHops, commitSHA, outVerdict, receiptID, receipt.WakeupMode, summary)),
		})
	}

	raw, err := json.Marshal(TaskHandoffOutput{
		TaskID:          updated.ID,
		FromAgent:       currentAgent,
		ToAgent:         updated.AgentName,
		Role:            role,
		HopCount:        updated.HopCount,
		MaxHops:         p.maxHops,
		CoderAgent:      updated.CoderAgent,
		ReviewedBy:      updated.ReviewedBy,
		ReviewSHA:       updated.ReviewSHA,
		Verdict:         outVerdict,
		ReviewRecorded:  reviewRecorded,
		VerdictRecorded: reviewRecorded,
		Approved:        approved,
		ExecutionStatus: execStatus,
		ReceiptID:       receiptID,
		WakeupMode:      receipt.WakeupMode,
		WakeupActionID:  wakeupActionID,
		Summary:         summary,
	})
	if err != nil {
		return sdk.ToolCallResult{}, errcode.ErrInternal.Wrap(err)
	}
	return sdk.ToolCallResult{Content: string(raw)}, nil
}

func (p *TaskHandoffToolProvider) recordReceiptAndWakeup(
	ctx context.Context,
	updated store.Task,
	fromAgent, toAgent, role, commitSHA, verdict, summary string,
) (HandoffDispatchReceipt, string, string) {
	p.mu.RLock()
	wakeupFn := p.wakeup
	p.mu.RUnlock()

	now := time.Now().UTC()
	wakeupMode := "scheduled"
	if wakeupFn != nil {
		wakeupMode = "async"
	} else if p.schedules == nil {
		wakeupMode = "none"
	}

	receipt := HandoffDispatchReceipt{
		TaskID:     updated.ID,
		FromAgent:  fromAgent,
		ToAgent:    updated.AgentName,
		Role:       role,
		CommitSHA:  commitSHA,
		Verdict:    verdict,
		HopCount:   updated.HopCount,
		Summary:    summary,
		Channel:    updated.Channel,
		RequestID:  logger.RequestIDFromContext(ctx),
		CreatedAt:  now.Format(time.RFC3339),
		WakeupMode: wakeupMode,
	}

	receiptID := fmt.Sprintf("HO-%s-%d", updated.ID, updated.HopCount)
	receipt.ReceiptID = receiptID
	receiptBytes, _ := json.Marshal(receipt)

	if p.effects != nil {
		idemKey := fmt.Sprintf("handoff:%s:hop:%d:%s", updated.ID, updated.HopCount, toAgent)
		if eff, _, resErr := p.effects.ReserveEffect(ctx, "task.handoff_dispatch", idemKey, string(receiptBytes), 1, false); resErr == nil {
			receiptID = eff.ID
			receipt.ReceiptID = receiptID
			receiptBytes, _ = json.Marshal(receipt)
			_, _ = p.effects.FinalizeEffect(ctx, eff.ID, store.EffectStatusSucceeded, string(receiptBytes))
		}
	}

	var wakeupActionID string
	if wakeupFn != nil {
		wakeCtx := context.WithoutCancel(ctx)
		rCopy := receipt
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			runCtx, cancel := context.WithTimeout(wakeCtx, defaultWakeupTimeout)
			defer cancel()
			if wErr := wakeupFn(runCtx, rCopy); wErr != nil {
				logger.Warn(runCtx, "async task handoff wakeup failed",
					zap.String("task_id", updated.ID),
					zap.String("to_agent", updated.AgentName),
					zap.String("error", logger.RedactSecrets(wErr.Error())),
				)
				if !store.IsNil(p.audits) {
					_ = p.audits.RecordAudit(runCtx, store.AuditEntry{
						RequestID: logger.RequestIDFromContext(runCtx),
						Actor:     guard.NonEmpty(fromAgent, "handoff"),
						Action:    "task.handoff_wakeup",
						Target:    updated.ID,
						Status:    "error",
						Summary:   logger.RedactSecrets(wErr.Error()),
					})
				}
			}
		}()
	} else if p.schedules != nil {
		prompt := fmt.Sprintf("Handoff from %s for task %s (role=%s): %s", guard.NonEmpty(fromAgent, "agent"), updated.ID, role, summary)
		if created, sErr := p.schedules.CreateScheduledAction(ctx, store.ScheduledAction{
			Kind:        "task_handoff_wakeup",
			TargetAgent: updated.AgentName,
			Channel:     updated.Channel,
			Prompt:      prompt,
			PayloadJSON: string(receiptBytes),
			RunAt:       now.Format(time.RFC3339),
			CreatedBy:   guard.NonEmpty(fromAgent, "handoff"),
		}); sErr == nil {
			wakeupActionID = created.ID
		}
	}

	return receipt, receiptID, wakeupActionID
}

// Health reports healthy status for the in-process task handoff tool provider.
func (p *TaskHandoffToolProvider) Health(_ context.Context) []sdk.HealthReport {
	return nil
}

// Close waits for active asynchronous handoff wakeups to finish.
func (p *TaskHandoffToolProvider) Close() error {
	p.WaitWakeups()
	return nil
}
