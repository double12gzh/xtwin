package multica

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/scheduler"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	testTriageUUID = "11111111-1111-1111-1111-111111111111"
	testCoderUUID  = "22222222-2222-2222-2222-222222222222"
	testOpsUUID    = "33333333-3333-3333-3333-333333333333"
)

func testAgentListJSON() string {
	return `{
		"agents": [
			{
				"id": "` + testTriageUUID + `",
				"name": "Triage Bot",
				"role_key": "triage",
				"previous_names": ["legacy-triage", "worker"]
			},
			{
				"id": "` + testCoderUUID + `",
				"name": "Coder Bot",
				"role_key": "coder-bot",
				"previous_names": ["dev-leader"]
			},
			{
				"id": "` + testOpsUUID + `",
				"name": "Archived Ops",
				"role_key": "ops",
				"archived_at": "2026-01-01T00:00:00Z"
			}
		]
	}`
}

const (
	testProjAlphaUUID   = "aaaa1111-2222-3333-4444-555566667777"
	testProjBetaUUID    = "bbbb1111-2222-3333-4444-555566667777"
	testProjDefaultUUID = "cccc1111-2222-3333-4444-555566667777"
)

func testProjectListJSON() string {
	return `{
		"projects": [
			{"id":"` + testProjAlphaUUID + `","name":"5. Alpha Project","slug":"proj-alpha"},
			{"id":"` + testProjBetaUUID + `","name":"6. Beta Project","slug":"proj-beta"},
			{"id":"` + testProjDefaultUUID + `","name":"Default Project","slug":"proj-default"}
		]
	}`
}

func TestMulticaExecuteMultiProjectAndDirectoryTTLCache(t *testing.T) {
	var (
		mu               sync.Mutex
		calls            [][]string
		agentListCalls   int
		projectListCalls int
		descFilePath     string
		descContent      string
	)

	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	ex := New(config.MulticaExecutorConfig{
		CLIBin:        "multica",
		Profile:       "desktop-api.multica.ai",
		WorkspaceID:   "ws-123",
		WorkspaceSlug: "acme",
		ProjectID:     "proj-default",
	})
	ex.SetDirectoryTTL(5 * time.Minute)
	ex.ensureDirectory().nowFn = func() time.Time { return now }
	ex.ensureProjectDirectory().nowFn = func() time.Time { return now }

	ex.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		mu.Lock()
		calls = append(calls, append([]string(nil), args...))
		mu.Unlock()
		if len(args) >= 2 && args[0] == "agent" && args[1] == "list" {
			mu.Lock()
			agentListCalls++
			mu.Unlock()
			return testAgentListJSON(), "", nil
		}
		if len(args) >= 2 && args[0] == "project" && args[1] == "list" {
			mu.Lock()
			projectListCalls++
			mu.Unlock()
			return testProjectListJSON(), "", nil
		}
		if len(args) >= 2 && args[0] == "issue" && args[1] == "create" {
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "--description-file" {
					descFilePath = args[i+1]
					if b, err := os.ReadFile(descFilePath); err == nil {
						descContent = string(b)
					}
				}
			}
			return `{"id":"uuid-1","identifier":"ACME-9"}`, "", nil
		}
		return `{}`, "", nil
	}

	// 1. Dispatch using previous_name ("worker") + display-name orchestrator_target_project ("5. Alpha Project").
	res1, err := ex.Execute(context.Background(), sdk.DispatchRequest{
		AgentName:        "worker",
		UntrustedContent: "Investigate timeout in /api/feed when limit=-5",
		RenderedPrompt:   "## Untrusted Input\nhello",
		Metadata: map[string]string{
			sdk.MetaKeyOrchestratorTargetPrefix + "project": "5. Alpha Project",
		},
	})
	if err != nil {
		t.Fatalf("Execute 1 failed: %v", err)
	}
	if !res1.AsyncPending || res1.ExternalID != "ACME-9" || res1.Metadata["issue_url"] != "https://multica.ai/acme/issues/uuid-1" {
		t.Fatalf("unexpected multica result: %#v", res1)
	}
	if res1.Metadata["project_id"] != testProjAlphaUUID || res1.Metadata["assignee_id"] != testTriageUUID {
		t.Fatalf("expected project_id=%s and assignee_id=%s, got %#v", testProjAlphaUUID, testTriageUUID, res1.Metadata)
	}
	if descContent != "## Untrusted Input\nhello" {
		t.Fatalf("expected temp description file to contain rendered prompt, got %q", descContent)
	}
	if _, statErr := os.Stat(descFilePath); !os.IsNotExist(statErr) {
		t.Fatalf("expected temp description file %q to be cleaned up, statErr=%v", descFilePath, statErr)
	}
	createJoined := strings.Join(calls[2], " ")
	for _, want := range []string{
		"--workspace-id ws-123",
		"--assignee-id " + testTriageUUID,
		"--project " + testProjAlphaUUID,
		"--allow-external-file",
	} {
		if !strings.Contains(createJoined, want) {
			t.Fatalf("expected %q in CLI args %q", want, createJoined)
		}
	}

	// 2. Dispatch another agent by role_key ("coder-bot") within TTL -> must hit cache (still 1 agent list + 1 project list call)
	// and route project_id from JSON orchestrator_target.
	res2, err := ex.Execute(context.Background(), sdk.DispatchRequest{
		AgentName:      "coder-bot",
		RenderedPrompt: "## Untrusted Input\nsecond",
		Metadata: map[string]string{
			sdk.MetaKeyOrchestratorTarget: `{"project_id":"proj-beta","handoff_target":"reviewer"}`,
		},
	})
	if err != nil {
		t.Fatalf("Execute 2 failed: %v", err)
	}
	if agentListCalls != 1 || projectListCalls != 1 {
		t.Fatalf("expected TTL cache hit to avoid second list calls, got agent=%d project=%d", agentListCalls, projectListCalls)
	}
	if res2.Metadata["project_id"] != testProjBetaUUID || res2.Metadata["assignee_id"] != testCoderUUID || res2.Metadata["handoff_target"] != "reviewer" {
		t.Fatalf("unexpected second dispatch metadata: %#v", res2.Metadata)
	}

	// 3. Advance clock past TTL -> refreshes directory and falls back to cfg.ProjectID when no orchestrator_target project is set.
	now = now.Add(6 * time.Minute)
	var acquires, releases int
	limCtx := sdk.WithSubprocessLimiter(context.Background(), func(_ context.Context, _ bool) (func(), error) {
		acquires++
		return func() { releases++ }, nil
	})
	res3, err := ex.Execute(limCtx, sdk.DispatchRequest{
		AgentName:      "Triage Bot",
		RenderedPrompt: "body",
	})
	if err != nil {
		t.Fatalf("Execute 3 failed: %v", err)
	}
	if agentListCalls != 2 || projectListCalls != 2 {
		t.Fatalf("expected expired TTL to refresh agent and project lists, got agent=%d project=%d", agentListCalls, projectListCalls)
	}
	if res3.Metadata["project_id"] != testProjDefaultUUID {
		t.Fatalf("expected fallback project_id=%s, got %#v", testProjDefaultUUID, res3.Metadata)
	}
	if acquires != 3 || releases != 3 {
		t.Fatalf("expected 3 subprocess acquire/release (agent list + project list + issue create), got acquires=%d releases=%d", acquires, releases)
	}

	// Verify word-aware truncation still works.
	tr := TruncateTitle("check /api/feed when limit=-5 or limit=999", 24)
	if strings.Contains(tr, "lim…") {
		t.Fatalf("expected word-aware truncation without splitting 'limit', got %q", tr)
	}
}

