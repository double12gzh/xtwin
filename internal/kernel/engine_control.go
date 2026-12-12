package kernel

import (
	"context"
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

func (e *Engine) handleControl(ctx context.Context, ev sdk.Event, route intake.RouteResult, start time.Time) (HandleResult, error) {
	authorized := e.Radar().IsConfiguredOwner(ev.ActorID) ||
		(IsTrustedControlPlane(ctx) && strings.TrimSpace(ev.ActorID) != "" && (ev.Channel == guard.ControlChannelWeb || ev.Channel == guard.ControlChannelCLI))
	if !authorized && (route.Action == intake.ActionUnsubscribe || route.Action == intake.ActionStop) {
		authorized = e.canThreadParticipantRevokeSubscription(ctx, ev)
	}
	if route.Action != intake.ActionStatus && route.Action != intake.ActionHelp && !authorized {
		e.recordAudit(ctx, ev.ActorID, "control."+route.Action, "gate", "denied", "unauthorized operator", time.Since(start).Milliseconds())
		return HandleResult{}, errcode.ErrUnauthorized
	}

	var (
		gate  store.GateState
		reply string
		err   error
	)
	switch route.Action {
	case intake.ActionStatus:
		gate, err = e.store.GetGateState(ctx)
		if err != nil {
			return HandleResult{}, err
		}
		activeExec := guard.NonEmpty(gate.ExecutorType, e.cfg.Executor.Type)
		radar := guard.NonEmpty(gate.RadarMode, store.RadarModeDMDraft)
		reply = fmt.Sprintf("%s gate=%s paused=%v executor=%s radar=%s", e.cfg.Identity.ReplyPrefix, gate.Mode, gate.Paused, activeExec, radar)
	case intake.ActionHelp:
		if authorized && ev.Channel != guard.ControlChannelCLI && ev.Channel != guard.ControlChannelWeb {
			if _, isIC := e.Radar().ResolveChannelWithContext(ctx, ev.Channel).(sdk.InteractiveChannel); isIC {
				return e.Menu().HandleHelpCard(ctx, ev, route, start)
			}
		}
		routes := e.formattedAgentRoutes()
		reply = fmt.Sprintf(
			"%s commands:\n"+
				"- `/menu` / `/help` — interactive control menu\n"+
				"- `/status` | `/digest` | `/pause` | `/resume` | `/reset` | `/unsubscribe` | `/stop`\n"+
				"- `/approve <APR-ID>` | `/reject <APR-ID>` | `/reply <APR-ID> <text>` | `/edit <APR-ID> <reply>`\n"+
				"- `/gate <AUTO|AUTO_LOW_RISK|ALL_MANUAL>` | `/radar <DM_DRAFT|AUTO_LOW_RISK|OFF>` | `/engine <name>`\n"+
				"- `/remember <note>`%s",
			e.cfg.Identity.ReplyPrefix,
			strings.Replace(routes, " | agents: ", "\n- agents: ", 1),
		)
	case intake.ActionMenu:
		return e.Menu().HandleMenu(ctx, ev, route, start)
	case intake.ActionDigest:
		if e.store != nil {
			gate, _ = e.store.GetGateState(ctx)
		}
		reply, _, err = BuildApprovalDigest(ctx, e.cfg.Identity.ReplyPrefix, e.store)
		if err != nil {
			return HandleResult{}, err
		}
	case intake.ActionGateSet:
		gate, err = e.store.SetGateMode(ctx, route.GateMode, ev.ActorID)
		if err != nil {
			return HandleResult{}, err
		}
		e.InvalidateMenuCache()
		reply = fmt.Sprintf("%s gate mode updated to %s", e.cfg.Identity.ReplyPrefix, gate.Mode)
		e.recordAudit(ctx, ev.ActorID, "gate.set_mode", gate.Mode, "ok", reply, time.Since(start).Milliseconds())
		e.NotifyPolicyChanged(ctx, "gate.set_mode")
	case intake.ActionEngineSet:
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
	case intake.ActionRadarSet:
		gate, err = e.store.SetRadarMode(ctx, route.RadarMode, ev.ActorID)
		if err != nil {
			return HandleResult{}, err
		}
		e.InvalidateMenuCache()
		reply = fmt.Sprintf("%s mention radar mode updated to %s", e.cfg.Identity.ReplyPrefix, gate.RadarMode)
		e.recordAudit(ctx, ev.ActorID, "gate.set_radar", gate.RadarMode, "ok", reply, time.Since(start).Milliseconds())
		e.NotifyPolicyChanged(ctx, "gate.set_radar")
	case intake.ActionPause:
		gate, err = e.setWorkspacePaused(ctx, true, ev.ActorID)
		if err != nil {
			return HandleResult{}, err
		}
		e.InvalidateMenuCache()
		reply = fmt.Sprintf("%s workspace paused", e.cfg.Identity.ReplyPrefix)
		e.recordAudit(ctx, ev.ActorID, "gate.pause", "workspace", "ok", reply, time.Since(start).Milliseconds())
	case intake.ActionResume:
		gate, err = e.setWorkspacePaused(ctx, false, ev.ActorID)
		if err != nil {
			return HandleResult{}, err
		}
		e.InvalidateMenuCache()
		reply = fmt.Sprintf("%s workspace resumed", e.cfg.Identity.ReplyPrefix)
		e.recordAudit(ctx, ev.ActorID, "gate.resume", "workspace", "ok", reply, time.Since(start).Milliseconds())
	case intake.ActionReset:
		var cleared int64
		if e.store != nil {
			var resetErr error
			cleared, resetErr = e.store.DeleteSessionsByThread(ctx, guard.NonEmpty(ev.Channel, "default"), ev.ThreadID)
			if resetErr != nil {
				return HandleResult{}, resetErr
			}
			gate, _ = e.store.GetGateState(ctx)
		}
		if cleared > 0 {
			reply = fmt.Sprintf("%s cleared %d active session(s) for this thread; next message starts fresh", e.cfg.Identity.ReplyPrefix, cleared)
		} else {
			reply = fmt.Sprintf("%s no active session found for this thread; next message starts fresh", e.cfg.Identity.ReplyPrefix)
		}
		e.recordAudit(ctx, ev.ActorID, "session.reset", guard.NonEmpty(ev.ThreadID, "thread"), "ok", reply, time.Since(start).Milliseconds())
	case intake.ActionRemember:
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
			CreatedBy:    guard.NonEmpty(ev.ActorID, "remember"),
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
			e.cfg.Identity.ReplyPrefix, draftRes.DraftID, draftRes.DraftRelPath, draftRes.TargetRelPath, guard.NonEmpty(draftRes.ApprovalID, "-"), overlapNote)
		e.recordAudit(ctx, ev.ActorID, "kb.remember", draftRes.DraftID, "ok", reply, time.Since(start).Milliseconds())
	case intake.ActionEditDraft:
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
		outcome, actErr := e.HandleAction(ctx, sdk.ActionEvent{
			ApprovalID:       apr.ID,
			Action:           actionSendDraftReply,
			ActorID:          ev.ActorID,
			Channel:          ev.Channel,
			ThreadID:         ev.ThreadID,
			EditedDraftReply: revisedText,
			Metadata:         trustedControlMeta(ctx, ev),
		})
		if actErr != nil {
			return HandleResult{}, actErr
		}
		e.updateExternalApprovalCard(ctx, apr, ev.Channel, outcome, ev.ActorID)
		gate, _ = e.store.GetGateState(ctx)
		reply = fmt.Sprintf("%s %s (%s)", e.cfg.Identity.ReplyPrefix, outcome.Title, outcome.Status)
	case intake.ActionApprove:
		if e.store == nil {
			return HandleResult{}, errcode.ErrConfigInvalid.WithMsg("workspace store is required for /approve")
		}
		aprID := e.resolveControlApprovalID(ctx, ev, route.Arg)
		if aprID == "" {
			return HandleResult{}, errcode.ErrParamInvalid.WithMsg("usage: /approve <APR-ID> [optional edited reply]")
		}
		apr, getErr := e.store.GetApproval(ctx, aprID)
		if getErr != nil {
			return HandleResult{}, getErr
		}
		actName, err := resolveMenuApproveActionVerb(apr, strings.TrimSpace(route.Body))
		if err != nil {
			return HandleResult{}, err
		}
		outcome, actErr := e.HandleAction(ctx, sdk.ActionEvent{
			ApprovalID:       apr.ID,
			Action:           actName,
			ActorID:          ev.ActorID,
			Channel:          ev.Channel,
			ThreadID:         ev.ThreadID,
			EditedDraftReply: strings.TrimSpace(route.Body),
			Metadata:         trustedControlMeta(ctx, ev),
		})
		if actErr != nil {
			return HandleResult{}, actErr
		}
		e.updateExternalApprovalCard(ctx, apr, ev.Channel, outcome, ev.ActorID)
		gate, _ = e.store.GetGateState(ctx)
		reply = fmt.Sprintf("%s %s (%s)", e.cfg.Identity.ReplyPrefix, outcome.Title, outcome.Status)
	case intake.ActionReject:
		if e.store == nil {
			return HandleResult{}, errcode.ErrConfigInvalid.WithMsg("workspace store is required for /reject")
		}
		aprID := e.resolveControlApprovalID(ctx, ev, route.Arg)
		if aprID == "" {
			return HandleResult{}, errcode.ErrParamInvalid.WithMsg("usage: /reject <APR-ID> [reason]")
		}
		apr, getErr := e.store.GetApproval(ctx, aprID)
		if getErr != nil {
			return HandleResult{}, getErr
		}
		outcome, actErr := e.HandleAction(ctx, sdk.ActionEvent{
			ApprovalID: apr.ID,
			Action:     sdk.ApprovalActionReject,
			ActorID:    ev.ActorID,
			Channel:    ev.Channel,
			ThreadID:   ev.ThreadID,
			Metadata:   trustedControlMeta(ctx, ev),
		})
		if actErr != nil {
			return HandleResult{}, actErr
		}
		e.updateExternalApprovalCard(ctx, apr, ev.Channel, outcome, ev.ActorID)
		gate, _ = e.store.GetGateState(ctx)
		reply = fmt.Sprintf("%s %s (%s)", e.cfg.Identity.ReplyPrefix, outcome.Title, outcome.Status)
	case intake.ActionReply:
		if e.store == nil {
			return HandleResult{}, errcode.ErrConfigInvalid.WithMsg("workspace store is required for /reply")
		}
		aprID, replyText := e.resolveReplyControlTarget(ctx, ev, route)
		if aprID == "" {
			return HandleResult{}, errcode.ErrParamInvalid.WithMsg("usage: /reply <APR-ID> <reply text>")
		}
		apr, getErr := e.store.GetApproval(ctx, aprID)
		if getErr != nil {
			return HandleResult{}, getErr
		}
		if !strings.EqualFold(strings.TrimSpace(apr.Kind), store.ApprovalKindDraftReply) {
			return HandleResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("approval %s has kind %q; /reply only supports %s", apr.ID, apr.Kind, store.ApprovalKindDraftReply))
		}
		outcome, actErr := e.HandleAction(ctx, sdk.ActionEvent{
			ApprovalID:       apr.ID,
			Action:           actionSendDraftReply,
			ActorID:          ev.ActorID,
			Channel:          ev.Channel,
			ThreadID:         ev.ThreadID,
			EditedDraftReply: replyText,
			Metadata:         trustedControlMeta(ctx, ev),
		})
		if actErr != nil {
			return HandleResult{}, actErr
		}
		e.updateExternalApprovalCard(ctx, apr, ev.Channel, outcome, ev.ActorID)
		gate, _ = e.store.GetGateState(ctx)
		reply = fmt.Sprintf("%s %s (%s)", e.cfg.Identity.ReplyPrefix, outcome.Title, outcome.Status)
	case intake.ActionUnsubscribe:
		removed, unsubErr := e.unsubscribeThreadControl(ctx, ev, route.Arg)
		if unsubErr != nil {
			return HandleResult{}, unsubErr
		}
		if e.store != nil {
			gate, _ = e.store.GetGateState(ctx)
		}
		if removed > 0 {
			reply = fmt.Sprintf("%s unsubscribed thread %s (%d subscription(s) removed); future messages will use normal gating", e.cfg.Identity.ReplyPrefix, guard.NonEmpty(ev.ThreadID, "-"), removed)
		} else {
			reply = fmt.Sprintf("%s no active subscription found for thread %s", e.cfg.Identity.ReplyPrefix, guard.NonEmpty(ev.ThreadID, "-"))
		}
		e.recordAudit(ctx, ev.ActorID, "subscription.unsubscribe", guard.NonEmpty(ev.ThreadID, "thread"), "ok", reply, time.Since(start).Milliseconds())
	case intake.ActionStop:
		stopped, stopErr := e.stopThreadSubscriptionsControl(ctx, ev, route.Arg)
		if stopErr != nil {
			return HandleResult{}, stopErr
		}
		if e.store != nil {
			gate, _ = e.store.GetGateState(ctx)
		}
		if stopped > 0 {
			reply = fmt.Sprintf("%s permanently stopped auto-continuation for thread %s (%d subscription(s) revoked)", e.cfg.Identity.ReplyPrefix, guard.NonEmpty(ev.ThreadID, "-"), stopped)
		} else {
			reply = fmt.Sprintf("%s no active subscription found to stop for thread %s", e.cfg.Identity.ReplyPrefix, guard.NonEmpty(ev.ThreadID, "-"))
		}
		e.recordAudit(ctx, ev.ActorID, "subscription.stop", guard.NonEmpty(ev.ThreadID, "thread"), "ok", reply, time.Since(start).Milliseconds())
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
