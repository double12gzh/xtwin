package dingtalk

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

var reReceiptUnconfirmed = regexp.MustCompile(`^(/\S+)\s+未确认完成，请核对：`)

var commandReceiptEchoPrefixes = []string{
	"已收到 /",
	"上次命令执行中",
	"⚠️ 命令未执行",
	"ℹ️ 未识别的私聊命令",
	"📊 系统状态",
	"✅ 【决策已放行】",
	"🙈 【决策已忽略】",
	"ℹ️ 【决策待核对】",
	"⚠️ 【决策待核对】",
	"📌 【待拍板/决策提醒】",
	"Draft Reply Confirmation |",
	`Draft Reply Confirmation \|`,
	"Approval Required |",
	`Approval Required \|`,
	"XTwin Control Menu",
	"XTwin Help",
	"XTwin Controls",
	"XTwin Scheduled",
	"XTwin 使用帮助",
	"XTwin 操作菜单",
	"XTwin ",
	"Resolved |",
	`Resolved \|`,
	"Working |",
	`Working \|`,
	"Completed |",
	`Completed \|`,
	"Failed |",
	`Failed \|`,
}

func isBotSenderTypeValue(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case sendAsBot, "robot", "chatbot", "app", "system":
		return true
	default:
		return false
	}
}

func isBotPayload(raw map[string]any) bool {
	if len(raw) == 0 {
		return false
	}
	containers := []map[string]any{raw}
	if payload := asJSONMap(raw["payload"]); len(payload) > 0 {
		containers = append(containers, payload)
	}
	if senderObj := asJSONMap(raw["sender"]); len(senderObj) > 0 {
		containers = append(containers, senderObj)
		if isBotSenderTypeValue(anyToString(senderObj["type"])) {
			return true
		}
	}
	for _, m := range containers {
		for _, key := range []string{"sender_type", "senderType", "send_type", "sendType"} {
			if isBotSenderTypeValue(anyToString(m[key])) {
				return true
			}
		}
		for _, key := range []string{"is_bot", "isBot", "sender_is_bot", "senderIsBot", "is_robot", "isRobot", "sender_is_robot", "senderIsRobot"} {
			if isTruthyBool(m[key]) {
				return true
			}
		}
		for _, key := range []string{"sender_chatbot_user_id", "senderChatbotUserId", "sender_robot_code", "senderRobotCode"} {
			if anyToString(m[key]) != "" {
				return true
			}
		}
	}
	return false
}

func isBotAlertMsgType(raw map[string]any) bool {
	if len(raw) == 0 {
		return false
	}
	containers := []map[string]any{raw}
	if payload := asJSONMap(raw["payload"]); len(payload) > 0 {
		containers = append(containers, payload)
	}
	for _, m := range containers {
		msgType := strings.ToLower(strings.TrimSpace(firstNonEmptyString(m["msgtype"], m["msgType"])))
		switch msgType {
		case "interactivecard", "actioncard", "card", msgFormatMarkdown:
			return true
		}
	}
	return false
}

func extractStreamSenderLabel(raw map[string]any, ev sdk.Event) string {
	if label := strings.TrimSpace(ev.ActorName); label != "" {
		return label
	}
	senderObj := asJSONMap(raw["sender"])
	label := firstNonEmptyString(raw["senderNick"], senderObj["nick"], senderObj["name"])
	if label == "" {
		if s, ok := raw["sender"].(string); ok {
			label = strings.TrimSpace(s)
		}
	}
	return label
}

func (c *Channel) isStreamBotAlertMessage(raw map[string]any, ev sdk.Event) bool {
	if ev.Kind == eventKindAction || ev.Kind == eventKindReaction {
		return false
	}
	if isBotAlertMsgType(raw) {
		return true
	}
	if c != nil && c.botAlertSenderRe != nil && !c.isConfiguredOwnerEvent(raw, ev) {
		if label := extractStreamSenderLabel(raw, ev); label != "" && c.botAlertSenderRe.MatchString(label) {
			return true
		}
	}
	return false
}

func isSelfPayload(raw map[string]any) bool {
	if len(raw) == 0 {
		return false
	}
	containers := []map[string]any{raw}
	if payload := asJSONMap(raw["payload"]); len(payload) > 0 {
		containers = append(containers, payload)
	}
	for _, m := range containers {
		for _, key := range []string{"is_self", "isSelf"} {
			if isTruthyBool(m[key]) {
				return true
			}
		}
	}
	return false
}

func isA2UICardEchoPayload(raw map[string]any) bool {
	if len(raw) == 0 {
		return false
	}
	containers := []map[string]any{raw}
	if payload := asJSONMap(raw["payload"]); len(payload) > 0 {
		containers = append(containers, payload)
	}
	for _, m := range containers {
		if firstNonEmptyString(m["flowStatus"], m["flow_status"], m["cardBizId"], m["card_biz_id"]) != "" {
			return true
		}
	}
	return false
}

