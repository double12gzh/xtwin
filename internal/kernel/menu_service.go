package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// MenuStore defines the minimal persistence contract required by MenuService.
// It is composed from store subdomain interfaces and satisfied by EngineStore.
type MenuStore interface {
	store.GateStore
	store.TaskStore
	store.ApprovalStore
}

// MenuServiceDeps configures an independent MenuService without coupling to *Engine.
type MenuServiceDeps struct {
	Cfg                        *config.Config
	GetCfg                     func() *config.Config
	Store                      MenuStore
	Plugins                    PluginResolver
	GetPlugins                 func() PluginResolver
	Registry                   *MenuIntentRegistry
	HandleAction               func(ctx context.Context, act sdk.ActionEvent) (sdk.ActionOutcome, error)
	RecordAudit                func(ctx context.Context, actor, action, target, status, summary string, durationMS int64)
	ResolveAgentAdmissionMode  func(agentName string) string
	ResolveAgentAutoReply      func(ctx context.Context, agentName string) (allowed bool, explicit bool, source string)
	OnAutoReplyOverrideChanged func(agentName, val string)
	ResolveKnownAgent          func(name string) (string, string, bool)
	UpdateExternalApprovalCard func(ctx context.Context, apr store.Approval, fallbackChannel string, outcome sdk.ActionOutcome, actorID string)
}

// MenuService serves interactive `/menu` and `/help` cards, opaque intent handles,
// short-lived store projection snapshots, and SWR channel health caches independently of Engine.
type MenuService struct {
	mu       sync.RWMutex
	deps     MenuServiceDeps
	registry *MenuIntentRegistry
}

// NewMenuService constructs a MenuService from narrow MenuServiceDeps, guarding typed-nil Store values
// and initializing a default MenuIntentRegistry when Registry is omitted.
func NewMenuService(deps MenuServiceDeps) *MenuService {
	if store.IsNil(deps.Store) {
		deps.Store = nil
	}
	reg := deps.Registry
	if reg == nil {
		reg = NewMenuIntentRegistry()
	}
	if deps.Cfg != nil && strings.TrimSpace(deps.Cfg.Workspace.DataDir) != "" {
		reg.setAgentModesDir(deps.Cfg.Workspace.DataDir)
	}
	return &MenuService{
		deps:     deps,
		registry: reg,
	}
}

