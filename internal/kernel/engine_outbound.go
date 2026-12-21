package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func channelAsInteractive(ch sdk.Channel) (sdk.InteractiveChannel, bool) {
	if !sdk.ResolveChannelCapabilities(ch).SupportsInteractiveCards {
		return nil, false
	}
	ic, ok := ch.(sdk.InteractiveChannel)
	return ic, ok
}

func resolveChannelCallbackToken(ch sdk.Channel, externalRef, threadID string) string {
	tok := strings.TrimSpace(externalRef)
	if tok == "" || !sdk.ResolveChannelCapabilities(ch).SupportsCardRef {
		return tok
	}
	if ref, ok := ch.(sdk.CardRefChannel); ok {
		return ref.ResolveCallbackRef(tok, strings.TrimSpace(threadID))
	}
	return tok
}

func channelAsOwnerDM(ch sdk.Channel) (sdk.OwnerDMChannel, bool) {
	if !sdk.ResolveChannelCapabilities(ch).SupportsOwnerDM {
		return nil, false
	}
	dm, ok := ch.(sdk.OwnerDMChannel)
	return dm, ok
}

func channelAsCommentReply(ch sdk.Channel) (sdk.CommentReplyChannel, bool) {
	if !sdk.ResolveChannelCapabilities(ch).SupportsCommentReplies {
		return nil, false
	}
	crc, ok := ch.(sdk.CommentReplyChannel)
	return crc, ok
}

func (e *Engine) sendApprovalCardWithOutbox(ctx context.Context, targetCh sdk.InteractiveChannel, threadID string, card sdk.ApprovalCard) (string, error) {
	if e.outbox == nil {
		return targetCh.SendApprovalCard(ctx, threadID, card)
	}
	var externalRef string
	payload := map[string]string{
		sdk.MetaKeyApprovalID: card.ApprovalID,
		"kind":                card.Kind,
		"channel":             targetCh.Name(),
		"thread_id":           threadID,
	}
	out, err := e.outbox.Run(ctx, "channel.send_card", "approval_card:"+card.ApprovalID, payload, func(runCtx context.Context) (string, error) {
		ref, sendErr := targetCh.SendApprovalCard(runCtx, threadID, card)
		if sendErr != nil {
			return "", sendErr
		}
		externalRef = ref
		raw, _ := json.Marshal(map[string]string{"external_ref": ref})
		return string(raw), nil
	})
	if err != nil {
		return "", err
	}
	if out.Cached && externalRef == "" && out.ResultJSON != "" {
		var parsed struct {
			ExternalRef string `json:"external_ref"`
		}
		if json.Unmarshal([]byte(out.ResultJSON), &parsed) == nil {
			externalRef = parsed.ExternalRef
		}
	}
	return externalRef, nil
}

