package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// RadarDigestCooldownKey is the alert_cooldowns key guarding proactive pending-approval digests.
	RadarDigestCooldownKey = "radar:digest"
	// DefaultRadarDigestCooldown is the default 8-hour anti-spam cooldown for proactive digests.
	DefaultRadarDigestCooldown = 8 * time.Hour

	maxDigestPreviewItems = 15
)

// RadarDigestStore combines pending approval queries with alert cooldown persistence.
type RadarDigestStore interface {
	store.ApprovalStore
	store.AlertCooldownStore
}

type sourceChannelContextKey struct{}

// WithSourceChannel attaches the originating sdk.Channel to ctx so Engine can deliver DM draft
// cards or callbacks even when invoked outside a full ChannelProvider host.
func WithSourceChannel(ctx context.Context, ch sdk.Channel) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if ch == nil {
		return ctx
	}
	return context.WithValue(ctx, sourceChannelContextKey{}, ch)
}

func sourceChannelFromContext(ctx context.Context) sdk.Channel {
	if ctx == nil {
		return nil
	}
	ch, _ := ctx.Value(sourceChannelContextKey{}).(sdk.Channel)
	return ch
}

func (e *Engine) resolveChannelWithContext(ctx context.Context, preferred string) sdk.Channel {
	if ch := e.resolveChannel(preferred); ch != nil {
		return ch
	}
	if ctxCh := sourceChannelFromContext(ctx); ctxCh != nil {
		if preferred == "" || strings.EqualFold(ctxCh.Name(), preferred) {
			return ctxCh
		}
		return ctxCh
	}
	return nil
}

func (e *Engine) isConfiguredOwner(actorID string) bool {
	if e == nil || e.cfg == nil || len(e.cfg.Gate.OwnerIDs) == 0 {
		return false
	}
	trimmed := strings.TrimSpace(actorID)
	if trimmed == "" {
		return false
	}
	for _, id := range e.cfg.Gate.OwnerIDs {
		if strings.TrimSpace(id) == trimmed {
			return true
		}
	}
	return false
}

func (e *Engine) hasOwnerDMTarget() bool {
	if e == nil || e.cfg == nil {
		return false
	}
	if strings.TrimSpace(e.cfg.Gate.OwnerDMThreadID) != "" {
		return true
	}
	for _, id := range e.cfg.Gate.OwnerIDs {
		if strings.TrimSpace(id) != "" {
			return true
		}
	}
	return false
}

func (e *Engine) resolveOwnerDMThread(channelName string) string {
	if e == nil || e.cfg == nil {
		return ""
	}
	if explicit := strings.TrimSpace(e.cfg.Gate.OwnerDMThreadID); explicit != "" {
		return explicit
	}
	for _, id := range e.cfg.Gate.OwnerIDs {
		ownerID := strings.TrimSpace(id)
		if ownerID == "" {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(channelName), "dingtalk") &&
			!strings.HasPrefix(ownerID, "dm:") &&
			!strings.HasPrefix(ownerID, "cid") {
			return "dm:" + ownerID
		}
		return ownerID
	}
	switch strings.ToLower(strings.TrimSpace(channelName)) {
	case metricChannelFeishu:
		if e.cfg.Channels.Feishu != nil {
			return strings.TrimSpace(e.cfg.Channels.Feishu.DefaultChatID)
		}
	case "telegram":
		if e.cfg.Channels.Telegram != nil {
			return strings.TrimSpace(e.cfg.Channels.Telegram.DefaultChatID)
		}
	case "dingtalk":
		if e.cfg.Channels.DingTalk != nil {
			return strings.TrimSpace(e.cfg.Channels.DingTalk.DefaultChatID)
		}
	}
	return ""
}

func isRadarInterceptSource(ev sdk.Event) (bool, string) {
	srcMeta := ""
	chatType := ""
	if ev.Metadata != nil {
		srcMeta = strings.ToLower(strings.TrimSpace(ev.Metadata["source_kind"]))
		chatType = strings.ToLower(strings.TrimSpace(ev.Metadata[sdk.MetaKeyChatType]))
	}
	kind := strings.ToLower(strings.TrimSpace(ev.Kind))
	switch {
	case kind == sdk.SourceKindCommentMention || srcMeta == sdk.SourceKindCommentMention:
		return true, sdk.SourceKindCommentMention
	case kind == sdk.SourceKindDocComment || srcMeta == sdk.SourceKindDocComment:
		return true, sdk.SourceKindDocComment
	case chatType == sdk.ChatTypeGroup:
		return true, sdk.SourceKindIMGroup
	default:
		return false, ""
	}
}

