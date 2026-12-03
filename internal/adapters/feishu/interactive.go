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
// When card.Kind == "draft_reply", it renders the 3-button draft confirmation card
// (Send Reply / Convert to Task / Ignore) unless explicit multi-choice Options are provided.
func BuildApprovalCard(card sdk.ApprovalCard) map[string]any {
	if strings.EqualFold(strings.TrimSpace(card.Kind), sdk.ApprovalKindDraftReply) {
		return buildDraftReplyCard(card)
	}
	title := strings.TrimSpace(card.Title)
	if title == "" {
		title = fmt.Sprintf("Approval Required | %s", card.ApprovalID)
	}
	mdLines := []string{
		fmt.Sprintf("**Approval ID**: `%s`", card.ApprovalID),
		fmt.Sprintf("**Subject**: %s", card.Subject),
	}
	if card.AgentName != "" {
		mdLines = append(mdLines, fmt.Sprintf("**Target Agent**: `%s`", card.AgentName))
	}
	if q := resolveCardQuestion(card); q != "" {
		mdLines = append(mdLines, "", "**Question**: "+q)
	}
	if strings.TrimSpace(card.Summary) != "" {
		mdLines = append(mdLines, "", card.Summary)
	}
	if confirmURL := resolveCardConfirmURL(card); confirmURL != "" {
		mdLines = append(mdLines, "", fmt.Sprintf("[Open Confirm / Edit Page](%s)", confirmURL))
	}

	var actions []any
	if opts := cleanFeishuOptions(card.Options); len(opts) > 0 {
		actions = buildFeishuOptionButtons(card.ApprovalID, opts)
	} else {
		actions = []any{
			map[string]any{
				"tag":  "button",
				"type": "primary",
				"text": map[string]any{"tag": "plain_text", "content": "Approve"},
				"value": map[string]any{
					"action":      "approve",
					"approval_id": card.ApprovalID,
				},
			},
			map[string]any{
				"tag":  "button",
				"type": "default",
				"text": map[string]any{"tag": "plain_text", "content": "Defer"},
				"value": map[string]any{
					"action":      "defer",
					"approval_id": card.ApprovalID,
				},
			},
			map[string]any{
				"tag":  "button",
				"type": "danger",
				"text": map[string]any{"tag": "plain_text", "content": "Reject"},
				"value": map[string]any{
					"action":      "reject",
					"approval_id": card.ApprovalID,
				},
			},
		}
	}

	return map[string]any{
		"config": map[string]any{"wide_screen_mode": true},
		"header": map[string]any{
			"template": "orange",
			"title":    map[string]any{"tag": "plain_text", "content": title},
		},
		"elements": []any{
			map[string]any{"tag": "markdown", "content": strings.Join(mdLines, "\n")},
			map[string]any{"tag": "hr"},
			map[string]any{
				"tag":     "action",
				"actions": actions,
			},
		},
	}
}

func resolveCardQuestion(card sdk.ApprovalCard) string {
	if q := strings.TrimSpace(card.Question); q != "" {
		return q
	}
	if card.Metadata != nil {
		return strings.TrimSpace(card.Metadata["question"])
	}
	return ""
}

func resolveCardConfirmURL(card sdk.ApprovalCard) string {
	if card.Metadata == nil {
		return ""
	}
	return strings.TrimSpace(card.Metadata["confirm_url"])
}