// Registry returns the MenuService's MenuIntentRegistry, lazily initializing one if needed.
func (m *MenuService) Registry() *MenuIntentRegistry {
	if m == nil {
		return nil
	}
	cfg := m.currentConfig()
	m.mu.RLock()
	reg := m.registry
	m.mu.RUnlock()
	if reg != nil {
		if cfg != nil && strings.TrimSpace(cfg.Workspace.DataDir) != "" {
			reg.setAgentModesDir(cfg.Workspace.DataDir)
		}
		return reg
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.registry == nil {
		m.registry = NewMenuIntentRegistry()
	}
	if cfg != nil && strings.TrimSpace(cfg.Workspace.DataDir) != "" {
		m.registry.setAgentModesDir(cfg.Workspace.DataDir)
	}
	return m.registry
}

// RegistryIfInitialized returns the MenuIntentRegistry if already created, or nil otherwise.
func (m *MenuService) RegistryIfInitialized() *MenuIntentRegistry {
	if m == nil {
		return nil
	}
	cfg := m.currentConfig()
	m.mu.RLock()
	reg := m.registry
	m.mu.RUnlock()
	if reg != nil && cfg != nil && strings.TrimSpace(cfg.Workspace.DataDir) != "" {
		reg.setAgentModesDir(cfg.Workspace.DataDir)
	}
	return reg
}

func (m *MenuService) currentConfig() *config.Config {
	if m == nil {
		return nil
	}
	if m.deps.GetCfg != nil {
		return m.deps.GetCfg()
	}
	return m.deps.Cfg
}

func (m *MenuService) currentPlugins() PluginResolver {
	if m == nil {
		return nil
	}
	if m.deps.GetPlugins != nil {
		return m.deps.GetPlugins()
	}
	return m.deps.Plugins
}

// MenuRevision returns the MenuService's current monotonic `/menu` projection revision.
func (m *MenuService) MenuRevision() uint64 {
	if m == nil {
		return 0
	}
	return m.Registry().Revision()
}

// InvalidateMenuCache increments MenuService's `/menu` revision and drops any cached snapshot immediately.
func (m *MenuService) InvalidateMenuCache() uint64 {
	if m == nil {
		return 0
	}
	return m.Registry().InvalidateSnapshot()
}

func (m *MenuService) displayName() string {
	if cfg := m.currentConfig(); cfg != nil {
		return guard.NonEmpty(cfg.Identity.DisplayName, "XTwin")
	}
	return "XTwin"
}

func (m *MenuService) replyPrefix() string {
	if cfg := m.currentConfig(); cfg != nil {
		return cfg.Identity.ReplyPrefix
	}
	return ""
}

func (m *MenuService) recordAudit(ctx context.Context, actor, action, target, status, summary string, durationMS int64) {
	if m != nil && m.deps.RecordAudit != nil {
		m.deps.RecordAudit(ctx, actor, action, target, status, summary, durationMS)
	}
}

func (m *MenuService) resolveKnownAgent(name string) (string, string, bool) {
	if m != nil && m.deps.ResolveKnownAgent != nil {
		return m.deps.ResolveKnownAgent(name)
	}
	return "", "", false
}

func (m *MenuService) resolveAgentAdmissionMode(agentName string) string {
	if m != nil && m.deps.ResolveAgentAdmissionMode != nil {
		return m.deps.ResolveAgentAdmissionMode(agentName)
	}
	if reg := m.RegistryIfInitialized(); reg != nil {
		if override := reg.AgentAdmissionMode(agentName); override != "" {
			return override
		}
	}
	var dp intake.DeclarativeProvider
	if m != nil {
		if d, ok := m.currentPlugins().(intake.DeclarativeProvider); ok {
			dp = d
		}
		return intake.ResolveAgentAdmissionMode(m.currentConfig(), dp, agentName)
	}
	return config.AdmissionModeAuto
}

func (m *MenuService) resolveAgentAutoReply(ctx context.Context, agentName string, gate store.GateState) (effectiveOn bool, explicit bool, source string) {
	if m != nil && m.deps.ResolveAgentAutoReply != nil {
		allowed, exp, src := m.deps.ResolveAgentAutoReply(ctx, agentName)
		if exp {
			return allowed, true, src
		}
		return strings.EqualFold(guard.NonEmpty(gate.RadarMode, store.RadarModeDMDraft), store.RadarModeAutoLowRisk), false, autoReplySourceDefault
	}
	if m != nil {
		if ovStore, ok := m.deps.Store.(store.AgentRuntimeOverrideStore); ok && !store.IsNil(ovStore) {
			if ov, found, err := ovStore.GetAgentRuntimeOverride(ctx, agentName); err == nil && found {
				if allowed, exp := ov.AutoReplyPolicy(); exp {
					return allowed, true, autoReplySourceOverride
				}
			}
		}
		if cfg := m.currentConfig(); cfg != nil {
			if _, agCfg, ok := guard.LookupAgentConfigNamedCaseInsensitive(cfg.Agents, agentName); ok {
				if allowed, exp := agCfg.AutoReplyOverride(); exp {
					return allowed, true, autoReplySourceConfig
				}
			}
		}
	}
	return strings.EqualFold(guard.NonEmpty(gate.RadarMode, store.RadarModeDMDraft), store.RadarModeAutoLowRisk), false, autoReplySourceDefault
}

func (m *MenuService) updateExternalApprovalCard(ctx context.Context, apr store.Approval, fallbackChannel string, outcome sdk.ActionOutcome, actorID string) {
	if m != nil && m.deps.UpdateExternalApprovalCard != nil {
		m.deps.UpdateExternalApprovalCard(ctx, apr, fallbackChannel, outcome, actorID)
	}
}

// HandleHelpCard renders the interactive `/help` MenuCardView with quick-navigation buttons.
func (m *MenuService) HandleHelpCard(_ context.Context, ev sdk.Event, route intake.RouteResult, start time.Time) (HandleResult, error) {
	if m == nil {
		return HandleResult{}, errcode.ErrConfigInvalid.WithMsg("menu service is required for /help")
	}
	reg := m.Registry()
	var agentPrefixes []string
	if cfg := m.currentConfig(); cfg != nil {
		for _, agent := range cfg.Agents {
			if p := strings.TrimSpace(agent.RoutePrefix); p != "" {
				agentPrefixes = append(agentPrefixes, p)
			}
		}
	}
	sort.Strings(agentPrefixes)

	mdLines := []string{
		"点击下方入口即可操作，私聊直接发 /智能体前缀 + 内容 即可派发任务。",
		"控制命令：/menu 控制面板 · /status 运行状态 · /digest 待审批汇总",
		"策略切换：/gate 门禁 · /radar 雷达 · /engine 执行器 · /pause · /resume",
		"审批管理：/approvals [类型|状态] [页码] · /show 编号 · /approve 编号 · /reject 编号 · /reply 编号 内容",
		"研发运维：/fix 任务 · /handoff 任务 角色 · /deploy 服务 环境 · /rollback 服务 环境 版本 · /flow status|advance|cancel|worktree-gc",
	}
	if len(agentPrefixes) > 0 {
		mdLines = append(mdLines,
			"可用智能体："+strings.Join(agentPrefixes, " · "),
		)
	}
	md := strings.Join(mdLines, "\n")
	title := fmt.Sprintf("%s 使用帮助", m.displayName())
	buttons := []MenuButton{
		{
			Label:    "打开控制面板",
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentPage, Page: 1}),
			Primary:  true,
		},
		{
			Label:    "待审批列表",
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentApprovals, Page: 1, Value: encodeApprovalsFilter(store.ApprovalPending, "")}),
		},
		{
			Label:    "控制与智能体",
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentControls, Page: 1}),
		},
		{
			Label:    "定时与预约",
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentSchedules, Page: 1}),
		},
		{
			Label:    "返回菜单",
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentPage, Page: 1}),
			Footer:   true,
		},
	}
	view := &MenuCardView{
		Revision:   m.MenuRevision(),
		Page:       1,
		TotalPages: 1,
		Title:      title,
		Markdown:   md,
		Buttons:    buttons,
	}
	return HandleResult{
		RequestID:  ev.RequestID,
		Status:     intake.RouteModeControl,
		Route:      route,
		Reply:      fmt.Sprintf("%s Help\n%s", m.replyPrefix(), md),
		MenuCard:   view,
		DurationMS: time.Since(start).Milliseconds(),
	}, nil
}

