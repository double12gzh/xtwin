package kernel

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestParseApprovalListFilter(t *testing.T) {
	cases := []struct {
		raw        string
		wantStatus string
		wantKind   string
		wantPage   int
		wantErr    bool
	}{
		{raw: "", wantStatus: store.ApprovalPending, wantKind: "", wantPage: 1},
		{raw: "2", wantStatus: store.ApprovalPending, wantKind: "", wantPage: 2},
		{raw: "p3 kb", wantStatus: store.ApprovalPending, wantKind: "kb", wantPage: 3},
		{raw: "kb 2", wantStatus: store.ApprovalPending, wantKind: "kb", wantPage: 2},
		{raw: "draft approved 4", wantStatus: store.ApprovalApproved, wantKind: store.ApprovalKindDraftReply, wantPage: 4},
		{raw: "all tool", wantStatus: "", wantKind: store.ApprovalKindToolApproval, wantPage: 1},
		{raw: "resolved kb_graduate", wantStatus: store.ApprovalResolvedByOwner, wantKind: store.ApprovalKindKBGraduate, wantPage: 1},
		{raw: "promote rejected", wantStatus: store.ApprovalRejected, wantKind: store.ApprovalKindKBPromote, wantPage: 1},
		{raw: "decision deferred", wantStatus: store.ApprovalDeferred, wantKind: store.ApprovalKindDecisionGate, wantPage: 1},
		{raw: "task expired", wantStatus: store.ApprovalExpired, wantKind: store.ApprovalKindTaskDispatch, wantPage: 1},
		{raw: "bogus", wantErr: true},
		{raw: "0", wantErr: true},
	}
	for _, tc := range cases {
		got, err := ParseApprovalListFilter(tc.raw)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("ParseApprovalListFilter(%q): expected error, got %+v", tc.raw, got)
			}
			continue
		}
		if err != nil {
			t.Fatalf("ParseApprovalListFilter(%q): unexpected error: %v", tc.raw, err)
		}
		if got.Status != tc.wantStatus || got.Kind != tc.wantKind || got.Page != tc.wantPage {
			t.Fatalf("ParseApprovalListFilter(%q): got %+v, want status=%q kind=%q page=%d", tc.raw, got, tc.wantStatus, tc.wantKind, tc.wantPage)
		}
	}
}

func newApprovalListTestEngine(t *testing.T, ch sdk.Channel) (*Engine, *store.Store) {
	t.Helper()
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetTeam,
		Workspace: config.WorkspaceConfig{
			Name:         "test-ws",
			TaskIDPrefix: "T",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
		},
		Identity: config.IdentityConfig{DisplayName: "TestTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner_1"}},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents: map[string]config.AgentConfig{
			"assistant": {RoutePrefix: "/ask"},
			"ops":       {RoutePrefix: "/ops"},
		},
		Executor: config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	host := &mockRadarHost{
		exec:     &staticEchoExec{},
		channels: []sdk.Channel{ch},
	}
	return NewEngine(cfg, st, host), st
}

