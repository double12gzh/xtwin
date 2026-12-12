package scheduler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/doctor"
	"github.com/double12gzh/xtwin/internal/gitutil"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	defaultScheduledActionsInterval = 15 * time.Second
	defaultPostCheckProbeTimeout    = 30 * time.Second
	maxPostCheckProbeOutputRunes    = 512

	// HookStagePostCheck is the hook lifecycle stage evaluated for delayed scheduled action post-checks.
	HookStagePostCheck sdk.HookStage = "post_check"

	statusError = "error"
)

// ScheduledActionsStore defines the persistence contract required by ScheduledActionsJob.
type ScheduledActionsStore interface {
	store.ScheduledActionStore
	store.AuditStore
}

// PostCheckFunc evaluates a delayed read-only verification check after a scheduled action executes.
type PostCheckFunc func(ctx context.Context, act store.ScheduledAction) (summary string, passed bool, err error)

// HookEvaluator evaluates registered L2/L3 hooks for a lifecycle stage.
type HookEvaluator interface {
	EvaluateHooks(ctx context.Context, stage sdk.HookStage, payload sdk.HookPayload) (sdk.HookDecision, error)
}

type hookInventory interface {
	List() []pluginhost.PluginInfo
}

// ScheduledActionsJob claims due one-shot scheduled_actions, dispatches them at-most-once,
// expires overdue actions deterministically, and runs delayed post_check verifications
// flipping bound channel cards to FINISH or ERROR.
type ScheduledActionsJob struct {
	cfg          *config.Config
	store        ScheduledActionsStore
	channels     map[string]sdk.Channel
	sink         TrackerEventSink
	interval     time.Duration
	nowFunc      func() time.Time
	postChecker  PostCheckFunc
	hooksMu      sync.Mutex
	hooks        HookEvaluator
	hooksLoaded  bool
	probeMu      sync.RWMutex
	probeCmd     []string
	probeCmds    map[string][]string
	probeTimeout time.Duration
}

// NewScheduledActionsJob constructs the one-shot scheduled actions & post-check background job.
func NewScheduledActionsJob(cfg *config.Config, st ScheduledActionsStore, channels []sdk.Channel, sink TrackerEventSink) *ScheduledActionsJob {
	if store.IsNil(st) {
		st = nil
	}
	chMap := make(map[string]sdk.Channel, len(channels))
	for _, ch := range channels {
		if ch != nil {
			chMap[strings.ToLower(strings.TrimSpace(ch.Name()))] = ch
		}
	}
	return &ScheduledActionsJob{
		cfg:          cfg,
		store:        st,
		channels:     chMap,
		sink:         sink,
		interval:     defaultScheduledActionsInterval,
		nowFunc:      func() time.Time { return time.Now().UTC() },
		probeTimeout: defaultPostCheckProbeTimeout,
	}
}

// SetPostCheckFunc binds an explicit Go callback for delayed post-check evaluation.
func (j *ScheduledActionsJob) SetPostCheckFunc(fn PostCheckFunc) {
	if j == nil {
		return
	}
	j.postChecker = fn
}

// SetHookEvaluator binds an L2/L3 hook evaluator for post-check evaluation.
func (j *ScheduledActionsJob) SetHookEvaluator(h HookEvaluator) {
	if j == nil {
		return
	}
	j.hooksMu.Lock()
	j.hooks = h
	j.hooksLoaded = true
	j.hooksMu.Unlock()
}

// SetPostCheckCommand binds a default workspace-configured read-only CLI probe command for post-check evaluation.
func (j *ScheduledActionsJob) SetPostCheckCommand(cmd []string, timeout time.Duration) {
	if j == nil {
		return
	}
	j.probeMu.Lock()
	j.probeCmd = cloneCmdSlice(cmd)
	if timeout > 0 {
		j.probeTimeout = timeout
	}
	j.probeMu.Unlock()
}

// SetPostCheckCommands binds named workspace-configured read-only CLI probe commands keyed by probe name or action kind.
func (j *ScheduledActionsJob) SetPostCheckCommands(cmds map[string][]string, timeout time.Duration) {
	if j == nil {
		return
	}
	cloned := make(map[string][]string, len(cmds))
	for k, v := range cmds {
		key := strings.ToLower(strings.TrimSpace(k))
		if key != "" && len(v) > 0 {
			cloned[key] = cloneCmdSlice(v)
		}
	}
	j.probeMu.Lock()
	j.probeCmds = cloned
	if timeout > 0 {
		j.probeTimeout = timeout
	}
	j.probeMu.Unlock()
}

