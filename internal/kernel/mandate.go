package kernel

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// MetaKeyPolicyVersion carries the deterministic policy version captured at acceptance time.
	MetaKeyPolicyVersion = "policy_version"
	// MetaKeyTaskDeadlineAt optionally sets an initial RFC3339 deadline on a created task.
	MetaKeyTaskDeadlineAt = "deadline_at"
	// MetaKeyTaskTTL optionally sets a relative duration TTL (e.g. "10m") for a created task's deadline.
	MetaKeyTaskTTL = "task_ttl"
	// MetaKeyApprovalExpiresAt optionally sets an initial RFC3339 expiration deadline on a created approval.
	MetaKeyApprovalExpiresAt = "expires_at"
	// MetaKeyApprovalTTL optionally sets a relative duration TTL (e.g. "10m") for a created approval.
	MetaKeyApprovalTTL = "ttl"

	maxStoredPolicyNotices = 64
)

// PolicyChangeNotice records one non-destructive incremental `policy-changed` notification
// delivered to an active live task or in-flight run without killing active work.
type PolicyChangeNotice struct {
	TaskID                string `json:"task_id"`
	AgentName             string `json:"agent_name"`
	PreviousPolicyVersion string `json:"previous_policy_version,omitempty"`
	CurrentPolicyVersion  string `json:"current_policy_version"`
	Reason                string `json:"reason"`
	Delivery              string `json:"delivery"` // steer | followup | audit
	SentAt                string `json:"sent_at"`
}

// PolicyChangeReport summarizes all live tasks notified during a policy/config reload or update.
type PolicyChangeReport struct {
	CurrentPolicyVersion string               `json:"current_policy_version"`
	AffectedTasks        int                  `json:"affected_tasks"`
	Notices              []PolicyChangeNotice `json:"notices,omitempty"`
}

// MandateRevalidationResult captures the outcome of Engine.RevalidateMandate before resuming an ended task.
type MandateRevalidationResult struct {
	Valid                bool               `json:"valid"`
	TaskID               string             `json:"task_id"`
	ReasonCode           string             `json:"reason_code,omitempty"`
	Reason               string             `json:"reason,omitempty"`
	Basis                guard.MandateBasis `json:"basis"`
	CurrentPolicyVersion string             `json:"current_policy_version"`
	CurrentFingerprint   string             `json:"current_fingerprint,omitempty"`
}

type mandateRuntimeState struct {
	mu       sync.Mutex
	notified map[string]string
	notices  []PolicyChangeNotice
}

func (e *Engine) now() time.Time {
	if e == nil {
		return time.Now().UTC()
	}
	e.clockMu.RLock()
	fn := e.nowFunc
	e.clockMu.RUnlock()
	if fn != nil {
		return fn().UTC()
	}
	return time.Now().UTC()
}

// SetNowFunc overrides the clock source used by Engine for Mandate snapshots, expiry checks,
// and pause/resume deadline shifting (intended for deterministic tests).
func (e *Engine) SetNowFunc(fn func() time.Time) {
	if e == nil {
		return
	}
	e.clockMu.Lock()
	e.nowFunc = fn
	e.clockMu.Unlock()
}

func (e *Engine) currentConfig() *config.Config {
	if e == nil {
		return nil
	}
	if snap := e.snapshot.Load(); snap != nil && snap.cfg != nil {
		return snap.cfg
	}
	if e.router != nil {
		if cfg := e.router.Config(); cfg != nil {
			return cfg
		}
	}
	return e.cfg
}

// CurrentPolicyVersion computes the deterministic workspace policy version from live config and gate state.
func (e *Engine) CurrentPolicyVersion(ctx context.Context) string {
	var gate store.GateState
	if e != nil && e.store != nil {
		if gs, err := e.store.GetGateState(ctx); err == nil {
			gate = gs
		}
	}
	return guard.ComputePolicyVersion(e.currentConfig(), gate)
}

// CaptureMandateBasis builds an immutable MandateBasis snapshot and returns
// (policyVersion, basisJSON, basis).
func (e *Engine) CaptureMandateBasis(
	_ context.Context,
	agentName string,
	gate store.GateState,
	actorID, channel, threadID string,
	meta map[string]string,
) (string, string, guard.MandateBasis) {
	cfg := e.currentConfig()
	readOnly := false
	stopBoundary := ""
	codeFixAuth := false
	if meta != nil {
		readOnly = meta[guard.MetaKeyReadOnly] == guard.MetaFlagTrue || meta[guard.MetaKeyCodeFixDowngraded] == guard.MetaFlagTrue
		stopBoundary = strings.TrimSpace(meta[guard.MetaKeyStopBoundary])
		if strings.EqualFold(strings.TrimSpace(meta[guard.MetaKeyIntent]), guard.IntentCodeFix) && !readOnly {
			codeFixAuth = true
		}
		if strings.TrimSpace(actorID) == "" {
			actorID = strings.TrimSpace(meta[sdk.MetaKeyActorID])
		}
	}
	basis := guard.BuildMandateBasis(cfg, agentName, gate, actorID, channel, threadID, readOnly, stopBoundary, codeFixAuth, e.now())
	return basis.PolicyVersion, guard.MarshalMandateBasis(basis), basis
}

