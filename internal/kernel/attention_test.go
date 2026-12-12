package kernel

import (
	"testing"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestAttentionHelpers(t *testing.T) {
	if got := AttentionFromDispatch(sdk.DispatchResult{Executor: "echo"}); got != nil {
		t.Fatalf("expected nil Attention for empty dispatch result, got %#v", got)
	}
	attDisp := AttentionFromDispatch(sdk.DispatchResult{
		Executor: "pi",
		Attention: &sdk.Attention{
			Question: "  Confirm target branch? ",
			Options:  []string{" main ", ""},
		},
	})
	if attDisp == nil || attDisp.Question != "Confirm target branch?" || len(attDisp.Options) != 1 || attDisp.Options[0] != "main" {
		t.Fatalf("unexpected AttentionFromDispatch: %#v", attDisp)
	}

	apr := store.Approval{
		ID:          "APR-90",
		Kind:        store.ApprovalKindTaskDispatch,
		Status:      store.ApprovalUncertain,
		Subject:     "Restart worker pool",
		PayloadJSON: `{"question":"Confirm pool restart?","options":["Restart","Cancel"],"prompt":"worker-a unresponsive"}`,
	}
	attApr := AttentionFromApproval(apr, "http://127.0.0.1:8080/act/tok")
	if attApr == nil || attApr.Kind != sdk.AttentionKindBlocker || attApr.Urgency != "high" {
		t.Fatalf("expected high-urgency blocker attention for uncertain approval, got %#v", attApr)
	}
	if attApr.Question != "Confirm pool restart?" || len(attApr.Options) != 2 || attApr.ActionURL != "http://127.0.0.1:8080/act/tok" {
		t.Fatalf("unexpected AttentionFromApproval fields: %#v", attApr)
	}

	clue := store.AwaitingClue{
		ID:               "AC-1",
		QuestionSummary:  "Missing error trace",
		OriginalText:     "API failed with 500",
		MissingCluesJSON: `["request_id","stack_trace"]`,
	}
	attClue := AttentionFromAwaitingClue(clue)
	if attClue == nil || attClue.Kind != sdk.AttentionKindInput || len(attClue.Options) != 2 || attClue.RefID != "AC-1" {
		t.Fatalf("unexpected AttentionFromAwaitingClue: %#v", attClue)
	}
}