// HandleApprovalsCard renders the interactive `/approvals` filterable, paginated MenuCardView.
func (m *MenuService) HandleApprovalsCard(ctx context.Context, ev sdk.Event, route intake.RouteResult, filter ApprovalListFilter, start time.Time) (HandleResult, error) {
	if m == nil || m.deps.Store == nil {
		return HandleResult{}, errcode.ErrConfigInvalid.WithMsg("workspace store is required for /approvals")
	}
	view, reply, err := m.buildMenuApprovalsProjection(ctx, ev.Channel, filter, "")
	if err != nil {
		return HandleResult{}, err
	}
	return HandleResult{
		RequestID:  ev.RequestID,
		Status:     intake.RouteModeControl,
		Route:      route,
		Reply:      reply,
		MenuCard:   view,
		DurationMS: time.Since(start).Milliseconds(),
	}, nil
}

// HandleApprovalDetailCard renders the interactive detail/preview card for `/show <APR-ID>`.
func (m *MenuService) HandleApprovalDetailCard(ctx context.Context, ev sdk.Event, route intake.RouteResult, aprID string, start time.Time) (HandleResult, error) {
	if m == nil || m.deps.Store == nil {
		return HandleResult{}, errcode.ErrConfigInvalid.WithMsg("workspace store is required for /show")
	}
	view, reply, err := m.buildMenuPreviewProjection(ctx, ev.Channel, MenuIntent{
		Kind:       MenuIntentPreview,
		TargetKind: menuTargetApproval,
		Page:       1,
		Value:      strings.TrimSpace(aprID),
		SubValue:   approvalsBackPrefix + encodeApprovalsFilter(store.ApprovalPending, ""),
	})
	if err != nil {
		return HandleResult{}, err
	}
	return HandleResult{
		RequestID:  ev.RequestID,
		Status:     intake.RouteModeControl,
		Route:      route,
		Reply:      reply,
		MenuCard:   view,
		DurationMS: time.Since(start).Milliseconds(),
	}, nil
}

