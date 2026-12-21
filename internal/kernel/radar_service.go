package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// RadarServiceStore defines the minimal persistence contract required by RadarService.
// It is composed from store subdomain interfaces and satisfied by EngineStore.
type RadarServiceStore interface {
	store.GateStore
	store.TaskStore
	store.ApprovalStore
}

// RadarServiceDeps configures an independent RadarService without coupling to *Engine.
type RadarServiceDeps struct {
	Cfg                          *config.Config
	GetCfg                       func() *config.Config
	Store                        RadarServiceStore
	Router                       *intake.Router
	Admission                    *intake.AdmissionFilter
	GetAdmission                 func() *intake.AdmissionFilter
	Outbox                       *execrt.EffectRunner
	ResolveChannel               func(preferred string) sdk.Channel
	RouteEvent                   func(ev sdk.Event) intake.RouteMatch
	RequestApproval              func(ctx context.Context, kind, targetAgent, subject string, payload ApprovalPayload, channel, threadID string) (store.Approval, error)
	MintActionConfirmURL         func(apr store.Approval) string
	SendApprovalCardWithOutbox   func(ctx context.Context, targetCh sdk.InteractiveChannel, threadID string, card sdk.ApprovalCard) (string, error)
	FindActiveThreadExternalTask func(ctx context.Context, channel, threadID, agentName string) (store.Task, asyncDispatchContext, bool)
	CloseAndSyncExternalTask     func(ctx context.Context, taskID, externalID, reason, actorID string)
	RecordAudit                  func(ctx context.Context, actor, action, target, status, summary string, durationMS int64)
	InvalidateMenuCache          func() uint64
}

// RadarService encapsulates mention-radar interception, owner DM card delivery,
// passive group owner auto-resolution, followup watermarks, and task SLA alert evaluation.
type RadarService struct {
	deps RadarServiceDeps
}

// NewRadarService constructs a RadarService from narrow RadarServiceDeps,
// guarding typed-nil Store values safely.
func NewRadarService(deps RadarServiceDeps) *RadarService {
	if store.IsNil(deps.Store) {
		deps.Store = nil
	}
	return &RadarService{deps: deps}
}

func (r *RadarService) currentConfig() *config.Config {
	if r == nil {
		return nil
	}
	if r.deps.GetCfg != nil {
		return r.deps.GetCfg()
	}
	return r.deps.Cfg
}

func (r *RadarService) currentAdmission() *intake.AdmissionFilter {
	if r == nil {
		return nil
	}
	if r.deps.GetAdmission != nil {
		return r.deps.GetAdmission()
	}
	return r.deps.Admission
}

func (r *RadarService) recordAudit(ctx context.Context, actor, action, target, status, summary string, durationMS int64) {
	if r != nil && r.deps.RecordAudit != nil {
		r.deps.RecordAudit(ctx, actor, action, target, status, summary, durationMS)
	}
}

func (r *RadarService) routeEvent(ev sdk.Event) intake.RouteMatch {
	if r != nil && r.deps.RouteEvent != nil {
		return r.deps.RouteEvent(ev)
	}
	if r != nil && r.deps.Router != nil {
		return r.deps.Router.RouteEvent(ev)
	}
	return (&intake.Router{}).RouteEvent(ev)
}

func (r *RadarService) mintActionConfirmURL(apr store.Approval) string {
	if r != nil && r.deps.MintActionConfirmURL != nil {
		return r.deps.MintActionConfirmURL(apr)
	}
	return ""
}

// ResolveChannelWithContext resolves preferred channel from dependencies or falls back to
// the originating sdk.Channel attached via WithSourceChannel.
func (r *RadarService) ResolveChannelWithContext(ctx context.Context, preferred string) sdk.Channel {
	if r != nil && r.deps.ResolveChannel != nil {
		if ch := r.deps.ResolveChannel(preferred); ch != nil {
			return ch
		}
	}
	if ctxCh := sourceChannelFromContext(ctx); ctxCh != nil {
		if preferred == "" || strings.EqualFold(ctxCh.Name(), preferred) {
			return ctxCh
		}
		return ctxCh
	}
	return nil
}

