package dingtalk

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/pkg/sdk"
)

var (
	reLeadingAt = regexp.MustCompile(`^(@\S+\s+)+`)
	reAtToken   = regexp.MustCompile(`(?:^|[\s,;:([{"'，、])@([^\s@,;:)}"'，。！？、]+)`)
	reSpaces    = regexp.MustCompile(`\s+`)
)

// ParseInboundEvent converts one flattened `dws event` NDJSON line into a canonical sdk.Event.
// Supports both IM message events and `user_card_action_triggered` interactive card callbacks.
func ParseInboundEvent(rawLine string) (sdk.Event, bool) {
	raw, err := unmarshalJSONMap(rawLine)
	if err != nil {
		return sdk.Event{}, false
	}
	ev, ok, _ := parseInboundEventMap(raw, time.Now().UTC())
	return ev, ok
}

func unmarshalJSONMap(rawLine string) (map[string]any, error) {
	dec := json.NewDecoder(strings.NewReader(rawLine))
	dec.UseNumber()
	var raw map[string]any
	if err := dec.Decode(&raw); err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, fmt.Errorf("empty json object")
	}
	return raw, nil
}

func unwrapDWSEnvelope(raw map[string]any) map[string]any {
	if len(raw) == 0 {
		return raw
	}
	inner := asJSONMap(raw["data"])
	if len(inner) == 0 {
		return raw
	}
	merged := make(map[string]any, len(raw)+len(inner))
	for k, v := range raw {
		if k == "data" {
			continue
		}
		merged[k] = v
	}
	for k, v := range inner {
		if v == nil {
			continue
		}
		if s, isStr := v.(string); isStr && strings.TrimSpace(s) == "" {
			if _, exists := merged[k]; exists {
				continue
			}
		}
		merged[k] = v
	}
	return merged
}

func asJSONMap(v any) map[string]any {
	switch val := v.(type) {
	case map[string]any:
		return val
	case string:
		trimmed := strings.TrimSpace(val)
		if !strings.HasPrefix(trimmed, "{") {
			return nil
		}
		m, err := unmarshalJSONMap(trimmed)
		if err != nil {
			return nil
		}
		return m
	default:
		return nil
	}
}

func firstNonEmptyString(vals ...any) string {
	for _, v := range vals {
		if s := anyToString(v); s != "" {
			return s
		}
	}
	return ""
}

func firstMapString(maps []map[string]any, keys ...string) string {
	for _, m := range maps {
		if len(m) == 0 {
			continue
		}
		for _, k := range keys {
			if s := anyToString(m[k]); s != "" {
				return s
			}
		}
	}
	return ""
}

func parseInboundEventMap(raw map[string]any, now time.Time) (sdk.Event, bool, bool) {
	return parseInboundEventMapInLocation(raw, now, nil)
}

