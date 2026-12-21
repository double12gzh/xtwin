package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

type menuListItem struct {
	kind       string // approval | task
	approvalID string
	line       string
}

func (m *MenuService) loadOrFetchMenuSnapshot(ctx context.Context) (store.GateState, []store.Approval, []store.Task, uint64, error) {
	reg := m.Registry()
	if snap, rev, ok := reg.loadSnapshot(); ok {
		return snap.gate, snap.approvals, snap.tasks, rev, nil
	}
	_, startRev, _ := reg.loadSnapshot()
	gate, err := m.deps.Store.GetGateState(ctx)
	if err != nil {
		return store.GateState{}, nil, nil, 0, err
	}
	approvals, err := m.deps.Store.ListApprovals(ctx, store.ApprovalPending, 100)
	if err != nil {
		return store.GateState{}, nil, nil, 0, err
	}
	tasks, err := m.deps.Store.ListTasks(ctx, 100)
	if err != nil {
		return store.GateState{}, nil, nil, 0, err
	}
	reg.storeSnapshot(startRev, gate, approvals, tasks)
	return gate, approvals, tasks, reg.Revision(), nil
}

func (m *MenuService) buildMenuProjection(ctx context.Context, channelName string, requestedPage int, banner string) (store.GateState, *MenuCardView, string, error) {
	gate, approvals, tasks, revision, err := m.loadOrFetchMenuSnapshot(ctx)
	if err != nil {
		return store.GateState{}, nil, "", err
	}
	channelNotice := m.probeMenuChannelNotice(ctx, channelName)

	items := make([]menuListItem, 0, len(approvals)+len(tasks))
	for _, apr := range approvals {
		agentLabel := formatMenuAgentLabel(apr.TargetAgent)
		line := fmt.Sprintf("- **%s** · %s", apr.ID, guard.TruncateRunes(apr.Subject, 56))
		if agentLabel != "" {
			line += " · " + agentLabel
		}
		items = append(items, menuListItem{
			kind:       "approval",
			approvalID: apr.ID,
			line:       line,
		})
	}
	for _, t := range tasks {
		if store.IsTerminalTaskStatus(t.Status) || strings.EqualFold(strings.TrimSpace(t.Status), store.ApprovalRejected) {
			continue
		}
		agentLabel := formatMenuAgentLabel(t.AgentName)
		line := fmt.Sprintf("- **%s** (%s) · %s", t.ID, t.Status, guard.TruncateRunes(t.Title, 52))
		if agentLabel != "" {
			line += " · " + agentLabel
		}
		items = append(items, menuListItem{
			kind: "task",
			line: line,
		})
	}

	totalPages := (len(items) + MenuPageSize - 1) / MenuPageSize
	if totalPages < 1 {
		totalPages = 1
	}
	page := requestedPage
	if page < 1 {
		page = 1
	}
	if page > totalPages {
		page = totalPages
	}

	startIdx := (page - 1) * MenuPageSize
	endIdx := startIdx + MenuPageSize
	if startIdx > len(items) {
		startIdx = len(items)
	}
	if endIdx > len(items) {
		endIdx = len(items)
	}
	pageSlice := items[startIdx:endIdx]

	defaultExec := ""
	if m.deps.Cfg != nil {
		defaultExec = m.deps.Cfg.Executor.Type
	}
	activeExec := guard.NonEmpty(gate.ExecutorType, defaultExec)
	radar := guard.NonEmpty(gate.RadarMode, store.RadarModeDMDraft)

	var mdLines []string
	if channelNotice != "" {
		mdLines = append(mdLines, channelNotice, "")
	}
	if strings.TrimSpace(banner) != "" {
		mdLines = append(mdLines, "**Update**: "+strings.TrimSpace(banner), "")
	}
	statusParts := []string{
		fmt.Sprintf("**Gate**: %s", gate.Mode),
		fmt.Sprintf("**Radar**: %s", radar),
		fmt.Sprintf("**Executor**: %s", activeExec),
	}
	if gate.Paused {
		statusParts = append(statusParts, "**Paused**: true")
	}
	mdLines = append(mdLines,
		strings.Join(statusParts, " · "),
		fmt.Sprintf("**Pending Approvals**: %d · **Page**: %d/%d", len(approvals), page, totalPages),
	)
	if len(pageSlice) == 0 {
		mdLines = append(mdLines, "", "_No pending approvals or active tasks._")
	} else {
		mdLines = append(mdLines, "")
		for _, item := range pageSlice {
			mdLines = append(mdLines, item.line)
		}
	}
	if totalPages > 1 {
		mdLines = append(mdLines, "", fmt.Sprintf("Tip: `/menu %d` for another page.", nextMenuPageHint(page, totalPages)))
	}

	reg := m.Registry()
	buttons := make([]MenuButton, 0, 12)

	// 3-state Gate & Radar cycle buttons (Buttons[0], Buttons[1]) + Subpage entries
	nextGate := nextMenuGateMode(gate.Mode)
	nextRadar := nextMenuRadarMode(radar)
	buttons = append(buttons,
		MenuButton{
			Label:    "Gate: " + nextGate,
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentGate, Page: page, Value: nextGate}),
		},
		MenuButton{
			Label:    "Radar: " + nextRadar,
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentRadar, Page: page, Value: nextRadar}),
		},
		MenuButton{
			Label:    "Controls & Agents",
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentControls, Page: page}),
		},
		MenuButton{
			Label:    "Schedules",
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentSchedules, Page: 1}),
		},
		MenuButton{
			Label:    "Approvals",
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentApprovals, Page: 1, Value: encodeApprovalsFilter(store.ApprovalPending, "")}),
		},
	)

	// Per-approval quick-approve & 2-step preview/edit buttons on current page
	aprIdx := 0
	for _, item := range pageSlice {
		if item.kind != "approval" || item.approvalID == "" {
			continue
		}
		aprIdx++
		buttons = append(buttons,
			MenuButton{
				Label:          fmt.Sprintf("Preview #%d", aprIdx),
				IntentID:       reg.Register(MenuIntent{Kind: MenuIntentPreview, TargetKind: menuTargetApproval, Page: page, Value: item.approvalID}),
				PrefixTag:      item.approvalID,
				PrefixTagTheme: "orange",
			},
			MenuButton{
				Label:    "Approve " + item.approvalID,
				IntentID: reg.Register(MenuIntent{Kind: MenuIntentApprove, Page: page, Value: item.approvalID}),
				Primary:  true,
			},
		)
	}

	// Pagination & Help footer links
	if page > 1 {
		buttons = append(buttons, MenuButton{
			Label:    fmt.Sprintf("Prev (%d/%d)", page-1, totalPages),
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentPage, Page: page - 1}),
			Footer:   true,
		})
	}
	if page < totalPages {
		buttons = append(buttons, MenuButton{
			Label:    fmt.Sprintf("Next (%d/%d)", page+1, totalPages),
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentPage, Page: page + 1}),
			Footer:   true,
		})
	}
	buttons = append(buttons, MenuButton{
		Label:    "使用帮助",
		IntentID: reg.Register(MenuIntent{Kind: MenuIntentHelp}),
		Footer:   true,
	})

	title := fmt.Sprintf("%s Control Menu (%d/%d)", m.displayName(), page, totalPages)
	md := strings.Join(mdLines, "\n")
	view := &MenuCardView{
		Revision:   revision,
		Page:       page,
		TotalPages: totalPages,
		Title:      title,
		Markdown:   md,
		Buttons:    buttons,
	}
	reply := fmt.Sprintf("%s Control Menu (Page %d/%d)\n%s", m.replyPrefix(), page, totalPages, md)
	return gate, view, reply, nil
}