func cleanFeishuOptions(raw []string) []string {
	out := make([]string, 0, len(raw))
	for _, s := range raw {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func buildFeishuOptionButtons(approvalID string, opts []string) []any {
	actions := make([]any, 0, len(opts)+1)
	for i, opt := range opts {
		btnType := "default"
		if i == 0 {
			btnType = "primary"
		}
		actions = append(actions, map[string]any{
			"tag":  "button",
			"type": btnType,
			"text": map[string]any{"tag": "plain_text", "content": opt},
			"value": map[string]any{
				"action":          "approve",
				"approval_id":     approvalID,
				"selected_option": opt,
			},
		})
	}
	actions = append(actions, map[string]any{
		"tag":  "button",
		"type": "danger",
		"text": map[string]any{"tag": "plain_text", "content": "Reject"},
		"value": map[string]any{
			"action":      "reject",
			"approval_id": approvalID,
		},
	})
	return actions
}

func buildDraftReplyCard(card sdk.ApprovalCard) map[string]any {
	title := strings.TrimSpace(card.Title)
	if title == "" {
		title = fmt.Sprintf("Draft Reply Confirmation | %s", card.ApprovalID)
	}
	mdLines := []string{
		fmt.Sprintf("**Draft ID**: `%s`", card.ApprovalID),
		fmt.Sprintf("**Subject**: %s", card.Subject),
	}
	if card.AgentName != "" {
		mdLines = append(mdLines, fmt.Sprintf("**Agent**: `%s`", card.AgentName))
	}
	if card.Metadata != nil {
		if srcURL := strings.TrimSpace(card.Metadata[sdk.MetaKeySourceURL]); srcURL != "" {
			mdLines = append(mdLines, fmt.Sprintf("**Source**: %s", srcURL))
		}
		if orig := strings.TrimSpace(card.Metadata["original_text"]); orig != "" {
			mdLines = append(mdLines, "", "**Original Message**:", "> "+orig)
		}
	}
	if q := resolveCardQuestion(card); q != "" {
		mdLines = append(mdLines, "", "**Question**: "+q)
	}
	if strings.TrimSpace(card.Summary) != "" {
		mdLines = append(mdLines, "", "**Proposed Reply**:", card.Summary)
	}
	if confirmURL := resolveCardConfirmURL(card); confirmURL != "" {
		mdLines = append(mdLines, "", fmt.Sprintf("[Open Confirm / Edit Page](%s)", confirmURL))
	}

	var actions []any
	if opts := cleanFeishuOptions(card.Options); len(opts) > 0 {
		actions = buildFeishuOptionButtons(card.ApprovalID, opts)
	} else {
		actions = make([]any, 0, 3)
		if strings.TrimSpace(card.Summary) != "" {
			actions = append(actions, map[string]any{
				"tag":  "button",
				"type": "primary",
				"text": map[string]any{"tag": "plain_text", "content": "Send Reply"},
				"value": map[string]any{
					"action":      "send_draft_reply",
					"approval_id": card.ApprovalID,
					"draft_id":    card.ApprovalID,
				},
			})
		}
		actions = append(actions,
			map[string]any{
				"tag":  "button",
				"type": "default",
				"text": map[string]any{"tag": "plain_text", "content": "Convert to Task"},
				"value": map[string]any{
					"action":      "convert_draft_to_task",
					"approval_id": card.ApprovalID,
					"draft_id":    card.ApprovalID,
				},
			},
			map[string]any{
				"tag":  "button",
				"type": "danger",
				"text": map[string]any{"tag": "plain_text", "content": "Ignore"},
				"value": map[string]any{
					"action":      "ignore_draft",
					"approval_id": card.ApprovalID,
					"draft_id":    card.ApprovalID,
				},
			},
		)
	}

	return map[string]any{
		"config": map[string]any{"wide_screen_mode": true},
		"header": map[string]any{
			"template": "blue",
			"title":    map[string]any{"tag": "plain_text", "content": title},
		},
		"elements": []any{
			map[string]any{"tag": "markdown", "content": strings.Join(mdLines, "\n")},
			map[string]any{"tag": "hr"},
			map[string]any{"tag": "action", "actions": actions},
		},
	}
}

// SendApprovalCard implements sdk.InteractiveChannel by delivering an interactive approval card.
func (c *Channel) SendApprovalCard(ctx context.Context, threadID string, card sdk.ApprovalCard) (string, error) {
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
	cardJSON, err := json.Marshal(BuildApprovalCard(card))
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
		valMap  map[string]any
		actorID string
		token   string
		chatID  string
	)
	if evMap, ok := envelope["event"].(map[string]any); ok {
		actionMap, _ := evMap["action"].(map[string]any)
		valMap = parseActionValueMap(actionMap["value"])
		operatorMap, _ := evMap["operator"].(map[string]any)
		actorID, _ = operatorMap["open_id"].(string)
		token, _ = evMap["token"].(string)
		ctxMap, _ := evMap["context"].(map[string]any)
		chatID, _ = ctxMap["open_chat_id"].(string)
	} else {
		valMap = parseActionValueMap(envelope["action_value"])
		actorID, _ = envelope["operator_id"].(string)
		token, _ = envelope["token"].(string)
		chatID, _ = envelope["open_chat_id"].(string)
		if chatID == "" {
			chatID, _ = envelope["chat_id"].(string)
		}
	}
	action, _ := valMap["action"].(string)
	approvalID, _ := valMap["approval_id"].(string)
	if strings.TrimSpace(approvalID) == "" {
		approvalID, _ = valMap["draft_id"].(string)
	}
	if strings.TrimSpace(approvalID) == "" {
		approvalID, _ = valMap["task_id"].(string)
	}
	if strings.TrimSpace(action) == "" || strings.TrimSpace(approvalID) == "" {
		return sdk.ActionEvent{}, false
	}

	selectedOpt, _ := valMap["selected_option"].(string)
	selectedOptIdx, _ := valMap["selected_option_index"].(string)
	var meta map[string]string
	if strings.TrimSpace(selectedOptIdx) != "" {
		meta = map[string]string{"selected_option_index": strings.TrimSpace(selectedOptIdx)}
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
