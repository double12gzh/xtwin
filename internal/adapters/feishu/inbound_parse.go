package feishu

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/pkg/sdk"
)

// ParseInboundEvent converts a raw lark-cli or webhook JSON event line into a canonical sdk.Event.
func ParseInboundEvent(eventKey, rawLine string) (sdk.Event, bool) {
	return ParseInboundEventWithBot(eventKey, rawLine, "")
}

// ParseInboundEventWithBot converts either flattened lark-cli NDJSON or nested Feishu Event v2 JSON
// into a canonical sdk.Event, filtering bot self-messages and unmentioned group chatter.
func ParseInboundEventWithBot(eventKey, rawLine, botOpenID string) (sdk.Event, bool) {
	return ParseInboundEventWithBotAndOwners(eventKey, rawLine, botOpenID, nil)
}

// ParseInboundEventWithBotAndOwners converts Feishu IM events into sdk.Event while allowing
// unmentioned group replies from configured workspace owners to pass with bot_addressed=false
// for passive draft auto-resolution.
func ParseInboundEventWithBotAndOwners(eventKey, rawLine, botOpenID string, ownerIDs map[string]struct{}) (sdk.Event, bool) {
	if eventKey == "drive.notice.comment_add_v1" {
		return ParseCommentNoticeEvent(rawLine)
	}
	if eventKey == "card.action.trigger" {
		if act, ok := ParseCardActionEvent(rawLine); ok {
			meta := map[string]string{
				"action":                 act.Action,
				sdk.MetaKeyCallbackToken: act.CallbackToken,
				"event_key":              eventKey,
			}
			if strings.TrimSpace(act.ApprovalID) != "" {
				meta[sdk.MetaKeyApprovalID] = act.ApprovalID
			}
			if strings.TrimSpace(act.SelectedOption) != "" {
				meta[sdk.MetaKeySelectedOption] = strings.TrimSpace(act.SelectedOption)
			}
			for k, v := range act.Metadata {
				if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
					meta[k] = v
				}
			}
			menuIntentID := strings.TrimSpace(meta[sdk.MetaKeyMenuIntentID])
			evID := strings.TrimSpace(meta["event_id"])
			if evID == "" {
				if menuIntentID != "" {
					ref := strings.TrimSpace(act.CallbackToken)
					if ref == "" {
						ref = strings.TrimSpace(meta[sdk.MetaKeyExistingMessageID])
					}
					evID = fmt.Sprintf("card:menu:%s:%s", menuIntentID, ref)
				} else {
					evID = fmt.Sprintf("card:%s:%s", act.ApprovalID, act.CallbackToken)
				}
			}
			evText := act.Action
			if menuIntentID != "" {
				evText = "/menu " + menuIntentID
			}
			return sdk.Event{
				ID:        evID,
				Channel:   "feishu",
				ActorID:   act.ActorID,
				ThreadID:  act.ThreadID,
				Kind:      "action",
				Text:      evText,
				Metadata:  meta,
				Timestamp: time.Now().UTC(),
			}, true
		}
		return sdk.Event{}, false
	}
	if strings.Contains(strings.ToLower(strings.TrimSpace(eventKey)), "reaction") {
		return parseFeishuReactionEvent(eventKey, rawLine, botOpenID, ownerIDs)
	}

	var envelope map[string]any
	if err := json.Unmarshal([]byte(rawLine), &envelope); err != nil {
		return sdk.Event{}, false
	}

	var (
		eventID    string
		actorID    string
		senderType string
		chatID     string
		chatType   string
		chatName   string
		msgType    string
		msgID      string
		parentID   string
		rootID     string
		rawContent string
		mentions   []any
	)

	if evMap, ok := envelope["event"].(map[string]any); ok {
		// Standard nested Feishu Event v2 envelope.
		header, _ := envelope["header"].(map[string]any)
		eventID, _ = header["event_id"].(string)
		msgMap, _ := evMap["message"].(map[string]any)
		senderMap, _ := evMap["sender"].(map[string]any)
		senderIDMap, _ := senderMap["sender_id"].(map[string]any)
		actorID, _ = senderIDMap["open_id"].(string)
		senderType, _ = senderMap["sender_type"].(string)
		chatID, _ = msgMap["chat_id"].(string)
		chatType, _ = msgMap["chat_type"].(string)
		chatName, _ = msgMap["chat_name"].(string)
		msgType, _ = msgMap["message_type"].(string)
		if msgType == "" {
			msgType, _ = msgMap["msg_type"].(string)
		}
		msgID, _ = msgMap["message_id"].(string)
		parentID, _ = msgMap["parent_id"].(string)
		rootID, _ = msgMap["root_id"].(string)
		rawContent, _ = msgMap["content"].(string)
		mentions, _ = msgMap["mentions"].([]any)
	} else {
		// Flattened native `lark-cli event consume` NDJSON envelope.
		eventID, _ = envelope["event_id"].(string)
		actorID, _ = envelope["sender_id"].(string)
		senderType, _ = envelope["sender_type"].(string)
		chatID, _ = envelope["chat_id"].(string)
		chatType, _ = envelope["chat_type"].(string)
		chatName, _ = envelope["chat_name"].(string)
		msgType, _ = envelope["msg_type"].(string)
		if msgType == "" {
			msgType, _ = envelope["message_type"].(string)
		}
		msgID, _ = envelope["message_id"].(string)
		if msgID == "" {
			msgID, _ = envelope["id"].(string)
		}
		parentID, _ = envelope["parent_id"].(string)
		rootID, _ = envelope["root_id"].(string)
		rawContent, _ = envelope["content"].(string)
		mentions, _ = envelope["mentions"].([]any)
	}

	// Ignore bot self-messages to prevent reply loops.
	stLower := strings.ToLower(strings.TrimSpace(senderType))
	if stLower == identityBot || stLower == senderTypeApp {
		return sdk.Event{}, false
	}
	botID := strings.TrimSpace(botOpenID)
	if botID != "" && actorID == botID {
		return sdk.Event{}, false
	}

	normChatType := normalizeFeishuChatType(chatType)
	isGroup := normChatType == sdk.ChatTypeGroup
	botAddressed := !isGroup

	// In group chats with a known botOpenID, only respond when the bot is explicitly mentioned,
	// except allow unmentioned owner replies through with bot_addressed=false for passive auto-resolve.
	if isGroup {
		if botID != "" {
			if mentionsContain(mentions, botID) {
				botAddressed = true
			} else if _, isOwner := ownerIDs[strings.TrimSpace(actorID)]; isOwner {
				botAddressed = false
			} else {
				return sdk.Event{}, false
			}
		} else {
			botAddressed = len(mentions) > 0
		}
	}

	text, attachments := extractFeishuContentAndAttachments(msgType, rawContent)
	text = stripMentionNames(text, mentions)
	if text == "" && len(attachments) > 0 {
		text = sdk.PlaceholderImageAttachment
	}
	if text == "" {
		return sdk.Event{}, false
	}
	if isGroup && strings.HasPrefix(text, "/") {
		botAddressed = true
	}
	if eventID == "" {
		eventID = msgID
	}
	meta := map[string]string{
		"chat_id":            chatID,
		sdk.MetaKeyChatType:  normChatType,
		sdk.MetaKeyMessageID: msgID,
		"event_key":          eventKey,
	}
	if isGroup {
		if botAddressed {
			meta[sdk.MetaKeyBotAddressed] = "true"
		} else {
			meta[sdk.MetaKeyBotAddressed] = "false"
		}
	}
	if strings.TrimSpace(parentID) != "" {
		meta["parent_id"] = strings.TrimSpace(parentID)
		meta[sdk.MetaKeyReplyTo] = strings.TrimSpace(parentID)
	}
	if strings.TrimSpace(rootID) != "" {
		meta["root_id"] = strings.TrimSpace(rootID)
		meta[sdk.MetaKeyRootMessageID] = strings.TrimSpace(rootID)
	} else if strings.TrimSpace(parentID) != "" {
		meta[sdk.MetaKeyRootMessageID] = strings.TrimSpace(parentID)
	}
	if strings.TrimSpace(chatName) != "" {
		meta[sdk.MetaKeyThreadName] = strings.TrimSpace(chatName)
	}
	if len(mentions) > 0 {
		meta[sdk.MetaKeyMentionCount] = strconv.Itoa(len(mentions))
		if mentionedNames := extractFeishuMentionedNames(mentions); mentionedNames != "" {
			meta[sdk.MetaKeyMentionedNames] = mentionedNames
		}
	}
	if quoted := extractFeishuQuotedText(envelope); quoted != "" {
		meta[sdk.MetaKeyQuotedText] = quoted
	}
	return sdk.Event{
		ID:          eventID,
		Channel:     "feishu",
		ActorID:     actorID,
		ThreadID:    chatID,
		Kind:        eventKey,
		Text:        text,
		Attachments: attachments,
		Metadata:    meta,
		Timestamp:   time.Now().UTC(),
	}, true
}

