package dingtalk

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// Adapter aliases Channel so callers may reference either *dingtalk.Channel or *dingtalk.Adapter.
type Adapter = Channel

var (
	_ sdk.ServeableChannel      = (*Channel)(nil)
	_ sdk.InteractiveChannel    = (*Channel)(nil)
	_ sdk.ProgressChannel       = (*Channel)(nil)
	_ sdk.ProgressUpdateChannel = (*Channel)(nil)
	_ sdk.EventEnricher         = (*Channel)(nil)
)

// Compile-time proof of the optional channel seams and capability families implemented by this adapter.
var (
	_ sdk.CapabilityChannel      = (*Channel)(nil)
	_ sdk.MessagingChannel       = (*Channel)(nil)
	_ sdk.InteractiveCardChannel = (*Channel)(nil)
	_ sdk.MediaEnrichmentChannel = (*Channel)(nil)
	_ sdk.StreamStatusChannel    = (*Channel)(nil)
	_ sdk.ThreadActivityReader   = (*Channel)(nil)
	_ sdk.MenuCardContextChannel = (*Channel)(nil)
	_ sdk.OwnerDMChannel         = (*Channel)(nil)
	_ sdk.CardRefChannel         = (*Channel)(nil)
	_ sdk.CardLifecycleChannel   = (*Channel)(nil)
)

const (
	flowStatusProcessing = "PROCESSING"
	flowStatusInputting  = "INPUTTING"
	flowStatusFinish     = "FINISH"
	flowStatusError      = "ERROR"

	cardMaintenanceEvictTimeout     = 20 * time.Second
	cardMaintenanceInputtingTimeout = 15 * time.Second
	menuSurfaceID                   = "xtwin-menu"
)

// SendApprovalCard implements sdk.InteractiveChannel via `dws chat message send-a2ui-card`.
func (c *Channel) SendApprovalCard(ctx context.Context, threadID string, card sdk.ApprovalCard) (string, error) {
	target := resolveCardTargetFromMeta(threadID, c.cfg.DefaultChatID, card.Metadata, "")
	surfaceID := "xtwin-apr-" + sanitizeSurfaceID(nonEmpty(card.ApprovalID, "card"))
	title := nonEmpty(card.Title, fmt.Sprintf("Approval Required | %s", card.ApprovalID))
	buttons := buildApprovalButtons(card)
	if strings.EqualFold(card.Kind, "menu") {
		var (
			existingBiz string
			rev         uint64
			field       *a2uiFieldSpec
		)
		if card.Metadata != nil {
			existingBiz = nonEmpty(card.Metadata["existing_biz_id"], card.Metadata[sdk.MetaKeyExistingMessageID])
			if rawRev := strings.TrimSpace(card.Metadata["menu_revision"]); rawRev != "" {
				if parsed, pErr := strconv.ParseUint(rawRev, 10, 64); pErr == nil {
					rev = parsed
				}
			}
			if lbl := strings.TrimSpace(card.Metadata["menu_input_label"]); lbl != "" {
				field = &a2uiFieldSpec{
					Label:        lbl,
					InitialValue: card.Metadata["menu_input_value"],
					LongText:     strings.EqualFold(strings.TrimSpace(card.Metadata["menu_input_long"]), strTrue),
				}
			}
		}
		return c.sendMenuCardWithOptions(ctx, target, existingBiz, title, strings.TrimSpace(card.Summary), buttons, rev, field)
	}
	var field *a2uiFieldSpec
	if view := sdk.BuildApprovalCardView(card); view.IsDraftReply && view.HasReplyTarget && strings.TrimSpace(card.Summary) != "" {
		field = &a2uiFieldSpec{
			Label:        "Edit Draft Reply",
			InitialValue: strings.TrimSpace(card.Summary),
			LongText:     true,
		}
	}
	body := buildApprovalCaptionBody(card)
	return c.sendAndTrackA2UICardWithField(ctx, target, surfaceID, card.ApprovalID, title, body, buttons, field, true, true)
}

