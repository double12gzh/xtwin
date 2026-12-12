package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	maxDocExcerptRunes      = 4000
	fileTypeDocx            = "docx"
	eventKindCommentMention = sdk.SourceKindCommentMention
)

var reFeishuDocURL = regexp.MustCompile(`https://[^\s)>"']+\.(?:feishu\.cn|larksuite\.com)/(?:docx|wiki)/[A-Za-z0-9]+`)

// SetReplyPrefix configures the self-reply prefix used to break comment self-reply loops.
func (c *Channel) SetReplyPrefix(prefix string) {
	c.replyPrefix = strings.TrimSpace(prefix)
}

// ParseCommentNoticeEvent parses a flattened `lark-cli event consume drive.notice.comment_add_v1` event.
func ParseCommentNoticeEvent(rawLine string) (sdk.Event, bool) {
	var envelope map[string]any
	if err := json.Unmarshal([]byte(rawLine), &envelope); err != nil {
		return sdk.Event{}, false
	}
	if inner, ok := envelope["event"].(map[string]any); ok && len(inner) > 0 {
		envelope = inner
	}
	fileToken, _ := envelope["file_token"].(string)
	if strings.TrimSpace(fileToken) == "" {
		return sdk.Event{}, false
	}
	if mentioned, hasKey := envelope["is_mentioned"].(bool); hasKey && !mentioned {
		return sdk.Event{}, false
	}
	fileType, _ := envelope["file_type"].(string)
	if strings.TrimSpace(fileType) == "" {
		fileType = fileTypeDocx
	}
	commentID, _ := envelope["comment_id"].(string)
	replyID, _ := envelope["reply_id"].(string)
	fromOpenID, _ := envelope["from_open_id"].(string)
	toOpenID, _ := envelope["to_open_id"].(string)
	eventID, _ := envelope["event_id"].(string)
	if strings.TrimSpace(eventID) == "" {
		eventID = fmt.Sprintf("cmt:%s:%s:%s", fileToken, commentID, replyID)
	}

	return sdk.Event{
		ID:       eventID,
		Channel:  "feishu",
		ActorID:  strings.TrimSpace(fromOpenID),
		ThreadID: "",
		Kind:     eventKindCommentMention,
		Text:     fmt.Sprintf("Comment mention on %s %s", fileType, fileToken),
		Metadata: map[string]string{
			"event_key":  "drive.notice.comment_add_v1",
			"file_token": strings.TrimSpace(fileToken),
			"file_type":  strings.TrimSpace(fileType),
			"comment_id": strings.TrimSpace(commentID),
			"reply_id":   strings.TrimSpace(replyID),
			"to_open_id": strings.TrimSpace(toOpenID),
		},
		Timestamp: time.Now().UTC(),
	}, true
}

// EnrichEvent implements sdk.EventEnricher by fetching Feishu comment threads and linked cloud docs.
func (c *Channel) EnrichEvent(ctx context.Context, ev sdk.Event) (sdk.Event, bool) {
	if ev.Metadata == nil {
		ev.Metadata = make(map[string]string)
	}
	switch ev.Kind {
	case eventKindCommentMention:
		return c.enrichCommentEvent(ctx, ev)
	case "im.message.receive_v1", "message":
		ev = c.enrichIMDocLinks(ctx, ev)
		ev = c.enrichGroupContextWindow(ctx, ev)
		return ev, true
	default:
		return ev, true
	}
}

