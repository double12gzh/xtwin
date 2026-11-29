package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type stubTracker struct {
	synced  map[string]string
	records []sdk.TrackerRecord
}

func (s *stubTracker) Name() string { return "stub_tracker" }
func (s *stubTracker) SyncTask(_ context.Context, taskID, status string, _ map[string]any) error {
	if s.synced == nil {
		s.synced = map[string]string{}
	}
	s.synced[taskID] = status
	return nil
}
func (s *stubTracker) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: "stub_tracker", Kind: "tracker", State: sdk.HealthHealthy}
}
func (s *stubTracker) PollRecords(_ context.Context, _ int) ([]sdk.TrackerRecord, error) {
	return s.records, nil
}

func TestForgePRReconcilerAndTrackerWatcherJobs(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "RD", config.GateAllManual, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	task, err := st.CreateTask(ctx, "Add endpoint", "dev", store.TaskStatusPROpen, "cli", "", "req-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateTaskStatus(ctx, task.ID, store.TaskStatusPROpen, "demo", 42, "https://example/pr/42", ""); err != nil {
		t.Fatal(err)
	}
	if err := st.AcquireSlot(ctx, "demo", task.ID, "dev", "pr"); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		WorkspaceRoot: t.TempDir(),
		Repos: map[string]config.RepoConfig{
			"demo": {Short: "demo", Forge: "github", Owner: "acme", Repo: "demo"},
		},
		Trackers: config.TrackersConfig{
			FeishuBase: &config.FeishuBaseTrackerConfig{TriggerStatuses: []string{"pending"}},
		},
	}

	tr := &stubTracker{
		records: []sdk.TrackerRecord{
			{RecordID: "rec-1", Title: "New feature", Status: "pending", Hash: "hash-a"},
			{RecordID: "rec-2", Title: "Done item", Status: "done", Hash: "hash-b"},
		},
	}

	recJob := NewForgePRReconcilerJob(cfg, st, []sdk.Tracker{tr})
	recJob.fetcher = func(_ context.Context, _ config.RepoConfig, prNum int) (sdk.PRSummary, error) {
		return sdk.PRSummary{Number: prNum, State: "closed", Merged: true, HTMLURL: "https://example/pr/42"}, nil
	}

	var emitted []sdk.Event
	watchJob := NewTrackerWatcherJob(cfg, st, []sdk.WatchableTracker{tr}, func(_ context.Context, ev sdk.Event) error {
		emitted = append(emitted, ev)
		return nil
	})

	runner := NewRunner(st, nil, nil, time.Hour)
	runner.Register(recJob)
	runner.Register(watchJob)

	res, err := runner.RunOnce(ctx, "forge_pr_reconciler", false)
	if err != nil || res.Checked != 1 || res.Changed != 1 {
		t.Fatalf("unexpected reconciler result: %#v err=%v", res, err)
	}
	if tr.synced[task.ID] != store.TaskStatusMerged {
		t.Fatalf("expected tracker synced as merged, got %#v", tr.synced)
	}
	// Verify concurrency slot was released.
	if err := st.AcquireSlot(ctx, "demo", "RD-999", "dev", "next"); err != nil {
		t.Fatalf("expected slot released after merge, got %v", err)
	}

	wRes1, err := runner.RunOnce(ctx, "tracker_watcher", false)
	if err != nil || wRes1.Changed != 1 || len(emitted) != 1 {
		t.Fatalf("expected 1 triggered row on first poll: %#v emitted=%d err=%v", wRes1, len(emitted), err)
	}
	wRes2, err := runner.RunOnce(ctx, "tracker_watcher", false)
	if err != nil || wRes2.Changed != 0 {
		t.Fatalf("expected 0 triggers on unchanged second poll, got %#v err=%v", wRes2, err)
	}

	cursors, err := st.ListCursors(ctx)
	if err != nil || len(cursors) < 2 {
		t.Fatalf("expected job & tracker sync cursors recorded, got %#v err=%v", cursors, err)
	}
}