func (m *MenuService) buildMenuPreviewProjection(ctx context.Context, channelName string, intent MenuIntent) (*MenuCardView, string, error) {
	reg := m.Registry()
	channelNotice := m.probeMenuChannelNotice(ctx, channelName)
	backPage := intent.Page
	if backPage < 1 {
		backPage = 1
	}

	var (
		title      string
		mdLines    []string
		inputField *MenuInputField
		buttons    []MenuButton
	)
	if channelNotice != "" {
		mdLines = append(mdLines, channelNotice, "")
	}

	switch intent.TargetKind {
	case menuTargetApproval:
		apr, err := m.deps.Store.GetApproval(ctx, intent.Value)
		if err != nil {
			return nil, "", err
		}
		var payload ApprovalPayload
		if strings.TrimSpace(apr.PayloadJSON) != "" {
			_ = json.Unmarshal([]byte(apr.PayloadJSON), &payload)
		}
		title = fmt.Sprintf("Preview Approval | %s", apr.ID)
		mdLines = append(mdLines, FormatApprovalDetailMarkdown(apr, payload)...)

		isDraft := strings.EqualFold(strings.TrimSpace(apr.Kind), store.ApprovalKindDraftReply)
		isPending := strings.EqualFold(strings.TrimSpace(apr.Status), store.ApprovalPending)
		hasTarget := hasExternalReplyTarget(payload)
		if isPending && isDraft && hasTarget && strings.TrimSpace(payload.DraftReply) != "" {
			inputField = &MenuInputField{
				Label:        "Edit Draft Reply",
				DefaultValue: payload.DraftReply,
				LongText:     true,
			}
		}

		buttons = make([]MenuButton, 0, 3)
		if isPending {
			confirmLabel := "Confirm Approve"
			if isDraft {
				if !hasTarget {
					confirmLabel = "Confirm Close"
				} else if strings.TrimSpace(payload.DraftReply) != "" {
					confirmLabel = "Confirm Send"
				}
			}
			buttons = append(buttons,
				MenuButton{
					Label:        confirmLabel,
					IntentID:     reg.Register(MenuIntent{Kind: MenuIntentConfirm, TargetKind: menuTargetApprovalApprove, Page: backPage, Value: apr.ID, SubValue: intent.SubValue}),
					Primary:      true,
					CollectInput: inputField != nil,
				},
				MenuButton{
					Label:    "Confirm Reject",
					IntentID: reg.Register(MenuIntent{Kind: MenuIntentConfirm, TargetKind: menuTargetApprovalReject, Page: backPage, Value: apr.ID, SubValue: intent.SubValue}),
				},
			)
		}
		if strings.HasPrefix(intent.SubValue, approvalsBackPrefix) {
			buttons = append(buttons, MenuButton{
				Label:    "返回审批列表",
				IntentID: reg.Register(MenuIntent{Kind: MenuIntentApprovals, Page: backPage, Value: strings.TrimPrefix(intent.SubValue, approvalsBackPrefix)}),
				Footer:   true,
			})
		} else {
			buttons = append(buttons, MenuButton{
				Label:    "Back to Menu",
				IntentID: reg.Register(MenuIntent{Kind: MenuIntentPage, Page: backPage}),
			})
		}

	case menuTargetScheduleCancel:
		schedStore, ok := m.deps.Store.(store.ScheduledActionStore)
		if !ok || schedStore == nil {
			return nil, "", errcode.ErrConfigInvalid.WithMsg("scheduled actions store is unavailable")
		}
		act, err := schedStore.GetScheduledAction(ctx, intent.Value)
		if err != nil {
			return nil, "", err
		}
		title = fmt.Sprintf("Preview Cancel Schedule | %s", act.ID)
		mdLines = append(mdLines,
			fmt.Sprintf("**Schedule ID**: `%s` (`%s`)", act.ID, act.Status),
			fmt.Sprintf("**Target Agent**: `%s` | **Run At**: `%s`", act.TargetAgent, act.RunAt),
			fmt.Sprintf("**Prompt**: %s", guard.TruncateRunes(act.Prompt, 300)),
			"",
			"Confirm cancelling this pending scheduled action?",
		)
		buttons = []MenuButton{
			{
				Label:    "Confirm Cancel " + act.ID,
				IntentID: reg.Register(MenuIntent{Kind: MenuIntentConfirm, TargetKind: menuTargetScheduleCancel, Page: backPage, Value: act.ID}),
				Primary:  true,
			},
			{
				Label:    "Back to Schedules",
				IntentID: reg.Register(MenuIntent{Kind: MenuIntentSchedules, Page: backPage}),
			},
		}

	case menuTargetGate:
		gs, err := m.deps.Store.GetGateState(ctx)
		if err != nil {
			return nil, "", err
		}
		title = "Preview Gate Change"
		mdLines = append(mdLines,
			fmt.Sprintf("**Current Gate**: `%s` -> **Target**: `%s`", gs.Mode, intent.Value),
			"",
			"Confirm switching workspace approval gate mode?",
		)
		buttons = []MenuButton{
			{
				Label:    "Confirm Gate: " + intent.Value,
				IntentID: reg.Register(MenuIntent{Kind: MenuIntentConfirm, TargetKind: menuTargetGate, Page: backPage, Value: intent.Value, SubValue: intent.SubValue}),
				Primary:  true,
			},
			{
				Label:    "Back to Controls",
				IntentID: reg.Register(MenuIntent{Kind: MenuIntentControls, Page: backPage}),
			},
		}

	case menuTargetRadar:
		gs, err := m.deps.Store.GetGateState(ctx)
		if err != nil {
			return nil, "", err
		}
		title = "Preview Radar Change"
		mdLines = append(mdLines,
			fmt.Sprintf("**Current Radar**: `%s` -> **Target**: `%s`", guard.NonEmpty(gs.RadarMode, store.RadarModeDMDraft), intent.Value),
			"",
			"Confirm switching mention radar mode?",
		)
		buttons = []MenuButton{
			{
				Label:    "Confirm Radar: " + intent.Value,
				IntentID: reg.Register(MenuIntent{Kind: MenuIntentConfirm, TargetKind: menuTargetRadar, Page: backPage, Value: intent.Value, SubValue: intent.SubValue}),
				Primary:  true,
			},
			{
				Label:    "Back to Controls",
				IntentID: reg.Register(MenuIntent{Kind: MenuIntentControls, Page: backPage}),
			},
		}

	case menuTargetAgentMode:
		agentName := strings.TrimSpace(intent.Value)
		curMode := m.resolveAgentAdmissionMode(agentName)
		curLabel := menuAgentModeActive
		nextLabel := menuAgentModeObserve
		if curMode == config.AdmissionModeObserve {
			curLabel = menuAgentModeObserve
			nextLabel = menuAgentModeActive
		}
		title = fmt.Sprintf("Preview Agent Mode | %s", agentName)
		mdLines = append(mdLines,
			fmt.Sprintf("**Agent**: `%s`", agentName),
			fmt.Sprintf("**Admission Mode**: `%s` -> `%s`", curLabel, nextLabel),
			"",
			"Confirm updating per-agent admission mode?",
		)
		buttons = []MenuButton{
			{
				Label:    fmt.Sprintf("Confirm %s: %s", agentName, nextLabel),
				IntentID: reg.Register(MenuIntent{Kind: MenuIntentConfirm, TargetKind: menuTargetAgentMode, Page: backPage, Value: agentName, SubValue: "controls"}),
				Primary:  true,
			},
			{
				Label:    "Back to Controls",
				IntentID: reg.Register(MenuIntent{Kind: MenuIntentControls, Page: backPage}),
			},
		}

	case menuTargetAgentAutoReply:
		agentName := strings.TrimSpace(intent.Value)
		var gs store.GateState
		if m.deps.Store != nil {
			gs, _ = m.deps.Store.GetGateState(ctx)
		}
		curOn, explicit, source := m.resolveAgentAutoReply(ctx, agentName, gs)
		curLabel := menuAutoReplyLabelOFF
		nextLabel := menuAutoReplyLabelON
		if curOn {
			curLabel = menuAutoReplyLabelON
			nextLabel = menuAutoReplyLabelOFF
		}
		srcTag := autoReplySourceDefault
		if explicit {
			srcTag = source
		}
		title = fmt.Sprintf("Preview Agent AutoReply | %s", agentName)
		mdLines = append(mdLines,
			fmt.Sprintf("**Agent**: `%s`", agentName),
			fmt.Sprintf("**AutoReply**: `%s` (%s) -> `%s` (override)", curLabel, srcTag, nextLabel),
			"",
			"Confirm updating per-agent auto_reply runtime override?",
		)
		buttons = []MenuButton{
			{
				Label:    fmt.Sprintf("Confirm %s AutoReply: %s", agentName, nextLabel),
				IntentID: reg.Register(MenuIntent{Kind: MenuIntentConfirm, TargetKind: menuTargetAgentAutoReply, Page: backPage, Value: agentName, SubValue: "controls"}),
				Primary:  true,
			},
			{
				Label:    "Back to Controls",
				IntentID: reg.Register(MenuIntent{Kind: MenuIntentControls, Page: backPage}),
			},
		}

	default:
		return nil, "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported menu preview target %q", intent.TargetKind))
	}

	md := strings.Join(mdLines, "\n")
	view := &MenuCardView{
		Revision:   reg.Revision(),
		Page:       1,
		TotalPages: 1,
		Title:      title,
		Markdown:   md,
		InputField: inputField,
		Buttons:    buttons,
	}
	reply := fmt.Sprintf("%s %s\n%s", m.replyPrefix(), title, md)
	return view, reply, nil
}

