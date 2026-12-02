package scheduler

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type fakeClaimingDeferredStore struct {
	pending    []store.DeferredEvent
	claimCalls int
	listCalls  int
	replayed   []string
}

func (f *fakeClaimingDeferredStore) EnqueueDeferredEvent(context.Context, string, string, string, string, time.Duration, int) (store.DeferredEvent, bool, error) {
	return store.DeferredEvent{}, false, nil
}
func (f *fakeClaimingDeferredStore) ListPendingDeferredEvents(context.Context, int) ([]store.DeferredEvent, error) {
	f.listCalls++
	return f.pending, nil
}
func (f *fakeClaimingDeferredStore) ListDeadLetterDeferredEvents(context.Context, int) ([]store.DeferredEvent, error) {
	return nil, nil
}
func (f *fakeClaimingDeferredStore) ClaimPendingDeferredEvents(context.Context, int) ([]store.DeferredEvent, error) {
	f.claimCalls++
	return f.pending, nil
}
func (f *fakeClaimingDeferredStore) MarkDeferredReplayed(_ context.Context, id string) error {
	f.replayed = append(f.replayed, id)
	return nil
}
func (f *fakeClaimingDeferredStore) IncrementDeferredAttempt(context.Context, string, string) error {
	return nil
}
func (f *fakeClaimingDeferredStore) PruneExpiredDeferredEvents(context.Context) (int64, error) {
	return 0, nil
}
func (f *fakeClaimingDeferredStore) RecordAudit(context.Context, store.AuditEntry) error { return nil }
func (f *fakeClaimingDeferredStore) ListAudits(context.Context, int) ([]store.AuditEntry, error) {
	return nil, nil
}
func (f *fakeClaimingDeferredStore) QueryAudits(context.Context, store.AuditFilter) ([]store.AuditEntry, error) {
	return nil, nil
}

func TestDeferredReplayerUsesDistributedSkipLockedClaimer(t *testing.T) {
	rawEv, err := json.Marshal(sdk.Event{
		ID:      "ev-pg-1",
		Channel: "feishu",
		Text:    "hello",
	})
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeClaimingDeferredStore{
		pending: []store.DeferredEvent{
			{
				ID:              "def-1",
				Source:          "feishu",
				ExternalEventID: "ev-pg-1",
				EventJSON:       string(rawEv),
				ExpiresAt:       time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
			},
		},
	}

	replayedCount := 0
	job := NewDeferredReplayerJob(&config.Config{}, fake, nil, func(context.Context, sdk.Event) error {
		replayedCount++
		return nil
	})
	job.healthCheck = func(context.Context, string) (bool, string) { return true, "ok" }

	// dryRun=true should inspect via ListPendingDeferredEvents without locking rows.
	if _, err := job.Run(context.Background(), true); err != nil {
		t.Fatalf("dryRun failed: %v", err)
	}
	if fake.listCalls != 1 || fake.claimCalls != 0 {
		t.Fatalf("expected dryRun to call ListPendingDeferredEvents once, got list=%d claim=%d", fake.listCalls, fake.claimCalls)
	}

	// Real run should automatically use ClaimPendingDeferredEvents (FOR UPDATE SKIP LOCKED).
	res, err := job.Run(context.Background(), false)
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if fake.claimCalls != 1 || replayedCount != 1 || len(fake.replayed) != 1 || res.Changed != 1 {
		t.Fatalf("expected ClaimPendingDeferredEvents to claim and replay 1 event, got claim=%d replayedCount=%d replayed=%v res=%+v",
			fake.claimCalls, replayedCount, fake.replayed, res)
	}
}

type fakeDistributedRunnerStore struct {
	held     bool
	acquired int
	released int
}

func (f *fakeDistributedRunnerStore) RecordAudit(context.Context, store.AuditEntry) error { return nil }
func (f *fakeDistributedRunnerStore) ListAudits(context.Context, int) ([]store.AuditEntry, error) {
	return nil, nil
}
func (f *fakeDistributedRunnerStore) QueryAudits(context.Context, store.AuditFilter) ([]store.AuditEntry, error) {
	return nil, nil
}
func (f *fakeDistributedRunnerStore) AdvanceCursor(context.Context, string, string, string) (bool, error) {
	return true, nil
}
func (f *fakeDistributedRunnerStore) ListCursors(context.Context) ([]store.SyncCursor, error) {
	return nil, nil
}
func (f *fakeDistributedRunnerStore) ShouldSendAlert(context.Context, string, time.Duration) (bool, error) {
	return false, nil
}
func (f *fakeDistributedRunnerStore) MarkAlertSent(context.Context, string, string) error { return nil }
func (f *fakeDistributedRunnerStore) TryAcquireJobLock(_ context.Context, _ string) (func(context.Context) error, bool, error) {
	if f.held {
		return nil, false, nil
	}
	f.held = true
	f.acquired++
	return func(context.Context) error {
		f.held = false
		f.released++
		return nil
	}, true, nil
}

type countingJob struct {
	name string
	runs int
}

func (j *countingJob) Name() string            { return j.name }
func (j *countingJob) Interval() time.Duration { return time.Minute }
func (j *countingJob) Run(context.Context, bool) (sdk.JobResult, error) {
	j.runs++
	return sdk.JobResult{Summary: "ok"}, nil
}

func TestRunnerRespectsDistributedJobLocker(t *testing.T) {
	st := &fakeDistributedRunnerStore{}
	r := NewRunner(st, nil, nil, time.Hour)
	job := &countingJob{name: "demo_job"}
	r.Register(job)

	// Normal run acquires and releases distributed lock.
	res, err := r.RunOnce(context.Background(), "demo_job", false)
	if err != nil || job.runs != 1 || st.acquired != 1 || st.released != 1 || res.Summary != "ok" {
		t.Fatalf("unexpected normal run: res=%+v err=%v runs=%d acq=%d rel=%d", res, err, job.runs, st.acquired, st.released)
	}

	// Simulate lock held by another cluster node: RunOnce must skip cleanly without invoking job.Run.
	st.held = true
	res2, err := r.RunOnce(context.Background(), "demo_job", false)
	if err != nil || job.runs != 1 || res2.Summary != "skipped: job already running on another cluster node" {
		t.Fatalf("expected skip when locked by another node: res=%+v err=%v runs=%d", res2, err, job.runs)
	}
}
