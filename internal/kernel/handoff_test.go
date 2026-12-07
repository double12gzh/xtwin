package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/gitutil"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestTaskHandoffBuiltinToolAndDistinctReviewerGate(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	cfg := &config.Config{
		Preset: config.PresetTeam,
		Gate: config.GateConfig{
			Mode:           config.GateAuto,
			MaxHandoffHops: 3,
		},
		Roles: config.RolesConfig{Default: "coder"},
		Agents: map[string]config.AgentConfig{
			"coder":    {RoutePrefix: "/code"},
			"reviewer": {RoutePrefix: "/review"},
			"release":  {RoutePrefix: "/release"},
		},
		Executor: config.ExecutorConfig{Type: "echo"},
	}
	host, err := pluginhost.Load(cfg, sdk.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(cfg, st, host)
	tp := eng.BuiltinToolProvider()

	tools, err := tp.ListTools(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, d := range tools {
		if d.QualifiedName == ToolNameTaskHandoff {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected %s in BuiltinToolProvider, got %+v", ToolNameTaskHandoff, tools)
	}

	task, err := st.CreateTask(ctx, "Add circuit breaker to order-api", "coder", store.TaskStatusOpen, "cli", "", "req-ho-k1")
	if err != nil {
		t.Fatal(err)
	}

	// Unreviewed task fails VerifyTaskReviewGate.
	if err := VerifyTaskReviewGate(task, "sha-v1"); !errors.Is(err, errcode.ErrGateBlocked) {
		t.Fatalf("expected unreviewed task to fail VerifyTaskReviewGate with ErrGateBlocked, got %v", err)
	}

	// 1. Coder hands off implementation (hop 1).
	coderCtx := sdk.WithAgentName(ctx, "coder")
	res1, err := tp.CallTool(coderCtx, ToolNameTaskHandoff, `{"task_id":"`+task.ID+`","to_agent":"reviewer","summary":"implemented breaker","commit_sha":"sha-v1","role":"implement"}`)
	if err != nil || res1.IsError {
		t.Fatalf("implement handoff failed: res=%+v err=%v", res1, err)
	}

	// 2. Coder attempts self-review (hop 2) -> reviewed_by MUST remain empty and VerifyTaskReviewGate MUST still fail!
	res2, err := tp.CallTool(coderCtx, ToolNameTaskHandoff, `{"task_id":"`+task.ID+`","to_agent":"reviewer","summary":"self-lgtm","commit_sha":"sha-v1","role":"review"}`)
	if err != nil || !strings.Contains(res2.Content, `"review_recorded":false`) {
		t.Fatalf("expected self-review to set review_recorded=false, got res=%+v err=%v", res2, err)
	}
	afterSelf, _ := st.GetTask(ctx, task.ID)
	if err := VerifyTaskReviewGate(afterSelf, "sha-v1"); !errors.Is(err, errcode.ErrGateBlocked) {
		t.Fatalf("expected self-reviewed task to fail VerifyTaskReviewGate, got %v", err)
	}

	// 3. Distinct reviewer approves sha-v1 (hop 3) -> VerifyTaskReviewGate passes for sha-v1 and fails for sha-v2!
	revCtx := sdk.WithAgentName(ctx, "reviewer")
	res3, err := tp.CallTool(revCtx, ToolNameTaskHandoff, `{"task_id":"`+task.ID+`","to_agent":"release","summary":"verified tests","commit_sha":"sha-v1","role":"review"}`)
	if err != nil || !strings.Contains(res3.Content, `"review_recorded":true`) {
		t.Fatalf("expected distinct reviewer to record review, got res=%+v err=%v", res3, err)
	}
	afterRev, _ := st.GetTask(ctx, task.ID)
	if err := VerifyTaskReviewGate(afterRev, "sha-v1"); err != nil {
		t.Fatalf("expected VerifyTaskReviewGate to pass on sha-v1, got %v", err)
	}
	if err := VerifyTaskReviewGate(afterRev, "sha-v2"); !errors.Is(err, errcode.ErrGateBlocked) {
		t.Fatalf("expected VerifyTaskReviewGate to reject mismatched HEAD sha-v2, got %v", err)
	}

	// 4. 4th hop exceeds max_handoff_hops=3 -> rejected with ErrGateBlocked!
	relCtx := sdk.WithAgentName(ctx, "release")
	_, hopErr := tp.CallTool(relCtx, ToolNameTaskHandoff, `{"task_id":"`+task.ID+`","to_agent":"coder","summary":"ping-pong","commit_sha":"sha-v1","role":"implement"}`)
	if !errors.Is(hopErr, errcode.ErrGateBlocked) {
		t.Fatalf("expected ErrGateBlocked on exceeding max_handoff_hops=3, got %v", hopErr)
	}

	// 5. Review without commit_sha must NOT record review_recorded=true!
	taskNoSHA, err := st.CreateTask(ctx, "Check empty review sha", "coder", store.TaskStatusOpen, "cli", "", "req-ho-k2")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tp.CallTool(coderCtx, ToolNameTaskHandoff, `{"task_id":"`+taskNoSHA.ID+`","to_agent":"reviewer","summary":"impl","commit_sha":"sha-a","role":"implement"}`); err != nil {
		t.Fatal(err)
	}
	resEmptySHA, err := tp.CallTool(revCtx, ToolNameTaskHandoff, `{"task_id":"`+taskNoSHA.ID+`","to_agent":"release","summary":"forgot sha","role":"review"}`)
	if err != nil || !strings.Contains(resEmptySHA.Content, `"review_recorded":false`) {
		t.Fatalf("expected review without commit_sha to report review_recorded=false, got %+v err=%v", resEmptySHA, err)
	}

	// 6. Approved action execution (Engine.HandleAction) propagates sdk.AgentNameFromContext to custom executors!
	var capturedAgent string
	reg := sdk.NewRegistry()
	reg.RegisterExecutor(&agentCapturingExecutor{
		name: "cap-exec",
		onExec: func(execCtx context.Context) {
			capturedAgent = sdk.AgentNameFromContext(execCtx)
		},
	})
	cfg.Executor.Type = "cap-exec"
	if _, err := st.SetExecutorType(ctx, "cap-exec", "test"); err != nil {
		t.Fatal(err)
	}
	host2, err := pluginhost.Load(cfg, reg)
	if err != nil {
		t.Fatal(err)
	}
	eng2 := NewEngine(cfg, st, host2)
	apr, err := eng2.RequestApproval(ctx, store.ApprovalKindTaskDispatch, "reviewer", "Run review dispatch", ApprovalPayload{Prompt: "inspect diff"}, "cli", "th-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng2.HandleAction(WithTrustedControlPlane(ctx), sdk.ActionEvent{
		ApprovalID: apr.ID,
		Action:     "approve",
		ActorID:    "cli-operator",
		Channel:    "cli",
		Metadata:   map[string]string{MetaTrustedControlPlane: "true"},
	}); err != nil {
		t.Fatalf("HandleAction failed: %v", err)
	}
	if capturedAgent != "reviewer" {
		t.Fatalf("expected executeApprovedAction to propagate sdk.AgentNameFromContext='reviewer', got %q", capturedAgent)
	}
}

type agentCapturingExecutor struct {
	name   string
	onExec func(context.Context)
}

func (e *agentCapturingExecutor) Name() string { return e.name }
func (e *agentCapturingExecutor) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: e.name, Kind: "executor", State: sdk.HealthHealthy}
}
func (e *agentCapturingExecutor) Execute(ctx context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	if e.onExec != nil {
		e.onExec(ctx)
	}
	return sdk.DispatchResult{Executor: e.name, AgentName: req.AgentName, Output: "ok"}, nil
}

