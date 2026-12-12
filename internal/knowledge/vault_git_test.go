package knowledge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type testStoreEffectExecutor struct {
	st    *store.Store
	mu    sync.Mutex
	calls int
}

func (e *testStoreEffectExecutor) RunEffect(
	ctx context.Context,
	kind, idempotencyKey string,
	payload any,
	fn func(context.Context) (string, error),
) (string, bool, error) {
	rawPayload, _ := json.Marshal(payload)
	eff, cached, err := e.st.ReserveEffect(ctx, kind, idempotencyKey, string(rawPayload), 1, false)
	if err != nil {
		return eff.ResultJSON, false, err
	}
	if cached {
		return eff.ResultJSON, true, nil
	}

	e.mu.Lock()
	e.calls++
	e.mu.Unlock()

	resJSON, fnErr := fn(ctx)
	if fnErr != nil {
		status := store.EffectStatusUnknown
		if errors.Is(fnErr, errcode.ErrEffectRejected) {
			status = store.EffectStatusDropped
		}
		_, _ = e.st.FinalizeEffect(ctx, eff.ID, status, fmt.Sprintf(`{"error":%q}`, fnErr.Error()))
		return "", false, fnErr
	}
	if strings.TrimSpace(resJSON) == "" {
		resJSON = "{}"
	}
	fin, finErr := e.st.FinalizeEffect(ctx, eff.ID, store.EffectStatusSucceeded, resJSON)
	if finErr != nil {
		return "", false, finErr
	}
	return fin.ResultJSON, false, nil
}

type mockGitForge struct {
	mu          sync.Mutex
	kind        string
	openPRs     []sdk.PRSummary
	createdPRs  []sdk.CreatePRRequest
	nextPRNum   int
	createCalls int
}

func (f *mockGitForge) Name() string {
	if f.kind == "" {
		return "gitlab"
	}
	return f.kind
}

func (f *mockGitForge) ListPRs(_ context.Context, owner, repo, state string, _ int) ([]sdk.PRSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []sdk.PRSummary
	for _, pr := range f.openPRs {
		if pr.Owner == owner && pr.Repo == repo && (state == "" || pr.State == state) {
			out = append(out, pr)
		}
	}
	return out, nil
}

func (f *mockGitForge) GetPR(_ context.Context, owner, repo string, number int) (sdk.PRSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, pr := range f.openPRs {
		if pr.Owner == owner && pr.Repo == repo && pr.Number == number {
			return pr, nil
		}
	}
	return sdk.PRSummary{}, errcode.ErrTaskNotFound
}

func (f *mockGitForge) CreatePR(_ context.Context, req sdk.CreatePRRequest) (sdk.PRSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createCalls++
	f.nextPRNum++
	f.createdPRs = append(f.createdPRs, req)
	pr := sdk.PRSummary{
		Forge:   f.Name(),
		Owner:   req.Owner,
		Repo:    req.Repo,
		Number:  f.nextPRNum,
		Title:   req.Title,
		State:   "open",
		Head:    req.Head,
		Base:    req.Base,
		HTMLURL: fmt.Sprintf("https://forge.example.com/%s/%s/-/merge_requests/%d", req.Owner, req.Repo, f.nextPRNum),
	}
	f.openPRs = append(f.openPRs, pr)
	return pr, nil
}

func (f *mockGitForge) ListComments(_ context.Context, _ string, _ string, _ int) ([]sdk.PRComment, error) {
	return nil, nil
}

func (f *mockGitForge) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: f.Name(), Kind: "forge", State: sdk.HealthHealthy}
}