func normalizeFeishuChatType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case sdk.ChatTypeGroup:
		return sdk.ChatTypeGroup
	case "p2p", sdk.ChatTypeDirect, "private":
		return sdk.ChatTypeDirect
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func extractFeishuQuotedText(envelope map[string]any) string {
	for _, key := range []string{sdk.MetaKeyQuotedText, "parent_content", "quote_content"} {
		if s, ok := envelope[key].(string); ok && strings.TrimSpace(s) != "" {
			return extractTextFromContent(s)
		}
	}
	if evMap, ok := envelope["event"].(map[string]any); ok {
		if msgMap, ok2 := evMap["message"].(map[string]any); ok2 {
			for _, key := range []string{sdk.MetaKeyQuotedText, "parent_content", "quote_content"} {
				if s, ok3 := msgMap[key].(string); ok3 && strings.TrimSpace(s) != "" {
					return extractTextFromContent(s)
				}
			}
		}
	}
	return ""
}

func mentionsContain(mentions []any, targetOpenID string) bool {
	for _, item := range mentions {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if id, _ := m["id"].(string); id == targetOpenID {
			return true
		}
		if oid, _ := m["open_id"].(string); oid == targetOpenID {
			return true
		}
		if idObj, ok := m["id"].(map[string]any); ok {
			if oid, _ := idObj["open_id"].(string); oid == targetOpenID {
				return true
			}
		}
	}
	return false
}