// UpdateCallbackCard implements sdk.InteractiveChannel via `dws chat message update-a2ui-card`.
func (c *Channel) UpdateCallbackCard(ctx context.Context, callbackToken string, outcome sdk.ActionOutcome, _ string) error {
	lookup := nonEmpty(callbackToken, outcome.ApprovalID)
	if lookup == "" {
		return nil
	}
	flowStatus := flowStatusFinish
	statusEmoji := "✅"
	if strings.EqualFold(outcome.Status, "error") {
		flowStatus = flowStatusError
		statusEmoji = "⚠️"
	}
	bizID := c.ensureCardPool().resolveBizID(lookup)
	if bizID == "" {
		return nil
	}
	unlock := c.lockMenuBiz(bizID)
	defer unlock()

	state, found := c.ensureCardPool().markFinished(lookup, flowStatus)
	bizID = nonEmpty(state.BizID, bizID)
	if bizID == "" {
		return nil
	}
	surfaceID := state.SurfaceID
	if !found || surfaceID == "" {
		surfaceID = "xtwin-apr-" + sanitizeSurfaceID(nonEmpty(outcome.ApprovalID, bizID))
	}
	title := nonEmpty(outcome.Title, fmt.Sprintf("Resolved | %s", outcome.ApprovalID))
	c.recordSentCardTitle(title)
	rawBody := strings.TrimSpace(nonEmpty(outcome.Body, outcome.Status))
	if rawBody != "" && !strings.HasPrefix(rawBody, statusEmoji) && !strings.HasPrefix(rawBody, "✅") && !strings.HasPrefix(rawBody, "⚠️") {
		rawBody = statusEmoji + " " + rawBody
	}
	contentJSON, err := EncodeA2UIMessages(buildDeltaA2UICardMessagesWithField(surfaceID, title, rawBody, nil, nil, true))
	if err != nil {
		return err
	}
	args, err := BuildUpdateA2UICardArgs(c.cfg, bizID, contentJSON, flowStatus)
	if err != nil {
		return err
	}
	_, err = c.runJSON(ctx, args)
	return err
}

// StartProgress implements sdk.ProgressChannel via `dws chat message send-a2ui-card` in PROCESSING state.
func (c *Channel) StartProgress(ctx context.Context, ev sdk.Event, agentName, summary string) (string, error) {
	target := resolveEventCardTarget(ev, c.cfg.DefaultChatID)
	if target == "" {
		return "", errcode.ErrParamMissing.WithMsg("dingtalk StartProgress requires conversation_id or sender_open_dingtalk_id")
	}
	surfaceID := "xtwin-prog-" + sanitizeSurfaceID(nonEmpty(ev.RequestID, ev.ID))
	title := fmt.Sprintf("Working | %s", nonEmpty(agentName, "agent"))
	body := fmt.Sprintf("⏳ Processing request: %s", nonEmpty(summary, "running..."))
	return c.sendAndTrackA2UICardWithField(ctx, target, surfaceID, "", title, body, nil, nil, false, true)
}

// UpdateProgress implements sdk.ProgressUpdateChannel via `dws chat message update-a2ui-card` in INPUTTING state.
func (c *Channel) UpdateProgress(ctx context.Context, _ sdk.Event, cardRef, agentName, status string) error {
	bizID := strings.TrimSpace(cardRef)
	body := strings.TrimSpace(status)
	if bizID == "" || body == "" {
		return nil
	}
	unlock := c.lockMenuBiz(bizID)
	defer unlock()
	c.ensureCardPool().markMutated(bizID)
	title := fmt.Sprintf("Working | %s", nonEmpty(agentName, "agent"))
	c.recordSentCardTitle(title)
	surfaceID := c.ensureCardPool().lookupSurfaceID(bizID, "xtwin-prog-"+sanitizeSurfaceID(bizID))
	if !strings.HasPrefix(body, "⏳") {
		body = "⏳ " + body
	}
	contentJSON, err := EncodeA2UIMessages(buildDeltaA2UICardMessagesWithField(surfaceID, title, body, nil, nil, true))
	if err != nil {
		return err
	}
	args, err := BuildUpdateA2UICardArgs(c.cfg, bizID, contentJSON, flowStatusInputting)
	if err != nil {
		return err
	}
	_, err = c.runJSON(ctx, args)
	return err
}

