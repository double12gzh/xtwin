package sdk

import "testing"

func TestBuildApprovalCardViewDefaults(t *testing.T) {
	view := BuildApprovalCardView(ApprovalCard{ApprovalID: "APR-1", Subject: "Ship it"})
	if view.Title != "Approval Required | APR-1" || view.Theme != ApprovalCardThemeOrange {
		t.Fatalf("unexpected title/theme: %#v", view)
	}
	if view.IDLabel != "Approval ID" || view.IDValue != "APR-1" || view.IsDraftReply {
		t.Fatalf("unexpected identity fields: %#v", view)
	}
	if len(view.Actions) != 3 {
		t.Fatalf("expected approve/defer/reject, got %#v", view.Actions)
	}
	wantIDs := []string{ApprovalActionApprove, ApprovalActionDefer, ApprovalActionReject}
	wantStyles := []string{ApprovalCardStylePrimary, ApprovalCardStyleDefault, ApprovalCardStyleDanger}
	for i, act := range view.Actions {
		if act.ID != wantIDs[i] || act.Style != wantStyles[i] || act.Label == "" {
			t.Fatalf("unexpected action %d: %#v", i, act)
		}
	}
}

func TestBuildApprovalCardViewDraftExtractsFields(t *testing.T) {
	view := BuildApprovalCardView(ApprovalCard{
		ApprovalID: "APR-2",
		Kind:       ApprovalKindDraftReply,
		Subject:    "Reply to customer",
		Summary:    "Thanks, looking into it.",
		Metadata: map[string]string{
			MetaKeySourceURL:  "https://example.com/doc",
			MetaKeyConfirmURL: "https://example.com/act",
			"original_text":   "customer question",
		},
	})
	if view.Title != "Draft Reply Confirmation | APR-2" || view.Theme != ApprovalCardThemeBlue || view.IDLabel != "Draft ID" {
		t.Fatalf("unexpected draft header: %#v", view)
	}
	if !view.IsDraftReply || view.SourceURL == "" || view.OriginalText != "customer question" || view.ConfirmURL == "" {
		t.Fatalf("expected draft metadata fields, got %#v", view)
	}
	if len(view.Actions) != 3 || view.Actions[0].ID != ApprovalActionSendDraftReply || view.Actions[0].Style != ApprovalCardStylePrimary {
		t.Fatalf("expected send/convert/ignore actions, got %#v", view.Actions)
	}
	if view.Actions[1].ID != ApprovalActionConvertDraftToTask || view.Actions[2].ID != ApprovalActionIgnoreDraft {
		t.Fatalf("unexpected draft actions: %#v", view.Actions)
	}
}

func TestBuildApprovalCardViewOptionsOverrideDefaultActions(t *testing.T) {
	view := BuildApprovalCardView(ApprovalCard{
		ApprovalID: "APR-3",
		Options:    []string{" Ship ", "", "Hold"},
		Question:   "",
		Metadata:   map[string]string{"question": "Which path?"},
	})
	if len(view.Options) != 2 {
		t.Fatalf("expected blank options trimmed, got %#v", view.Options)
	}
	if view.Question != "Which path?" {
		t.Fatalf("expected question metadata fallback, got %q", view.Question)
	}
	if len(view.Actions) != 3 {
		t.Fatalf("expected 2 option buttons + reject, got %#v", view.Actions)
	}
	if view.Actions[0].Label != "Ship" || view.Actions[0].Style != ApprovalCardStylePrimary || view.Actions[0].Metadata[MetaKeySelectedOption] != "Ship" {
		t.Fatalf("unexpected first option action: %#v", view.Actions[0])
	}
	if view.Actions[1].Style != ApprovalCardStyleDefault {
		t.Fatalf("expected second option default style, got %#v", view.Actions[1])
	}
	if view.Actions[2].ID != ApprovalActionReject || view.Actions[2].Style != ApprovalCardStyleDanger {
		t.Fatalf("expected trailing reject, got %#v", view.Actions[2])
	}
}

func TestBuildApprovalCardViewStructuredAttention(t *testing.T) {
	view := BuildApprovalCardView(ApprovalCard{
		ApprovalID: "APR-4",
		Subject:    "Select target environment",
		Attention: &Attention{
			Kind:      AttentionKindConfirm,
			Question:  " Deploy to staging or canary? ",
			Detail:    "CI checks passed on main",
			Options:   []string{" staging ", "", "canary"},
			Default:   "staging",
			Urgency:   "high",
			ActionURL: "https://console.local/act/abc",
		},
	})
	if view.Question != "Deploy to staging or canary?" {
		t.Fatalf("expected question extracted from Attention, got %q", view.Question)
	}
	if view.ConfirmURL != "https://console.local/act/abc" {
		t.Fatalf("expected confirm URL extracted from Attention, got %q", view.ConfirmURL)
	}
	if len(view.Options) != 2 || view.Options[0] != "staging" || view.Options[1] != "canary" {
		t.Fatalf("expected normalized options from Attention, got %#v", view.Options)
	}
	if view.Attention == nil || view.Attention.RefID != "APR-4" || view.Attention.Default != "staging" || view.Attention.Urgency != "high" {
		t.Fatalf("unexpected view.Attention: %#v", view.Attention)
	}
}