func TestMissingAgentUUIDPreWriteRejectedInOutbox(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "MC", config.GateAuto, "multica")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	var remoteWrites int
	ex := New(config.MulticaExecutorConfig{
		CLIBin:      "multica",
		WorkspaceID: "ws-1",
		ProjectID:   "proj-1",
	})
	ex.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		if len(args) >= 2 && args[0] == "agent" && args[1] == "list" {
			return testAgentListJSON(), "", nil
		}
		remoteWrites++
		return `{"id":"should-never-happen"}`, "", nil
	}

	// Archived agent ("ops") or completely missing agent must both fail pre-write with 0 remote writes.
	outbox := execrt.NewEffectRunner(st)
	_, execErr := outbox.RunWithOptions(ctx, "approval.task_dispatch", "mc:missing-1", map[string]string{"agent": "ghost-agent"}, execrt.EffectRunOptions{
		MaxAttempts:       3,
		AllowRetryDropped: true,
	}, func(runCtx context.Context) (string, error) {
		_, err := ex.Execute(runCtx, sdk.DispatchRequest{
			AgentName:      "ghost-agent",
			RenderedPrompt: "## Untrusted Input\nhi",
		})
		return "", err
	})
	if !IsPreWriteRejection(execErr) || !errors.Is(execErr, errcode.ErrEffectRejected) {
		t.Fatalf("expected deterministic pre-write ErrEffectRejected, got %v", execErr)
	}
	if errors.Is(execErr, errcode.ErrEffectUncertain) {
		t.Fatalf("missing agent must NEVER return ErrEffectUncertain, got %v", execErr)
	}
	if remoteWrites != 0 {
		t.Fatalf("expected 0 remote writes on pre-write rejection, got %d", remoteWrites)
	}

	effs, err := st.ListEffects(ctx, store.EffectFilterAll, 10)
	if err != nil || len(effs) != 1 {
		t.Fatalf("expected 1 outbox effect, got %#v err=%v", effs, err)
	}
	if effs[0].Status != store.EffectStatusDropped {
		t.Fatalf("expected outbox effect status=dropped, got %q", effs[0].Status)
	}

	// Archived agent must also be rejected pre-write.
	_, archErr := ex.Execute(ctx, sdk.DispatchRequest{
		AgentName:      "ops",
		RenderedPrompt: "body",
	})
	if !IsPreWriteRejection(archErr) || remoteWrites != 0 {
		t.Fatalf("expected archived agent rejected with 0 remote writes, err=%v writes=%d", archErr, remoteWrites)
	}
}

