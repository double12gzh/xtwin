package dingtalk

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// HasActorActivitySince implements sdk.ThreadActivityReader via read-only `dws chat +chat-messages`
// when channels.dingtalk.radar_poll_history is enabled or listen_kind is "at-me" without disable_auto_radar_poll.
func (c *Channel) HasActorActivitySince(ctx context.Context, threadID, afterMessageID string, afterTime time.Time, actorIDs []string) (bool, string, error) {
	if c == nil || !c.cfg.ShouldPollRadarHistory() {
		return false, "", nil
	}
	target := strings.TrimSpace(strings.TrimPrefix(threadID, "dm:"))
	if target == "" || len(actorIDs) == 0 {
		return false, "", nil
	}
	actors := make(map[string]struct{}, len(actorIDs))
	for _, id := range actorIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			actors[trimmed] = struct{}{}
		}
	}
	if len(actors) == 0 {
		return false, "", nil
	}

	refMsgID := strings.TrimSpace(afterMessageID)
	args := []string{
		"chat", "+chat-messages",
		"--open-conversation-id", target,
		"--limit", "20",
		"-f", "json",
	}
	if !afterTime.IsZero() {
		startTime := afterTime.UTC()
		if refMsgID != "" {
			startTime = startTime.Add(-15 * time.Minute)
		}
		args = append(args, "--start", startTime.Format(time.RFC3339))
	}
	args = appendProfileFlag(args, c.cfg.Profile)

	res, err := c.runJSON(ctx, args)
	if err != nil {
		return false, "", err
	}
	items := extractHistoryItems(res)
	floor := afterTime.UTC().Truncate(time.Second)

	for _, item := range items {
		msgID := firstNonEmptyString(item["message_id"], item["messageId"], item["openMessageId"], item["id"])
		if msgID != "" && msgID == refMsgID {
			if reactorID := findDingTalkReactionActor(item, actors); reactorID != "" {
				return true, reactorID, nil
			}
			continue
		}
		if !floor.IsZero() {
			if ts, ok := parseEventTimestampInLocation(item, c.localLoc()); ok && !ts.UTC().Truncate(time.Second).Before(floor) {
				if reactorID := findDingTalkReactionActor(item, actors); reactorID != "" {
					return true, reactorID, nil
				}
			}
		} else if reactorID := findDingTalkReactionActor(item, actors); reactorID != "" {
			return true, reactorID, nil
		}
		if msgID != "" && c.hasSentMessageID(msgID) {
			continue
		}
		if isBotPayload(item) {
			continue
		}
		if itemText := cleanMentionText(extractHistoryItemText(item)); itemText != "" {
			if c.replyPrefix != "" && strings.HasPrefix(itemText, c.replyPrefix) {
				continue
			}
			if isCommandReceiptEcho(itemText, isSelfPayload(item)) {
				continue
			}
		}
		senderID := matchingSenderActor(item, actors)
		if senderID == "" || c.matchesRobotCode(item, senderID) {
			continue
		}
		if refMsgID != "" {
			replyTo := firstNonEmptyString(
				item["reply_to_message_id"],
				item["replyToMessageId"],
				item["originalMsgId"],
				item["original_message_id"],
				item["inReplyTo"],
			)
			if replyTo == refMsgID {
				return true, senderID, nil
			}
		}
		if !floor.IsZero() {
			ts, ok := parseEventTimestampInLocation(item, c.localLoc())
			if !ok || ts.UTC().Truncate(time.Second).Before(floor) {
				continue
			}
		}
		return true, senderID, nil
	}
	return false, "", nil
}

func extractHistoryItemText(item map[string]any) string {
	if len(item) == 0 {
		return ""
	}
	if t, _, _, _ := extractDingTalkMessageAndAttachments(item); strings.TrimSpace(t) != "" {
		return strings.TrimSpace(t)
	}
	return strings.TrimSpace(firstNonEmptyString(item["text"], item["msgText"]))
}