func seedMixedApprovals(t *testing.T, eng *Engine, st *store.Store) (draftApr, taskApr, toolApr, approvedApr store.Approval, kbIDs []string) {
	t.Helper()
	ctx := context.Background()

	var err error
	draftApr, err = eng.RequestApproval(ctx, store.ApprovalKindDraftReply, "assistant", "Draft reply to group question", ApprovalPayload{
		SourceKind:      sdk.SourceKindIMGroup,
		SourceChatID:    "cid_grp_1",
		SourceMessageID: "msg_1",
		OriginalText:    "Can we deploy now?",
		DraftReply:      "Wait for nightly checks to pass.",
	}, "dingtalk", "dm:owner_1")
	if err != nil {
		t.Fatal(err)
	}

	taskApr, err = eng.RequestApproval(ctx, store.ApprovalKindTaskDispatch, "ops", "Restart canary pod", ApprovalPayload{
		TaskID: "T-42",
		Repo:   "org/service",
		Branch: "fix/canary",
		Prompt: "Restart the stuck canary pod safely.",
	}, "dingtalk", "dm:owner_1")
	if err != nil {
		t.Fatal(err)
	}

	toolApr, err = eng.RequestApproval(ctx, store.ApprovalKindToolApproval, "ops", "Delete temp cache", ApprovalPayload{
		Prompt: "Need approval to clean stale cache",
		Metadata: map[string]string{
			store.ApprovalMetaToolName:     "mcp__delete_cache",
			store.ApprovalMetaToolArgsJSON: `{"namespace":"staging"}`,
		},
	}, "dingtalk", "dm:owner_1")
	if err != nil {
		t.Fatal(err)
	}

	for i := 1; i <= 7; i++ {
		kbApr, kbErr := eng.RequestApproval(ctx, store.ApprovalKindKBGraduate, "default", fmt.Sprintf("Graduate runbook #%d", i), ApprovalPayload{
			Prompt: fmt.Sprintf("Promote note %d to L1 skill pack", i),
			Metadata: map[string]string{
				store.ApprovalMetaNoteRelPath: fmt.Sprintf("02-Runbooks/note-%d.md", i),
				store.ApprovalMetaPackSlug:    fmt.Sprintf("kb-skill-%d", i),
			},
		}, "dingtalk", "dm:owner_1")
		if kbErr != nil {
			t.Fatal(kbErr)
		}
		kbIDs = append(kbIDs, kbApr.ID)
	}

	promoteApr, err := eng.RequestApproval(ctx, store.ApprovalKindKBPromote, "default", "Promote draft note", ApprovalPayload{
		Metadata: map[string]string{
			store.ApprovalMetaDraftID:       "DRF-7",
			store.ApprovalMetaDraftRelPath:  "99-Inbox/draft-7.md",
			store.ApprovalMetaTargetRelPath: "02-Runbooks/runbook-7.md",
		},
	}, "dingtalk", "dm:owner_1")
	if err != nil {
		t.Fatal(err)
	}
	kbIDs = append(kbIDs, promoteApr.ID)

	approvedApr, err = eng.RequestApproval(ctx, store.ApprovalKindTaskDispatch, "ops", "Old completed deploy", ApprovalPayload{
		Prompt: "Already approved task",
	}, "dingtalk", "dm:owner_1")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.TransitionApproval(ctx, approvedApr.ID, store.ApprovalApproved, "owner_1"); err != nil {
		t.Fatal(err)
	}
	return draftApr, taskApr, toolApr, approvedApr, kbIDs
}