func (c *Channel) enrichCommentEvent(ctx context.Context, ev sdk.Event) (sdk.Event, bool) {
	fileToken := ev.Metadata["file_token"]
	fileType := ev.Metadata["file_type"]
	commentID := ev.Metadata["comment_id"]
	replyID := ev.Metadata["reply_id"]

	commentText := ""
	if commentID != "" {
		if fetched, err := c.GetComment(ctx, fileToken, fileType, commentID); err == nil {
			commentText = extractCommentText(fetched, replyID)
		}
	}
	if c.replyPrefix != "" && strings.HasPrefix(strings.TrimSpace(commentText), c.replyPrefix) {
		return ev, false // Break self-reply loop.
	}

	sourceURL := c.buildDriveURL(fileType, fileToken)
	if sourceURL != "" {
		ev.Metadata[sdk.MetaKeySourceURL] = sourceURL
	}

	sections := make([]string, 0, 2)
	if commentText != "" {
		ev.Text = commentText
		sections = append(sections, commentText)
	} else {
		sections = append(sections, ev.Text)
	}
	if fileType == fileTypeDocx && fileToken != "" {
		if md, err := c.FetchDocMarkdown(ctx, fileToken); err == nil && strings.TrimSpace(md) != "" {
			sections = append(sections, fmt.Sprintf("[Linked Feishu Doc (%s)]\n%s", fileToken, truncateRunes(md, maxDocExcerptRunes)))
		}
	}
	ev.UntrustedPayload = strings.Join(sections, "\n\n")
	if ev.ThreadID == "" && c.cfg.DefaultChatID != "" {
		ev.ThreadID = c.cfg.DefaultChatID
	}
	return ev, true
}

func (c *Channel) enrichIMDocLinks(ctx context.Context, ev sdk.Event) sdk.Event {
	urls := ExtractFeishuDocURLs(ev.Text)
	if len(urls) == 0 {
		return ev
	}
	sections := make([]string, 0, len(urls)+1)
	sections = append(sections, ev.Text)
	for i, docURL := range urls {
		if i >= 2 {
			break
		}
		if md, err := c.FetchDocMarkdown(ctx, docURL); err == nil && strings.TrimSpace(md) != "" {
			sections = append(sections, fmt.Sprintf("[Linked Feishu Doc (%s)]\n%s", docURL, truncateRunes(md, maxDocExcerptRunes)))
		}
	}
	if len(sections) > 1 {
		ev.UntrustedPayload = strings.Join(sections, "\n\n")
	}
	return ev
}

// ExtractFeishuDocURLs returns deduplicated Feishu docx/wiki URLs found inside text.
func ExtractFeishuDocURLs(text string) []string {
	matches := reFeishuDocURL.FindAllString(text, 4)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(matches))
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		if _, ok := seen[m]; !ok {
			seen[m] = struct{}{}
			out = append(out, m)
		}
	}
	return out
}

// GetComment fetches a Feishu Drive/Doc/Bitable comment via `lark-cli drive +batch-query-comments`.
func (c *Channel) GetComment(ctx context.Context, fileToken, fileType, commentID string) (map[string]any, error) {
	if strings.TrimSpace(fileType) == "" {
		fileType = fileTypeDocx
	}
	res, err := c.runJSON(ctx, []string{
		"drive", "+batch-query-comments", "--as", "user",
		"--token", fileToken, "--type", fileType, "--comment-ids", commentID, "--json",
	}, "")
	if err != nil {
		return nil, err
	}
	data := res
	if d, ok := res["data"].(map[string]any); ok && d != nil {
		data = d
	}
	if items, ok := data["items"].([]any); ok && len(items) > 0 {
		if first, ok2 := items[0].(map[string]any); ok2 {
			return first, nil
		}
	}
	return data, nil
}