func TestMulticaAppendFollowupAndHandoffTask(t *testing.T) {
	ctx := context.Background()
	var (
		recordedArgs   [][]string
		commentBodies  []string
		handoffAttempt int
	)

	ex := New(config.MulticaExecutorConfig{
		CLIBin:      "multica",
		WorkspaceID: "ws-1",
		Profile:     "prof-1",
	})
	ex.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		recordedArgs = append(recordedArgs, append([]string(nil), args...))
		if len(args) >= 2 && args[0] == "agent" && args[1] == "list" {
			return testAgentListJSON(), "", nil
		}
		if len(args) >= 3 && args[0] == "issue" && args[1] == "comment" && args[2] == "add" {
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "--content-file" {
					b, err := os.ReadFile(args[i+1])
					if err != nil {
						return "", "", err
					}
					commentBodies = append(commentBodies, string(b))
				}
			}
		}
		if len(args) >= 2 && args[0] == "issue" && args[1] != "comment" {
			handoffAttempt++
		}
		return `{"ok":true}`, "", nil
	}

	// 1. AppendFollowup with Wake=true.
	fRes, err := ex.AppendFollowup(ctx, sdk.FollowupRequest{
		ExternalID: "ACME-42",
		Content:    "## Untrusted Input\nAlso reproduces in EU",
		Wake:       true,
	})
	if err != nil {
		t.Fatalf("AppendFollowup failed: %v", err)
	}
	if !fRes.Woke || fRes.Status != "todo" || fRes.ExternalID != "ACME-42" {
		t.Fatalf("unexpected FollowupResult: %+v", fRes)
	}
	if len(recordedArgs) != 2 {
		t.Fatalf("expected 2 CLI calls (comment add + status todo), got %d", len(recordedArgs))
	}
	if !strings.Contains(strings.Join(recordedArgs[0], " "), "issue comment add ACME-42") ||
		!strings.Contains(strings.Join(recordedArgs[0], " "), "--allow-external-file") {
		t.Fatalf("unexpected comment add args: %v", recordedArgs[0])
	}
	if !strings.Contains(strings.Join(recordedArgs[1], " "), "issue status ACME-42 todo") {
		t.Fatalf("unexpected wake status args: %v", recordedArgs[1])
	}
	if len(commentBodies) != 1 || !strings.Contains(commentBodies[0], "Also reproduces in EU") {
		t.Fatalf("unexpected comment file body: %v", commentBodies)
	}

	// 2. AppendFollowup with Wake=false must not issue status todo.
	recordedArgs = nil
	fNoWake, err := ex.AppendFollowup(ctx, sdk.FollowupRequest{
		ExternalID: "ACME-42",
		Content:    "note only",
		Wake:       false,
	})
	if err != nil || fNoWake.Woke || fNoWake.Status != "commented" || len(recordedArgs) != 1 {
		t.Fatalf("unexpected Wake=false followup outcome: res=%+v calls=%d err=%v", fNoWake, len(recordedArgs), err)
	}

	// 3. HandoffTask with missing target agent fails pre-write with 0 remote writes.
	recordedArgs = nil
	handoffAttempt = 0
	_, badHandoffErr := ex.HandoffTask(ctx, sdk.HandoffRequest{
		ExternalID: "ACME-42",
		FromAgent:  "triage",
		ToAgent:    "nonexistent-fixer",
		Summary:    "fix please",
		Wake:       true,
	})
	if !IsPreWriteRejection(badHandoffErr) || handoffAttempt != 0 {
		t.Fatalf("expected pre-write rejection with 0 remote writes, err=%v writes=%d", badHandoffErr, handoffAttempt)
	}

	// 4. HandoffTask with valid target agent resolves UUID, assigns, updates flow_record, adds comment, and sets todo.
	recordedArgs = nil
	commentBodies = nil
	hRes, err := ex.HandoffTask(ctx, sdk.HandoffRequest{
		TaskID:     "T-42",
		ExternalID: "ACME-42",
		FromAgent:  "triage",
		ToAgent:    "coder-bot",
		Role:       "leader",
		Summary:    "Root cause found in checkout-api",
		Wake:       true,
	})
	if err != nil {
		t.Fatalf("HandoffTask failed: %v", err)
	}
	if hRes.ToAgent != "coder-bot" || hRes.Status != "todo" || hRes.Metadata["assignee_id"] != testCoderUUID {
		t.Fatalf("unexpected HandoffResult: %+v", hRes)
	}
	// Calls: assign, metadata set flow_record, comment add, status todo (agent list was cached!)
	if len(recordedArgs) != 4 {
		t.Fatalf("expected 4 remote write CLI calls (assign, metadata set, comment add, status todo), got %d: %v", len(recordedArgs), recordedArgs)
	}
	if !strings.Contains(strings.Join(recordedArgs[0], " "), "issue assign ACME-42 --to-id "+testCoderUUID) {
		t.Fatalf("expected issue assign call first, got %v", recordedArgs[0])
	}
	metaJoined := strings.Join(recordedArgs[1], " ")
	if !strings.Contains(metaJoined, "issue metadata set ACME-42 --key flow_record") || !strings.Contains(metaJoined, `"flow_handoff_target_id":"`+testCoderUUID+`"`) {
		t.Fatalf("expected flow_record metadata set, got %s", metaJoined)
	}
	if !strings.Contains(strings.Join(recordedArgs[2], " "), "issue comment add ACME-42") || len(commentBodies) != 1 || !strings.Contains(commentBodies[0], "Root cause found") {
		t.Fatalf("expected handoff comment add, got args=%v bodies=%v", recordedArgs[2], commentBodies)
	}
	if !strings.Contains(strings.Join(recordedArgs[3], " "), "issue status ACME-42 todo") {
		t.Fatalf("expected status todo wake call, got %v", recordedArgs[3])
	}
}

