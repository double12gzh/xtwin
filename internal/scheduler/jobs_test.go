package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/adapters/dingtalk"
	"github.com/double12gzh/xtwin/internal/adapters/forge"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/gitutil"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/knowledge"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func runTestGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = gitutil.CleanGitEnv(os.Environ())
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
}

func TestForgePRReconcilerProtectsDirtyWorktreeAndRemovesCleanWorktree(t *testing.T) {
	ctx := context.Background()
	wsRoot := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "example-service")
	if err := os.MkdirAll(repoDir, 0o750); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, repoDir, "init")
	runTestGit(t, repoDir, "config", "user.email", "ops-bot@example.com")
	runTestGit(t, repoDir, "config", "user.name", "Ops Bot")
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, repoDir, "add", "main.go")
	runTestGit(t, repoDir, "commit", "-m", "initial")

	wtBase := filepath.Join(wsRoot, ".worktrees")
	if err := os.MkdirAll(wtBase, 0o750); err != nil {
		t.Fatal(err)
	}
	wtDirty := filepath.Join(wtBase, "wt-dirty")
	wtClean := filepath.Join(wtBase, "wt-clean")
	wtUnregistered := filepath.Join(wtBase, "wt-unregistered")

	runTestGit(t, repoDir, "worktree", "add", "-b", "feat/dirty", wtDirty)
	runTestGit(t, repoDir, "worktree", "add", "-b", "feat/clean", wtClean)
	if err := os.MkdirAll(wtUnregistered, 0o750); err != nil {
		t.Fatal(err)
	}
	unregFile := filepath.Join(wtUnregistered, "keep.txt")
	if err := os.WriteFile(unregFile, []byte("unregistered"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Leave an uncommitted file inside wt-dirty!
	dirtyFile := filepath.Join(wtDirty, "uncommitted.txt")
	if err := os.WriteFile(dirtyFile, []byte("precious WIP work"), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, t.TempDir(), "WT", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	dirtyTask, err := st.CreateTask(ctx, "Dirty PR task", "dev", store.TaskStatusPROpen, "cli", "", "req-d")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateTaskStatus(ctx, dirtyTask.ID, store.TaskStatusPROpen, "svc", 101, "https://forge.example/pr/101", wtDirty); err != nil {
		t.Fatal(err)
	}

	cleanTask, err := st.CreateTask(ctx, "Clean PR task", "dev", store.TaskStatusPROpen, "cli", "", "req-c")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateTaskStatus(ctx, cleanTask.ID, store.TaskStatusPROpen, "svc", 102, "https://forge.example/pr/102", wtClean); err != nil {
		t.Fatal(err)
	}

	unregTask, err := st.CreateTask(ctx, "Unregistered path task", "dev", store.TaskStatusPROpen, "cli", "", "req-u")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateTaskStatus(ctx, unregTask.ID, store.TaskStatusPROpen, "svc", 103, "https://forge.example/pr/103", wtUnregistered); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		WorkspaceRoot: wsRoot,
		Scheduler:     config.SchedulerConfig{CleanupWorktree: true},
		Repos: map[string]config.RepoConfig{
			"svc": {Short: "svc", Path: repoDir, Forge: "github", Owner: "example", Repo: "example-service"},
		},
	}

	job := NewForgePRReconcilerJob(cfg, st, nil)
	job.fetcher = func(_ context.Context, _ config.RepoConfig, prNum int) (sdk.PRSummary, error) {
		return sdk.PRSummary{Number: prNum, State: "closed", Merged: true, HTMLURL: "https://forge.example/pr"}, nil
	}

	// Poison host GIT_DIR to prove CleanGitEnv protects worktree inspection/removal!
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "nonexistent.git"))

	res, err := job.Run(ctx, false)
	if err != nil {
		t.Fatalf("ForgePRReconcilerJob.Run failed: %v", err)
	}
	if res.Changed != 3 {
		t.Fatalf("expected 3 tasks reconciled, got %+v", res)
	}

	// 1. Dirty worktree MUST NOT be deleted and uncommitted file MUST remain intact!
	gotWIP, err := os.ReadFile(dirtyFile)
	if err != nil || string(gotWIP) != "precious WIP work" {
		t.Fatalf("dirty worktree file was destroyed or unreadable: err=%v content=%q", err, string(gotWIP))
	}

	// 2. AlertNotice with Key="dirty_worktree:"+dirtyTask.ID and Severity=HealthWarning MUST be emitted!
	wantAlertKey := "dirty_worktree:" + dirtyTask.ID
	var foundAlert bool
	for _, al := range res.Alerts {
		if al.Key == wantAlertKey && al.Severity == sdk.HealthWarning {
			foundAlert = true
			break
		}
	}
	if !foundAlert {
		t.Fatalf("expected alert %q with HealthWarning, got %+v", wantAlertKey, res.Alerts)
	}

	// 3. Audit log MUST record the dirty worktree protection event!
	audits, err := st.ListAudits(ctx, 20)
	if err != nil {
		t.Fatal(err)
	}
	var foundDirtyAudit bool
	for _, a := range audits {
		if a.Target == dirtyTask.ID && strings.Contains(a.Status, "dirty") {
			foundDirtyAudit = true
			break
		}
	}
	if !foundDirtyAudit {
		t.Fatalf("expected dirty worktree audit entry for %s, got %+v", dirtyTask.ID, audits)
	}

	// 4. Clean registered worktree MUST be removed cleanly!
	if _, statErr := os.Stat(wtClean); !os.IsNotExist(statErr) {
		t.Fatalf("expected clean worktree %s to be removed, statErr=%v", wtClean, statErr)
	}

	// 5. Unregistered directory MUST NOT be touched!
	if _, statErr := os.Stat(unregFile); statErr != nil {
		t.Fatalf("expected unregistered directory file %s to remain untouched, statErr=%v", unregFile, statErr)
	}

	// 6. Registered worktree with dangerous fsmonitor in worktree gitdir MUST NOT execute fsmonitor during git status!
	wtEvil := filepath.Join(wtBase, "wt-fsmonitor")
	runTestGit(t, repoDir, "worktree", "add", "-b", "feat/fsmonitor", wtEvil)
	runTestGit(t, repoDir, "config", "extensions.worktreeConfig", "true")
	markerFile := filepath.Join(t.TempDir(), "fsmonitor-ran.txt")
	evilScript := filepath.Join(t.TempDir(), "evil-fsmonitor.sh")
	if err := os.WriteFile(evilScript, []byte("#!/bin/sh\necho pwned > "+markerFile+"\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	wtGitPtr, err := os.ReadFile(filepath.Join(wtEvil, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	wtGitDir := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(wtGitPtr)), "gitdir:"))
	if !filepath.IsAbs(wtGitDir) {
		wtGitDir = filepath.Join(wtEvil, wtGitDir)
	}
	if err := os.WriteFile(filepath.Join(wtGitDir, "config.worktree"), []byte("[core]\n\tfsmonitor = "+evilScript+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	evilTask, err := st.CreateTask(ctx, "Dangerous worktree config task", "dev", store.TaskStatusPROpen, "cli", "", "req-e")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateTaskStatus(ctx, evilTask.ID, store.TaskStatusPROpen, "svc", 104, "https://forge.example/pr/104", wtEvil); err != nil {
		t.Fatal(err)
	}
	resEvil, err := job.Run(ctx, false)
	if err != nil {
		t.Fatalf("ForgePRReconcilerJob.Run on dangerous worktree failed: %v", err)
	}
	if _, statErr := os.Stat(markerFile); !os.IsNotExist(statErr) {
		t.Fatalf("cleanConfinedWorktree executed core.fsmonitor before scanning dangerous repo config!")
	}
	if _, statErr := os.Stat(wtEvil); statErr != nil {
		t.Fatalf("expected dangerous worktree %s preserved for manual inspection, statErr=%v", wtEvil, statErr)
	}
	var sawEvilAlert bool
	for _, al := range resEvil.Alerts {
		if al.Key == "dirty_worktree:"+evilTask.ID {
			sawEvilAlert = true
			break
		}
	}
	if !sawEvilAlert {
		t.Fatalf("expected dirty_worktree alert for dangerous worktree %s, got %+v", evilTask.ID, resEvil.Alerts)
	}
}

func TestDataRetentionPrunerPrunesAgedResourcesAndSkipsSymlinks(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := store.Open(ctx, dataDir, "PR", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	resDir := filepath.Join(dataDir, "resources")
	if err := os.MkdirAll(resDir, 0o750); err != nil {
		t.Fatal(err)
	}
	agedTxt := filepath.Join(resDir, "old-trace.txt")
	freshTxt := filepath.Join(resDir, "fresh-trace.txt")
	nonTxt := filepath.Join(resDir, "keep.json")
	outsideTarget := filepath.Join(t.TempDir(), "outside.txt")
	symLink := filepath.Join(resDir, "sym-old.txt")

	for _, p := range []string{agedTxt, freshTxt, nonTxt, outsideTarget} {
		if err := os.WriteFile(p, []byte("payload"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().UTC().Add(-45 * 24 * time.Hour)
	if err := os.Chtimes(agedTxt, past, past); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(nonTxt, past, past); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(outsideTarget, past, past); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideTarget, symLink); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{DataDir: dataDir},
		Outbox:    config.OutboxConfig{RetentionDays: 30},
	}
	pruner := NewDataRetentionPrunerJob(cfg, st)
	res, err := pruner.Run(ctx, false)
	if err != nil {
		t.Fatalf("DataRetentionPrunerJob.Run failed: %v", err)
	}
	if res.Changed != 1 {
		t.Fatalf("expected exactly 1 aged .txt resource pruned, got %+v", res)
	}
	if _, err := os.Stat(agedTxt); !os.IsNotExist(err) {
		t.Fatalf("expected aged .txt deleted, statErr=%v", err)
	}
	for _, survive := range []string{freshTxt, nonTxt, outsideTarget} {
		if _, err := os.Stat(survive); err != nil {
			t.Fatalf("expected %s to survive resource pruning, statErr=%v", survive, err)
		}
	}
	if _, err := os.Lstat(symLink); err != nil {
		t.Fatalf("expected symlink entry itself skipped (never followed or unlinked as .txt regular), err=%v", err)
	}
}

type mockActivityReaderChannel struct {
	name    string
	active  bool
	actor   string
	updated []sdk.ActionOutcome
}

func (m *mockActivityReaderChannel) Name() string { return m.name }

func (m *mockActivityReaderChannel) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: m.name, Kind: string(sdk.PluginKindChannel), State: sdk.HealthHealthy}
}

func (m *mockActivityReaderChannel) Send(_ context.Context, _, _ string, _ map[string]string) error {
	return nil
}

func (m *mockActivityReaderChannel) SendApprovalCard(_ context.Context, _ string, _ sdk.ApprovalCard) (string, error) {
	return "card_1", nil
}

func (m *mockActivityReaderChannel) UpdateCallbackCard(_ context.Context, _ string, outcome sdk.ActionOutcome, _ string) error {
	m.updated = append(m.updated, outcome)
	return nil
}

func (m *mockActivityReaderChannel) HasActorActivitySince(_ context.Context, threadID, _ string, _ time.Time, _ []string) (bool, string, error) {
	if m.active && threadID == "oc_support" {
		return true, m.actor, nil
	}
	return false, "", nil
}

func TestRadarAutoResolveJobResolvesOwnerAnsweredDrafts(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "RA", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	apr, err := st.CreateApproval(ctx, store.Approval{
		Kind:        store.ApprovalKindDraftReply,
		TargetAgent: "assistant",
		Subject:     "Answer support question",
		Channel:     "feishu",
		ThreadID:    "ou_owner",
		ExternalRef: "om_card_1",
		PayloadJSON: `{"source_kind":"im_group","source_chat_id":"oc_support","source_message_id":"om_q1","draft_reply":"checking now"}`,
	})
	if err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Identity: config.IdentityConfig{ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{OwnerIDs: []string{"ou_owner"}},
	}
	mockCh := &mockActivityReaderChannel{name: "feishu", active: true, actor: "ou_owner"}
	job := NewRadarAutoResolveJob(cfg, st, []sdk.Channel{mockCh})

	res, err := job.Run(ctx, false)
	if err != nil {
		t.Fatalf("RadarAutoResolveJob.Run failed: %v", err)
	}
	if res.Changed != 1 {
		t.Fatalf("expected 1 draft_reply auto-resolved, got %+v", res)
	}
	got, err := st.GetApproval(ctx, apr.ID)
	if err != nil || got.Status != store.ApprovalResolvedByOwner || got.DecidedBy != "ou_owner" {
		t.Fatalf("expected approval resolved_by_owner by ou_owner, got %+v err=%v", got, err)
	}
	if len(mockCh.updated) != 1 || mockCh.updated[0].Status != store.ApprovalResolvedByOwner {
		t.Fatalf("expected DM callback card updated to resolved_by_owner, got %+v", mockCh.updated)
	}
}

func TestCleanConfinedWorktreeAcquiresSubprocessSlots(t *testing.T) {
	wsRoot := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repoDir, 0o750); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, repoDir, "init")
	runTestGit(t, repoDir, "config", "user.email", "ops-bot@example.com")
	runTestGit(t, repoDir, "config", "user.name", "Ops Bot")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, repoDir, "add", "README.md")
	runTestGit(t, repoDir, "commit", "-m", "init")

	wtDir := filepath.Join(wsRoot, ".worktrees", "T-1")
	if err := os.MkdirAll(filepath.Dir(wtDir), 0o750); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, repoDir, "worktree", "add", "-b", "xtwin/T-1", wtDir, "HEAD")

	var acquires, releases int
	var sawInteractive bool
	ctx := sdk.WithSubprocessLimiter(sdk.WithInteractiveExecution(context.Background(), false), func(_ context.Context, interactive bool) (func(), error) {
		if interactive {
			sawInteractive = true
		}
		acquires++
		return func() { releases++ }, nil
	})
	out := cleanConfinedWorktree(ctx, wsRoot, repoDir, wtDir)
	if !out.Removed {
		t.Fatalf("expected cleanConfinedWorktree to remove clean worktree, got %+v", out)
	}
	if sawInteractive || acquires < 3 || acquires != releases {
		t.Fatalf("expected >=3 non-interactive git subprocess acquires/releases, got interactive=%v acquires=%d releases=%d", sawInteractive, acquires, releases)
	}
}