// HandleMenu processes `/menu` page projections and opaque `mnu_*` interactive card callbacks.
func (m *MenuService) HandleMenu(ctx context.Context, ev sdk.Event, route intake.RouteResult, start time.Time) (HandleResult, error) {
	if m == nil || m.deps.Store == nil {
		return HandleResult{}, errcode.ErrConfigInvalid.WithMsg("workspace store is required for /menu")
	}

	arg := strings.TrimSpace(route.Arg)
	if ev.Metadata != nil {
		if metaTok := guard.NonEmpty(ev.Metadata[sdk.MetaKeyMenuIntentID], ev.Metadata[sdk.MetaKeyIntentID]); metaTok != "" {
			arg = metaTok
		}
	}

	page := 1
	statusBanner := ""
	if strings.HasPrefix(arg, "mnu_") {
		intent, ok := m.Registry().Resolve(arg)
		if !ok {
			recoveryView, recoveryReply := m.buildExpiredMenuRecoveryView(ctx, ev.Channel)
			return HandleResult{
				RequestID:  ev.RequestID,
				Status:     intake.RouteModeControl,
				Route:      route,
				Reply:      recoveryReply,
				MenuCard:   recoveryView,
				DurationMS: time.Since(start).Milliseconds(),
			}, errcode.ErrParamInvalid.WithMsg("menu action expired or invalid; run /menu to refresh")
		}
		if intent.Page > 0 {
			page = intent.Page
		}
		switch intent.Kind {
		case MenuIntentHelp:
			return m.HandleHelpCard(ctx, ev, route, start)
		case MenuIntentApprovals:
			status, kind := decodeApprovalsFilter(intent.Value)
			view, reply, aErr := m.buildMenuApprovalsProjection(ctx, ev.Channel, ApprovalListFilter{
				Status: status,
				Kind:   kind,
				Page:   page,
			}, statusBanner)
			if aErr != nil {
				return m.buildMenuErrorResult(ctx, ev, route, page, aErr, start)
			}
			return HandleResult{
				RequestID:  ev.RequestID,
				Status:     intake.RouteModeControl,
				Route:      route,
				Reply:      reply,
				MenuCard:   view,
				DurationMS: time.Since(start).Milliseconds(),
			}, nil
		case MenuIntentPreview:
			view, reply, pErr := m.buildMenuPreviewProjection(ctx, ev.Channel, intent)
			if pErr != nil {
				return m.buildMenuErrorResult(ctx, ev, route, page, pErr, start)
			}
			return HandleResult{
				RequestID:  ev.RequestID,
				Status:     intake.RouteModeControl,
				Route:      route,
				Reply:      reply,
				MenuCard:   view,
				DurationMS: time.Since(start).Milliseconds(),
			}, nil
		case MenuIntentSchedules:
			view, reply, sErr := m.buildMenuSchedulesProjection(ctx, ev.Channel, page, statusBanner)
			if sErr != nil {
				return m.buildMenuErrorResult(ctx, ev, route, page, sErr, start)
			}
			return HandleResult{
				RequestID:  ev.RequestID,
				Status:     intake.RouteModeControl,
				Route:      route,
				Reply:      reply,
				MenuCard:   view,
				DurationMS: time.Since(start).Milliseconds(),
			}, nil
		case MenuIntentControls:
			view, reply, cErr := m.buildMenuControlsProjection(ctx, ev.Channel, page, statusBanner)
			if cErr != nil {
				return m.buildMenuErrorResult(ctx, ev, route, page, cErr, start)
			}
			return HandleResult{
				RequestID:  ev.RequestID,
				Status:     intake.RouteModeControl,
				Route:      route,
				Reply:      reply,
				MenuCard:   view,
				DurationMS: time.Since(start).Milliseconds(),
			}, nil
		default:
			var execErr error
			statusBanner, execErr = m.executeMenuIntent(ctx, ev, intent, start)
			if execErr != nil {
				return m.buildMenuErrorResult(ctx, ev, route, page, execErr, start)
			}
			if intent.Kind == MenuIntentConfirm {
				switch intent.TargetKind {
				case menuTargetApprovalApprove, menuTargetApprovalReject:
					if strings.HasPrefix(intent.SubValue, approvalsBackPrefix) {
						status, kind := decodeApprovalsFilter(strings.TrimPrefix(intent.SubValue, approvalsBackPrefix))
						view, reply, aErr := m.buildMenuApprovalsProjection(ctx, ev.Channel, ApprovalListFilter{
							Status: status,
							Kind:   kind,
							Page:   page,
						}, statusBanner)
						if aErr == nil {
							return HandleResult{
								RequestID:  ev.RequestID,
								Status:     intake.RouteModeControl,
								Route:      route,
								Reply:      reply,
								MenuCard:   view,
								DurationMS: time.Since(start).Milliseconds(),
							}, nil
						}
					}
				case menuTargetScheduleCancel:
					view, reply, sErr := m.buildMenuSchedulesProjection(ctx, ev.Channel, page, statusBanner)
					if sErr == nil {
						return HandleResult{
							RequestID:  ev.RequestID,
							Status:     intake.RouteModeControl,
							Route:      route,
							Reply:      reply,
							MenuCard:   view,
							DurationMS: time.Since(start).Milliseconds(),
						}, nil
					}
				case menuTargetAgentMode, menuTargetAgentAutoReply, menuTargetGate, menuTargetRadar:
					if intent.SubValue == "controls" {
						view, reply, cErr := m.buildMenuControlsProjection(ctx, ev.Channel, page, statusBanner)
						if cErr == nil {
							return HandleResult{
								RequestID:  ev.RequestID,
								Status:     intake.RouteModeControl,
								Route:      route,
								Reply:      reply,
								MenuCard:   view,
								DurationMS: time.Since(start).Milliseconds(),
							}, nil
						}
					}
				}
			}
		}
	} else if arg != "" {
		parsedPage, convErr := strconv.Atoi(arg)
		if convErr != nil || parsedPage < 1 {
			return HandleResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid /menu page %q (expected positive integer)", arg))
		}
		page = parsedPage
	}

	gate, view, reply, err := m.buildMenuProjection(ctx, ev.Channel, page, statusBanner)
	if err != nil {
		return HandleResult{}, err
	}
	return HandleResult{
		RequestID:  ev.RequestID,
		Status:     intake.RouteModeControl,
		Route:      route,
		Reply:      reply,
		GateState:  &gate,
		MenuCard:   view,
		DurationMS: time.Since(start).Milliseconds(),
	}, nil
}