// IsConfiguredOwner reports whether actorID matches a configured workspace owner in Gate.OwnerIDs.
func (r *RadarService) IsConfiguredOwner(actorID string) bool {
	cfg := r.currentConfig()
	if cfg == nil || len(cfg.Gate.OwnerIDs) == 0 {
		return false
	}
	trimmed := strings.TrimSpace(actorID)
	if trimmed == "" {
		return false
	}
	for _, id := range cfg.Gate.OwnerIDs {
		if strings.TrimSpace(id) == trimmed {
			return true
		}
	}
	return false
}

// HasOwnerDMTarget reports whether an owner DM destination (OwnerDMThreadID or OwnerIDs) is configured.
func (r *RadarService) HasOwnerDMTarget() bool {
	cfg := r.currentConfig()
	if cfg == nil {
		return false
	}
	if strings.TrimSpace(cfg.Gate.OwnerDMThreadID) != "" {
		return true
	}
	for _, id := range cfg.Gate.OwnerIDs {
		if strings.TrimSpace(id) != "" {
			return true
		}
	}
	return false
}

// ResolveOwnerDMThread resolves the target owner DM thread ID for channelName.
func (r *RadarService) ResolveOwnerDMThread(ctx context.Context, channelName string) string {
	cfg := r.currentConfig()
	if cfg == nil {
		return ""
	}
	if explicit := strings.TrimSpace(cfg.Gate.OwnerDMThreadID); explicit != "" {
		return explicit
	}
	ch := r.ResolveChannelWithContext(ctx, channelName)
	dm, _ := channelAsOwnerDM(ch)
	for _, id := range cfg.Gate.OwnerIDs {
		ownerID := strings.TrimSpace(id)
		if ownerID == "" {
			continue
		}
		if dm != nil {
			if tid, ok := dm.OwnerDMThreadID(ownerID); ok {
				return tid
			}
		}
		return ownerID
	}
	if dm != nil {
		return strings.TrimSpace(dm.DefaultThreadID())
	}
	return ""
}

// IsBotAddressedInGroup reports whether a group event explicitly addresses the bot or an agent.
func (r *RadarService) IsBotAddressedInGroup(ev sdk.Event, route intake.RouteResult) bool {
	if route.Mode == intake.RouteModeControl || route.Prefix != "" || route.MatchedLayer == intake.MatchedLayerMentionAlias {
		return true
	}
	if ev.Metadata != nil {
		switch strings.ToLower(strings.TrimSpace(ev.Metadata[sdk.MetaKeyBotAddressed])) {
		case guard.MetaFlagTrue:
			return true
		case "false":
			return false
		}
	}
	if adm := r.currentAdmission(); adm != nil {
		if adm.HasExplicitAgentMention(ev.Text) {
			return true
		}
		if ev.Metadata != nil && adm.HasExplicitAgentMention(ev.Metadata[sdk.MetaKeyMentionedNames]) {
			return true
		}
	}
	return false
}

// ShouldInterceptIntoDMDraft determines whether a group or comment event should be held
// as an owner DM draft_reply approval instead of auto-replying in the source thread.
func (r *RadarService) ShouldInterceptIntoDMDraft(ev sdk.Event, route intake.RouteResult, gate store.GateState, meta map[string]string) bool {
	if r == nil || !r.HasOwnerDMTarget() {
		return false
	}
	isSource, sourceKind := isRadarInterceptSource(ev)
	if !isSource {
		return false
	}
	if r.IsConfiguredOwner(ev.ActorID) {
		return false
	}
	if meta != nil && strings.EqualFold(strings.TrimSpace(meta[guard.MetaKeyIntent]), guard.IntentDecision) {
		return true
	}
	if r.deps.Router != nil {
		if allowed, explicit := r.deps.Router.AgentAutoReplyPolicy(route.AgentName); explicit {
			return !allowed
		}
	}
	radarMode := strings.ToUpper(strings.TrimSpace(guard.NonEmpty(gate.RadarMode, store.RadarModeDMDraft)))
	if radarMode != store.RadarModeDMDraft {
		return false
	}
	if cfg := r.currentConfig(); cfg != nil && strings.EqualFold(strings.TrimSpace(cfg.Preset), "solo") {
		explicitDM := strings.TrimSpace(cfg.Gate.OwnerDMThreadID) != ""
		explicitRadarToggle := strings.TrimSpace(gate.UpdatedBy) != "" && !strings.EqualFold(strings.TrimSpace(gate.UpdatedBy), "init")
		isDocComment := sourceKind == sdk.SourceKindDocComment || sourceKind == sdk.SourceKindCommentMention
		if !explicitDM && !explicitRadarToggle && !isDocComment {
			return false
		}
	}
	return true
}