func (e *Engine) deliverApprovalCard(ctx context.Context, apr store.Approval, ev sdk.Event, summary string) {
	var payload ApprovalPayload
	_ = json.Unmarshal([]byte(apr.PayloadJSON), &payload)
	confirmURL := e.MintActionConfirmURL(apr)

	cardMeta := map[string]string{}
	for _, srcMeta := range []map[string]string{payload.Metadata, ev.Metadata} {
		if srcMeta == nil {
			continue
		}
		for _, k := range []string{sdk.MetaKeyChatType, "event_type", "sender_open_dingtalk_id"} {
			if v := strings.TrimSpace(srcMeta[k]); v != "" {
				cardMeta[k] = v
			}
		}
	}
	if confirmURL != "" {
		cardMeta[sdk.MetaKeyConfirmURL] = confirmURL
	}
	if strings.TrimSpace(payload.Question) != "" {
		cardMeta["question"] = strings.TrimSpace(payload.Question)
	}
	elig := EvaluateApprovalAllowSimilarForApproval(apr, payload)
	if payload.Metadata != nil {
		if toolName := strings.TrimSpace(payload.Metadata[store.ApprovalMetaToolName]); toolName != "" {
			cardMeta[sdk.MetaKeyToolName] = toolName
		}
	}
	if elig.RiskLevel != "" {
		cardMeta[sdk.MetaKeyRiskLevel] = elig.RiskLevel
	}

	var targetCh sdk.InteractiveChannel
	targetThread := strings.TrimSpace(ev.ThreadID)
	cfg := e.currentConfig()
	if cp, ok := e.currentPlugins().(ChannelProvider); ok && cp != nil {
		for _, ch := range cp.Channels() {
			ic, isIC := channelAsInteractive(ch)
			if !isIC {
				continue
			}
			if ch.Name() == ev.Channel {
				targetCh = ic
				break
			}
			if targetCh == nil {
				targetCh = ic
			}
		}
	}
	if targetCh == nil {
		if ctxCh, isIC := channelAsInteractive(sourceChannelFromContext(ctx)); isIC {
			targetCh = ctxCh
		}
	}
	if targetCh != nil {
		// Operator approval cards (which carry Approve/Reject controls and signed confirm URLs)
		// must ALWAYS be delivered to the configured Owner DM when available — never leaked
		// back to a third-party DM, bot chat, or external group thread.
		if ownerThread := e.Radar().ResolveOwnerDMThread(ctx, targetCh.Name()); ownerThread != "" {
			targetThread = ownerThread
			delete(cardMeta, "sender_open_dingtalk_id")
			delete(cardMeta, sdk.MetaKeyChatType)
			delete(cardMeta, "event_type")
		} else if targetCh.Name() != ev.Channel || targetThread == "" {
			targetThread = ""
			if cfg != nil && len(cfg.Gate.OwnerIDs) > 0 {
				targetThread = strings.TrimSpace(cfg.Gate.OwnerIDs[0])
			}
		}
		var metaArg map[string]string
		if len(cardMeta) > 0 {
			metaArg = cardMeta
		}
		ref, err := e.sendApprovalCardWithOutbox(ctx, targetCh, targetThread, sdk.ApprovalCard{
			ApprovalID:           apr.ID,
			Kind:                 apr.Kind,
			Subject:              apr.Subject,
			AgentName:            apr.TargetAgent,
			Summary:              guard.TruncateRunes(summary, 400),
			Question:             payload.Question,
			Options:              payload.Options,
			AllowSimilarEligible: elig.Eligible,
			Attention:            AttentionFromApproval(apr, confirmURL),
			Metadata:             metaArg,
		})
		if err != nil {
			logger.Warn(ctx, "failed sending approval card", zap.String("approval_id", apr.ID), zap.String("channel", targetCh.Name()), zap.Error(err))
			return
		}
		if ref != "" {
			_ = e.store.SetApprovalExternalRef(ctx, apr.ID, ref)
		}
		return
	}

	// Plain-text fallback for non-interactive channels when mounted.
	plainCh := e.Radar().ResolveChannelWithContext(ctx, ev.Channel)
	if plainCh == nil {
		return
	}
	plainThread := e.Radar().ResolveOwnerDMThread(ctx, plainCh.Name())
	if plainThread == "" {
		plainThread = targetThread
	}
	if plainThread == "" {
		return
	}
	replyPrefix := ""
	if cfg != nil {
		replyPrefix = cfg.Identity.ReplyPrefix
	}
	lines := []string{
		fmt.Sprintf("%s Approval Pending | %s", replyPrefix, apr.ID),
		fmt.Sprintf("Subject: %s (%s)", apr.Subject, apr.TargetAgent),
	}
	if strings.TrimSpace(payload.Question) != "" {
		lines = append(lines, "Question: "+strings.TrimSpace(payload.Question))
	}
	if strings.TrimSpace(summary) != "" {
		lines = append(lines, "", guard.TruncateRunes(summary, 400))
	}
	if confirmURL != "" {
		lines = append(lines, "", "Confirm in Browser: "+confirmURL)
	}
	lines = append(lines, "", fmt.Sprintf("Run: xtwin approval approve %s", apr.ID))
	body := strings.Join(lines, "\n")

	if e.outbox != nil {
		idemKey := "approval_card:" + apr.ID
		effPayload := map[string]string{
			sdk.MetaKeyApprovalID: apr.ID,
			"channel":             plainCh.Name(),
			"thread_id":           plainThread,
		}
		if _, sendErr := e.outbox.Run(ctx, "channel.send_approval_notice", idemKey, effPayload, func(runCtx context.Context) (string, error) {
			if err := plainCh.Send(runCtx, plainThread, body, nil); err != nil {
				return "", err
			}
			return outboxSentOKJSON, nil
		}); sendErr != nil {
			logger.Warn(ctx, "failed sending plain approval notice",
				zap.String("approval_id", apr.ID),
				zap.String("channel", plainCh.Name()),
				zap.String("error", logger.RedactSecrets(sendErr.Error())),
			)
		}
		return
	}
	if sendErr := plainCh.Send(ctx, plainThread, body, nil); sendErr != nil {
		logger.Warn(ctx, "failed sending plain approval notice",
			zap.String("approval_id", apr.ID),
			zap.String("channel", plainCh.Name()),
			zap.String("error", logger.RedactSecrets(sendErr.Error())),
		)
	}
}