func extractFeishuMentionedNames(mentions []any) string {
	seen := make(map[string]struct{}, len(mentions))
	names := make([]string, 0, len(mentions))
	for _, item := range mentions {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		name, _ := m["name"].(string)
		trimmed := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(name), "@"))
		if trimmed == "" {
			continue
		}
		tok := "@" + trimmed
		key := strings.ToLower(tok)
		if _, dup := seen[key]; !dup {
			seen[key] = struct{}{}
			names = append(names, tok)
		}
	}
	return strings.Join(names, " ")
}

func stripMentionNames(text string, mentions []any) string {
	out := text
	for _, item := range mentions {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if key, _ := m["key"].(string); key != "" {
			out = strings.ReplaceAll(out, key, " ")
		}
		if name, _ := m["name"].(string); name != "" {
			out = strings.ReplaceAll(out, "@"+name, " ")
		}
	}
	out = reAtPlaceholder.ReplaceAllString(out, " ")
	return strings.TrimSpace(reMultiSpace.ReplaceAllString(out, " "))
}

func extractFeishuContentAndAttachments(msgType, rawContent string) (string, []sdk.AttachmentRef) {
	trimmed := strings.TrimSpace(rawContent)
	if trimmed == "" {
		return "", nil
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
		if strings.EqualFold(strings.TrimSpace(msgType), sdk.AttachmentKindImage) {
			return "", nil
		}
		return trimmed, nil
	}

	var attachments []sdk.AttachmentRef
	addImageKey := func(imgKey string) {
		k := strings.TrimSpace(imgKey)
		if k == "" {
			return
		}
		for _, ex := range attachments {
			if ex.FileID == k {
				return
			}
		}
		attachments = append(attachments, sdk.AttachmentRef{
			Kind:   sdk.AttachmentKindImage,
			FileID: k,
		})
	}

	if imgKey, ok := obj["image_key"].(string); ok && strings.TrimSpace(imgKey) != "" {
		addImageKey(imgKey)
	}
	if t, ok := obj["text"].(string); ok {
		cleaned := reAtPlaceholder.ReplaceAllString(t, " ")
		return strings.TrimSpace(reMultiSpace.ReplaceAllString(cleaned, " ")), attachments
	}

	// Handle Feishu rich-text `post` (direct `{title, content: [[...]]}` or locale-wrapped `{zh_cn: {title, content}}`).
	postBody := obj
	if _, hasContent := postBody["content"].([]any); !hasContent {
		for _, val := range obj {
			if sub, ok := val.(map[string]any); ok {
				if _, ok2 := sub["content"].([]any); ok2 {
					postBody = sub
					break
				}
			}
		}
	}
	if rows, ok := postBody["content"].([]any); ok {
		var textParts []string
		if title, _ := postBody["title"].(string); strings.TrimSpace(title) != "" {
			textParts = append(textParts, strings.TrimSpace(title))
		}
		for _, row := range rows {
			elems, ok2 := row.([]any)
			if !ok2 {
				continue
			}
			for _, elem := range elems {
				em, ok3 := elem.(map[string]any)
				if !ok3 {
					continue
				}
				tag, _ := em["tag"].(string)
				switch strings.ToLower(strings.TrimSpace(tag)) {
				case "text", "a":
					if s, _ := em["text"].(string); strings.TrimSpace(s) != "" {
						textParts = append(textParts, strings.TrimSpace(s))
					}
				case "img":
					if k, _ := em["image_key"].(string); k != "" {
						addImageKey(k)
					}
				}
			}
		}
		joined := reAtPlaceholder.ReplaceAllString(strings.Join(textParts, " "), " ")
		return strings.TrimSpace(reMultiSpace.ReplaceAllString(joined, " ")), attachments
	}

	if len(attachments) > 0 || strings.EqualFold(strings.TrimSpace(msgType), sdk.AttachmentKindImage) {
		return "", attachments
	}
	return trimmed, attachments
}