func parseInboundEventMapInLocation(raw map[string]any, now time.Time, loc *time.Location) (sdk.Event, bool, bool) {
	raw = unwrapDWSEnvelope(raw)
	if isBotPayload(raw) {
		return sdk.Event{}, false, false
	}
	var (
		ts    time.Time
		hasTS bool
	)
	if loc == nil {
		ts, hasTS = parseEventTimestamp(raw)
	} else {
		ts, hasTS = parseEventTimestampInLocation(raw, loc)
	}
	if !hasTS {
		ts = now.UTC()
	}

	evType := firstNonEmptyString(raw["type"], raw[metaKeyEventType], raw["eventType"])
	eventID := firstNonEmptyString(raw["event_id"], raw["eventId"], raw["id"])
	subID := firstNonEmptyString(raw[metaKeySubscribeID], raw["subscribeId"])

	if evType == eventTypeCardAction {
		ev, ok := parseCardActionEvent(raw, eventID, subID, ts)
		return ev, ok, hasTS
	}
	if isDingTalkReactionPayload(raw, evType) {
		ev, ok := parseDingTalkReactionEvent(raw, evType, eventID, subID, ts)
		return ev, ok, hasTS
	}

	msgID := firstNonEmptyString(raw["message_id"], raw["messageId"], raw["open_message_id"], raw["openMessageId"], raw["msgId"])
	convID := firstNonEmptyString(raw[metaKeyConversationID], raw["conversationId"], raw["openConversationId"])
	senderName := firstNonEmptyString(raw["sender"], raw["senderNick"])
	senderOpenID := firstNonEmptyString(
		raw[metaKeySenderOpenID],
		raw["senderOpenDingTalkId"],
		raw["senderOpenDingtalkId"],
		raw["openDingTalkId"],
	)
	if senderOpenID == "" {
		if cand := anyToString(raw["senderId"]); looksLikeOpenDingTalkID(cand) {
			senderOpenID = cand
		}
	}
	senderUserID := firstNonEmptyString(raw[metaKeySenderUserID], raw["senderUserId"], raw["senderStaffId"], raw["staffId"], raw["userId"])
	rawText, attachments, richAt, richMentions := extractDingTalkMessageAndAttachments(raw)
	text := cleanMentionText(rawText)
	if text == "" && len(attachments) > 0 {
		text = sdk.PlaceholderImageAttachment
	}
	if text == "" {
		return sdk.Event{}, false, false
	}
	if eventID == "" {
		eventID = msgID
	}

	chatType := resolveDingTalkChatType(raw, evType, convID)
	meta := map[string]string{
		metaKeyConversationID: convID,
		sdk.MetaKeyMessageID:  msgID,
		metaKeySenderOpenID:   senderOpenID,
		metaKeyEventType:      evType,
	}
	if senderUserID != "" {
		meta[metaKeySenderUserID] = senderUserID
	}
	if chatType != "" {
		meta[sdk.MetaKeyChatType] = chatType
	}
	if subID != "" {
		meta[metaKeySubscribeID] = subID
	}
	contentMap := asJSONMap(raw["content"])
	replyTo := firstNonEmptyString(
		raw["reply_to_message_id"],
		raw["replyToMessageId"],
		raw["originalMsgId"],
		raw["original_message_id"],
		raw["quoteMsgId"],
		raw["quote_message_id"],
		raw["inReplyTo"],
		contentMap["reply_to_message_id"],
		contentMap["replyToMessageId"],
		contentMap["originalMsgId"],
		contentMap["original_message_id"],
		contentMap["quoteMsgId"],
		contentMap["quote_message_id"],
	)
	if replyTo != "" {
		meta[sdk.MetaKeyReplyTo] = replyTo
	}
	rootMsgID := firstNonEmptyString(
		raw[sdk.MetaKeyRootMessageID],
		raw["rootMessageId"],
		raw["thread_root_id"],
		raw["threadRootId"],
		contentMap[sdk.MetaKeyRootMessageID],
		contentMap["rootMessageId"],
		replyTo,
	)
	if rootMsgID != "" {
		meta[sdk.MetaKeyRootMessageID] = rootMsgID
	}
	if quoted := extractDingTalkQuotedText(raw); quoted != "" {
		meta[sdk.MetaKeyQuotedText] = quoted
	}
	if title := firstNonEmptyString(raw["conversation_title"], raw["conversationTitle"], raw["group_name"], raw["groupName"]); title != "" {
		meta[sdk.MetaKeyThreadName] = title
	}
	mentionedNames, mentionCount := collectDingTalkMentions(rawText, richMentions)
	if mentionCount > 0 {
		meta[sdk.MetaKeyMentionCount] = strconv.Itoa(mentionCount)
	}
	if len(mentionedNames) > 0 {
		meta[sdk.MetaKeyMentionedNames] = strings.Join(mentionedNames, " ")
	}
	if chatType == sdk.ChatTypeGroup {
		hasExplicitAtFlag := raw["is_in_at_list"] != nil || raw["isInAtList"] != nil
		var addressed bool
		if hasExplicitAtFlag {
			addressed = isTruthyBool(raw["is_in_at_list"]) ||
				isTruthyBool(raw["isInAtList"]) ||
				strings.HasPrefix(text, "/") ||
				strings.Contains(strings.ToLower(evType), "at")
		} else {
			addressed = richAt ||
				reLeadingAt.MatchString(strings.TrimSpace(rawText)) ||
				strings.HasPrefix(text, "/") ||
				strings.Contains(strings.ToLower(evType), "at")
		}
		if addressed {
			meta[sdk.MetaKeyBotAddressed] = strTrue
		} else {
			meta[sdk.MetaKeyBotAddressed] = strFalse
		}
	}

	return sdk.Event{
		ID:          eventID,
		Channel:     channelName,
		ActorID:     nonEmpty(senderOpenID, senderUserID),
		ActorName:   senderName,
		ThreadID:    convID,
		Kind:        nonEmpty(evType, "message"),
		Text:        text,
		Attachments: attachments,
		Metadata:    meta,
		Timestamp:   ts,
	}, true, hasTS
}

