package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// BuildApprovalCard constructs a Feishu interactive approval card bound to a canonical ApprovalID.
// When card.Kind == "menu", it renders an interactive `/menu` card from `menu_buttons_json`.
// When card.Kind == "draft_reply", it renders the 3-button draft confirmation card
// (Send Reply / Convert to Task / Ignore) unless explicit multi-choice Options are provided.
func BuildApprovalCard(card sdk.ApprovalCard) map[string]any {
	if strings.EqualFold(strings.TrimSpace(card.Kind), "menu") {
		return buildMenuCard(card)
	}
	view := sdk.BuildApprovalCardView(card)
	return map[string]any{
		"config": map[string]any{"wide_screen_mode": true},
		"header": map[string]any{
			"template": view.Theme,
			"title":    map[string]any{"tag": "plain_text", "content": view.Title},
		},
		"elements": []any{
			map[string]any{"tag": "markdown", "content": strings.Join(feishuApprovalLines(view), "\n")},
			map[string]any{"tag": "hr"},
			map[string]any{"tag": "action", "actions": feishuApprovalActions(card, view)},
		},
	}
}

func feishuApprovalLines(view sdk.ApprovalCardView) []string {
	lines := []string{
		fmt.Sprintf("**%s**: `%s`", view.IDLabel, view.IDValue),
		fmt.Sprintf("**Subject**: %s", view.Subject),
	}
	if view.AgentName != "" {
		label := "Target Agent"
		if view.IsDraftReply {
			label = "Agent"
		}
		lines = append(lines, fmt.Sprintf("**%s**: `%s`", label, view.AgentName))
	}
	if view.SourceURL != "" {
		lines = append(lines, fmt.Sprintf("**Source**: %s", view.SourceURL))
	}
	if view.IsDraftReply {
		if view.HasReplyTarget && view.DeliveryTarget != "" {
			lines = append(lines, fmt.Sprintf("**将发送到**: `%s`", view.DeliveryTarget))
		} else if !view.HasReplyTarget {
			lines = append(lines, "**投递目标**: 仅确认结单（无外部会话，不重发消息）")
		}
	}
	if view.OriginalText != "" {
		lines = append(lines, "", "**Original Message**:", "> "+view.OriginalText)
	}
	if view.Question != "" {
		lines = append(lines, "", "**Question**: "+view.Question)
	}
	if view.Summary != "" {
		if view.IsDraftReply {
			label := "**Proposed Reply**:"
			if !view.HasReplyTarget {
				label = "**Report Summary**:"
			}
			lines = append(lines, "", label, view.Summary)
		} else {
			lines = append(lines, "", view.Summary)
		}
	}
	if view.ConfirmURL != "" {
		lines = append(lines, "", fmt.Sprintf("[Open Confirm / Edit Page](%s)", view.ConfirmURL))
	}
	return lines
}

func feishuApprovalActions(card sdk.ApprovalCard, view sdk.ApprovalCardView) []any {
	actions := make([]any, 0, len(view.Actions))
	for _, act := range view.Actions {
		value := map[string]any{
			"action":              act.ID,
			sdk.MetaKeyApprovalID: card.ApprovalID,
		}
		for k, v := range act.Metadata {
			value[k] = v
		}
		if view.IsDraftReply {
			value["draft_id"] = card.ApprovalID
		}
		actions = append(actions, map[string]any{
			"tag":   "button",
			"type":  act.Style,
			"text":  map[string]any{"tag": "plain_text", "content": act.Label},
			"value": value,
		})
	}
	return actions
}

type feishuMenuButtonSpec struct {
	Label   string         `json:"label"`
	Action  string         `json:"action"`
	Primary bool           `json:"primary,omitempty"`
	Context map[string]any `json:"context,omitempty"`
}

func buildMenuCard(card sdk.ApprovalCard) map[string]any {
	title := strings.TrimSpace(card.Title)
	if title == "" {
		title = "XTwin Control Menu"
	}
	body := strings.TrimSpace(card.Summary)
	if body == "" {
		body = strings.TrimSpace(card.Subject)
	}
	if body == "" {
		body = "-"
	}

	var actions []any
	if card.Metadata != nil {
		if rawBtns := strings.TrimSpace(card.Metadata[sdk.MetaKeyMenuButtonsJSON]); rawBtns != "" {
			var specs []feishuMenuButtonSpec
			if json.Unmarshal([]byte(rawBtns), &specs) == nil {
				for _, spec := range specs {
					lbl := strings.TrimSpace(spec.Label)
					if lbl == "" {
						continue
					}
					btnType := "default"
					if spec.Primary {
						btnType = "primary"
					}
					actName := strings.TrimSpace(spec.Action)
					if actName == "" {
						actName = "menu_select"
					}
					val := map[string]any{"action": actName}
					for k, v := range spec.Context {
						if strings.TrimSpace(k) != "" {
							val[k] = v
						}
					}
					actions = append(actions, map[string]any{
						"tag":   "button",
						"type":  btnType,
						"text":  map[string]any{"tag": "plain_text", "content": lbl},
						"value": val,
					})
				}
			}
		}
	}

	elements := []any{
		map[string]any{"tag": "markdown", "content": body},
	}
	if len(actions) > 0 {
		elements = append(elements,
			map[string]any{"tag": "hr"},
			map[string]any{"tag": "action", "actions": actions},
		)
	}

	return map[string]any{
		"config": map[string]any{"wide_screen_mode": true},
		"header": map[string]any{
			"template": "blue",
			"title":    map[string]any{"tag": "plain_text", "content": title},
		},
		"elements": elements,
	}
}