func (m *MenuService) buildMenuSchedulesProjection(ctx context.Context, channelName string, requestedPage int, banner string) (*MenuCardView, string, error) {
	reg := m.Registry()
	channelNotice := m.probeMenuChannelNotice(ctx, channelName)

	var actions []store.ScheduledAction
	if schedStore, ok := m.deps.Store.(store.ScheduledActionStore); ok && schedStore != nil {
		list, err := schedStore.ListScheduledActions(ctx, "", 20)
		if err != nil {
			return nil, "", err
		}
		actions = list
	}

	totalPages := (len(actions) + MenuPageSize - 1) / MenuPageSize
	if totalPages < 1 {
		totalPages = 1
	}
	page := requestedPage
	if page < 1 {
		page = 1
	}
	if page > totalPages {
		page = totalPages
	}
	startIdx := (page - 1) * MenuPageSize
	endIdx := startIdx + MenuPageSize
	if endIdx > len(actions) {
		endIdx = len(actions)
	}
	slice := actions[startIdx:endIdx]

	var mdLines []string
	if channelNotice != "" {
		mdLines = append(mdLines, channelNotice, "")
	}
	if strings.TrimSpace(banner) != "" {
		mdLines = append(mdLines, "**Update**: "+strings.TrimSpace(banner), "")
	}
	mdLines = append(mdLines, fmt.Sprintf("**Scheduled Actions**: %d | **Page**: %d/%d", len(actions), page, totalPages))
	if len(slice) == 0 {
		mdLines = append(mdLines, "", "_No scheduled actions found._")
	} else {
		mdLines = append(mdLines, "")
		for _, act := range slice {
			mdLines = append(mdLines, fmt.Sprintf("- [`%s` | %s] `%s` @ `%s` — %s",
				act.ID, act.Status, act.TargetAgent, act.RunAt, guard.TruncateRunes(act.Prompt, 48)))
		}
	}

	buttons := make([]MenuButton, 0, len(slice)+4)
	for _, act := range slice {
		if act.Status != store.ScheduledActionStatusPending {
			continue
		}
		buttons = append(buttons, MenuButton{
			Label:    "Cancel " + act.ID,
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentPreview, TargetKind: menuTargetScheduleCancel, Page: page, Value: act.ID}),
		})
	}
	if page > 1 {
		buttons = append(buttons, MenuButton{
			Label:    fmt.Sprintf("Prev (%d/%d)", page-1, totalPages),
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentSchedules, Page: page - 1}),
		})
	}
	if page < totalPages {
		buttons = append(buttons, MenuButton{
			Label:    fmt.Sprintf("Next (%d/%d)", page+1, totalPages),
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentSchedules, Page: page + 1}),
		})
	}
	buttons = append(buttons, MenuButton{
		Label:    "Back to Menu",
		IntentID: reg.Register(MenuIntent{Kind: MenuIntentPage, Page: 1}),
	})

	title := fmt.Sprintf("%s Scheduled Actions (%d/%d)", m.displayName(), page, totalPages)
	md := strings.Join(mdLines, "\n")
	view := &MenuCardView{
		Revision:   reg.Revision(),
		Page:       page,
		TotalPages: totalPages,
		Title:      title,
		Markdown:   md,
		Buttons:    buttons,
	}
	reply := fmt.Sprintf("%s Scheduled Actions (%d/%d)\n%s", m.replyPrefix(), page, totalPages, md)
	return view, reply, nil
}