// ShouldSkipRadarGroupProgress reports whether channel progress indicators should be suppressed
// because the event will be intercepted into a DM draft or ignored as unaddressed owner group chat.
func (r *RadarService) ShouldSkipRadarGroupProgress(ctx context.Context, ev sdk.Event) bool {
	if r.currentConfig() == nil {
		return false
	}
	route := r.routeEvent(ev)
	if ev.Metadata != nil && strings.EqualFold(strings.TrimSpace(ev.Metadata[sdk.MetaKeyChatType]), sdk.ChatTypeGroup) {
		if r.IsConfiguredOwner(ev.ActorID) && !r.IsBotAddressedInGroup(ev, route) {
			return true
		}
	}
	if !r.HasOwnerDMTarget() {
		return false
	}
	isSource, _ := isRadarInterceptSource(ev)
	if !isSource {
		return false
	}
	if r.IsConfiguredOwner(ev.ActorID) {
		return false
	}
	if r.deps.Store == nil {
		return r.ShouldInterceptIntoDMDraft(ev, route, store.GateState{RadarMode: store.RadarModeDMDraft}, ev.Metadata)
	}
	qCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	gs, err := r.deps.Store.GetGateState(qCtx)
	if err != nil {
		return false
	}
	return r.ShouldInterceptIntoDMDraft(ev, route, gs, ev.Metadata)
}

// HasOwnerPreemptedThread checks whether any configured owner has already replied or reacted
// in the target group thread since `since`, allowing auto-reply paths to stay silent.
func (r *RadarService) HasOwnerPreemptedThread(
	ctx context.Context,
	ch sdk.Channel,
	threadID, sourceMsgID string,
	since time.Time,
) (bool, string) {
	if r == nil || ch == nil {
		return false, ""
	}
	tid := strings.TrimSpace(threadID)
	if tid == "" || strings.HasPrefix(tid, "dm:") {
		return false, ""
	}
	cfg := r.currentConfig()
	if cfg == nil || len(cfg.Gate.OwnerIDs) == 0 {
		return false, ""
	}
	reader, ok := ch.(sdk.ThreadActivityReader)
	if !ok {
		return false, ""
	}
	if since.IsZero() {
		since = time.Now().UTC().Add(-15 * time.Minute)
	}
	qCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	active, actor, err := reader.HasActorActivitySince(qCtx, tid, strings.TrimSpace(sourceMsgID), since, cfg.Gate.OwnerIDs)
	if err != nil {
		logger.Warn(ctx, "pre-send owner activity check failed (fail-open)",
			zap.String("channel", ch.Name()),
			zap.String("thread_id", tid),
			zap.String("error", logger.RedactSecrets(err.Error())),
		)
		return false, ""
	}
	return active, strings.TrimSpace(actor)
}

const (
	autoReplySourceOverride = "override"
	autoReplySourceConfig   = "config"
	autoReplySourceDefault  = "default"
)

// ResolveAgentAutoReplyPolicy resolves effective per-agent auto_reply policy from persisted
// runtime overrides first, falling back to router/static config.yaml settings.
func (r *RadarService) ResolveAgentAutoReplyPolicy(ctx context.Context, agentName string) (allowed bool, explicit bool, source string) {
	if r == nil || strings.TrimSpace(agentName) == "" {
		return false, false, autoReplySourceDefault
	}
	if ctx != nil {
		if ovStore, ok := r.deps.Store.(store.AgentRuntimeOverrideStore); ok && !store.IsNil(ovStore) {
			qCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			ov, found, err := ovStore.GetAgentRuntimeOverride(qCtx, agentName)
			cancel()
			if err == nil && found {
				if ovAllowed, ovExplicit := ov.AutoReplyPolicy(); ovExplicit {
					return ovAllowed, true, autoReplySourceOverride
				}
			}
		}
	}
	if r.deps.Router != nil {
		if allowed, explicit := r.deps.Router.AgentAutoReplyPolicy(agentName); explicit {
			return allowed, true, autoReplySourceConfig
		}
	}
	if cfg := r.currentConfig(); cfg != nil {
		if _, agCfg, ok := guard.LookupAgentConfigNamedCaseInsensitive(cfg.Agents, agentName); ok {
			if allowed, explicit := agCfg.AutoReplyOverride(); explicit {
				return allowed, true, autoReplySourceConfig
			}
		}
	}
	return false, false, autoReplySourceDefault
}