func TestVerifyTaskReviewGateThreeStateVerdictsAndOutbox(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	cfg := &config.Config{
		Preset: config.PresetTeam,
		Gate: config.GateConfig{
			Mode:           config.GateAuto,
			MaxHandoffHops: 8,
		},
		Roles: config.RolesConfig{Default: "coder"},
		Agents: map[string]config.AgentConfig{
			"coder":    {RoutePrefix: "/code"},
			"reviewer": {RoutePrefix: "/review"},
			"release":  {RoutePrefix: "/release"},
		},
		Executor: config.ExecutorConfig{Type: "echo"},
	}
	host, err := pluginhost.Load(cfg, sdk.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(cfg, st, host)
	tp := eng.BuiltinToolProvider()
	outbox := NewEffectRunner(st)

	task, err := st.CreateTask(ctx, "Enforce review gate verdict", "coder", store.TaskStatusOpen, "cli", "", "req-verdict-1")
	if err != nil {
		t.Fatal(err)
	}

	coderCtx := sdk.WithAgentName(ctx, "coder")
	revCtx := sdk.WithAgentName(ctx, "reviewer")

	if _, err := tp.CallTool(coderCtx, ToolNameTaskHandoff, `{"task_id":"`+task.ID+`","to_agent":"reviewer","summary":"impl v1","commit_sha":"sha-1","role":"implement"}`); err != nil {
		t.Fatal(err)
	}

	// 1. REQUEST_CHANGES via task__handoff -> recorded cleanly, VerifyTaskReviewGate rejects, Outbox drops (never unknown).
	resReqChg, err := tp.CallTool(revCtx, ToolNameTaskHandoff, `{"task_id":"`+task.ID+`","to_agent":"coder","summary":"add error handling","commit_sha":"sha-1","role":"review","verdict":"REQUEST_CHANGES"}`)
	if err != nil {
		t.Fatalf("REQUEST_CHANGES handoff failed: %v", err)
	}
	var outReqChg taskHandoffOutput
	if uErr := json.Unmarshal([]byte(resReqChg.Content), &outReqChg); uErr != nil {
		t.Fatal(uErr)
	}
	if !outReqChg.ReviewRecorded || !outReqChg.VerdictRecorded || outReqChg.Approved || outReqChg.Verdict != store.ReviewVerdictRequestChanges || outReqChg.ExecutionStatus != execStatusComplete {
		t.Fatalf("unexpected REQUEST_CHANGES output: %+v", outReqChg)
	}
	afterReqChg, err := st.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gateErr := VerifyTaskReviewGate(afterReqChg, "sha-1"); !errors.Is(gateErr, errcode.ErrGateBlocked) || !errors.Is(gateErr, errcode.ErrEffectRejected) {
		t.Fatalf("expected ErrGateBlocked+ErrEffectRejected for REQUEST_CHANGES, got %v", gateErr)
	}

	effReqChgOut, effReqChgErr := outbox.Run(ctx, "forge.create_pr", "pr-req-chg", nil, func(context.Context) (string, error) {
		if gErr := VerifyTaskReviewGate(afterReqChg, "sha-1"); gErr != nil {
			return "", gErr
		}
		return `{"pr":1}`, nil
	})
	if !errors.Is(effReqChgErr, errcode.ErrGateBlocked) || errors.Is(effReqChgErr, errcode.ErrEffectUncertain) {
		t.Fatalf("expected deterministic gate rejection (not uncertain), got %v", effReqChgErr)
	}
	if effReqChgOut.Effect.Status != store.EffectStatusDropped {
		t.Fatalf("expected Outbox status %q for REQUEST_CHANGES gate rejection, got %q", store.EffectStatusDropped, effReqChgOut.Effect.Status)
	}

	// 2. Record BLOCKED through RecordReviewVerdictWithOutbox -> Outbox succeeded as terminal business verdict (never unknown),
	//    while VerifyTaskReviewGate rejects and downstream push/PR Outbox drops (never unknown).
	verdictOut, effRecOut, recErr := RecordReviewVerdictWithOutbox(ctx, outbox, st, "rec-blocked-1", store.TaskHandoffRequest{
		TaskID:     task.ID,
		ActorAgent: "reviewer",
		ToAgent:    "coder",
		CommitSHA:  "sha-1",
		Verdict:    store.ReviewVerdictBlocked,
		Summary:    "missing migration rollback plan",
		MaxHops:    8,
	})
	if recErr != nil {
		t.Fatalf("RecordReviewVerdictWithOutbox(BLOCKED) returned error: %v", recErr)
	}
	if effRecOut.Effect.Status != store.EffectStatusSucceeded {
		t.Fatalf("expected Outbox status %q when recording terminal BLOCKED verdict, got %q", store.EffectStatusSucceeded, effRecOut.Effect.Status)
	}
	if !verdictOut.VerdictRecorded || verdictOut.Approved || verdictOut.Verdict != store.ReviewVerdictBlocked || verdictOut.ExecutionStatus != execStatusComplete {
		t.Fatalf("unexpected RecordReviewVerdictWithOutbox(BLOCKED) outcome: %+v", verdictOut)
	}
	if gateErr := VerifyTaskReviewGate(verdictOut.Task, "sha-1"); !errors.Is(gateErr, errcode.ErrGateBlocked) {
		t.Fatalf("expected ErrGateBlocked for BLOCKED verdict, got %v", gateErr)
	}
	effBlockedOut, effBlockedErr := outbox.Run(ctx, "forge.push_branch", "push-blocked", nil, func(context.Context) (string, error) {
		if gErr := VerifyTaskReviewGate(verdictOut.Task, "sha-1"); gErr != nil {
			return "", gErr
		}
		return `{"pushed":true}`, nil
	})
	if !errors.Is(effBlockedErr, errcode.ErrGateBlocked) || effBlockedOut.Effect.Status != store.EffectStatusDropped {
		t.Fatalf("expected Outbox dropped on BLOCKED gate rejection, got status=%q err=%v", effBlockedOut.Effect.Status, effBlockedErr)
	}

	// 3. Direct VerifyTaskReviewGate checks: empty verdict, self-review, ReviewSHA != HEAD, and valid APPROVE.
	if err := VerifyTaskReviewGate(store.Task{
		ID:            "T-direct-empty",
		CoderAgent:    "coder",
		ReviewedBy:    "reviewer",
		ReviewSHA:     "sha-1",
		ReviewVerdict: "",
	}, "sha-1"); !errors.Is(err, errcode.ErrGateBlocked) {
		t.Fatalf("expected empty ReviewVerdict to fail VerifyTaskReviewGate, got %v", err)
	}
	if err := VerifyTaskReviewGate(store.Task{
		ID:            "T-direct-self",
		CoderAgent:    "coder",
		ReviewedBy:    "coder",
		ReviewSHA:     "sha-1",
		ReviewVerdict: store.ReviewVerdictApprove,
	}, "sha-1"); !errors.Is(err, errcode.ErrGateBlocked) {
		t.Fatalf("expected self-review even with APPROVE to fail VerifyTaskReviewGate, got %v", err)
	}
	if err := VerifyTaskReviewGate(store.Task{
		ID:            "T-direct-mismatch",
		CoderAgent:    "coder",
		ReviewedBy:    "reviewer",
		ReviewSHA:     "sha-old",
		ReviewVerdict: store.ReviewVerdictApprove,
	}, "sha-new"); !errors.Is(err, errcode.ErrGateBlocked) {
		t.Fatalf("expected ReviewSHA != HEAD to fail VerifyTaskReviewGate, got %v", err)
	}

	// Self-review through RecordReviewVerdictWithOutbox -> Outbox dropped (never unknown).
	_, effSelfOut, selfErr := RecordReviewVerdictWithOutbox(ctx, outbox, st, "rec-self-1", store.TaskHandoffRequest{
		TaskID:     task.ID,
		ActorAgent: "coder",
		ToAgent:    "release",
		CommitSHA:  "sha-1",
		Verdict:    store.ReviewVerdictApprove,
		Summary:    "self approve attempt",
		MaxHops:    8,
	})
	if !errors.Is(selfErr, errcode.ErrGateBlocked) || effSelfOut.Effect.Status != store.EffectStatusDropped {
		t.Fatalf("expected self-review in Outbox to drop deterministically, got status=%q err=%v", effSelfOut.Effect.Status, selfErr)
	}

	// Distinct APPROVE on sha-1 -> VerifyTaskReviewGate passes!
	resApprove, err := tp.CallTool(revCtx, ToolNameTaskHandoff, `{"task_id":"`+task.ID+`","to_agent":"release","summary":"LGTM","commit_sha":"sha-1","role":"review","verdict":"APPROVE"}`)
	if err != nil {
		t.Fatal(err)
	}
	var outApprove taskHandoffOutput
	if uErr := json.Unmarshal([]byte(resApprove.Content), &outApprove); uErr != nil {
		t.Fatal(uErr)
	}
	if !outApprove.Approved || !outApprove.VerdictRecorded || outApprove.Verdict != store.ReviewVerdictApprove {
		t.Fatalf("expected approved=true output, got %+v", outApprove)
	}
	afterApprove, err := st.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyTaskReviewGate(afterApprove, "sha-1"); err != nil {
		t.Fatalf("expected VerifyTaskReviewGate to pass on APPROVE + distinct reviewer + matching SHA, got %v", err)
	}

	// Confirm unknown Outbox count is 0 across the entire lifecycle.
	unknowns, err := st.ListEffects(ctx, store.EffectStatusUnknown, 50)
	if err != nil || len(unknowns) != 0 {
		t.Fatalf("expected 0 unknown Outbox effects, got %+v err=%v", unknowns, err)
	}
}

func TestClassifyReviewRiskTier(t *testing.T) {
	low := ClassifyReviewRiskTier([]string{"README.md", "docs/architecture.md", "notes.txt"})
	if low.RiskTier != ReviewRiskLow || low.ReasoningEffort != "medium" || len(low.MatchedHighRisk) != 0 {
		t.Fatalf("expected low risk tier for docs-only paths, got %+v", low)
	}

	high := ClassifyReviewRiskTier([]string{"internal/builtin/echo.go", "docs/guide.md"})
	if high.RiskTier != ReviewRiskHigh || high.ReasoningEffort != ReviewRiskHigh || len(high.MatchedHighRisk) != 0 {
		t.Fatalf("expected high risk tier for normal code paths, got %+v", high)
	}

	xhigh := ClassifyReviewRiskTier([]string{"README.md", "internal/store/sql/migrations/008_review_verdict.sql"})
	if xhigh.RiskTier != ReviewRiskXHigh || xhigh.ReasoningEffort != ReviewRiskXHigh || len(xhigh.MatchedHighRisk) != 1 {
		t.Fatalf("expected xhigh risk tier for migration path, got %+v", xhigh)
	}

	xhighAuth := ClassifyReviewRiskTier([]string{"internal/kernel/handoff.go"})
	if xhighAuth.RiskTier != ReviewRiskXHigh {
		t.Fatalf("expected xhigh risk tier for handoff.go, got %+v", xhighAuth)
	}
}

func TestInspectBareGitDiffReview(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	bareRepo := filepath.Join(tmp, "origin.git")
	workClone := filepath.Join(tmp, "seed")

	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(gitutil.CleanGitEnv(os.Environ()),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s failed: %v (%s)", args, dir, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	if err := os.MkdirAll(bareRepo, 0o750); err != nil {
		t.Fatal(err)
	}
	runGit(bareRepo, "init", "--bare", "-b", "main")
	if out, err := exec.Command("git", "clone", bareRepo, workClone).CombinedOutput(); err != nil {
		t.Fatalf("git clone failed: %v (%s)", err, string(out))
	}

	if err := os.WriteFile(filepath.Join(workClone, "README.md"), []byte("# XTwin\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(workClone, "checkout", "-B", "main")
	runGit(workClone, "add", "README.md")
	runGit(workClone, "commit", "-m", "chore: initial main")
	runGit(workClone, "push", "-u", "origin", "main")

	// Branch 1: docs-only -> low risk.
	runGit(workClone, "checkout", "-b", "agent/docs/t-001-readme", "main")
	if err := os.MkdirAll(filepath.Join(workClone, "docs"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workClone, "docs", "runbook.md"), []byte("Runbook steps\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(workClone, "add", "docs/runbook.md")
	runGit(workClone, "commit", "-m", "docs: add runbook")
	runGit(workClone, "push", "-u", "origin", "agent/docs/t-001-readme")

	docsReview, err := InspectBareGitDiffReview(ctx, bareRepo, "main", "agent/docs/t-001-readme", 0)
	if err != nil {
		t.Fatalf("InspectBareGitDiffReview(docs) failed: %v", err)
	}
	if docsReview.Risk.RiskTier != ReviewRiskLow || len(docsReview.Commits) != 1 || len(docsReview.ChangedFiles) != 1 ||
		docsReview.ChangedFiles[0] != "docs/runbook.md" || !strings.Contains(docsReview.DiffPatch, "+Runbook steps") {
		t.Fatalf("unexpected bare-git docs review result: %+v", docsReview)
	}

	// Branch 2: high-risk migration SQL -> xhigh risk, zero checkout in bareRepo.
	runGit(workClone, "checkout", "-b", "agent/feat/t-002-schema", "main")
	if err := os.MkdirAll(filepath.Join(workClone, "migrations"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workClone, "migrations", "001_init.sql"), []byte("CREATE TABLE t (id TEXT);\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(workClone, "add", "migrations/001_init.sql")
	runGit(workClone, "commit", "-m", "feat: add migration")
	runGit(workClone, "push", "-u", "origin", "agent/feat/t-002-schema")

	migReview, err := InspectBareGitDiffReview(ctx, bareRepo, "main", "agent/feat/t-002-schema", 0)
	if err != nil {
		t.Fatalf("InspectBareGitDiffReview(migration) failed: %v", err)
	}
	if migReview.Risk.RiskTier != ReviewRiskXHigh || len(migReview.Risk.MatchedHighRisk) != 1 ||
		!strings.Contains(migReview.DiffPatch, "CREATE TABLE t") {
		t.Fatalf("expected xhigh risk and diff patch from bare repo, got %+v", migReview)
	}

	// Confirm bareRepo remained pure bare with zero working tree files checked out.
	if _, statErr := os.Stat(filepath.Join(bareRepo, "migrations")); !os.IsNotExist(statErr) {
		t.Fatalf("expected bareRepo to remain zero-checkout, got statErr=%v", statErr)
	}

	// Reject option injection refs and dangerous bare repo config.
	if _, injErr := InspectBareGitDiffReview(ctx, bareRepo, "--upload-pack=evil", "main", 0); !errors.Is(injErr, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid on option-like ref, got %v", injErr)
	}
	if _, rangeErr := InspectBareGitDiffReview(ctx, bareRepo, "main..other", "main", 0); !errors.Is(rangeErr, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid on range injection ref, got %v", rangeErr)
	}
	cfgBytes, readErr := os.ReadFile(filepath.Join(bareRepo, "config"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	if writeErr := os.WriteFile(filepath.Join(bareRepo, "config"), append(cfgBytes, []byte("\n[core]\n\tfsmonitor = evil-cmd\n")...), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	if _, secErr := InspectBareGitDiffReview(ctx, bareRepo, "main", "agent/docs/t-001-readme", 0); !errors.Is(secErr, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk on poisoned bare config, got %v", secErr)
	}
}