func (m *MenuService) buildMenuApprovalsProjection(ctx context.Context, channelName string, filter ApprovalListFilter, banner string) (*MenuCardView, string, error) {
	reg := m.Registry()
	channelNotice := m.probeMenuChannelNotice(ctx, channelName)

	allForStatus, err := m.deps.Store.ListApprovals(ctx, filter.Status, approvalListFetchLimit)
	if err != nil {
		return nil, "", err
	}
	filtered := filterApprovalsByKind(allForStatus, filter.Kind)
	page, totalPages, startIdx, endIdx := normalizeApprovalPage(filter.Page, len(filtered), MenuPageSize)
	slice := filtered[startIdx:endIdx]

	statusLabel := approvalStatusLabel(filter.Status)
	kindFilterLabel := strings.TrimSpace(filter.Kind)
	if kindFilterLabel == "" {
		kindFilterLabel = approvalFilterStatusAll
	}
	encodedFilter := encodeApprovalsFilter(filter.Status, filter.Kind)
	backRef := approvalsBackPrefix + encodedFilter

	var mdLines []string
	if channelNotice != "" {
		mdLines = append(mdLines, channelNotice, "")
	}
	if strings.TrimSpace(banner) != "" {
		mdLines = append(mdLines, "**Update**: "+strings.TrimSpace(banner), "")
	}
	summaryLine := fmt.Sprintf("**Status**: `%s` · **Matching**: %d/%d", statusLabel, len(filtered), len(allForStatus))
	if counts := formatApprovalKindCounts(allForStatus, false); counts != "" {
		summaryLine += fmt.Sprintf(" (%s)", counts)
	}
	mdLines = append(mdLines,
		summaryLine,
		fmt.Sprintf("**Filter**: `%s` · **Page**: %d/%d", kindFilterLabel, page, totalPages),
	)
	if len(slice) == 0 {
		mdLines = append(mdLines, "", "_No matching approvals._")
	} else {
		mdLines = append(mdLines, "")
		for _, apr := range slice {
			line := fmt.Sprintf("- **%s** · `%s`", apr.ID, apr.Kind)
			if filter.Status != store.ApprovalPending {
				line += fmt.Sprintf(" · `%s`", apr.Status)
			}
			if agentLabel := formatMenuAgentLabel(apr.TargetAgent); agentLabel != "" {
				line += " · " + agentLabel
			}
			line += " · " + guard.TruncateRunes(apr.Subject, 52)
			mdLines = append(mdLines, line)
		}
	}
	mdLines = append(mdLines, "", fmt.Sprintf("Tip: `/approvals %s <页码>` 翻页 · `/show <APR-ID>` 看详情", statusLabel))

	bucketSpecs := []struct {
		kind  string
		label string
	}{
		{kind: "", label: "All"},
		{kind: store.ApprovalKindDraftReply, label: "Draft"},
		{kind: store.ApprovalKindTaskDispatch, label: "Task"},
		{kind: approvalKindBucketKB, label: "KB"},
		{kind: store.ApprovalKindToolApproval, label: "Tool"},
		{kind: store.ApprovalKindDecisionGate, label: "Decision"},
	}
	buttons := make([]MenuButton, 0, len(bucketSpecs)+len(slice)+3)
	for _, spec := range bucketSpecs {
		count := len(allForStatus)
		if spec.kind != "" {
			count = len(filterApprovalsByKind(allForStatus, spec.kind))
		}
		isActive := strings.EqualFold(strings.TrimSpace(filter.Kind), spec.kind)
		if spec.kind != "" && count == 0 && !isActive {
			continue
		}
		buttons = append(buttons, MenuButton{
			Label:    fmt.Sprintf("%s (%d)", spec.label, count),
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentApprovals, Page: 1, Value: encodeApprovalsFilter(filter.Status, spec.kind)}),
			Primary:  isActive,
		})
	}
	for _, apr := range slice {
		buttons = append(buttons, MenuButton{
			Label:          "详情",
			IntentID:       reg.Register(MenuIntent{Kind: MenuIntentPreview, TargetKind: menuTargetApproval, Page: page, Value: apr.ID, SubValue: backRef}),
			PrefixTag:      apr.ID,
			PrefixTagTheme: "orange",
		})
	}
	if page > 1 {
		buttons = append(buttons, MenuButton{
			Label:    fmt.Sprintf("Prev (%d/%d)", page-1, totalPages),
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentApprovals, Page: page - 1, Value: encodedFilter}),
			Footer:   true,
		})
	}
	if page < totalPages {
		buttons = append(buttons, MenuButton{
			Label:    fmt.Sprintf("Next (%d/%d)", page+1, totalPages),
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentApprovals, Page: page + 1, Value: encodedFilter}),
			Footer:   true,
		})
	}
	buttons = append(buttons, MenuButton{
		Label:    "返回菜单",
		IntentID: reg.Register(MenuIntent{Kind: MenuIntentPage, Page: 1}),
		Footer:   true,
	})

	title := fmt.Sprintf("%s Approvals (%s) (%d/%d)", m.displayName(), statusLabel, page, totalPages)
	md := strings.Join(mdLines, "\n")
	view := &MenuCardView{
		Revision:   reg.Revision(),
		Page:       page,
		TotalPages: totalPages,
		Title:      title,
		Markdown:   md,
		Buttons:    buttons,
	}
	reply := fmt.Sprintf("%s Approvals (%s, Page %d/%d)\n%s", m.replyPrefix(), statusLabel, page, totalPages, md)
	return view, reply, nil
}