var dingtalkEchoUnescaper = strings.NewReplacer(
	`\|`, "|",
	`\-`, "-",
	`\(`, "(",
	`\)`, ")",
	`\+`, "+",
	`\_`, "_",
	`\#`, "#",
)

func normalizeCardEchoText(text string) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return ""
	}
	unescaped := dingtalkEchoUnescaper.Replace(trimmed)
	return strings.TrimSpace(strings.TrimLeft(unescaped, "*_# >`"))
}

func normalizeCardEchoFirstLine(text string) string {
	norm := normalizeCardEchoText(text)
	if norm == "" {
		return ""
	}
	if idx := strings.IndexByte(norm, '\n'); idx >= 0 {
		norm = norm[:idx]
	}
	return strings.TrimSpace(strings.TrimRight(norm, "*_` "))
}

func (c *Channel) recordSentCardTitle(title string) {
	norm := normalizeCardEchoFirstLine(title)
	if c == nil || norm == "" {
		return
	}
	c.dedup.sentCardTitles.Add(norm)
}

func (c *Channel) matchesSentCardTitle(text string) bool {
	if c == nil {
		return false
	}
	firstLine := normalizeCardEchoFirstLine(text)
	fullNorm := normalizeCardEchoText(text)
	if firstLine == "" {
		return false
	}
	return c.dedup.sentCardTitles.ContainsOrAny(firstLine, func(title string) bool {
		return len(title) >= 4 && strings.HasPrefix(fullNorm, title)
	})
}

func isCommandReceiptEcho(text string, isSelf bool) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	if strings.Contains(trimmed, "（按钮文案；不代表已提交或已执行）") {
		return true
	}
	normalized := normalizeCardEchoText(trimmed)
	if reReceiptUnconfirmed.MatchString(trimmed) || reReceiptUnconfirmed.MatchString(normalized) {
		return true
	}
	for _, prefix := range commandReceiptEchoPrefixes {
		if strings.HasPrefix(trimmed, prefix) || strings.HasPrefix(normalized, prefix) {
			return true
		}
	}
	if isSelf && (strings.HasPrefix(trimmed, "已收到 ") || strings.HasPrefix(normalized, "已收到 ")) {
		return true
	}
	return false
}

func (c *Channel) matchesRobotCode(raw map[string]any, actorID string) bool {
	if c == nil {
		return false
	}
	robotCode := strings.TrimSpace(c.cfg.RobotCode)
	if robotCode == "" {
		return false
	}
	if actorID == robotCode {
		return true
	}
	for _, key := range []string{
		"sender_id", "senderId",
		metaKeySenderOpenID, "senderOpenDingtalkId",
		"sender_chatbot_user_id", "senderChatbotUserId",
	} {
		if anyToString(raw[key]) == robotCode {
			return true
		}
	}
	return false
}

func (c *Channel) hasConfiguredOwners() bool {
	if c == nil {
		return false
	}
	if strings.TrimSpace(c.cfg.TargetUserID) != "" {
		return true
	}
	return len(c.ownerIDSet()) > 0
}

func (c *Channel) isConfiguredOwnerEvent(raw map[string]any, ev sdk.Event) bool {
	if c == nil {
		return false
	}
	owners := c.ownerIDSet()
	if targetUID := strings.TrimSpace(c.cfg.TargetUserID); targetUID != "" {
		if owners == nil {
			owners = make(map[string]struct{}, 1)
		}
		owners[targetUID] = struct{}{}
	}
	if len(owners) == 0 {
		return false
	}
	for _, cand := range []string{
		ev.ActorID,
		ev.Metadata[metaKeySenderOpenID],
		ev.Metadata[metaKeySenderUserID],
	} {
		if id := strings.TrimSpace(cand); id != "" {
			if _, ok := owners[id]; ok {
				return true
			}
		}
	}
	return matchingSenderActor(raw, owners) != ""
}

func (c *Channel) isSelfEcho(raw map[string]any, ev sdk.Event) bool {
	if c == nil {
		return false
	}
	if msgID := ev.Metadata[sdk.MetaKeyMessageID]; msgID != "" && c.hasSentMessageID(msgID) {
		return true
	}
	if c.matchesRobotCode(raw, ev.ActorID) {
		return true
	}
	if ev.Kind != eventKindAction && ev.Kind != eventKindCard {
		if isA2UICardEchoPayload(raw) || c.matchesSentCardTitle(ev.Text) {
			return true
		}
		if c.replyPrefix != "" && strings.HasPrefix(strings.TrimSpace(ev.Text), c.replyPrefix) {
			return true
		}
		if isCommandReceiptEcho(ev.Text, isSelfPayload(raw)) {
			return true
		}
	}
	if isSelfPayload(raw) && c.hasConfiguredOwners() && !c.isConfiguredOwnerEvent(raw, ev) {
		return true
	}
	return false
}

