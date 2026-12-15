package kernel

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func newFlowControlTestEngine(t *testing.T) (*Engine, store.Repository, *config.Config) {
	t.Helper()
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Version:       "1",
		Preset:        config.PresetTeam,
		WorkspaceRoot: ws,
		Workspace: config.WorkspaceConfig{
			Name:         "flow-ctrl-test",
			TaskIDPrefix: "FC",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate: config.GateConfig{
			Mode:            config.GateAutoLowRisk,
			OwnerIDs:        []string{"ou_owner"},
			OwnerDMThreadID: "ou_owner",
			MaxHandoffHops:  2,
			AllowedOpsEnvs:  []string{"dev", "staging"},
		},
		OpsPolicy: config.OpsPolicyConfig{
			Enabled:         true,
			ProdEnvKeywords: []string{"prod", "production"},
		},
		Repos: map[string]config.RepoConfig{
			"api": {Repo: "org/api", DefaultBranch: "main"},
			"web": {Repo: "org/web", DefaultBranch: "main"},
		},
		Roles: config.RolesConfig{Default: "triage"},
		Agents: map[string]config.AgentConfig{
			"triage": {
				RoutePrefix:          "/triage",
				DecisionCodeTarget:   "coder",
				DecisionTriageTarget: "triage",
			},
			"coder": {
				RoutePrefix:      "/coder",
				IsolateWorktree:  true,
				CodeFixAllowlist: []string{"ou_owner"},
			},
			"ops": {
				RoutePrefix: "/ops",
			},
		},
		Executor: config.ExecutorConfig{Type: "echo"},
	}

	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	capExec := &capturePromptExecutor{}
	mockCh := &mockRadarInteractiveChannel{name: "feishu"}
	eng := NewEngine(cfg, st, &mockRadarHost{exec: capExec, channels: []sdk.Channel{mockCh}})
	return eng, st, cfg
}