// ShouldAutoReplyAsyncCompletion determines whether an async tracker completion should auto-reply
// directly to the originating group thread rather than holding as an owner DM draft_reply approval.
func (r *RadarService) ShouldAutoReplyAsyncCompletion(
	agentName string,
	gate store.GateState,
	sourceChatID, sourceKind, intent string,
) bool {
	if r == nil || gate.Paused {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(gate.Mode), config.GateAllManual) {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(intent), guard.IntentDecision) {
		return false
	}
	tid := strings.TrimSpace(sourceChatID)
	if tid == "" || strings.HasPrefix(tid, "dm:") {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(sourceKind), sdk.ChatTypeDirect) {
		return false
	}
	if cfg := r.currentConfig(); cfg != nil {
		ownerDM := strings.TrimSpace(cfg.Gate.OwnerDMThreadID)
		if ownerDM != "" && (tid == ownerDM || tid == strings.TrimPrefix(ownerDM, "dm:")) {
			return false
		}
	}
	if r.deps.Router != nil {
		if allowed, explicit := r.deps.Router.AgentAutoReplyPolicy(agentName); explicit {
			return allowed
		}
	}
	radarMode := strings.ToUpper(strings.TrimSpace(guard.NonEmpty(gate.RadarMode, store.RadarModeDMDraft)))
	return radarMode == store.RadarModeAutoLowRisk
}

// InterceptRadarDMDraft queues a pending draft_reply approval, delivers its owner DM card,
// records an audit entry, and suppresses any reply in the source thread.
func (r *RadarService) InterceptRadarDMDraft(
	ctx context.Context,
	ev sdk.Event,
	route intake.RouteResult,
	gate store.GateState,
	dispRes sdk.DispatchResult,
	draftOutput string,
	meta map[string]string,
	start time.Time,
) (HandleResult, error) {
	if r == nil || r.deps.RequestApproval == nil {
		return HandleResult{}, errcode.ErrConfigInvalid.WithMsg("radar service RequestApproval is required")
	}
	_, sourceKind := isRadarInterceptSource(ev)
	dmThread := r.ResolveOwnerDMThread(ctx, ev.Channel)
	subject := guard.TruncateRunes(guard.NonEmpty(route.Body, ev.Text), 120)
	if subject == "" {
		subject = fmt.Sprintf("Draft reply for %s", guard.NonEmpty(ev.ThreadID, ev.Channel))
	}

	isDecision := meta != nil && strings.EqualFold(strings.TrimSpace(meta[guard.MetaKeyIntent]), guard.IntentDecision)
	codeTarget := route.AgentName
	triageTarget := route.AgentName
	if cfg := r.currentConfig(); cfg != nil {
		if agCfg, ok := guard.LookupAgentConfigCaseInsensitive(cfg.Agents, route.AgentName); ok {
			codeTarget = guard.NonEmpty(strings.TrimSpace(agCfg.DecisionCodeTarget), codeTarget)
			triageTarget = guard.NonEmpty(strings.TrimSpace(agCfg.DecisionTriageTarget), triageTarget)
		}
	}
	aprKind := store.ApprovalKindDraftReply
	if isDecision {
		aprKind = store.ApprovalKindDecisionGate
	}

	payload := ApprovalPayload{
		TaskID:              meta[sdk.MetaKeyTaskID],
		SourceKind:          sourceKind,
		SourceChatID:        ev.ThreadID,
		SourceMessageID:     meta[sdk.MetaKeyMessageID],
		FileToken:           meta["file_token"],
		FileType:            meta["file_type"],
		CommentID:           meta["comment_id"],
		SourceURL:           meta[sdk.MetaKeySourceURL],
		OriginalText:        ev.Text,
		DraftReply:          draftOutput,
		Question:            strings.TrimSpace(meta["llm_reason"]),
		DecisionCodeAgent:   codeTarget,
		DecisionTriageAgent: triageTarget,
		Metadata:            meta,
	}
	apr, err := r.deps.RequestApproval(ctx, aprKind, route.AgentName, subject, payload, ev.Channel, dmThread)
	if err != nil {
		return HandleResult{}, err
	}

	r.DeliverRadarDraftCard(ctx, &apr, payload, dmThread)

	durationMS := time.Since(start).Milliseconds()
	r.recordAudit(
		ctx,
		ev.ActorID,
		"radar.dm_draft",
		apr.ID,
		metricStatusPendingApproval,
		fmt.Sprintf("queued DM draft %s from %s -> %s", apr.ID, guard.NonEmpty(ev.ThreadID, sourceKind), dmThread),
		durationMS,
	)

	return HandleResult{
		RequestID:           ev.RequestID,
		Status:              metricStatusPendingApproval,
		Route:               route,
		Reply:               "",
		SuppressSourceReply: true,
		Dispatch:            &dispRes,
		GateState:           &gate,
		Approval:            &apr,
		DurationMS:          durationMS,
	}, nil
}