func (e *Engine) isBotAddressedInGroup(ev sdk.Event, route RouteResult) bool {
	if route.Mode == RouteModeControl || route.Prefix != "" || route.MatchedLayer == matchedLayerMentionAlias {
		return true
	}
	if ev.Metadata != nil {
		switch strings.ToLower(strings.TrimSpace(ev.Metadata[sdk.MetaKeyBotAddressed])) {
		case metaFlagTrue:
			return true
		case "false":
			return false
		}
	}
	if e != nil && e.admission != nil {
		if e.admission.hasExplicitAgentMention(ev.Text) {
			return true
		}
		if ev.Metadata != nil && e.admission.hasExplicitAgentMention(ev.Metadata[sdk.MetaKeyMentionedNames]) {
			return true
		}
	}
	return false
}

func (e *Engine) shouldInterceptIntoDMDraft(ev sdk.Event, _ RouteResult, gate store.GateState, meta map[string]string) bool {
	if e == nil || !e.hasOwnerDMTarget() {
		return false
	}
	isSource, sourceKind := isRadarInterceptSource(ev)
	if !isSource {
		return false
	}
	if e.isConfiguredOwner(ev.ActorID) {
		return false
	}
	if meta != nil && strings.EqualFold(strings.TrimSpace(meta["intent"]), IntentDecision) {
		return true
	}
	radarMode := strings.ToUpper(strings.TrimSpace(nonEmpty(gate.RadarMode, store.RadarModeDMDraft)))
	if radarMode != store.RadarModeDMDraft {
		return false
	}
	if e.cfg != nil && strings.EqualFold(strings.TrimSpace(e.cfg.Preset), "solo") {
		explicitDM := strings.TrimSpace(e.cfg.Gate.OwnerDMThreadID) != ""
		explicitRadarToggle := strings.TrimSpace(gate.UpdatedBy) != "" && !strings.EqualFold(strings.TrimSpace(gate.UpdatedBy), "init")
		isDocComment := sourceKind == sdk.SourceKindDocComment || sourceKind == sdk.SourceKindCommentMention
		if !explicitDM && !explicitRadarToggle && !isDocComment {
			return false
		}
	}
	return true
}

func (e *Engine) shouldSkipRadarGroupProgress(ctx context.Context, ev sdk.Event) bool {
	if e == nil || e.cfg == nil {
		return false
	}
	route := e.RouteEvent(ev)
	if ev.Metadata != nil && strings.EqualFold(strings.TrimSpace(ev.Metadata[sdk.MetaKeyChatType]), sdk.ChatTypeGroup) {
		if e.isConfiguredOwner(ev.ActorID) && !e.isBotAddressedInGroup(ev, route) {
			return true
		}
	}
	if !e.hasOwnerDMTarget() {
		return false
	}
	isSource, _ := isRadarInterceptSource(ev)
	if !isSource {
		return false
	}
	if e.isConfiguredOwner(ev.ActorID) {
		return false
	}
	if e.store == nil {
		return e.shouldInterceptIntoDMDraft(ev, route, store.GateState{RadarMode: store.RadarModeDMDraft}, ev.Metadata)
	}
	qCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	gs, err := e.store.GetGateState(qCtx)
	if err != nil {
		return false
	}
	return e.shouldInterceptIntoDMDraft(ev, route, gs, ev.Metadata)
}