func setHeadlessGitEnvForTest(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
}

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "core.hooksPath=/dev/null"}, args...)...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Stdin = nil
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\noutput:\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func setupBareRepoWithInitialCommit(t *testing.T, initialFiles map[string]string) (bareDir, workDir, initialSHA string) {
	t.Helper()
	setHeadlessGitEnvForTest(t)

	root := t.TempDir()
	bareDir = filepath.Join(root, "remote.git")
	workDir = filepath.Join(root, "seed")

	runTestGit(t, "", "init", "--bare", "--initial-branch=main", bareDir)
	runTestGit(t, "", "clone", bareDir, workDir)
	for rel, content := range initialFiles {
		dst := filepath.Join(workDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runTestGit(t, workDir, "add", "-A")
	runTestGit(t, workDir, "-c", "commit.gpgsign=false", "-c", "user.name=Seed", "-c", "user.email=seed@example.com", "commit", "-m", "initial kb seed")
	runTestGit(t, workDir, "push", "origin", "HEAD:refs/heads/main")
	initialSHA = runTestGit(t, workDir, "rev-parse", "HEAD")
	return bareDir, workDir, initialSHA
}

func pushUpstreamCommit(t *testing.T, seedDir string, files map[string]string, message string) string {
	t.Helper()
	runTestGit(t, seedDir, "fetch", "origin", "main")
	runTestGit(t, seedDir, "reset", "--hard", "origin/main")
	for rel, content := range files {
		dst := filepath.Join(seedDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runTestGit(t, seedDir, "add", "-A")
	runTestGit(t, seedDir, "-c", "commit.gpgsign=false", "-c", "user.name=Upstream", "-c", "user.email=upstream@example.com", "commit", "-m", message)
	runTestGit(t, seedDir, "push", "origin", "HEAD:refs/heads/main")
	return runTestGit(t, seedDir, "rev-parse", "HEAD")
}

func TestGitVault_InboundSyncDiffCursorsAndSameSecondCommits(t *testing.T) {
	ctx := context.Background()
	bareDir, seedDir, initSHA := setupBareRepoWithInitialCommit(t, map[string]string{
		"01-Notes/handbook.md": "---\ntitle: Team Handbook\nstatus: published\n---\nInitial handbook content.\n",
	})

	ws := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(ws, "data"), "KB", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	vaultCfg := config.VaultConfig{
		ID:               "team",
		Mode:             config.VaultModeGit,
		GitRemoteURL:     "file://" + bareDir,
		GitDefaultBranch: "main",
		GitWriteStrategy: config.GitWritePRBranch,
		DraftsDir:        "00-Drafts",
		PublishedDir:     "01-Notes",
	}
	vaults, cfgMap, err := BuildVaults(
		config.KnowledgeConfig{Enabled: true, Vaults: []config.VaultConfig{vaultCfg}},
		WithGitStore(st),
		WithGitDataDir(filepath.Join(ws, "data")),
	)
	if err != nil || len(vaults) != 1 || cfgMap["team"].Mode != config.VaultModeGit {
		t.Fatalf("BuildVaults failed: vaults=%d cfgMap=%#v err=%v", len(vaults), cfgMap, err)
	}
	gv, ok := vaults[0].(*GitVault)
	if !ok {
		t.Fatalf("expected *GitVault, got %T", vaults[0])
	}

	// Uncloned state reports HealthWarning.
	if rep := gv.Health(ctx); rep.State != sdk.HealthWarning {
		t.Fatalf("expected HealthWarning before clone, got %+v", rep)
	}

	syncer := NewSyncer(st)
	stats1, err := syncer.SyncVault(ctx, gv, false)
	if err != nil {
		t.Fatalf("first SyncVault failed: %v", err)
	}
	if stats1.Indexed != 1 {
		t.Fatalf("expected 1 indexed note, got %+v", stats1)
	}
	if rep := gv.Health(ctx); rep.State != sdk.HealthHealthy {
		t.Fatalf("expected HealthHealthy after clone, got %+v", rep)
	}

	cursor1, found, err := gv.lookupGitCursor(ctx)
	if err != nil || !found || cursor1.CursorID != initSHA {
		t.Fatalf("expected sync_cursor %q, got found=%v cursor=%+v err=%v", initSHA, found, cursor1, err)
	}

	// Untracked local draft inside 00-Drafts/ must survive inbound syncs.
	localDraftAbs := filepath.Join(gv.absRoot, "00-Drafts", "local-unpushed.md")
	if err := atomicWriteFile(localDraftAbs, []byte("---\ntitle: Local Draft\nstatus: draft\n---\nUntracked draft.\n")); err != nil {
		t.Fatal(err)
	}

	// Push two rapid same-second commits upstream and verify monotonic cursor always advances to the latest SHA.
	sha2 := pushUpstreamCommit(t, seedDir, map[string]string{
		"01-Notes/update-1.md": "---\ntitle: Update 1\nstatus: published\n---\nFirst upstream update.\n",
	}, "upstream update 1")
	prepState, err := gv.PrepareInboundSync(ctx, false)
	if err != nil {
		t.Fatalf("PrepareInboundSync failed: %v", err)
	}
	if prepState.PreviousCommit != initSHA || prepState.RemoteCommit != sha2 {
		t.Fatalf("unexpected inbound sync state: %+v (init=%s sha2=%s)", prepState, initSHA, sha2)
	}
	if len(prepState.ChangedFiles) != 1 || prepState.ChangedFiles[0] != "01-Notes/update-1.md" {
		t.Fatalf("expected changed file 01-Notes/update-1.md from git diff, got %#v", prepState.ChangedFiles)
	}
	if err := gv.CommitInboundSync(ctx, prepState); err != nil {
		t.Fatalf("CommitInboundSync failed: %v", err)
	}

	sha3 := pushUpstreamCommit(t, seedDir, map[string]string{
		"01-Notes/update-2.md": "---\ntitle: Update 2\nstatus: published\n---\nSecond upstream update.\n",
	}, "upstream update 2")
	stats3, err := syncer.SyncVault(ctx, gv, false)
	if err != nil {
		t.Fatalf("second SyncVault failed: %v", err)
	}
	if stats3.Scanned != 4 || stats3.Indexed != 3 || stats3.Skipped != 1 {
		t.Fatalf("expected 4 scanned, 3 new notes indexed (2 upstream + 1 local draft), 1 skipped, got %+v", stats3)
	}
	cursor3, found, err := gv.lookupGitCursor(ctx)
	if err != nil || !found || cursor3.CursorID != sha3 {
		t.Fatalf("expected sync_cursor updated to sha3=%q even in same second, got %+v (err=%v)", sha3, cursor3, err)
	}
	if _, statErr := os.Stat(localDraftAbs); statErr != nil {
		t.Fatalf("expected untracked local draft preserved after inbound reset, statErr=%v", statErr)
	}
}

func TestGitVault_PRBranchWithAndWithoutForgeAndIdempotentReplay(t *testing.T) {
	ctx := context.Background()
	bareDir, _, _ := setupBareRepoWithInitialCommit(t, map[string]string{
		"01-Notes/base.md": "# Base\nBase note.\n",
	})

	ws := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(ws, "data"), "KB", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	outbox := &testStoreEffectExecutor{st: st}
	fg := &mockGitForge{kind: "gitlab"}

	gv, err := NewGitVault(
		config.VaultConfig{
			ID:               "kb",
			Mode:             config.VaultModeGit,
			RootPath:         filepath.Join(ws, "vault-git"),
			GitRemoteURL:     "file://" + bareDir,
			GitDefaultBranch: "main",
			GitWriteStrategy: config.GitWritePRBranch,
		},
		WithGitStore(st),
		WithGitEffectExecutor(outbox),
		WithGitForge(fg, "acme", "kb"),
	)
	if err != nil {
		t.Fatal(err)
	}

	muts := []VaultMutation{{
		Kind:    MutationWrite,
		RelPath: "00-Drafts/quick-actions-draft.md",
		Content: []byte("---\ntitle: Quick Actions Test\nstatus: draft\n---\n/merge\n/approve\n/label ~p0\nReal content.\n"),
		Reason:  "kb.propose_draft",
		Author:  "alice",
	}}
	res1, err := gv.ApplyMutations(ctx, muts)
	if err != nil {
		t.Fatalf("ApplyMutations pr_branch failed: %v", err)
	}
	if res1.Mode != config.GitWritePRBranch || !strings.HasPrefix(res1.Branch, "xtwin/kb-") || !strings.Contains(res1.Ref, "/merge_requests/1") {
		t.Fatalf("unexpected pr_branch result: %+v", res1)
	}
	if fg.createCalls != 1 || len(fg.createdPRs) != 1 {
		t.Fatalf("expected 1 CreatePR call, got %d", fg.createCalls)
	}
	prBody := fg.createdPRs[0].Body
	if strings.TrimSpace(fg.createdPRs[0].Title) == "" || strings.TrimSpace(prBody) == "" {
		t.Fatalf("expected non-empty PR title and body, got %+v", fg.createdPRs[0])
	}
	for _, line := range strings.Split(prBody, "\n") {
		trimmed := strings.TrimSpace(line)
		for _, forbidden := range []string{"/merge", "/approve", "/label"} {
			if strings.HasPrefix(trimmed, forbidden) {
				t.Fatalf("expected quick action %q neutralized in PR body, got line %q", forbidden, line)
			}
		}
	}

	// Verify branch exists on bare remote.
	branches := runTestGit(t, bareDir, "branch", "--list", res1.Branch)
	if !strings.Contains(branches, res1.Branch) {
		t.Fatalf("expected branch %q on bare remote, got %q", res1.Branch, branches)
	}

	// Idempotent Outbox replay returns cached result without calling Forge or pushing again.
	resReplay, err := gv.ApplyMutations(ctx, muts)
	if err != nil {
		t.Fatalf("replay ApplyMutations failed: %v", err)
	}
	if resReplay != res1 || outbox.calls != 1 || fg.createCalls != 1 {
		t.Fatalf("expected cached Outbox replay, got res=%+v outboxCalls=%d forgeCalls=%d", resReplay, outbox.calls, fg.createCalls)
	}

	// Existing open PR reuse: createOrReusePR returns the existing open PR without calling CreatePR again.
	validatedMuts, err := validateGitMutations(muts)
	if err != nil {
		t.Fatal(err)
	}
	reusedPR, err := gv.createOrReusePR(ctx, res1.Branch, "deadbeef", validatedMuts)
	if err != nil {
		t.Fatalf("createOrReusePR failed: %v", err)
	}
	if reusedPR.HTMLURL != res1.Ref || fg.createCalls != 1 {
		t.Fatalf("expected existing PR %q reused without extra CreatePR call, got pr=%+v createCalls=%d", res1.Ref, reusedPR, fg.createCalls)
	}

	// Fallback when Forge is nil still pushes xtwin/kb-* branch and returns commit SHA.
	gvNoForge, err := NewGitVault(
		config.VaultConfig{
			ID:               "kb-noforge",
			Mode:             config.VaultModeGit,
			RootPath:         filepath.Join(ws, "vault-git-noforge"),
			GitRemoteURL:     "file://" + bareDir,
			GitDefaultBranch: "main",
			GitWriteStrategy: config.GitWritePRBranch,
		},
		WithGitStore(st),
		WithGitEffectExecutor(outbox),
	)
	if err != nil {
		t.Fatal(err)
	}
	resNoForge, err := gvNoForge.ApplyMutations(ctx, []VaultMutation{{
		Kind:    MutationWrite,
		RelPath: "01-Notes/no-forge.md",
		Content: []byte("# No Forge\nOK\n"),
		Reason:  "kb.note",
	}})
	if err != nil {
		t.Fatalf("ApplyMutations without Forge failed: %v", err)
	}
	if resNoForge.Mode != config.GitWritePRBranch || !strings.HasPrefix(resNoForge.Branch, "xtwin/kb-") || resNoForge.Ref == "" {
		t.Fatalf("unexpected no-forge pr_branch result: %+v", resNoForge)
	}
}

func TestGitVault_DirectPushSuccessAndConflictFallbackWithoutForce(t *testing.T) {
	ctx := context.Background()
	bareDir, seedDir, _ := setupBareRepoWithInitialCommit(t, map[string]string{
		"01-Notes/base.md": "# Base\nInitial\n",
	})

	ws := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(ws, "data"), "KB", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	outbox := &testStoreEffectExecutor{st: st}
	fg := &mockGitForge{kind: "github"}

	gv, err := NewGitVault(
		config.VaultConfig{
			ID:               "direct",
			Mode:             config.VaultModeGit,
			RootPath:         filepath.Join(ws, "vault-direct"),
			GitRemoteURL:     "file://" + bareDir,
			GitDefaultBranch: "main",
			GitWriteStrategy: config.GitWriteDirectPush,
		},
		WithGitStore(st),
		WithGitEffectExecutor(outbox),
		WithGitForge(fg, "acme", "kb"),
	)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Clean direct_push succeeds directly on main.
	resDirect, err := gv.ApplyMutations(ctx, []VaultMutation{{
		Kind:    MutationWrite,
		RelPath: "01-Notes/direct-ok.md",
		Content: []byte("# Direct OK\nLanded on main.\n"),
		Reason:  "kb.direct",
	}})
	if err != nil {
		t.Fatalf("direct_push failed: %v", err)
	}
	if resDirect.Mode != config.GitWriteDirectPush || resDirect.Branch != "main" || resDirect.Ref == "" {
		t.Fatalf("unexpected direct_push result: %+v", resDirect)
	}
	mainContent := runTestGit(t, bareDir, "show", "main:01-Notes/direct-ok.md")
	if !strings.Contains(mainContent, "Landed on main.") {
		t.Fatalf("expected direct-ok.md on bare main, got %q", mainContent)
	}

	// 2. Wrap git in PATH so pushes to main suffer concurrent non-fast-forward conflicts on all 3 attempts.
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(ws, "bin")
	if err := os.MkdirAll(binDir, 0o750); err != nil {
		t.Fatal(err)
	}
	pushLog := filepath.Join(ws, "push.log")
	counterFile := filepath.Join(ws, "conflict-counter.txt")
	wrapperScript := fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
REAL_GIT=%q
SEED_DIR=%q
PUSH_LOG=%q
COUNTER_FILE=%q

is_push=0
is_pr_branch=0
for arg in "$@"; do
  if [[ "$arg" == "push" ]]; then
    is_push=1
  fi
  if [[ "$arg" == *"xtwin/kb-"* ]]; then
    is_pr_branch=1
  fi
done

if [[ "$is_push" == "1" ]]; then
  echo "$*" >> "$PUSH_LOG"
  if [[ "$is_pr_branch" == "0" ]]; then
    n=0
    if [[ -f "$COUNTER_FILE" ]]; then
      n=$(cat "$COUNTER_FILE")
    fi
    n=$((n + 1))
    echo "$n" > "$COUNTER_FILE"
    (
      cd "$SEED_DIR"
      "$REAL_GIT" -c core.hooksPath=/dev/null fetch origin main >/dev/null 2>&1
      "$REAL_GIT" -c core.hooksPath=/dev/null reset --hard origin/main >/dev/null 2>&1
      echo "conflict-$n" >> "01-Notes/concurrent-$n.md"
      "$REAL_GIT" -c core.hooksPath=/dev/null add -A
      "$REAL_GIT" -c core.hooksPath=/dev/null -c commit.gpgsign=false -c user.name=Racer -c user.email=racer@example.com commit -m "concurrent-$n" >/dev/null 2>&1
      "$REAL_GIT" -c core.hooksPath=/dev/null push origin HEAD:refs/heads/main >/dev/null 2>&1
    )
  fi
fi

exec "$REAL_GIT" "$@"
`, realGit, seedDir, pushLog, counterFile)
	wrapperPath := filepath.Join(binDir, "git")
	if err := os.WriteFile(wrapperPath, []byte(wrapperScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	resFallback, err := gv.ApplyMutations(ctx, []VaultMutation{{
		Kind:    MutationWrite,
		RelPath: "01-Notes/fallback-note.md",
		Content: []byte("# Fallback Note\nShould land on pr_branch.\n"),
		Reason:  "kb.conflict_fallback",
	}})
	if err != nil {
		t.Fatalf("direct_push conflict fallback failed: %v", err)
	}
	if resFallback.Mode != config.GitWritePRBranch || !strings.HasPrefix(resFallback.Branch, "xtwin/kb-") || fg.createCalls != 1 {
		t.Fatalf("expected fallback to pr_branch with 1 PR created, got res=%+v createCalls=%d", resFallback, fg.createCalls)
	}

	logBytes, err := os.ReadFile(pushLog)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(logBytes)), "\n")
	if len(lines) != 4 { // 3 conflicted main pushes + 1 pr_branch push
		t.Fatalf("expected 4 push invocations (3 main + 1 pr_branch), got %d:\n%s", len(lines), string(logBytes))
	}
	for _, line := range lines {
		fields := strings.Fields(line)
		for _, tok := range fields {
			if tok == "--force" || tok == "-f" || strings.HasPrefix(tok, "+") {
				t.Fatalf("FORBIDDEN force push flag/refspec detected in %q", line)
			}
		}
	}
}

func TestGitVault_ReadonlySandboxForceGuardDeepLinkAndGovernFlow(t *testing.T) {
	ctx := context.Background()
	bareDir, _, initSHA := setupBareRepoWithInitialCommit(t, map[string]string{
		"01-Notes/readonly.md": "---\ntitle: Readonly\nstatus: published\n---\nLocked.\n",
	})

	ws := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(ws, "data"), "KB", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	outbox := &testStoreEffectExecutor{st: st}

	// 1. Readonly strategy immediately rejects mutations with ErrEffectRejected and creates zero effects.
	roVault, err := NewGitVault(
		config.VaultConfig{
			ID:               "ro",
			Mode:             config.VaultModeGit,
			RootPath:         filepath.Join(ws, "vault-ro"),
			GitRemoteURL:     "file://" + bareDir,
			GitDefaultBranch: "main",
			GitWriteStrategy: config.GitWriteReadonly,
		},
		WithGitStore(st),
		WithGitEffectExecutor(outbox),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := roVault.ApplyMutations(ctx, []VaultMutation{{
		Kind:    MutationWrite,
		RelPath: "01-Notes/should-fail.md",
		Content: []byte("nope"),
	}}); !errors.Is(err, errcode.ErrEffectRejected) {
		t.Fatalf("expected ErrEffectRejected on readonly vault, got %v", err)
	}
	if outbox.calls != 0 {
		t.Fatalf("expected zero Outbox calls on readonly rejection, got %d", outbox.calls)
	}
	headAfterRO := runTestGit(t, bareDir, "rev-parse", "main")
	if headAfterRO != initSHA {
		t.Fatalf("expected bare main HEAD unchanged (%s), got %s", initSHA, headAfterRO)
	}

	// 2. Physical push guard forbids --force, -f, and + refspecs.
	for _, badArgs := range [][]string{
		{"push", "--force", "origin", "HEAD:refs/heads/main"},
		{"push", "-f", "origin", "HEAD:refs/heads/main"},
		{"push", "origin", "+HEAD:refs/heads/main"},
		{"-c", "core.hooksPath=/dev/null", "push", "--force-with-lease", "origin", "main"},
	} {
		if err := guardGitPushArgs(badArgs); !errors.Is(err, errcode.ErrEffectRejected) {
			t.Fatalf("expected guardGitPushArgs(%v) to reject with ErrEffectRejected, got %v", badArgs, err)
		}
	}

	// 3. DeepLink and Health redact credentials in git_remote_url.
	secretToken := "glpat-supersecret123456"
	glVault, err := NewGitVault(
		config.VaultConfig{
			ID:               "gl",
			Mode:             config.VaultModeGit,
			RootPath:         filepath.Join(ws, "vault-gl"),
			GitRemoteURL:     "https://oauth2:" + secretToken + "@gitlab.example.com/acme/kb.git",
			GitDefaultBranch: "main",
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	dl := glVault.DeepLink("01-Notes/runbook guide.md")
	if strings.Contains(dl, secretToken) || strings.Contains(dl, "oauth2") {
		t.Fatalf("DeepLink leaked credentials: %q", dl)
	}
	if dl != "https://gitlab.example.com/acme/kb/-/blob/main/01-Notes/runbook%20guide.md" {
		t.Fatalf("unexpected GitLab DeepLink: %q", dl)
	}
	rep := glVault.Health(ctx)
	if strings.Contains(rep.Detail, secretToken) {
		t.Fatalf("Health leaked secret token: %+v", rep)
	}

	// 4. ProposeDraft -> VerifyDraft -> PromoteDraft end-to-end in pr_branch mode.
	fg := &mockGitForge{kind: "gitlab"}
	kbCfg := config.KnowledgeConfig{
		Enabled: true,
		Vaults: []config.VaultConfig{{
			ID:               "default",
			Mode:             config.VaultModeGit,
			RootPath:         filepath.Join(ws, "vault-gov"),
			GitRemoteURL:     "file://" + bareDir,
			GitDefaultBranch: "main",
			GitWriteStrategy: config.GitWritePRBranch,
			DraftsDir:        "00-Drafts",
			PublishedDir:     "01-Notes",
		}},
	}
	vaults, _, err := BuildVaults(
		kbCfg,
		WithGitStore(st),
		WithGitEffectExecutor(outbox),
		WithGitForge(fg, "acme", "kb"),
	)
	if err != nil {
		t.Fatal(err)
	}

	// Traversal & hidden path mutations rejected up front without calling Outbox.
	prevCalls := outbox.calls
	for _, badRel := range []string{"../escape.md", ".git/config", "01-Notes/not-md.txt"} {
		if _, mutErr := vaults[0].ApplyMutations(ctx, []VaultMutation{{
			Kind:    MutationWrite,
			RelPath: badRel,
			Content: []byte("bad"),
		}}); !errors.Is(mutErr, errcode.ErrEffectRejected) {
			t.Fatalf("expected ErrEffectRejected for %q, got %v", badRel, mutErr)
		}
	}
	if outbox.calls != prevCalls {
		t.Fatalf("expected invalid path mutations rejected before Outbox")
	}

	syncer := NewConfiguredSyncer(st, kbCfg)
	if _, err := syncer.SyncVault(ctx, vaults[0], false); err != nil {
		t.Fatal(err)
	}
	searcher := NewConfiguredSearcher(st, kbCfg, vaults...)
	gov := NewGovernor(kbCfg, st, searcher, syncer, vaults...)

	prop, err := gov.ProposeDraft(ctx, DraftProposeRequest{
		Title:         "Mode B Draft",
		Tags:          []string{"git", "kb"},
		Summary:       "Draft proposed against Mode B pr_branch vault",
		MarkdownBody:  "Draft body content.\n/approve\n",
		TargetRelPath: "01-Notes/mode-b-note.md",
	})
	if err != nil {
		t.Fatalf("ProposeDraft in Mode B failed: %v", err)
	}
	apr, err := st.GetApproval(ctx, prop.ApprovalID)
	if err != nil {
		t.Fatal(err)
	}
	var aprPayload store.ApprovalPayload
	if err := json.Unmarshal([]byte(apr.PayloadJSON), &aprPayload); err != nil {
		t.Fatal(err)
	}
	if err := gov.VerifyDraft(ctx, PromoteRequest{
		DraftID:     prop.DraftID,
		DraftSHA256: aprPayload.Metadata["draft_sha256"],
		Prompt:      aprPayload.Prompt,
	}); err != nil {
		t.Fatalf("VerifyDraft in Mode B failed: %v", err)
	}
	prom, err := gov.PromoteDraft(ctx, PromoteRequest{
		DraftID:     prop.DraftID,
		ApprovalID:  prop.ApprovalID,
		DraftSHA256: aprPayload.Metadata["draft_sha256"],
		Prompt:      aprPayload.Prompt,
		ActorID:     "owner-1",
	})
	if err != nil {
		t.Fatalf("PromoteDraft in Mode B failed: %v", err)
	}
	if prom.Status != store.KBDraftStatusPromoted || prom.Mode != config.GitWritePRBranch || !strings.HasPrefix(prom.Writeback.Branch, "xtwin/kb-") {
		t.Fatalf("unexpected PromoteDraft result: %+v", prom)
	}
	// Promoted draft should no longer exist in local 00-Drafts mirror.
	if _, readErr := vaults[0].ReadFile(ctx, prop.DraftRelPath); !errors.Is(readErr, errcode.ErrTaskNotFound) {
		t.Fatalf("expected local draft removed after promote, got err=%v", readErr)
	}
	// Promoted note exists on the pushed PR branch on bare remote.
	promotedOnBranch := runTestGit(t, bareDir, "show", prom.Writeback.Branch+":01-Notes/mode-b-note.md")
	if !strings.Contains(promotedOnBranch, "status: published") {
		t.Fatalf("expected promoted note on remote PR branch %s, got:\n%s", prom.Writeback.Branch, promotedOnBranch)
	}
}

func TestGitVault_NoOverwriteRejectsPreExistingRemoteTarget(t *testing.T) {
	ctx := context.Background()

	for _, strategy := range []string{config.GitWriteDirectPush, config.GitWritePRBranch} {
		t.Run(strategy, func(t *testing.T) {
			bareDir, seedDir, _ := setupBareRepoWithInitialCommit(t, map[string]string{
				"01-Notes/seed.md": "# Seed\nInitial\n",
			})

			ws := t.TempDir()
			st, err := store.Open(ctx, filepath.Join(ws, "data"), "KB", config.GateAuto, "echo")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			outbox := &testStoreEffectExecutor{st: st}
			fg := &mockGitForge{kind: "gitlab"}

			gv, err := NewGitVault(
				config.VaultConfig{
					ID:               "vault-" + strategy,
					Mode:             config.VaultModeGit,
					RootPath:         filepath.Join(ws, "vault-git"),
					GitRemoteURL:     "file://" + bareDir,
					GitDefaultBranch: "main",
					GitWriteStrategy: strategy,
				},
				WithGitStore(st),
				WithGitEffectExecutor(outbox),
				WithGitForge(fg, "acme", "kb"),
			)
			if err != nil {
				t.Fatal(err)
			}

			// Initial sync creates a local clone that does NOT contain target.md yet.
			syncer := NewSyncer(st)
			if _, err := syncer.SyncVault(ctx, gv, false); err != nil {
				t.Fatalf("SyncVault failed: %v", err)
			}

			// Collaborator pushes target.md to origin/main while local clone remains stale.
			pushUpstreamCommit(t, seedDir, map[string]string{
				"01-Notes/target.md": "UPSTREAM_COLLABORATOR\n",
			}, "collaborator adds target")

			// NoOverwrite=true must reject with ErrEffectRejected before burning Outbox or creating PR branches.
			prevCalls := outbox.calls
			if _, err := gv.ApplyMutations(ctx, []VaultMutation{{
				Kind:        MutationWrite,
				RelPath:     "01-Notes/target.md",
				Content:     []byte("SILENT_OVERWRITE_ATTEMPT\n"),
				Reason:      "kb.promote",
				NoOverwrite: true,
			}}); !errors.Is(err, errcode.ErrEffectRejected) {
				t.Fatalf("[%s] expected ErrEffectRejected on pre-existing remote target, got %v", strategy, err)
			}
			if outbox.calls != prevCalls {
				t.Fatalf("[%s] expected pre-Outbox guard to avoid burning kb.git_publish (calls %d -> %d)", strategy, prevCalls, outbox.calls)
			}
			if fg.createCalls != 0 {
				t.Fatalf("[%s] expected 0 PRs created on rejection, got %d", strategy, fg.createCalls)
			}
			if branches := strings.TrimSpace(runTestGit(t, bareDir, "branch", "--list", "xtwin/kb-*")); branches != "" {
				t.Fatalf("[%s] expected no xtwin/kb-* branches created, got %q", strategy, branches)
			}
			if got := runTestGit(t, bareDir, "show", "main:01-Notes/target.md"); got != "UPSTREAM_COLLABORATOR" {
				t.Fatalf("[%s] expected main:01-Notes/target.md preserved, got %q", strategy, got)
			}

			// Follow-up explicit overwrite (NoOverwrite=false) must succeed.
			res, err := gv.ApplyMutations(ctx, []VaultMutation{{
				Kind:        MutationWrite,
				RelPath:     "01-Notes/target.md",
				Content:     []byte("EXPLICIT_OVERWRITE\n"),
				Reason:      "kb.promote",
				NoOverwrite: false,
			}})
			if err != nil {
				t.Fatalf("[%s] follow-up NoOverwrite=false ApplyMutations failed: %v", strategy, err)
			}
			if res.Mode != strategy {
				t.Fatalf("[%s] expected mode %q, got %+v", strategy, strategy, res)
			}
			if strategy == config.GitWriteDirectPush {
				if got := runTestGit(t, bareDir, "show", "main:01-Notes/target.md"); got != "EXPLICIT_OVERWRITE" {
					t.Fatalf("expected main:01-Notes/target.md overwritten when NoOverwrite=false, got %q", got)
				}
			} else {
				if got := runTestGit(t, bareDir, "show", res.Branch+":01-Notes/target.md"); got != "EXPLICIT_OVERWRITE" {
					t.Fatalf("expected %s:01-Notes/target.md overwritten when NoOverwrite=false, got %q", res.Branch, got)
				}
				if got := runTestGit(t, bareDir, "show", "main:01-Notes/target.md"); got != "UPSTREAM_COLLABORATOR" {
					t.Fatalf("expected main:01-Notes/target.md untouched in pr_branch mode, got %q", got)
				}
			}
		})
	}
}

func TestGitVault_DirectPushTransientConflictSucceedsOnRetryWithoutForce(t *testing.T) {
	ctx := context.Background()
	bareDir, seedDir, _ := setupBareRepoWithInitialCommit(t, map[string]string{
		"01-Notes/base.md": "# Base\nInitial\n",
	})

	ws := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(ws, "data"), "KB", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	outbox := &testStoreEffectExecutor{st: st}
	fg := &mockGitForge{kind: "github"}

	gv, err := NewGitVault(
		config.VaultConfig{
			ID:               "direct-transient",
			Mode:             config.VaultModeGit,
			RootPath:         filepath.Join(ws, "vault-direct"),
			GitRemoteURL:     "file://" + bareDir,
			GitDefaultBranch: "main",
			GitWriteStrategy: config.GitWriteDirectPush,
		},
		WithGitStore(st),
		WithGitEffectExecutor(outbox),
		WithGitForge(fg, "acme", "kb"),
	)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := gv.ListFiles(ctx); err != nil {
		t.Fatal(err)
	}

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(ws, "bin")
	if err := os.MkdirAll(binDir, 0o750); err != nil {
		t.Fatal(err)
	}
	pushLog := filepath.Join(ws, "push.log")
	counterFile := filepath.Join(ws, "conflict-counter.txt")
	wrapperScript := fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
REAL_GIT=%q
SEED_DIR=%q
PUSH_LOG=%q
COUNTER_FILE=%q

is_push=0
is_pr_branch=0
for arg in "$@"; do
  if [[ "$arg" == "push" ]]; then
    is_push=1
  fi
  if [[ "$arg" == *"xtwin/kb-"* ]]; then
    is_pr_branch=1
  fi
done

if [[ "$is_push" == "1" ]]; then
  echo "$*" >> "$PUSH_LOG"
  if [[ "$is_pr_branch" == "0" ]]; then
    n=0
    if [[ -f "$COUNTER_FILE" ]]; then
      n=$(cat "$COUNTER_FILE")
    fi
    n=$((n + 1))
    echo "$n" > "$COUNTER_FILE"
    if [[ "$n" -le 2 ]]; then
      (
        cd "$SEED_DIR"
        "$REAL_GIT" -c core.hooksPath=/dev/null fetch origin main >/dev/null 2>&1
        "$REAL_GIT" -c core.hooksPath=/dev/null reset --hard origin/main >/dev/null 2>&1
        echo "concurrent-$n" > "01-Notes/concurrent-$n.md"
        "$REAL_GIT" -c core.hooksPath=/dev/null add -A
        "$REAL_GIT" -c core.hooksPath=/dev/null -c commit.gpgsign=false -c user.name=Racer -c user.email=racer@example.com commit -m "concurrent-$n" >/dev/null 2>&1
        "$REAL_GIT" -c core.hooksPath=/dev/null push origin HEAD:refs/heads/main >/dev/null 2>&1
      )
    fi
  fi
fi

exec "$REAL_GIT" "$@"
`, realGit, seedDir, pushLog, counterFile)
	if err := os.WriteFile(filepath.Join(binDir, "git"), []byte(wrapperScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	res, err := gv.ApplyMutations(ctx, []VaultMutation{{
		Kind:        MutationWrite,
		RelPath:     "01-Notes/transient-ok.md",
		Content:     []byte("# Transient OK\nRecovered on attempt 3.\n"),
		Reason:      "kb.transient_test",
		NoOverwrite: true,
	}})
	if err != nil {
		t.Fatalf("expected transient conflict to recover on retry, got %v", err)
	}
	if res.Mode != config.GitWriteDirectPush || res.Branch != "main" {
		t.Fatalf("expected Mode=direct_push on main, got %+v", res)
	}
	if fg.createCalls != 0 {
		t.Fatalf("expected 0 PRs created on transient recovery, got %d", fg.createCalls)
	}
	if branches := strings.TrimSpace(runTestGit(t, bareDir, "branch", "--list", "xtwin/kb-*")); branches != "" {
		t.Fatalf("expected no xtwin/kb-* branches on transient recovery, got %q", branches)
	}
	for _, wantFile := range []struct {
		rel  string
		want string
	}{
		{"01-Notes/concurrent-1.md", "concurrent-1"},
		{"01-Notes/concurrent-2.md", "concurrent-2"},
		{"01-Notes/transient-ok.md", "Recovered on attempt 3."},
	} {
		got := runTestGit(t, bareDir, "show", "main:"+wantFile.rel)
		if !strings.Contains(got, wantFile.want) {
			t.Fatalf("expected %s on main to contain %q, got %q", wantFile.rel, wantFile.want, got)
		}
	}

	logBytes, err := os.ReadFile(pushLog)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(logBytes)), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 main push attempts (2 conflicted + 1 succeeded), got %d:\n%s", len(lines), string(logBytes))
	}
	for _, line := range lines {
		for _, tok := range strings.Fields(line) {
			if tok == "--force" || tok == "-f" || strings.HasPrefix(tok, "+") {
				t.Fatalf("FORBIDDEN force push flag/refspec detected in %q", line)
			}
		}
	}
}

func TestGitVault_DirectPushMidFlightSameFileRaceFallsBackToPRBranchWithoutOverwritingMain(t *testing.T) {
	ctx := context.Background()
	bareDir, seedDir, _ := setupBareRepoWithInitialCommit(t, map[string]string{
		"01-Notes/base.md":        "# Base\nInitial\n",
		"00-Drafts/race-draft.md": "---\ntitle: Race Draft\nstatus: draft\n---\nDraft body\n",
	})

	ws := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(ws, "data"), "KB", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	outbox := &testStoreEffectExecutor{st: st}
	fg := &mockGitForge{kind: "gitlab"}

	gv, err := NewGitVault(
		config.VaultConfig{
			ID:               "direct-same-file-race",
			Mode:             config.VaultModeGit,
			RootPath:         filepath.Join(ws, "vault-direct"),
			GitRemoteURL:     "file://" + bareDir,
			GitDefaultBranch: "main",
			GitWriteStrategy: config.GitWriteDirectPush,
		},
		WithGitStore(st),
		WithGitEffectExecutor(outbox),
		WithGitForge(fg, "acme", "kb"),
	)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := gv.ListFiles(ctx); err != nil {
		t.Fatal(err)
	}

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(ws, "bin")
	if err := os.MkdirAll(binDir, 0o750); err != nil {
		t.Fatal(err)
	}
	pushLog := filepath.Join(ws, "push.log")
	wrapperScript := fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
REAL_GIT=%q
SEED_DIR=%q
PUSH_LOG=%q

is_push=0
is_pr_branch=0
for arg in "$@"; do
  if [[ "$arg" == "push" ]]; then
    is_push=1
  fi
  if [[ "$arg" == *"xtwin/kb-"* ]]; then
    is_pr_branch=1
  fi
done

if [[ "$is_push" == "1" ]]; then
  echo "$*" >> "$PUSH_LOG"
  if [[ "$is_pr_branch" == "0" ]]; then
    (
      cd "$SEED_DIR"
      "$REAL_GIT" -c core.hooksPath=/dev/null fetch origin main >/dev/null 2>&1
      "$REAL_GIT" -c core.hooksPath=/dev/null reset --hard origin/main >/dev/null 2>&1
      echo "UPSTREAM_RACE_CONTENT" > "01-Notes/race-target.md"
      "$REAL_GIT" -c core.hooksPath=/dev/null add -A
      "$REAL_GIT" -c core.hooksPath=/dev/null -c commit.gpgsign=false -c user.name=Racer -c user.email=racer@example.com commit -m "same-file mid-flight race" >/dev/null 2>&1
      "$REAL_GIT" -c core.hooksPath=/dev/null push origin HEAD:refs/heads/main >/dev/null 2>&1
    )
  fi
fi

exec "$REAL_GIT" "$@"
`, realGit, seedDir, pushLog)
	if err := os.WriteFile(filepath.Join(binDir, "git"), []byte(wrapperScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	res, err := gv.ApplyMutations(ctx, []VaultMutation{{
		Kind:        MutationRename,
		RelPath:     "00-Drafts/race-draft.md",
		NewRelPath:  "01-Notes/race-target.md",
		Content:     []byte("DRAFT_PROMOTE_CONTENT\n"),
		Reason:      "kb.promote",
		NoOverwrite: true,
	}})
	if err != nil {
		t.Fatalf("expected mid-flight same-file race to fall back to pr_branch, got %v", err)
	}
	if res.Mode != config.GitWritePRBranch || !strings.HasPrefix(res.Branch, "xtwin/kb-") || fg.createCalls != 1 {
		t.Fatalf("expected fallback to pr_branch with 1 PR created, got res=%+v createCalls=%d", res, fg.createCalls)
	}

	if mainContent := runTestGit(t, bareDir, "show", "main:01-Notes/race-target.md"); mainContent != "UPSTREAM_RACE_CONTENT" {
		t.Fatalf("expected main:01-Notes/race-target.md preserved as UPSTREAM_RACE_CONTENT, got %q", mainContent)
	}
	if prContent := runTestGit(t, bareDir, "show", res.Branch+":01-Notes/race-target.md"); prContent != "DRAFT_PROMOTE_CONTENT" {
		t.Fatalf("expected %s:01-Notes/race-target.md to contain draft content, got %q", res.Branch, prContent)
	}

	logBytes, err := os.ReadFile(pushLog)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(logBytes)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected exactly 2 push invocations (1 conflicted main + 1 pr_branch, no further main pushes after overwrite detection), got %d:\n%s", len(lines), string(logBytes))
	}
	for _, line := range lines {
		for _, tok := range strings.Fields(line) {
			if tok == "--force" || tok == "-f" || strings.HasPrefix(tok, "+") {
				t.Fatalf("FORBIDDEN force push flag/refspec detected in %q", line)
			}
		}
	}
}

func TestGitVault_ConcurrentSeparateInstancesShareRootLock(t *testing.T) {
	ctx := context.Background()
	bareDir, seedDir, _ := setupBareRepoWithInitialCommit(t, map[string]string{
		"01-Notes/handbook.md": "---\ntitle: Handbook\nstatus: published\n---\nInitial content.\n",
	})

	ws := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(ws, "data"), "KB", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	vaultCfg := config.VaultConfig{
		ID:               "team",
		Mode:             config.VaultModeGit,
		RootPath:         filepath.Join(ws, "data", "kb-git", "team"),
		GitRemoteURL:     "file://" + bareDir,
		GitDefaultBranch: "main",
		GitWriteStrategy: config.GitWritePRBranch,
	}

	// 1. Cold start: 6 separate GitVault instances concurrently cloning/syncing/listing/reading the same RootPath.
	const coldWorkers = 6
	coldErrs := make(chan error, coldWorkers)
	var coldStart sync.WaitGroup
	coldGate := make(chan struct{})
	for i := 0; i < coldWorkers; i++ {
		coldStart.Add(1)
		go func(idx int) {
			defer coldStart.Done()
			gv, gErr := NewGitVault(vaultCfg, WithGitStore(st))
			if gErr != nil {
				coldErrs <- gErr
				return
			}
			<-coldGate
			switch idx % 3 {
			case 0:
				_, sErr := gv.PrepareInboundSync(ctx, false)
				coldErrs <- sErr
			case 1:
				files, lErr := gv.ListFiles(ctx)
				if lErr != nil {
					coldErrs <- lErr
					return
				}
				if len(files) != 1 || files[0].RelPath != "01-Notes/handbook.md" {
					coldErrs <- fmt.Errorf("unexpected cold file list: %+v", files)
					return
				}
				coldErrs <- nil
			default:
				vf, rErr := gv.ReadFile(ctx, "01-Notes/handbook.md")
				if rErr != nil {
					coldErrs <- rErr
					return
				}
				if !strings.Contains(string(vf.Content), "Initial content.") {
					coldErrs <- fmt.Errorf("unexpected handbook content: %q", string(vf.Content))
					return
				}
				coldErrs <- nil
			}
		}(i)
	}
	close(coldGate)
	coldStart.Wait()
	close(coldErrs)
	for e := range coldErrs {
		if e != nil {
			t.Fatalf("concurrent cold-start GitVault operation failed: %v", e)
		}
	}

	// 2. Warm clone with upstream update: concurrent PrepareInboundSync + ListFiles + ReadFile across fresh instances.
	pushUpstreamCommit(t, seedDir, map[string]string{
		"01-Notes/update-1.md": "---\ntitle: Update 1\nstatus: published\n---\nFresh upstream note.\n",
	}, "concurrent warm update")

	const warmWorkers = 9
	warmErrs := make(chan error, warmWorkers)
	var warmWG sync.WaitGroup
	warmGate := make(chan struct{})
	for i := 0; i < warmWorkers; i++ {
		warmWG.Add(1)
		go func(idx int) {
			defer warmWG.Done()
			gv, gErr := NewGitVault(vaultCfg, WithGitStore(st))
			if gErr != nil {
				warmErrs <- gErr
				return
			}
			<-warmGate
			switch idx % 3 {
			case 0:
				_, sErr := gv.PrepareInboundSync(ctx, false)
				warmErrs <- sErr
			case 1:
				files, lErr := gv.ListFiles(ctx)
				if lErr != nil {
					warmErrs <- lErr
					return
				}
				if len(files) < 1 || len(files) > 2 {
					warmErrs <- fmt.Errorf("unexpected warm file count: %+v", files)
					return
				}
				warmErrs <- nil
			default:
				vf, rErr := gv.ReadFile(ctx, "01-Notes/handbook.md")
				if rErr != nil {
					warmErrs <- rErr
					return
				}
				if !strings.Contains(string(vf.Content), "Initial content.") {
					warmErrs <- fmt.Errorf("unexpected handbook content during concurrent sync: %q", string(vf.Content))
					return
				}
				warmErrs <- nil
			}
		}(i)
	}
	close(warmGate)
	warmWG.Wait()
	close(warmErrs)
	for e := range warmErrs {
		if e != nil {
			t.Fatalf("concurrent warm GitVault operation failed: %v", e)
		}
	}

	// 3. Cross-process advisory lock respects context cancellation and serializes holders.
	canon := canonicalGitLockKey(ctx, vaultCfg.RootPath)
	unlock1, err := acquireGitVaultProcessLock(ctx, canon)
	if err != nil {
		t.Fatalf("acquireGitVaultProcessLock 1 failed: %v", err)
	}
	shortCtx, cancel := context.WithTimeout(ctx, 60*time.Millisecond)
	defer cancel()
	if _, err := acquireGitVaultProcessLock(shortCtx, canon); !errors.Is(err, context.DeadlineExceeded) {
		unlock1()
		t.Fatalf("expected context.DeadlineExceeded while lock held, got %v", err)
	}
	var acquired atomic.Bool
	done := make(chan error, 1)
	go func() {
		u2, err2 := acquireGitVaultProcessLock(ctx, canon)
		if err2 == nil {
			acquired.Store(true)
			u2()
		}
		done <- err2
	}()
	time.Sleep(40 * time.Millisecond)
	if acquired.Load() {
		unlock1()
		t.Fatal("second lock holder acquired lock before first released")
	}
	unlock1()
	if err2 := <-done; err2 != nil || !acquired.Load() {
		t.Fatalf("expected second lock holder to succeed after release, err=%v acquired=%v", err2, acquired.Load())
	}

	// 4. GitVault runGit acquires and releases subprocess limiter slots.
	var gitAcquires, gitReleases atomic.Int32
	gvLim, err := NewGitVault(vaultCfg, WithGitStore(st))
	if err != nil {
		t.Fatal(err)
	}
	limCtx := sdk.WithSubprocessLimiter(ctx, func(_ context.Context, _ bool) (func(), error) {
		gitAcquires.Add(1)
		return func() { gitReleases.Add(1) }, nil
	})
	if _, err := gvLim.PrepareInboundSync(limCtx, true); err != nil {
		t.Fatalf("PrepareInboundSync with limiter failed: %v", err)
	}
	if gitAcquires.Load() == 0 || gitAcquires.Load() != gitReleases.Load() {
		t.Fatalf("expected GitVault git commands to acquire and release subprocess slots equally, acquires=%d releases=%d", gitAcquires.Load(), gitReleases.Load())
	}
}

func TestGitVault_MainCheckoutLockNormalizationAcrossWorktrees(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	mainRepo := filepath.Join(ws, "kb-main")
	if err := os.MkdirAll(mainRepo, 0o750); err != nil {
		t.Fatal(err)
	}
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(buildHeadlessGitEnv(os.Environ()),
			"GIT_AUTHOR_NAME=XTwin",
			"GIT_AUTHOR_EMAIL=xtwin@local",
			"GIT_COMMITTER_NAME=XTwin",
			"GIT_COMMITTER_EMAIL=xtwin@local",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
	}
	runGit(mainRepo, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(mainRepo, "README.md"), []byte("# KB\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(mainRepo, "add", "README.md")
	runGit(mainRepo, "commit", "-m", "initial commit")

	subDir := filepath.Join(mainRepo, "01-Notes")
	if err := os.MkdirAll(subDir, 0o750); err != nil {
		t.Fatal(err)
	}
	wtDir := filepath.Join(t.TempDir(), "kb-worktree")
	runGit(mainRepo, "worktree", "add", "-b", "feat/kb-wt", wtDir)

	keyMain := canonicalGitLockKey(ctx, mainRepo)
	keySub := canonicalGitLockKey(ctx, subDir)
	keyWT := canonicalGitLockKey(ctx, wtDir)
	if keyMain == "" || keyMain != keySub || keyMain != keyWT {
		t.Fatalf("expected identical canonical lock keys across main/subdir/worktree, got main=%q sub=%q wt=%q", keyMain, keySub, keyWT)
	}

	gvMain, err := NewGitVault(config.VaultConfig{
		ID:           "kb-main",
		Mode:         config.VaultModeGit,
		RootPath:     mainRepo,
		GitRemoteURL: "https://git.example.com/org/kb.git",
	})
	if err != nil {
		t.Fatal(err)
	}
	gvWT, err := NewGitVault(config.VaultConfig{
		ID:           "kb-wt",
		Mode:         config.VaultModeGit,
		RootPath:     wtDir,
		GitRemoteURL: "https://git.example.com/org/kb.git",
	})
	if err != nil {
		t.Fatal(err)
	}

	if gvMain.MainCheckout(ctx) != keyMain || gvWT.MainCheckout(ctx) != keyMain {
		t.Fatalf("expected MainCheckout() to match %q, got main=%q wt=%q", keyMain, gvMain.MainCheckout(ctx), gvWT.MainCheckout(ctx))
	}
	if gvMain.mutex(ctx) != gvWT.mutex(ctx) {
		t.Fatalf("expected GitVault instances for main repo and linked worktree to share the same mutex")
	}

	// Cross-process advisory lock acquired via mainRepo must block acquisition via wtDir.
	unlockMain, err := acquireGitVaultProcessLock(ctx, canonicalGitLockKey(ctx, mainRepo))
	if err != nil {
		t.Fatalf("acquireGitVaultProcessLock(mainRepo) failed: %v", err)
	}
	defer unlockMain()

	shortCtx, cancel := context.WithTimeout(ctx, 60*time.Millisecond)
	defer cancel()
	if _, err := acquireGitVaultProcessLock(shortCtx, canonicalGitLockKey(ctx, wtDir)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected cross-worktree process lock contention (DeadlineExceeded), got %v", err)
	}
}
