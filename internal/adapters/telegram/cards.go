package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func buildTelegramMenuMarkup(rawButtonsJSON string) tgInlineMarkup {
	trimmed := strings.TrimSpace(rawButtonsJSON)
	if trimmed == "" {
		return tgInlineMarkup{}
	}
	var specs []tgMenuButtonSpec
	if json.Unmarshal([]byte(trimmed), &specs) != nil || len(specs) == 0 {
		return tgInlineMarkup{}
	}
	rows := make([][]tgInlineButton, 0, len(specs))
	var pending *tgInlineButton
	flush := func() {
		if pending != nil {
			rows = append(rows, []tgInlineButton{*pending})
			pending = nil
		}
	}
	for _, spec := range specs {
		lbl := strings.TrimSpace(spec.Label)
		if lbl == "" {
			continue
		}
		var intentID string
		if spec.Context != nil {
			if s, ok := spec.Context[sdk.MetaKeyMenuIntentID].(string); ok && strings.TrimSpace(s) != "" {
				intentID = strings.TrimSpace(s)
			} else if s, ok := spec.Context[sdk.MetaKeyIntentID].(string); ok && strings.TrimSpace(s) != "" {
				intentID = strings.TrimSpace(s)
			}
		}
		if intentID == "" {
			continue
		}
		cbData := menuCallbackPrefix + intentID
		if len(cbData) >= 64 {
			continue
		}
		btn := tgInlineButton{Text: lbl, CallbackData: cbData}
		if len([]rune(lbl)) <= 20 {
			if pending == nil {
				cp := btn
				pending = &cp
			} else {
				rows = append(rows, []tgInlineButton{*pending, btn})
				pending = nil
			}
		} else {
			flush()
			rows = append(rows, []tgInlineButton{btn})
		}
	}
	flush()
	return tgInlineMarkup{InlineKeyboard: rows}
}

func (c *Channel) sendMenuCard(ctx context.Context, threadID string, card sdk.ApprovalCard) (string, error) {
	target := strings.TrimSpace(threadID)
	if target == "" {
		target = strings.TrimSpace(c.cfg.DefaultChatID)
	}
	title := strings.TrimSpace(card.Title)
	if title == "" {
		title = "XTwin Control Menu"
	}
	text := title
	if summary := strings.TrimSpace(card.Summary); summary != "" {
		text = title + "\n\n" + summary
	}
	var rawBtns, existingID string
	if card.Metadata != nil {
		rawBtns = card.Metadata[sdk.MetaKeyMenuButtonsJSON]
		existingID = strings.TrimSpace(card.Metadata[sdk.MetaKeyExistingMessageID])
	}
	markup := buildTelegramMenuMarkup(rawBtns)

	if existingID != "" {
		editChatID := target
		var editMsgID int64
		if cID, mID, ok := parseCallbackToken(existingID); ok {
			editChatID = cID
			editMsgID = mID
		} else if mID, err := strconv.ParseInt(existingID, 10, 64); err == nil && mID > 0 {
			editMsgID = mID
		}
		if editChatID != "" && editMsgID > 0 {
			payload := map[string]any{
				"chat_id":    editChatID,
				"message_id": editMsgID,
				"text":       text,
			}
			if len(markup.InlineKeyboard) > 0 {
				payload["reply_markup"] = markup
			}
			if _, err := c.callAPI(ctx, c.client, "editMessageText", payload); err != nil {
				return "", err
			}
			return strconv.FormatInt(editMsgID, 10), nil
		}
	}

	if target == "" {
		return "", errcode.ErrParamMissing.WithMsg("SendApprovalCard requires threadID or channels.telegram.default_chat_id")
	}
	payload := map[string]any{
		"chat_id": target,
		"text":    text,
	}
	if len(markup.InlineKeyboard) > 0 {
		payload["reply_markup"] = markup
	}
	rawRes, err := c.callAPI(ctx, c.client, "sendMessage", payload)
	if err != nil {
		return "", err
	}
	var sent tgMessage
	if err := json.Unmarshal(rawRes, &sent); err == nil && sent.MessageID > 0 {
		return strconv.FormatInt(sent.MessageID, 10), nil
	}
	return "", nil
}