func extractTextFromContent(rawContent string) string {
	txt, _ := extractFeishuContentAndAttachments("", rawContent)
	return txt
}

func parseFeishuReactionEvent(eventKey, rawLine, botOpenID string, ownerIDs map[string]struct{}) (sdk.Event, bool) {
	lowerKey := strings.ToLower(strings.TrimSpace(eventKey))
	if strings.Contains(lowerKey, "delete") || strings.Contains(lowerKey, "remove") {
		return sdk.Event{}, false
	}
	var envelope map[string]any
	if err := json.Unmarshal([]byte(rawLine), &envelope); err != nil {
		return sdk.Event{}, false
	}
	var (
		eventID string
		msgID   string
		chatID  string
		opType  string
		actorID string
	)
	if header, ok := envelope["header"].(map[string]any); ok {
		eventID, _ = header["event_id"].(string)
	}
	src := envelope
	if evMap, ok := envelope["event"].(map[string]any); ok && len(evMap) > 0 {
		src = evMap
	}
	if eventID == "" {
		eventID, _ = envelope["event_id"].(string)
	}
	msgID, _ = src["message_id"].(string)
	chatID, _ = src["chat_id"].(string)
	opType, _ = src["operator_type"].(string)
	if opType == "" {
		opType, _ = src["sender_type"].(string)
	}
	actorID = extractFeishuActorOpenID(src)
	if actorID == "" && src != nil {
		actorID, _ = envelope["sender_id"].(string)
	}
	msgID = strings.TrimSpace(msgID)
	chatID = strings.TrimSpace(chatID)
	actorID = strings.TrimSpace(actorID)
	opLower := strings.ToLower(strings.TrimSpace(opType))
	if msgID == "" || actorID == "" || opLower == identityBot || opLower == senderTypeApp {
		return sdk.Event{}, false
	}
	if strings.TrimSpace(botOpenID) != "" && actorID == strings.TrimSpace(botOpenID) {
		return sdk.Event{}, false
	}
	if len(ownerIDs) > 0 {
		if _, isOwner := ownerIDs[actorID]; !isOwner {
			return sdk.Event{}, false
		}
	}
	if strings.TrimSpace(eventID) == "" {
		eventID = fmt.Sprintf("rx:%s:%s", msgID, actorID)
	}
	meta := map[string]string{
		sdk.MetaKeyMessageID:    msgID,
		"reaction_target_id":    msgID,
		sdk.MetaKeyReplyTo:      msgID,
		sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
		sdk.MetaKeyBotAddressed: "false",
		"event_key":             eventKey,
	}
	if chatID != "" {
		meta["chat_id"] = chatID
	}
	return sdk.Event{
		ID:        eventID,
		Channel:   "feishu",
		ActorID:   actorID,
		ThreadID:  chatID,
		Kind:      "reaction",
		Text:      "[reaction]",
		Metadata:  meta,
		Timestamp: time.Now().UTC(),
	}, true
}