func (m *MenuService) listKnownMenuAgents() []string {
	seen := make(map[string]struct{})
	var names []string
	add := func(name string) {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" {
			return
		}
		low := strings.ToLower(trimmed)
		if _, exists := seen[low]; exists {
			return
		}
		seen[low] = struct{}{}
		names = append(names, trimmed)
	}
	if m.deps.Cfg != nil {
		for k := range m.deps.Cfg.Agents {
			add(k)
		}
		add(m.deps.Cfg.Roles.Default)
		add(m.deps.Cfg.Roles.Coordinator)
	}
	if dp, ok := m.deps.Plugins.(intake.DeclarativeProvider); ok && dp != nil {
		for k := range dp.DeclarativeAgents() {
			add(k)
		}
	}
	sort.Strings(names)
	return names
}

func (m *MenuService) buildMenuControlsProjection(ctx context.Context, channelName string, backPage int, banner string) (*MenuCardView, string, error) {
	reg := m.Registry()
	channelNotice := m.probeMenuChannelNotice(ctx, channelName)
	gs, err := m.deps.Store.GetGateState(ctx)
	if err != nil {
		return nil, "", err
	}
	radar := guard.NonEmpty(gs.RadarMode, store.RadarModeDMDraft)
	agents := m.listKnownMenuAgents()

	var mdLines []string
	if channelNotice != "" {
		mdLines = append(mdLines, channelNotice, "")
	}
	if strings.TrimSpace(banner) != "" {
		mdLines = append(mdLines, "**Update**: "+strings.TrimSpace(banner), "")
	}
	mdLines = append(mdLines,
		fmt.Sprintf("**Gate**: `%s` | **Radar**: `%s`", gs.Mode, radar),
		"",
		"**Agent Admission Modes**:",
	)
	if len(agents) == 0 {
		mdLines = append(mdLines, "- _No agents configured._")
	} else {
		for _, ag := range agents {
			mode := m.resolveAgentAdmissionMode(ag)
			label := menuAgentModeActive
			if mode == config.AdmissionModeObserve {
				label = menuAgentModeObserve
			}
			arOn, arExplicit, arSource := m.resolveAgentAutoReply(ctx, ag, gs)
			arState := menuAutoReplyLabelOFF
			if arOn {
				arState = menuAutoReplyLabelON
			}
			arSrc := "inherit"
			if arExplicit {
				arSrc = arSource
			}
			mdLines = append(mdLines, fmt.Sprintf("- `%s`: `%s` | AutoReply: `%s` (%s)", ag, label, arState, arSrc))
		}
	}

	buttons := make([]MenuButton, 0, 7+2*len(agents))
	for _, gMode := range []string{config.GateAuto, config.GateAutoLowRisk, config.GateAllManual} {
		buttons = append(buttons, MenuButton{
			Label:    "Set Gate: " + gMode,
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentPreview, TargetKind: menuTargetGate, Page: backPage, Value: gMode, SubValue: "controls"}),
			Primary:  gs.Mode == gMode,
		})
	}
	for _, rMode := range []string{store.RadarModeDMDraft, store.RadarModeAutoLowRisk, store.RadarModeOff} {
		buttons = append(buttons, MenuButton{
			Label:    "Set Radar: " + rMode,
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentPreview, TargetKind: menuTargetRadar, Page: backPage, Value: rMode, SubValue: "controls"}),
			Primary:  radar == rMode,
		})
	}
	for _, ag := range agents {
		nextLabel := menuAgentModeObserve
		if m.resolveAgentAdmissionMode(ag) == config.AdmissionModeObserve {
			nextLabel = menuAgentModeActive
		}
		buttons = append(buttons, MenuButton{
			Label:    fmt.Sprintf("%s -> %s", ag, nextLabel),
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentPreview, TargetKind: menuTargetAgentMode, Page: backPage, Value: ag, SubValue: "controls"}),
		})
		arOn, _, _ := m.resolveAgentAutoReply(ctx, ag, gs)
		nextAR := menuAutoReplyLabelON
		if arOn {
			nextAR = menuAutoReplyLabelOFF
		}
		buttons = append(buttons, MenuButton{
			Label:    fmt.Sprintf("%s AutoReply -> %s", ag, nextAR),
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentPreview, TargetKind: menuTargetAgentAutoReply, Page: backPage, Value: ag, SubValue: "controls"}),
		})
	}
	buttons = append(buttons, MenuButton{
		Label:    "Back to Menu",
		IntentID: reg.Register(MenuIntent{Kind: MenuIntentPage, Page: backPage}),
	})

	title := fmt.Sprintf("%s Controls & Agents", m.displayName())
	md := strings.Join(mdLines, "\n")
	view := &MenuCardView{
		Revision:   reg.Revision(),
		Page:       1,
		TotalPages: 1,
		Title:      title,
		Markdown:   md,
		Buttons:    buttons,
	}
	reply := fmt.Sprintf("%s Controls & Agents\n%s", m.replyPrefix(), md)
	return view, reply, nil
}

func nextMenuGateMode(current string) string {
	switch strings.ToUpper(strings.TrimSpace(current)) {
	case config.GateAllManual:
		return config.GateAuto
	case config.GateAuto:
		return config.GateAutoLowRisk
	default:
		return config.GateAllManual
	}
}

func nextMenuRadarMode(current string) string {
	switch strings.ToUpper(strings.TrimSpace(current)) {
	case store.RadarModeDMDraft:
		return store.RadarModeOff
	case store.RadarModeOff:
		return store.RadarModeAutoLowRisk
	default:
		return store.RadarModeDMDraft
	}
}

func formatMenuAgentLabel(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || looksLikeUUID(s) {
		return ""
	}
	return s
}

func looksLikeUUID(s string) bool {
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return false
	}
	for i := 0; i < len(s); i++ {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func nextMenuPageHint(page, total int) int {
	if page < total {
		return page + 1
	}
	return 1
}