func parseCardActionEvent(raw map[string]any, eventID, subID string, ts time.Time) (sdk.Event, bool) {
	payload := asJSONMap(raw["payload"])
	body := asJSONMap(payload["body"])
	if len(body) == 0 {
		body = asJSONMap(raw["body"])
	}
	if len(body) == 0 && (payload["a2uiEvent"] != nil || payload["actionData"] != nil) {
		body = payload
	}
	if len(body) == 0 {
		return sdk.Event{}, false
	}

	operatorDTO := asJSONMap(body["operatorDTO"])
	openID := firstNonEmptyString(
		operatorDTO["openDingTalkId"],
		operatorDTO["open_dingtalk_id"],
		raw[metaKeySenderOpenID],
		raw["senderOpenDingTalkId"],
		raw["senderOpenDingtalkId"],
	)
	userID := firstNonEmptyString(operatorDTO["userId"], operatorDTO["staffId"], operatorDTO["uid"])
	actorName := firstNonEmptyString(operatorDTO["nick"], operatorDTO["name"])
	actorID := nonEmpty(openID, userID)

	bizDTO := asJSONMap(body["bizInfoDTO"])
	convDTO := asJSONMap(body["conversationContextDTO"])
	cid := firstNonEmptyString(bizDTO["openConversationId"], bizDTO["conversationId"], convDTO["cid"], raw[metaKeyConversationID])
	bizID := firstNonEmptyString(bizDTO["bizId"], raw[metaKeyBizID])

	resolvedEventID := firstNonEmptyString(
		eventID,
		raw["eventId"],
		raw["message_id"],
		raw["messageId"],
		payload["eventId"],
		body["callbackId"],
		body["callback_id"],
	)

	a2uiEvent := asJSONMap(body["a2uiEvent"])
	a2uiAction := asJSONMap(a2uiEvent[eventKindAction])
	a2uiEvtInner := asJSONMap(a2uiEvent["event"])
	a2uiCtx := asJSONMap(a2uiAction["context"])
	a2uiEvtCtx := asJSONMap(a2uiEvtInner["context"])
	a2uiTopCtx := asJSONMap(a2uiEvent["context"])
	actionData := asJSONMap(body["actionData"])
	legacyCtx := asJSONMap(actionData["context"])
	ctxSources := []map[string]any{a2uiCtx, a2uiEvtCtx, a2uiTopCtx, a2uiAction, a2uiEvtInner, legacyCtx}

	approvalID := firstMapString(ctxSources, "approval_id", "approvalId")
	action := firstMapString(ctxSources, eventKindAction)
	if action == "" && approvalID != "" {
		if s, isStr := a2uiEvent[eventKindAction].(string); isStr && strings.TrimSpace(s) != "" && !strings.HasPrefix(strings.TrimSpace(s), "{") {
			action = strings.TrimSpace(s)
		} else {
			action = firstNonEmptyString(a2uiAction["name"], a2uiEvtInner["name"])
		}
	}
	expectedFP := firstMapString(ctxSources, "expected_fingerprint", "expectedFingerprint")
	selectedOpt := firstMapString(ctxSources, "selected_option", "selectedOption")
	selectedOptIdx := firstMapString(ctxSources, "selected_option_index", "selectedOptionIndex")
	menuIntentID := firstMapString(ctxSources, sdk.MetaKeyMenuIntentID, sdk.MetaKeyIntentID)
	editedDraftValue := firstMapString(ctxSources, "value", sdk.MetaKeyEditedDraftReply, "editedDraftReply")
	if editedDraftValue == "" {
		editedDraftValue = firstNonEmptyString(a2uiEvent["value"], body["value"])
	}

	meta := map[string]string{
		metaKeyConversationID: cid,
		metaKeyBizID:          bizID,
		metaKeyEventType:      eventTypeCardAction,
		metaKeySubscribeID:    subID,
	}
	if editedDraftValue != "" {
		meta[sdk.MetaKeyEditedDraftReply] = editedDraftValue
		meta[sdk.MetaKeyContextValue] = editedDraftValue
	}
	if bizID != "" {
		meta[metaKeyCallbackToken] = bizID
	}
	if openID != "" {
		meta[metaKeySenderOpenID] = openID
	}
	if userID != "" {
		meta[metaKeySenderUserID] = userID
	}
	if expectedFP != "" {
		meta["expected_fingerprint"] = expectedFP
	}
	if selectedOpt != "" {
		meta[sdk.MetaKeySelectedOption] = selectedOpt
	}
	if selectedOptIdx != "" {
		meta[sdk.MetaKeySelectedOptionIndex] = selectedOptIdx
	}
	if menuIntentID != "" {
		meta[sdk.MetaKeyMenuIntentID] = menuIntentID
		meta[sdk.MetaKeyIntentID] = menuIntentID
		if bizID != "" {
			meta[sdk.MetaKeyExistingMessageID] = bizID
		}
	}

	if approvalID == "" || action == "" {
		if approvalID != "" {
			return sdk.Event{}, false
		}
		if menuIntentID != "" {
			fallbackID := "dt:menu:" + menuIntentID
			if bizID != "" {
				fallbackID = fmt.Sprintf("dt:menu:%s:%s", bizID, menuIntentID)
			}
			return sdk.Event{
				ID:        nonEmpty(resolvedEventID, fallbackID),
				Channel:   channelName,
				ActorID:   actorID,
				ActorName: actorName,
				ThreadID:  cid,
				Kind:      eventKindCard,
				Text:      menuCommandPrefix + " " + menuIntentID,
				Metadata:  meta,
				Timestamp: ts,
			}, true
		}
		outcome := firstMapString(ctxSources, "outcome")
		if outcome == "" {
			return sdk.Event{}, false
		}
		fallbackID := "dt:card:" + outcome
		if bizID != "" {
			fallbackID = fmt.Sprintf("dt:card:%s:%s", bizID, outcome)
		}
		return sdk.Event{
			ID:        nonEmpty(resolvedEventID, fallbackID),
			Channel:   channelName,
			ActorID:   actorID,
			ActorName: actorName,
			ThreadID:  cid,
			Kind:      eventKindCard,
			Text:      outcome,
			Metadata:  meta,
			Timestamp: ts,
		}, true
	}

	meta[sdk.MetaKeyApprovalID] = approvalID
	meta[eventKindAction] = action
	fallbackID := fmt.Sprintf("dt:card:%s:%s", approvalID, action)
	if bizID != "" {
		fallbackID = fmt.Sprintf("dt:card:%s:%s:%s", bizID, approvalID, action)
	}
	return sdk.Event{
		ID:        nonEmpty(resolvedEventID, fallbackID),
		Channel:   channelName,
		ActorID:   actorID,
		ActorName: actorName,
		ThreadID:  cid,
		Kind:      eventKindAction,
		Text:      action,
		Metadata:  meta,
		Timestamp: ts,
	}, true
}