// DeliverRadarDraftCard sends an interactive draft approval card (or plain-text fallback notice)
// to the owner DM thread and persists the resulting external_ref when available.
func (r *RadarService) DeliverRadarDraftCard(ctx context.Context, apr *store.Approval, payload ApprovalPayload, dmThread string) {
	if r == nil || apr == nil || strings.TrimSpace(dmThread) == "" {
		return
	}
	ch := r.ResolveChannelWithContext(ctx, apr.Channel)
	if ch == nil {
		return
	}

	confirmURL := r.mintActionConfirmURL(*apr)
	cardMeta := map[string]string{}
	if payload.SourceKind != "" {
		cardMeta[sdk.MetaKeySourceKind] = payload.SourceKind
	}
	if payload.SourceURL != "" {
		cardMeta[sdk.MetaKeySourceURL] = payload.SourceURL
	}
	if payload.OriginalText != "" {
		cardMeta["original_text"] = payload.OriginalText
	}
	if payload.SourceChatID != "" {
		cardMeta[sdk.MetaKeySourceChatID] = payload.SourceChatID
	}
	if strings.TrimSpace(payload.Question) != "" {
		cardMeta["question"] = strings.TrimSpace(payload.Question)
	}
	if confirmURL != "" {
		cardMeta[sdk.MetaKeyConfirmURL] = confirmURL
	}
	hasReplyTarget := hasExternalReplyTarget(payload)
	cardMeta[sdk.MetaKeyHasExternalReplyTarget] = strconv.FormatBool(hasReplyTarget)
	if dt := formatDraftDeliveryTarget(apr.Channel, payload); dt != "" {
		cardMeta[sdk.MetaKeyDeliveryTarget] = dt
	}
	if payload.FileToken != "" {
		cardMeta["file_token"] = payload.FileToken
	}
	if payload.CommentID != "" {
		cardMeta["comment_id"] = payload.CommentID
	}
	if srcCh := strings.TrimSpace(guard.NonEmpty(payload.Metadata["source_channel"], apr.Channel)); srcCh != "" {
		cardMeta["source_channel"] = srcCh
	}

	decisionGate := strings.EqualFold(strings.TrimSpace(apr.Kind), store.ApprovalKindDecisionGate)
	cardTitle := fmt.Sprintf("Draft Reply Confirmation | %s", apr.ID)
	if decisionGate {
		cardTitle = fmt.Sprintf("Decision Gate | %s", apr.ID)
	}
	if ic, ok := channelAsInteractive(ch); ok {
		card := sdk.ApprovalCard{
			ApprovalID: apr.ID,
			Kind:       apr.Kind,
			Title:      cardTitle,
			Subject:    apr.Subject,
			AgentName:  apr.TargetAgent,
			Summary:    guard.TruncateRunes(payload.DraftReply, 800),
			Question:   payload.Question,
			Options:    payload.Options,
			Metadata:   cardMeta,
		}
		var (
			ref string
			err error
		)
		if r.deps.SendApprovalCardWithOutbox != nil {
			ref, err = r.deps.SendApprovalCardWithOutbox(ctx, ic, dmThread, card)
		} else {
			ref, err = ic.SendApprovalCard(ctx, dmThread, card)
		}
		if err != nil {
			logger.Warn(ctx, "failed sending radar draft approval card",
				zap.String("approval_id", apr.ID),
				zap.String("channel", ic.Name()),
				zap.String("error", logger.RedactSecrets(err.Error())),
			)
			return
		}
		if ref != "" && r.deps.Store != nil {
			_ = r.deps.Store.SetApprovalExternalRef(ctx, apr.ID, ref)
			apr.ExternalRef = ref
		}
		return
	}

	// Plain-text DM fallback for non-interactive channels (such as CLI-backed DingTalk stream).
	replyPrefix := guard.DefaultReplyPrefix
	if cfg := r.currentConfig(); cfg != nil && strings.TrimSpace(cfg.Identity.ReplyPrefix) != "" {
		replyPrefix = cfg.Identity.ReplyPrefix
	}
	headerLine := fmt.Sprintf("%s Draft Reply Pending | %s", replyPrefix, apr.ID)
	if decisionGate {
		headerLine = fmt.Sprintf("%s Decision Gate | %s", replyPrefix, apr.ID)
	}
	lines := []string{
		headerLine,
		fmt.Sprintf("Source: %s (%s)", guard.NonEmpty(payload.SourceChatID, payload.SourceKind), apr.TargetAgent),
	}
	if !decisionGate {
		if hasReplyTarget {
			if dt := formatDraftDeliveryTarget(apr.Channel, payload); dt != "" {
				lines = append(lines, "将发送到: "+dt)
			}
		} else {
			lines = append(lines, "投递目标: 仅确认结单（无外部会话，不重发消息）")
		}
	}
	if strings.TrimSpace(payload.OriginalText) != "" {
		lines = append(lines, "Original: "+guard.TruncateRunes(payload.OriginalText, 240))
	}
	if strings.TrimSpace(payload.DraftReply) != "" {
		summaryLabel := "Proposed Reply:"
		if !decisionGate && !hasReplyTarget {
			summaryLabel = "Report Summary:"
		}
		lines = append(lines, "", summaryLabel, guard.TruncateRunes(payload.DraftReply, 1000))
	}
	if confirmURL != "" {
		lines = append(lines, "", "Confirm / Edit in Browser: "+confirmURL)
	}
	switch {
	case decisionGate:
		lines = append(lines, "",
			fmt.Sprintf("Quote-reply this message (e.g. \"转开发修一下\" / \"先排障\" / \"忽略\") or run: xtwin approval decide %s --action decision_code|decision_triage|decision_dismiss", apr.ID))
	case !hasReplyTarget:
		lines = append(lines, "", fmt.Sprintf("Run: xtwin approval decide %s --action ack_close", apr.ID))
	default:
		lines = append(lines, "", fmt.Sprintf("Run: xtwin approval decide %s --action send_draft_reply", apr.ID))
	}
	body := strings.Join(lines, "\n")

	if r.deps.Outbox != nil {
		idemKey := "approval_card:" + apr.ID
		effPayload := map[string]string{
			sdk.MetaKeyApprovalID: apr.ID,
			"channel":             ch.Name(),
			"thread_id":           dmThread,
		}
		_, sendErr := r.deps.Outbox.Run(ctx, "channel.send_draft_notice", idemKey, effPayload, func(runCtx context.Context) (string, error) {
			if err := ch.Send(runCtx, dmThread, body, nil); err != nil {
				return "", err
			}
			return outboxSentOKJSON, nil
		})
		if sendErr != nil {
			logger.Warn(ctx, "failed sending plain radar draft notice",
				zap.String("approval_id", apr.ID),
				zap.String("channel", ch.Name()),
				zap.String("error", logger.RedactSecrets(sendErr.Error())),
			)
		}
		return
	}
	if sendErr := ch.Send(ctx, dmThread, body, nil); sendErr != nil {
		logger.Warn(ctx, "failed sending plain radar draft notice",
			zap.String("approval_id", apr.ID),
			zap.String("channel", ch.Name()),
			zap.String("error", logger.RedactSecrets(sendErr.Error())),
		)
	}
}