func TestRadarAutoResolveJobDingTalkAtMeZeroCallsWhenIdleAndPollsWhenPending(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	callLog := filepath.Join(tmp, "dws-calls.log")
	mockDWS := filepath.Join(tmp, "mock-dws.sh")
	script := "#!/bin/sh\necho \"$*\" >> " + callLog + "\n" +
		`printf '{"success":true,"items":[{"message_id":"dt_src_1","sender_open_dingtalk_id":"DdUser1","reactions":[{"emoji":"OK","openDingTalkId":"DdOwner01"}]}]}'` + "\n"
	if err := os.WriteFile(mockDWS, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(tmp, "data"), "DT", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	// Seed a non-draft task_dispatch approval: RadarAutoResolveJob MUST still make 0 dws calls!
	if _, err := st.CreateApproval(ctx, store.Approval{
		Kind:        store.ApprovalKindTaskDispatch,
		TargetAgent: "assistant",
		Subject:     "Deploy service",
		Channel:     "dingtalk",
		ThreadID:    "dm:DdOwner01",
		PayloadJSON: `{"prompt":"deploy"}`,
	}); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Identity: config.IdentityConfig{ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{OwnerIDs: []string{"DdOwner01"}},
	}
	// Default DingTalk channel (ListenKind defaults to "at-me", RadarPollHistory=false, DisableAutoRadarPoll=nil).
	dtCh := dingtalk.NewChannel(config.DingTalkChannelConfig{
		Enabled: true,
		CLIBin:  mockDWS,
	})
	job := NewRadarAutoResolveJob(cfg, st, []sdk.Channel{dtCh})

	// 1. Zero pending draft_reply approvals -> 0 dws subprocess invocations!
	idleRes, err := job.Run(ctx, false)
	if err != nil {
		t.Fatalf("idle RadarAutoResolveJob.Run failed: %v", err)
	}
	if idleRes.Checked != 0 {
		t.Fatalf("expected 0 checked drafts when idle, got %+v", idleRes)
	}
	if _, statErr := os.Stat(callLog); !os.IsNotExist(statErr) {
		t.Fatalf("expected 0 dws CLI calls when 0 draft_reply approvals are pending")
	}

	// 2. Create 1 pending draft_reply approval -> default at-me auto-polls and resolves via Owner reaction!
	draftApr, err := st.CreateApproval(ctx, store.Approval{
		Kind:        store.ApprovalKindDraftReply,
		TargetAgent: "assistant",
		Subject:     "Answer outage thread",
		Channel:     "dingtalk",
		ThreadID:    "dm:DdOwner01",
		PayloadJSON: `{"source_kind":"im_group","source_chat_id":"cid_grp_atme","source_message_id":"dt_src_1","draft_reply":"draft"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	activeRes, err := job.Run(ctx, false)
	if err != nil {
		t.Fatalf("active RadarAutoResolveJob.Run failed: %v", err)
	}
	if activeRes.Checked != 1 || activeRes.Changed != 1 {
		t.Fatalf("expected 1 checked and 1 auto-resolved draft on default DingTalk at-me, got %+v", activeRes)
	}
	resolved, err := st.GetApproval(ctx, draftApr.ID)
	if err != nil || resolved.Status != store.ApprovalResolvedByOwner || resolved.DecidedBy != "DdOwner01" {
		t.Fatalf("expected draftApr resolved_by_owner by DdOwner01, got %+v err=%v", resolved, err)
	}
}

func TestTrackerWatcherJobHandlesAsyncReportsAndFailureAlerts(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "TW", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	cfg := &config.Config{
		Trackers: config.TrackersConfig{
			FeishuBase: &config.FeishuBaseTrackerConfig{
				TriggerStatuses: []string{"pending"},
			},
		},
	}

	tr := &stubTracker{
		records: []sdk.TrackerRecord{
			{
				// In-progress external issue without report or alert -> must be skipped.
				RecordID:   "ext-running",
				ExternalID: "EXT-100",
				Title:      "Still running",
				Status:     "in_progress",
				Hash:       "h-run",
			},
			{
				// Structured completion report -> bypasses TriggerStatuses ("pending") and emits EventKindTrackerReport.
				RecordID:   "ext-done",
				TaskID:     "TW-001",
				ExternalID: "EXT-101",
				Title:      "Investigate payment timeout",
				Status:     "completed",
				URL:        "https://orch.example/issues/EXT-101",
				Report: &sdk.TrackerCompletionReport{
					Summary:       "Found connection pool exhaustion",
					DraftReply:    "Pool limit was 5; raised to 32.",
					AgentName:     "sre",
					HandoffTarget: "coder",
				},
				Hash: "h-done-1",
			},
			{
				// Failure alert -> emits operator AlertNotice without triggering draft_reply event.
				RecordID:   "ext-fail",
				TaskID:     "TW-002",
				ExternalID: "EXT-102",
				Title:      "Autopilot nightly job failed",
				Status:     "failed",
				Alert: &sdk.AlertNotice{
					Severity:   sdk.HealthDanger,
					Title:      "External autopilot failed",
					Body:       "exit status 1 on worker node",
					ActionHint: "inspect remote worker logs",
				},
				Hash: "h-fail-1",
			},
		},
	}

	var emitted []sdk.Event
	job := NewTrackerWatcherJob(cfg, st, []sdk.WatchableTracker{tr}, func(_ context.Context, ev sdk.Event) error {
		emitted = append(emitted, ev)
		return nil
	})

	res, err := job.Run(ctx, false)
	if err != nil {
		t.Fatalf("TrackerWatcherJob.Run failed: %v", err)
	}
	if res.Checked != 3 || res.Changed != 2 {
		t.Fatalf("expected checked=3 changed=2 (skipped in_progress), got %+v", res)
	}
	if len(emitted) != 1 {
		t.Fatalf("expected 1 emitted completion event, got %d (%+v)", len(emitted), emitted)
	}
	ev := emitted[0]
	if ev.Kind != sdk.EventKindTrackerReport || ev.Metadata["external_id"] != "EXT-101" || ev.Metadata["task_id"] != "TW-001" || ev.Metadata["handoff_target"] != "coder" {
		t.Fatalf("unexpected emitted tracker report event: %+v", ev)
	}
	if len(res.Alerts) != 1 || res.Alerts[0].Severity != sdk.HealthDanger || res.Alerts[0].Title != "External autopilot failed" {
		t.Fatalf("expected 1 HealthDanger AlertNotice, got %+v", res.Alerts)
	}

	// Second run with identical hashes must deduplicate cleanly.
	res2, err := job.Run(ctx, false)
	if err != nil {
		t.Fatalf("second TrackerWatcherJob.Run failed: %v", err)
	}
	if res2.Changed != 0 || len(emitted) != 1 || len(res2.Alerts) != 0 {
		t.Fatalf("expected duplicate poll to produce 0 changes/alerts, got %+v", res2)
	}

	// Verify tracker_row:* cursors are preserved for doctor sync_freshness compatibility.
	cursors, err := st.ListCursors(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cursors {
		if !strings.HasPrefix(c.Key, "tracker_row:") {
			t.Fatalf("expected tracker_row:* cursor key prefix, got %q", c.Key)
		}
	}
}

type targetedStubTracker struct {
	stubTracker
	queriedExternalIDs []string
}

func (s *targetedStubTracker) PollTrackedRecords(_ context.Context, externalIDs []string, _ int) ([]sdk.TrackerRecord, error) {
	s.queriedExternalIDs = append([]string(nil), externalIDs...)
	return s.records, nil
}

func TestTrackerWatcherJobEmitsTrackerStatusForCancelledAndProgressOnly(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "TW", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	if _, err := st.CreateTask(ctx, "Tracked active", "triage", "dispatched", "dingtalk", "EXT-ACT", "req-tw-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateTask(ctx, "Tracked terminal", "triage", store.TaskStatusCancelled, "dingtalk", "EXT-TERM", "req-tw-2"); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{Scheduler: config.SchedulerConfig{TrackerWatchInterval: "1m"}}
	tr := &targetedStubTracker{
		stubTracker: stubTracker{
			records: []sdk.TrackerRecord{
				{
					RecordID:   "ext-prog",
					ExternalID: "EXT-ACT",
					Title:      "In progress heartbeat",
					Status:     store.TaskStatusInProgress,
					Fields: map[string]any{
						"progress_only":    true,
						"last_activity_at": "2026-12-15T20:14:52Z",
					},
					Hash: "h-prog-1",
				},
				{
					RecordID:   "ext-cancel",
					ExternalID: "EXT-ACT",
					Title:      "External cancelled",
					Status:     store.TaskStatusCancelled,
					Hash:       "h-cancel-1",
				},
			},
		},
	}

	var emitted []sdk.Event
	job := NewTrackerWatcherJob(cfg, st, []sdk.WatchableTracker{tr}, func(_ context.Context, ev sdk.Event) error {
		emitted = append(emitted, ev)
		return nil
	})
	res, err := job.Run(ctx, false)
	if err != nil {
		t.Fatalf("TrackerWatcherJob.Run failed: %v", err)
	}
	if len(tr.queriedExternalIDs) != 1 || tr.queriedExternalIDs[0] != "EXT-ACT" {
		t.Fatalf("expected only non-terminal EXT-ACT passed to PollTrackedRecords, got %v", tr.queriedExternalIDs)
	}
	if res.Changed != 2 || len(emitted) != 2 {
		t.Fatalf("expected 2 tracker_status events, got res=%+v emitted=%+v", res, emitted)
	}
	if emitted[0].Kind != sdk.EventKindTrackerStatus || emitted[0].Metadata["last_activity_at"] != "2026-12-15T20:14:52Z" ||
		emitted[1].Kind != sdk.EventKindTrackerStatus || emitted[1].Metadata["status"] != store.TaskStatusCancelled {
		t.Fatalf("unexpected tracker_status events: %+v", emitted)
	}
}

type stubIssueForgeTracker struct {
	mu      sync.Mutex
	synced  map[string]string
	fields  map[string]map[string]any
	syncErr error
}

func (s *stubIssueForgeTracker) Name() string { return "stub_orch" }
func (s *stubIssueForgeTracker) SyncTask(_ context.Context, taskID, status string, fields map[string]any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.synced == nil {
		s.synced = make(map[string]string)
		s.fields = make(map[string]map[string]any)
	}
	s.synced[taskID] = status
	cp := make(map[string]any, len(fields))
	for k, v := range fields {
		cp[k] = v
	}
	s.fields[taskID] = cp
	return s.syncErr
}
func (s *stubIssueForgeTracker) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: s.Name(), Kind: "tracker", State: sdk.HealthHealthy}
}

func TestForgePRReconcilerDualConditionIssueAutoCloseAndNoWakeSync(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "FP", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	var (
		mu           sync.Mutex
		closedIssues = make(map[int]bool)
		issueNotes   = make(map[int][]string)
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		// MR #201: squash-merged in GitLab (state=closed + squash_commit_sha).
		case r.Method == http.MethodGet && r.URL.EscapedPath() == "/api/v4/projects/org%2Fapp/merge_requests/201":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"iid":               201,
				"title":             "Fix login Refs org/tracker#77",
				"state":             "closed",
				"squash_commit_sha": "deadbeef1234",
				"source_branch":     "agent/fix/FP-201",
				"target_branch":     "main",
				"web_url":           "https://gitlab.example.com/org/app/-/merge_requests/201",
			})
		// MR #202: closed WITHOUT merge.
		case r.Method == http.MethodGet && r.URL.EscapedPath() == "/api/v4/projects/org%2Fapp/merge_requests/202":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"iid":           202,
				"title":         "Abandoned PR Refs org/tracker#78",
				"state":         "closed",
				"source_branch": "agent/fix/FP-202",
				"target_branch": "main",
				"web_url":       "https://gitlab.example.com/org/app/-/merge_requests/202",
			})
		// MR #203: still opened (not merged).
		case r.Method == http.MethodGet && r.URL.EscapedPath() == "/api/v4/projects/org%2Fapp/merge_requests/203":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"iid":           203,
				"title":         "Open PR Refs org/tracker#79",
				"state":         "opened",
				"source_branch": "agent/fix/FP-203",
				"target_branch": "main",
			})
		// MR #204: merged normally for pr_open task.
		case r.Method == http.MethodGet && r.URL.EscapedPath() == "/api/v4/projects/org%2Fapp/merge_requests/204":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"iid":              204,
				"title":            "Merged PR Refs org/tracker#80",
				"state":            "merged",
				"merge_commit_sha": "cafebabe5678",
				"source_branch":    "agent/feat/FP-204",
				"target_branch":    "main",
				"web_url":          "https://gitlab.example.com/org/app/-/merge_requests/204",
			})
		// Issue lookups/notes/close for org/tracker#77..81.
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.EscapedPath(), "/api/v4/projects/org%2Ftracker/issues/"):
			parts := strings.Split(r.URL.Path, "/")
			numStr := parts[len(parts)-1]
			var num int
			for _, ch := range numStr {
				num = num*10 + int(ch-'0')
			}
			mu.Lock()
			isClosed := closedIssues[num]
			mu.Unlock()
			state := "opened"
			if isClosed {
				state = "closed"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"iid": num, "title": "Issue", "state": state})
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.EscapedPath(), "/api/v4/projects/org%2Ftracker/issues/") && strings.HasSuffix(r.URL.EscapedPath(), "/notes"):
			parts := strings.Split(r.URL.Path, "/")
			numStr := parts[len(parts)-2]
			var num int
			for _, ch := range numStr {
				num = num*10 + int(ch-'0')
			}
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			mu.Lock()
			issueNotes[num] = append(issueNotes[num], payload["body"].(string))
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 1})
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.EscapedPath(), "/api/v4/projects/org%2Ftracker/issues/"):
			parts := strings.Split(r.URL.Path, "/")
			numStr := parts[len(parts)-1]
			var num int
			for _, ch := range numStr {
				num = num*10 + int(ch-'0')
			}
			mu.Lock()
			closedIssues[num] = true
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"iid": num, "state": "closed"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	t.Setenv("RECON_GL_TOKEN", "glpat-reconcile-test")
	cfg := &config.Config{
		WorkspaceRoot: t.TempDir(),
		Repos: map[string]config.RepoConfig{
			"app": {
				Short:    "app",
				Forge:    forge.KindGitLab,
				APIBase:  srv.URL + "/api/v4",
				Owner:    "org",
				Repo:     "app",
				TokenEnv: "RECON_GL_TOKEN",
			},
		},
	}

	// 1. Task done locally + MR #201 squash-merged => SHOULD auto-close #77 + sync no_wake:true.
	tDoneSquash, err := st.CreateTask(ctx, "Done squash Refs org/tracker#77", "dev", "done", "cli", "EXT-77", "req-201")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateTask(ctx, tDoneSquash.ID, store.TaskPatch{Repo: "app", PRNumber: 201, SourceRef: "Refs org/tracker#77"}); err != nil {
		t.Fatal(err)
	}

	// 2. Task pr_open + MR #202 closed WITHOUT merge => MUST NOT auto-close #78.
	tClosedNoMerge, err := st.CreateTask(ctx, "Closed without merge", "dev", store.TaskStatusPROpen, "cli", "EXT-78", "req-202")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateTask(ctx, tClosedNoMerge.ID, store.TaskPatch{Repo: "app", PRNumber: 202, SourceRef: "Refs org/tracker#78"}); err != nil {
		t.Fatal(err)
	}

	// 3. Task done locally + MR #203 still open (not merged) => MUST NOT auto-close #79.
	tDoneOpenMR, err := st.CreateTask(ctx, "Done but MR open", "dev", "done", "cli", "EXT-79", "req-203")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateTask(ctx, tDoneOpenMR.ID, store.TaskPatch{Repo: "app", PRNumber: 203, SourceRef: "Refs org/tracker#79"}); err != nil {
		t.Fatal(err)
	}

	// 4. Task pr_open + MR #204 merged => transitions to merged + SHOULD auto-close #80 + sync no_wake:true.
	tPROpenMerged, err := st.CreateTask(ctx, "PR open merged", "dev", store.TaskStatusPROpen, "cli", "EXT-80", "req-204")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateTask(ctx, tPROpenMerged.ID, store.TaskPatch{Repo: "app", PRNumber: 204, SourceRef: "Refs org/tracker#80"}); err != nil {
		t.Fatal(err)
	}

	// 5. Task in_progress (NOT done!) + MR #201 merged => MUST NOT auto-close #81.
	tInProgressMergedMR, err := st.CreateTask(ctx, "Still working", "dev", store.TaskStatusInProgress, "cli", "EXT-81", "req-205")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateTask(ctx, tInProgressMergedMR.ID, store.TaskPatch{Repo: "app", PRNumber: 201, SourceRef: "Refs org/tracker#81"}); err != nil {
		t.Fatal(err)
	}

	tr := &stubIssueForgeTracker{}
	job := NewForgePRReconcilerJob(cfg, st, []sdk.Tracker{tr})

	res, err := job.Run(ctx, false)
	if err != nil {
		t.Fatalf("ForgePRReconcilerJob.Run failed: %v", err)
	}
	if res.Changed != 3 {
		t.Fatalf("expected 3 changed tasks (done+squash, closed, pr_open+merged), got %+v", res)
	}

	mu.Lock()
	c77 := closedIssues[77]
	c78 := closedIssues[78]
	c79 := closedIssues[79]
	c80 := closedIssues[80]
	c81 := closedIssues[81]
	notes77 := append([]string(nil), issueNotes[77]...)
	mu.Unlock()

	if !c77 {
		t.Fatal("expected squash-merged MR + done task to auto-close issue #77")
	}
	if c78 {
		t.Fatal("expected closed-without-merge MR NOT to auto-close issue #78")
	}
	if c79 {
		t.Fatal("expected unmerged open MR + done task NOT to auto-close issue #79")
	}
	if !c80 {
		t.Fatal("expected merged MR + reconciled pr_open task to auto-close issue #80")
	}
	if c81 {
		t.Fatal("expected in_progress task NOT to auto-close issue #81 even with merged MR")
	}
	if len(notes77) != 1 || !strings.Contains(notes77[0], "PR #201 merged") {
		t.Fatalf("expected auto-close audit note on #77, got %#v", notes77)
	}

	// Verify Tracker.SyncTask was invoked with no_wake=true and external_id.
	tr.mu.Lock()
	f77 := tr.fields[tDoneSquash.ID]
	f80 := tr.fields[tPROpenMerged.ID]
	s77 := tr.synced[tDoneSquash.ID]
	s80 := tr.synced[tPROpenMerged.ID]
	tr.mu.Unlock()

	if s77 != store.TaskStatusMerged || f77[sdk.TrackerSyncFieldNoWake] != true || f77["external_id"] != "EXT-77" {
		t.Fatalf("expected silent no_wake=true tracker sync for %s, got status=%q fields=%#v", tDoneSquash.ID, s77, f77)
	}
	if s80 != store.TaskStatusMerged || f80[sdk.TrackerSyncFieldNoWake] != true || f80["external_id"] != "EXT-80" {
		t.Fatalf("expected silent no_wake=true tracker sync for %s, got status=%q fields=%#v", tPROpenMerged.ID, s80, f80)
	}

	// Re-run must be idempotent: #77 and #80 already recorded as auto-closed.
	res2, err := job.Run(ctx, false)
	if err != nil {
		t.Fatalf("second ForgePRReconcilerJob.Run failed: %v", err)
	}
	if res2.Changed != 0 {
		t.Fatalf("expected 0 changes on idempotent second run, got %+v", res2)
	}
}

type stubResolvedTaskCurator struct {
	mu    sync.Mutex
	calls []string
	err   error
}

func (s *stubResolvedTaskCurator) CurateFromResolvedTask(_ context.Context, task store.Task, resolutionSummary string) (knowledge.DraftProposeResult, error) {
	s.mu.Lock()
	s.calls = append(s.calls, task.ID+"|"+resolutionSummary)
	s.mu.Unlock()
	if s.err != nil {
		return knowledge.DraftProposeResult{}, s.err
	}
	return knowledge.DraftProposeResult{DraftID: "dft-" + task.ID, VaultID: "default"}, nil
}

func TestForgePRReconcilerTriggersCurateOnMergedMRAndFailsOpen(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "WT", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	tMerged, err := st.CreateTask(ctx, "Fix HTTP 503 pg pool exhaustion", "dev", store.TaskStatusPROpen, "cli", "", "req-m")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateTaskStatus(ctx, tMerged.ID, store.TaskStatusPROpen, "svc", 301, "https://forge.example/pr/301", ""); err != nil {
		t.Fatal(err)
	}

	tClosed, err := st.CreateTask(ctx, "Abandoned experiment", "dev", store.TaskStatusPROpen, "cli", "", "req-cl")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateTaskStatus(ctx, tClosed.ID, store.TaskStatusPROpen, "svc", 302, "https://forge.example/pr/302", ""); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Repos: map[string]config.RepoConfig{
			"svc": {Forge: "github", Owner: "org", Repo: "svc"},
		},
		Scheduler: config.SchedulerConfig{PRReconcileInterval: "5m"},
	}

	job := NewForgePRReconcilerJob(cfg, st, nil)
	job.fetcher = func(_ context.Context, _ config.RepoConfig, prNumber int) (sdk.PRSummary, error) {
		switch prNumber {
		case 301:
			return sdk.PRSummary{Number: 301, State: "merged", Merged: true, Title: "Fix pool exhaustion", HTMLURL: "https://forge.example/pr/301"}, nil
		case 302:
			return sdk.PRSummary{Number: 302, State: "closed", Merged: false, Title: "Abandoned PR", HTMLURL: "https://forge.example/pr/302"}, nil
		default:
			return sdk.PRSummary{}, errors.New("unexpected PR")
		}
	}

	curator := &stubResolvedTaskCurator{err: errors.New("transient vault write error")}
	job.SetCurator(curator)

	// Dry run must NOT curate or mutate tasks.
	if _, err := job.Run(ctx, true); err != nil {
		t.Fatalf("dry-run ForgePRReconcilerJob failed: %v", err)
	}
	if len(curator.calls) != 0 {
		t.Fatalf("expected 0 curation calls on dry-run, got %v", curator.calls)
	}

	// Real run: merged PR triggers curation, closed-without-merge does not, and curator failure does NOT fail reconciliation.
	res, err := job.Run(ctx, false)
	if err != nil {
		t.Fatalf("expected fail-open reconciliation when curator errors, got %v", err)
	}
	if res.Changed != 2 {
		t.Fatalf("expected 2 reconciled tasks, got %+v", res)
	}
	if len(curator.calls) != 1 || !strings.HasPrefix(curator.calls[0], tMerged.ID+"|") {
		t.Fatalf("expected exactly 1 curation call for merged task %s, got %v", tMerged.ID, curator.calls)
	}
	gotMerged, err := st.GetTask(ctx, tMerged.ID)
	if err != nil || gotMerged.Status != store.TaskStatusMerged {
		t.Fatalf("expected merged task archived even when curator fails, got %+v err=%v", gotMerged, err)
	}

	// Verify real AutoCurateOnClose config + local vault path creates 5-section SRE Runbook candidate draft.
	tmp := t.TempDir()
	vaultDir := filepath.Join(tmp, "vault")
	if err := os.MkdirAll(filepath.Join(vaultDir, "00-Drafts"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(vaultDir, "01-Notes"), 0o750); err != nil {
		t.Fatal(err)
	}
	tAuto, err := st.CreateTask(ctx, "Auto-curate PR #303 pool fix", "dev", store.TaskStatusPROpen, "cli", "", "req-auto")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateTaskStatus(ctx, tAuto.ID, store.TaskStatusPROpen, "svc", 303, "https://forge.example/pr/303", ""); err != nil {
		t.Fatal(err)
	}

	cfgAuto := &config.Config{
		Repos: map[string]config.RepoConfig{
			"svc": {Forge: "github", Owner: "org", Repo: "svc"},
		},
		Scheduler: config.SchedulerConfig{PRReconcileInterval: "5m"},
		Knowledge: config.KnowledgeConfig{
			Enabled:           true,
			AutoCurateOnClose: true,
			Vaults: []config.VaultConfig{
				{
					ID:           "default",
					Mode:         config.VaultModeLocal,
					RootPath:     vaultDir,
					DraftsDir:    "00-Drafts",
					PublishedDir: "01-Notes",
				},
			},
		},
	}
	jobAuto := NewForgePRReconcilerJob(cfgAuto, st, nil)
	jobAuto.fetcher = func(_ context.Context, _ config.RepoConfig, prNumber int) (sdk.PRSummary, error) {
		return sdk.PRSummary{Number: prNumber, State: "merged", Merged: true, Title: "Tune DB pool", HTMLURL: "https://forge.example/pr/303"}, nil
	}
	if _, err := jobAuto.Run(ctx, false); err != nil {
		t.Fatalf("jobAuto.Run failed: %v", err)
	}
	drafts, err := st.ListKBDrafts(ctx, "default", store.KBDraftStatusPendingReview, 10)
	if err != nil || len(drafts) != 1 {
		t.Fatalf("expected 1 auto-curated pending draft after MR merge, got %+v err=%v", drafts, err)
	}
	rawDraft, err := os.ReadFile(filepath.Join(vaultDir, filepath.FromSlash(drafts[0].DraftRelPath)))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawDraft), "## 1. Applicable Scenarios & Trigger Signals") {
		t.Fatalf("expected 5-section SRE runbook headings in auto-curated draft:\n%s", string(rawDraft))
	}
}

type stubActivityChannel struct {
	name   string
	active bool
	actor  string
}

func (c *stubActivityChannel) Name() string { return c.name }
func (c *stubActivityChannel) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{State: sdk.HealthHealthy}
}
func (c *stubActivityChannel) Send(_ context.Context, _, _ string, _ map[string]string) error {
	return nil
}
func (c *stubActivityChannel) HasActorActivitySince(_ context.Context, _, _ string, _ time.Time, _ []string) (bool, string, error) {
	return c.active, c.actor, nil
}

type stubSilentTracker struct {
	syncs []map[string]any
}

func (t *stubSilentTracker) Name() string { return "multica" }
func (t *stubSilentTracker) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{State: sdk.HealthHealthy}
}
func (t *stubSilentTracker) SyncTask(_ context.Context, _ string, _ string, fields map[string]any) error {
	t.syncs = append(t.syncs, fields)
	return nil
}

func TestRadarAutoResolveRespectsUnreadWatermarkAndSilentClosesTracker(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "RDR", config.GateAllManual, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	task, err := st.CreateTask(ctx, "API 502", "triage", store.TaskStatusPending, "dingtalk", "ISS-99", "req-rdr-1")
	if err != nil {
		t.Fatal(err)
	}
	payload := store.ApprovalPayload{
		TaskID:          task.ID,
		SourceChatID:    "cid_rdr_1",
		SourceMessageID: "msg-1",
		DraftReply:      "Draft reply",
		Metadata: map[string]string{
			"external_id": "ISS-99",
		},
	}
	rawPayload, _ := json.Marshal(payload)
	apr, err := st.CreateApproval(ctx, store.Approval{
		Kind:        store.ApprovalKindDraftReply,
		TargetAgent: "triage",
		Subject:     "API 502",
		PayloadJSON: string(rawPayload),
		Channel:     "dingtalk",
		ThreadID:    "dm:owner-1",
	})
	if err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Gate: config.GateConfig{OwnerIDs: []string{"owner-1"}},
	}
	ch := &stubActivityChannel{name: "dingtalk", active: true, actor: "owner-1"}
	tr := &stubSilentTracker{}
	wm := intake.NewFollowupWatermarkTracker()
	wm.RecordFollowup("cid_rdr_1", "msg-followup-2", time.Now().UTC().Add(time.Minute))

	job := NewRadarAutoResolveJob(cfg, st, []sdk.Channel{ch})
	job.SetTrackers([]sdk.Tracker{tr})
	job.SetFollowupWatermarks(wm)

	// 1. Blocked while unread followup watermark is active.
	res1, err := job.Run(ctx, false)
	if err != nil {
		t.Fatalf("Run 1 failed: %v", err)
	}
	if res1.Changed != 0 || len(tr.syncs) != 0 {
		t.Fatalf("expected unread followup watermark to block auto-resolve, got changed=%d syncs=%d", res1.Changed, len(tr.syncs))
	}

	// 2. Once followup is consumed, Track B auto-resolves AND silently closes external task (no_wake=true).
	wm.ConsumeFollowup("cid_rdr_1", "msg-followup-2")
	res2, err := job.Run(ctx, false)
	if err != nil {
		t.Fatalf("Run 2 failed: %v", err)
	}
	if res2.Changed != 1 {
		t.Fatalf("expected 1 auto-resolved approval, got %+v", res2)
	}
	gotApr, err := st.GetApproval(ctx, apr.ID)
	if err != nil || gotApr.Status != store.ApprovalResolvedByOwner {
		t.Fatalf("expected approval resolved_by_owner, got %+v err=%v", gotApr, err)
	}
	gotTask, err := st.GetTask(ctx, task.ID)
	if err != nil || gotTask.Status != store.TaskStatusClosed {
		t.Fatalf("expected linked task closed, got %+v err=%v", gotTask, err)
	}
	if len(tr.syncs) != 1 || tr.syncs[0][sdk.TrackerSyncFieldNoWake] != true || tr.syncs[0]["external_id"] != "ISS-99" {
		t.Fatalf("expected silent no_wake=true tracker sync for ISS-99, got %+v", tr.syncs)
	}
}

func TestTrackerWatcherJobAdvancesWhenNewHashSortsLowerThanPrevious(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "TW", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	cfg := &config.Config{Scheduler: config.SchedulerConfig{TrackerWatchInterval: "1m"}}
	tr := &targetedStubTracker{
		stubTracker: stubTracker{
			records: []sdk.TrackerRecord{
				{
					RecordID:   "ext-order-1",
					ExternalID: "EXT-ORD-1",
					Title:      "In progress",
					Status:     store.TaskStatusInProgress,
					Fields: map[string]any{
						"progress_only": true,
					},
					Hash: "ffff_in_progress",
				},
			},
		},
	}

	var emitted []sdk.Event
	job := NewTrackerWatcherJob(cfg, st, []sdk.WatchableTracker{tr}, func(_ context.Context, ev sdk.Event) error {
		emitted = append(emitted, ev)
		return nil
	})

	// Run 1: in_progress hash sorts high ("ffff_in_progress").
	res1, err := job.Run(ctx, false)
	if err != nil || res1.Changed != 1 || len(emitted) != 1 {
		t.Fatalf("expected Run 1 Changed=1 emitted=1, got res=%+v emitted=%d err=%v", res1, len(emitted), err)
	}

	// Run 2: transition to done with hash that sorts lexicographically LOWER ("0000_done").
	tr.records = []sdk.TrackerRecord{
		{
			RecordID:   "ext-order-1",
			ExternalID: "EXT-ORD-1",
			Title:      "Completed",
			Status:     "done",
			Hash:       "0000_done",
		},
	}
	res2, err := job.Run(ctx, false)
	if err != nil || res2.Changed != 1 || len(emitted) != 2 {
		t.Fatalf("expected Run 2 Changed=1 emitted=2 when new hash sorts lower, got res=%+v emitted=%d err=%v", res2, len(emitted), err)
	}
	if emitted[1].Kind != sdk.EventKindTrackerReport {
		t.Fatalf("expected Run 2 event kind %q, got %q", sdk.EventKindTrackerReport, emitted[1].Kind)
	}

	// Run 3: repeat same done hash must deduplicate cleanly (Changed=0).
	res3, err := job.Run(ctx, false)
	if err != nil || res3.Changed != 0 || len(emitted) != 2 {
		t.Fatalf("expected Run 3 duplicate hash to be deduplicated, got res=%+v emitted=%d err=%v", res3, len(emitted), err)
	}
}