func TestDigestKindBreakdownAndPlainTextApprovalsAndShow(t *testing.T) {
	ctx := context.Background()
	plainCh := &mockRadarPlainChannel{name: "dingtalk"}
	eng, st := newApprovalListTestEngine(t, plainCh)
	draftApr, _, toolApr, approvedApr, kbIDs := seedMixedApprovals(t, eng, st)

	// Owner auth gate for /approvals and /show
	if _, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-apr-unauth",
		Channel: "dingtalk",
		ActorID: "stranger",
		Text:    "/approvals",
	}); !errors.Is(err, errcode.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for non-owner /approvals, got %v", err)
	}
	if _, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-show-unauth",
		Channel: "dingtalk",
		ActorID: "stranger",
		Text:    "/show " + draftApr.ID,
	}); !errors.Is(err, errcode.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for non-owner /show, got %v", err)
	}

	// /digest breaks down real kinds instead of lumping kb_* into other=
	digestRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-digest-1",
		Channel: "dingtalk",
		ActorID: "owner_1",
		Text:    "/digest",
	})
	if err != nil {
		t.Fatalf("/digest failed: %v", err)
	}
	for _, want := range []string{"draft_reply=1", "task_dispatch=1", "kb_graduate=7", "kb_promote=1", "tool_approval=1"} {
		if !strings.Contains(digestRes.Reply, want) {
			t.Fatalf("expected /digest header to contain %q, got:\n%s", want, digestRes.Reply)
		}
	}
	if strings.Contains(digestRes.Reply, "other=") {
		t.Fatalf("did not expect other= in /digest header, got:\n%s", digestRes.Reply)
	}

	// /digest kb filters strictly to KB approvals
	digestKB, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-digest-kb",
		Channel: "dingtalk",
		ActorID: "owner_1",
		Text:    "/digest kb",
	})
	if err != nil {
		t.Fatalf("/digest kb failed: %v", err)
	}
	if !strings.Contains(digestKB.Reply, "8 item(s)") || !strings.Contains(digestKB.Reply, "[filter=kb, total=11]") || strings.Contains(digestKB.Reply, draftApr.ID) {
		t.Fatalf("unexpected /digest kb output:\n%s", digestKB.Reply)
	}

	// /approvals plain-text pagination (11 pending -> 2 pages of 10)
	listP1, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-list-p1",
		Channel: "dingtalk",
		ActorID: "owner_1",
		Text:    "/list",
	})
	if err != nil {
		t.Fatalf("/list failed: %v", err)
	}
	if listP1.MenuCard != nil || !strings.Contains(listP1.Reply, "page 1/2") || !strings.Contains(listP1.Reply, "/approvals 2") {
		t.Fatalf("unexpected plain-text /list page 1:\n%s", listP1.Reply)
	}
	listP2, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-list-p2",
		Channel: "dingtalk",
		ActorID: "owner_1",
		Text:    "/approvals 2",
	})
	if err != nil {
		t.Fatalf("/approvals 2 failed: %v", err)
	}
	if !strings.Contains(listP2.Reply, "page 2/2") || !strings.Contains(listP2.Reply, "Prev page:") {
		t.Fatalf("unexpected plain-text /approvals page 2:\n%s", listP2.Reply)
	}

	// /apr approved shows approved record with status tag
	approvedRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-list-approved",
		Channel: "dingtalk",
		ActorID: "owner_1",
		Text:    "/apr approved",
	})
	if err != nil {
		t.Fatalf("/apr approved failed: %v", err)
	}
	if !strings.Contains(approvedRes.Reply, approvedApr.ID) || !strings.Contains(approvedRes.Reply, "[approved]") {
		t.Fatalf("unexpected /apr approved output:\n%s", approvedRes.Reply)
	}

	// /show explicit ID for draft, kb_graduate, tool_approval, and quoted message resolution
	showDraft, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-show-draft",
		Channel: "dingtalk",
		ActorID: "owner_1",
		Text:    "/show " + draftApr.ID,
	})
	if err != nil || !strings.Contains(showDraft.Reply, "Wait for nightly checks to pass.") || !strings.Contains(showDraft.Reply, "/reply "+draftApr.ID) {
		t.Fatalf("unexpected /show draft output: %q err=%v", showDraft.Reply, err)
	}

	showKB, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-show-kb",
		Channel: "dingtalk",
		ActorID: "owner_1",
		Text:    "/approval " + kbIDs[0],
	})
	if err != nil || !strings.Contains(showKB.Reply, "02-Runbooks/note-1.md") || !strings.Contains(showKB.Reply, "kb-skill-1") {
		t.Fatalf("unexpected /approval kb output: %q err=%v", showKB.Reply, err)
	}

	showTool, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-show-tool",
		Channel: "dingtalk",
		ActorID: "owner_1",
		Text:    "/show " + toolApr.ID,
	})
	if err != nil || !strings.Contains(showTool.Reply, "mcp__delete_cache") || !strings.Contains(showTool.Reply, `"namespace":"staging"`) {
		t.Fatalf("unexpected /show tool output: %q err=%v", showTool.Reply, err)
	}

	showQuoted, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-show-quoted",
		Channel: "dingtalk",
		ActorID: "owner_1",
		Text:    "/show",
		Metadata: map[string]string{
			sdk.MetaKeyQuotedText: "Please check " + toolApr.ID,
		},
	})
	if err != nil || !strings.Contains(showQuoted.Reply, toolApr.ID) {
		t.Fatalf("expected /show to resolve quoted APR-ID, got %q err=%v", showQuoted.Reply, err)
	}
}