// Name returns "scheduled_actions".
func (j *ScheduledActionsJob) Name() string { return "scheduled_actions" }

// Interval returns the polling period for due scheduled actions and post-checks.
func (j *ScheduledActionsJob) Interval() time.Duration { return j.interval }

// IsExpiryCheckJob reports that ScheduledActionsJob performs overdue expiry checks and must be
// exempted while the workspace gate is paused.
func (j *ScheduledActionsJob) IsExpiryCheckJob() bool { return true }

// Run expires overdue scheduled actions, claims due unexpired actions, and evaluates due delayed post-checks.
func (j *ScheduledActionsJob) Run(ctx context.Context, dryRun bool) (sdk.JobResult, error) {
	if j == nil || j.store == nil {
		return sdk.JobResult{Summary: "scheduled_actions store not configured"}, nil
	}
	if isWorkspacePaused(ctx, j.store) {
		return sdk.JobResult{Summary: "skipped expiry and dispatch: workspace is paused"}, nil
	}
	now := time.Now().UTC()
	if j.nowFunc != nil {
		now = j.nowFunc().UTC()
	}

	if dryRun {
		pending, err := j.store.ListScheduledActions(ctx, store.ScheduledActionStatusPending, 200)
		if err != nil {
			return sdk.JobResult{}, err
		}
		dueCount := 0
		expiredCount := 0
		nowStr := now.Format(time.RFC3339)
		for _, item := range pending {
			if item.ExpiresAt != "" && item.ExpiresAt <= nowStr {
				expiredCount++
				continue
			}
			if item.RunAt <= nowStr {
				dueCount++
			}
		}
		duePC, _ := j.store.ClaimDuePostChecks(ctx, now, 50)
		return sdk.JobResult{
			Checked: len(pending) + len(duePC),
			Changed: dueCount + expiredCount + len(duePC),
			Summary: fmt.Sprintf("dry-run: %d due action(s), %d expired action(s), %d due post-check(s)", dueCount, expiredCount, len(duePC)),
		}, nil
	}

	expiredCount, expErr := j.store.ExpireOverdueScheduledActions(ctx, now)
	if expErr != nil {
		return sdk.JobResult{}, expErr
	}
	res := sdk.JobResult{
		Checked: int(expiredCount),
		Changed: int(expiredCount),
	}
	if expiredCount > 0 {
		_ = j.store.RecordAudit(ctx, store.AuditEntry{
			RequestID: logger.RequestIDFromContext(ctx),
			Actor:     "scheduler",
			Action:    "scheduled_action.expire",
			Target:    "scheduled_actions",
			Status:    store.ScheduledActionStatusExpired,
			Summary:   fmt.Sprintf("expired %d overdue scheduled action(s)", expiredCount),
		})
	}

	claimed, err := j.store.ClaimDueScheduledActions(ctx, now, 50)
	if err != nil {
		return sdk.JobResult{}, err
	}

	res.Checked += len(claimed)
	for _, act := range claimed {
		if j.execScheduledAction(ctx, act) {
			res.Changed++
		}
	}

	dueChecks, pcErr := j.store.ClaimDuePostChecks(ctx, now, 50)
	if pcErr != nil {
		logger.Warn(ctx, "failed querying due scheduled post-checks",
			zap.String("error", logger.RedactSecrets(pcErr.Error())),
		)
	}
	res.Checked += len(dueChecks)
	for _, act := range dueChecks {
		if j.runPostCheck(ctx, act) {
			res.Changed++
		}
	}

	res.Summary = fmt.Sprintf("expired %d, dispatched %d scheduled action(s), completed %d post-check(s)", expiredCount, len(claimed), len(dueChecks))
	return res, nil
}