func (e *Engine) attachTaskMandateSnapshot(
	ctx context.Context,
	taskID, agentName string,
	gate store.GateState,
	actorID, channel, threadID string,
	meta map[string]string,
) (store.Task, error) {
	if e == nil || e.store == nil || strings.TrimSpace(taskID) == "" {
		return store.Task{}, nil
	}
	polVer, basisJSON, basis := e.CaptureMandateBasis(ctx, agentName, gate, actorID, channel, threadID, meta)
	if meta != nil {
		if strings.TrimSpace(meta[MetaKeyPolicyVersion]) == "" {
			meta[MetaKeyPolicyVersion] = polVer
		}
		if strings.TrimSpace(meta[guard.MetaKeyMandateFingerprint]) == "" && basis.Fingerprint != "" {
			meta[guard.MetaKeyMandateFingerprint] = basis.Fingerprint
		}
	}
	patch := store.TaskPatch{
		PolicyVersion:    polVer,
		MandateBasisJSON: basisJSON,
	}
	if dl := resolveDeadlineTimestamp(e.now(), meta, MetaKeyTaskDeadlineAt, MetaKeyTaskTTL); dl != "" {
		patch.DeadlineAt = &dl
	}
	return e.store.UpdateTask(ctx, taskID, patch)
}

func resolveDeadlineTimestamp(now time.Time, meta map[string]string, absKey, ttlKey string) string {
	if len(meta) == 0 {
		return ""
	}
	if rawAbs := strings.TrimSpace(meta[absKey]); rawAbs != "" {
		if parsed, err := store.ParseTimestampFlexible(rawAbs); err == nil {
			return store.FormatTimestampFlexible(parsed)
		}
	}
	if rawTTL := strings.TrimSpace(meta[ttlKey]); rawTTL != "" {
		if d, err := time.ParseDuration(rawTTL); err == nil && d > 0 {
			return store.FormatTimestampFlexible(now.UTC().Add(d))
		}
	}
	return ""
}

// ReloadPolicy atomically reloads workspace policy/routing config and sends non-destructive
// incremental `policy-changed` notices to affected live tasks without killing active runs.
func (e *Engine) ReloadPolicy(ctx context.Context, newCfg *config.Config, reason string) (PolicyChangeReport, error) {
	if e == nil {
		return PolicyChangeReport{}, nil
	}
	if newCfg != nil {
		e.reloadMu.Lock()
		var decl intake.DeclarativeProvider
		plugins := e.currentPlugins()
		if dp, ok := plugins.(intake.DeclarativeProvider); ok {
			decl = dp
		}
		if e.router != nil {
			if err := e.router.Reload(newCfg, decl); err != nil {
				e.reloadMu.Unlock()
				return PolicyChangeReport{}, err
			}
		}
		cur := e.currentSnapshot()
		e.snapshot.Store(&engineSnapshot{
			cfg:        newCfg,
			plugins:    cur.plugins,
			admission:  cur.admission,
			vision:     cur.vision,
			agentSouls: cur.agentSouls,
		})
		e.updatePolicyConfigs(newCfg)
		e.reloadMu.Unlock()
	}
	return e.NotifyPolicyChanged(ctx, guard.NonEmpty(strings.TrimSpace(reason), "config_reload")), nil
}

