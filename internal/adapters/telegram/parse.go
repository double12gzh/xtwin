package telegram

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/pkg/sdk"
)

var reTelegramAtMention = regexp.MustCompile(`(?:^|[\s,;:([{"'，、])@([a-zA-Z0-9_-]+)`)

// ParseUpdate converts a Telegram Update (message or callback_query) into a canonical sdk.Event.
// Returns callbackQueryID when an inline button callback needs acknowledgment via answerCallbackQuery.
func ParseUpdate(upd tgUpdate, botUsername string, allowedChats map[string]struct{}) (ev sdk.Event, callbackQueryID string, ok bool) {
	return ParseUpdateWithOwners(upd, botUsername, allowedChats, nil)
}

// ParseUpdateWithOwners converts a Telegram Update into sdk.Event while allowing unmentioned group
// replies from configured workspace owners to pass with bot_addressed=false for passive auto-resolution.
func ParseUpdateWithOwners(upd tgUpdate, botUsername string, allowedChats, ownerIDs map[string]struct{}) (ev sdk.Event, callbackQueryID string, ok bool) {
	if upd.CallbackQuery != nil {
		cq := upd.CallbackQuery
		if cq.From.IsBot {
			return sdk.Event{}, "", false
		}
		if menuIntentID, isMenu := parseMenuCallbackData(cq.Data); isMenu {
			chatID := ""
			cbToken := ""
			msgIDStr := ""
			if cq.Message != nil {
				chatID = strconv.FormatInt(cq.Message.Chat.ID, 10)
				if len(allowedChats) > 0 {
					if _, allowed := allowedChats[chatID]; !allowed {
						return sdk.Event{}, cq.ID, false
					}
				}
				msgIDStr = strconv.FormatInt(cq.Message.MessageID, 10)
				cbToken = fmt.Sprintf("%d:%d", cq.Message.Chat.ID, cq.Message.MessageID)
			}
			meta := map[string]string{
				"action":                "menu_select",
				sdk.MetaKeyMenuIntentID: menuIntentID,
				sdk.MetaKeyIntentID:     menuIntentID,
			}
			if cbToken != "" {
				meta[sdk.MetaKeyCallbackToken] = cbToken
			}
			if msgIDStr != "" {
				meta[sdk.MetaKeyMessageID] = msgIDStr
				meta[sdk.MetaKeyExistingMessageID] = msgIDStr
			}
			return sdk.Event{
				ID:        fmt.Sprintf("tg:cb:%d", upd.UpdateID),
				Channel:   "telegram",
				ActorID:   strconv.FormatInt(cq.From.ID, 10),
				ActorName: formatUserName(cq.From),
				ThreadID:  chatID,
				Kind:      "action",
				Text:      "/menu " + menuIntentID,
				Metadata:  meta,
				Timestamp: time.Now().UTC(),
			}, cq.ID, true
		}
		action, approvalID, selectedOptIdx, valid := parseCallbackDataWithOption(cq.Data)
		if !valid {
			return sdk.Event{}, cq.ID, false
		}
		chatID := ""
		cbToken := ""
		if cq.Message != nil {
			chatID = strconv.FormatInt(cq.Message.Chat.ID, 10)
			if len(allowedChats) > 0 {
				if _, allowed := allowedChats[chatID]; !allowed {
					return sdk.Event{}, cq.ID, false
				}
			}
			cbToken = fmt.Sprintf("%d:%d", cq.Message.Chat.ID, cq.Message.MessageID)
		}
		meta := map[string]string{
			sdk.MetaKeyApprovalID:    approvalID,
			"action":                 action,
			sdk.MetaKeyCallbackToken: cbToken,
		}
		if selectedOptIdx != "" {
			meta[sdk.MetaKeySelectedOptionIndex] = selectedOptIdx
		}
		return sdk.Event{
			ID:        fmt.Sprintf("tg:cb:%d", upd.UpdateID),
			Channel:   "telegram",
			ActorID:   strconv.FormatInt(cq.From.ID, 10),
			ActorName: formatUserName(cq.From),
			ThreadID:  chatID,
			Kind:      "action",
			Text:      action,
			Metadata:  meta,
			Timestamp: time.Now().UTC(),
		}, cq.ID, true
	}

	if upd.Message == nil || upd.Message.From == nil || upd.Message.From.IsBot {
		return sdk.Event{}, "", false
	}
	msg := upd.Message
	chatID := strconv.FormatInt(msg.Chat.ID, 10)
	if len(allowedChats) > 0 {
		if _, allowed := allowedChats[chatID]; !allowed {
			return sdk.Event{}, "", false
		}
	}

	rawText := strings.TrimSpace(msg.Text)
	if rawText == "" {
		rawText = strings.TrimSpace(msg.Caption)
	}
	attachments := extractTelegramPhotoAttachments(msg.Photo)
	if rawText == "" && len(attachments) == 0 {
		return sdk.Event{}, "", false
	}

	actorID := strconv.FormatInt(msg.From.ID, 10)
	isGroup := msg.Chat.Type == sdk.ChatTypeGroup || msg.Chat.Type == "supergroup"
	cleanText, directed, mentioned := normalizeMessageTextWithMention(rawText, botUsername, isGroup)
	botAddressed := !isGroup || mentioned
	if !directed {
		if isGroup {
			if _, isOwner := ownerIDs[actorID]; isOwner && !strings.HasPrefix(strings.TrimSpace(rawText), "/") {
				cleanText = strings.TrimSpace(rawText)
				directed = true
				botAddressed = false
			}
		}
	}
	if directed && cleanText == "" && len(attachments) > 0 {
		cleanText = sdk.PlaceholderImageAttachment
	}
	if !directed || cleanText == "" {
		return sdk.Event{}, "", false
	}

	normChatType := normalizeTelegramChatType(msg.Chat.Type)
	meta := map[string]string{
		"chat_id":            chatID,
		sdk.MetaKeyChatType:  normChatType,
		sdk.MetaKeyMessageID: strconv.FormatInt(msg.MessageID, 10),
	}
	if isGroup {
		if botAddressed {
			meta[sdk.MetaKeyBotAddressed] = "true"
		} else {
			meta[sdk.MetaKeyBotAddressed] = "false"
		}
	}
	if msg.ReplyToMessage != nil && msg.ReplyToMessage.MessageID > 0 {
		meta[sdk.MetaKeyReplyTo] = strconv.FormatInt(msg.ReplyToMessage.MessageID, 10)
		rootMsg := msg.ReplyToMessage
		for rootMsg.ReplyToMessage != nil && rootMsg.ReplyToMessage.MessageID > 0 {
			rootMsg = rootMsg.ReplyToMessage
		}
		meta[sdk.MetaKeyRootMessageID] = strconv.FormatInt(rootMsg.MessageID, 10)
		quoted := strings.TrimSpace(msg.ReplyToMessage.Text)
		if quoted == "" {
			quoted = strings.TrimSpace(msg.ReplyToMessage.Caption)
		}
		if quoted != "" {
			meta[sdk.MetaKeyQuotedText] = quoted
		}
	} else if msg.MessageThreadID > 0 {
		meta[sdk.MetaKeyRootMessageID] = strconv.FormatInt(msg.MessageThreadID, 10)
	}
	if strings.TrimSpace(msg.Chat.Title) != "" {
		meta[sdk.MetaKeyThreadName] = strings.TrimSpace(msg.Chat.Title)
	}
	if mentionedNames, mentionCount := extractTelegramMentions(rawText); mentionCount > 0 {
		meta[sdk.MetaKeyMentionCount] = strconv.Itoa(mentionCount)
		meta[sdk.MetaKeyMentionedNames] = mentionedNames
	}
	msgTS := time.Now().UTC()
	if msg.Date > 0 {
		msgTS = time.Unix(msg.Date, 0).UTC()
	}

	return sdk.Event{
		ID:          fmt.Sprintf("tg:msg:%d:%d", msg.Chat.ID, msg.MessageID),
		Channel:     "telegram",
		ActorID:     actorID,
		ActorName:   formatUserName(*msg.From),
		ThreadID:    chatID,
		Kind:        "message",
		Text:        cleanText,
		Attachments: attachments,
		Metadata:    meta,
		Timestamp:   msgTS,
	}, "", true
}