// ObserveOwnerGroupActivity implements Track A passive owner auto-resolution: when a configured
// workspace owner posts in a group chat, matching pending draft_reply approvals for that group
// are atomically transitioned to resolved_by_owner and their DM cards are updated in-place.
func (r *RadarService) ObserveOwnerGroupActivity(ctx context.Context, ev sdk.Event) (int, error) {
	if r == nil || r.deps.Store == nil || !r.IsConfiguredOwner(ev.ActorID) {
		return 0, nil
	}
	isReaction := strings.EqualFold(strings.TrimSpace(ev.Kind), "reaction")
	if !isReaction && (ev.Metadata == nil || !strings.EqualFold(strings.TrimSpace(ev.Metadata[sdk.MetaKeyChatType]), sdk.ChatTypeGroup)) {
		return 0, nil
	}
	groupID := strings.TrimSpace(ev.ThreadID)
	var replyRef string
	if ev.Metadata != nil {
		replyRef = strings.TrimSpace(guard.NonEmpty(ev.Metadata["reaction_target_id"], guard.NonEmpty(ev.Metadata[sdk.MetaKeyReplyTo], ev.Metadata["parent_id"])))
	}
	if groupID == "" && replyRef == "" {
		return 0, nil
	}

	pending, err := r.deps.Store.ListApprovals(ctx, store.ApprovalPending, 200)
	if err != nil {
		return 0, err
	}

	type candidate struct {
		apr     store.Approval
		payload ApprovalPayload
	}
	var exactMatches []candidate
	var groupMatches []candidate

	for _, apr := range pending {
		if !strings.EqualFold(strings.TrimSpace(apr.Kind), store.ApprovalKindDraftReply) {
			continue
		}
		var p ApprovalPayload
		if json.Unmarshal([]byte(apr.PayloadJSON), &p) != nil {
			continue
		}
		if groupID != "" && strings.TrimSpace(p.SourceChatID) != groupID {
			continue
		}
		if replyRef != "" && strings.TrimSpace(p.SourceMessageID) == replyRef {
			exactMatches = append(exactMatches, candidate{apr: apr, payload: p})
			continue
		}
		if !isReaction && groupID != "" && (replyRef == "" || strings.TrimSpace(p.SourceMessageID) == "") {
			if !evTimeBeforeCreatedAt(ev.Timestamp, apr.CreatedAt) {
				groupMatches = append(groupMatches, candidate{apr: apr, payload: p})
			}
		}
	}

	targets := groupMatches
	if len(exactMatches) > 0 {
		targets = exactMatches
	}

	resolved := 0
	for _, cand := range targets {
		targetThread := guard.NonEmpty(groupID, cand.payload.SourceChatID)
		if blocked, unreadIDs := r.HasBlockingUnreadFollowups(cand.payload.Metadata, targetThread, replyRef, ev.Timestamp); blocked {
			r.recordAudit(
				ctx,
				ev.ActorID,
				"approval.auto_resolve_blocked_unread_followup",
				cand.apr.ID,
				store.ApprovalPending,
				fmt.Sprintf("skipped auto-resolve due to unread_followup_ids=%s", strings.Join(unreadIDs, ",")),
				0,
			)
			continue
		}
		updated, transitioned, trErr := r.deps.Store.TransitionApproval(ctx, cand.apr.ID, store.ApprovalResolvedByOwner, ev.ActorID)
		if trErr != nil || !transitioned {
			continue
		}
		resolved++
		r.ConsumeRadarFollowup(targetThread, replyRef)
		auditSummary := fmt.Sprintf("owner %s replied directly in group %s", ev.ActorID, targetThread)
		if isReaction {
			auditSummary = fmt.Sprintf("owner %s reacted on source message in %s", ev.ActorID, targetThread)
		}
		r.recordAudit(
			ctx,
			ev.ActorID,
			"approval.auto_resolve_owner",
			updated.ID,
			store.ApprovalResolvedByOwner,
			auditSummary,
			0,
		)
		ch := r.ResolveChannelWithContext(ctx, guard.NonEmpty(updated.Channel, ev.Channel))
		NotifyAutoResolvedCard(ctx, ch, updated, ev.ActorID)
		taskID := strings.TrimSpace(guard.NonEmpty(cand.payload.TaskID, cand.payload.Metadata[sdk.MetaKeyTaskID]))
		extID := strings.TrimSpace(cand.payload.Metadata[sdk.MetaKeyExternalID])
		if taskID == "" && extID == "" && r.deps.FindActiveThreadExternalTask != nil {
			if activeTask, _, found := r.deps.FindActiveThreadExternalTask(ctx, guard.NonEmpty(updated.Channel, ev.Channel), targetThread, updated.TargetAgent); found {
				taskID = activeTask.ID
				extID = activeTask.ExternalID
			}
		}
		if (taskID != "" || extID != "") && r.deps.CloseAndSyncExternalTask != nil {
			r.deps.CloseAndSyncExternalTask(ctx, taskID, extID, store.ApprovalResolvedByOwner, ev.ActorID)
		}
	}
	if resolved > 0 && r.deps.InvalidateMenuCache != nil {
		r.deps.InvalidateMenuCache()
	}
	return resolved, nil
}