// NotifyPolicyChanged inspects active live tasks and in-flight runs whose policy_version differs
// from the current live policy version, sending non-destructive incremental `policy-changed` notices.
func (e *Engine) NotifyPolicyChanged(ctx context.Context, reason string) PolicyChangeReport {
	if e == nil {
		return PolicyChangeReport{}
	}
	var gate store.GateState
	if e.store != nil {
		if gs, err := e.store.GetGateState(ctx); err == nil {
			gate = gs
		}
	}
	cfg := e.currentConfig()
	currVer := guard.ComputePolicyVersion(cfg, gate)
	effReason := guard.NonEmpty(strings.TrimSpace(reason), "policy_updated")
	report := PolicyChangeReport{
		CurrentPolicyVersion: currVer,
	}

	activeRuns := e.allActiveRuns()
	runByTaskID := make(map[string]*activeRunEntry, len(activeRuns))
	for _, run := range activeRuns {
		if run != nil && strings.TrimSpace(run.taskID) != "" {
			runByTaskID[strings.TrimSpace(run.taskID)] = run
		}
	}

	handledTargets := make(map[string]struct{})
	if e.store != nil {
		if tasks, err := e.store.ListTasks(ctx, 200); err == nil {
			for _, t := range tasks {
				if store.IsTerminalTaskStatus(t.Status) {
					continue
				}
				if t.PolicyVersion != "" && t.PolicyVersion == currVer {
					continue
				}
				handledTargets[t.ID] = struct{}{}
				if !e.claimPolicyNoticeVersion(t.ID, currVer) {
					continue
				}
				notice := e.deliverIncrementalPolicyNotice(ctx, t.ID, t.AgentName, t.ExternalID, t.Channel, t.PolicyVersion, currVer, effReason, gate, runByTaskID[t.ID])
				report.AffectedTasks++
				report.Notices = append(report.Notices, notice)
			}
		}
	}

	for _, run := range activeRuns {
		if run == nil {
			continue
		}
		targetID := strings.TrimSpace(run.taskID)
		if targetID != "" {
			if _, seen := handledTargets[targetID]; seen {
				continue
			}
		} else {
			targetID = guard.NonEmpty(strings.TrimSpace(run.sessionKey), fmt.Sprintf("run:%d", run.id))
		}
		if run.policyVersion != "" && run.policyVersion == currVer {
			continue
		}
		if !e.claimPolicyNoticeVersion(targetID, currVer) {
			continue
		}
		notice := e.deliverIncrementalPolicyNotice(ctx, targetID, run.agentName, "", run.channel, run.policyVersion, currVer, effReason, gate, run)
		report.AffectedTasks++
		report.Notices = append(report.Notices, notice)
	}

	if len(report.Notices) > 0 {
		e.mandateState.mu.Lock()
		e.mandateState.notices = append(e.mandateState.notices, report.Notices...)
		if len(e.mandateState.notices) > maxStoredPolicyNotices {
			e.mandateState.notices = append([]PolicyChangeNotice(nil), e.mandateState.notices[len(e.mandateState.notices)-maxStoredPolicyNotices:]...)
		}
		e.mandateState.mu.Unlock()
	}
	return report
}

// PolicyChangeNotices returns a snapshot of incremental `policy-changed` notices recorded by Engine.
func (e *Engine) PolicyChangeNotices() []PolicyChangeNotice {
	if e == nil {
		return nil
	}
	e.mandateState.mu.Lock()
	defer e.mandateState.mu.Unlock()
	out := make([]PolicyChangeNotice, len(e.mandateState.notices))
	copy(out, e.mandateState.notices)
	return out
}

func (e *Engine) claimPolicyNoticeVersion(targetID, policyVersion string) bool {
	if e == nil || strings.TrimSpace(targetID) == "" || strings.TrimSpace(policyVersion) == "" {
		return false
	}
	e.mandateState.mu.Lock()
	defer e.mandateState.mu.Unlock()
	if e.mandateState.notified == nil {
		e.mandateState.notified = make(map[string]string)
	}
	if e.mandateState.notified[targetID] == policyVersion {
		return false
	}
	e.mandateState.notified[targetID] = policyVersion
	return true
}

func (e *Engine) deliverIncrementalPolicyNotice(
	ctx context.Context,
	taskID, agentName, externalID, channel, prevVer, currVer, reason string,
	gate store.GateState,
	run *activeRunEntry,
) PolicyChangeNotice {
	noticeText := fmt.Sprintf(
		"[policy-changed] Workspace policy updated (prev=%s current=%s reason=%s gate=%s radar=%s). Continue active work without restarting while adhering to updated boundaries.",
		guard.NonEmpty(prevVer, "-"),
		currVer,
		reason,
		guard.NonEmpty(gate.Mode, config.GateAuto),
		guard.NonEmpty(gate.RadarMode, store.RadarModeDMDraft),
	)
	delivery := "audit"

	if run != nil && run.steerable != nil && run.caps.SupportsSteer && run.sessionKey != "" {
		renderMode := ""
		if cfg := e.currentConfig(); cfg != nil {
			renderMode = cfg.Executor.RenderMode
		}
		payload := guard.PromptPayload{
			SourceLabel:      "policy_control",
			UntrustedContent: noticeText,
			Instruction:      fmt.Sprintf("Non-destructive [policy-changed] update for task %s.", taskID),
			Meta: map[string]string{
				"notice_type":             "policy-changed",
				sdk.MetaKeyTaskID:         taskID,
				"previous_policy_version": prevVer,
				"current_policy_version":  currVer,
				"policy_change_reason":    reason,
			},
		}
		if err := run.steerable.Steer(ctx, run.sessionKey, payload.Render(renderMode)); err != nil {
			logger.Warn(ctx, "failed delivering incremental policy-changed steer notice",
				zap.String("task_id", taskID),
				zap.String("session_key", run.sessionKey),
				zap.String("error", logger.RedactSecrets(err.Error())),
			)
		} else {
			delivery = "steer"
		}
	} else if strings.TrimSpace(externalID) != "" {
		if _, err := e.AppendTaskFollowup(ctx, FollowupTaskInput{
			TaskID:     taskID,
			ExternalID: externalID,
			AgentName:  agentName,
			Channel:    channel,
			ActorID:    "system",
			Content:    noticeText,
			Wake:       false,
			Metadata: map[string]string{
				"notice_type":             "policy-changed",
				"previous_policy_version": prevVer,
				"current_policy_version":  currVer,
				"policy_change_reason":    reason,
			},
		}); err == nil {
			delivery = "followup"
		}
	}

	e.recordAudit(ctx, "system", "mandate.policy_changed", taskID, "notified",
		fmt.Sprintf("prev=%s current=%s delivery=%s reason=%s", guard.NonEmpty(prevVer, "-"), currVer, delivery, reason), 0)

	return PolicyChangeNotice{
		TaskID:                taskID,
		AgentName:             agentName,
		PreviousPolicyVersion: prevVer,
		CurrentPolicyVersion:  currVer,
		Reason:                reason,
		Delivery:              delivery,
		SentAt:                store.FormatTimestampFlexible(e.now()),
	}
}

