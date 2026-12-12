package kernel

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"time"
	"weak"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	statusSteered           = "steered"
	defaultAbortWaitTimeout = 3 * time.Second
)

type activeRunEntry struct {
	id            uint64
	taskID        string
	policyVersion string
	channel       string
	threadID      string
	topicRoot     string
	agentName     string
	actorID       string
	sessionKey    string
	executor      string
	caps          sdk.ExecutorCapabilities
	steerable     sdk.SteerableExecutor
	cancel        context.CancelFunc
	doneCh        chan struct{}
	startedAt     time.Time
}

type activeRunsState struct {
	mu      sync.Mutex
	nextSeq uint64
	runs    map[uint64]*activeRunEntry
}

var (
	engineRunsMu sync.Mutex
	engineRuns   = make(map[weak.Pointer[Engine]]*activeRunsState)
)

func getActiveRunsState(e *Engine) *activeRunsState {
	if e == nil {
		return nil
	}
	wp := weak.Make(e)
	engineRunsMu.Lock()
	defer engineRunsMu.Unlock()
	if st, ok := engineRuns[wp]; ok {
		return st
	}
	st := &activeRunsState{
		runs: make(map[uint64]*activeRunEntry),
	}
	engineRuns[wp] = st
	runtime.AddCleanup(e, func(target weak.Pointer[Engine]) {
		engineRunsMu.Lock()
		delete(engineRuns, target)
		engineRunsMu.Unlock()
	}, wp)
	return st
}

func (e *Engine) replyPrefix() string {
	if cfg := e.currentConfig(); cfg != nil {
		return strings.TrimSpace(cfg.Identity.ReplyPrefix)
	}
	return "[XTwin]"
}

func firstNonEmptyControl(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func resolveEventTopicRoot(ev sdk.Event) string {
	if ev.Metadata == nil || !strings.EqualFold(strings.TrimSpace(ev.Metadata[sdk.MetaKeyChatType]), sdk.ChatTypeGroup) {
		return ""
	}
	return firstNonEmptyControl(
		ev.Metadata[sdk.MetaKeyRootMessageID],
		ev.Metadata[sdk.MetaKeyReplyTo],
		ev.Metadata[sdk.MetaKeyMessageID],
		ev.RequestID,
	)
}

func resolveFollowupTopicHint(ev sdk.Event) string {
	if ev.Metadata == nil || !strings.EqualFold(strings.TrimSpace(ev.Metadata[sdk.MetaKeyChatType]), sdk.ChatTypeGroup) {
		return ""
	}
	return firstNonEmptyControl(
		ev.Metadata[sdk.MetaKeyRootMessageID],
		ev.Metadata[sdk.MetaKeyReplyTo],
	)
}

func matchesActiveRunTopic(ev sdk.Event, run *activeRunEntry) bool {
	if run == nil || run.topicRoot == "" {
		return true
	}
	hint := resolveFollowupTopicHint(ev)
	if hint == "" {
		return true
	}
	return hint == run.topicRoot
}

func (e *Engine) registerActiveRun(
	ev sdk.Event,
	agentName string,
	execImpl sdk.Executor,
	req sdk.DispatchRequest,
	cancel context.CancelFunc,
) func() {
	if e == nil || execImpl == nil {
		return func() {}
	}
	st := getActiveRunsState(e)
	caps := sdk.ResolveExecutorCapabilities(execImpl)
	steerable, _ := execImpl.(sdk.SteerableExecutor)

	var sessionKey string
	if skr, ok := execImpl.(sdk.SessionKeyResolver); ok {
		sessionKey = strings.TrimSpace(skr.ResolveSessionKey(req))
	} else if th := strings.TrimSpace(req.ThreadID); th != "" {
		sessionKey = fmt.Sprintf("%s:%s:%s:%s",
			execImpl.Name(),
			guard.NonEmpty(req.Channel, "default"),
			th,
			guard.NonEmpty(agentName, "default"),
		)
	}

	entry := &activeRunEntry{
		taskID:        strings.TrimSpace(req.Metadata[sdk.MetaKeyTaskID]),
		policyVersion: strings.TrimSpace(req.Metadata[MetaKeyPolicyVersion]),
		channel:       strings.TrimSpace(ev.Channel),
		threadID:      strings.TrimSpace(ev.ThreadID),
		topicRoot:     resolveEventTopicRoot(ev),
		agentName:     strings.TrimSpace(agentName),
		actorID:       strings.TrimSpace(ev.ActorID),
		sessionKey:    sessionKey,
		executor:      execImpl.Name(),
		caps:          caps,
		steerable:     steerable,
		cancel:        cancel,
		doneCh:        make(chan struct{}),
		startedAt:     time.Now(),
	}

	st.mu.Lock()
	st.nextSeq++
	entry.id = st.nextSeq
	st.runs[entry.id] = entry
	st.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			st.mu.Lock()
			delete(st.runs, entry.id)
			st.mu.Unlock()
			close(entry.doneCh)
		})
	}
}