// ReplyComment implements sdk.CommentReplyChannel by posting a reply to a Feishu Drive/Doc/Bitable comment,
// automatically falling back to a full-document comment when Feishu rejects replies on whole-document comments.
func (c *Channel) ReplyComment(ctx context.Context, fileToken, fileType, commentID, text string) error {
	if strings.TrimSpace(fileToken) == "" {
		return errcode.ErrParamMissing.WithMsg("ReplyComment requires file_token")
	}
	if strings.TrimSpace(fileType) == "" {
		fileType = fileTypeDocx
	}
	payloadBytes, err := json.Marshal([]map[string]string{{"type": "text", "text": text}})
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	payload := string(payloadBytes)

	if strings.TrimSpace(commentID) != "" {
		_, err = c.runJSON(ctx, []string{
			"drive", "+add-reply", "--as", "user",
			"--token", fileToken, "--type", fileType, "--comment-id", commentID, "--content", "-", "--json",
		}, payload)
		if err == nil {
			return nil
		}
		if !isWholeCommentError(err) {
			return err
		}
	}
	_, err = c.runJSON(ctx, []string{
		"drive", "+add-comment", "--as", "user",
		"--doc", fileToken, "--type", fileType, "--full-comment", "--content", "-", "--json",
	}, payload)
	return err
}

func isWholeCommentError(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	low := strings.ToLower(s)
	return strings.Contains(low, "is_whole") ||
		strings.Contains(low, "whole") ||
		strings.Contains(s, "全文评论") ||
		strings.Contains(low, "does not allow replies") ||
		strings.Contains(low, "not allow replies")
}

// FetchDocMarkdown downloads a Feishu Docx/Wiki page as Markdown via `lark-cli docs +fetch`.
func (c *Channel) FetchDocMarkdown(ctx context.Context, docRef string) (string, error) {
	res, err := c.runJSON(ctx, []string{
		"docs", "+fetch", "--as", "user",
		"--doc", docRef, "--doc-format", "markdown", "--format", "json",
	}, "")
	if err != nil {
		return "", err
	}
	data := res
	if d, ok := res["data"].(map[string]any); ok && d != nil {
		data = d
	}
	if doc, ok := data["document"].(map[string]any); ok && doc != nil {
		data = doc
	}
	for _, key := range []string{"markdown", "content", "raw"} {
		if s, ok := data[key].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s), nil
		}
	}
	return "", nil
}

// StartProgress implements sdk.ProgressChannel by sending an initial blue Card 2.0 reply card.
func (c *Channel) StartProgress(ctx context.Context, ev sdk.Event, agentName, summary string) (string, error) {
	if ev.Kind == eventKindCommentMention || strings.TrimSpace(ev.ThreadID) == "" {
		return "", nil
	}
	replyTo := ""
	if ev.Metadata != nil {
		replyTo = strings.TrimSpace(ev.Metadata[sdk.MetaKeyMessageID])
	}
	if replyTo == "" {
		return "", nil
	}
	card := BuildProgressCard(ProgressCardOpts{
		Title:       fmt.Sprintf("Dispatched | %s", truncateRunes(summary, 44)),
		Agent:       agentName,
		IssueID:     "Routing...",
		StatusLabel: "In Progress",
		Template:    "blue",
		Body:        fmt.Sprintf("Received message and dispatching to **`%s`**. This card will update in-place.", agentName),
	})
	return c.sendCardReply(ctx, replyTo, card)
}

// UpdateProgress implements sdk.ProgressUpdateChannel by patching the active Card 2.0 progress card in-place.
func (c *Channel) UpdateProgress(ctx context.Context, _ sdk.Event, cardRef, agentName, status string) error {
	if strings.TrimSpace(cardRef) == "" || strings.TrimSpace(status) == "" {
		return nil
	}
	return c.PatchCardMessage(ctx, cardRef, BuildProgressCard(ProgressCardOpts{
		Title:       fmt.Sprintf("Working | %s", agentName),
		Agent:       agentName,
		StatusLabel: "In Progress",
		Template:    "blue",
		Body:        status,
	}))
}