// RecordRadarFollowup records a newly arrived followup message ID onto the watermark tracker.
func (r *RadarService) RecordRadarFollowup(threadID, followupMsgID string, at time.Time) {
	if r == nil || r.deps.Router == nil {
		return
	}
	r.deps.Router.FollowupWatermarks().RecordFollowup(threadID, followupMsgID, at)
}

// ConsumeRadarFollowup clears consumed followup IDs up to targetMsgID for threadID.
func (r *RadarService) ConsumeRadarFollowup(threadID, targetMsgID string) {
	if r == nil || r.deps.Router == nil {
		return
	}
	r.deps.Router.FollowupWatermarks().ConsumeFollowup(threadID, targetMsgID)
}

// HasBlockingUnreadFollowups checks both approval payload metadata and the in-memory router
// watermark tracker to determine whether unread followups must block owner auto-resolution.
func (r *RadarService) HasBlockingUnreadFollowups(meta map[string]string, threadID, targetMsgID string, ownerReplyTime time.Time) (bool, []string) {
	if blocked, ids := HasBlockingUnreadFollowups(meta, targetMsgID, ownerReplyTime); blocked {
		return true, ids
	}
	if r != nil && r.deps.Router != nil {
		return r.deps.Router.FollowupWatermarks().HasBlockingUnread(threadID, targetMsgID, ownerReplyTime)
	}
	return false, nil
}