func extractTelegramMentions(raw string) (string, int) {
	matches := reTelegramAtMention.FindAllStringSubmatch(raw, -1)
	if len(matches) == 0 {
		return "", 0
	}
	seen := make(map[string]struct{}, len(matches))
	names := make([]string, 0, len(matches))
	count := 0
	for _, m := range matches {
		if len(m) < 2 || strings.TrimSpace(m[1]) == "" {
			continue
		}
		count++
		tok := "@" + strings.TrimSpace(m[1])
		key := strings.ToLower(tok)
		if _, dup := seen[key]; !dup {
			seen[key] = struct{}{}
			names = append(names, tok)
		}
	}
	return strings.Join(names, " "), count
}

func extractTelegramPhotoAttachments(photos []tgPhotoSize) []sdk.AttachmentRef {
	if len(photos) == 0 {
		return nil
	}
	bestIdx := -1
	var bestSize int64
	var bestPixels int64
	for i, p := range photos {
		if strings.TrimSpace(p.FileID) == "" {
			continue
		}
		pixels := int64(p.Width) * int64(p.Height)
		if bestIdx < 0 ||
			(p.FileSize > 0 && p.FileSize > bestSize) ||
			(p.FileSize == bestSize && pixels > bestPixels) {
			bestIdx = i
			bestSize = p.FileSize
			bestPixels = pixels
		}
	}
	if bestIdx < 0 {
		return nil
	}
	best := photos[bestIdx]
	return []sdk.AttachmentRef{
		{
			Kind:      sdk.AttachmentKindImage,
			FileID:    strings.TrimSpace(best.FileID),
			MimeType:  "image/jpeg",
			SizeBytes: best.FileSize,
		},
	}
}