// shouldDropExternalDirectMessage enforces fail-closed O2O isolation when owners are configured:
// `user_im_message_receive_o2o_all` delivers EVERY 1:1 DM (colleagues, executives, bots).
// When acting as the owner's personal account, non-owner O2O DMs and 1:1 DMs outside the
// configured owner self-DM conversation must never trigger automated replies or dispatches.
func (c *Channel) shouldDropExternalDirectMessage(raw map[string]any, ev sdk.Event) bool {
	if c == nil || !c.hasConfiguredOwners() {
		return false
	}
	if ev.Kind == eventKindAction || ev.Kind == eventKindCard || ev.Kind == eventKindReaction {
		return false
	}
	isDirect := ev.Metadata != nil && (strings.EqualFold(strings.TrimSpace(ev.Metadata[sdk.MetaKeyChatType]), sdk.ChatTypeDirect) ||
		isDirectEventType(strings.TrimSpace(ev.Metadata[metaKeyEventType])))
	if !isDirect {
		return false
	}
	if !c.isConfiguredOwnerEvent(raw, ev) {
		return true
	}
	if ownerDMCID := strings.TrimSpace(c.cfg.OwnerDMConversationID); ownerDMCID != "" && !isUnexpandedEnvPlaceholder(ownerDMCID) {
		convID := strings.TrimSpace(ev.ThreadID)
		if convID == "" && ev.Metadata != nil {
			convID = strings.TrimSpace(ev.Metadata[metaKeyConversationID])
		}
		if convID != "" && convID != ownerDMCID {
			return true
		}
	}
	return false
}

func isControlCommand(ev sdk.Event) bool {
	if ev.Kind == eventKindAction {
		return true
	}
	return strings.HasPrefix(strings.TrimSpace(ev.Text), "/")
}

func commandVerb(ev sdk.Event) string {
	if ev.Kind == eventKindAction {
		return logger.RedactSecrets(nonEmpty(ev.Metadata[eventKindAction], eventKindAction))
	}
	fields := strings.Fields(strings.TrimSpace(ev.Text))
	if len(fields) == 0 {
		return "/"
	}
	return logger.RedactSecrets(fields[0])
}

func (c *Channel) checkCommandFreshness(ctx context.Context, ev sdk.Event, hasTimestamp bool, now time.Time) bool {
	if !hasTimestamp || !isControlCommand(ev) {
		return true
	}
	maxAge := c.cfg.MaxCommandAgeDuration()
	maxSkew := maxAge
	if maxSkew > maxFutureCommandSkew {
		maxSkew = maxFutureCommandSkew
	}
	age := now.Sub(ev.Timestamp)
	if age > maxAge {
		summary := fmt.Sprintf("rejected stale dingtalk command %s (age=%s max_command_age=%s)", commandVerb(ev), age.Round(time.Second), maxAge)
		c.recordRejectedAudit(ctx, ev, "dingtalk.command_stale", summary)
		logger.Warn(ctx, "rejected stale dingtalk control command",
			zap.String("action", "dingtalk.command_stale"),
			zap.String("actor", ev.ActorID),
			zap.Duration("age", age.Round(time.Second)),
			zap.Duration("max_command_age", maxAge),
		)
		return false
	}
	if age < -maxSkew {
		skew := (-age).Round(time.Second)
		summary := fmt.Sprintf("rejected future clock-skewed dingtalk command %s (skew=%s max_skew=%s)", commandVerb(ev), skew, maxSkew)
		c.recordRejectedAudit(ctx, ev, "dingtalk.command_skew", summary)
		logger.Warn(ctx, "rejected future clock-skewed dingtalk control command",
			zap.String("action", "dingtalk.command_skew"),
			zap.String("actor", ev.ActorID),
			zap.Duration("skew", skew),
			zap.Duration("max_skew", maxSkew),
		)
		return false
	}
	return true
}

func (c *Channel) recordRejectedAudit(ctx context.Context, ev sdk.Event, action, summary string) {
	if c == nil || c.auditStore == nil {
		return
	}
	entry := store.AuditEntry{
		RequestID: logger.RequestIDFromContext(ctx),
		Actor:     nonEmpty(ev.ActorID, "anonymous"),
		Action:    action,
		Target:    nonEmpty(ev.ThreadID, channelName),
		Status:    "rejected",
		Summary:   logger.RedactSecrets(summary),
	}
	if err := c.auditStore.RecordAudit(ctx, entry); err != nil {
		logger.Warn(ctx, "failed recording dingtalk rejected command audit",
			zap.String("action", action),
			zap.Error(err),
		)
	}
}