func (j *ScheduledActionsJob) execScheduledAction(ctx context.Context, act store.ScheduledAction) bool {
	ch := j.channels[strings.ToLower(strings.TrimSpace(act.Channel))]
	ev := j.buildEvent(act)

	if act.CardRef == "" && act.PostCheckDelaySec > 0 && ch != nil && act.ThreadID != "" {
		if pc, ok := ch.(sdk.ProgressChannel); ok {
			if ref, startErr := pc.StartProgress(ctx, ev, act.TargetAgent, act.Prompt); startErr == nil && ref != "" {
				act.CardRef = ref
				_ = j.store.BindScheduledActionCardRef(ctx, act.ID, ref)
			}
		}
	}

	var dispErr error
	if j.sink != nil {
		dispErr = j.sink(ctx, ev)
	}
	if dispErr != nil {
		_, _ = j.store.MarkScheduledActionFailed(ctx, act.ID)
		_ = j.store.RecordAudit(ctx, store.AuditEntry{
			RequestID: logger.RequestIDFromContext(ctx),
			Actor:     "scheduler",
			Action:    "scheduled_action.dispatch",
			Target:    act.ID,
			Status:    statusError,
			Summary:   logger.RedactSecrets(dispErr.Error()),
		})
		if act.CardRef != "" && ch != nil {
			j.flipChannelCard(ctx, ch, ev, act, "scheduled action execution failed", dispErr)
		}
		return false
	}

	_ = j.store.RecordAudit(ctx, store.AuditEntry{
		RequestID: logger.RequestIDFromContext(ctx),
		Actor:     "scheduler",
		Action:    "scheduled_action.dispatch",
		Target:    act.ID,
		Status:    "ok",
		Summary:   fmt.Sprintf("dispatched scheduled action to %s", act.TargetAgent),
	})
	return true
}

func (j *ScheduledActionsJob) runPostCheck(ctx context.Context, act store.ScheduledAction) bool {
	summary, passed, checkErr := j.evaluatePostCheck(ctx, act)
	if !passed && checkErr == nil {
		checkErr = errors.New(nonEmptyStr(summary, "post-check verification failed"))
	}
	finalStatus := store.PostCheckStatusPassed
	if !passed || checkErr != nil {
		finalStatus = store.PostCheckStatusFailed
	}
	_, _ = j.store.CompleteScheduledActionPostCheck(ctx, act.ID, finalStatus)

	if ch := j.channels[strings.ToLower(strings.TrimSpace(act.Channel))]; ch != nil && (act.CardRef != "" || act.ThreadID != "") {
		ev := j.buildEvent(act)
		j.flipChannelCard(ctx, ch, ev, act, summary, checkErr)
	}

	_ = j.store.RecordAudit(ctx, store.AuditEntry{
		RequestID: logger.RequestIDFromContext(ctx),
		Actor:     "scheduler",
		Action:    "scheduled_action.post_check",
		Target:    act.ID,
		Status:    finalStatus,
		Summary:   logger.RedactSecrets(nonEmptyStr(summary, finalStatus)),
	})
	return true
}

func (j *ScheduledActionsJob) evaluatePostCheck(ctx context.Context, act store.ScheduledAction) (string, bool, error) {
	if j.postChecker != nil {
		return j.postChecker(ctx, act)
	}

	probeCmd, probeTimeout := j.resolveProbeCommand(act)

	if hookEval, hasHook := j.resolvePostCheckHook(ctx); hasHook && hookEval != nil {
		dec, err := hookEval.EvaluateHooks(ctx, HookStagePostCheck, sdk.HookPayload{
			Stage:     HookStagePostCheck,
			RequestID: logger.RequestIDFromContext(ctx),
			Channel:   act.Channel,
			ActorID:   nonEmptyStr(act.CreatedBy, "scheduler"),
			AgentName: act.TargetAgent,
			Text:      act.Prompt,
			Action:    act.Kind,
			Status:    act.Status,
			Metadata: map[string]string{
				"scheduled_action_id": act.ID,
				"thread_id":           act.ThreadID,
				"card_ref":            act.CardRef,
				"payload_json":        act.PayloadJSON,
			},
		})
		if err != nil {
			msg := logger.RedactSecrets(err.Error())
			return fmt.Sprintf("post-check hook failed: %s", msg), false, err
		}
		if !dec.Allow {
			msg := logger.RedactSecrets(nonEmptyStr(dec.DenyReason, dec.MutatedText, "post-check hook denied"))
			return msg, false, errors.New(msg)
		}
		if strings.EqualFold(dec.ShortCircuitStatus, statusError) || strings.EqualFold(dec.ShortCircuitStatus, store.PostCheckStatusFailed) {
			msg := logger.RedactSecrets(nonEmptyStr(dec.ShortCircuitReply, dec.MutatedText, "post-check hook reported error"))
			return msg, false, errors.New(msg)
		}
		if dec.ShortCircuit || len(probeCmd) == 0 {
			return logger.RedactSecrets(nonEmptyStr(dec.ShortCircuitReply, dec.MutatedText, "post-check hook passed")), true, nil
		}
	}

	if len(probeCmd) > 0 {
		return j.runCLIProbe(ctx, probeCmd, probeTimeout, act)
	}

	if docSt, ok := j.store.(doctor.Store); ok && j.cfg != nil {
		sum := doctor.Run(ctx, j.cfg, docSt, nil)
		if !sum.OK {
			return fmt.Sprintf("workspace health danger (state=%s)", sum.OverallState), false, errors.New("doctor post-check reported danger")
		}
		return fmt.Sprintf("post-check passed (state=%s)", sum.OverallState), true, nil
	}
	return "post-check verified", true, nil
}