func extractDingTalkMessageAndAttachments(raw map[string]any) (rawText string, attachments []sdk.AttachmentRef, sawAt bool, richMentions []string) {
	content := raw["content"]
	rawText = extractRawMessageText(content)

	addImage := func(fileID, picURL, name string) {
		fid := strings.TrimSpace(fileID)
		u := strings.TrimSpace(picURL)
		if fid == "" && u == "" {
			return
		}
		for _, ex := range attachments {
			if (fid != "" && ex.FileID == fid) || (u != "" && ex.URL == u) {
				return
			}
		}
		attachments = append(attachments, sdk.AttachmentRef{
			Kind:   sdk.AttachmentKindImage,
			FileID: fid,
			URL:    u,
			Name:   strings.TrimSpace(name),
		})
	}

	inspectMap := func(m map[string]any) {
		if len(m) == 0 {
			return
		}
		dlCode := firstNonEmptyString(m["downloadCode"], m["download_code"], m["mediaId"], m["media_id"])
		picURL := firstNonEmptyString(m["picURL"], m["pic_url"], m["pictureDownloadCode"])
		msgType := strings.ToLower(strings.TrimSpace(firstNonEmptyString(m["msgtype"], m["msgType"], m["type"])))
		if dlCode != "" || picURL != "" {
			if msgType == "" || msgType == "picture" || msgType == sdk.AttachmentKindImage || picURL != "" || m["downloadCode"] != nil || m["download_code"] != nil || m["mediaId"] != nil || m["media_id"] != nil {
				addImage(dlCode, picURL, firstNonEmptyString(m["fileName"], m["name"]))
			}
		}
		if richArr, ok := m["richText"].([]any); ok {
			var parts []string
			for _, elem := range richArr {
				em := asJSONMap(elem)
				if len(em) == 0 {
					continue
				}
				if em["at"] != nil || firstNonEmptyString(em["openDingTalkId"], em["userId"]) != "" {
					sawAt = true
					atMap := asJSONMap(em["at"])
					if atName := firstNonEmptyString(em["name"], em["nick"], atMap["name"], atMap["nick"]); atName != "" {
						richMentions = append(richMentions, "@"+strings.TrimPrefix(strings.TrimSpace(atName), "@"))
					} else {
						richMentions = append(richMentions, "@_at_user")
					}
				}
				if t := firstNonEmptyString(em["text"]); t != "" {
					parts = append(parts, t)
				}
				elemDL := firstNonEmptyString(em["downloadCode"], em["download_code"], em["mediaId"], em["media_id"])
				elemURL := firstNonEmptyString(em["picURL"], em["pic_url"], em["url"])
				elemType := strings.ToLower(strings.TrimSpace(firstNonEmptyString(em["type"])))
				if elemDL != "" || elemURL != "" || elemType == "picture" || elemType == sdk.AttachmentKindImage {
					addImage(elemDL, elemURL, firstNonEmptyString(em["fileName"], em["name"]))
				}
			}
			if rawText == "" && len(parts) > 0 {
				rawText = strings.Join(parts, " ")
			}
		}
	}

	inspectMap(raw)
	if cm := asJSONMap(content); len(cm) > 0 {
		inspectMap(cm)
	}
	return rawText, attachments, sawAt, richMentions
}