// FinishProgress implements sdk.ProgressChannel via `dws chat message update-a2ui-card` with FINISH or ERROR.
func (c *Channel) FinishProgress(ctx context.Context, _ sdk.Event, cardRef, agentName string, res sdk.DispatchResult, dispatchErr error) error {
	bizID := strings.TrimSpace(cardRef)
	if bizID == "" {
		return nil
	}
	unlock := c.lockMenuBiz(bizID)
	defer unlock()
	flowStatus := flowStatusFinish
	statusEmoji := "✅"
	title := fmt.Sprintf("Completed | %s", nonEmpty(agentName, res.AgentName))
	body := strings.TrimSpace(res.Output)
	if dispatchErr != nil {
		flowStatus = flowStatusError
		statusEmoji = "⚠️"
		title = fmt.Sprintf("Failed | %s", nonEmpty(agentName, "agent"))
		if body == "" {
			body = logger.RedactSecrets(dispatchErr.Error())
		}
	}
	if body == "" {
		body = "Done."
	}
	if !strings.HasPrefix(body, "✅") && !strings.HasPrefix(body, "⚠️") && !strings.HasPrefix(body, "⏳") && !strings.HasPrefix(body, "ℹ️") {
		body = statusEmoji + " " + body
	}
	c.recordSentCardTitle(title)

	state, found := c.ensureCardPool().markFinished(bizID, flowStatus)
	surfaceID := state.SurfaceID
	if !found || surfaceID == "" {
		surfaceID = "xtwin-prog-" + sanitizeSurfaceID(bizID)
	}
	contentJSON, err := EncodeA2UIMessages(buildDeltaA2UICardMessagesWithField(surfaceID, title, body, nil, nil, true))
	if err != nil {
		return err
	}
	args, err := BuildUpdateA2UICardArgs(c.cfg, bizID, contentJSON, flowStatus)
	if err != nil {
		return err
	}
	_, err = c.runJSON(ctx, args)
	return err
}

// SendMenuCard delivers or updates an in-chat `/menu` A2UI card with opaque server-side intent buttons.
func (c *Channel) SendMenuCard(ctx context.Context, threadID, existingBizID, title, markdownBody string, buttons []CardButtonSpec) (string, error) {
	return c.sendMenuCardWithOptions(ctx, threadID, existingBizID, title, markdownBody, buttons, 0, nil)
}