func TestMulticaPollRecordsCompletionAndAutopilotAlertsAndSyncNoWake(t *testing.T) {
	ctx := context.Background()
	var (
		apRunsQueried []string
		syncCalls     [][]string
	)

	ex := New(config.MulticaExecutorConfig{
		CLIBin:        "multica",
		WorkspaceID:   "ws-1",
		WorkspaceSlug: "acme",
	})
	ex.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		if len(args) >= 2 && args[0] == "issue" && args[1] == "list" {
			return `{
				"issues": [
					{
						"id": "uuid-42",
						"identifier": "ACME-42",
						"title": "Checkout 502",
						"status": "in_review",
						"assignee_name": "Triage Bot",
						"metadata": {"handoff_target": "coder-bot"}
					},
					{
						"id": "uuid-99",
						"identifier": "ACME-99",
						"title": "Cancelled item",
						"status": "cancelled"
					}
				]
			}`, "", nil
		}
		if len(args) >= 3 && args[0] == "issue" && args[1] == "comment" && args[2] == "list" {
			return `{
				"comments": [
					{
						"id": "c-user",
						"author_type": "member",
						"author_name": "alice",
						"content": "please investigate",
						"created_at": "2026-12-07T09:00:00Z"
					},
					{
						"id": "c-agent-old",
						"author_type": "agent",
						"author_name": "Triage Bot",
						"content": "investigating...",
						"created_at": "2026-12-07T09:05:00Z"
					},
					{
						"id": "c-agent-latest",
						"author_type": "agent",
						"author_name": "Triage Bot",
						"content": "Found pool exhaustion.\n## Draft Reply\nCheckout 502 was caused by connection pool exhaustion.",
						"created_at": "2026-12-07T09:10:00Z"
					}
				]
			}`, "", nil
		}
		if len(args) >= 2 && args[0] == "autopilot" && args[1] == "list" {
			return `{
				"autopilots": [
					{"id": "ap-active", "title": "Nightly E2E", "status": "active"},
					{"id": "ap-paused", "title": "Paused Job", "status": "paused", "paused": true}
				]
			}`, "", nil
		}
		if len(args) >= 2 && args[0] == "autopilot" && args[1] == "runs" {
			apRunsQueried = append(apRunsQueried, args[2])
			return `{
				"runs": [
					{"id": "run-2", "status": "failed", "error": "connection timeout", "issue_id": "ACME-77", "created_at": "2026-12-07T09:20:00Z"},
					{"id": "run-1", "status": "failed", "error": "connection timeout", "issue_id": "ACME-76", "created_at": "2026-12-07T08:20:00Z"}
				]
			}`, "", nil
		}
		if len(args) >= 2 && args[0] == "issue" && args[1] == "status" {
			syncCalls = append(syncCalls, append([]string(nil), args...))
			return `{"ok":true}`, "", nil
		}
		return `{}`, "", nil
	}

	recs, err := ex.PollRecords(ctx, 20)
	if err != nil {
		t.Fatalf("PollRecords failed: %v", err)
	}
	if len(recs) != 2 {
		t.Fatalf("expected 2 records (1 issue completion + 1 active autopilot alert), got %d: %+v", len(recs), recs)
	}
	if !slices.Equal(apRunsQueried, []string{"ap-active"}) {
		t.Fatalf("expected paused autopilot skipped and only ap-active queried, got %v", apRunsQueried)
	}

	comp := recs[0]
	if comp.ExternalID != "ACME-42" || comp.Report == nil {
		t.Fatalf("expected completion report for ACME-42, got %+v", comp)
	}
	if comp.Report.DraftReply != "Checkout 502 was caused by connection pool exhaustion." ||
		comp.Report.FullBody != "Found pool exhaustion.\n## Draft Reply\nCheckout 502 was caused by connection pool exhaustion." ||
		comp.Report.HandoffTarget != "coder-bot" ||
		comp.Report.AgentName != "Triage Bot" ||
		comp.Report.ArtifactURL != "https://multica.ai/acme/issues/uuid-42" {
		t.Fatalf("unexpected completion report payload: %+v", comp.Report)
	}

	apAlert := recs[1]
	if apAlert.Alert == nil || apAlert.Alert.Severity != sdk.HealthDanger || !strings.Contains(apAlert.Alert.Title, "Nightly E2E") || !strings.Contains(apAlert.Alert.Title, "2 consecutive") {
		t.Fatalf("unexpected autopilot alert record: %+v", apAlert)
	}

	// Verify SyncTask silent close (--no-start) when no_wake=true.
	if err := ex.SyncTask(ctx, "T-42", store.TaskStatusClosed, map[string]any{
		"external_id":              "ACME-42",
		sdk.TrackerSyncFieldNoWake: true,
	}); err != nil {
		t.Fatalf("SyncTask no_wake failed: %v", err)
	}
	if len(syncCalls) != 1 {
		t.Fatalf("expected 1 SyncTask CLI call, got %d", len(syncCalls))
	}
	syncJoined := strings.Join(syncCalls[0], " ")
	if !strings.Contains(syncJoined, "issue status ACME-42 done --no-start") {
		t.Fatalf("expected silent close '--no-start', got %q", syncJoined)
	}

	// Verify Forge PR sync without external_id or no_wake is ignored cleanly without calling multica CLI.
	if err := ex.SyncTask(ctx, "RD-001", store.TaskStatusMerged, map[string]any{"repo": "demo", "pr_number": 7}); err != nil {
		t.Fatalf("unexpected error on non-multica PR sync: %v", err)
	}
	if len(syncCalls) != 1 {
		t.Fatalf("expected non-multica PR sync not to call multica CLI, got %d calls", len(syncCalls))
	}
}

type stubChannel struct {
	mu    sync.Mutex
	sends []string
	cards []sdk.ApprovalCard
}

func (c *stubChannel) Name() string { return "dingtalk" }
func (c *stubChannel) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: "dingtalk", Kind: string(sdk.PluginKindChannel), State: sdk.HealthHealthy}
}
func (c *stubChannel) Send(_ context.Context, _ string, text string, _ map[string]string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sends = append(c.sends, text)
	return nil
}
func (c *stubChannel) SendApprovalCard(_ context.Context, _ string, card sdk.ApprovalCard) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cards = append(c.cards, card)
	return "card-1", nil
}
func (c *stubChannel) UpdateCallbackCard(_ context.Context, _ string, _ sdk.ActionOutcome, _ string) error {
	return nil
}
func (c *stubChannel) OwnerDMThreadID(ownerID string) (string, bool) {
	return "dm:" + ownerID, ownerID != ""
}
func (c *stubChannel) DefaultThreadID() string { return "" }

type stubResolver struct {
	ex sdk.Executor
	ch sdk.Channel
	tr sdk.Tracker
}

func (r *stubResolver) ResolveExecutor(name string) (sdk.Executor, bool) {
	if name == "multica" {
		return r.ex, true
	}
	return nil, false
}
func (r *stubResolver) EvaluateHooks(_ context.Context, _ sdk.HookStage, _ sdk.HookPayload) (sdk.HookDecision, error) {
	return sdk.HookDecision{Allow: true}, nil
}
func (r *stubResolver) Channels() []sdk.Channel { return []sdk.Channel{r.ch} }
func (r *stubResolver) Trackers() []sdk.Tracker { return []sdk.Tracker{r.tr} }