func matchingSenderActor(item map[string]any, actors map[string]struct{}) string {
	if len(item) == 0 || len(actors) == 0 {
		return ""
	}
	senderObj := asJSONMap(item["sender"])
	candidates := []string{
		anyToString(item[metaKeySenderOpenID]),
		anyToString(item["senderOpenDingtalkId"]),
		anyToString(item["openDingTalkId"]),
		anyToString(item[metaKeySenderUserID]),
		anyToString(item["senderUserId"]),
		anyToString(item["senderStaffId"]),
		anyToString(item["sender_id"]),
		anyToString(item["senderId"]),
		anyToString(item["userId"]),
		anyToString(senderObj["openDingTalkId"]),
		anyToString(senderObj["userId"]),
		anyToString(senderObj["id"]),
	}
	for _, id := range candidates {
		if id == "" {
			continue
		}
		if _, match := actors[id]; match {
			return id
		}
	}
	return ""
}

func findDingTalkReactionActor(item map[string]any, actors map[string]struct{}) string {
	for _, key := range []string{"reactions", "reactionList", "reaction_list", "emotions", "emojiReactions", "emoji_reactions"} {
		rawSlice, ok := item[key].([]any)
		if !ok {
			continue
		}
		for _, elem := range rawSlice {
			rxMap := asJSONMap(elem)
			if len(rxMap) == 0 || isBotPayload(rxMap) {
				continue
			}
			opMap := asJSONMap(rxMap["operator"])
			actorMap := asJSONMap(rxMap["actor"])
			userMap := asJSONMap(rxMap["user"])
			senderMap := asJSONMap(rxMap["sender"])
			if directID := firstNonEmptyString(
				rxMap["openDingTalkId"],
				rxMap["open_dingtalk_id"],
				rxMap[metaKeySenderOpenID],
				rxMap["senderOpenDingtalkId"],
				rxMap["operatorId"],
				rxMap["operator_id"],
				rxMap["userId"],
				rxMap["user_id"],
				rxMap["staffId"],
				rxMap["staff_id"],
				rxMap["senderStaffId"],
				rxMap["uid"],
				opMap["openDingTalkId"],
				opMap["open_dingtalk_id"],
				opMap["userId"],
				opMap["staffId"],
				opMap["id"],
				actorMap["openDingTalkId"],
				actorMap["userId"],
				actorMap["staffId"],
				actorMap["id"],
				userMap["openDingTalkId"],
				userMap["open_dingtalk_id"],
				userMap["userId"],
				userMap["staffId"],
				userMap["id"],
				senderMap["openDingTalkId"],
				senderMap["userId"],
				senderMap["staffId"],
			); directID != "" {
				if _, match := actors[directID]; match {
					return directID
				}
			}
			for _, listKey := range []string{"users", "userIds", "openDingTalkIds", "reactors", "operators", "reactionUsers", "emotionUsers"} {
				uSlice, ok := rxMap[listKey].([]any)
				if !ok {
					continue
				}
				for _, uElem := range uSlice {
					if s, isStr := uElem.(string); isStr {
						trimmed := strings.TrimSpace(s)
						if _, match := actors[trimmed]; match {
							return trimmed
						}
						continue
					}
					uObj := asJSONMap(uElem)
					if len(uObj) == 0 || isBotPayload(uObj) {
						continue
					}
					uid := firstNonEmptyString(
						uObj["openDingTalkId"],
						uObj["open_dingtalk_id"],
						uObj[metaKeySenderOpenID],
						uObj["senderOpenDingtalkId"],
						uObj["operatorId"],
						uObj["userId"],
						uObj["user_id"],
						uObj["staffId"],
						uObj["staff_id"],
						uObj["uid"],
						uObj["id"],
					)
					if _, match := actors[uid]; match {
						return uid
					}
				}
			}
		}
	}
	return ""
}

