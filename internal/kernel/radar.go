package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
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

	// MetaKeyUnreadFollowupIDs stores comma-separated unconsumed followup message IDs on ApprovalPayload.Metadata.
	MetaKeyUnreadFollowupIDs = "unread_followup_ids"
	// MetaKeyReadFollowupIDs stores comma-separated consumed followup message IDs on ApprovalPayload.Metadata.
	MetaKeyReadFollowupIDs = "read_followup_ids"
	// MetaKeyLastFollowupAt stores the RFC3339 timestamp of the newest recorded followup message.
	MetaKeyLastFollowupAt = "last_followup_at"

	maxDigestPreviewItems   = 15
	maxUnreadFollowupIDsCap = 20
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

func (e *Engine) resolveOwnerDMThread(ctx context.Context, channelName string) string {
	if e == nil || e.cfg == nil {
		return ""
	}
	if explicit := strings.TrimSpace(e.cfg.Gate.OwnerDMThreadID); explicit != "" {
		return explicit
	}
	ch := e.resolveChannelWithContext(ctx, channelName)
	var dm sdk.OwnerDMChannel
	if ch != nil {
		dm, _ = ch.(sdk.OwnerDMChannel)
	}
	for _, id := range e.cfg.Gate.OwnerIDs {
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

func (e *Engine) shouldInterceptIntoDMDraft(ev sdk.Event, route RouteResult, gate store.GateState, meta map[string]string) bool {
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
	if e.router != nil {
		if allowed, explicit := e.router.AgentAutoReplyPolicy(route.AgentName); explicit {
			return !allowed
		}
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
	dmThread := e.resolveOwnerDMThread(ctx, ev.Channel)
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
		targetThread := nonEmpty(groupID, cand.payload.SourceChatID)
		if blocked, unreadIDs := e.hasBlockingUnreadFollowups(cand.payload.Metadata, targetThread, replyRef, ev.Timestamp); blocked {
			e.recordAudit(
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
		updated, transitioned, trErr := e.store.TransitionApproval(ctx, cand.apr.ID, store.ApprovalResolvedByOwner, ev.ActorID)
		if trErr != nil || !transitioned {
			continue
		}
		resolved++
		e.ConsumeRadarFollowup(targetThread, replyRef)
		auditSummary := fmt.Sprintf("owner %s replied directly in group %s", ev.ActorID, targetThread)
		if isReaction {
			auditSummary = fmt.Sprintf("owner %s reacted on source message in %s", ev.ActorID, targetThread)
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
		taskID := strings.TrimSpace(nonEmpty(cand.payload.TaskID, cand.payload.Metadata["task_id"]))
		extID := strings.TrimSpace(cand.payload.Metadata["external_id"])
		if taskID == "" && extID == "" {
			if activeTask, _, found := e.findActiveThreadExternalTask(ctx, nonEmpty(updated.Channel, ev.Channel), targetThread, updated.TargetAgent); found {
				taskID = activeTask.ID
				extID = activeTask.ExternalID
			}
		}
		if taskID != "" || extID != "" {
			e.closeAndSyncExternalTask(ctx, taskID, extID, store.ApprovalResolvedByOwner, ev.ActorID)
		}
	}
	if resolved > 0 {
		e.InvalidateMenuCache()
	}
	return resolved, nil
}

// FollowupWatermarkTracker tracks per-thread unread followup message IDs and timestamps so
// owner replies in a group do not prematurely auto-resolve pending items when new followups arrive.
type FollowupWatermarkTracker struct {
	mu      sync.Mutex
	threads map[string]*threadFollowupWatermark
}

type threadFollowupWatermark struct {
	unreadIDs    []string
	lastFollowup time.Time
}

// NewFollowupWatermarkTracker constructs an empty FollowupWatermarkTracker.
func NewFollowupWatermarkTracker() *FollowupWatermarkTracker {
	return &FollowupWatermarkTracker{
		threads: make(map[string]*threadFollowupWatermark),
	}
}

// RecordFollowup appends followupMsgID to threadID's unread_followup_ids watermark.
func (t *FollowupWatermarkTracker) RecordFollowup(threadID, followupMsgID string, at time.Time) {
	if t == nil {
		return
	}
	tid := strings.TrimSpace(threadID)
	fid := strings.TrimSpace(followupMsgID)
	if tid == "" || fid == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	w := t.threads[tid]
	if w == nil {
		w = &threadFollowupWatermark{}
		t.threads[tid] = w
	}
	w.unreadIDs = appendBoundedUniqueID(w.unreadIDs, fid, maxUnreadFollowupIDsCap)
	if !at.IsZero() && (w.lastFollowup.IsZero() || at.After(w.lastFollowup)) {
		w.lastFollowup = at.UTC()
	}
}

// ConsumeFollowup marks unread followups up to targetMsgID as consumed (or all when targetMsgID is empty).
func (t *FollowupWatermarkTracker) ConsumeFollowup(threadID, targetMsgID string) {
	if t == nil {
		return
	}
	tid := strings.TrimSpace(threadID)
	if tid == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	w := t.threads[tid]
	if w == nil {
		return
	}
	rem := consumeUnreadIDSlice(w.unreadIDs, targetMsgID)
	if len(rem) == 0 {
		delete(t.threads, tid)
		return
	}
	w.unreadIDs = rem
}

// HasBlockingUnread reports whether threadID has unread followups not addressed by targetMsgID
// or newer than replyTime.
func (t *FollowupWatermarkTracker) HasBlockingUnread(threadID, targetMsgID string, replyTime time.Time) (bool, []string) {
	if t == nil {
		return false, nil
	}
	tid := strings.TrimSpace(threadID)
	if tid == "" {
		return false, nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	w := t.threads[tid]
	if w == nil {
		return false, nil
	}
	return evaluateUnreadWatermark(w.unreadIDs, w.lastFollowup, targetMsgID, replyTime)
}

// RecordRadarFollowup records a newly arrived followup message ID onto the Engine's watermark tracker.
func (e *Engine) RecordRadarFollowup(threadID, followupMsgID string, at time.Time) {
	if e == nil || e.router == nil {
		return
	}
	e.router.FollowupWatermarks().RecordFollowup(threadID, followupMsgID, at)
}

// ConsumeRadarFollowup clears consumed followup IDs up to targetMsgID for threadID.
func (e *Engine) ConsumeRadarFollowup(threadID, targetMsgID string) {
	if e == nil || e.router == nil {
		return
	}
	e.router.FollowupWatermarks().ConsumeFollowup(threadID, targetMsgID)
}

func (e *Engine) hasBlockingUnreadFollowups(meta map[string]string, threadID, targetMsgID string, ownerReplyTime time.Time) (bool, []string) {
	if blocked, ids := HasBlockingUnreadFollowups(meta, targetMsgID, ownerReplyTime); blocked {
		return true, ids
	}
	if e != nil && e.router != nil {
		return e.router.FollowupWatermarks().HasBlockingUnread(threadID, targetMsgID, ownerReplyTime)
	}
	return false, nil
}

// AppendUnreadFollowupID appends followupID onto meta["unread_followup_ids"] (bounded to 20 entries)
// and updates meta["last_followup_at"] when at is non-zero.
func AppendUnreadFollowupID(meta map[string]string, followupID string, at time.Time) map[string]string {
	out := cloneMap(meta)
	if out == nil {
		out = make(map[string]string)
	}
	fid := strings.TrimSpace(followupID)
	if fid != "" {
		existing := parseCSVList(out[MetaKeyUnreadFollowupIDs])
		updated := appendBoundedUniqueID(existing, fid, maxUnreadFollowupIDsCap)
		out[MetaKeyUnreadFollowupIDs] = strings.Join(updated, ",")
	}
	if !at.IsZero() {
		out[MetaKeyLastFollowupAt] = at.UTC().Format(time.RFC3339Nano)
	}
	return out
}

// ConsumeUnreadFollowupIDs advances consumed followup IDs from unread_followup_ids into read_followup_ids.
func ConsumeUnreadFollowupIDs(meta map[string]string, targetMsgID string) map[string]string {
	out := cloneMap(meta)
	if out == nil {
		out = make(map[string]string)
	}
	unread := parseCSVList(out[MetaKeyUnreadFollowupIDs])
	if len(unread) == 0 {
		return out
	}
	rem := consumeUnreadIDSlice(unread, targetMsgID)
	consumedCount := len(unread) - len(rem)
	if consumedCount > 0 {
		read := parseCSVList(out[MetaKeyReadFollowupIDs])
		for _, id := range unread[:consumedCount] {
			read = appendBoundedUniqueID(read, id, maxUnreadFollowupIDsCap)
		}
		out[MetaKeyReadFollowupIDs] = strings.Join(read, ",")
	}
	out[MetaKeyUnreadFollowupIDs] = strings.Join(rem, ",")
	return out
}

// HasBlockingUnreadFollowups checks meta["unread_followup_ids"] and meta["last_followup_at"]
// to determine whether unconsumed followups must block owner auto-resolution.
func HasBlockingUnreadFollowups(meta map[string]string, targetMsgID string, ownerReplyTime time.Time) (bool, []string) {
	if len(meta) == 0 {
		return false, nil
	}
	unread := parseCSVList(meta[MetaKeyUnreadFollowupIDs])
	var lastFollowup time.Time
	if rawAt := strings.TrimSpace(meta[MetaKeyLastFollowupAt]); rawAt != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, rawAt); err == nil {
			lastFollowup = parsed
		} else if parsed, err := time.Parse(time.RFC3339, rawAt); err == nil {
			lastFollowup = parsed
		}
	}
	return evaluateUnreadWatermark(unread, lastFollowup, targetMsgID, ownerReplyTime)
}

func evaluateUnreadWatermark(unread []string, lastFollowup time.Time, targetMsgID string, ownerReplyTime time.Time) (bool, []string) {
	if !ownerReplyTime.IsZero() && !lastFollowup.IsZero() && lastFollowup.After(ownerReplyTime) {
		return true, append([]string(nil), unread...)
	}
	if len(unread) == 0 {
		return false, nil
	}
	target := strings.TrimSpace(targetMsgID)
	if target == "" {
		return true, append([]string(nil), unread...)
	}
	for _, fid := range unread {
		if fid != target {
			return true, append([]string(nil), unread...)
		}
	}
	return false, nil
}

func parseCSVList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func appendBoundedUniqueID(ids []string, id string, capLen int) []string {
	out := make([]string, 0, len(ids)+1)
	for _, existing := range ids {
		if existing != id {
			out = append(out, existing)
		}
	}
	out = append(out, id)
	if capLen > 0 && len(out) > capLen {
		out = out[len(out)-capLen:]
	}
	return out
}

func consumeUnreadIDSlice(unread []string, targetMsgID string) []string {
	target := strings.TrimSpace(targetMsgID)
	if target == "" {
		return nil
	}
	idx := -1
	for i, id := range unread {
		if id == target {
			idx = i
		}
	}
	if idx < 0 {
		return append([]string(nil), unread...)
	}
	if idx == len(unread)-1 {
		return nil
	}
	return append([]string(nil), unread[idx+1:]...)
}

// EvaluateTaskSLAAlerts evaluates open external tasks against configured SLA reminder thresholds
// (defaulting to 8m and 30m) and delivers idempotent once-per-threshold owner DM alerts.
func (e *Engine) EvaluateTaskSLAAlerts(
	ctx context.Context,
	now time.Time,
	sendFn func(context.Context, SLAThresholdAlert) error,
) (SLAEvalResult, error) {
	if e == nil || e.store == nil {
		return SLAEvalResult{}, nil
	}
	tasks, err := e.store.ListTasks(ctx, 200)
	if err != nil {
		return SLAEvalResult{}, err
	}
	var cooldowns store.AlertCooldownStore
	if ac, ok := e.store.(store.AlertCooldownStore); ok {
		cooldowns = ac
	}
	eval := NewSLAEvaluator(e.cfg, cooldowns)
	deliver := sendFn
	if deliver == nil {
		deliver = func(sendCtx context.Context, alert SLAThresholdAlert) error {
			dmThread := e.resolveOwnerDMThread(sendCtx, alert.Channel)
			if dmThread == "" {
				return nil
			}
			ch := e.resolveChannelWithContext(sendCtx, alert.Channel)
			if ch == nil {
				return nil
			}
			alert.DMThreadID = dmThread
			if e.outbox != nil {
				effPayload := map[string]string{
					"task_id":   alert.TaskID,
					"threshold": alert.ThresholdLabel,
					"channel":   ch.Name(),
					"thread_id": dmThread,
				}
				_, runErr := e.outbox.Run(sendCtx, "channel.send_sla_alert", alert.AlertKey, effPayload, func(outCtx context.Context) (string, error) {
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
		e.recordAudit(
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
	if ref, ok := ch.(sdk.CardRefChannel); ok {
		tok = ref.ResolveCallbackRef(tok, strings.TrimSpace(apr.ThreadID))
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
		pfx = defaultReplyPrefix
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