func extractFeishuActorOpenID(m map[string]any) string {
	for _, key := range []string{"user_id", "operator_id", "operator", "sender_id", "open_id"} {
		val, exists := m[key]
		if !exists || val == nil {
			continue
		}
		if s, ok := val.(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
		if sub, ok := val.(map[string]any); ok {
			for _, subKey := range []string{"open_id", "operator_id", "id", "user_id"} {
				if s, ok2 := sub[subKey].(string); ok2 && strings.TrimSpace(s) != "" {
					return strings.TrimSpace(s)
				}
				if nested, ok2 := sub[subKey].(map[string]any); ok2 {
					if s, ok3 := nested["open_id"].(string); ok3 && strings.TrimSpace(s) != "" {
						return strings.TrimSpace(s)
					}
				}
			}
		}
	}
	return ""
}

func findFeishuReactionActor(item map[string]any, actors map[string]struct{}, botID string) string {
	for _, key := range []string{"reactions", "reaction_list", "reactionList", "emotions"} {
		arr, ok := item[key].([]any)
		if !ok {
			continue
		}
		for _, elem := range arr {
			rx, ok := elem.(map[string]any)
			if !ok || len(rx) == 0 {
				continue
			}
			opType, _ := rx["operator_type"].(string)
			if opMap, ok2 := rx["operator"].(map[string]any); ok2 && opType == "" {
				opType, _ = opMap["operator_type"].(string)
			}
			opLower := strings.ToLower(strings.TrimSpace(opType))
			if opLower == identityBot || opLower == senderTypeApp {
				continue
			}
			if uid := extractFeishuActorOpenID(rx); uid != "" {
				if botID != "" && uid == botID {
					continue
				}
				if _, match := actors[uid]; match {
					return uid
				}
			}
			if users, ok2 := rx["users"].([]any); ok2 {
				for _, u := range users {
					if s, ok3 := u.(string); ok3 {
						trimmed := strings.TrimSpace(s)
						if trimmed != "" && trimmed != botID {
							if _, match := actors[trimmed]; match {
								return trimmed
							}
						}
						continue
					}
					if uMap, ok3 := u.(map[string]any); ok3 {
						uid := extractFeishuActorOpenID(uMap)
						if uid != "" && uid != botID {
							if _, match := actors[uid]; match {
								return uid
							}
						}
					}
				}
			}
		}
	}
	return ""
}

func extractFeishuHistoryItems(res map[string]any) []map[string]any {
	containers := []map[string]any{res}
	if data, ok := res["data"].(map[string]any); ok && len(data) > 0 {
		containers = append(containers, data)
	}
	for _, m := range containers {
		for _, key := range []string{"items", "messages", "list"} {
			arr, ok := m[key].([]any)
			if !ok {
				continue
			}
			out := make([]map[string]any, 0, len(arr))
			for _, v := range arr {
				if row, ok2 := v.(map[string]any); ok2 && len(row) > 0 {
					out = append(out, row)
				}
			}
			return out
		}
	}
	return nil
}

func extractFeishuHistorySender(item map[string]any) (senderID, senderType string) {
	if senderMap, ok := item["sender"].(map[string]any); ok {
		senderType, _ = senderMap["sender_type"].(string)
		if id, ok2 := senderMap["id"].(string); ok2 && strings.TrimSpace(id) != "" {
			return strings.TrimSpace(id), senderType
		}
		if openID, ok2 := senderMap["open_id"].(string); ok2 && strings.TrimSpace(openID) != "" {
			return strings.TrimSpace(openID), senderType
		}
		if idMap, ok2 := senderMap["sender_id"].(map[string]any); ok2 {
			if openID, ok3 := idMap["open_id"].(string); ok3 && strings.TrimSpace(openID) != "" {
				return strings.TrimSpace(openID), senderType
			}
		}
	}
	senderID, _ = item["sender_id"].(string)
	senderType, _ = item["sender_type"].(string)
	return strings.TrimSpace(senderID), senderType
}

func parseFeishuMessageTime(item map[string]any) (time.Time, bool) {
	for _, key := range []string{"create_time", "created_at", "timestamp"} {
		raw, exists := item[key]
		if !exists || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case string:
			s := strings.TrimSpace(v)
			if s == "" {
				continue
			}
			if ts, ok := parseTimestamp(s); ok {
				return ts, true
			}
			if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
				if n >= 1e11 {
					return time.UnixMilli(n).UTC(), true
				}
				return time.Unix(n, 0).UTC(), true
			}
		case json.Number:
			if n, err := v.Int64(); err == nil && n > 0 {
				if n >= 1e11 {
					return time.UnixMilli(n).UTC(), true
				}
				return time.Unix(n, 0).UTC(), true
			}
		case float64:
			n := int64(v)
			if n >= 1e11 {
				return time.UnixMilli(n).UTC(), true
			}
			if n > 0 {
				return time.Unix(n, 0).UTC(), true
			}
		case int64:
			if v >= 1e11 {
				return time.UnixMilli(v).UTC(), true
			}
			if v > 0 {
				return time.Unix(v, 0).UTC(), true
			}
		case int:
			n := int64(v)
			if n >= 1e11 {
				return time.UnixMilli(n).UTC(), true
			}
			if n > 0 {
				return time.Unix(n, 0).UTC(), true
			}
		}
	}
	return time.Time{}, false
}