func collectDingTalkMentions(rawText string, richMentions []string) (names []string, count int) {
	seen := make(map[string]struct{})
	for _, m := range reAtToken.FindAllStringSubmatch(rawText, -1) {
		if len(m) < 2 || strings.TrimSpace(m[1]) == "" {
			continue
		}
		count++
		tok := "@" + strings.TrimSpace(m[1])
		key := strings.ToLower(tok)
		if _, exists := seen[key]; !exists {
			seen[key] = struct{}{}
			names = append(names, tok)
		}
	}
	for _, rm := range richMentions {
		trimmed := strings.TrimSpace(rm)
		if trimmed == "" {
			continue
		}
		if trimmed == "@_at_user" {
			count++
			continue
		}
		key := strings.ToLower(trimmed)
		if _, exists := seen[key]; !exists {
			seen[key] = struct{}{}
			names = append(names, trimmed)
			count++
		}
	}
	return names, count
}

func extractRawMessageText(content any) string {
	switch v := content.(type) {
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return ""
		}
		if strings.HasPrefix(trimmed, "{") {
			var obj map[string]any
			if err := json.Unmarshal([]byte(trimmed), &obj); err == nil {
				if t, ok := obj["text"].(string); ok {
					return strings.TrimSpace(t)
				}
			}
		}
		return trimmed
	case map[string]any:
		if t, ok := v["text"].(string); ok {
			return strings.TrimSpace(t)
		}
	}
	return ""
}