// FinishProgress implements sdk.ProgressChannel by patching the Card 2.0 progress card in-place.
func (c *Channel) FinishProgress(ctx context.Context, _ sdk.Event, cardRef, agentName string, res sdk.DispatchResult, dispatchErr error) error {
	if strings.TrimSpace(cardRef) == "" {
		return nil
	}
	opts := ProgressCardOpts{
		Agent: agentName,
	}
	if dispatchErr != nil {
		opts.Title = fmt.Sprintf("Blocked / Failed | %s", agentName)
		opts.StatusLabel = "Blocked"
		opts.Template = "red"
		opts.Body = logger.RedactSecrets(dispatchErr.Error())
	} else {
		opts.Title = fmt.Sprintf("Dispatched | %s", agentName)
		opts.IssueID = res.ExternalID
		if res.Metadata != nil {
			opts.IssueURL = res.Metadata["issue_url"]
		}
		opts.StatusLabel = "Dispatched"
		opts.Template = "green"
		opts.Body = res.Output
		if strings.TrimSpace(opts.Body) == "" {
			opts.Body = fmt.Sprintf("Dispatched to `%s` via `%s`.", agentName, res.Executor)
		}
	}
	return c.PatchCardMessage(ctx, cardRef, BuildProgressCard(opts))
}

func (c *Channel) sendCardReply(ctx context.Context, replyTo string, card map[string]any) (string, error) {
	cardBytes, err := json.Marshal(card)
	if err != nil {
		return "", errcode.ErrInternal.Wrap(err)
	}
	bodyBytes, _ := json.Marshal(map[string]any{
		"msg_type":        "interactive",
		"content":         string(cardBytes),
		"reply_in_thread": false,
	})
	res, err := c.runJSON(ctx, []string{
		"api", "POST", fmt.Sprintf("/open-apis/im/v1/messages/%s/reply", replyTo),
		"--as", "bot", "--data", "-", "--json",
	}, string(bodyBytes))
	if err != nil {
		return "", err
	}
	if data, ok := res["data"].(map[string]any); ok {
		if mid, ok2 := data["message_id"].(string); ok2 {
			return mid, nil
		}
	}
	return "", nil
}

// PatchCardMessage updates an existing Feishu Card 2.0 message in-place via PATCH.
func (c *Channel) PatchCardMessage(ctx context.Context, messageID string, card map[string]any) error {
	cardBytes, err := json.Marshal(card)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	bodyBytes, _ := json.Marshal(map[string]any{"content": string(cardBytes)})
	_, err = c.runJSON(ctx, []string{
		"api", "PATCH", fmt.Sprintf("/open-apis/im/v1/messages/%s", messageID),
		"--as", "bot", "--data", "-", "--json",
	}, string(bodyBytes))
	return err
}

func (c *Channel) buildDriveURL(fileType, fileToken string) string {
	domain := strings.TrimSpace(c.cfg.TenantDomain)
	if domain == "" || strings.TrimSpace(fileToken) == "" {
		return ""
	}
	seg := fileTypeDocx
	if fileType == "bitable" {
		seg = "base"
	} else if fileType != "" {
		seg = fileType
	}
	return fmt.Sprintf("https://%s/%s/%s", domain, seg, fileToken)
}

func extractCommentText(commentObj map[string]any, replyID string) string {
	if replyList, ok := commentObj["reply_list"].(map[string]any); ok {
		if replies, ok2 := replyList["replies"].([]any); ok2 && len(replies) > 0 {
			for _, item := range replies {
				rm, ok3 := item.(map[string]any)
				if !ok3 {
					continue
				}
				rid, _ := rm["reply_id"].(string)
				if replyID != "" && rid == replyID {
					if txt := extractReplyContentText(rm["content"]); txt != "" {
						return txt
					}
				}
			}
			if last, ok3 := replies[len(replies)-1].(map[string]any); ok3 {
				if txt := extractReplyContentText(last["content"]); txt != "" {
					return txt
				}
			}
		}
	}
	return extractReplyContentText(commentObj["content"])
}

func extractReplyContentText(raw any) string {
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(v)
	case map[string]any:
		if elems, ok := v["elements"].([]any); ok {
			parts := make([]string, 0, len(elems))
			for _, el := range elems {
				em, ok2 := el.(map[string]any)
				if !ok2 {
					continue
				}
				if tr, ok3 := em["text_run"].(map[string]any); ok3 {
					if t, _ := tr["text"].(string); t != "" {
						parts = append(parts, t)
					}
				}
			}
			return strings.TrimSpace(strings.Join(parts, ""))
		}
	}
	return ""
}