func TestMulticaTrackerWatcherJobReflowWithFakeShellCLI(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	fakeBin := filepath.Join(tmpDir, "multica")
	logFile := filepath.Join(tmpDir, "cli.log")

	script := `#!/bin/sh
printf '%s\n' "$*" >> "` + logFile + `"
case "$1 $2" in
  "agent list")
    printf '{"agents":[{"id":"` + testTriageUUID + `","name":"triage","role_key":"triage"}]}'
    ;;
  "project list")
    printf '{"projects":[{"id":"` + testProjAlphaUUID + `","name":"proj-real","slug":"proj-real"}]}'
    ;;
  "issue create")
    printf '{"id":"uuid-77","identifier":"ACME-77"}'
    ;;
  "issue list")
    printf '{"issues":[{"id":"uuid-77","identifier":"ACME-77","title":"API 502","status":"in_review","assignee_name":"triage"}]}'
    ;;
  "issue comment")
    if [ "$3" = "list" ]; then
      printf '{"comments":[{"id":"cm-1","author_type":"agent","author_name":"triage","content":"Root cause fixed in checkout.","created_at":"2026-12-07T09:30:00Z"}]}'
    else
      printf '{"ok":true}'
    fi
    ;;
  "autopilot list")
    printf '{"autopilots":[{"id":"ap-1","title":"Health Probe","status":"active"}]}'
    ;;
  "autopilot runs")
    printf '{"runs":[{"id":"r-9","status":"failed","error":"probe timed out","created_at":"2026-12-07T09:35:00Z"}]}'
    ;;
  *)
    printf '{"ok":true}'
    ;;
esac
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, tmpDir, "MC", config.GateAuto, "multica")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	cfg := &config.Config{
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Roles:    config.RolesConfig{Default: "triage"},
		Agents: map[string]config.AgentConfig{
			"triage": {
				RoutePrefix: "/triage",
				Executor:    "multica",
				OrchestratorTarget: map[string]string{
					"project": "proj-real",
				},
			},
		},
		Executor: config.ExecutorConfig{Type: "multica", RenderMode: "markdown"},
	}

	ex := New(config.MulticaExecutorConfig{
		Enabled:       true,
		CLIBin:        fakeBin,
		WorkspaceID:   "ws-shell",
		WorkspaceSlug: "acme",
	})
	ch := &stubChannel{}
	eng := kernel.NewEngine(cfg, st, &stubResolver{ex: ex, ch: ch, tr: ex})

	dispRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-shell-1",
		Channel:  "dingtalk",
		ActorID:  "colleague-1",
		ThreadID: "cid_1",
		Kind:     "message",
		Text:     "/triage API 502",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if err != nil || dispRes.Status != kernel.TaskStatusDispatched {
		t.Fatalf("expected dispatched async status, got %+v err=%v", dispRes, err)
	}

	watchJob := scheduler.NewTrackerWatcherJob(cfg, st, []sdk.WatchableTracker{ex}, func(sCtx context.Context, ev sdk.Event) error {
		_, hErr := eng.HandleEvent(sdk.WithInteractiveExecution(sCtx, false), ev)
		return hErr
	})
	runner := scheduler.NewRunner(st, []sdk.Channel{ch}, cfg.Gate.OwnerIDs, time.Hour)
	runner.Register(watchJob)

	jobRes, err := runner.RunOnce(ctx, watchJob.Name(), false)
	if err != nil || jobRes.Changed != 2 || len(jobRes.Alerts) != 1 {
		t.Fatalf("expected 2 changed records (1 completion + 1 alert), got %+v err=%v", jobRes, err)
	}
	if len(ch.cards) != 1 || ch.cards[0].Kind != sdk.ApprovalKindDraftReply {
		t.Fatalf("expected 1 owner DM draft_reply card, got %+v", ch.cards)
	}
	if len(ch.sends) != 1 || !strings.Contains(ch.sends[0], "Health Probe") {
		t.Fatalf("expected 1 autopilot alert sent to owner, got %+v", ch.sends)
	}

	// Second run must be cursor-deduplicated (0 changes).
	jobRes2, err := runner.RunOnce(ctx, watchJob.Name(), false)
	if err != nil || jobRes2.Changed != 0 {
		t.Fatalf("expected deduplicated second poll with 0 changes, got %+v err=%v", jobRes2, err)
	}
}

func TestMulticaSyncTaskSkipsLocalForgePRReconciliationEvenWithNoWake(t *testing.T) {
	called := 0
	ex := New(config.MulticaExecutorConfig{CLIBin: "multica"})
	ex.execFn = func(_ context.Context, _ string, _ []string) (string, string, error) {
		called++
		return `{"ok":true}`, "", nil
	}

	// Local Forge PR reconciliation carries pr_number and no_wake=true, but no external_id/issue_id.
	if err := ex.SyncTask(context.Background(), "XTW-001", "merged", map[string]any{
		sdk.TrackerSyncFieldNoWake: true,
		"pr_number":                42,
	}); err != nil {
		t.Fatalf("SyncTask failed: %v", err)
	}
	if called != 0 {
		t.Fatalf("expected local Forge PR sync without external_id to skip multica CLI even with no_wake=true, got %d calls", called)
	}
}

func TestMulticaExecutorCapabilitiesContract(t *testing.T) {
	ex := New(config.MulticaExecutorConfig{CLIBin: "multica"})
	caps := sdk.ResolveExecutorCapabilities(ex)
	want := sdk.ExecutorCapabilities{
		RequiresSubprocess: true,
		AsyncDispatch:      true,
	}
	if caps != want {
		t.Fatalf("MulticaExecutor capabilities mismatch: got %+v want %+v", caps, want)
	}
	if caps.SupportsTaskBinding() {
		t.Fatalf("expected async MulticaExecutor SupportsTaskBinding=false")
	}
}

func TestExecuteNormalizesNonMulticaTrackerStatus(t *testing.T) {
	var seenStatuses []string
	ex := New(config.MulticaExecutorConfig{CLIBin: "multica"})
	ex.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		if len(args) >= 2 && args[0] == "agent" && args[1] == "list" {
			return `[{"id":"uuid-triage","name":"triage-agent"}]`, "", nil
		}
		if len(args) >= 2 && args[0] == "issue" && args[1] == "create" {
			for i := 0; i+1 < len(args); i++ {
				if args[i] == "--status" {
					seenStatuses = append(seenStatuses, args[i+1])
				}
			}
			return `{"id":"iss-1","identifier":"AC-100","status":"todo"}`, "", nil
		}
		return `{}`, "", nil
	}

	// Non-Multica tracker status (e.g. Feishu Bitable "待分析") must fall back to DefaultStatus ("todo").
	_, err := ex.Execute(context.Background(), sdk.DispatchRequest{
		AgentName:      "triage-agent",
		RenderedPrompt: "triage tracker row",
		Metadata:       map[string]string{"status": "待分析"},
	})
	if err != nil {
		t.Fatalf("Execute with tracker status failed: %v", err)
	}

	// Valid Multica status (e.g. "backlog") must be preserved.
	_, err = ex.Execute(context.Background(), sdk.DispatchRequest{
		AgentName:      "triage-agent",
		RenderedPrompt: "backlog task",
		Metadata:       map[string]string{"status": "backlog"},
	})
	if err != nil {
		t.Fatalf("Execute with valid status failed: %v", err)
	}

	if len(seenStatuses) != 2 || seenStatuses[0] != "todo" || seenStatuses[1] != "backlog" {
		t.Fatalf("unexpected statuses passed to multica issue create: %v", seenStatuses)
	}
}

func TestMulticaTargetedCancelledReconcileFullDoneListAndMenuDrop(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "MC", config.GateAllManual, "multica")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	cfg := &config.Config{
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAllManual, OwnerIDs: []string{"owner-1"}},
		Roles:    config.RolesConfig{Default: "triage"},
		Agents:   map[string]config.AgentConfig{"triage": {RoutePrefix: "/triage", Executor: "multica"}},
		Executor: config.ExecutorConfig{Type: "multica", RenderMode: "markdown"},
	}

	recentDoneAt := time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339)
	ex := New(config.MulticaExecutorConfig{CLIBin: "multica", WorkspaceID: "ws-1", WorkspaceSlug: "acme"})
	var listArgs []string
	ex.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		if len(args) >= 3 && args[0] == "issue" && args[1] == "get" && args[2] == "ACME-372" {
			return `{"id":"uuid-372","identifier":"ACME-372","title":"Old noise","status":"cancelled"}`, "", nil
		}
		if len(args) >= 2 && args[0] == "issue" && args[1] == "list" {
			listArgs = append([]string(nil), args...)
			// Simulate issue list saturated with historical done items (none cancelled).
			return fmt.Sprintf(`{"issues":[{"id":"uuid-old-done","identifier":"ACME-100","title":"Old done","status":"done","updated_at":%q,"revision":1}]}`, recentDoneAt), "", nil
		}
		if len(args) >= 3 && args[0] == "issue" && args[1] == "comment" && args[2] == "list" {
			return `{"comments":[]}`, "", nil
		}
		if len(args) >= 2 && args[0] == "autopilot" && args[1] == "list" {
			return `{"autopilots":[]}`, "", nil
		}
		return `{}`, "", nil
	}

	task, err := st.CreateTask(ctx, "Noisy DM", "triage", kernel.TaskStatusDispatched, "dingtalk", "ACME-372", "req-cancel-sync-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, subErr := st.UpsertThreadSubscription(ctx, store.ThreadSubscription{
		Channel:   "dingtalk",
		ThreadID:  "cid_grp_cancel",
		TaskID:    task.ID,
		AgentName: "triage",
		Role:      store.ThreadSubscriptionRoleOwner,
	}); subErr != nil {
		t.Fatal(subErr)
	}

	ch := &stubChannel{}
	eng := kernel.NewEngine(cfg, st, &stubResolver{ex: ex, ch: ch, tr: ex})
	pendingApr, err := eng.RequestApproval(ctx, store.ApprovalKindDraftReply, "triage", "Pending draft", kernel.ApprovalPayload{
		TaskID:     task.ID,
		DraftReply: "draft",
	}, "dingtalk", "dm:owner-1")
	if err != nil {
		t.Fatal(err)
	}

	watchJob := scheduler.NewTrackerWatcherJob(cfg, st, []sdk.WatchableTracker{ex}, func(sCtx context.Context, ev sdk.Event) error {
		_, hErr := eng.HandleEvent(sdk.WithInteractiveExecution(sCtx, false), ev)
		return hErr
	})
	jobRes, err := watchJob.Run(ctx, false)
	if err != nil || jobRes.Changed != 1 {
		t.Fatalf("expected 1 cancelled reconcile change, got %+v err=%v", jobRes, err)
	}
	if !strings.Contains(strings.Join(listArgs, " "), "--sort created_at --direction desc") {
		t.Fatalf("expected newest-first issue list sorting, got %v", listArgs)
	}

	gotTask, _ := st.GetTask(ctx, task.ID)
	if gotTask.Status != store.TaskStatusCancelled {
		t.Fatalf("expected task status reconciled to cancelled, got %q", gotTask.Status)
	}
	if subs, _ := st.ListThreadSubscriptionsByTask(ctx, task.ID); len(subs) != 0 {
		t.Fatalf("expected thread subscriptions detached on external cancel, got %+v", subs)
	}
	if gotApr, _ := st.GetApproval(ctx, pendingApr.ID); gotApr.Status != store.ApprovalExpired {
		t.Fatalf("expected linked pending approval expired, got %q", gotApr.Status)
	}
	menuRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-menu-after-cancel",
		Channel:  "dingtalk",
		ActorID:  "owner-1",
		ThreadID: "dm:owner-1",
		Kind:     "message",
		Text:     "/menu",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeDirect},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(menuRes.Reply, task.ID) {
		t.Fatalf("expected cancelled task %s dropped from control menu, got:\n%s", task.ID, menuRes.Reply)
	}
}

func TestMulticaInProgressEmitsProgressHeartbeatWithoutPrematureApproval(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "MC", config.GateAllManual, "multica")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	cfg := &config.Config{
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAllManual, OwnerIDs: []string{"owner-1"}},
		Roles:    config.RolesConfig{Default: "triage"},
		Agents:   map[string]config.AgentConfig{"triage": {RoutePrefix: "/triage", Executor: "multica"}},
		Executor: config.ExecutorConfig{Type: "multica", RenderMode: "markdown"},
	}

	task, err := st.CreateTask(ctx, "Multi-turn thread", "triage", kernel.TaskStatusDispatched, "dingtalk", "ACME-391", "req-prog-1")
	if err != nil {
		t.Fatal(err)
	}
	oldUpdatedAt := time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339)
	futureActivity := time.Now().UTC().Add(2 * time.Minute).Format(time.RFC3339)
	commentCalls := 0
	issueStatus := "in_progress"

	ex := New(config.MulticaExecutorConfig{CLIBin: "multica", WorkspaceID: "ws-1", WorkspaceSlug: "acme"})
	ex.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		if len(args) >= 3 && args[0] == "issue" && args[1] == "get" && args[2] == "ACME-391" {
			return fmt.Sprintf(`{"id":"uuid-391","identifier":"ACME-391","title":"Multi-turn thread","status":%q,"last_activity_at":%q,"updated_at":%q}`, issueStatus, futureActivity, oldUpdatedAt), "", nil
		}
		if len(args) >= 2 && args[0] == "issue" && args[1] == "list" {
			return `{"issues":[]}`, "", nil
		}
		if len(args) >= 3 && args[0] == "issue" && args[1] == "comment" && args[2] == "list" {
			commentCalls++
			return `{"comments":[{"id":"cm-1","author_type":"agent","author_name":"triage","content":"First interim reply","created_at":"2026-12-15T20:14:52Z"}]}`, "", nil
		}
		if len(args) >= 2 && args[0] == "autopilot" && args[1] == "list" {
			return `{"autopilots":[]}`, "", nil
		}
		return `{}`, "", nil
	}

	ch := &stubChannel{}
	eng := kernel.NewEngine(cfg, st, &stubResolver{ex: ex, ch: ch, tr: ex})
	watchJob := scheduler.NewTrackerWatcherJob(cfg, st, []sdk.WatchableTracker{ex}, func(sCtx context.Context, ev sdk.Event) error {
		_, hErr := eng.HandleEvent(sdk.WithInteractiveExecution(sCtx, false), ev)
		return hErr
	})

	// While in_progress: comment list must NOT be polled and 0 approval cards should be pushed.
	res1, err := watchJob.Run(ctx, false)
	if err != nil || res1.Changed != 1 {
		t.Fatalf("expected 1 progress heartbeat change, got %+v err=%v", res1, err)
	}
	if commentCalls != 0 {
		t.Fatalf("expected 0 comment list calls while issue is in_progress, got %d", commentCalls)
	}
	if len(ch.cards) != 0 {
		t.Fatalf("expected 0 premature approval cards while issue is in_progress, got %+v", ch.cards)
	}
	gotTask, _ := st.GetTask(ctx, task.ID)
	if gotTask.Status != kernel.TaskStatusDispatched {
		t.Fatalf("expected task to remain dispatched while in_progress, got %q", gotTask.Status)
	}

	// Once issue transitions to done: comment list IS queried and approval card IS emitted.
	issueStatus = "done"
	res2, err := watchJob.Run(ctx, false)
	if err != nil || res2.Changed != 1 {
		t.Fatalf("expected 1 completion change after status becomes done, got %+v err=%v", res2, err)
	}
	if commentCalls != 1 || len(ch.cards) != 1 {
		t.Fatalf("expected 1 comment fetch and 1 approval card on done, got comments=%d cards=%d", commentCalls, len(ch.cards))
	}
}

func TestMulticaFingerprintCacheStaleDoneAndNotFoundVsTransientError(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	recentTS := now.Add(-1 * time.Hour).Format(time.RFC3339)
	staleTS := now.Add(-48 * time.Hour).Format(time.RFC3339)

	commentCalls := map[string]int{}
	ex := New(config.MulticaExecutorConfig{CLIBin: "multica", WorkspaceID: "ws-1", WorkspaceSlug: "acme"})
	ex.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		if len(args) >= 3 && args[0] == "issue" && args[1] == "get" {
			switch args[2] {
			case "ACME-GONE":
				return "", "issue not found (404)", errors.New("exit 1")
			case "ACME-NETERR":
				return "", "could not reach multica server: connection refused", errors.New("exit 1")
			}
		}
		if len(args) >= 2 && args[0] == "issue" && args[1] == "list" {
			return fmt.Sprintf(`{"issues":[
				{"id":"uuid-fresh","identifier":"ACME-FRESH","title":"Fresh done","status":"done","updated_at":%q,"revision":10},
				{"id":"uuid-stale","identifier":"ACME-STALE","title":"Stale done","status":"done","updated_at":%q,"revision":1}
			]}`, recentTS, staleTS), "", nil
		}
		if len(args) >= 3 && args[0] == "issue" && args[1] == "comment" && args[2] == "list" {
			commentCalls[args[3]]++
			return `{"comments":[{"id":"cm-fresh","author_type":"agent","author_name":"triage","content":"Resolved","created_at":"2026-12-15T12:00:00Z"}]}`, "", nil
		}
		if len(args) >= 2 && args[0] == "autopilot" && args[1] == "list" {
			return `{"autopilots":[]}`, "", nil
		}
		return `{}`, "", nil
	}

	recs1, err := ex.PollTrackedRecords(ctx, []string{"ACME-GONE", "ACME-NETERR"}, 50)
	if err != nil {
		t.Fatalf("PollTrackedRecords failed: %v", err)
	}
	if len(recs1) != 2 {
		t.Fatalf("expected 2 records (ACME-GONE cancelled + ACME-FRESH done; neterr & stale skipped), got %+v", recs1)
	}
	if recs1[0].ExternalID != "ACME-GONE" || recs1[0].Status != store.TaskStatusCancelled {
		t.Fatalf("expected 404 issue to emit cancelled record, got %+v", recs1[0])
	}
	if recs1[1].ExternalID != "ACME-FRESH" || recs1[1].Status != "completed" {
		t.Fatalf("expected fresh done issue to emit completed record, got %+v", recs1[1])
	}
	if commentCalls["uuid-stale"] != 0 || commentCalls["uuid-fresh"] != 1 {
		t.Fatalf("unexpected comment calls on first tick: %+v", commentCalls)
	}

	// Second tick with unchanged revision/updated_at: fingerprint cache avoids re-querying uuid-fresh comments.
	recs2, err := ex.PollTrackedRecords(ctx, nil, 50)
	if err != nil {
		t.Fatalf("second PollTrackedRecords failed: %v", err)
	}
	if len(recs2) != 0 || commentCalls["uuid-fresh"] != 1 {
		t.Fatalf("expected cached fingerprint skip on tick 2, got recs=%+v commentCalls=%+v", recs2, commentCalls)
	}
}

func TestMulticaCreateDraftTicketAndHandoffFallback(t *testing.T) {
	ctx := context.Background()
	var calls [][]string

	ex := New(config.MulticaExecutorConfig{
		CLIBin:        "multica",
		WorkspaceID:   "ws-1",
		WorkspaceSlug: "acme",
		ProjectID:     "project-default",
	})
	ex.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		calls = append(calls, append([]string(nil), args...))
		if len(args) >= 2 && args[0] == "agent" && args[1] == "list" {
			return testAgentListJSON(), "", nil
		}
		if len(args) >= 2 && args[0] == "project" && args[1] == "list" {
			return `{"projects":[{"id":"11111111-1111-4111-8111-111111111111","title":"Demo Project"}]}`, "", nil
		}
		if len(args) >= 2 && args[0] == "issue" && args[1] == "create" {
			return `{"id":"99999999-9999-4999-8999-999999999999","identifier":"ACME-99"}`, "", nil
		}
		return `{"ok":true}`, "", nil
	}

	var _ sdk.DraftTicketOrchestrator = ex
	draftRes, err := ex.CreateDraftTicket(ctx, sdk.DraftTicketRequest{
		AgentName:        "triage",
		Title:            "[Feature] Add coupon batch export",
		UntrustedContent: "Please add CSV export for coupons",
		RenderedPrompt:   "Please add CSV export for coupons",
		Metadata: map[string]string{
			sdk.MetaKeyOrchestratorTargetPrefix + "project": "Demo Project",
		},
	})
	if err != nil {
		t.Fatalf("CreateDraftTicket failed: %v", err)
	}
	if draftRes.ExternalID != "ACME-99" || draftRes.Status != statusBacklog ||
		!strings.Contains(draftRes.URL, "/acme/issues/99999999-9999-4999-8999-999999999999") {
		t.Fatalf("unexpected DraftTicketResult: %+v", draftRes)
	}
	var createArgs []string
	for _, c := range calls {
		if len(c) >= 2 && c[0] == "issue" && c[1] == "create" {
			createArgs = c
			break
		}
	}
	joinedCreate := strings.Join(createArgs, " ")
	if strings.Contains(joinedCreate, "--assignee-id") {
		t.Fatalf("CreateDraftTicket must not pass --assignee-id, got: %s", joinedCreate)
	}
	if !strings.Contains(joinedCreate, "--status backlog") || !strings.Contains(joinedCreate, "--project 11111111-1111-4111-8111-111111111111") {
		t.Fatalf("expected --status backlog and resolved project in create args, got: %s", joinedCreate)
	}

	// Verify HandoffTask falls back to orchestrator_target.agent when ToAgent differs from directory name.
	calls = nil
	hRes, err := ex.HandoffTask(ctx, sdk.HandoffRequest{
		TaskID:     "T-99",
		ExternalID: "ACME-99",
		FromAgent:  "triage",
		ToAgent:    "dev-alias-not-in-dir",
		Role:       "implement",
		Summary:    "Owner approved feature ticket",
		Wake:       true,
		Metadata: map[string]string{
			sdk.MetaKeyOrchestratorTargetPrefix + "agent": "coder-bot",
		},
	})
	if err != nil {
		t.Fatalf("HandoffTask with orchestrator_target fallback failed: %v", err)
	}
	if hRes.ToAgent != "dev-alias-not-in-dir" || hRes.Metadata["assignee_id"] != testCoderUUID {
		t.Fatalf("unexpected HandoffResult with fallback: %+v", hRes)
	}
}

func TestExtractDraftReplyFromComment(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "bold pending group draft header with parenthetical and blockquote",
			body: "**核心结论**：非线上故障。\n\n**监控链接**：https://metrics.example.com\n\n**待审群回复草稿**（交由审批门禁投递）：\n> 已排查：这次 timeout_error 不是后端网关故障。\n> 建议改用本地重试退避实现。",
			want: "已排查：这次 timeout_error 不是后端网关故障。\n建议改用本地重试退避实现。",
		},
		{
			name: "markdown heading suggested draft reply",
			body: "内部排查过程\n\n### 💡 建议回复草稿\n\n请业务侧检查超时配置。",
			want: "请业务侧检查超时配置。",
		},
		{
			name: "inline colon draft reply",
			body: "Root cause verified.\n\n**草稿回复**：问题已定位，请升级到 v2.1。",
			want: "问题已定位，请升级到 v2.1。",
		},
		{
			name: "legacy draft reply heading",
			body: "Found pool exhaustion.\n## Draft Reply\nCheckout 502 was caused by connection pool exhaustion.",
			want: "Checkout 502 was caused by connection pool exhaustion.",
		},
		{
			name: "prose mention not falsely matched as header",
			body: "该任务生成的待审群回复草稿将在审批后发送。\n请确认是否需要继续排查。",
			want: "该任务生成的待审群回复草稿将在审批后发送。\n请确认是否需要继续排查。",
		},
		{
			name: "fallback to full text when no header present",
			body: "  Only summary analysis without draft section.  ",
			want: "Only summary analysis without draft section.",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := extractDraftReplyFromComment(tc.body)
			if got != tc.want {
				t.Fatalf("extractDraftReplyFromComment() =\n%q\nwant:\n%q", got, tc.want)
			}
		})
	}
}