func TestOwnerDMWorkflowCommands(t *testing.T) {
	ctx := context.Background()
	eng, st, cfg := newFlowControlTestEngine(t)

	// 1. Reject non-owner and group-chat execution for all workflow commands.
	for _, cmd := range []string{
		"/fix FC-001",
		"/handoff FC-001 coder",
		"/deploy api staging main",
		"/rollback api staging v1.0.0",
		"/flow status",
	} {
		// Group chat even by owner is rejected!
		if _, err := eng.HandleEvent(ctx, sdk.Event{
			Channel:  "feishu",
			ActorID:  "ou_owner",
			ThreadID: "oc_group_1",
			Kind:     "message",
			Text:     cmd,
			Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
		}); !errors.Is(err, errcode.ErrUnauthorized) {
			t.Fatalf("expected ErrUnauthorized for owner group command %q, got %v", cmd, err)
		}
		// Non-owner in DM is rejected!
		if _, err := eng.HandleEvent(ctx, sdk.Event{
			Channel:  "feishu",
			ActorID:  "ou_stranger",
			ThreadID: "dm:ou_stranger",
			Kind:     "message",
			Text:     cmd,
			Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeDirect},
		}); !errors.Is(err, errcode.ErrUnauthorized) {
			t.Fatalf("expected ErrUnauthorized for non-owner DM command %q, got %v", cmd, err)
		}
	}

	// Create a local task for /fix, /handoff, /flow lifecycle tests.
	task, err := st.CreateTask(ctx, "Order 502 on coupon checkout", "triage", store.TaskStatusOpen, "feishu", "EXT-42", "req-fc-1")
	if err != nil {
		t.Fatal(err)
	}

	// 2. /fix rejects unknown --repos and succeeds on valid --repos, handing off to coder.
	if _, badRepoErr := eng.HandleEvent(ctx, sdk.Event{
		Channel:  "feishu",
		ActorID:  "ou_owner",
		ThreadID: "dm:ou_owner",
		Kind:     "message",
		Text:     "/fix EXT-42 --repos unknown-repo",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeDirect},
	}); !errors.Is(badRepoErr, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for unknown repo, got %v", badRepoErr)
	}

	fixRes, err := eng.HandleEvent(ctx, sdk.Event{
		Channel:  "feishu",
		ActorID:  "ou_owner",
		ThreadID: "dm:ou_owner",
		Kind:     "message",
		Text:     "/fix EXT-42 --repos api,web fix null coupon check",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeDirect},
	})
	if err != nil || fixRes.Status != "control" || !strings.Contains(fixRes.Reply, "coder") {
		t.Fatalf("expected /fix handoff to coder, got res=%+v err=%v", fixRes, err)
	}

	// 3. /handoff resolves agent and enforces MaxHandoffHops=2 (1 hop already taken by /fix).
	hoRes, err := eng.HandleEvent(ctx, sdk.Event{
		Channel:  "feishu",
		ActorID:  "ou_owner",
		ThreadID: "dm:ou_owner",
		Kind:     "message",
		Text:     "/handoff " + task.ID + " ops --repos api deploy check",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeDirect},
	})
	if err != nil || hoRes.Status != "control" || !strings.Contains(hoRes.Reply, "hops=2/2") {
		t.Fatalf("expected /handoff hop 2/2 to succeed, got res=%+v err=%v", hoRes, err)
	}
	if _, hopErr := eng.HandleEvent(ctx, sdk.Event{
		Channel:  "feishu",
		ActorID:  "ou_owner",
		ThreadID: "dm:ou_owner",
		Kind:     "message",
		Text:     "/handoff " + task.ID + " triage exceed hop limit",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeDirect},
	}); hopErr == nil {
		t.Fatal("expected /handoff exceeding max_handoff_hops=2 to fail")
	}

	// 4. /deploy & /rollback block production physically and reject non-allowlisted envs.
	if _, prodErr := eng.HandleEvent(ctx, sdk.Event{
		Channel:  "feishu",
		ActorID:  "ou_owner",
		ThreadID: "dm:ou_owner",
		Kind:     "message",
		Text:     "/deploy api prod main",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeDirect},
	}); !errors.Is(prodErr, errcode.ErrGateBlocked) {
		t.Fatalf("expected ErrGateBlocked on /deploy prod, got %v", prodErr)
	}
	if _, rbProdErr := eng.HandleEvent(ctx, sdk.Event{
		Channel:  "feishu",
		ActorID:  "ou_owner",
		ThreadID: "dm:ou_owner",
		Kind:     "message",
		Text:     "/rollback api production v1.0.0",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeDirect},
	}); !errors.Is(rbProdErr, errcode.ErrGateBlocked) {
		t.Fatalf("expected ErrGateBlocked on /rollback production, got %v", rbProdErr)
	}
	if _, qaErr := eng.HandleEvent(ctx, sdk.Event{
		Channel:  "feishu",
		ActorID:  "ou_owner",
		ThreadID: "dm:ou_owner",
		Kind:     "message",
		Text:     "/deploy api qa main",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeDirect},
	}); !errors.Is(qaErr, errcode.ErrGateBlocked) {
		t.Fatalf("expected ErrGateBlocked on /deploy qa (not in allowed_ops_envs), got %v", qaErr)
	}

	// Allowed env staging queues approval card with fingerprint and returns approval ID.
	depRes, err := eng.HandleEvent(ctx, sdk.Event{
		Channel:  "feishu",
		ActorID:  "ou_owner",
		ThreadID: "dm:ou_owner",
		Kind:     "message",
		Text:     "/deploy api staging main",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeDirect},
	})
	if err != nil || !strings.Contains(depRes.Reply, "deploy confirmation queued:") {
		t.Fatalf("expected staging deploy confirmation queued, got res=%+v err=%v", depRes, err)
	}
	rbRes, err := eng.HandleEvent(ctx, sdk.Event{
		Channel:  "feishu",
		ActorID:  "ou_owner",
		ThreadID: "dm:ou_owner",
		Kind:     "message",
		Text:     "/rollback api dev v1.2.3",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeDirect},
	})
	if err != nil || !strings.Contains(rbRes.Reply, "rollback confirmation queued:") {
		t.Fatalf("expected dev rollback confirmation queued, got res=%+v err=%v", rbRes, err)
	}

	// 5. /flow status, advance, snooze, cancel, worktree-gc.
	stRes, err := eng.HandleEvent(ctx, sdk.Event{
		Channel:  "feishu",
		ActorID:  "ou_owner",
		ThreadID: "dm:ou_owner",
		Kind:     "message",
		Text:     "/flow status " + task.ID,
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeDirect},
	})
	if err != nil || !strings.Contains(stRes.Reply, task.ID) {
		t.Fatalf("expected /flow status to include task ID, got res=%+v err=%v", stRes, err)
	}
	advRes, err := eng.HandleEvent(ctx, sdk.Event{
		Channel:  "feishu",
		ActorID:  "ou_owner",
		ThreadID: "dm:ou_owner",
		Kind:     "message",
		Text:     "/flow advance " + task.ID + " pr_open",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeDirect},
	})
	if err != nil || !strings.Contains(advRes.Reply, store.TaskStatusPROpen) {
		t.Fatalf("expected /flow advance pr_open, got res=%+v err=%v", advRes, err)
	}
	snzRes, err := eng.HandleEvent(ctx, sdk.Event{
		Channel:  "feishu",
		ActorID:  "ou_owner",
		ThreadID: "dm:ou_owner",
		Kind:     "message",
		Text:     "/flow snooze " + task.ID + " 45m",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeDirect},
	})
	if err != nil || !strings.Contains(snzRes.Reply, "snoozed task "+task.ID) {
		t.Fatalf("expected /flow snooze confirmation, got res=%+v err=%v", snzRes, err)
	}
	if _, subErr := st.UpsertThreadSubscription(ctx, store.ThreadSubscription{
		Channel:   "feishu",
		ThreadID:  "oc_flow_cancel_1",
		TaskID:    task.ID,
		AgentName: "coder",
		Role:      store.ThreadSubscriptionRoleOwner,
	}); subErr != nil {
		t.Fatal(subErr)
	}
	pendingApr, err := eng.RequestApproval(ctx, store.ApprovalKindDraftReply, "coder", "Pending reply before cancel", ApprovalPayload{
		TaskID:     task.ID,
		DraftReply: "draft",
	}, "feishu", "dm:ou_owner")
	if err != nil {
		t.Fatal(err)
	}

	canRes, err := eng.HandleEvent(ctx, sdk.Event{
		Channel:  "feishu",
		ActorID:  "ou_owner",
		ThreadID: "dm:ou_owner",
		Kind:     "message",
		Text:     "/flow cancel " + task.ID,
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeDirect},
	})
	if err != nil || !strings.Contains(canRes.Reply, store.TaskStatusCancelled) {
		t.Fatalf("expected /flow cancel to cancel task, got res=%+v err=%v", canRes, err)
	}
	if gotSubs, subErr := st.ListThreadSubscriptionsByTask(ctx, task.ID); subErr != nil || len(gotSubs) != 0 {
		t.Fatalf("expected active thread subscriptions detached on cancel, got subs=%+v err=%v", gotSubs, subErr)
	}
	if gotApr, aprErr := st.GetApproval(ctx, pendingApr.ID); aprErr != nil || gotApr.Status != store.ApprovalExpired {
		t.Fatalf("expected linked pending approval expired on cancel, got apr=%+v err=%v", gotApr, aprErr)
	}

	// worktree-gc prunes stale worktree dirs while preserving active ones.
	staleWT := filepath.Join(cfg.WorkspaceRoot, ".worktrees", "stale-wt")
	activeWT := filepath.Join(cfg.WorkspaceRoot, ".worktrees", "active-wt")
	if err := os.MkdirAll(staleWT, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(activeWT, 0o750); err != nil {
		t.Fatal(err)
	}
	activeTask, err := st.CreateTask(ctx, "Active WT Task", "coder", store.TaskStatusInProgress, "feishu", "", "req-fc-active")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateTask(ctx, activeTask.ID, store.TaskPatch{Worktree: activeWT}); err != nil {
		t.Fatal(err)
	}
	gcRes, err := eng.HandleEvent(ctx, sdk.Event{
		Channel:  "feishu",
		ActorID:  "ou_owner",
		ThreadID: "dm:ou_owner",
		Kind:     "message",
		Text:     "/flow worktree-gc",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeDirect},
	})
	if err != nil || !strings.Contains(gcRes.Reply, "pruned=1") {
		t.Fatalf("expected /flow worktree-gc pruned=1, got res=%+v err=%v", gcRes, err)
	}
	if _, statErr := os.Stat(staleWT); !os.IsNotExist(statErr) {
		t.Fatalf("expected stale worktree to be removed, statErr=%v", statErr)
	}
	if _, statErr := os.Stat(activeWT); statErr != nil {
		t.Fatalf("expected active worktree to be preserved, statErr=%v", statErr)
	}
}