func truncateRunes(s string, maxLen int) string {
	r := []rune(strings.TrimSpace(s))
	if maxLen <= 0 || len(r) <= maxLen {
		return string(r)
	}
	return string(r[:maxLen]) + "..."
}

func (c *Channel) enrichGroupContextWindow(ctx context.Context, ev sdk.Event) sdk.Event {
	if c == nil {
		return ev
	}
	limit := c.cfg.EffectiveContextWindowMessages()
	if limit <= 0 ||
		strings.HasPrefix(strings.TrimSpace(ev.Text), "/") ||
		!strings.EqualFold(strings.TrimSpace(ev.Metadata[sdk.MetaKeyChatType]), sdk.ChatTypeGroup) {
		return ev
	}
	chatID := strings.TrimSpace(ev.ThreadID)
	if chatID == "" {
		return ev
	}
	args := []string{
		"im", "+chat-messages-list",
		"--as", identityBot,
		"--chat-id", chatID,
		"--no-reactions",
		"--page-size", strconv.Itoa(limit + 1),
		"--json",
	}
	res, err := c.runJSON(ctx, args, "")
	if err != nil {
		return ev
	}
	items := extractFeishuHistoryItems(res)
	if len(items) == 0 {
		return ev
	}
	type windowLine struct {
		ts    time.Time
		hasTS bool
		line  string
	}
	curMsgID := strings.TrimSpace(ev.Metadata[sdk.MetaKeyMessageID])
	entries := make([]windowLine, 0, len(items))
	for _, item := range items {
		msgID, _ := item["message_id"].(string)
		if msgID == "" {
			msgID, _ = item["id"].(string)
		}
		if curMsgID != "" && strings.TrimSpace(msgID) == curMsgID {
			continue
		}
		rawText := extractFeishuHistoryText(item)
		clean := strings.Join(strings.Fields(rawText), " ")
		if clean == "" {
			continue
		}
		clean = truncateRunes(clean, 240)
		senderID, _ := extractFeishuHistorySender(item)
		if senderID == "" {
			senderID = "member"
		}
		ts, hasTS := parseFeishuMessageTime(item)
		entries = append(entries, windowLine{
			ts:    ts,
			hasTS: hasTS,
			line:  fmt.Sprintf("[%s]: %s", senderID, clean),
		})
	}
	if len(entries) == 0 {
		return ev
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].hasTS && entries[j].hasTS {
			return entries[i].ts.Before(entries[j].ts)
		}
		return false
	})
	if len(entries) > limit {
		entries = entries[len(entries)-limit:]
	}
	lines := make([]string, 0, len(entries))
	for _, e := range entries {
		lines = append(lines, e.line)
	}
	if ev.Metadata == nil {
		ev.Metadata = make(map[string]string)
	}
	ev.Metadata[sdk.MetaKeyContextWindow] = strings.Join(lines, "\n")
	return ev
}

func extractFeishuHistoryText(item map[string]any) string {
	var rawContent string
	if body, ok := item["body"].(map[string]any); ok {
		rawContent, _ = body["content"].(string)
	}
	if rawContent == "" {
		rawContent, _ = item["content"].(string)
	}
	if strings.TrimSpace(rawContent) == "" {
		return ""
	}
	msgType, _ := item["msg_type"].(string)
	if msgType == "" {
		msgType, _ = item["message_type"].(string)
	}
	text, _ := extractFeishuContentAndAttachments(msgType, rawContent)
	if mentions, ok := item["mentions"].([]any); ok && len(mentions) > 0 {
		text = stripMentionNames(text, mentions)
	}
	return strings.TrimSpace(text)
}