// RevalidateMandate verifies that an ended task's immutable MandateBasis authorization snapshot
// remains valid under live config and gate policy before allowing silent subscription resume.
func (e *Engine) RevalidateMandate(ctx context.Context, task store.Task, ev sdk.Event) MandateRevalidationResult {
	cfg := e.currentConfig()
	var gate store.GateState
	if e != nil && e.store != nil {
		if gs, err := e.store.GetGateState(ctx); err == nil {
			gate = gs
		}
	}
	currVer := guard.ComputePolicyVersion(cfg, gate)

	basis, ok := guard.ParseMandateBasis(task.MandateBasisJSON)
	if !ok {
		basis = e.fallbackMandateBasisForTask(ctx, task)
	}
	if strings.TrimSpace(basis.AgentName) == "" {
		basis.AgentName = strings.TrimSpace(task.AgentName)
	}
	if strings.TrimSpace(basis.PolicyVersion) == "" {
		basis.PolicyVersion = strings.TrimSpace(task.PolicyVersion)
	}

	res, err := guard.RevalidateMandateBasis(cfg, gate, basis, ev)
	return MandateRevalidationResult{
		Valid:                err == nil && res.OK,
		TaskID:               task.ID,
		ReasonCode:           res.ReasonCode,
		Reason:               res.Reason,
		Basis:                basis,
		CurrentPolicyVersion: currVer,
		CurrentFingerprint:   res.CurrentFingerprint,
	}
}

func (e *Engine) fallbackMandateBasisForTask(ctx context.Context, task store.Task) guard.MandateBasis {
	basis := guard.MandateBasis{
		PolicyVersion: strings.TrimSpace(task.PolicyVersion),
		AgentName:     strings.TrimSpace(task.AgentName),
		Channel:       strings.TrimSpace(task.Channel),
	}
	if e == nil {
		return basis
	}
	if ac, ok := e.loadAsyncDispatchContext(ctx, task.ID); ok {
		basis.ActorID = strings.TrimSpace(ac.ActorID)
		basis.Channel = guard.NonEmpty(strings.TrimSpace(ac.Channel), basis.Channel)
		basis.ThreadID = strings.TrimSpace(guard.NonEmpty(ac.ThreadID, ac.SourceChatID))
		if ac.Metadata != nil {
			basis.Fingerprint = strings.TrimSpace(ac.Metadata[guard.MetaKeyMandateFingerprint])
			basis.ReadOnly = ac.Metadata[guard.MetaKeyReadOnly] == guard.MetaFlagTrue || ac.Metadata[guard.MetaKeyCodeFixDowngraded] == guard.MetaFlagTrue
			basis.StopBoundary = strings.TrimSpace(ac.Metadata[guard.MetaKeyStopBoundary])
			basis.CodeFixAuthorized = strings.EqualFold(strings.TrimSpace(ac.Metadata[guard.MetaKeyIntent]), guard.IntentCodeFix) && !basis.ReadOnly
		}
	}
	return basis
}

func (e *Engine) setWorkspacePaused(ctx context.Context, paused bool, actor string) (store.GateState, error) {
	if e == nil || e.store == nil {
		return store.GateState{}, nil
	}
	if pls, ok := e.store.(store.PauseLifecycleStore); ok {
		return pls.SetPausedAt(ctx, paused, actor, e.now())
	}
	return e.store.SetPaused(ctx, paused, actor)
}
