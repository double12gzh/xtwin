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