func extractDingTalkQuotedText(raw map[string]any) string {
	if s := firstNonEmptyString(raw[sdk.MetaKeyQuotedText], raw["quoteContent"], raw["quote_content"], raw["originalContent"], raw["original_content"]); s != "" {
		return s
	}
	if contentMap := asJSONMap(raw["content"]); len(contentMap) > 0 {
		if s := firstNonEmptyString(contentMap["quoteContent"], contentMap["quote_content"], contentMap[sdk.MetaKeyQuotedText]); s != "" {
			return s
		}
	}
	return ""
}

func resolveDingTalkChatType(raw map[string]any, evType, convID string) string {
	convType := strings.ToLower(strings.TrimSpace(firstNonEmptyString(
		raw["conversation_type"], raw["conversationType"], raw[sdk.MetaKeyChatType], raw["chatType"],
	)))
	switch {
	case isDirectEventType(evType),
		convType == "1",
		convType == sdk.ChatTypeDirect,
		convType == "p2p",
		convType == "private",
		strings.HasPrefix(strings.TrimSpace(convID), "dm:"):
		return sdk.ChatTypeDirect
	case convType == "2",
		convType == sdk.ChatTypeGroup,
		strings.Contains(strings.ToLower(strings.TrimSpace(evType)), sdk.ChatTypeGroup),
		strings.HasPrefix(strings.TrimSpace(convID), "cid"):
		return sdk.ChatTypeGroup
	default:
		return ""
	}
}

func cleanMentionText(s string) string {
	out := strings.TrimSpace(s)
	out = reLeadingAt.ReplaceAllString(out, "")
	return strings.TrimSpace(reSpaces.ReplaceAllString(out, " "))
}

func isDirectEventType(evType string) bool {
	lower := strings.ToLower(strings.TrimSpace(evType))
	return strings.Contains(lower, "_o2o_") || strings.Contains(lower, sdk.ChatTypeDirect)
}

func appendProfileFlag(args []string, profile string) []string {
	if p := strings.TrimSpace(profile); p != "" {
		return append(args, "--profile", p)
	}
	return args
}

func anyToString(v any) string {
	switch val := v.(type) {
	case string:
		return strings.TrimSpace(val)
	case json.Number:
		return strings.TrimSpace(val.String())
	case float64:
		return strconv.FormatInt(int64(val), 10)
	case int64:
		return strconv.FormatInt(val, 10)
	case int:
		return strconv.Itoa(val)
	default:
		return ""
	}
}

func nonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return strings.TrimSpace(a)
	}
	return strings.TrimSpace(b)
}