// EnrichEvent implements sdk.EventEnricher by optionally loading a bounded preceding group message
// context window into ev.Metadata[sdk.MetaKeyContextWindow] when ContextWindowMessages > 0.
func (c *Channel) EnrichEvent(ctx context.Context, ev sdk.Event) (sdk.Event, bool) {
	if ev.Metadata == nil {
		ev.Metadata = make(map[string]string)
	}
	if c == nil {
		return ev, true
	}
	limit := c.cfg.EffectiveContextWindowMessages()
	if limit <= 0 ||
		strings.TrimSpace(ev.Metadata[sdk.MetaKeyContextWindow]) != "" ||
		ev.Kind == eventKindAction ||
		ev.Kind == eventKindCard ||
		ev.Kind == eventKindReaction ||
		strings.HasPrefix(strings.TrimSpace(ev.Text), "/") ||
		!strings.EqualFold(strings.TrimSpace(ev.Metadata[sdk.MetaKeyChatType]), sdk.ChatTypeGroup) {
		return ev, true
	}
	target := strings.TrimSpace(ev.ThreadID)
	if target == "" || strings.HasPrefix(target, "dm:") {
		return ev, true
	}

	args := []string{
		"chat", "+chat-messages",
		"--open-conversation-id", target,
		"--no-reactions",
		"--limit", strconv.Itoa(limit + 1),
		"-f", "json",
	}
	args = appendProfileFlag(args, c.cfg.Profile)

	res, err := c.runJSON(ctx, args)
	if err != nil {
		return ev, true
	}
	items := extractHistoryItems(res)
	if len(items) == 0 {
		return ev, true
	}

	type windowLine struct {
		ts    time.Time
		hasTS bool
		line  string
	}
	curMsgID := strings.TrimSpace(ev.Metadata[sdk.MetaKeyMessageID])
	entries := make([]windowLine, 0, len(items))
	for _, item := range items {
		msgID := firstNonEmptyString(item["message_id"], item["messageId"], item["openMessageId"], item["id"])
		if curMsgID != "" && msgID == curMsgID {
			continue
		}
		rawText, _, _, _ := extractDingTalkMessageAndAttachments(item)
		clean := strings.Join(strings.Fields(cleanMentionText(rawText)), " ")
		if clean == "" {
			continue
		}
		clean = truncateContextRunes(clean, 240)
		senderObj := asJSONMap(item["sender"])
		senderLabel := firstNonEmptyString(
			item["senderNick"],
			senderObj["nick"],
			senderObj["name"],
		)
		if senderLabel == "" {
			if s, ok := item["sender"].(string); ok && strings.TrimSpace(s) != "" {
				senderLabel = strings.TrimSpace(s)
			}
		}
		if senderLabel == "" {
			senderLabel = firstNonEmptyString(
				item[metaKeySenderOpenID],
				item["senderOpenDingtalkId"],
				item["openDingTalkId"],
				senderObj["openDingTalkId"],
				"member",
			)
		}
		ts, hasTS := parseEventTimestampInLocation(item, c.localLoc())
		entries = append(entries, windowLine{
			ts:    ts,
			hasTS: hasTS,
			line:  fmt.Sprintf("[%s]: %s", senderLabel, clean),
		})
	}
	if len(entries) == 0 {
		return ev, true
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
	ev.Metadata[sdk.MetaKeyContextWindow] = strings.Join(lines, "\n")
	return ev, true
}

func truncateContextRunes(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "..."
}

func extractHistoryItems(res map[string]any) []map[string]any {
	if len(res) == 0 {
		return nil
	}
	containers := []map[string]any{res}
	if data := asJSONMap(res["data"]); len(data) > 0 {
		containers = append(containers, data)
	}
	for _, m := range containers {
		for _, key := range []string{"items", "messages", "list", "records"} {
			rawSlice, ok := m[key].([]any)
			if !ok {
				continue
			}
			out := make([]map[string]any, 0, len(rawSlice))
			for _, elem := range rawSlice {
				if row := asJSONMap(elem); len(row) > 0 {
					out = append(out, row)
				}
			}
			return out
		}
	}
	return nil
}

// dingtalkMediaOrigins lists the vendor-controlled CDN suffixes that may serve inbound media.
var dingtalkMediaOrigins = []string{".dingtalk.com", ".alicdn.com", ".aliyuncs.com"}

// allowedDingTalkMediaURL rejects non-HTTPS, userinfo, non-default ports, literal-IP,
// private-network, and non-vendor hosts so an attacker-controlled picURL cannot turn the
// gateway into an SSRF probe.
func allowedDingTalkMediaURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.User != nil {
		return false
	}
	if port := u.Port(); port != "" && port != "443" {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" || net.ParseIP(host) != nil {
		return false
	}
	for _, origin := range dingtalkMediaOrigins {
		if strings.HasSuffix(host, origin) {
			return true
		}
	}
	return false
}

