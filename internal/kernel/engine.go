package kernel

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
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

// HandleResult summarizes the outcome of processing one Event through the microkernel.
type HandleResult struct {
	RequestID  string              `json:"request_id"`
	Status     string              `json:"status"` // ok | control | gate_blocked | ignored | duplicate
	Route      RouteResult         `json:"route"`
	Reply      string              `json:"reply"`
	Dispatch   *sdk.DispatchResult `json:"dispatch,omitempty"`
	GateState  *store.GateState    `json:"gate_state,omitempty"`
	DurationMS int64               `json:"duration_ms"`
}

// Engine executes the end-to-end XTwin microkernel pipeline.
type Engine struct {
	cfg     *config.Config
	store   *store.Store
	router  *Router
	plugins PluginResolver
	dedup   *IdempotencyCache
}

// NewEngine creates an Engine wired with workspace config, local store, and plugin host.
func NewEngine(cfg *config.Config, st *store.Store, plugins PluginResolver) *Engine {
	r := NewRouter(cfg)
	if dp, ok := plugins.(DeclarativeProvider); ok && dp != nil {
		r.RegisterAgents(dp.DeclarativeAgents())
	}
	return &Engine{
		cfg:     cfg,
		store:   st,
		router:  r,
		plugins: plugins,
		dedup:   NewIdempotencyCache(2000),
	}
}

