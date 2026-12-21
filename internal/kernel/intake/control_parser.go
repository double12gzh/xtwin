package intake

import (
	"regexp"
	"strings"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

var (
	reStatus       = regexp.MustCompile(`(?i)^/status$`)
	reHelp         = regexp.MustCompile(`(?i)^/help$`)
	reDigest       = regexp.MustCompile(`(?i)^/digest(?:\s+(.*))?$`)
	reApprovals    = regexp.MustCompile(`(?i)^/(?:approvals|apr|list)(?:\s+(.*))?$`)
	reApprovalShow = regexp.MustCompile(`(?i)^/(?:approval|show)(?:\s+(\S+))?$`)
	reMenu         = regexp.MustCompile(`(?i)^/menu(?:\s+(\S+))?$`)
	reGate         = regexp.MustCompile(`(?i)^/gate(?:\s+(\S+))?$`)
	reEngine       = regexp.MustCompile(`(?i)^/(?:engine|executor)(?:\s+(\S+))?$`)
	reRadar        = regexp.MustCompile(`(?i)^/radar(?:\s+(\S+))?$`)
	reAutoReply    = regexp.MustCompile(`(?i)^/autoreply(?:\s+(\S+)(?:\s+(\S+))?)?$`)
	rePause        = regexp.MustCompile(`(?i)^/pause$`)
	reResume       = regexp.MustCompile(`(?i)^/resume$`)
	reReset        = regexp.MustCompile(`(?i)^/(?:reset|new)$`)
	reRemember     = regexp.MustCompile(`(?is)^/remember(?:\s+(.*))?$`)
	reEditDraft    = regexp.MustCompile(`(?is)^/edit(?:\s+(\S+)(?:\s+(.*))?)?$`)
	reApprove      = regexp.MustCompile(`(?is)^/approve(?:\s+(\S+)(?:\s+(.*))?)?$`)
	reReject       = regexp.MustCompile(`(?is)^/reject(?:\s+(\S+)(?:\s+(.*))?)?$`)
	reReply        = regexp.MustCompile(`(?is)^/reply(?:\s+(.*))?$`)
	reFix          = regexp.MustCompile(`(?is)^/fix(?:\s+(.*))?$`)
	reHandoff      = regexp.MustCompile(`(?is)^/handoff(?:\s+(.*))?$`)
	reDeploy       = regexp.MustCompile(`(?is)^/deploy(?:\s+(.*))?$`)
	reRollback     = regexp.MustCompile(`(?is)^/rollback(?:\s+(.*))?$`)
	reFlow         = regexp.MustCompile(`(?is)^/flow(?:\s+(.*))?$`)
	reUnsubscribe  = regexp.MustCompile(`(?i)^/unsubscribe(?:\s+(\S+))?$`)
	reStop         = regexp.MustCompile(`(?i)^/stop(?:\s+(\S+))?$`)
	reAbort        = regexp.MustCompile(`(?i)^/abort(?:\s+(\S+))?$`)
	// ReApprovalID matches approval IDs such as APR-123 or WS-APR-123 in control and quote commands.
	ReApprovalID   = regexp.MustCompile(`(?i)\b((?:[A-Z0-9]+-)?APR-[A-Z0-9_-]+)\b`)
	reDMQuoteReply = regexp.MustCompile(`(?is)^(?:回复|reply)\s*[:：]\s*(.+)$`)

	gateAliases = map[string]string{
		"auto":          config.GateAuto,
		"off":           config.GateAuto,
		"auto_low":      config.GateAutoLowRisk,
		"auto_low_risk": config.GateAutoLowRisk,
		"low":           config.GateAutoLowRisk,
		"all_manual":    config.GateAllManual,
		"manual":        config.GateAllManual,
		"on":            config.GateAllManual,
	}

	radarAliases = map[string]string{
		"off":           store.RadarModeOff,
		"on":            store.RadarModeDMDraft,
		"dm_draft":      store.RadarModeDMDraft,
		"draft":         store.RadarModeDMDraft,
		"auto_low":      store.RadarModeAutoLowRisk,
		"auto_low_risk": store.RadarModeAutoLowRisk,
		"auto_fix_pr":   store.RadarModeAutoLowRisk,
	}
)

func parseControlWithTable(cleaned string) (RouteResult, bool) {
	if reStatus.MatchString(cleaned) {
		return RouteResult{Mode: RouteModeControl, Action: ActionStatus, Cleaned: cleaned}, true
	}
	if reHelp.MatchString(cleaned) {
		return RouteResult{Mode: RouteModeControl, Action: ActionHelp, Cleaned: cleaned}, true
	}
	if m := reDigest.FindStringSubmatch(cleaned); len(m) > 0 {
		body := strings.TrimSpace(m[1])
		arg := ""
		if fields := strings.Fields(body); len(fields) > 0 {
			arg = fields[0]
		}
		return RouteResult{Mode: RouteModeControl, Action: ActionDigest, Arg: arg, Body: body, Cleaned: cleaned}, true
	}
	if m := reApprovals.FindStringSubmatch(cleaned); len(m) > 0 {
		body := strings.TrimSpace(m[1])
		arg := ""
		if fields := strings.Fields(body); len(fields) > 0 {
			arg = fields[0]
		}
		return RouteResult{Mode: RouteModeControl, Action: ActionApprovals, Arg: arg, Body: body, Cleaned: cleaned}, true
	}
	if m := reApprovalShow.FindStringSubmatch(cleaned); len(m) > 0 {
		arg := strings.TrimSpace(m[1])
		return RouteResult{Mode: RouteModeControl, Action: ActionApprovalShow, Arg: arg, Body: arg, Cleaned: cleaned}, true
	}
	if m := reMenu.FindStringSubmatch(cleaned); len(m) > 0 {
		arg := strings.TrimSpace(m[1])
		return RouteResult{Mode: RouteModeControl, Action: ActionMenu, Arg: arg, Body: arg, Cleaned: cleaned}, true
	}
	if rePause.MatchString(cleaned) {
		return RouteResult{Mode: RouteModeControl, Action: ActionPause, Cleaned: cleaned}, true
	}
	if reResume.MatchString(cleaned) {
		return RouteResult{Mode: RouteModeControl, Action: ActionResume, Cleaned: cleaned}, true
	}
	if reReset.MatchString(cleaned) {
		return RouteResult{Mode: RouteModeControl, Action: ActionReset, Cleaned: cleaned}, true
	}
	if m := reRemember.FindStringSubmatch(cleaned); len(m) > 0 {
		return RouteResult{
			Mode:    RouteModeControl,
			Action:  ActionRemember,
			Body:    strings.TrimSpace(m[1]),
			Cleaned: cleaned,
		}, true
	}
	if m := reEditDraft.FindStringSubmatch(cleaned); len(m) > 0 {
		return RouteResult{
			Mode:    RouteModeControl,
			Action:  ActionEditDraft,
			Arg:     strings.TrimSpace(m[1]),
			Body:    strings.TrimSpace(m[2]),
			Cleaned: cleaned,
		}, true
	}
	if m := reApprove.FindStringSubmatch(cleaned); len(m) > 0 {
		return RouteResult{
			Mode:    RouteModeControl,
			Action:  ActionApprove,
			Arg:     strings.TrimSpace(m[1]),
			Body:    strings.TrimSpace(m[2]),
			Cleaned: cleaned,
		}, true
	}
	if m := reReject.FindStringSubmatch(cleaned); len(m) > 0 {
		return RouteResult{
			Mode:    RouteModeControl,
			Action:  ActionReject,
			Arg:     strings.TrimSpace(m[1]),
			Body:    strings.TrimSpace(m[2]),
			Cleaned: cleaned,
		}, true
	}
	if m := reReply.FindStringSubmatch(cleaned); len(m) > 0 {
		return RouteResult{
			Mode:    RouteModeControl,
			Action:  ActionReply,
			Body:    strings.TrimSpace(m[1]),
			Cleaned: cleaned,
		}, true
	}
	for _, spec := range []struct {
		re     *regexp.Regexp
		action string
	}{
		{re: reFix, action: ActionFix},
		{re: reHandoff, action: ActionHandoff},
		{re: reDeploy, action: ActionDeploy},
		{re: reRollback, action: ActionRollback},
		{re: reFlow, action: ActionFlow},
	} {
		if m := spec.re.FindStringSubmatch(cleaned); len(m) > 0 {
			body := strings.TrimSpace(m[1])
			arg := ""
			if fields := strings.Fields(body); len(fields) > 0 {
				arg = fields[0]
			}
			return RouteResult{
				Mode:    RouteModeControl,
				Action:  spec.action,
				Arg:     arg,
				Body:    body,
				Cleaned: cleaned,
			}, true
		}
	}
	if m := reUnsubscribe.FindStringSubmatch(cleaned); len(m) > 0 {
		return RouteResult{
			Mode:    RouteModeControl,
			Action:  ActionUnsubscribe,
			Arg:     strings.TrimSpace(m[1]),
			Cleaned: cleaned,
		}, true
	}
	if m := reStop.FindStringSubmatch(cleaned); len(m) > 0 {
		return RouteResult{
			Mode:    RouteModeControl,
			Action:  ActionStop,
			Arg:     strings.TrimSpace(m[1]),
			Cleaned: cleaned,
		}, true
	}
	if m := reAbort.FindStringSubmatch(cleaned); len(m) > 0 {
		return RouteResult{
			Mode:    RouteModeControl,
			Action:  ActionAbort,
			Arg:     strings.TrimSpace(m[1]),
			Cleaned: cleaned,
		}, true
	}
	if m := reGate.FindStringSubmatch(cleaned); len(m) > 0 {
		sub := strings.ToLower(strings.TrimSpace(m[1]))
		if isStatusSubcommand(sub) {
			return RouteResult{Mode: RouteModeControl, Action: ActionStatus, Cleaned: cleaned}, true
		}
		if resolved, ok := gateAliases[sub]; ok {
			return RouteResult{Mode: RouteModeControl, Action: ActionGateSet, GateMode: resolved, Cleaned: cleaned}, true
		}
		return RouteResult{Mode: RouteModeControl, Action: ActionInvalid, Arg: sub, Cleaned: cleaned}, true
	}
	if m := reEngine.FindStringSubmatch(cleaned); len(m) > 0 {
		sub := strings.ToLower(strings.TrimSpace(m[1]))
		if isStatusSubcommand(sub) {
			return RouteResult{Mode: RouteModeControl, Action: ActionStatus, Cleaned: cleaned}, true
		}
		return RouteResult{Mode: RouteModeControl, Action: ActionEngineSet, ExecutorType: sub, Cleaned: cleaned}, true
	}
	if m := reRadar.FindStringSubmatch(cleaned); len(m) > 0 {
		sub := strings.ToLower(strings.TrimSpace(m[1]))
		if isStatusSubcommand(sub) {
			return RouteResult{Mode: RouteModeControl, Action: ActionStatus, Cleaned: cleaned}, true
		}
		if resolved, ok := radarAliases[sub]; ok {
			return RouteResult{Mode: RouteModeControl, Action: ActionRadarSet, RadarMode: resolved, Cleaned: cleaned}, true
		}
		return RouteResult{Mode: RouteModeControl, Action: ActionInvalid, Arg: sub, Cleaned: cleaned}, true
	}
	if m := reAutoReply.FindStringSubmatch(cleaned); len(m) > 0 {
		arg1 := strings.TrimSpace(m[1])
		arg2 := strings.ToLower(strings.TrimSpace(m[2]))
		if isStatusSubcommand(strings.ToLower(arg1)) && arg2 == "" {
			return RouteResult{Mode: RouteModeControl, Action: ActionAutoReplySet, Arg: ActionStatus, Cleaned: cleaned}, true
		}
		if arg2 == "" || isStatusSubcommand(arg2) {
			return RouteResult{Mode: RouteModeControl, Action: ActionAutoReplySet, AgentName: arg1, Arg: ActionStatus, Cleaned: cleaned}, true
		}
		if norm, ok := store.NormalizeAutoReplyOverride(arg2); ok {
			val := norm
			if val == store.AutoReplyOverrideInherit {
				val = "inherit"
			}
			return RouteResult{Mode: RouteModeControl, Action: ActionAutoReplySet, AgentName: arg1, Arg: val, Cleaned: cleaned}, true
		}
		return RouteResult{Mode: RouteModeControl, Action: ActionInvalid, Arg: arg2, Cleaned: cleaned}, true
	}
	return RouteResult{}, false
}

func isStatusSubcommand(sub string) bool {
	return sub == "" || sub == ActionStatus || sub == "get"
}

// IsDirectMessageEvent reports whether ev originates from a 1:1 direct message surface.
func IsDirectMessageEvent(ev sdk.Event) bool {
	return isDirectMessageEvent(ev)
}

func isDirectMessageEvent(ev sdk.Event) bool {
	if strings.HasPrefix(strings.TrimSpace(ev.ThreadID), "dm:") {
		return true
	}
	if ev.Metadata != nil && strings.EqualFold(strings.TrimSpace(ev.Metadata[sdk.MetaKeyChatType]), sdk.ChatTypeDirect) {
		return true
	}
	return false
}

func parseDMQuoteQuickApproval(ev sdk.Event, utterance, quoted string) (RouteResult, bool) {
	if !isDirectMessageEvent(ev) {
		return RouteResult{}, false
	}
	aprID := ""
	if ev.Metadata != nil {
		aprID = strings.TrimSpace(ev.Metadata[sdk.MetaKeyApprovalID])
	}
	if aprID == "" && strings.TrimSpace(quoted) != "" {
		if m := ReApprovalID.FindStringSubmatch(quoted); len(m) > 1 {
			aprID = strings.TrimSpace(m[1])
		}
	}
	if aprID == "" {
		return RouteResult{}, false
	}

	if m := reDMQuoteReply.FindStringSubmatch(strings.TrimSpace(utterance)); len(m) > 1 {
		body := strings.TrimSpace(m[1])
		if body != "" {
			return RouteResult{
				Mode:   RouteModeControl,
				Action: ActionReply,
				Arg:    aprID,
				Body:   body,
			}, true
		}
	}

	norm := NormalizeAckText(strings.TrimSpace(utterance))
	if norm == "ye"+"s" {
		return RouteResult{
			Mode:   RouteModeControl,
			Action: ActionApprove,
			Arg:    aprID,
		}, true
	}
	switch norm {
	case "approve", "approved", "ok", "okay", "yep", "lgtm", "send",
		"通过", "同意", "确认", "批准", "放行", "发送", "发", "结单", "确认结单", "好", "好的", "可以", "✅", "👍":
		return RouteResult{
			Mode:   RouteModeControl,
			Action: ActionApprove,
			Arg:    aprID,
		}, true
	case sdk.ApprovalActionReject, "rejected", "no", "deny", "ignore", "cancel",
		"拒绝", "驳回", "忽略", "取消", "不发", "❌", "👎":
		return RouteResult{
			Mode:   RouteModeControl,
			Action: ActionReject,
			Arg:    aprID,
		}, true
	default:
		trimmedUtterance := strings.TrimSpace(utterance)
		if trimmedUtterance != "" && (strings.Contains(quoted, "Decision Gate") ||
			(ev.Metadata != nil && strings.EqualFold(strings.TrimSpace(ev.Metadata["approval_kind"]), store.ApprovalKindDecisionGate))) {
			return RouteResult{
				Mode:   RouteModeControl,
				Action: ActionDecisionReply,
				Arg:    aprID,
				Body:   trimmedUtterance,
			}, true
		}
		return RouteResult{}, false
	}
}