// DownloadAttachment implements sdk.AttachmentDownloader for DingTalk image attachments
// via direct URL or `dws chat +messages-resource-download` inside an isolated temporary directory.
func (c *Channel) DownloadAttachment(ctx context.Context, ev sdk.Event, att sdk.AttachmentRef, maxBytes int64) ([]byte, string, error) {
	if maxBytes <= 0 {
		maxBytes = 6 * 1024 * 1024
	}
	if u := strings.TrimSpace(att.URL); u != "" {
		if !allowedDingTalkMediaURL(u) {
			return nil, "", errcode.ErrParamInvalid.WithMsg("dingtalk attachment URL is not an allowed media origin")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
		if err == nil {
			cli := &http.Client{
				Timeout: 20 * time.Second,
				CheckRedirect: func(req *http.Request, via []*http.Request) error {
					if len(via) >= 3 {
						return errcode.ErrParamInvalid.WithMsg("dingtalk attachment download exceeded redirect limit")
					}
					if !allowedDingTalkMediaURL(req.URL.String()) {
						return errcode.ErrParamInvalid.WithMsg("dingtalk attachment redirect left the allowed media origins")
					}
					return nil
				},
			}
			resp, doErr := cli.Do(req) // #nosec G704 -- URL constrained to DingTalk media origins by allowedDingTalkMediaURL
			if doErr == nil {
				data, rErr := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
				ct := strings.TrimSpace(resp.Header.Get("Content-Type"))
				_ = resp.Body.Close()
				if rErr == nil && resp.StatusCode < http.StatusBadRequest && len(data) > 0 {
					return data, nonEmpty(ct, att.MimeType), nil
				}
			}
		}
	}

	resID := strings.TrimSpace(att.FileID)
	if resID == "" {
		return nil, "", errcode.ErrParamMissing.WithMsg("dingtalk attachment requires file_id or url")
	}
	msgID := ""
	convID := strings.TrimSpace(ev.ThreadID)
	if ev.Metadata != nil {
		msgID = strings.TrimSpace(ev.Metadata[sdk.MetaKeyMessageID])
		if convID == "" {
			convID = strings.TrimSpace(ev.Metadata[metaKeyConversationID])
		}
	}

	tmpDir, err := os.MkdirTemp("", "xtwin-dt-att-*")
	if err != nil {
		return nil, "", errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	relOut := "attachment.bin"
	resType := sdk.AttachmentKindImage
	if strings.EqualFold(strings.TrimSpace(att.Kind), sdk.AttachmentKindFile) {
		resType = sdk.AttachmentKindFile
	}
	args := []string{
		"chat", "+messages-resource-download",
		"--type", resType,
		"--resource-id", resID,
		"--output", relOut,
		"-f", "json",
	}
	if msgID != "" {
		args = append(args, "--message-id", msgID)
	}
	if convID != "" && !strings.HasPrefix(convID, "dm:") {
		args = append(args, "--open-conversation-id", convID)
	}
	args = appendProfileFlag(args, c.cfg.Profile)

	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	release, acqErr := c.acquireSubprocess(ctx)
	if acqErr != nil {
		return nil, "", acqErr
	}
	defer release()

	if c.execFn != nil {
		if _, _, runErr := c.execFn(ctx, c.bin, args); runErr != nil {
			return nil, "", errcode.ErrExecutorFailed.WithMsg(logger.RedactSecrets(runErr.Error())).Wrap(runErr)
		}
	} else {
		cmd := exec.CommandContext(ctx, c.bin, args...) // #nosec G204 -- configured dws binary
		cmd.Dir = tmpDir
		cmd.Env = dwsEnv()
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		if runErr := cmd.Run(); runErr != nil {
			raw := nonEmpty(outBuf.String(), errBuf.String())
			return nil, "", errcode.ErrExecutorFailed.WithMsg(logger.RedactSecrets(raw)).Wrap(runErr)
		}
	}

	target := resolveDownloadedAttachmentFile(tmpDir, relOut)
	f, err := os.Open(target) // #nosec G304 -- file written inside dedicated temporary directory
	if err != nil {
		return nil, "", errcode.ErrExecutorFailed.Wrap(err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, "", errcode.ErrExecutorFailed.Wrap(err)
	}
	return data, nonEmpty(att.MimeType, http.DetectContentType(data)), nil
}

func resolveDownloadedAttachmentFile(tmpDir, preferredRel string) string {
	direct := filepath.Join(tmpDir, preferredRel)
	if fi, err := os.Lstat(direct); err == nil && fi.Mode().IsRegular() {
		return direct
	}
	entries, err := os.ReadDir(tmpDir)
	if err == nil {
		for _, ent := range entries {
			if !ent.IsDir() && ent.Type().IsRegular() {
				return filepath.Join(tmpDir, ent.Name())
			}
		}
	}
	return direct
}