func (m *MenuService) buildMenuErrorResult(ctx context.Context, ev sdk.Event, route intake.RouteResult, page int, execErr error, start time.Time) (HandleResult, error) {
	detail := strings.TrimSpace(logger.RedactSecrets(execErr.Error()))
	if detail == "" {
		detail = "callback execution failed"
	}
	banner := "⚠️ **Action Failed**: " + detail
	gate, view, reply, buildErr := m.buildMenuProjection(ctx, ev.Channel, page, banner)
	if buildErr != nil {
		return HandleResult{}, execErr
	}
	return HandleResult{
		RequestID:  ev.RequestID,
		Status:     intake.RouteModeControl,
		Route:      route,
		Reply:      reply,
		GateState:  &gate,
		MenuCard:   view,
		DurationMS: time.Since(start).Milliseconds(),
	}, execErr
}

func (m *MenuService) buildExpiredMenuRecoveryView(ctx context.Context, channelName string) (*MenuCardView, string) {
	reg := m.Registry()
	refreshTok := reg.Register(MenuIntent{Kind: MenuIntentPage, Page: 1})
	channelNotice := m.probeMenuChannelNotice(ctx, channelName)

	var mdLines []string
	if channelNotice != "" {
		mdLines = append(mdLines, channelNotice, "")
	}
	mdLines = append(mdLines,
		"⚠️ **菜单已过期 (Menu Expired)**",
		"",
		"当前菜单按钮已失效或服务已重启，请点击下方「🔄 刷新菜单」按钮或重新发送 `/menu`。",
	)
	md := strings.Join(mdLines, "\n")
	title := fmt.Sprintf("%s Control Menu (Expired)", m.displayName())
	view := &MenuCardView{
		Revision:   reg.Revision(),
		Page:       1,
		TotalPages: 1,
		Title:      title,
		Markdown:   md,
		Buttons: []MenuButton{
			{
				Label:    "🔄 刷新菜单",
				IntentID: refreshTok,
				Primary:  true,
			},
		},
	}
	reply := fmt.Sprintf("%s Control Menu (Expired)\n%s", m.replyPrefix(), md)
	return view, reply
}

func resolveMenuApproveActionVerb(apr store.Approval, editedReply string) (string, error) {
	if !strings.EqualFold(strings.TrimSpace(apr.Kind), store.ApprovalKindDraftReply) {
		return sdk.ApprovalActionApprove, nil
	}
	var payload ApprovalPayload
	if strings.TrimSpace(apr.PayloadJSON) != "" {
		_ = json.Unmarshal([]byte(apr.PayloadJSON), &payload)
	}
	if !hasExternalReplyTarget(payload) && strings.TrimSpace(editedReply) == "" {
		return sdk.ApprovalActionAckClose, nil
	}
	if strings.TrimSpace(editedReply) != "" || strings.TrimSpace(payload.DraftReply) != "" {
		return actionSendDraftReply, nil
	}
	return sdk.ApprovalActionConvertDraftToTask, nil
}