// SendApprovalCard implements sdk.InteractiveChannel by delivering a message with Approve/Defer/Reject buttons (or `/menu` inline keyboard).
func (c *Channel) SendApprovalCard(ctx context.Context, threadID string, card sdk.ApprovalCard) (string, error) {
	if strings.EqualFold(strings.TrimSpace(card.Kind), "menu") {
		return c.sendMenuCard(ctx, threadID, card)
	}
	target := strings.TrimSpace(threadID)
	if target == "" {
		target = strings.TrimSpace(c.cfg.DefaultChatID)
	}
	if target == "" {
		return "", errcode.ErrParamMissing.WithMsg("SendApprovalCard requires threadID or channels.telegram.default_chat_id")
	}
	view := sdk.BuildApprovalCardView(card)
	lines := []string{
		view.Title,
		fmt.Sprintf("%s: %s", view.IDLabel, view.IDValue),
		fmt.Sprintf("Subject: %s", view.Subject),
	}
	if view.AgentName != "" {
		lines = append(lines, fmt.Sprintf("Target Agent: %s", view.AgentName))
	}
	if view.SourceURL != "" {
		lines = append(lines, fmt.Sprintf("Source: %s", view.SourceURL))
	}
	if view.IsDraftReply {
		if view.HasReplyTarget && view.DeliveryTarget != "" {
			lines = append(lines, fmt.Sprintf("将发送到: %s", view.DeliveryTarget))
		} else if !view.HasReplyTarget {
			lines = append(lines, "投递目标: 仅确认结单（无外部会话，不重发消息）")
		}
	}
	if view.OriginalText != "" {
		lines = append(lines, "", "Original Message:", view.OriginalText)
	}
	if view.Question != "" {
		lines = append(lines, "", "Question: "+view.Question)
	}
	if view.Summary != "" {
		if view.IsDraftReply {
			label := "Proposed Reply:"
			if !view.HasReplyTarget {
				label = "Report Summary:"
			}
			lines = append(lines, "", label, view.Summary)
		} else {
			lines = append(lines, "", view.Summary)
		}
	}
	if view.ConfirmURL != "" {
		lines = append(lines, "", fmt.Sprintf("[Open Confirm / Edit Page](%s)", view.ConfirmURL))
	}

	var markup tgInlineMarkup
	if len(view.Actions) > 0 {
		rows := make([][]tgInlineButton, 0, len(view.Actions))
		optIdx := 0
		for _, act := range view.Actions {
			cbData := callbackPrefix + act.ID + ":" + card.ApprovalID
			if act.Metadata != nil && act.Metadata[sdk.MetaKeySelectedOption] != "" {
				cbData = fmt.Sprintf("opt:%d:%s", optIdx, card.ApprovalID)
				optIdx++
			}
			if len(cbData) > 64 && act.ID == sdk.ApprovalActionApproveSimilar {
				continue
			}
			rows = append(rows, []tgInlineButton{{Text: act.Label, CallbackData: cbData}})
		}
		markup = tgInlineMarkup{InlineKeyboard: rows}
	}
	rawRes, err := c.callAPI(ctx, c.client, "sendMessage", map[string]any{
		"chat_id":      target,
		"text":         strings.Join(lines, "\n"),
		"reply_markup": markup,
	})
	if err != nil {
		return "", err
	}
	var sent tgMessage
	if err := json.Unmarshal(rawRes, &sent); err == nil && sent.MessageID > 0 {
		return strconv.FormatInt(sent.MessageID, 10), nil
	}
	return "", nil
}

// MenuCardContext implements sdk.MenuCardContextChannel: action/card events carry the
// reference of the previously sent card so /menu updates it in place.
func (c *Channel) MenuCardContext(ev sdk.Event) map[string]string {
	out := map[string]string{}
	if ev.Metadata == nil || !isMenuActionEvent(ev) {
		return out
	}
	if cb := strings.TrimSpace(ev.Metadata[sdk.MetaKeyCallbackToken]); cb != "" {
		out[sdk.MetaKeyExistingMessageID] = cb
		return out
	}
	if mid := strings.TrimSpace(ev.Metadata[sdk.MetaKeyMessageID]); mid != "" {
		out[sdk.MetaKeyExistingMessageID] = mid
	}
	return out
}

func isMenuActionEvent(ev sdk.Event) bool {
	if strings.EqualFold(strings.TrimSpace(ev.Kind), "action") || strings.EqualFold(strings.TrimSpace(ev.Kind), "card") {
		return true
	}
	if ev.Metadata == nil {
		return false
	}
	return strings.TrimSpace(ev.Metadata[sdk.MetaKeyMenuIntentID]) != "" || strings.TrimSpace(ev.Metadata[sdk.MetaKeyIntentID]) != ""
}

// ResolveCallbackRef implements sdk.CardRefChannel, prefixing a bare message ID with
// the thread (or default chat) so UpdateCallbackCard can parse chat_id:message_id.
func (c *Channel) ResolveCallbackRef(externalRef, threadID string) string {
	tok := strings.TrimSpace(externalRef)
	if tok == "" || strings.Contains(tok, ":") {
		return tok
	}
	if t := strings.TrimSpace(threadID); t != "" {
		return t + ":" + tok
	}
	if d := strings.TrimSpace(c.cfg.DefaultChatID); d != "" {
		return d + ":" + tok
	}
	return tok
}

// UpdateCallbackCard implements sdk.InteractiveChannel by replacing the inline keyboard message with the outcome.
func (c *Channel) UpdateCallbackCard(ctx context.Context, callbackToken string, outcome sdk.ActionOutcome, _ string) error {
	tok := strings.TrimSpace(callbackToken)
	if tok != "" && !strings.Contains(tok, ":") && strings.TrimSpace(c.cfg.DefaultChatID) != "" {
		tok = strings.TrimSpace(c.cfg.DefaultChatID) + ":" + tok
	}
	chatID, msgID, ok := parseCallbackToken(tok)
	if !ok {
		return nil
	}
	text := fmt.Sprintf("%s\n\n%s", outcome.Title, outcome.Body)
	_, err := c.callAPI(ctx, c.client, "editMessageText", map[string]any{
		"chat_id":    chatID,
		"message_id": msgID,
		"text":       text,
	})
	return err
}

func (c *Channel) answerCallbackQuery(ctx context.Context, queryID string) error {
	_, err := c.callAPI(ctx, c.client, "answerCallbackQuery", map[string]any{
		"callback_query_id": queryID,
	})
	return err
}