func (e *Engine) findMatchingActiveRuns(channel, threadID, agentFilter string) []*activeRunEntry {
	if e == nil {
		return nil
	}
	st := getActiveRunsState(e)
	ch := strings.TrimSpace(channel)
	th := strings.TrimSpace(threadID)
	ag := strings.TrimSpace(agentFilter)

	st.mu.Lock()
	defer st.mu.Unlock()

	matched := make([]*activeRunEntry, 0, len(st.runs))
	for _, run := range st.runs {
		if ch != "" && run.channel != ch {
			continue
		}
		if run.threadID != th {
			continue
		}
		if ag != "" && !strings.EqualFold(run.agentName, ag) {
			continue
		}
		matched = append(matched, run)
	}
	return matched
}

func (e *Engine) allActiveRuns() []*activeRunEntry {
	if e == nil {
		return nil
	}
	st := getActiveRunsState(e)
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make([]*activeRunEntry, 0, len(st.runs))
	for _, run := range st.runs {
		out = append(out, run)
	}
	return out
}

func (e *Engine) findSteerableRunForEvent(ev sdk.Event, agentName string, strictAgent bool) *activeRunEntry {
	if e == nil {
		return nil
	}
	th := strings.TrimSpace(ev.ThreadID)
	if th == "" {
		return nil
	}
	ch := strings.TrimSpace(ev.Channel)
	ag := strings.TrimSpace(agentName)

	st := getActiveRunsState(e)
	st.mu.Lock()
	defer st.mu.Unlock()

	var best *activeRunEntry
	for _, run := range st.runs {
		if run.steerable == nil || !run.caps.SupportsSteer || run.sessionKey == "" {
			continue
		}
		if ch != "" && run.channel != ch {
			continue
		}
		if run.threadID != th {
			continue
		}
		if !matchesActiveRunTopic(ev, run) {
			continue
		}
		if strictAgent && ag != "" && !strings.EqualFold(run.agentName, ag) {
			continue
		}
		if best == nil || run.startedAt.After(best.startedAt) {
			best = run
		}
	}
	return best
}

// CanSteerActiveRun reports whether ev can steer a currently active in-flight
// steerable run on the same channel/thread. IngressDispatcher uses this to bypass
// per-thread mailbox serialization for mid-run steering follow-ups.
func (e *Engine) CanSteerActiveRun(_ context.Context, ev sdk.Event) bool {
	if e == nil || strings.TrimSpace(ev.ThreadID) == "" {
		return false
	}
	var route intake.RouteResult
	if e.router != nil {
		route = e.router.RouteEventReadOnly(ev)
		if route.Mode == intake.RouteModeControl || route.Mode == intake.RouteModeIgnore {
			return false
		}
	}
	strictAgent := route.Mode == intake.RouteModeDirect && route.AgentName != ""
	return e.findSteerableRunForEvent(ev, route.AgentName, strictAgent) != nil
}

func (e *Engine) canActorAbortActiveRun(ev sdk.Event) bool {
	actor := strings.TrimSpace(ev.ActorID)
	if actor == "" {
		return false
	}
	runs := e.findMatchingActiveRuns(ev.Channel, ev.ThreadID, "")
	for _, run := range runs {
		if run.actorID != "" && run.actorID == actor {
			return true
		}
	}
	return false
}