func (j *ScheduledActionsJob) resolvePostCheckHook(ctx context.Context) (HookEvaluator, bool) {
	j.hooksMu.Lock()
	h := j.hooks
	loaded := j.hooksLoaded
	j.hooksMu.Unlock()

	if !loaded {
		if j.cfg != nil && (len(j.cfg.Plugins) > 0 || strings.TrimSpace(j.cfg.Workspace.PluginsDir) != "") {
			host, err := pluginhost.LoadWithContext(ctx, j.cfg, sdk.DefaultRegistry())
			if err != nil {
				logger.Warn(ctx, "failed loading workspace plugins for post_check hooks",
					zap.String("error", logger.RedactSecrets(err.Error())),
				)
			} else {
				h = host
			}
		}
		j.hooksMu.Lock()
		if !j.hooksLoaded {
			j.hooks = h
			j.hooksLoaded = true
		} else {
			h = j.hooks
		}
		j.hooksMu.Unlock()
	}

	if h == nil {
		return nil, false
	}
	if inv, ok := h.(hookInventory); ok {
		for _, info := range inv.List() {
			if info.Kind != sdk.PluginKindHook {
				continue
			}
			for _, st := range info.Hooks {
				if st == HookStagePostCheck {
					return h, true
				}
			}
		}
		return nil, false
	}
	return h, true
}

func (j *ScheduledActionsJob) resolveProbeCommand(act store.ScheduledAction) ([]string, time.Duration) {
	j.probeMu.RLock()
	defer j.probeMu.RUnlock()

	timeout := j.probeTimeout
	if timeout <= 0 {
		timeout = defaultPostCheckProbeTimeout
	}

	if len(j.probeCmds) > 0 {
		if probeKey := extractPayloadProbeKey(act.PayloadJSON); probeKey != "" {
			if cmd, ok := j.probeCmds[probeKey]; ok && len(cmd) > 0 {
				return cloneCmdSlice(cmd), timeout
			}
		}
		if kindKey := strings.ToLower(strings.TrimSpace(act.Kind)); kindKey != "" {
			if cmd, ok := j.probeCmds[kindKey]; ok && len(cmd) > 0 {
				return cloneCmdSlice(cmd), timeout
			}
		}
	}
	if len(j.probeCmd) > 0 {
		return cloneCmdSlice(j.probeCmd), timeout
	}
	return nil, timeout
}