func TestInteractiveApprovalsCardFilterInspectApproveAndShow(t *testing.T) {
	ctx := context.Background()
	ic := &mockRadarInteractiveChannel{name: "dingtalk"}
	eng, st := newApprovalListTestEngine(t, ic)
	_, taskApr, _, approvedApr, kbIDs := seedMixedApprovals(t, eng, st)

	// /approvals returns interactive MenuCard with filter buttons, page 1/3 (11 items / 5 per page)
	res, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-ic-apr",
		Channel:  "dingtalk",
		ActorID:  "owner_1",
		ThreadID: "dm:owner_1",
		Text:     "/approvals",
	})
	if err != nil || res.MenuCard == nil {
		t.Fatalf("expected interactive MenuCard for /approvals, got card=%+v err=%v", res.MenuCard, err)
	}
	if res.MenuCard.Page != 1 || res.MenuCard.TotalPages != 3 {
		t.Fatalf("expected page 1/3, got %d/%d", res.MenuCard.Page, res.MenuCard.TotalPages)
	}
	var kbFilterTok string
	for _, b := range res.MenuCard.Buttons {
		if b.Label == "KB (8)" {
			kbFilterTok = b.IntentID
		}
	}
	if kbFilterTok == "" {
		t.Fatalf("expected KB (8) filter button, got %+v", res.MenuCard.Buttons)
	}

	// Click KB (8) filter -> 8 items, 2 pages
	kbRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-ic-kb",
		Channel:  "dingtalk",
		ActorID:  "owner_1",
		ThreadID: "dm:owner_1",
		Metadata: map[string]string{sdk.MetaKeyMenuIntentID: kbFilterTok},
	})
	if err != nil || kbRes.MenuCard == nil || kbRes.MenuCard.TotalPages != 2 {
		t.Fatalf("expected KB filtered page 1/2, got card=%+v err=%v", kbRes.MenuCard, err)
	}
	if !strings.Contains(kbRes.MenuCard.Markdown, "**Filter**: `kb`") {
		t.Fatalf("expected Filter: kb in markdown, got:\n%s", kbRes.MenuCard.Markdown)
	}

	// Click inspect button for first KB item -> preview card shows KB metadata & back button to approvals list
	var inspectTok string
	for _, b := range kbRes.MenuCard.Buttons {
		if b.Label == "详情" && b.PrefixTag != "" {
			inspectTok = b.IntentID
			break
		}
	}
	if inspectTok == "" {
		t.Fatalf("expected inspect button on KB list card, got %+v", kbRes.MenuCard.Buttons)
	}
	prevRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-ic-prev",
		Channel:  "dingtalk",
		ActorID:  "owner_1",
		ThreadID: "dm:owner_1",
		Metadata: map[string]string{sdk.MetaKeyMenuIntentID: inspectTok},
	})
	if err != nil || prevRes.MenuCard == nil {
		t.Fatalf("expected preview MenuCard, got card=%+v err=%v", prevRes.MenuCard, err)
	}
	var confirmRejectTok, backListTok string
	for _, b := range prevRes.MenuCard.Buttons {
		if b.Label == "Confirm Reject" {
			confirmRejectTok = b.IntentID
		}
		if b.Label == "返回审批列表" {
			backListTok = b.IntentID
		}
	}
	if confirmRejectTok == "" || backListTok == "" {
		t.Fatalf("expected Confirm Reject and 返回审批列表 buttons, got %+v", prevRes.MenuCard.Buttons)
	}

	// Reject from preview returns user directly to the filtered KB approvals card with update banner
	afterReject, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-ic-reject",
		Channel:  "dingtalk",
		ActorID:  "owner_1",
		ThreadID: "dm:owner_1",
		Metadata: map[string]string{sdk.MetaKeyMenuIntentID: confirmRejectTok},
	})
	if err != nil || afterReject.MenuCard == nil {
		t.Fatalf("expected updated approvals MenuCard after reject, got card=%+v err=%v", afterReject.MenuCard, err)
	}
	if !strings.Contains(afterReject.MenuCard.Markdown, "**Filter**: `kb`") || !strings.Contains(afterReject.MenuCard.Markdown, "**Update**:") {
		t.Fatalf("expected filtered KB card with update banner after reject, got:\n%s", afterReject.MenuCard.Markdown)
	}
	if !strings.Contains(afterReject.MenuCard.Markdown, "**Matching**: 7/10") {
		t.Fatalf("expected KB count decremented to 7/10, got:\n%s", afterReject.MenuCard.Markdown)
	}

	// /show on interactive channel returns detail card; non-pending approval hides Approve/Reject buttons
	showApproved, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-ic-show-done",
		Channel:  "dingtalk",
		ActorID:  "owner_1",
		ThreadID: "dm:owner_1",
		Text:     "/show " + approvedApr.ID,
	})
	if err != nil || showApproved.MenuCard == nil {
		t.Fatalf("expected interactive MenuCard for /show approved, got card=%+v err=%v", showApproved.MenuCard, err)
	}
	for _, b := range showApproved.MenuCard.Buttons {
		if strings.HasPrefix(b.Label, "Confirm ") {
			t.Fatalf("did not expect Confirm action button on non-pending approval, got %+v", showApproved.MenuCard.Buttons)
		}
	}

	// /show on pending task_dispatch shows task metadata & Confirm Approve
	showTask, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-ic-show-task",
		Channel:  "dingtalk",
		ActorID:  "owner_1",
		ThreadID: "dm:owner_1",
		Text:     "/show " + taskApr.ID,
	})
	if err != nil || showTask.MenuCard == nil {
		t.Fatalf("expected interactive MenuCard for /show task, got card=%+v err=%v", showTask.MenuCard, err)
	}
	if !strings.Contains(showTask.MenuCard.Markdown, "T-42") || !strings.Contains(showTask.MenuCard.Markdown, "org/service") {
		t.Fatalf("expected task metadata in detail card, got:\n%s", showTask.MenuCard.Markdown)
	}
	if kbIDs[0] == "" {
		t.Fatal("expected seeded kbIDs")
	}

	// Verify route action constants in use
	if showTask.Route.Action != intake.ActionApprovalShow {
		t.Fatalf("expected ActionApprovalShow, got %+v", showTask.Route)
	}
}