// SendApprovalCard implements sdk.InteractiveChannel by delivering an interactive approval or menu card.
func (c *Channel) SendApprovalCard(ctx context.Context, threadID string, card sdk.ApprovalCard) (string, error) {
	cardMap := BuildApprovalCard(card)
	if strings.EqualFold(strings.TrimSpace(card.Kind), "menu") && card.Metadata != nil {
		if existingID := strings.TrimSpace(card.Metadata[sdk.MetaKeyExistingMessageID]); existingID != "" {
			if strings.HasPrefix(existingID, "om_") {
				if err := c.PatchCardMessage(ctx, existingID, cardMap); err != nil {
					return "", err
				}
				return existingID, nil
			}
			bodyBytes, err := json.Marshal(map[string]any{
				"token": existingID,
				"card":  cardMap,
			})
			if err != nil {
				return "", errcode.ErrInternal.Wrap(err)
			}
			if _, err := c.runJSON(ctx, []string{
				"api", "POST", "/open-apis/interactive/v1/card/update",
				"--as", "bot", "--data", "-", "--json",
			}, string(bodyBytes)); err != nil {
				return "", err
			}
			return existingID, nil
		}
	}

	target := strings.TrimSpace(threadID)
	if target == "" {
		target = c.cfg.DefaultChatID
	}
	if target == "" {
		return "", errcode.ErrParamMissing.WithMsg("SendApprovalCard requires threadID or channels.feishu.default_chat_id")
	}
	receiveType := "chat_id"
	if strings.HasPrefix(target, "ou_") {
		receiveType = "open_id"
	}
	cardJSON, err := json.Marshal(cardMap)
	if err != nil {
		return "", errcode.ErrInternal.Wrap(err)
	}
	paramsJSON, _ := json.Marshal(map[string]string{"receive_id_type": receiveType})
	bodyBytes, _ := json.Marshal(map[string]any{
		"receive_id": target,
		"msg_type":   "interactive",
		"content":    string(cardJSON),
	})
	res, err := c.runJSON(ctx, []string{
		"api", "POST", "/open-apis/im/v1/messages",
		"--as", "bot", "--params", string(paramsJSON), "--data", "-", "--json",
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

// UpdateCallbackCard implements sdk.InteractiveChannel via Feishu delayed card update by callback token
// (or in-place PATCH when callbackToken is a sent card message_id `om_...`).
func (c *Channel) UpdateCallbackCard(ctx context.Context, callbackToken string, outcome sdk.ActionOutcome, operatorID string) error {
	tok := strings.TrimSpace(callbackToken)
	if tok == "" {
		return nil
	}
	tmpl := strings.TrimSpace(outcome.Theme)
	if tmpl == "" {
		tmpl = "green"
	}
	card := map[string]any{
		"config": map[string]any{"wide_screen_mode": true},
		"header": map[string]any{
			"title":    map[string]any{"tag": "plain_text", "content": outcome.Title},
			"template": tmpl,
		},
		"elements": []any{
			map[string]any{
				"tag":  "div",
				"text": map[string]any{"tag": "lark_md", "content": outcome.Body},
			},
		},
	}
	if strings.HasPrefix(tok, "om_") {
		return c.PatchCardMessage(ctx, tok, card)
	}
	if op := strings.TrimSpace(operatorID); op != "" {
		card["open_ids"] = []string{op}
	}
	payload := map[string]any{
		"token": tok,
		"card":  card,
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	_, err = c.runJSON(ctx, []string{
		"api", "POST", "/open-apis/interactive/v1/card/update",
		"--as", "bot", "--data", "-", "--json",
	}, string(bodyBytes))
	return err
}

// ParseCardActionEvent extracts a canonical sdk.ActionEvent from either nested Feishu Event v2
// or flattened `lark-cli event consume card.action.trigger` JSON.
func ParseCardActionEvent(rawLine string) (sdk.ActionEvent, bool) {
	var envelope map[string]any
	if err := json.Unmarshal([]byte(rawLine), &envelope); err != nil {
		return sdk.ActionEvent{}, false
	}
	var (
		valMap    map[string]any
		actorID   string
		token     string
		chatID    string
		openMsgID string
		eventID   string
	)
	if evMap, ok := envelope["event"].(map[string]any); ok {
		headerMap, _ := envelope["header"].(map[string]any)
		eventID, _ = headerMap["event_id"].(string)
		actionMap, _ := evMap["action"].(map[string]any)
		valMap = parseActionValueMap(actionMap["value"])
		operatorMap, _ := evMap["operator"].(map[string]any)
		actorID, _ = operatorMap["open_id"].(string)
		token, _ = evMap["token"].(string)
		ctxMap, _ := evMap["context"].(map[string]any)
		chatID, _ = ctxMap["open_chat_id"].(string)
		openMsgID, _ = ctxMap["open_message_id"].(string)
		if openMsgID == "" {
			openMsgID, _ = evMap["open_message_id"].(string)
		}
	} else {
		eventID, _ = envelope["event_id"].(string)
		valMap = parseActionValueMap(envelope["action_value"])
		actorID, _ = envelope["operator_id"].(string)
		token, _ = envelope["token"].(string)
		chatID, _ = envelope["open_chat_id"].(string)
		if chatID == "" {
			chatID, _ = envelope["chat_id"].(string)
		}
		openMsgID, _ = envelope["open_message_id"].(string)
		if openMsgID == "" {
			openMsgID, _ = envelope["message_id"].(string)
		}
	}
	action, _ := valMap["action"].(string)
	approvalID, _ := valMap[sdk.MetaKeyApprovalID].(string)
	if strings.TrimSpace(approvalID) == "" {
		approvalID, _ = valMap["draft_id"].(string)
	}
	if strings.TrimSpace(approvalID) == "" {
		approvalID, _ = valMap[sdk.MetaKeyTaskID].(string)
	}
	menuIntentID, _ := valMap[sdk.MetaKeyMenuIntentID].(string)
	if strings.TrimSpace(menuIntentID) == "" {
		menuIntentID, _ = valMap[sdk.MetaKeyIntentID].(string)
	}
	menuIntentID = strings.TrimSpace(menuIntentID)
	if menuIntentID != "" && strings.TrimSpace(action) == "" {
		action = "menu_select"
	}
	if strings.TrimSpace(action) == "" || (strings.TrimSpace(approvalID) == "" && menuIntentID == "") {
		return sdk.ActionEvent{}, false
	}

	selectedOpt, _ := valMap[sdk.MetaKeySelectedOption].(string)
	selectedOptIdx, _ := valMap[sdk.MetaKeySelectedOptionIndex].(string)
	meta := make(map[string]string)
	if strings.TrimSpace(selectedOptIdx) != "" {
		meta[sdk.MetaKeySelectedOptionIndex] = strings.TrimSpace(selectedOptIdx)
	}
	if strings.TrimSpace(openMsgID) != "" {
		meta[sdk.MetaKeyMessageID] = strings.TrimSpace(openMsgID)
		meta[sdk.MetaKeyExistingMessageID] = strings.TrimSpace(openMsgID)
	}
	if strings.TrimSpace(eventID) != "" {
		meta["event_id"] = strings.TrimSpace(eventID)
	}
	if menuIntentID != "" {
		meta[sdk.MetaKeyMenuIntentID] = menuIntentID
		meta[sdk.MetaKeyIntentID] = menuIntentID
	}
	if len(meta) == 0 {
		meta = nil
	}

	return sdk.ActionEvent{
		ApprovalID:     strings.TrimSpace(approvalID),
		Action:         strings.TrimSpace(action),
		ActorID:        strings.TrimSpace(actorID),
		CallbackToken:  strings.TrimSpace(token),
		Channel:        "feishu",
		ThreadID:       strings.TrimSpace(chatID),
		SelectedOption: strings.TrimSpace(selectedOpt),
		Metadata:       meta,
	}, true
}

func parseActionValueMap(raw any) map[string]any {
	if m, ok := raw.(map[string]any); ok {
		return m
	}
	if s, ok := raw.(string); ok && strings.TrimSpace(s) != "" {
		var m map[string]any
		if err := json.Unmarshal([]byte(s), &m); err == nil {
			return m
		}
	}
	return nil
}

// SyncSlashCommands idempotently registers all dynamically derived slash commands on the Feishu app.
func (c *Channel) SyncSlashCommands(ctx context.Context, cfg *config.Config, dryRun bool) ([]SlashCommand, error) {
	cmds := DynamicSlashCommands(cfg)
	for _, spec := range cmds {
		args := []string{
			"application", "+slash-command-create", "--as", "bot",
			"--command", spec.Command,
			"--description", spec.Description,
			"--force", "--json",
		}
		if dryRun {
			args = append(args, "--dry-run")
		}
		if _, err := c.runJSON(ctx, args, ""); err != nil {
			return nil, err
		}
	}
	return cmds, nil
}

// EvaluateOAuthHealth evaluates `lark-cli auth status --json` into a HealthState and human summary.
func EvaluateOAuthHealth(payload map[string]any, warnHours float64, now time.Time) (sdk.HealthState, string, string) {
	if warnHours <= 0 {
		warnHours = 48.0
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	identities, _ := payload["identities"].(map[string]any)
	user, _ := identities["user"].(map[string]any)
	if len(user) == 0 {
		// Bot-only workspace or older CLI output: treat as healthy if payload parsed cleanly.
		return sdk.HealthHealthy, "bot identity ready (no user OAuth configured)", ""
	}
	avail, _ := user["available"].(bool)
	status, _ := user["tokenStatus"].(string)
	if status == "" {
		status, _ = user["status"].(string)
	}
	statusLower := strings.ToLower(strings.TrimSpace(status))
	if !avail || statusLower == "expired" || statusLower == "invalid" || statusLower == "revoked" {
		return sdk.HealthDanger, fmt.Sprintf("Feishu User OAuth %s", statusLower), "run 'lark-cli auth login --recommend' to re-authorize"
	}

	if refreshRaw, _ := user["refreshExpiresAt"].(string); strings.TrimSpace(refreshRaw) != "" {
		if ts, ok := parseTimestamp(refreshRaw); ok {
			hoursLeft := math.Round(ts.Sub(now).Hours()*10) / 10
			if hoursLeft <= 0 {
				return sdk.HealthDanger, "Feishu User refresh_token expired", "run 'lark-cli auth login --recommend' to re-authorize"
			}
			if hoursLeft <= warnHours {
				return sdk.HealthWarning, fmt.Sprintf("Feishu User OAuth expiring in %.1fh (threshold %.0fh)", hoursLeft, warnHours), "run 'lark-cli auth login --recommend' before expiry"
			}
			return sdk.HealthHealthy, fmt.Sprintf("Feishu User OAuth valid (%.1f days left)", hoursLeft/24.0), ""
		}
	}
	return sdk.HealthHealthy, fmt.Sprintf("Feishu User OAuth status=%s", statusLower), ""
}

func parseTimestamp(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// Compile-time proof of the optional channel seams and capability families implemented by this adapter.
var (
	_ sdk.CapabilityChannel      = (*Channel)(nil)
	_ sdk.MessagingChannel       = (*Channel)(nil)
	_ sdk.InteractiveCardChannel = (*Channel)(nil)
	_ sdk.MediaEnrichmentChannel = (*Channel)(nil)
	_ sdk.ThreadContextChannel   = (*Channel)(nil)
	_ sdk.ProgressChannel        = (*Channel)(nil)
	_ sdk.ProgressUpdateChannel  = (*Channel)(nil)
	_ sdk.MenuCardContextChannel = (*Channel)(nil)
	_ sdk.OwnerDMChannel         = (*Channel)(nil)
	_ sdk.CardRefChannel         = (*Channel)(nil)
)

// MenuCardContext implements sdk.MenuCardContextChannel: action/card events carry the
// reference of the previously sent card so /menu updates it in place.
func (c *Channel) MenuCardContext(ev sdk.Event) map[string]string {
	out := map[string]string{}
	if ev.Metadata == nil {
		return out
	}
	if !isMenuActionEvent(ev) {
		return out
	}
	if mid := strings.TrimSpace(ev.Metadata[sdk.MetaKeyMessageID]); strings.HasPrefix(mid, "om_") {
		out[sdk.MetaKeyExistingMessageID] = mid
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

// OwnerDMThreadID implements sdk.OwnerDMChannel: Feishu owner IDs are chat/user IDs as-is.
func (c *Channel) OwnerDMThreadID(ownerID string) (string, bool) {
	if id := strings.TrimSpace(ownerID); id != "" {
		return id, true
	}
	return "", false
}

// DefaultThreadID implements sdk.OwnerDMChannel.
func (c *Channel) DefaultThreadID() string { return strings.TrimSpace(c.cfg.DefaultChatID) }

// ResolveCallbackRef implements sdk.CardRefChannel.
func (c *Channel) ResolveCallbackRef(externalRef, _ string) string {
	return strings.TrimSpace(externalRef)
}