func extractEditedDraftFromEvent(ev sdk.Event) string {
	if ev.Metadata == nil {
		return ""
	}
	return strings.TrimSpace(guard.NonEmpty(ev.Metadata[sdk.MetaKeyEditedDraftReply], ev.Metadata[sdk.MetaKeyContextValue]))
}

func (m *MenuService) executeMenuIntent(ctx context.Context, ev sdk.Event, intent MenuIntent, start time.Time) (string, error) {
	switch intent.Kind {
	case MenuIntentPage:
		return "", nil
	case MenuIntentGate:
		gs, err := m.deps.Store.SetGateMode(ctx, intent.Value, ev.ActorID)
		if err != nil {
			return "", err
		}
		m.InvalidateMenuCache()
		msg := fmt.Sprintf("Gate updated to %s.", gs.Mode)
		m.recordAudit(ctx, ev.ActorID, "menu.set_gate", gs.Mode, "ok", msg, time.Since(start).Milliseconds())
		return msg, nil
	case MenuIntentRadar:
		gs, err := m.deps.Store.SetRadarMode(ctx, intent.Value, ev.ActorID)
		if err != nil {
			return "", err
		}
		m.InvalidateMenuCache()
		msg := fmt.Sprintf("Radar updated to %s.", gs.RadarMode)
		m.recordAudit(ctx, ev.ActorID, "menu.set_radar", gs.RadarMode, "ok", msg, time.Since(start).Milliseconds())
		return msg, nil
	case MenuIntentApprove:
		if m.deps.HandleAction == nil {
			return "", errcode.ErrConfigInvalid.WithMsg("approval action handler is unavailable")
		}
		apr, err := m.deps.Store.GetApproval(ctx, intent.Value)
		if err != nil {
			return "", err
		}
		editedReply := extractEditedDraftFromEvent(ev)
		actName, err := resolveMenuApproveActionVerb(apr, editedReply)
		if err != nil {
			return "", err
		}
		outcome, err := m.deps.HandleAction(ctx, sdk.ActionEvent{
			ApprovalID:       intent.Value,
			Action:           actName,
			ActorID:          ev.ActorID,
			Channel:          ev.Channel,
			ThreadID:         ev.ThreadID,
			EditedDraftReply: editedReply,
		})
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Approval %s: %s.", intent.Value, outcome.Status), nil
	case MenuIntentConfirm:
		return m.executeMenuConfirmIntent(ctx, ev, intent, start)
	default:
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported menu intent %q", intent.Kind))
	}
}

