package kernel

import (
	"encoding/json"
	"strings"

	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// AttentionFromDispatch returns the normalized structured Attention prompt carried by res, if any.
func AttentionFromDispatch(res sdk.DispatchResult) *sdk.Attention {
	return res.Attention.Normalize()
}

// AttentionFromApproval derives a structured Attention prompt from a persisted Approval record.
func AttentionFromApproval(apr store.Approval, confirmURL string) *sdk.Attention {
	var payload ApprovalPayload
	if raw := strings.TrimSpace(apr.PayloadJSON); raw != "" {
		_ = json.Unmarshal([]byte(raw), &payload)
	}

	att := sdk.Attention{
		Kind:      sdk.AttentionKindApproval,
		Question:  strings.TrimSpace(payload.Question),
		Options:   append([]string(nil), payload.Options...),
		ActionURL: strings.TrimSpace(confirmURL),
		RefID:     strings.TrimSpace(apr.ID),
		Urgency:   "normal",
	}
	if strings.EqualFold(strings.TrimSpace(apr.Status), store.ApprovalUncertain) {
		att.Kind = sdk.AttentionKindBlocker
		att.Urgency = "high"
	}
	if payload.Metadata != nil {
		if rawAtt := strings.TrimSpace(payload.Metadata["attention_json"]); rawAtt != "" {
			var parsed sdk.Attention
			if json.Unmarshal([]byte(rawAtt), &parsed) == nil {
				if norm := parsed.Normalize(); norm != nil {
					if norm.Kind != "" {
						att.Kind = norm.Kind
					}
					if norm.Question != "" {
						att.Question = norm.Question
					}
					if norm.Detail != "" {
						att.Detail = norm.Detail
					}
					if len(norm.Options) > 0 {
						att.Options = norm.Options
					}
					if norm.Default != "" {
						att.Default = norm.Default
					}
					if norm.Urgency != "" {
						att.Urgency = norm.Urgency
					}
					if norm.ActionURL != "" && att.ActionURL == "" {
						att.ActionURL = norm.ActionURL
					}
				}
			}
		}
		if att.Question == "" {
			att.Question = strings.TrimSpace(payload.Metadata["question"])
		}
	}

	if att.Question == "" {
		if strings.EqualFold(strings.TrimSpace(apr.Kind), store.ApprovalKindDraftReply) {
			att.Question = guard.NonEmpty(strings.TrimSpace(apr.Subject), "Review and send proposed draft reply?")
		} else {
			att.Question = guard.NonEmpty(strings.TrimSpace(apr.Subject), "Approve pending action?")
		}
	}
	if att.Detail == "" {
		att.Detail = guard.TruncateRunes(guard.NonEmpty(payload.DraftReply, guard.NonEmpty(payload.Prompt, payload.OriginalText)), 320)
	}
	return att.Normalize()
}

// AttentionFromAwaitingClue projects a pending AwaitingClue into a structured Attention prompt.
func AttentionFromAwaitingClue(clue store.AwaitingClue) *sdk.Attention {
	var missing []string
	if raw := strings.TrimSpace(clue.MissingCluesJSON); raw != "" {
		_ = json.Unmarshal([]byte(raw), &missing)
	}
	att := sdk.Attention{
		Kind:     sdk.AttentionKindInput,
		Question: guard.NonEmpty(strings.TrimSpace(clue.QuestionSummary), strings.TrimSpace(clue.OriginalText)),
		Detail:   guard.TruncateRunes(strings.TrimSpace(clue.OriginalText), 240),
		Options:  missing,
		Urgency:  "normal",
		RefID:    strings.TrimSpace(clue.ID),
	}
	return att.Normalize()
}