// HandleEvent runs Event through: dedup -> before_route hooks -> router -> control/gate ->
// before_dispatch hooks -> fenced prompt -> executor -> after_result hooks -> audit log -> on_audit hooks.
func (e *Engine) HandleEvent(ctx context.Context, ev sdk.Event) (HandleResult, error) {
	start := time.Now()
	ctx, reqID := logger.EnsureRequestID(ctx, "evt")
	if ev.RequestID == "" {
		ev.RequestID = reqID
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}

	if ev.ID != "" && e.dedup.HasOrAdd(ev.ID) {
		return HandleResult{
			RequestID:  ev.RequestID,
			Status:     "duplicate",
			DurationMS: time.Since(start).Milliseconds(),
		}, nil
	}

	text := ev.Text
	meta := cloneMap(ev.Metadata)
	meta["request_id"] = ev.RequestID
	if ev.Channel != "" {
		meta["channel"] = ev.Channel
	}
	if ev.ActorID != "" {
		meta["actor_id"] = ev.ActorID
	}

	// Stage 1: before_route governance hooks.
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
			e.recordAudit(ctx, ev.ActorID, "event.before_route", ev.Channel, "denied", reason, time.Since(start).Milliseconds())
			return HandleResult{}, errcode.ErrHookDenied.WithMsg(reason)
		}
		if dec.MutatedText != "" {
			text = dec.MutatedText
		}
		mergeMap(meta, dec.ExtraMeta)
	}

	// Stage 2: deterministic zero-token routing.
	route := e.router.Parse(text)
	if route.Mode == RouteModeIgnore {
		return HandleResult{
			RequestID:  ev.RequestID,
			Status:     "ignored",
			Route:      route,
			DurationMS: time.Since(start).Milliseconds(),
		}, nil
	}

	// Stage 3: deterministic control commands (/status, /help, /gate, /pause, /resume).
	if route.Mode == RouteModeControl {
		return e.handleControl(ctx, ev, route, start)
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
			Status:     "gate_blocked",
			Route:      route,
			Reply:      fmt.Sprintf("%s Workspace is currently paused. Run '/resume' to continue.", e.cfg.Identity.ReplyPrefix),
			GateState:  &gate,
			DurationMS: time.Since(start).Milliseconds(),
		}, errcode.ErrGateBlocked.WithMsg("workspace is paused")
	}
	if gate.Mode == config.GateAllManual && !e.router.IsOwnerAllowed(ev.ActorID) {
		e.recordAudit(ctx, ev.ActorID, "event.dispatch", route.AgentName, "blocked", "manual approval required", time.Since(start).Milliseconds())
		return HandleResult{
			RequestID:  ev.RequestID,
			Status:     "gate_blocked",
			Route:      route,
			Reply:      fmt.Sprintf("%s Execution gated by ALL_MANUAL policy; operator approval required.", e.cfg.Identity.ReplyPrefix),
			GateState:  &gate,
			DurationMS: time.Since(start).Milliseconds(),
		}, errcode.ErrGateBlocked.WithMsg("manual approval required by ALL_MANUAL gate")
	}

	// Stage 5: before_dispatch governance hooks.
	untrusted := nonEmpty(ev.UntrustedPayload, route.Body)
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
			e.recordAudit(ctx, ev.ActorID, "event.before_dispatch", route.AgentName, "denied", reason, time.Since(start).Milliseconds())
			return HandleResult{}, errcode.ErrHookDenied.WithMsg(reason)
		}
		if dec.MutatedText != "" {
			untrusted = dec.MutatedText
		}
		mergeMap(meta, dec.ExtraMeta)
	}

	// Stage 6: secure prompt composition & executor resolution.
	execName := nonEmpty(e.cfg.Executor.Type, "echo")
	execImpl, ok := e.plugins.ResolveExecutor(execName)
	if !ok {
		return HandleResult{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("executor %q is not registered", execName)).
			WithHint("configure executor.type to echo, openai, cli, or a loaded plugin name")
	}

	instruction := fmt.Sprintf("Respond concisely as agent %q following your SOUL.md boundaries.", route.AgentName)
	payload := PromptPayload{
		SourceLabel:      nonEmpty(ev.Channel, "cli"),
		UntrustedContent: untrusted,
		Instruction:      instruction,
		Meta:             meta,
	}
	rendered := payload.Render(e.cfg.Executor.RenderMode)
	systemPrompt := e.cfg.ReadAgentSoul(route.AgentName)
	if dp, ok := e.plugins.(DeclarativeProvider); ok && dp != nil {
		if addendum := strings.TrimSpace(dp.SystemPromptAddendum(route.AgentName)); addendum != "" {
			if systemPrompt != "" {
				systemPrompt = systemPrompt + "\n\n---\n\n" + addendum
			} else {
				systemPrompt = addendum
			}
		}
	}
	req := sdk.DispatchRequest{
		RequestID:        ev.RequestID,
		AgentName:        route.AgentName,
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

	dispRes, err := execImpl.Execute(ctx, req)
	if err != nil {
		e.recordAudit(ctx, ev.ActorID, "event.execute", route.AgentName, "error", err.Error(), time.Since(start).Milliseconds())
		return HandleResult{}, errcode.ErrExecutorFailed.WithMsg(err.Error()).Wrap(err)
	}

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
	if route.Action != ActionStatus && route.Action != ActionHelp && !e.router.IsOwnerAllowed(ev.ActorID) {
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
		reply = fmt.Sprintf("%s gate=%s paused=%v executor=%s", e.cfg.Identity.ReplyPrefix, gate.Mode, gate.Paused, e.cfg.Executor.Type)
	case ActionHelp:
		reply = fmt.Sprintf("%s commands: /status, /help, /gate <AUTO|AUTO_LOW_RISK|ALL_MANUAL>, /pause, /resume", e.cfg.Identity.ReplyPrefix)
	case ActionGateSet:
		gate, err = e.store.SetGateMode(ctx, route.GateMode, ev.ActorID)
		if err != nil {
			return HandleResult{}, err
		}
		reply = fmt.Sprintf("%s gate mode updated to %s", e.cfg.Identity.ReplyPrefix, gate.Mode)
		e.recordAudit(ctx, ev.ActorID, "gate.set_mode", gate.Mode, "ok", reply, time.Since(start).Milliseconds())
	case ActionPause:
		gate, err = e.store.SetPaused(ctx, true, ev.ActorID)
		if err != nil {
			return HandleResult{}, err
		}
		reply = fmt.Sprintf("%s workspace paused", e.cfg.Identity.ReplyPrefix)
		e.recordAudit(ctx, ev.ActorID, "gate.pause", "workspace", "ok", reply, time.Since(start).Milliseconds())
	case ActionResume:
		gate, err = e.store.SetPaused(ctx, false, ev.ActorID)
		if err != nil {
			return HandleResult{}, err
		}
		reply = fmt.Sprintf("%s workspace resumed", e.cfg.Identity.ReplyPrefix)
		e.recordAudit(ctx, ev.ActorID, "gate.resume", "workspace", "ok", reply, time.Since(start).Milliseconds())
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

func (e *Engine) recordAudit(ctx context.Context, actor, action, target, status, summary string, durationMS int64) {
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

func cloneMap(src map[string]string) map[string]string {
	out := make(map[string]string, len(src)+4)
	for k, v := range src {
		out[k] = v
	}
	return out
}

func mergeMap(dst, extra map[string]string) {
	for k, v := range extra {
		if strings.TrimSpace(k) != "" {
			dst[k] = v
		}
	}
}
