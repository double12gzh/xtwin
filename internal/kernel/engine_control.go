package kernel

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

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
			title = truncateRunes(restBody, 64)
		}
		if restBody == "" {
			restBody = title
		}
		return truncateRunes(title, 80), restBody
	}
	if hasRest && strings.TrimSpace(rest) != "" {
		title = strings.TrimSpace(strings.TrimLeft(firstLine, "#-* "))
		if title == "" {
			title = truncateRunes(strings.TrimSpace(rest), 64)
		}
		return truncateRunes(title, 80), strings.TrimSpace(rest)
	}
	clean := strings.TrimSpace(strings.TrimLeft(trimmed, "#-* "))
	if clean == "" {
		clean = trimmed
	}
	return truncateRunes(clean, 64), trimmed
}

func (e *Engine) formattedAgentRoutes() string {
	prefixes := make([]string, 0, len(e.cfg.Agents))
	for _, agent := range e.cfg.Agents {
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

func (e *Engine) handleControl(ctx context.Context, ev sdk.Event, route RouteResult, start time.Time) (HandleResult, error) {
	authorized := e.router.IsOwnerAllowed(ev.ActorID) ||
		(IsTrustedControlPlane(ctx) && strings.TrimSpace(ev.ActorID) != "" && (ev.Channel == controlChannelWeb || ev.Channel == controlChannelCLI))
	if route.Action != ActionStatus && route.Action != ActionHelp && !authorized {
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
		activeExec := nonEmpty(gate.ExecutorType, e.cfg.Executor.Type)
		radar := nonEmpty(gate.RadarMode, store.RadarModeDMDraft)
		reply = fmt.Sprintf("%s gate=%s paused=%v executor=%s radar=%s", e.cfg.Identity.ReplyPrefix, gate.Mode, gate.Paused, activeExec, radar)
	case ActionHelp:
		routes := e.formattedAgentRoutes()
		reply = fmt.Sprintf("%s commands: /status, /help, /menu, /digest, /edit <APR-ID> <reply>, /gate <AUTO|AUTO_LOW_RISK|ALL_MANUAL>, /engine <name>, /radar <DM_DRAFT|AUTO_LOW_RISK|OFF>, /pause, /resume, /reset, /remember <note>%s",
			e.cfg.Identity.ReplyPrefix, routes)
	case ActionMenu:
		return e.handleMenu(ctx, ev, route, start)
	case ActionDigest:
		if e.store != nil {
			gate, _ = e.store.GetGateState(ctx)
		}
		reply, _, err = BuildApprovalDigest(ctx, e.cfg.Identity.ReplyPrefix, e.store)
		if err != nil {
			return HandleResult{}, err
		}
	case ActionGateSet:
		gate, err = e.store.SetGateMode(ctx, route.GateMode, ev.ActorID)
		if err != nil {
			return HandleResult{}, err
		}
		e.InvalidateMenuCache()
		reply = fmt.Sprintf("%s gate mode updated to %s", e.cfg.Identity.ReplyPrefix, gate.Mode)
		e.recordAudit(ctx, ev.ActorID, "gate.set_mode", gate.Mode, "ok", reply, time.Since(start).Milliseconds())
	case ActionEngineSet:
		if e.plugins != nil {
			if _, ok := e.plugins.ResolveExecutor(route.ExecutorType); !ok {
				return HandleResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("executor %q is not registered", route.ExecutorType))
			}
		}
		gate, err = e.store.SetExecutorType(ctx, route.ExecutorType, ev.ActorID)
		if err != nil {
			return HandleResult{}, err
		}
		e.InvalidateMenuCache()
		reply = fmt.Sprintf("%s active executor switched to %s", e.cfg.Identity.ReplyPrefix, gate.ExecutorType)
		e.recordAudit(ctx, ev.ActorID, "gate.set_executor", gate.ExecutorType, "ok", reply, time.Since(start).Milliseconds())
	case ActionRadarSet:
		gate, err = e.store.SetRadarMode(ctx, route.RadarMode, ev.ActorID)
		if err != nil {
			return HandleResult{}, err
		}
		e.InvalidateMenuCache()
		reply = fmt.Sprintf("%s mention radar mode updated to %s", e.cfg.Identity.ReplyPrefix, gate.RadarMode)
		e.recordAudit(ctx, ev.ActorID, "gate.set_radar", gate.RadarMode, "ok", reply, time.Since(start).Milliseconds())
	case ActionPause:
		gate, err = e.store.SetPaused(ctx, true, ev.ActorID)
		if err != nil {
			return HandleResult{}, err
		}
		e.InvalidateMenuCache()
		reply = fmt.Sprintf("%s workspace paused", e.cfg.Identity.ReplyPrefix)
		e.recordAudit(ctx, ev.ActorID, "gate.pause", "workspace", "ok", reply, time.Since(start).Milliseconds())
	case ActionResume:
		gate, err = e.store.SetPaused(ctx, false, ev.ActorID)
		if err != nil {
			return HandleResult{}, err
		}
		e.InvalidateMenuCache()
		reply = fmt.Sprintf("%s workspace resumed", e.cfg.Identity.ReplyPrefix)
		e.recordAudit(ctx, ev.ActorID, "gate.resume", "workspace", "ok", reply, time.Since(start).Milliseconds())
	case ActionReset:
		cleared, resetErr := e.store.DeleteSessionsByThread(ctx, nonEmpty(ev.Channel, "default"), ev.ThreadID)
		if resetErr != nil {
			return HandleResult{}, resetErr
		}
		gate, _ = e.store.GetGateState(ctx)
		if cleared > 0 {
			reply = fmt.Sprintf("%s cleared %d active session(s) for this thread; next message starts fresh", e.cfg.Identity.ReplyPrefix, cleared)
		} else {
			reply = fmt.Sprintf("%s no active session found for this thread; next message starts fresh", e.cfg.Identity.ReplyPrefix)
		}
		e.recordAudit(ctx, ev.ActorID, "session.reset", nonEmpty(ev.ThreadID, "thread"), "ok", reply, time.Since(start).Milliseconds())
	case ActionRemember:
		gate, _ = e.store.GetGateState(ctx)
		note := strings.TrimSpace(route.Body)
		if note == "" {
			reply = fmt.Sprintf("%s usage: /remember <note> or /remember <title> | <body...>", e.cfg.Identity.ReplyPrefix)
			break
		}
		proposer := e.getKBDraftProposer()
		if proposer == nil {
			reply = fmt.Sprintf("%s knowledge base is not enabled; set knowledge.enabled: true in config.yaml to use /remember", e.cfg.Identity.ReplyPrefix)
			break
		}
		title, body := parseRememberNote(note)
		draftRes, propErr := proposer.ProposeDraft(ctx, KBDraftProposeRequest{
			Title:        title,
			MarkdownBody: body,
			CreatedBy:    nonEmpty(ev.ActorID, "remember"),
		})
		if propErr != nil {
			return HandleResult{}, propErr
		}
		e.InvalidateMenuCache()
		overlapNote := ""
		if draftRes.OverlapCount > 0 {
			overlapNote = fmt.Sprintf(" (overlap_candidates=%d)", draftRes.OverlapCount)
		}
		reply = fmt.Sprintf("%s captured knowledge draft %s (%s -> %s); approval=%s%s",
			e.cfg.Identity.ReplyPrefix, draftRes.DraftID, draftRes.DraftRelPath, draftRes.TargetRelPath, nonEmpty(draftRes.ApprovalID, "-"), overlapNote)
		e.recordAudit(ctx, ev.ActorID, "kb.remember", draftRes.DraftID, "ok", reply, time.Since(start).Milliseconds())
	case ActionEditDraft:
		aprID := strings.TrimSpace(route.Arg)
		revisedText := strings.TrimSpace(route.Body)
		if aprID == "" || revisedText == "" {
			return HandleResult{}, errcode.ErrParamInvalid.WithMsg("usage: /edit <APR-ID> <revised reply text>")
		}
		if e.store == nil {
			return HandleResult{}, errcode.ErrConfigInvalid.WithMsg("workspace store is required for /edit")
		}
		apr, getErr := e.store.GetApproval(ctx, aprID)
		if getErr != nil {
			return HandleResult{}, getErr
		}
		if !strings.EqualFold(strings.TrimSpace(apr.Kind), store.ApprovalKindDraftReply) {
			return HandleResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("approval %s has kind %q; /edit only supports %s", apr.ID, apr.Kind, store.ApprovalKindDraftReply))
		}
		var actMeta map[string]string
		if IsTrustedControlPlane(ctx) && (ev.Channel == controlChannelWeb || ev.Channel == controlChannelCLI) {
			actMeta = map[string]string{MetaTrustedControlPlane: metaFlagTrue}
		}
		outcome, actErr := e.HandleAction(ctx, sdk.ActionEvent{
			ApprovalID:       apr.ID,
			Action:           actionSendDraftReply,
			ActorID:          ev.ActorID,
			Channel:          ev.Channel,
			ThreadID:         ev.ThreadID,
			EditedDraftReply: revisedText,
			Metadata:         actMeta,
		})
		if actErr != nil {
			return HandleResult{}, actErr
		}
		e.updateExternalApprovalCard(ctx, apr, ev.Channel, outcome, ev.ActorID)
		gate, _ = e.store.GetGateState(ctx)
		reply = fmt.Sprintf("%s %s (%s)", e.cfg.Identity.ReplyPrefix, outcome.Title, outcome.Status)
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