// EvaluateTaskSLAAlerts evaluates open external tasks against configured SLA reminder thresholds
// (defaulting to 8m and 30m) and delivers idempotent once-per-threshold owner DM alerts.
func (r *RadarService) EvaluateTaskSLAAlerts(
	ctx context.Context,
	now time.Time,
	sendFn func(context.Context, guard.SLAThresholdAlert) error,
) (guard.SLAEvalResult, error) {
	if r == nil || r.deps.Store == nil {
		return guard.SLAEvalResult{}, nil
	}
	if gs, gsErr := r.deps.Store.GetGateState(ctx); gsErr == nil && gs.Paused {
		return guard.SLAEvalResult{}, nil
	}
	tasks, err := r.deps.Store.ListTasks(ctx, 200)
	if err != nil {
		return guard.SLAEvalResult{}, err
	}
	var cooldowns store.AlertCooldownStore
	if ac, ok := r.deps.Store.(store.AlertCooldownStore); ok {
		cooldowns = ac
	}
	eval := guard.NewSLAEvaluator(r.currentConfig(), cooldowns)
	deliver := sendFn
	if deliver == nil {
		deliver = func(sendCtx context.Context, alert guard.SLAThresholdAlert) error {
			dmThread := r.ResolveOwnerDMThread(sendCtx, alert.Channel)
			if dmThread == "" {
				return nil
			}
			ch := r.ResolveChannelWithContext(sendCtx, alert.Channel)
			if ch == nil {
				return nil
			}
			alert.DMThreadID = dmThread
			if r.deps.Outbox != nil {
				effPayload := map[string]string{
					"task_id":   alert.TaskID,
					"threshold": alert.ThresholdLabel,
					"channel":   ch.Name(),
					"thread_id": dmThread,
				}
				_, runErr := r.deps.Outbox.Run(sendCtx, "channel.send_sla_alert", alert.AlertKey, effPayload, func(outCtx context.Context) (string, error) {
					if sendErr := ch.Send(outCtx, dmThread, alert.Message, nil); sendErr != nil {
						return "", sendErr
					}
					return outboxSentOKJSON, nil
				})
				return runErr
			}
			return ch.Send(sendCtx, dmThread, alert.Message, nil)
		}
	}

	res, evalErr := eval.EvaluateTasks(ctx, tasks, now, deliver)
	for _, alert := range res.Alerts {
		r.recordAudit(
			ctx,
			"scheduler",
			"task.sla_owner_alert",
			alert.TaskID,
			string(alert.Severity),
			fmt.Sprintf("threshold=%s elapsed=%s key=%s", alert.ThresholdLabel, alert.Elapsed.Truncate(time.Second), alert.AlertKey),
			0,
		)
	}
	return res, evalErr
}
