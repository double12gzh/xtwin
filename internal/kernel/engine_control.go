package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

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
			title = guard.TruncateRunes(restBody, 64)
		}
		if restBody == "" {
			restBody = title
		}
		return guard.TruncateRunes(title, 80), restBody
	}
	if hasRest && strings.TrimSpace(rest) != "" {
		title = strings.TrimSpace(strings.TrimLeft(firstLine, "#-* "))
		if title == "" {
			title = guard.TruncateRunes(strings.TrimSpace(rest), 64)
		}
		return guard.TruncateRunes(title, 80), strings.TrimSpace(rest)
	}
	clean := strings.TrimSpace(strings.TrimLeft(trimmed, "#-* "))
	if clean == "" {
		clean = trimmed
	}
	return guard.TruncateRunes(clean, 64), trimmed
}

func (e *Engine) formattedAgentRoutes() string {
	cfg := e.currentConfig()
	if cfg == nil {
		return ""
	}
	prefixes := make([]string, 0, len(cfg.Agents))
	for _, agent := range cfg.Agents {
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

func (e *Engine) handleControl(ctx context.Context, ev sdk.Event, route intake.RouteResult, start time.Time) (HandleResult, error) {
	authorized := e.isControlAuthorized(ctx, ev, route.Action)
	if route.Action != intake.ActionStatus && route.Action != intake.ActionHelp && !authorized {
		e.recordAudit(ctx, ev.ActorID, "control."+route.Action, "gate", "denied", "unauthorized operator", time.Since(start).Milliseconds())
		return HandleResult{}, errcode.ErrUnauthorized
	}

	replyPrefix, cfgExecType := e.controlReplyDefaults()
	var (
		gate  store.GateState
		reply string
		err   error
	)
	switch route.Action {
	case intake.ActionStatus:
		gate, reply, err = e.handleControlStatus(ctx, cfgExecType, replyPrefix)
	case intake.ActionHelp:
		if cardRes, handled, helpErr := e.handleControlHelpCard(ctx, ev, route, start, authorized); helpErr != nil || handled {
			return cardRes, helpErr
		}
		reply = e.formatControlHelp(replyPrefix)
	case intake.ActionMenu:
		return e.Menu().HandleMenu(ctx, ev, route, start)
	case intake.ActionDigest:
		gate, reply, err = e.handleControlDigest(ctx, route, replyPrefix)
	case intake.ActionApprovals:
		return e.handleControlApprovals(ctx, ev, route, start, replyPrefix)
	case intake.ActionApprovalShow:
		return e.handleControlApprovalShow(ctx, ev, route, start, replyPrefix)
	case intake.ActionGateSet:
		gate, reply, err = e.handleControlGateSet(ctx, ev, route, start, replyPrefix)
	case intake.ActionEngineSet:
		gate, reply, err = e.handleControlEngineSet(ctx, ev, route, start, replyPrefix)
	case intake.ActionRadarSet:
		gate, reply, err = e.handleControlRadarSet(ctx, ev, route, start, replyPrefix)
	case intake.ActionAutoReplySet:
		gate, reply, err = e.handleControlAutoReply(ctx, ev, route, start, replyPrefix)
	case intake.ActionPause:
		gate, reply, err = e.handleControlPauseResume(ctx, ev, start, replyPrefix, true)
	case intake.ActionResume:
		gate, reply, err = e.handleControlPauseResume(ctx, ev, start, replyPrefix, false)
	case intake.ActionReset:
		gate, reply, err = e.handleControlReset(ctx, ev, start, replyPrefix)
	case intake.ActionRemember:
		gate, reply, err = e.handleControlRemember(ctx, ev, route, start, replyPrefix)
	case intake.ActionEditDraft, intake.ActionApprove, intake.ActionReject, intake.ActionReply:
		gate, reply, err = e.handleControlApprovalAction(ctx, ev, route, replyPrefix)
	case intake.ActionDecisionReply:
		gate, reply, err = e.handleControlDecisionReply(ctx, ev, route, replyPrefix)
	case intake.ActionFix, intake.ActionHandoff, intake.ActionDeploy, intake.ActionRollback, intake.ActionFlow:
		gate, reply, err = e.handleControlWorkflowAction(ctx, ev, route, start, replyPrefix)
	case intake.ActionUnsubscribe, intake.ActionStop:
		gate, reply, err = e.handleControlThreadSubscription(ctx, ev, route, start, replyPrefix)
	default:
		return HandleResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown control argument %q", route.Arg))
	}
	if err != nil {
		return HandleResult{}, err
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

func (e *Engine) isControlAuthorized(ctx context.Context, ev sdk.Event, action string) bool {
	if e.Radar().IsConfiguredOwner(ev.ActorID) ||
		(IsTrustedControlPlane(ctx) && strings.TrimSpace(ev.ActorID) != "" && (ev.Channel == guard.ControlChannelWeb || ev.Channel == guard.ControlChannelCLI)) {
		return true
	}
	if action == intake.ActionUnsubscribe || action == intake.ActionStop {
		return e.canThreadParticipantRevokeSubscription(ctx, ev)
	}
	return false
}

func (e *Engine) controlReplyDefaults() (replyPrefix, cfgExecType string) {
	if cfg := e.currentConfig(); cfg != nil {
		return cfg.Identity.ReplyPrefix, cfg.Executor.Type
	}
	return "", ""
}

func (e *Engine) handleControlStatus(ctx context.Context, cfgExecType, replyPrefix string) (store.GateState, string, error) {
	gate, err := e.store.GetGateState(ctx)
	if err != nil {
		return store.GateState{}, "", err
	}
	activeExec := guard.NonEmpty(gate.ExecutorType, cfgExecType)
	radar := guard.NonEmpty(gate.RadarMode, store.RadarModeDMDraft)
	reply := fmt.Sprintf("%s gate=%s paused=%v executor=%s radar=%s", replyPrefix, gate.Mode, gate.Paused, activeExec, radar)
	return gate, reply, nil
}

func (e *Engine) handleControlHelpCard(ctx context.Context, ev sdk.Event, route intake.RouteResult, start time.Time, authorized bool) (HandleResult, bool, error) {
	if authorized && ev.Channel != guard.ControlChannelCLI && ev.Channel != guard.ControlChannelWeb {
		if _, isIC := e.Radar().ResolveChannelWithContext(ctx, ev.Channel).(sdk.InteractiveChannel); isIC {
			res, err := e.Menu().HandleHelpCard(ctx, ev, route, start)
			return res, true, err
		}
	}
	return HandleResult{}, false, nil
}

func (e *Engine) formatControlHelp(replyPrefix string) string {
	routes := e.formattedAgentRoutes()
	return fmt.Sprintf(
		"%s commands:\n"+
			"- `/menu` / `/help` — interactive control menu\n"+
			"- `/status` | `/digest [filter] [page]` | `/approvals [filter] [page]` | `/show <APR-ID>` | `/pause` | `/resume` | `/reset` | `/unsubscribe` | `/stop`\n"+
			"- `/approve <APR-ID>` | `/reject <APR-ID>` | `/reply <APR-ID> <text>` | `/edit <APR-ID> <reply>`\n"+
			"- `/gate <AUTO|AUTO_LOW_RISK|ALL_MANUAL>` | `/radar <DM_DRAFT|AUTO_LOW_RISK|OFF>` | `/autoreply [agent] [on|off|reset|status]` | `/engine <name>`\n"+
			"- `/fix <task-or-ext-id> [--repos r1,r2] [note]` | `/handoff <task-or-ext-id> <role> [note]`\n"+
			"- `/deploy <service> <env> [branch]` | `/rollback <service> <env> <version>` | `/flow <status|plan|answer|approve|execute|advance|cancel|snooze|worktree-gc>`\n"+
			"- `/remember <note>`%s",
		replyPrefix,
		strings.Replace(routes, " | agents: ", "\n- agents: ", 1),
	)
}

func (e *Engine) handleControlDigest(ctx context.Context, route intake.RouteResult, replyPrefix string) (store.GateState, string, error) {
	var gate store.GateState
	if e.store != nil {
		gate, _ = e.store.GetGateState(ctx)
	}
	if strings.TrimSpace(route.Body) != "" {
		filter, parseErr := ParseApprovalListFilter(route.Body)
		if parseErr != nil {
			return store.GateState{}, "", parseErr
		}
		reply, _, err := BuildApprovalDigestFiltered(ctx, replyPrefix, e.store, filter)
		if err != nil {
			return store.GateState{}, "", err
		}
		return gate, reply, nil
	}
	reply, _, err := BuildApprovalDigest(ctx, replyPrefix, e.store)
	if err != nil {
		return store.GateState{}, "", err
	}
	return gate, reply, nil
}

func (e *Engine) isInteractiveControlChannel(ctx context.Context, channelName string) bool {
	if channelName == guard.ControlChannelCLI || channelName == guard.ControlChannelWeb {
		return false
	}
	_, isIC := e.Radar().ResolveChannelWithContext(ctx, channelName).(sdk.InteractiveChannel)
	return isIC
}

func (e *Engine) handleControlApprovals(ctx context.Context, ev sdk.Event, route intake.RouteResult, start time.Time, replyPrefix string) (HandleResult, error) {
	filter, parseErr := ParseApprovalListFilter(route.Body)
	if parseErr != nil {
		return HandleResult{}, parseErr
	}
	if e.isInteractiveControlChannel(ctx, ev.Channel) {
		return e.Menu().HandleApprovalsCard(ctx, ev, route, filter, start)
	}
	var gate store.GateState
	if e.store != nil {
		gate, _ = e.store.GetGateState(ctx)
	}
	reply, _, err := BuildApprovalListText(ctx, replyPrefix, e.store, filter, approvalTextPageSize)
	if err != nil {
		return HandleResult{}, err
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

func (e *Engine) handleControlApprovalShow(ctx context.Context, ev sdk.Event, route intake.RouteResult, start time.Time, replyPrefix string) (HandleResult, error) {
	aprID := e.resolveControlApprovalID(ctx, ev, route.Arg)
	if aprID == "" {
		return HandleResult{}, errcode.ErrParamInvalid.WithMsg("usage: /show <APR-ID> (or /approval <APR-ID>)")
	}
	if e.store == nil {
		return HandleResult{}, errcode.ErrConfigInvalid.WithMsg("workspace store is required for /show")
	}
	if e.isInteractiveControlChannel(ctx, ev.Channel) {
		return e.Menu().HandleApprovalDetailCard(ctx, ev, route, aprID, start)
	}
	apr, err := e.store.GetApproval(ctx, aprID)
	if err != nil {
		return HandleResult{}, err
	}
	gate, _ := e.store.GetGateState(ctx)
	return HandleResult{
		RequestID:  ev.RequestID,
		Status:     "control",
		Route:      route,
		Reply:      FormatApprovalDetailText(replyPrefix, apr),
		GateState:  &gate,
		DurationMS: time.Since(start).Milliseconds(),
	}, nil
}

func (e *Engine) handleControlGateSet(ctx context.Context, ev sdk.Event, route intake.RouteResult, start time.Time, replyPrefix string) (store.GateState, string, error) {
	gate, err := e.store.SetGateMode(ctx, route.GateMode, ev.ActorID)
	if err != nil {
		return store.GateState{}, "", err
	}
	e.InvalidateMenuCache()
	reply := fmt.Sprintf("%s gate mode updated to %s", replyPrefix, gate.Mode)
	e.recordAudit(ctx, ev.ActorID, "gate.set_mode", gate.Mode, "ok", reply, time.Since(start).Milliseconds())
	e.NotifyPolicyChanged(ctx, "gate.set_mode")
	return gate, reply, nil
}

func (e *Engine) handleControlEngineSet(ctx context.Context, ev sdk.Event, route intake.RouteResult, start time.Time, replyPrefix string) (store.GateState, string, error) {
	if plugins := e.currentPlugins(); plugins != nil {
		if _, ok := plugins.ResolveExecutor(route.ExecutorType); !ok {
			return store.GateState{}, "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("executor %q is not registered", route.ExecutorType))
		}
	}
	gate, err := e.store.SetExecutorType(ctx, route.ExecutorType, ev.ActorID)
	if err != nil {
		return store.GateState{}, "", err
	}
	e.InvalidateMenuCache()
	reply := fmt.Sprintf("%s active executor switched to %s", replyPrefix, gate.ExecutorType)
	e.recordAudit(ctx, ev.ActorID, "gate.set_executor", gate.ExecutorType, "ok", reply, time.Since(start).Milliseconds())
	return gate, reply, nil
}

func (e *Engine) handleControlRadarSet(ctx context.Context, ev sdk.Event, route intake.RouteResult, start time.Time, replyPrefix string) (store.GateState, string, error) {
	gate, err := e.store.SetRadarMode(ctx, route.RadarMode, ev.ActorID)
	if err != nil {
		return store.GateState{}, "", err
	}
	e.InvalidateMenuCache()
	reply := fmt.Sprintf("%s mention radar mode updated to %s", replyPrefix, gate.RadarMode)
	e.recordAudit(ctx, ev.ActorID, "gate.set_radar", gate.RadarMode, "ok", reply, time.Since(start).Milliseconds())
	e.NotifyPolicyChanged(ctx, "gate.set_radar")
	return gate, reply, nil
}

func (e *Engine) handleControlAutoReply(ctx context.Context, ev sdk.Event, route intake.RouteResult, start time.Time, replyPrefix string) (store.GateState, string, error) {
	var gate store.GateState
	if e.store != nil {
		gate, _ = e.store.GetGateState(ctx)
	}
	arg := strings.ToLower(strings.TrimSpace(route.Arg))
	if arg == "" || arg == intake.ActionStatus {
		return gate, e.formatAutoReplyStatus(ctx, replyPrefix, strings.TrimSpace(route.AgentName), gate), nil
	}
	ovStore, ok := e.store.(store.AgentRuntimeOverrideStore)
	if !ok || store.IsNil(ovStore) {
		return store.GateState{}, "", errcode.ErrConfigInvalid.WithMsg("agent runtime override store is unavailable")
	}
	canonicalName, _, found := e.resolveKnownAgent(route.AgentName)
	if !found {
		return store.GateState{}, "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown agent %q", route.AgentName))
	}
	rawVal := arg
	if rawVal == "inherit" {
		rawVal = ""
	}
	ov, err := ovStore.SetAgentAutoReplyOverride(ctx, canonicalName, rawVal, ev.ActorID)
	if err != nil {
		return store.GateState{}, "", err
	}
	if e.router != nil {
		e.router.SetRuntimeAutoReplyOverride(canonicalName, ov.AutoReply)
	}
	e.InvalidateMenuCache()
	stateLabel := "inherit(config)"
	if ov.AutoReply != "" {
		stateLabel = ov.AutoReply
	}
	reply := fmt.Sprintf("%s agent %s auto_reply set to %s", replyPrefix, canonicalName, stateLabel)
	e.recordAudit(ctx, ev.ActorID, "control.autoreply", canonicalName, "ok", reply, time.Since(start).Milliseconds())
	e.NotifyPolicyChanged(ctx, "control.autoreply")
	return gate, reply, nil
}

func (e *Engine) formatAutoReplyStatus(ctx context.Context, replyPrefix, filterAgent string, gate store.GateState) string {
	cfg := e.currentConfig()
	if filterAgent != "" {
		canonical, _, found := e.resolveKnownAgent(filterAgent)
		if !found {
			return fmt.Sprintf("%s unknown agent %q", replyPrefix, filterAgent)
		}
		allowed, explicit, source := e.Radar().ResolveAgentAutoReplyPolicy(ctx, canonical)
		return fmt.Sprintf("%s agent %s auto_reply=%s", replyPrefix, canonical, formatEffectiveAutoReplyLabel(allowed, explicit, source, gate))
	}
	names := make([]string, 0)
	if cfg != nil {
		for k := range cfg.Agents {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		return fmt.Sprintf("%s no agents configured", replyPrefix)
	}
	parts := make([]string, 0, len(names))
	for _, name := range names {
		allowed, explicit, source := e.Radar().ResolveAgentAutoReplyPolicy(ctx, name)
		parts = append(parts, fmt.Sprintf("%s=%s", name, formatEffectiveAutoReplyLabel(allowed, explicit, source, gate)))
	}
	return fmt.Sprintf("%s auto_reply: %s", replyPrefix, strings.Join(parts, ", "))
}

func formatEffectiveAutoReplyLabel(allowed, explicit bool, source string, gate store.GateState) string {
	if explicit {
		state := "off"
		if allowed {
			state = "on"
		}
		return fmt.Sprintf("%s(%s)", state, guard.NonEmpty(source, "config"))
	}
	radar := strings.ToUpper(strings.TrimSpace(guard.NonEmpty(gate.RadarMode, store.RadarModeDMDraft)))
	return fmt.Sprintf("inherit(radar=%s)", radar)
}

func (e *Engine) handleControlPauseResume(ctx context.Context, ev sdk.Event, start time.Time, replyPrefix string, paused bool) (store.GateState, string, error) {
	gate, err := e.setWorkspacePaused(ctx, paused, ev.ActorID)
	if err != nil {
		return store.GateState{}, "", err
	}
	e.InvalidateMenuCache()
	action := "gate.resume"
	verb := "resumed"
	if paused {
		action = "gate.pause"
		verb = "paused"
	}
	reply := fmt.Sprintf("%s workspace %s", replyPrefix, verb)
	e.recordAudit(ctx, ev.ActorID, action, "workspace", "ok", reply, time.Since(start).Milliseconds())
	return gate, reply, nil
}

func (e *Engine) handleControlReset(ctx context.Context, ev sdk.Event, start time.Time, replyPrefix string) (store.GateState, string, error) {
	var (
		cleared int64
		gate    store.GateState
	)
	if e.store != nil {
		var resetErr error
		cleared, resetErr = e.store.DeleteSessionsByThread(ctx, guard.NonEmpty(ev.Channel, "default"), ev.ThreadID)
		if resetErr != nil {
			return store.GateState{}, "", resetErr
		}
		gate, _ = e.store.GetGateState(ctx)
	}
	var reply string
	if cleared > 0 {
		reply = fmt.Sprintf("%s cleared %d active session(s) for this thread; next message starts fresh", replyPrefix, cleared)
	} else {
		reply = fmt.Sprintf("%s no active session found for this thread; next message starts fresh", replyPrefix)
	}
	e.recordAudit(ctx, ev.ActorID, "session.reset", guard.NonEmpty(ev.ThreadID, "thread"), "ok", reply, time.Since(start).Milliseconds())
	return gate, reply, nil
}

func (e *Engine) handleControlRemember(ctx context.Context, ev sdk.Event, route intake.RouteResult, start time.Time, replyPrefix string) (store.GateState, string, error) {
	gate, _ := e.store.GetGateState(ctx)
	note := strings.TrimSpace(route.Body)
	if note == "" {
		return gate, fmt.Sprintf("%s usage: /remember <note> or /remember <title> | <body...>", replyPrefix), nil
	}
	proposer := e.getKBDraftProposer()
	if proposer == nil {
		return gate, fmt.Sprintf("%s knowledge base is not enabled; set knowledge.enabled: true in config.yaml to use /remember", replyPrefix), nil
	}
	title, body := parseRememberNote(note)
	draftRes, propErr := proposer.ProposeDraft(ctx, KBDraftProposeRequest{
		Title:        title,
		MarkdownBody: body,
		CreatedBy:    guard.NonEmpty(ev.ActorID, "remember"),
	})
	if propErr != nil {
		return store.GateState{}, "", propErr
	}
	e.InvalidateMenuCache()
	overlapNote := ""
	if draftRes.OverlapCount > 0 {
		overlapNote = fmt.Sprintf(" (overlap_candidates=%d)", draftRes.OverlapCount)
	}
	reply := fmt.Sprintf("%s captured knowledge draft %s (%s -> %s); approval=%s%s",
		replyPrefix, draftRes.DraftID, draftRes.DraftRelPath, draftRes.TargetRelPath, guard.NonEmpty(draftRes.ApprovalID, "-"), overlapNote)
	e.recordAudit(ctx, ev.ActorID, "kb.remember", draftRes.DraftID, "ok", reply, time.Since(start).Milliseconds())
	return gate, reply, nil
}

func (e *Engine) handleControlApprovalAction(ctx context.Context, ev sdk.Event, route intake.RouteResult, replyPrefix string) (store.GateState, string, error) {
	var (
		cmdName          string
		aprID            string
		editedReply      string
		requireDraftKind bool
	)
	switch route.Action {
	case intake.ActionEditDraft:
		cmdName = "/edit"
		aprID = strings.TrimSpace(route.Arg)
		editedReply = strings.TrimSpace(route.Body)
		if aprID == "" || editedReply == "" {
			return store.GateState{}, "", errcode.ErrParamInvalid.WithMsg("usage: /edit <APR-ID> <revised reply text>")
		}
		requireDraftKind = true
	case intake.ActionApprove:
		cmdName = "/approve"
	case intake.ActionReject:
		cmdName = "/reject"
	case intake.ActionReply:
		cmdName = "/reply"
		requireDraftKind = true
	}

	if e.store == nil {
		return store.GateState{}, "", errcode.ErrConfigInvalid.WithMsg("workspace store is required for " + cmdName)
	}

	switch route.Action {
	case intake.ActionApprove:
		aprID = e.resolveControlApprovalID(ctx, ev, route.Arg)
		if aprID == "" {
			return store.GateState{}, "", errcode.ErrParamInvalid.WithMsg("usage: /approve <APR-ID> [optional edited reply]")
		}
		editedReply = strings.TrimSpace(route.Body)
	case intake.ActionReject:
		aprID = e.resolveControlApprovalID(ctx, ev, route.Arg)
		if aprID == "" {
			return store.GateState{}, "", errcode.ErrParamInvalid.WithMsg("usage: /reject <APR-ID> [reason]")
		}
	case intake.ActionReply:
		aprID, editedReply = e.resolveReplyControlTarget(ctx, ev, route)
		if aprID == "" {
			return store.GateState{}, "", errcode.ErrParamInvalid.WithMsg("usage: /reply <APR-ID> <reply text>")
		}
	}

	apr, getErr := e.store.GetApproval(ctx, aprID)
	if getErr != nil {
		return store.GateState{}, "", getErr
	}
	if requireDraftKind && !strings.EqualFold(strings.TrimSpace(apr.Kind), store.ApprovalKindDraftReply) {
		return store.GateState{}, "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("approval %s has kind %q; %s only supports %s", apr.ID, apr.Kind, cmdName, store.ApprovalKindDraftReply))
	}

	var actName string
	switch route.Action {
	case intake.ActionEditDraft, intake.ActionReply:
		actName = actionSendDraftReply
	case intake.ActionReject:
		actName = sdk.ApprovalActionReject
	case intake.ActionApprove:
		var verbErr error
		actName, verbErr = resolveMenuApproveActionVerb(apr, editedReply)
		if verbErr != nil {
			return store.GateState{}, "", verbErr
		}
	}

	outcome, actErr := e.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID:       apr.ID,
		Action:           actName,
		ActorID:          ev.ActorID,
		Channel:          ev.Channel,
		ThreadID:         ev.ThreadID,
		EditedDraftReply: editedReply,
		Metadata:         trustedControlMeta(ctx, ev),
	})
	if actErr != nil {
		return store.GateState{}, "", actErr
	}
	e.updateExternalApprovalCard(ctx, apr, ev.Channel, outcome, ev.ActorID)
	gate, _ := e.store.GetGateState(ctx)
	return gate, fmt.Sprintf("%s %s (%s)", replyPrefix, outcome.Title, outcome.Status), nil
}

func (e *Engine) handleControlThreadSubscription(ctx context.Context, ev sdk.Event, route intake.RouteResult, start time.Time, replyPrefix string) (store.GateState, string, error) {
	var (
		count       int64
		err         error
		auditAction string
		reply       string
	)
	threadRef := guard.NonEmpty(ev.ThreadID, "-")
	if route.Action == intake.ActionUnsubscribe {
		auditAction = "subscription.unsubscribe"
		count, err = e.unsubscribeThreadControl(ctx, ev, route.Arg)
		if err != nil {
			return store.GateState{}, "", err
		}
		if count > 0 {
			reply = fmt.Sprintf("%s unsubscribed thread %s (%d subscription(s) removed); future messages will use normal gating", replyPrefix, threadRef, count)
		} else {
			reply = fmt.Sprintf("%s no active subscription found for thread %s", replyPrefix, threadRef)
		}
	} else {
		auditAction = "subscription.stop"
		count, err = e.stopThreadSubscriptionsControl(ctx, ev, route.Arg)
		if err != nil {
			return store.GateState{}, "", err
		}
		if count > 0 {
			reply = fmt.Sprintf("%s permanently stopped auto-continuation for thread %s (%d subscription(s) revoked)", replyPrefix, threadRef, count)
		} else {
			reply = fmt.Sprintf("%s no active subscription found to stop for thread %s", replyPrefix, threadRef)
		}
	}
	var gate store.GateState
	if e.store != nil {
		gate, _ = e.store.GetGateState(ctx)
	}
	e.recordAudit(ctx, ev.ActorID, auditAction, guard.NonEmpty(ev.ThreadID, "thread"), "ok", reply, time.Since(start).Milliseconds())
	return gate, reply, nil
}

func trustedControlMeta(ctx context.Context, ev sdk.Event) map[string]string {
	if IsTrustedControlPlane(ctx) && (ev.Channel == guard.ControlChannelWeb || ev.Channel == guard.ControlChannelCLI) {
		return map[string]string{guard.MetaTrustedControlPlane: guard.MetaFlagTrue}
	}
	return nil
}

func (e *Engine) resolveControlApprovalID(ctx context.Context, ev sdk.Event, explicitArg string) string {
	if trimmed := strings.TrimSpace(explicitArg); trimmed != "" {
		return trimmed
	}
	if ev.Metadata != nil {
		if mID := strings.TrimSpace(ev.Metadata[sdk.MetaKeyApprovalID]); mID != "" {
			return mID
		}
	}
	_, quoted := guard.SplitQuotedUtterance(ev)
	if strings.TrimSpace(quoted) != "" {
		if m := intake.ReApprovalID.FindStringSubmatch(quoted); len(m) > 1 {
			return strings.TrimSpace(m[1])
		}
	}
	if ev.Metadata != nil && e.store != nil {
		if replyTo := strings.TrimSpace(ev.Metadata[sdk.MetaKeyReplyTo]); replyTo != "" {
			if pending, err := e.store.ListApprovals(ctx, store.ApprovalPending, 50); err == nil {
				for _, apr := range pending {
					if strings.TrimSpace(apr.ExternalRef) == replyTo {
						return apr.ID
					}
				}
			}
		}
	}
	return ""
}

func (e *Engine) matchPendingDecisionGateReply(ctx context.Context, ev sdk.Event, utterance string) (intake.RouteResult, bool) {
	if e == nil || e.store == nil || strings.TrimSpace(utterance) == "" {
		return intake.RouteResult{}, false
	}
	aprID := e.resolveControlApprovalID(ctx, ev, "")
	if aprID == "" {
		return intake.RouteResult{}, false
	}
	apr, err := e.store.GetApproval(ctx, aprID)
	if err != nil || apr.Status != store.ApprovalPending || !strings.EqualFold(strings.TrimSpace(apr.Kind), store.ApprovalKindDecisionGate) {
		return intake.RouteResult{}, false
	}
	return intake.RouteResult{
		Mode:         intake.RouteModeControl,
		Action:       intake.ActionDecisionReply,
		Arg:          apr.ID,
		Body:         strings.TrimSpace(utterance),
		Cleaned:      strings.TrimSpace(ev.Text),
		MatchedLayer: intake.RouteModeControl,
	}, true
}

func classifyDecisionGateReplyAction(body string, hasDraft bool, defaultAction string) string {
	lower := strings.ToLower(strings.TrimSpace(body))
	for _, kw := range []string{"忽略", "我来处理", "我自己来", "不用管", "取消", "拒绝", "dismiss", "ignore", "reject", "cancel"} {
		if strings.Contains(lower, kw) {
			return sdk.ApprovalActionDecisionDismiss
		}
	}
	if hasDraft {
		for _, kw := range []string{"发送草稿", "发草稿", "直接发", "send_draft", "send draft"} {
			if strings.Contains(lower, kw) {
				return sdk.ApprovalActionSendDraftReply
			}
		}
	}
	for _, kw := range []string{"开发", "修复", "修一下", "改代码", "worktree", "code", "fix", "pr", "mr"} {
		if strings.Contains(lower, kw) {
			return sdk.ApprovalActionDecisionCode
		}
	}
	for _, kw := range []string{"排障", "排查", "先查", "查日志", "只读", guard.IntentTriage} {
		if strings.Contains(lower, kw) {
			return sdk.ApprovalActionDecisionTriage
		}
	}
	if strings.EqualFold(strings.TrimSpace(defaultAction), sdk.ApprovalActionDecisionCode) {
		return sdk.ApprovalActionDecisionCode
	}
	return sdk.ApprovalActionDecisionTriage
}

func (e *Engine) handleControlDecisionReply(ctx context.Context, ev sdk.Event, route intake.RouteResult, replyPrefix string) (store.GateState, string, error) {
	if !intake.IsDirectMessageEvent(ev) && !IsTrustedControlPlane(ctx) {
		return store.GateState{}, "", errcode.ErrUnauthorized.WithMsg("decision gate quoted-reply dispatch requires direct message from owner")
	}
	if e.store == nil {
		return store.GateState{}, "", errcode.ErrConfigInvalid.WithMsg("workspace store is required for decision reply")
	}
	aprID := e.resolveControlApprovalID(ctx, ev, route.Arg)
	if aprID == "" {
		return store.GateState{}, "", errcode.ErrParamInvalid.WithMsg("decision approval ID is required")
	}
	apr, getErr := e.store.GetApproval(ctx, aprID)
	if getErr != nil {
		return store.GateState{}, "", getErr
	}
	var payload ApprovalPayload
	if strings.TrimSpace(apr.PayloadJSON) != "" {
		_ = json.Unmarshal([]byte(apr.PayloadJSON), &payload)
	}
	note := strings.TrimSpace(route.Body)
	actName := classifyDecisionGateReplyAction(note, strings.TrimSpace(payload.DraftReply) != "", payload.Metadata[metaKeyDecisionDefaultAction])
	meta := trustedControlMeta(ctx, ev)
	if note != "" {
		if meta == nil {
			meta = map[string]string{}
		}
		meta["owner_decision_note"] = note
	}
	outcome, actErr := e.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID:       apr.ID,
		Action:           actName,
		ActorID:          ev.ActorID,
		Channel:          ev.Channel,
		ThreadID:         ev.ThreadID,
		EditedDraftReply: note,
		Metadata:         meta,
	})
	if actErr != nil {
		return store.GateState{}, "", actErr
	}
	e.updateExternalApprovalCard(ctx, apr, ev.Channel, outcome, ev.ActorID)
	gate, _ := e.store.GetGateState(ctx)
	return gate, fmt.Sprintf("%s %s (%s)", replyPrefix, outcome.Title, outcome.Status), nil
}

func (e *Engine) resolveReplyControlTarget(ctx context.Context, ev sdk.Event, route intake.RouteResult) (aprID, replyText string) {
	if explicitID := strings.TrimSpace(route.Arg); explicitID != "" {
		return explicitID, strings.TrimSpace(route.Body)
	}
	rawBody := strings.TrimSpace(route.Body)
	if rawBody == "" {
		return "", ""
	}
	fields := strings.Fields(rawBody)
	if len(fields) > 0 && intake.ReApprovalID.MatchString(fields[0]) {
		aprID = strings.TrimSpace(fields[0])
		rest := strings.TrimSpace(strings.TrimPrefix(rawBody, fields[0]))
		return aprID, rest
	}
	if quotedID := e.resolveControlApprovalID(ctx, ev, ""); quotedID != "" {
		return quotedID, rawBody
	}
	return "", ""
}