func (e *Engine) trySteerActiveRun(ctx context.Context, p *dispatchPipeline) (HandleResult, bool, error) {
	if e == nil || p == nil {
		return HandleResult{}, false, nil
	}
	strictAgent := p.route.Mode == intake.RouteModeDirect && p.route.AgentName != ""
	run := e.findSteerableRunForEvent(p.ev, p.route.AgentName, strictAgent)
	if run == nil {
		return HandleResult{}, false, nil
	}

	var gate store.GateState
	if e.store != nil {
		var err error
		gate, err = e.store.GetGateState(ctx)
		if err != nil {
			return HandleResult{}, true, err
		}
		if gate.Paused {
			return HandleResult{}, false, nil
		}
		if gate.Mode == config.GateAllManual &&
			!e.Radar().IsConfiguredOwner(p.ev.ActorID) &&
			!IsTrustedControlPlane(ctx) &&
			(run.actorID == "" || run.actorID != strings.TrimSpace(p.ev.ActorID)) {
			return HandleResult{}, false, nil
		}
	}
	p.gate = gate

	if ex := e.stageBeforeDispatch(ctx, p); ex != nil {
		return ex.result, true, ex.err
	}

	renderMode := ""
	if cfg := e.currentConfig(); cfg != nil {
		renderMode = cfg.Executor.RenderMode
	}
	steerContent := firstNonEmptyControl(p.untrusted, p.route.Body, p.ev.Text)
	payload := guard.PromptPayload{
		SourceLabel:      guard.NonEmpty(p.ev.Channel, "cli"),
		UntrustedContent: steerContent,
		Instruction:      fmt.Sprintf("Mid-run steering follow-up for agent %q. Incorporate this guidance into the active run.", run.agentName),
		Meta:             p.meta,
	}
	renderedSteer := payload.Render(renderMode)

	steerErr := run.steerable.Steer(ctx, run.sessionKey, renderedSteer)
	if steerErr != nil {
		if errors.Is(steerErr, sdk.ErrNoActiveRun) {
			return HandleResult{}, false, nil
		}
		logger.Warn(ctx, "mid-run steer failed",
			zap.String("agent", run.agentName),
			zap.String("session_key", run.sessionKey),
			zap.String("error", logger.RedactSecrets(steerErr.Error())),
		)
		return HandleResult{}, true, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("failed steering active %s run: %s", run.agentName, logger.RedactSecrets(steerErr.Error()))).
			Wrap(steerErr)
	}

	p.executed = true
	durationMS := time.Since(p.start).Milliseconds()
	e.recordAudit(ctx, p.ev.ActorID, "event.steer", run.agentName, "ok", fmt.Sprintf("session_key=%s", run.sessionKey), durationMS)

	return HandleResult{
		RequestID:           p.ev.RequestID,
		Status:              statusSteered,
		Route:               p.route,
		Reply:               fmt.Sprintf("%s steered active %s run", e.replyPrefix(), run.agentName),
		SuppressSourceReply: true,
		GateState:           &gate,
		DurationMS:          durationMS,
	}, true, nil
}

func (e *Engine) handleAbortControl(ctx context.Context, ev sdk.Event, route intake.RouteResult, start time.Time) (HandleResult, error) {
	authorized := e.Radar().IsConfiguredOwner(ev.ActorID) ||
		(IsTrustedControlPlane(ctx) && strings.TrimSpace(ev.ActorID) != "" && (ev.Channel == guard.ControlChannelWeb || ev.Channel == guard.ControlChannelCLI)) ||
		e.canActorAbortActiveRun(ev)
	if !authorized {
		e.recordAudit(ctx, ev.ActorID, "control."+route.Action, "gate", "denied", "unauthorized operator", time.Since(start).Milliseconds())
		return HandleResult{}, errcode.ErrUnauthorized
	}

	var gate store.GateState
	if e.store != nil {
		gate, _ = e.store.GetGateState(ctx)
	}

	matched := e.findMatchingActiveRuns(ev.Channel, ev.ThreadID, route.Arg)
	if len(matched) == 0 {
		reply := fmt.Sprintf("%s no active run found for thread %s", e.replyPrefix(), guard.NonEmpty(ev.ThreadID, "-"))
		return HandleResult{
			RequestID:  ev.RequestID,
			Status:     "control",
			Route:      route,
			Reply:      reply,
			GateState:  &gate,
			DurationMS: time.Since(start).Milliseconds(),
		}, nil
	}

	for _, run := range matched {
		if run.cancel != nil {
			run.cancel()
		}
	}

	var firstAbortErr error
	for _, run := range matched {
		if run.steerable != nil && run.caps.SupportsAbort && run.sessionKey != "" {
			abortCtx, abortCancel := context.WithTimeout(ctx, defaultAbortWaitTimeout)
			err := run.steerable.Abort(abortCtx, run.sessionKey)
			abortCancel()
			if err != nil && !errors.Is(err, sdk.ErrNoActiveRun) && !errors.Is(err, context.Canceled) && firstAbortErr == nil {
				firstAbortErr = err
			}
		}
	}

	waitDeadline := time.NewTimer(defaultAbortWaitTimeout)
	defer waitDeadline.Stop()
	for _, run := range matched {
		select {
		case <-run.doneCh:
		case <-waitDeadline.C:
		case <-ctx.Done():
		}
	}

	if firstAbortErr != nil {
		logger.Warn(ctx, "abort encountered non-fatal executor error",
			zap.String("thread_id", ev.ThreadID),
			zap.String("error", logger.RedactSecrets(firstAbortErr.Error())),
		)
	}

	reply := fmt.Sprintf("%s aborted %d active run(s) for thread %s", e.replyPrefix(), len(matched), guard.NonEmpty(ev.ThreadID, "-"))
	durationMS := time.Since(start).Milliseconds()
	e.recordAudit(ctx, ev.ActorID, "run.abort", guard.NonEmpty(ev.ThreadID, "thread"), "ok", reply, durationMS)

	return HandleResult{
		RequestID:  ev.RequestID,
		Status:     "control",
		Route:      route,
		Reply:      reply,
		GateState:  &gate,
		DurationMS: durationMS,
	}, nil
}
