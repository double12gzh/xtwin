package sdk

import (
	"fmt"
	"strings"
)

// Channel-neutral approval-card rendering: one shared derivation of title
// defaults, field extraction, and button sets. Adapters keep only their
// transport-specific formatting.

// Approval card action verbs shared across kernel, CLI, web, and IM adapters.
const (
	ApprovalActionApprove            = "approve"
	ApprovalActionDefer              = "defer"
	ApprovalActionReject             = "reject"
	ApprovalActionSendDraftReply     = "send_draft_reply"
	ApprovalActionConvertDraftToTask = "convert_draft_to_task"
	ApprovalActionIgnoreDraft        = "ignore_draft"
)

// Approval card button styles and themes understood by channel adapters.
const (
	ApprovalCardStylePrimary = "primary"
	ApprovalCardStyleDefault = "default"
	ApprovalCardStyleDanger  = "danger"

	ApprovalCardThemeOrange = "orange"
	ApprovalCardThemeBlue   = "blue"
)

// ApprovalCardAction is one channel-neutral button on an approval card.
type ApprovalCardAction struct {
	ID       string            // action verb, e.g. approve / reject / send_draft_reply
	Label    string            // human-facing button label
	Style    string            // primary | default | danger
	Metadata map[string]string // extra contract keys (selected_option, ...)
}

// ApprovalCardView is the channel-neutral projection of an ApprovalCard.
type ApprovalCardView struct {
	Title        string
	Theme        string
	IsDraftReply bool
	IDLabel      string // "Approval ID" or "Draft ID"
	IDValue      string
	Subject      string
	AgentName    string
	Question     string
	Summary      string
	SourceURL    string
	OriginalText string
	ConfirmURL   string
	Options      []string
	Actions      []ApprovalCardAction
}

// BuildApprovalCardView derives the shared card title, fields, and action set
// from card. Callers that need a menu card handle Kind=="menu" themselves.
func BuildApprovalCardView(card ApprovalCard) ApprovalCardView {
	draft := strings.EqualFold(strings.TrimSpace(card.Kind), ApprovalKindDraftReply)
	view := ApprovalCardView{
		Subject:      card.Subject,
		AgentName:    strings.TrimSpace(card.AgentName),
		Summary:      strings.TrimSpace(card.Summary),
		IDValue:      strings.TrimSpace(card.ApprovalID),
		IsDraftReply: draft,
	}
	view.Title = strings.TrimSpace(card.Title)
	if draft {
		view.IDLabel = "Draft ID"
		if view.Title == "" {
			view.Title = fmt.Sprintf("Draft Reply Confirmation | %s", card.ApprovalID)
		}
		view.Theme = ApprovalCardThemeBlue
	} else {
		view.IDLabel = "Approval ID"
		if view.Title == "" {
			view.Title = fmt.Sprintf("Approval Required | %s", card.ApprovalID)
		}
		view.Theme = ApprovalCardThemeOrange
	}
	view.Question = strings.TrimSpace(card.Question)
	if card.Metadata != nil {
		if view.Question == "" {
			view.Question = strings.TrimSpace(card.Metadata["question"])
		}
		view.ConfirmURL = strings.TrimSpace(card.Metadata[MetaKeyConfirmURL])
		if draft {
			view.SourceURL = strings.TrimSpace(card.Metadata[MetaKeySourceURL])
			view.OriginalText = strings.TrimSpace(card.Metadata["original_text"])
		}
	}
	for _, raw := range card.Options {
		if opt := strings.TrimSpace(raw); opt != "" {
			view.Options = append(view.Options, opt)
		}
	}
	view.Actions = buildApprovalCardActions(view, draft)
	return view
}

func buildApprovalCardActions(view ApprovalCardView, draft bool) []ApprovalCardAction {
	if len(view.Options) > 0 {
		out := make([]ApprovalCardAction, 0, len(view.Options)+1)
		for i, opt := range view.Options {
			style := ApprovalCardStyleDefault
			if i == 0 {
				style = ApprovalCardStylePrimary
			}
			out = append(out, ApprovalCardAction{
				ID:       ApprovalActionApprove,
				Label:    opt,
				Style:    style,
				Metadata: map[string]string{MetaKeySelectedOption: opt},
			})
		}
		out = append(out, ApprovalCardAction{ID: ApprovalActionReject, Label: "Reject", Style: ApprovalCardStyleDanger})
		return out
	}
	if draft {
		out := make([]ApprovalCardAction, 0, 3)
		if view.Summary != "" {
			out = append(out, ApprovalCardAction{ID: ApprovalActionSendDraftReply, Label: "Send Reply", Style: ApprovalCardStylePrimary})
		}
		out = append(out,
			ApprovalCardAction{ID: ApprovalActionConvertDraftToTask, Label: "Convert to Task", Style: ApprovalCardStyleDefault},
			ApprovalCardAction{ID: ApprovalActionIgnoreDraft, Label: "Ignore", Style: ApprovalCardStyleDanger},
		)
		return out
	}
	return []ApprovalCardAction{
		{ID: ApprovalActionApprove, Label: "Approve", Style: ApprovalCardStylePrimary},
		{ID: ApprovalActionDefer, Label: "Defer", Style: ApprovalCardStyleDefault},
		{ID: ApprovalActionReject, Label: "Reject", Style: ApprovalCardStyleDanger},
	}
}