func (j *ScheduledActionsJob) runCLIProbe(ctx context.Context, cmdArgs []string, timeout time.Duration, act store.ScheduledAction) (string, bool, error) {
	if len(cmdArgs) == 0 || strings.TrimSpace(cmdArgs[0]) == "" {
		return "post-check probe command is empty", false, errors.New("post-check probe command is empty")
	}
	if timeout <= 0 {
		timeout = defaultPostCheckProbeTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	release, acqErr := sdk.AcquireSubprocess(runCtx)
	if acqErr != nil {
		msg := logger.RedactSecrets(acqErr.Error())
		return fmt.Sprintf("post-check probe throttled: %s", msg), false, acqErr
	}
	defer release()

	cmd := exec.CommandContext(runCtx, cmdArgs[0], cmdArgs[1:]...) // #nosec G204 -- workspace-configured read-only post-check probe command
	env := config.StripEnvVars(gitutil.CleanGitEnv(os.Environ()), config.EnvOutboxAuthToken)
	env = append(env,
		"XTWIN_SCHEDULED_ACTION_ID="+act.ID,
		"XTWIN_TARGET_AGENT="+act.TargetAgent,
		"XTWIN_CHANNEL="+act.Channel,
	)
	if reqID := logger.RequestIDFromContext(ctx); reqID != "" {
		env = append(env, "XTWIN_REQUEST_ID="+reqID)
	}
	cmd.Env = env

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		detail := nonEmptyStr(
			logger.RedactSecrets(strings.TrimSpace(stderr.String())),
			logger.RedactSecrets(strings.TrimSpace(stdout.String())),
			logger.RedactSecrets(err.Error()),
		)
		detail = truncateProbeOutput(detail, maxPostCheckProbeOutputRunes)
		summary := fmt.Sprintf("post-check probe failed: %s", detail)
		return summary, false, fmt.Errorf("post-check probe %s failed: %s", filepath.Base(cmdArgs[0]), detail)
	}

	out := truncateProbeOutput(logger.RedactSecrets(strings.TrimSpace(stdout.String())), maxPostCheckProbeOutputRunes)
	if out == "" {
		out = "post-check probe passed"
	}
	return out, true, nil
}

func (j *ScheduledActionsJob) flipChannelCard(ctx context.Context, ch sdk.Channel, ev sdk.Event, act store.ScheduledAction, summary string, execErr error) {
	disp := sdk.DispatchResult{
		AgentName: act.TargetAgent,
		Output:    summary,
	}
	if act.CardRef != "" {
		if pc, ok := ch.(sdk.ProgressChannel); ok {
			if err := pc.FinishProgress(ctx, ev, act.CardRef, act.TargetAgent, disp, execErr); err == nil {
				return
			}
		}
		if ic, ok := ch.(sdk.InteractiveChannel); ok {
			status := "approved"
			theme := "green"
			title := "FINISH: Scheduled action verified"
			if execErr != nil {
				status = statusError
				theme = "red"
				title = "ERROR: Scheduled post-check failed"
			}
			if err := ic.UpdateCallbackCard(ctx, act.CardRef, sdk.ActionOutcome{
				ApprovalID: act.ID,
				Status:     status,
				Title:      title,
				Theme:      theme,
				Body:       summary,
			}, "scheduler"); err == nil {
				return
			}
		}
	}
	if act.ThreadID != "" {
		statusPrefix := "[FINISH]"
		if execErr != nil {
			statusPrefix = "[ERROR]"
		}
		_ = ch.Send(ctx, act.ThreadID, fmt.Sprintf("%s %s: %s", statusPrefix, act.ID, summary), nil)
	}
}

func (j *ScheduledActionsJob) buildEvent(act store.ScheduledAction) sdk.Event {
	text := strings.TrimSpace(act.Prompt)
	if j.cfg != nil {
		if ag, ok := j.cfg.Agents[act.TargetAgent]; ok && strings.TrimSpace(ag.RoutePrefix) != "" && !strings.HasPrefix(text, strings.TrimSpace(ag.RoutePrefix)) {
			text = strings.TrimSpace(ag.RoutePrefix) + " " + text
		}
	}
	return sdk.Event{
		ID:        "sch:" + act.ID,
		RequestID: logger.NewRequestID("sch"),
		Channel:   nonEmptyStr(act.Channel, "scheduler"),
		ThreadID:  act.ThreadID,
		ActorID:   nonEmptyStr(act.CreatedBy, "scheduler"),
		Kind:      "trigger",
		Text:      text,
		Timestamp: time.Now().UTC(),
	}
}

func extractPayloadProbeKey(payloadJSON string) string {
	raw := strings.TrimSpace(payloadJSON)
	if raw == "" || raw == "{}" {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		return ""
	}
	if name, ok := obj["post_check_probe"].(string); ok {
		return strings.ToLower(strings.TrimSpace(name))
	}
	return ""
}

func cloneCmdSlice(cmd []string) []string {
	if len(cmd) == 0 {
		return nil
	}
	out := make([]string, len(cmd))
	copy(out, cmd)
	return out
}

func truncateProbeOutput(s string, maxRunes int) string {
	runes := []rune(s)
	if maxRunes <= 0 || len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "..."
}

func nonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