func normalizeTelegramChatType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case sdk.ChatTypeGroup, "supergroup":
		return sdk.ChatTypeGroup
	case "private", sdk.ChatTypeDirect:
		return sdk.ChatTypeDirect
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func normalizeMessageTextWithMention(raw, botUsername string, isGroup bool) (string, bool, bool) {
	bot := strings.TrimPrefix(strings.TrimSpace(botUsername), "@")
	out := strings.TrimSpace(raw)
	mentioned := false

	// Normalize `/cmd@BotName rest` -> `/cmd rest` (and ignore `/cmd@OtherBot`).
	if strings.HasPrefix(out, "/") {
		fields := strings.Fields(out)
		if len(fields) > 0 {
			head := fields[0]
			if cmd, target, hasAt := strings.Cut(head, "@"); hasAt {
				if bot != "" && !strings.EqualFold(target, bot) {
					return "", false, false
				}
				fields[0] = cmd
				out = strings.Join(fields, " ")
				mentioned = true
			} else {
				mentioned = true
			}
		}
	}

	if bot != "" {
		atTag := "@" + bot
		if idx := strings.Index(strings.ToLower(out), strings.ToLower(atTag)); idx >= 0 {
			out = strings.TrimSpace(out[:idx] + " " + out[idx+len(atTag):])
			mentioned = true
		}
	}

	if isGroup && bot != "" && !mentioned {
		return "", false, false
	}
	return strings.TrimSpace(out), true, mentioned
}

func parseMenuCallbackData(data string) (string, bool) {
	trimmed := strings.TrimSpace(data)
	var rest string
	switch {
	case strings.HasPrefix(trimmed, menuCallbackPrefix):
		rest = strings.TrimSpace(strings.TrimPrefix(trimmed, menuCallbackPrefix))
	case strings.HasPrefix(trimmed, callbackPrefix+menuCallbackPrefix):
		rest = strings.TrimSpace(strings.TrimPrefix(trimmed, callbackPrefix+menuCallbackPrefix))
	default:
		return "", false
	}
	if rest == "" || len(rest) > 48 {
		return "", false
	}
	return rest, true
}

func parseCallbackDataWithOption(data string) (action, approvalID, selectedOptionIdx string, ok bool) {
	trimmed := strings.TrimSpace(data)
	optRest := ""
	switch {
	case strings.HasPrefix(trimmed, "opt:"):
		optRest = strings.TrimPrefix(trimmed, "opt:")
	case strings.HasPrefix(trimmed, callbackPrefix+"opt:"):
		optRest = strings.TrimPrefix(trimmed, callbackPrefix+"opt:")
	}
	if optRest != "" {
		rawIdx, aprID, found := strings.Cut(optRest, ":")
		if !found || strings.TrimSpace(aprID) == "" {
			return "", "", "", false
		}
		idx, err := strconv.Atoi(strings.TrimSpace(rawIdx))
		if err != nil || idx < 0 {
			return "", "", "", false
		}
		return "approve", strings.TrimSpace(aprID), strconv.Itoa(idx), true
	}
	action, approvalID, ok = parseCallbackData(trimmed)
	return action, approvalID, "", ok
}

func parseCallbackData(data string) (action, approvalID string, ok bool) {
	if !strings.HasPrefix(data, callbackPrefix) {
		return "", "", false
	}
	rest := strings.TrimPrefix(data, callbackPrefix)
	action, approvalID, ok = strings.Cut(rest, ":")
	if !ok || strings.TrimSpace(action) == "" || strings.TrimSpace(approvalID) == "" {
		return "", "", false
	}
	return strings.TrimSpace(action), strings.TrimSpace(approvalID), true
}

func parseCallbackToken(token string) (chatID string, msgID int64, ok bool) {
	c, m, found := strings.Cut(strings.TrimSpace(token), ":")
	if !found || c == "" {
		return "", 0, false
	}
	id, err := strconv.ParseInt(m, 10, 64)
	if err != nil || id <= 0 {
		return "", 0, false
	}
	return c, id, true
}

func formatUserName(u tgUser) string {
	if u.Username != "" {
		return "@" + u.Username
	}
	return strings.TrimSpace(u.FirstName + " " + u.LastName)
}