func (c *Channel) lockMenuBiz(key string) func() {
	if c == nil {
		return func() {}
	}
	k := strings.TrimSpace(key)
	if k == "" {
		k = "_default"
	}
	c.cards.menuLockMu.Lock()
	if c.cards.menuBizLocks == nil {
		c.cards.menuBizLocks = make(map[string]*sync.Mutex)
	}
	mu, ok := c.cards.menuBizLocks[k]
	if !ok {
		mu = &sync.Mutex{}
		c.cards.menuBizLocks[k] = mu
	}
	c.cards.menuLockMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

func (c *Channel) shouldSkipMenuRevision(bizID string, revision uint64) bool {
	if c == nil || revision == 0 || strings.TrimSpace(bizID) == "" {
		return false
	}
	c.cards.menuRevMu.Lock()
	defer c.cards.menuRevMu.Unlock()
	if c.cards.menuLastRev == nil {
		return false
	}
	prev, ok := c.cards.menuLastRev[bizID]
	return ok && revision < prev
}

func (c *Channel) recordMenuRevision(bizID string, revision uint64) {
	if c == nil || revision == 0 || strings.TrimSpace(bizID) == "" {
		return
	}
	c.cards.menuRevMu.Lock()
	defer c.cards.menuRevMu.Unlock()
	if c.cards.menuLastRev == nil {
		c.cards.menuLastRev = make(map[string]uint64)
	}
	if prev, ok := c.cards.menuLastRev[bizID]; !ok || revision > prev {
		c.cards.menuLastRev[bizID] = revision
	}
}

func (c *Channel) sendMenuCardWithOptions(ctx context.Context, threadID, existingBizID, title, markdownBody string, buttons []CardButtonSpec, revision uint64, field *a2uiFieldSpec) (string, error) {
	if biz := strings.TrimSpace(existingBizID); biz != "" {
		unlock := c.lockMenuBiz(biz)
		defer unlock()

		if c.shouldSkipMenuRevision(biz, revision) {
			return biz, nil
		}
		c.ensureCardPool().markMutated(biz)
		surfaceID := c.ensureCardPool().lookupSurfaceID(biz, menuSurfaceID)
		contentJSON, err := EncodeA2UIMessages(buildDeltaA2UICardMessagesWithField(surfaceID, title, markdownBody, buttons, field, true))
		if err != nil {
			return "", err
		}
		args, err := BuildUpdateA2UICardArgs(c.cfg, biz, contentJSON, flowStatusInputting)
		if err != nil {
			return "", err
		}
		if _, err := c.runJSON(ctx, args); err != nil {
			return "", err
		}
		c.recordSentCardTitle(title)
		c.recordMenuRevision(biz, revision)
		c.trackNewProcessingCard(ctx, activeCardState{
			BizID:     biz,
			SurfaceID: surfaceID,
			Title:     title,
			UpdatedAt: c.now(),
		})
		return biz, nil
	}
	unlock := c.lockMenuBiz("new:" + strings.TrimSpace(threadID))
	defer unlock()
	bizID, err := c.sendAndTrackA2UICardWithField(ctx, threadID, menuSurfaceID, "", title, markdownBody, buttons, field, true, true)
	if err == nil && bizID != "" {
		c.recordMenuRevision(bizID, revision)
	}
	return bizID, err
}

func (c *Channel) sendAndTrackA2UICardWithField(ctx context.Context, threadID, surfaceID, approvalID, title, markdownBody string, buttons []CardButtonSpec, field *a2uiFieldSpec, activateInputting, captionBody bool) (string, error) {
	c.recordSentCardTitle(title)
	contentJSON, err := EncodeA2UIMessages(buildNewA2UICardMessagesWithField(surfaceID, title, markdownBody, buttons, field, captionBody))
	if err != nil {
		return "", err
	}
	args, err := BuildSendA2UICardArgs(c.cfg, threadID, contentJSON)
	if err != nil {
		return "", err
	}
	res, err := c.runJSON(ctx, args)
	if err != nil {
		return "", err
	}
	if sentID := extractSentMessageID(res); sentID != "" {
		c.recordSentMessageID(sentID)
	}
	bizID := extractA2UIBizID(res)
	if bizID != "" {
		cleanSurface := sanitizeSurfaceID(surfaceID)
		c.trackNewProcessingCard(ctx, activeCardState{
			BizID:      bizID,
			SurfaceID:  cleanSurface,
			ApprovalID: strings.TrimSpace(approvalID),
			Title:      title,
			UpdatedAt:  c.now(),
		})
		if activateInputting {
			cleanBizID := bizID
			c.runCardMaintenanceOp(ctx, "activate_card_inputting", cardMaintenanceInputtingTimeout, func(bgCtx context.Context) {
				unlock := c.lockMenuBiz(cleanBizID)
				defer unlock()
				if !c.ensureCardPool().canRunInitialInputting(cleanBizID) {
					return
				}
				if ackJSON, ackErr := EncodeA2UIMessages(buildInitialAckDeltaMessages(cleanSurface, title)); ackErr == nil {
					if updArgs, argErr := BuildUpdateA2UICardArgs(c.cfg, cleanBizID, ackJSON, flowStatusInputting); argErr == nil {
						if _, updErr := c.runJSON(bgCtx, updArgs); updErr != nil {
							logger.Warn(bgCtx, "failed transitioning dingtalk A2UI card to INPUTTING",
								zap.String("biz_id", cleanBizID),
								zap.String("error", logger.RedactSecrets(updErr.Error())),
							)
						}
					}
				}
			})
		}
	}
	return bizID, nil
}

func (c *Channel) trackNewProcessingCard(ctx context.Context, state activeCardState) {
	evicted := c.ensureCardPool().registerProcessing(state)
	if evicted == nil || strings.TrimSpace(evicted.BizID) == "" {
		return
	}
	evictState := *evicted
	c.runCardMaintenanceOp(ctx, "evict_card_finish", cardMaintenanceEvictTimeout, func(bgCtx context.Context) {
		unlock := c.lockMenuBiz(evictState.BizID)
		defer unlock()
		evictBody := "Card streaming session closed automatically after active card limit was reached."
		contentJSON, err := EncodeA2UIMessages(BuildDeltaA2UICardMessages(evictState.SurfaceID, nonEmpty(evictState.Title, "XTwin"), evictBody, nil))
		if err != nil {
			return
		}
		args, err := BuildUpdateA2UICardArgs(c.cfg, evictState.BizID, contentJSON, flowStatusFinish)
		if err != nil {
			return
		}
		if _, updErr := c.runJSON(bgCtx, args); updErr != nil {
			logger.Warn(bgCtx, "failed finalizing evicted dingtalk A2UI card",
				zap.String("biz_id", evictState.BizID),
				zap.String("error", logger.RedactSecrets(updErr.Error())),
			)
		}
	})
}

func resolveEventCardTarget(ev sdk.Event, defaultChatID string) string {
	return resolveCardTargetFromMeta(ev.ThreadID, defaultChatID, ev.Metadata, ev.ActorID)
}

func resolveCardTargetFromMeta(threadID, defaultChatID string, meta map[string]string, actorID string) string {
	t := strings.TrimSpace(threadID)
	if strings.HasPrefix(t, "dm:") {
		return t
	}
	if meta != nil && (strings.EqualFold(strings.TrimSpace(meta[sdk.MetaKeyChatType]), sdk.ChatTypeDirect) || isDirectEventType(strings.TrimSpace(meta[metaKeyEventType]))) {
		oid := strings.TrimSpace(meta[metaKeySenderOpenID])
		if oid == "" {
			oid = strings.TrimSpace(actorID)
		}
		oid = strings.TrimSpace(strings.TrimPrefix(oid, "dm:"))
		if oid != "" && !strings.HasPrefix(oid, "cid") {
			return "dm:" + oid
		}
	}
	if t != "" {
		return t
	}
	if meta != nil {
		if oid := strings.TrimSpace(meta[metaKeySenderOpenID]); oid != "" {
			return "dm:" + strings.TrimSpace(strings.TrimPrefix(oid, "dm:"))
		}
	}
	return strings.TrimSpace(defaultChatID)
}

func extractA2UIBizID(res map[string]any) string {
	if len(res) == 0 {
		return ""
	}
	containers := []map[string]any{res}
	for _, key := range []string{"result", "data"} {
		if sub := asJSONMap(res[key]); len(sub) > 0 {
			containers = append(containers, sub)
			for _, nestedKey := range []string{"result", "data"} {
				if nested := asJSONMap(sub[nestedKey]); len(nested) > 0 {
					containers = append(containers, nested)
				}
			}
		}
	}
	return firstMapString(containers, "bizId", metaKeyBizID, "cardBizId", "outTrackId")
}

// MenuCardContext implements sdk.MenuCardContextChannel with the DingTalk identifiers
// needed to update a previously delivered menu card in place.
func (c *Channel) MenuCardContext(ev sdk.Event) map[string]string {
	out := map[string]string{}
	if ev.Metadata == nil {
		return out
	}
	if biz := strings.TrimSpace(ev.Metadata["biz_id"]); biz != "" {
		out["existing_biz_id"] = biz
		out["biz_id"] = biz
	}
	if v := strings.TrimSpace(ev.Metadata["sender_open_dingtalk_id"]); v != "" {
		out["sender_open_dingtalk_id"] = v
	}
	if v := strings.TrimSpace(ev.Metadata["event_type"]); v != "" {
		out["event_type"] = v
	}
	return out
}

// OwnerDMThreadID implements sdk.OwnerDMChannel: bare openDingTalkIds become dm:<id> threads.
// Group conversation IDs (cid...), empty dm: prefixes, and purely numeric staff userIds
// (none of which are valid openDingTalkIds for send-a2ui-card) return ("", false).
func (c *Channel) OwnerDMThreadID(ownerID string) (string, bool) {
	id := strings.TrimSpace(ownerID)
	if id == "" || config.IsInvalidDingTalkDMTarget(id) {
		return "", false
	}
	if strings.HasPrefix(id, "dm:") {
		return id, true
	}
	if isAllASCIIUnsignedDigits(id) {
		return "", false
	}
	return "dm:" + id, true
}

func isAllASCIIUnsignedDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// DefaultThreadID implements sdk.OwnerDMChannel.
func (c *Channel) DefaultThreadID() string { return strings.TrimSpace(c.cfg.DefaultChatID) }

// ResolveCallbackRef implements sdk.CardRefChannel: DingTalk tracks cards by biz ID.
func (c *Channel) ResolveCallbackRef(externalRef, _ string) string {
	return strings.TrimSpace(externalRef)
}

// CreateStatusCard implements sdk.CardLifecycleChannel by creating a mutable in-place A2UI status card.
func (c *Channel) CreateStatusCard(ctx context.Context, spec sdk.StatusCardSpec) (string, error) {
	if c == nil {
		return "", errcode.ErrConfigInvalid.WithMsg("dingtalk channel is nil")
	}
	target := nonEmpty(strings.TrimSpace(spec.Target), strings.TrimSpace(c.cfg.DefaultChatID))
	if target == "" {
		return "", errcode.ErrParamMissing.WithMsg("status card target or channels.dingtalk.default_chat_id is required")
	}
	title := strings.TrimSpace(spec.Title)
	body := strings.TrimSpace(spec.Body)
	if title == "" {
		return "", errcode.ErrParamMissing.WithMsg("status card title is required")
	}
	if body == "" {
		return "", errcode.ErrParamMissing.WithMsg("status card body is required")
	}
	surfaceID := strings.TrimSpace(spec.SurfaceID)
	if surfaceID == "" {
		surfaceID = "xtwin-status-" + sanitizeSurfaceID(nonEmpty(spec.IdempotencyKey, "card"))
	} else {
		surfaceID = sanitizeSurfaceID(surfaceID)
	}
	flowStatus, isTerminal := normalizeStatusCardFlowStatus(spec.Status)
	activateInputting := flowStatus == flowStatusInputting || flowStatus == flowStatusProcessing
	bizID, err := c.sendAndTrackA2UICardWithField(ctx, target, surfaceID, "", title, body, nil, nil, activateInputting, false)
	if err != nil {
		return "", err
	}
	if isTerminal && strings.TrimSpace(bizID) != "" {
		if updErr := c.UpdateStatusCard(ctx, bizID, sdk.StatusCardSpec{
			SurfaceID: surfaceID,
			Title:     title,
			Body:      body,
			Status:    flowStatus,
		}); updErr != nil {
			return bizID, updErr
		}
	}
	return bizID, nil
}

// UpdateStatusCard implements sdk.CardLifecycleChannel by updating an existing A2UI card in place.
func (c *Channel) UpdateStatusCard(ctx context.Context, cardRef string, spec sdk.StatusCardSpec) error {
	if c == nil {
		return errcode.ErrConfigInvalid.WithMsg("dingtalk channel is nil")
	}
	bizID := nonEmpty(strings.TrimSpace(cardRef), strings.TrimSpace(spec.CardID))
	if bizID == "" {
		return errcode.ErrParamMissing.WithMsg("status card_id is required")
	}
	title := strings.TrimSpace(spec.Title)
	body := strings.TrimSpace(spec.Body)
	if title == "" && body == "" {
		return errcode.ErrParamMissing.WithMsg("status card title or body is required for update")
	}
	flowStatus, isTerminal := normalizeStatusCardFlowStatus(spec.Status)
	if strings.TrimSpace(spec.Status) == "" {
		flowStatus = flowStatusFinish
		isTerminal = true
	}
	surfaceID := strings.TrimSpace(spec.SurfaceID)
	if surfaceID != "" {
		surfaceID = sanitizeSurfaceID(surfaceID)
	} else {
		surfaceID = c.ensureCardPool().lookupSurfaceID(bizID, "xtwin-status-"+sanitizeSurfaceID(bizID))
	}
	if title != "" {
		c.recordSentCardTitle(title)
	}
	contentJSON, err := EncodeA2UIMessages(buildDeltaA2UICardMessagesWithField(surfaceID, title, body, nil, nil, false))
	if err != nil {
		return err
	}
	args, err := BuildUpdateA2UICardArgs(c.cfg, bizID, contentJSON, flowStatus)
	if err != nil {
		return err
	}
	if _, err := c.runJSON(ctx, args); err != nil {
		return err
	}
	if isTerminal {
		c.ensureCardPool().markFinished(bizID, flowStatus)
	}
	return nil
}

func normalizeStatusCardFlowStatus(raw string) (status string, isTerminal bool) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "", flowStatusProcessing:
		return flowStatusProcessing, false
	case flowStatusInputting:
		return flowStatusInputting, false
	case flowStatusError:
		return flowStatusError, true
	case flowStatusFinish, "DONE", "SUCCEEDED", "SUCCESS":
		return flowStatusFinish, true
	case "EXECUTING", "CONFIRMING", "CONFIRMED":
		return strings.ToUpper(strings.TrimSpace(raw)), false
	case "ABORTED", "TIMEOUT":
		return strings.ToUpper(strings.TrimSpace(raw)), true
	default:
		return flowStatusFinish, true
	}
}
