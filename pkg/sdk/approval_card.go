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
	ApprovalActionApproveSimilar     = "approve_similar"
	ApprovalActionDefer              = "defer"
	ApprovalActionReject             = "reject"
	ApprovalActionSendDraftReply     = "send_draft_reply"
	ApprovalActionAckClose           = "ack_close"
	ApprovalActionConvertDraftToTask = "convert_draft_to_task"
	ApprovalActionIgnoreDraft        = "ignore_draft"
	ApprovalActionDecisionCode       = "decision_code"
	ApprovalActionDecisionTriage     = "decision_triage"
	ApprovalActionDecisionDismiss    = "decision_dismiss"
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
	Title                string
	Theme                string
	IsDraftReply         bool
	HasReplyTarget       bool
	DeliveryTarget       string
	AllowSimilarEligible bool
	IDLabel              string // "Approval ID" or "Draft ID"
	IDValue              string
	Subject              string
	AgentName            string
	Question             string
	Summary              string
	SourceURL            string
	OriginalText         string
	ConfirmURL           string
	Options              []string
	Attention            *Attention
	Actions              []ApprovalCardAction
}

// BuildApprovalCardView derives the shared card title, fields, and action set
// from card. Callers that need a menu card handle Kind=="menu" themselves.
func BuildApprovalCardView(card ApprovalCard) ApprovalCardView {
	kind := strings.TrimSpace(card.Kind)
	draft := strings.EqualFold(kind, ApprovalKindDraftReply)
	decisionGate := strings.EqualFold(kind, ApprovalKindDecisionGate)
	view := ApprovalCardView{
		Subject:      card.Subject,
		AgentName:    strings.TrimSpace(card.AgentName),
		Summary:      strings.TrimSpace(card.Summary),
		IDValue:      strings.TrimSpace(card.ApprovalID),
		IsDraftReply: draft,
	}
	view.Title = strings.TrimSpace(card.Title)
	switch {
	case decisionGate:
		view.IDLabel = "Decision ID"
		if view.Title == "" {
			view.Title = fmt.Sprintf("Decision Gate | %s", card.ApprovalID)
		}
		view.Theme = ApprovalCardThemeOrange
	case draft:
		view.IDLabel = "Draft ID"
		if view.Title == "" {
			view.Title = fmt.Sprintf("Draft Reply Confirmation | %s", card.ApprovalID)
		}
		view.Theme = ApprovalCardThemeBlue
	default:
		view.IDLabel = "Approval ID"
		if view.Title == "" {
			view.Title = fmt.Sprintf("Approval Required | %s", card.ApprovalID)
		}
		view.Theme = ApprovalCardThemeOrange
	}
	att := card.Attention.Normalize()
	view.Question = strings.TrimSpace(card.Question)
	if card.Metadata != nil {
		if view.Question == "" {
			view.Question = strings.TrimSpace(card.Metadata["question"])
		}
		view.ConfirmURL = strings.TrimSpace(card.Metadata[MetaKeyConfirmURL])
		if draft || decisionGate {
			view.SourceURL = strings.TrimSpace(card.Metadata[MetaKeySourceURL])
			view.OriginalText = strings.TrimSpace(card.Metadata["original_text"])
		}
	}
	if view.Question == "" && att != nil {
		view.Question = att.Question
	}
	if view.ConfirmURL == "" && att != nil {
		view.ConfirmURL = att.ActionURL
	}
	rawOptions := card.Options
	if len(rawOptions) == 0 && att != nil {
		rawOptions = att.Options
	}
	for _, raw := range rawOptions {
		if opt := strings.TrimSpace(raw); opt != "" {
			view.Options = append(view.Options, opt)
		}
	}
	if att != nil || view.Question != "" || len(view.Options) > 0 {
		derived := Attention{
			Kind:      AttentionKindApproval,
			Question:  view.Question,
			Options:   append([]string(nil), view.Options...),
			ActionURL: view.ConfirmURL,
			RefID:     view.IDValue,
		}
		if att != nil {
			if att.Kind != "" {
				derived.Kind = att.Kind
			}
			if derived.Question == "" {
				derived.Question = att.Question
			}
			derived.Detail = att.Detail
			derived.Default = att.Default
			derived.Urgency = att.Urgency
			if derived.ActionURL == "" {
				derived.ActionURL = att.ActionURL
			}
			if att.RefID != "" {
				derived.RefID = att.RefID
			}
		}
		view.Attention = derived.Normalize()
	}
	view.AllowSimilarEligible = resolveCardAllowSimilarEligible(card, view.Options)
	if draft {
		view.HasReplyTarget, view.DeliveryTarget = resolveDraftCardReplyTarget(card, view.SourceURL)
	}
	hasDecisionDraft := view.Summary != "" && (card.Metadata == nil || !strings.EqualFold(strings.TrimSpace(card.Metadata["has_draft_reply"]), "false"))
	view.Actions = buildApprovalCardActions(view, draft, decisionGate, hasDecisionDraft)
	return view
}

