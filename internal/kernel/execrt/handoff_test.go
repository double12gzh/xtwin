package execrt

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/gitutil"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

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

func TestCallerTokenAntiSpoofAndSoloTaskBinding(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := store.Open(ctx, dataDir, "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	// 1. EnsureDispatchTask binds a store.Task even when isolate_worktree is disabled (meta["task_id"] == "").
	meta := map[string]string{}
	bound, err := EnsureDispatchTask(ctx, st, "coder", "Fix solo mode timeout", "cli", "req-bind-1", meta)
	if err != nil {
		t.Fatalf("EnsureDispatchTask failed: %v", err)
	}
	if bound.ID == "" || meta[sdk.MetaKeyTaskID] != bound.ID || bound.AgentName != "coder" {
		t.Fatalf("unexpected bound task: task=%+v meta=%+v", bound, meta)
	}
	reused, err := EnsureDispatchTask(ctx, st, "coder", "Should reuse", "cli", "req-bind-2", meta)
	if err != nil || reused.ID != bound.ID {
		t.Fatalf("expected EnsureDispatchTask to reuse %s, got %+v err=%v", bound.ID, reused, err)
	}

	// 2. Mint and verify HMAC-signed caller tokens (accept valid, reject expired/wrong-key/tampered).
	key, err := ResolveCallerHMACKey(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	coderTok, err := MintCallerToken(key, "coder", bound.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	claims, err := VerifyCallerToken(key, coderTok, time.Now().UTC())
	if err != nil || claims.AgentName != "coder" || claims.TaskID != bound.ID {
		t.Fatalf("VerifyCallerToken failed: claims=%+v err=%v", claims, err)
	}
	if _, badKeyErr := VerifyCallerToken([]byte("wrong-hmac-key-0123456789abcdef0"), coderTok, time.Now().UTC()); !errors.Is(badKeyErr, errcode.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized on mismatched HMAC key, got %v", badKeyErr)
	}
	if _, expErr := VerifyCallerToken(key, coderTok, time.Now().UTC().Add(2*time.Hour)); !errors.Is(expErr, errcode.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized on expired token, got %v", expErr)
	}

	// 3. task__handoff rejects caller_agent spoofing when HMAC token mismatches or is absent.
	tp := NewTaskHandoffToolProvider(st, st, 8)
	tp.SetDataDir(dataDir)

	// Coder implements and hands off to reviewer with valid coder token.
	if _, err := tp.CallTool(WithCallerToken(ctx, coderTok), ToolNameTaskHandoff, `{"task_id":"`+bound.ID+`","to_agent":"reviewer","summary":"impl done","commit_sha":"sha-solo-1","role":"implement","caller_agent":"coder"}`); err != nil {
		t.Fatalf("valid coder implement handoff failed: %v", err)
	}

	// Coder attempts to spoof caller_agent="reviewer" using coderTok -> MUST be rejected!
	if _, spoofErr := tp.CallTool(WithCallerToken(ctx, coderTok), ToolNameTaskHandoff, `{"task_id":"`+bound.ID+`","to_agent":"release","summary":"spoofed lgtm","commit_sha":"sha-solo-1","role":"review","caller_agent":"reviewer"}`); !errors.Is(spoofErr, errcode.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized when caller_agent mismatches HMAC token, got %v", spoofErr)
	}

	// Subprocess passes caller_agent="reviewer" with NO token -> MUST be rejected!
	if _, noTokErr := tp.CallTool(ctx, ToolNameTaskHandoff, `{"task_id":"`+bound.ID+`","to_agent":"release","summary":"unsigned spoof","commit_sha":"sha-solo-1","role":"review","caller_agent":"reviewer"}`); !errors.Is(noTokErr, errcode.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized when caller_agent lacks signed token, got %v", noTokErr)
	}

	// Distinct reviewer with valid reviewer token succeeds and satisfies VerifyTaskReviewGate!
	revTok, err := MintCallerToken(key, "reviewer", bound.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	resRev, err := tp.CallTool(WithCallerToken(ctx, revTok), ToolNameTaskHandoff, `{"task_id":"`+bound.ID+`","to_agent":"release","summary":"verified","commit_sha":"sha-solo-1","role":"review","verdict":"APPROVE","caller_agent":"reviewer"}`)
	if err != nil || !strings.Contains(resRev.Content, `"review_recorded":true`) {
		t.Fatalf("expected valid reviewer handoff to succeed, got res=%+v err=%v", resRev, err)
	}
	afterRev, err := st.GetTask(ctx, bound.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyTaskReviewGate(afterRev, "sha-solo-1"); err != nil {
		t.Fatalf("VerifyTaskReviewGate failed after valid signed review: %v", err)
	}
}

func TestLocalTaskHandoffReceiptAndAsyncWakeup(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	task, err := st.CreateTask(ctx, "Async wakeup test", "coder", store.TaskStatusInProgress, "cli", "", "req-wake-1")
	if err != nil {
		t.Fatal(err)
	}

	// 1. With SetWakeupFunc: persistent Effect receipt + asynchronous to_agent wakeup.
	tpAsync := NewTaskHandoffToolProvider(st, st, 8)
	var (
		mu       sync.Mutex
		woken    []HandoffDispatchReceipt
		wakeDone = make(chan struct{}, 1)
	)
	tpAsync.SetWakeupFunc(func(_ context.Context, receipt HandoffDispatchReceipt) error {
		mu.Lock()
		woken = append(woken, receipt)
		mu.Unlock()
		wakeDone <- struct{}{}
		return nil
	})

	res1, err := tpAsync.CallTool(sdk.WithAgentName(ctx, "coder"), ToolNameTaskHandoff, `{"task_id":"`+task.ID+`","to_agent":"reviewer","summary":"ready for review","commit_sha":"sha-w1","role":"implement"}`)
	if err != nil {
		t.Fatalf("async handoff CallTool failed: %v", err)
	}
	var out1 TaskHandoffOutput
	if uErr := json.Unmarshal([]byte(res1.Content), &out1); uErr != nil {
		t.Fatal(uErr)
	}
	if out1.ReceiptID == "" || out1.WakeupMode != "async" {
		t.Fatalf("expected persistent ReceiptID and WakeupMode=async, got %+v", out1)
	}
	select {
	case <-wakeDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for async to_agent wakeup")
	}
	tpAsync.WaitWakeups()

	mu.Lock()
	if len(woken) != 1 || woken[0].ToAgent != "reviewer" || woken[0].ReceiptID != out1.ReceiptID || woken[0].TaskID != task.ID {
		mu.Unlock()
		t.Fatalf("unexpected async wakeup receipt: %+v", woken)
	}
	mu.Unlock()

	eff, err := st.GetEffect(ctx, out1.ReceiptID)
	if err != nil || eff.Status != store.EffectStatusSucceeded || eff.EffectKind != "task.handoff_dispatch" {
		t.Fatalf("expected persisted succeeded handoff dispatch effect receipt, got eff=%+v err=%v", eff, err)
	}

	// 2. Without SetWakeupFunc (subprocess fallback): persists Effect receipt + ScheduledAction wakeup.
	tpSched := NewTaskHandoffToolProvider(st, st, 8)
	res2, err := tpSched.CallTool(sdk.WithAgentName(ctx, "reviewer"), ToolNameTaskHandoff, `{"task_id":"`+task.ID+`","to_agent":"release","summary":"approved","commit_sha":"sha-w1","role":"review","verdict":"APPROVE"}`)
	if err != nil {
		t.Fatalf("scheduled fallback handoff failed: %v", err)
	}
	var out2 TaskHandoffOutput
	if uErr := json.Unmarshal([]byte(res2.Content), &out2); uErr != nil {
		t.Fatal(uErr)
	}
	if out2.ReceiptID == "" || out2.WakeupMode != "scheduled" || out2.WakeupActionID == "" {
		t.Fatalf("expected scheduled fallback receipt and action ID, got %+v", out2)
	}
	act, err := st.GetScheduledAction(ctx, out2.WakeupActionID)
	if err != nil || act.TargetAgent != "release" || act.Status != store.ScheduledActionStatusPending {
		t.Fatalf("expected pending scheduled wakeup action for release, got act=%+v err=%v", act, err)
	}
}