func (e *Engine) interceptRadarDMDraft(
	ctx context.Context,
	ev sdk.Event,
	route RouteResult,
	gate store.GateState,
	dispRes sdk.DispatchResult,
	draftOutput string,
	meta map[string]string,
	start time.Time,
) (HandleResult, error) {
	_, sourceKind := isRadarInterceptSource(ev)
	dmThread := e.resolveOwnerDMThread(ev.Channel)
	subject := truncateRunes(nonEmpty(route.Body, ev.Text), 120)
	if subject == "" {
		subject = fmt.Sprintf("Draft reply for %s", nonEmpty(ev.ThreadID, ev.Channel))
	}

	payload := ApprovalPayload{
		TaskID:          meta["task_id"],
		SourceKind:      sourceKind,
		SourceChatID:    ev.ThreadID,
		SourceMessageID: meta["message_id"],
		FileToken:       meta["file_token"],
		FileType:        meta["file_type"],
		CommentID:       meta["comment_id"],
		SourceURL:       meta[sdk.MetaKeySourceURL],
		OriginalText:    ev.Text,
		DraftReply:      draftOutput,
		Metadata:        meta,
	}
	apr, err := e.RequestApproval(ctx, store.ApprovalKindDraftReply, route.AgentName, subject, payload, ev.Channel, dmThread)
	if err != nil {
		return HandleResult{}, err
	}

	e.deliverRadarDraftCard(ctx, &apr, payload, dmThread)

	durationMS := time.Since(start).Milliseconds()
	e.recordAudit(
		ctx,
		ev.ActorID,
		"radar.dm_draft",
		apr.ID,
		metricStatusPendingApproval,
		fmt.Sprintf("queued DM draft %s from %s -> %s", apr.ID, nonEmpty(ev.ThreadID, sourceKind), dmThread),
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

func (e *Engine) deliverRadarDraftCard(ctx context.Context, apr *store.Approval, payload ApprovalPayload, dmThread string) {
	if e == nil || apr == nil || strings.TrimSpace(dmThread) == "" {
		return
	}
	ch := e.resolveChannelWithContext(ctx, apr.Channel)
	if ch == nil {
		return
	}

	confirmURL := e.MintActionConfirmURL(*apr)
	cardMeta := map[string]string{}
	if payload.SourceKind != "" {
		cardMeta["source_kind"] = payload.SourceKind
	}
	if payload.SourceURL != "" {
		cardMeta[sdk.MetaKeySourceURL] = payload.SourceURL
	}
	if payload.OriginalText != "" {
		cardMeta["original_text"] = payload.OriginalText
	}
	if payload.SourceChatID != "" {
		cardMeta["source_chat_id"] = payload.SourceChatID
	}
	if strings.TrimSpace(payload.Question) != "" {
		cardMeta["question"] = strings.TrimSpace(payload.Question)
	}
	if confirmURL != "" {
		cardMeta[sdk.MetaKeyConfirmURL] = confirmURL
	}

	if ic, ok := ch.(sdk.InteractiveChannel); ok {
		ref, err := e.sendApprovalCardWithOutbox(ctx, ic, dmThread, sdk.ApprovalCard{
			ApprovalID: apr.ID,
			Kind:       apr.Kind,
			Title:      fmt.Sprintf("Draft Reply Confirmation | %s", apr.ID),
			Subject:    apr.Subject,
			AgentName:  apr.TargetAgent,
			Summary:    truncateRunes(payload.DraftReply, 800),
			Question:   payload.Question,
			Options:    payload.Options,
			Metadata:   cardMeta,
		})
		if err != nil {
			logger.Warn(ctx, "failed sending radar draft approval card",
				zap.String("approval_id", apr.ID),
				zap.String("channel", ic.Name()),
				zap.String("error", logger.RedactSecrets(err.Error())),
			)
			return
		}
		if ref != "" {
			_ = e.store.SetApprovalExternalRef(ctx, apr.ID, ref)
			apr.ExternalRef = ref
		}
		return
	}

	// Plain-text DM fallback for non-interactive channels (such as CLI-backed DingTalk stream).
	lines := []string{
		fmt.Sprintf("%s Draft Reply Pending | %s", e.cfg.Identity.ReplyPrefix, apr.ID),
		fmt.Sprintf("Source: %s (%s)", nonEmpty(payload.SourceChatID, payload.SourceKind), apr.TargetAgent),
	}
	if strings.TrimSpace(payload.OriginalText) != "" {
		lines = append(lines, "Original: "+truncateRunes(payload.OriginalText, 240))
	}
	if strings.TrimSpace(payload.DraftReply) != "" {
		lines = append(lines, "", "Proposed Reply:", truncateRunes(payload.DraftReply, 1000))
	}
	if confirmURL != "" {
		lines = append(lines, "", "Confirm / Edit in Browser: "+confirmURL)
	}
	lines = append(lines, "", fmt.Sprintf("Run: xtwin approval decide %s --action send_draft_reply", apr.ID))
	body := strings.Join(lines, "\n")

	if e.outbox != nil {
		idemKey := "approval_card:" + apr.ID
		effPayload := map[string]string{
			sdk.MetaKeyApprovalID: apr.ID,
			"channel":             ch.Name(),
			"thread_id":           dmThread,
		}
		_, sendErr := e.outbox.Run(ctx, "channel.send_draft_notice", idemKey, effPayload, func(runCtx context.Context) (string, error) {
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
func (e *Engine) ObserveOwnerGroupActivity(ctx context.Context, ev sdk.Event) (int, error) {
	if e == nil || e.store == nil || !e.isConfiguredOwner(ev.ActorID) {
		return 0, nil
	}
	isReaction := strings.EqualFold(strings.TrimSpace(ev.Kind), "reaction")
	if !isReaction && (ev.Metadata == nil || !strings.EqualFold(strings.TrimSpace(ev.Metadata[sdk.MetaKeyChatType]), sdk.ChatTypeGroup)) {
		return 0, nil
	}
	groupID := strings.TrimSpace(ev.ThreadID)
	var replyRef string
	if ev.Metadata != nil {
		replyRef = strings.TrimSpace(nonEmpty(ev.Metadata["reaction_target_id"], nonEmpty(ev.Metadata[sdk.MetaKeyReplyTo], ev.Metadata["parent_id"])))
	}
	if groupID == "" && replyRef == "" {
		return 0, nil
	}

	pending, err := e.store.ListApprovals(ctx, store.ApprovalPending, 200)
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
		updated, transitioned, trErr := e.store.TransitionApproval(ctx, cand.apr.ID, store.ApprovalResolvedByOwner, ev.ActorID)
		if trErr != nil || !transitioned {
			continue
		}
		resolved++
		auditSummary := fmt.Sprintf("owner %s replied directly in group %s", ev.ActorID, nonEmpty(groupID, cand.payload.SourceChatID))
		if isReaction {
			auditSummary = fmt.Sprintf("owner %s reacted on source message in %s", ev.ActorID, nonEmpty(groupID, cand.payload.SourceChatID))
		}
		e.recordAudit(
			ctx,
			ev.ActorID,
			"approval.auto_resolve_owner",
			updated.ID,
			store.ApprovalResolvedByOwner,
			auditSummary,
			0,
		)
		ch := e.resolveChannelWithContext(ctx, nonEmpty(updated.Channel, ev.Channel))
		NotifyAutoResolvedCard(ctx, ch, updated, ev.ActorID)
	}
	if resolved > 0 {
		e.InvalidateMenuCache()
	}
	return resolved, nil
}

// NotifyAutoResolvedCard updates an interactive DM draft card to resolved_by_owner ("Resolved in Group").
func NotifyAutoResolvedCard(ctx context.Context, ch sdk.Channel, apr store.Approval, actorID string) {
	if ch == nil || strings.TrimSpace(apr.ExternalRef) == "" {
		return
	}
	ic, ok := ch.(sdk.InteractiveChannel)
	if !ok {
		return
	}
	tok := strings.TrimSpace(apr.ExternalRef)
	if strings.EqualFold(ch.Name(), "telegram") && !strings.Contains(tok, ":") && strings.TrimSpace(apr.ThreadID) != "" {
		tok = strings.TrimSpace(apr.ThreadID) + ":" + tok
	}
	outcome := sdk.ActionOutcome{
		ApprovalID: apr.ID,
		Status:     store.ApprovalResolvedByOwner,
		Title:      fmt.Sprintf("Resolved in Group | %s", apr.ID),
		Theme:      "grey",
		Body:       fmt.Sprintf("Draft **%s** auto-resolved because `%s` replied directly in the group.", apr.ID, actorID),
	}
	if err := ic.UpdateCallbackCard(ctx, tok, outcome, actorID); err != nil {
		logger.Warn(ctx, "failed updating auto-resolved draft callback card",
			zap.String("approval_id", apr.ID),
			zap.String("channel", ch.Name()),
			zap.String("error", logger.RedactSecrets(err.Error())),
		)
	}
}

func evTimeBeforeCreatedAt(evTime time.Time, createdAtRFC3339 string) bool {
	if evTime.IsZero() || strings.TrimSpace(createdAtRFC3339) == "" {
		return false
	}
	created, err := time.Parse(time.RFC3339, strings.TrimSpace(createdAtRFC3339))
	if err != nil {
		return false
	}
	return evTime.UTC().Truncate(time.Second).Before(created.UTC().Truncate(time.Second))
}

// BuildApprovalDigest formats a deterministic 0-Token summary of currently pending approvals.
func BuildApprovalDigest(ctx context.Context, replyPrefix string, st store.ApprovalStore) (string, int, error) {
	pfx := strings.TrimSpace(replyPrefix)
	if pfx == "" {
		pfx = "[XTwin]"
	}
	if st == nil {
		return fmt.Sprintf("%s digest: 0 pending approvals (draft_reply=0, task_dispatch=0)", pfx), 0, nil
	}
	pending, err := st.ListApprovals(ctx, store.ApprovalPending, 100)
	if err != nil {
		return "", 0, err
	}
	draftCount := 0
	taskCount := 0
	otherCount := 0
	for _, apr := range pending {
		switch strings.ToLower(strings.TrimSpace(apr.Kind)) {
		case store.ApprovalKindDraftReply:
			draftCount++
		case store.ApprovalKindTaskDispatch:
			taskCount++
		default:
			otherCount++
		}
	}
	if len(pending) == 0 {
		return fmt.Sprintf("%s digest: 0 pending approvals (draft_reply=0, task_dispatch=0)", pfx), 0, nil
	}

	header := fmt.Sprintf("%s digest: %d pending approval(s) (draft_reply=%d, task_dispatch=%d", pfx, len(pending), draftCount, taskCount)
	if otherCount > 0 {
		header += fmt.Sprintf(", other=%d", otherCount)
	}
	header += ")"

	lines := make([]string, 0, len(pending)+2)
	lines = append(lines, header)
	shown := 0
	for _, apr := range pending {
		if shown >= maxDigestPreviewItems {
			break
		}
		lines = append(lines, fmt.Sprintf("- [%s] (%s -> %s) %s", apr.ID, apr.Kind, nonEmpty(apr.TargetAgent, "-"), truncateRunes(apr.Subject, 80)))
		shown++
	}
	if rem := len(pending) - shown; rem > 0 {
		lines = append(lines, fmt.Sprintf("...and %d more pending approval(s)", rem))
	}
	return strings.Join(lines, "\n"), len(pending), nil
}

// MaybeSendProactiveDigest delivers a pending-approval digest at most once per cooldown (default 8h)
// guarded by alert_cooldowns key "radar:digest", skipping completely when 0 approvals are pending.
func MaybeSendProactiveDigest(
	ctx context.Context,
	replyPrefix string,
	st RadarDigestStore,
	sendFn func(ctx context.Context, body string) error,
	cooldown time.Duration,
) (bool, string, error) {
	if st == nil || sendFn == nil {
		return false, "", nil
	}
	summary, pendingCount, err := BuildApprovalDigest(ctx, replyPrefix, st)
	if err != nil || pendingCount == 0 {
		return false, summary, err
	}
	if cooldown <= 0 {
		cooldown = DefaultRadarDigestCooldown
	}
	should, err := st.ShouldSendAlert(ctx, RadarDigestCooldownKey, cooldown)
	if err != nil || !should {
		return false, summary, err
	}
	if err := sendFn(ctx, summary); err != nil {
		return false, summary, err
	}
	if markErr := st.MarkAlertSent(ctx, RadarDigestCooldownKey, fmt.Sprintf("pending=%d", pendingCount)); markErr != nil {
		logger.Warn(ctx, "failed recording radar digest alert cooldown",
			zap.String("error", logger.RedactSecrets(markErr.Error())),
		)
	}
	return true, summary, nil
}