func (m *MenuService) executeMenuConfirmIntent(ctx context.Context, ev sdk.Event, intent MenuIntent, start time.Time) (string, error) {
	switch intent.TargetKind {
	case menuTargetApprovalApprove:
		if m.deps.HandleAction == nil {
			return "", errcode.ErrConfigInvalid.WithMsg("approval action handler is unavailable")
		}
		apr, err := m.deps.Store.GetApproval(ctx, intent.Value)
		if err != nil {
			return "", err
		}
		editedReply := extractEditedDraftFromEvent(ev)
		actName, err := resolveMenuApproveActionVerb(apr, editedReply)
		if err != nil {
			return "", err
		}
		outcome, err := m.deps.HandleAction(ctx, sdk.ActionEvent{
			ApprovalID:       intent.Value,
			Action:           actName,
			ActorID:          ev.ActorID,
			Channel:          ev.Channel,
			ThreadID:         ev.ThreadID,
			EditedDraftReply: editedReply,
		})
		if err != nil {
			return "", err
		}
		m.updateExternalApprovalCard(ctx, apr, ev.Channel, outcome, ev.ActorID)
		return fmt.Sprintf("Approval %s: %s.", intent.Value, outcome.Status), nil

	case menuTargetApprovalReject:
		if m.deps.HandleAction == nil {
			return "", errcode.ErrConfigInvalid.WithMsg("approval action handler is unavailable")
		}
		apr, err := m.deps.Store.GetApproval(ctx, intent.Value)
		if err != nil {
			return "", err
		}
		outcome, err := m.deps.HandleAction(ctx, sdk.ActionEvent{
			ApprovalID: intent.Value,
			Action:     sdk.ApprovalActionReject,
			ActorID:    ev.ActorID,
			Channel:    ev.Channel,
			ThreadID:   ev.ThreadID,
		})
		if err != nil {
			return "", err
		}
		m.updateExternalApprovalCard(ctx, apr, ev.Channel, outcome, ev.ActorID)
		return fmt.Sprintf("Approval %s: %s.", intent.Value, outcome.Status), nil

	case menuTargetScheduleCancel:
		schedStore, ok := m.deps.Store.(store.ScheduledActionStore)
		if !ok || schedStore == nil {
			return "", errcode.ErrConfigInvalid.WithMsg("scheduled actions store is unavailable")
		}
		cancelled, err := schedStore.CancelScheduledAction(ctx, intent.Value, ev.ActorID)
		if err != nil {
			return "", err
		}
		m.InvalidateMenuCache()
		msg := fmt.Sprintf("Scheduled action %s cancelled (%s).", cancelled.ID, cancelled.TargetAgent)
		m.recordAudit(ctx, ev.ActorID, "menu.cancel_schedule", cancelled.ID, "ok", msg, time.Since(start).Milliseconds())
		return msg, nil

	case menuTargetGate:
		gs, err := m.deps.Store.SetGateMode(ctx, intent.Value, ev.ActorID)
		if err != nil {
			return "", err
		}
		m.InvalidateMenuCache()
		msg := fmt.Sprintf("Gate updated to %s.", gs.Mode)
		m.recordAudit(ctx, ev.ActorID, "menu.set_gate", gs.Mode, "ok", msg, time.Since(start).Milliseconds())
		return msg, nil

	case menuTargetRadar:
		gs, err := m.deps.Store.SetRadarMode(ctx, intent.Value, ev.ActorID)
		if err != nil {
			return "", err
		}
		m.InvalidateMenuCache()
		msg := fmt.Sprintf("Radar updated to %s.", gs.RadarMode)
		m.recordAudit(ctx, ev.ActorID, "menu.set_radar", gs.RadarMode, "ok", msg, time.Since(start).Milliseconds())
		return msg, nil

	case menuTargetAgentMode:
		agentName := strings.TrimSpace(intent.Value)
		canonical, _, ok := m.resolveKnownAgent(agentName)
		if ok {
			agentName = canonical
		}
		if agentName == "" {
			return "", errcode.ErrParamMissing.WithMsg("agent name is required")
		}
		nextMode := config.AdmissionModeObserve
		if strings.EqualFold(m.resolveAgentAdmissionMode(agentName), config.AdmissionModeObserve) {
			nextMode = config.AdmissionModeAuto
		}
		applied, err := m.Registry().SetAgentAdmissionMode(agentName, nextMode)
		if err != nil {
			return "", err
		}
		m.InvalidateMenuCache()
		displayMode := menuAgentModeActive
		if applied == config.AdmissionModeObserve {
			displayMode = menuAgentModeObserve
		}
		msg := fmt.Sprintf("Agent %s switched to %s (%s).", agentName, displayMode, applied)
		m.recordAudit(ctx, ev.ActorID, "menu.set_agent_mode", agentName, "ok", msg, time.Since(start).Milliseconds())
		return msg, nil

	case menuTargetAgentAutoReply:
		agentName := strings.TrimSpace(intent.Value)
		if canonical, _, ok := m.resolveKnownAgent(agentName); ok {
			agentName = canonical
		}
		if agentName == "" {
			return "", errcode.ErrParamMissing.WithMsg("agent name is required")
		}
		ovStore, ok := m.deps.Store.(store.AgentRuntimeOverrideStore)
		if !ok || store.IsNil(ovStore) {
			return "", errcode.ErrConfigInvalid.WithMsg("agent runtime override store is unavailable")
		}
		gs, _ := m.deps.Store.GetGateState(ctx)
		curOn, _, _ := m.resolveAgentAutoReply(ctx, agentName, gs)
		nextVal := store.AutoReplyOverrideTrue
		nextLabel := menuAutoReplyLabelON
		if curOn {
			nextVal = store.AutoReplyOverrideFalse
			nextLabel = menuAutoReplyLabelOFF
		}
		if _, err := ovStore.SetAgentAutoReplyOverride(ctx, agentName, nextVal, ev.ActorID); err != nil {
			return "", err
		}
		if m.deps.OnAutoReplyOverrideChanged != nil {
			m.deps.OnAutoReplyOverrideChanged(agentName, nextVal)
		}
		m.InvalidateMenuCache()
		msg := fmt.Sprintf("Agent %s auto_reply set to %s (override).", agentName, nextLabel)
		m.recordAudit(ctx, ev.ActorID, "menu.set_agent_autoreply", agentName, "ok", msg, time.Since(start).Milliseconds())
		return msg, nil

	default:
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported menu confirm target %q", intent.TargetKind))
	}
}