func resolveDraftCardReplyTarget(card ApprovalCard, sourceURL string) (bool, string) {
	hasTarget := true
	if card.Metadata != nil {
		rawFlag := strings.TrimSpace(card.Metadata[MetaKeyHasExternalReplyTarget])
		if strings.EqualFold(rawFlag, "false") {
			hasTarget = false
		} else if rawFlag == "" &&
			strings.EqualFold(strings.TrimSpace(card.Metadata[MetaKeySourceKind]), SourceKindTrackerReport) &&
			strings.TrimSpace(card.Metadata[MetaKeySourceChatID]) == "" &&
			strings.TrimSpace(card.Metadata[MetaKeyDeliveryTarget]) == "" {
			hasTarget = false
		}
	}
	if !hasTarget {
		return false, ""
	}
	if card.Metadata == nil {
		return true, ""
	}
	if explicit := strings.TrimSpace(card.Metadata[MetaKeyDeliveryTarget]); explicit != "" {
		return true, explicit
	}
	srcKind := strings.TrimSpace(card.Metadata[MetaKeySourceKind])
	fileToken := strings.TrimSpace(card.Metadata["file_token"])
	commentID := strings.TrimSpace(card.Metadata["comment_id"])
	if strings.EqualFold(srcKind, SourceKindDocComment) ||
		strings.EqualFold(srcKind, SourceKindCommentMention) ||
		(fileToken != "" && commentID != "") {
		if sourceURL != "" {
			return true, fmt.Sprintf("文档评论 (%s)", sourceURL)
		}
		if fileToken != "" {
			return true, fmt.Sprintf("文档评论 (%s)", fileToken)
		}
		return true, "文档评论"
	}
	if sourceChatID := strings.TrimSpace(card.Metadata[MetaKeySourceChatID]); sourceChatID != "" {
		srcCh := strings.TrimSpace(card.Metadata["source_channel"])
		if srcCh != "" && !strings.EqualFold(srcCh, "multica") {
			return true, srcCh + " / " + sourceChatID
		}
		return true, sourceChatID
	}
	return true, ""
}

func resolveCardAllowSimilarEligible(card ApprovalCard, options []string) bool {
	if card.Metadata != nil && strings.EqualFold(strings.TrimSpace(card.Metadata[MetaKeyAllowSimilarEligible]), "false") {
		return false
	}
	requested := card.AllowSimilarEligible
	if !requested && card.Metadata != nil {
		if strings.EqualFold(strings.TrimSpace(card.Metadata[MetaKeyAllowSimilarEligible]), "true") {
			requested = true
		} else if _, ok := NormalizeAllowRuleRisk(card.Metadata[MetaKeyRiskLevel]); ok {
			requested = true
		}
	}
	if !requested {
		return false
	}
	var toolName, riskLevel string
	if card.Metadata != nil {
		toolName = strings.TrimSpace(card.Metadata[MetaKeyToolName])
		riskLevel = strings.TrimSpace(card.Metadata[MetaKeyRiskLevel])
	}
	elig := EvaluateApprovalAllowSimilar(ApprovalAllowCandidate{
		Kind:      card.Kind,
		AgentName: card.AgentName,
		Subject:   card.Subject,
		Prompt:    card.Summary,
		ToolName:  toolName,
		RiskLevel: riskLevel,
		Options:   options,
		Metadata:  card.Metadata,
	})
	return elig.Eligible
}

func buildApprovalCardActions(view ApprovalCardView, draft, decisionGate, hasDecisionDraft bool) []ApprovalCardAction {
	if decisionGate {
		out := make([]ApprovalCardAction, 0, 4)
		out = append(out,
			ApprovalCardAction{ID: ApprovalActionDecisionCode, Label: "转交开发修复", Style: ApprovalCardStylePrimary},
			ApprovalCardAction{ID: ApprovalActionDecisionTriage, Label: "按当前角色排障", Style: ApprovalCardStyleDefault},
		)
		if hasDecisionDraft {
			out = append(out, ApprovalCardAction{ID: ApprovalActionSendDraftReply, Label: "发送草稿回复", Style: ApprovalCardStyleDefault})
		}
		out = append(out, ApprovalCardAction{ID: ApprovalActionDecisionDismiss, Label: "忽略/我来处理", Style: ApprovalCardStyleDanger})
		return out
	}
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
		if !view.HasReplyTarget {
			out = append(out, ApprovalCardAction{ID: ApprovalActionAckClose, Label: ApprovalOptionAckClose, Style: ApprovalCardStylePrimary})
		} else if view.Summary != "" {
			out = append(out, ApprovalCardAction{ID: ApprovalActionSendDraftReply, Label: "Send Reply", Style: ApprovalCardStylePrimary})
		}
		out = append(out,
			ApprovalCardAction{ID: ApprovalActionConvertDraftToTask, Label: "Convert to Task", Style: ApprovalCardStyleDefault},
			ApprovalCardAction{ID: ApprovalActionIgnoreDraft, Label: "Ignore", Style: ApprovalCardStyleDanger},
		)
		return out
	}
	out := make([]ApprovalCardAction, 0, 4)
	out = append(out, ApprovalCardAction{ID: ApprovalActionApprove, Label: "Approve", Style: ApprovalCardStylePrimary})
	if view.AllowSimilarEligible {
		out = append(out, ApprovalCardAction{ID: ApprovalActionApproveSimilar, Label: "Approve & Allow Similar", Style: ApprovalCardStyleDefault})
	}
	out = append(out,
		ApprovalCardAction{ID: ApprovalActionDefer, Label: "Defer", Style: ApprovalCardStyleDefault},
		ApprovalCardAction{ID: ApprovalActionReject, Label: "Reject", Style: ApprovalCardStyleDanger},
	)
	return out
}