func isTruthyBool(v any) bool {
	switch val := v.(type) {
	case bool:
		return val
	case string:
		lower := strings.ToLower(strings.TrimSpace(val))
		return lower == strTrue || lower == "1"
	case json.Number:
		return strings.TrimSpace(val.String()) == "1"
	case float64:
		return val == 1
	case int:
		return val == 1
	case int64:
		return val == 1
	default:
		return false
	}
}

func parseEventTimestamp(raw map[string]any) (time.Time, bool) {
	return parseEventTimestampInLocation(raw, time.Local)
}

func parseEventTimestampInLocation(raw map[string]any, loc *time.Location) (time.Time, bool) {
	if len(raw) == 0 {
		return time.Time{}, false
	}
	containers := []map[string]any{raw}
	if payload := asJSONMap(raw["payload"]); len(payload) > 0 {
		containers = append(containers, payload)
		if body := asJSONMap(payload["body"]); len(body) > 0 {
			containers = append(containers, body)
		}
	}
	if body := asJSONMap(raw["body"]); len(body) > 0 {
		containers = append(containers, body)
	}
	tsKeys := []string{
		"timestamp", "create_at", "created_at", "createAt", "createdAt",
		"create_time", "createTime", "send_time", "sendTime", "event_time", "time",
	}
	for _, m := range containers {
		for _, k := range tsKeys {
			if val, exists := m[k]; exists && val != nil {
				var (
					ts time.Time
					ok bool
				)
				if loc == nil {
					ts, ok = parseTimestampValue(val)
				} else {
					ts, ok = parseTimestampValueInLocation(val, loc)
				}
				if ok {
					return ts, true
				}
			}
		}
	}
	return time.Time{}, false
}

func parseTimestampValue(v any) (time.Time, bool) {
	return parseTimestampValueInLocation(v, time.Local)
}

func parseTimestampValueInLocation(v any, loc *time.Location) (time.Time, bool) {
	switch val := v.(type) {
	case json.Number:
		if n, err := val.Int64(); err == nil {
			return epochToTime(n)
		}
		if f, err := val.Float64(); err == nil {
			return epochFloatToTime(f)
		}
		return time.Time{}, false
	case float64:
		return epochFloatToTime(val)
	case int64:
		return epochToTime(val)
	case int:
		return epochToTime(int64(val))
	case string:
		s := strings.TrimSpace(val)
		if s == "" {
			return time.Time{}, false
		}
		explicitLayouts := []string{
			time.RFC3339Nano,
			time.RFC3339,
			"2006-01-02T15:04:05.999999999-0700",
			"2006-01-02T15:04:05-0700",
			"2006-01-02 15:04:05.999999999Z07:00",
			"2006-01-02 15:04:05Z07:00",
		}
		for _, layout := range explicitLayouts {
			if t, err := time.Parse(layout, s); err == nil {
				return t.UTC(), true
			}
		}
		if loc == nil {
			loc = time.Local
		}
		naiveLayouts := []string{
			"2006-01-02T15:04:05.999999999",
			"2006-01-02T15:04:05",
			"2006-01-02 15:04:05.999999999",
			"2006-01-02 15:04:05",
		}
		for _, layout := range naiveLayouts {
			if t, err := time.ParseInLocation(layout, s, loc); err == nil {
				return t.UTC(), true
			}
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return epochToTime(n)
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return epochFloatToTime(f)
		}
		return time.Time{}, false
	default:
		return time.Time{}, false
	}
}

func epochToTime(n int64) (time.Time, bool) {
	if n <= 0 {
		return time.Time{}, false
	}
	switch {
	case n >= 1e17:
		return time.Unix(0, n).UTC(), true
	case n >= 1e14:
		return time.UnixMicro(n).UTC(), true
	case n >= 1e11:
		return time.UnixMilli(n).UTC(), true
	default:
		return time.Unix(n, 0).UTC(), true
	}
}