func (m *MenuService) resolveOriginatingMenuChannel(ctx context.Context, channelName string) sdk.Channel {
	target := strings.TrimSpace(channelName)
	if ctxCh := sourceChannelFromContext(ctx); ctxCh != nil {
		if target == "" || strings.EqualFold(ctxCh.Name(), target) {
			return ctxCh
		}
	}
	if target == "" || m == nil {
		return nil
	}
	cp, ok := m.currentPlugins().(ChannelProvider)
	if !ok || cp == nil {
		return nil
	}
	for _, ch := range cp.Channels() {
		if ch != nil && strings.EqualFold(ch.Name(), target) {
			return ch
		}
	}
	return nil
}

// RefreshMenuHealth probes each channel's Health(ctx) under menuHealthProbeTimeout and updates
// MenuService's in-memory SWR health snapshot cache. Intended to run from background daemon loops,
// never synchronously on the `/menu` render hot path.
func (m *MenuService) RefreshMenuHealth(ctx context.Context, channels ...sdk.Channel) {
	if m == nil || ctx == nil {
		return
	}
	if len(channels) == 0 {
		if cp, ok := m.currentPlugins().(ChannelProvider); ok && cp != nil {
			channels = cp.Channels()
		}
	}
	reg := m.Registry()
	for _, ch := range channels {
		if ch == nil {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(ch.Name()))
		if name == "" {
			continue
		}
		hCtx, cancel := context.WithTimeout(ctx, menuHealthProbeTimeout)
		rep := ch.Health(hCtx)
		cancel()
		reg.setHealthSnapshot(name, rep)
	}
}

// StartMenuHealthRefresher runs an immediate background channel health refresh and continues
// refreshing every interval until ctx is canceled.
func (m *MenuService) StartMenuHealthRefresher(ctx context.Context, channels []sdk.Channel, interval time.Duration) {
	if m == nil || ctx == nil {
		return
	}
	if interval <= 0 {
		interval = DefaultMenuHealthRefreshInterval
	}
	m.RefreshMenuHealth(ctx, channels...)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.RefreshMenuHealth(ctx, channels...)
		}
	}
}

func (m *MenuService) triggerAsyncMenuHealthRefresh(ctx context.Context, channelKey string, ch sdk.Channel) {
	if m == nil || ch == nil {
		return
	}
	reg := m.Registry()
	if !reg.tryBeginHealthRefresh(channelKey) {
		return
	}
	baseCtx := context.WithoutCancel(ctx)
	go func() {
		defer reg.endHealthRefresh(channelKey)
		probeCtx, cancel := context.WithTimeout(baseCtx, menuHealthProbeTimeout)
		defer cancel()
		rep := ch.Health(probeCtx)
		reg.setHealthSnapshot(channelKey, rep)
	}()
}

// probeMenuChannelNotice reads ONLY in-memory SWR health snapshots and atomic Stream connectivity
// without ever blocking `/menu` rendering on a synchronous ch.Health(ctx) child subprocess.
func (m *MenuService) probeMenuChannelNotice(ctx context.Context, channelName string) string {
	ch := m.resolveOriginatingMenuChannel(ctx, channelName)
	reg := m.Registry()

	var notices []string
	if sdk.ResolveChannelCapabilities(ch).SupportsStreamStatus {
		if ssc, ok := ch.(StreamStatusChannel); ok && !ssc.IsStreamConnected() {
			notices = append(notices, "stream disconnected (card callbacks may be delayed; use /status, /approve, /reject, /reply)")
		}
	}

	key := strings.ToLower(strings.TrimSpace(channelName))
	if key == "" && ch != nil {
		key = strings.ToLower(strings.TrimSpace(ch.Name()))
	}
	if key != "" {
		snap, stale := reg.healthSnapshot(key)
		if snap.hasValue && (snap.report.State == sdk.HealthWarning || snap.report.State == sdk.HealthDanger) {
			detail := strings.TrimSpace(logger.RedactSecrets(snap.report.Detail))
			if detail == "" {
				detail = string(snap.report.State)
			}
			notices = append(notices, detail)
		}
		if stale && ch != nil {
			m.triggerAsyncMenuHealthRefresh(ctx, key, ch)
		}
	}

	if len(notices) == 0 {
		return ""
	}
	return "> ⚠️ **Channel Notice**: " + strings.Join(notices, " | ")
}