func (e *Engine) updateExternalApprovalCard(ctx context.Context, apr store.Approval, fallbackChannel string, outcome sdk.ActionOutcome, actorID string) {
	if e == nil || strings.TrimSpace(apr.ExternalRef) == "" {
		return
	}
	ch := e.Radar().ResolveChannelWithContext(ctx, guard.NonEmpty(apr.Channel, fallbackChannel))
	if ch == nil {
		return
	}
	ic, ok := channelAsInteractive(ch)
	if !ok {
		return
	}
	tok := resolveChannelCallbackToken(ch, apr.ExternalRef, apr.ThreadID)
	e.runSideEffect(ctx, "channel.update_external_card", externalCardUpdateTimeout, func(bgCtx context.Context) {
		if err := ic.UpdateCallbackCard(bgCtx, tok, outcome, actorID); err != nil {
			logger.Warn(bgCtx, "failed updating interactive callback card",
				zap.String("approval_id", apr.ID),
				zap.String("channel", ch.Name()),
				zap.String("error", logger.RedactSecrets(err.Error())),
			)
		}
	})
}

// SendChannelReply delivers an outbound channel message protected by the Outbox EffectRunner.
func (e *Engine) SendChannelReply(ctx context.Context, ch sdk.Channel, ev sdk.Event, text string, meta map[string]string) error {
	if ch == nil {
		return errcode.ErrParamMissing.WithMsg("channel is required")
	}
	ctx = e.AttachSubprocessContext(ctx, ev)
	if e.outbox == nil {
		return ch.Send(ctx, ev.ThreadID, text, meta)
	}
	chName := guard.NonEmpty(strings.TrimSpace(ev.Channel), ch.Name())
	msgID := guard.NonEmpty(strings.TrimSpace(ev.ID), guard.NonEmpty(strings.TrimSpace(ev.RequestID), logger.RequestIDFromContext(ctx)))
	if msgID == "" {
		return ch.Send(ctx, ev.ThreadID, text, meta)
	}
	idemKey := "reply:" + chName + ":" + msgID
	payload := map[string]string{
		"channel":   chName,
		"thread_id": ev.ThreadID,
		"event_id":  ev.ID,
	}
	_, err := e.outbox.Run(ctx, "channel.send", idemKey, payload, func(runCtx context.Context) (string, error) {
		if sendErr := ch.Send(runCtx, ev.ThreadID, text, meta); sendErr != nil {
			return "", sendErr
		}
		return outboxSentOKJSON, nil
	})
	return err
}