func epochFloatToTime(f float64) (time.Time, bool) {
	if math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
		return time.Time{}, false
	}
	switch {
	case f >= 1e17:
		return time.Unix(0, int64(f)).UTC(), true
	case f >= 1e14:
		return time.UnixMicro(int64(f)).UTC(), true
	case f >= 1e11:
		return time.UnixMilli(int64(f)).UTC(), true
	default:
		sec := int64(f)
		nsec := int64((f - float64(sec)) * float64(time.Second))
		return time.Unix(sec, nsec).UTC(), true
	}
}

func isDingTalkReactionPayload(raw map[string]any, evType string) bool {
	lower := strings.ToLower(strings.TrimSpace(evType))
	if strings.Contains(lower, "reaction") || strings.Contains(lower, "emotion") {
		return true
	}
	if lower == "" && (raw["target_message_id"] != nil || raw["targetMessageId"] != nil) &&
		(raw["emoji"] != nil || raw["reaction"] != nil || raw["emotion"] != nil) {
		return true
	}
	return false
}

func parseDingTalkReactionEvent(raw map[string]any, evType, eventID, subID string, ts time.Time) (sdk.Event, bool) {
	lower := strings.ToLower(strings.TrimSpace(evType))
	if strings.Contains(lower, "delete") || strings.Contains(lower, "remove") || strings.Contains(lower, "cancel") {
		return sdk.Event{}, false
	}
	if act := strings.ToLower(firstNonEmptyString(raw["action"], raw["operation"])); act == "delete" || act == "remove" || act == "cancel" {
		return sdk.Event{}, false
	}
	targetMsgID := firstNonEmptyString(
		raw["target_message_id"],
		raw["targetMessageId"],
		raw["reaction_message_id"],
		raw["reactionMessageId"],
		raw["message_id"],
		raw["messageId"],
	)
	senderObj := asJSONMap(raw["sender"])
	operatorObj := asJSONMap(raw["operator"])
	senderOpenID := firstNonEmptyString(
		raw[metaKeySenderOpenID],
		raw["senderOpenDingtalkId"],
		raw["openDingTalkId"],
		raw[metaKeySenderUserID],
		raw["senderId"],
		raw["userId"],
		senderObj["openDingTalkId"],
		senderObj["userId"],
		operatorObj["openDingTalkId"],
		operatorObj["userId"],
	)
	if targetMsgID == "" || senderOpenID == "" {
		return sdk.Event{}, false
	}
	convID := firstNonEmptyString(raw[metaKeyConversationID], raw["conversationId"], raw["openConversationId"])
	senderName := firstNonEmptyString(raw["senderNick"], senderObj["nick"], senderObj["name"])
	if s, ok := raw["sender"].(string); ok && strings.TrimSpace(s) != "" {
		senderName = strings.TrimSpace(s)
	}
	chatType := resolveDingTalkChatType(raw, evType, convID)
	if chatType == "" && convID != "" && !strings.HasPrefix(convID, "dm:") {
		chatType = sdk.ChatTypeGroup
	}
	meta := map[string]string{
		metaKeyConversationID:   convID,
		sdk.MetaKeyMessageID:    targetMsgID,
		metaKeySenderOpenID:     senderOpenID,
		metaKeyEventType:        evType,
		"reaction_target_id":    targetMsgID,
		sdk.MetaKeyReplyTo:      targetMsgID,
		sdk.MetaKeyBotAddressed: strFalse,
	}
	if chatType != "" {
		meta[sdk.MetaKeyChatType] = chatType
	}
	if subID != "" {
		meta[metaKeySubscribeID] = subID
	}
	if eventID == "" {
		eventID = fmt.Sprintf("rx:%s:%s", targetMsgID, senderOpenID)
	}
	return sdk.Event{
		ID:        eventID,
		Channel:   channelName,
		ActorID:   senderOpenID,
		ActorName: senderName,
		ThreadID:  convID,
		Kind:      eventKindReaction,
		Text:      "[reaction]",
		Metadata:  meta,
		Timestamp: ts,
	}, true
}
