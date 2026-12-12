package execrt

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/store"
)

type fakeLeaseEntry struct {
	req       store.CoordinationLeaseRequest
	expiresAt time.Time
}

type fakeBudgetLeaseStore struct {
	mu     sync.Mutex
	leases map[string]fakeLeaseEntry
	now    time.Time
	renews int
}

func newFakeBudgetLeaseStore() *fakeBudgetLeaseStore {
	return &fakeBudgetLeaseStore{
		leases: make(map[string]fakeLeaseEntry),
		now:    time.Now().UTC(),
	}
}

func (f *fakeBudgetLeaseStore) key(scope, leaseKey string) string {
	return scope + "\x00" + leaseKey
}

func (f *fakeBudgetLeaseStore) advance(d time.Duration) {
	f.mu.Lock()
	f.now = f.now.Add(d)
	f.mu.Unlock()
}

func (f *fakeBudgetLeaseStore) renewCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.renews
}

func (f *fakeBudgetLeaseStore) pruneLocked(scope string) {
	for k, ent := range f.leases {
		if ent.req.Scope == scope && !ent.expiresAt.After(f.now) {
			delete(f.leases, k)
		}
	}
}

func (f *fakeBudgetLeaseStore) countsLocked(scope string) store.CoordinationLeaseCounts {
	var c store.CoordinationLeaseCounts
	for _, ent := range f.leases {
		if ent.req.Scope != scope || !ent.expiresAt.After(f.now) {
			continue
		}
		c.Total++
		if ent.req.Tier != string(BudgetSlotInteractive) {
			c.Background++
		}
		if ent.req.Tier == string(BudgetSlotBackgroundPoll) {
			c.BackgroundPoll++
		}
	}
	return c
}

func (f *fakeBudgetLeaseStore) TryAcquireCoordinationLease(_ context.Context, req store.CoordinationLeaseRequest) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pruneLocked(req.Scope)
	counts := f.countsLocked(req.Scope)
	if req.Total > 0 && counts.Total >= req.Total {
		return false, nil
	}
	switch req.Tier {
	case string(BudgetSlotInteractive):
	case string(BudgetSlotBackgroundPoll):
		if req.MaxBackgroundPoll > 0 && counts.BackgroundPoll >= req.MaxBackgroundPoll {
			return false, nil
		}
		if req.MaxBackground > 0 && counts.Background >= req.MaxBackground {
			return false, nil
		}
	default:
		if req.MaxBackground > 0 && counts.Background >= req.MaxBackground {
			return false, nil
		}
	}
	f.leases[f.key(req.Scope, req.LeaseKey)] = fakeLeaseEntry{
		req:       req,
		expiresAt: f.now.Add(req.TTL),
	}
	return true, nil
}

func (f *fakeBudgetLeaseStore) RenewCoordinationLease(_ context.Context, scope, leaseKey string, ttl time.Duration) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := f.key(scope, leaseKey)
	ent, ok := f.leases[k]
	if !ok || !ent.expiresAt.After(f.now) {
		return false, nil
	}
	ent.expiresAt = f.now.Add(ttl)
	f.leases[k] = ent
	f.renews++
	return true, nil
}

func (f *fakeBudgetLeaseStore) ReleaseCoordinationLease(_ context.Context, scope, leaseKey string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.leases, f.key(scope, leaseKey))
	return nil
}

func (f *fakeBudgetLeaseStore) CountCoordinationLeases(_ context.Context, scope string) (store.CoordinationLeaseCounts, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pruneLocked(scope)
	return f.countsLocked(scope), nil
}

func TestStoreBudgetCoordinatorSharedClusterCapsAndExpiry(t *testing.T) {
	st := newFakeBudgetLeaseStore()
	opts := StoreBudgetCoordinatorOptions{
		Scope:               "subprocess",
		Total:               3,
		ReservedInteractive: 1, // maxBackground = 2, maxBackgroundPoll = 1
		LeaseTTL:            30 * time.Millisecond,
		PollInterval:        5 * time.Millisecond,
	}
	optsA := opts
	optsA.HolderID = "replica-a"
	optsB := opts
	optsB.HolderID = "replica-b"

	bA := NewSubprocessBudgetWithCoordinator(NewStoreBudgetCoordinator(st, optsA))
	bB := NewSubprocessBudgetWithCoordinator(NewStoreBudgetCoordinator(st, optsB))

	if got := bA.BackgroundPollLimit(); got != 1 {
		t.Fatalf("expected BackgroundPollLimit=1, got %d", got)
	}

	ctx := context.Background()
	relPoll, err := bA.AcquireBackgroundPoll(ctx)
	if err != nil {
		t.Fatalf("replica A AcquireBackgroundPoll failed: %v", err)
	}
	// Second background_poll across cluster must block because maxBackgroundPoll=1.
	shortCtx, shortCancel := context.WithTimeout(ctx, 25*time.Millisecond)
	if _, pollErr := bB.AcquireBackgroundPoll(shortCtx); pollErr == nil {
		shortCancel()
		t.Fatal("expected replica B AcquireBackgroundPoll to block at cluster limit=1")
	}
	shortCancel()

	// Replica A takes the 2nd background slot (maxBackground=2 now full).
	relBg, err := bA.Acquire(ctx, false)
	if err != nil {
		t.Fatalf("replica A Acquire background failed: %v", err)
	}

	inTot, inBg, tot, res := bB.Stats()
	if inTot != 2 || inBg != 2 || tot != 3 || res != 1 {
		t.Fatalf("unexpected cluster stats from replica B: totalUsed=%d bgUsed=%d tot=%d res=%d", inTot, inBg, tot, res)
	}
	inPoll, limPoll := bB.BackgroundPollStats()
	if inPoll != 1 || limPoll != 1 {
		t.Fatalf("unexpected poll stats: inPoll=%d lim=%d", inPoll, limPoll)
	}

	// Replica B background acquire blocks, while interactive acquire succeeds via reserved slot.
	bgWaitCtx, bgWaitCancel := context.WithTimeout(ctx, 25*time.Millisecond)
	if _, bgErr := bB.Acquire(bgWaitCtx, false); bgErr == nil {
		bgWaitCancel()
		t.Fatal("expected replica B background Acquire to block at maxBackground=2")
	}
	bgWaitCancel()

	relInter, err := bB.Acquire(ctx, true)
	if err != nil {
		t.Fatalf("replica B interactive Acquire should succeed using reserved slot: %v", err)
	}

	// Wait briefly to confirm background lease renewal runs cleanly under -race.
	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) && st.renewCount() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if st.renewCount() == 0 {
		t.Fatal("expected active lease renewal to tick while slot held")
	}

	// Release replica A's background slot -> replica B can now acquire background.
	relBg()
	relBgB, err := bB.Acquire(ctx, false)
	if err != nil {
		t.Fatalf("replica B Acquire background after release failed: %v", err)
	}

	relInter()
	relBgB()
	relPoll()

	inTot, inBg, _, _ = bA.Stats()
	if inTot != 0 || inBg != 0 {
		t.Fatalf("expected all slots released, got total=%d bg=%d", inTot, inBg)
	}

	// Crashed holder lease expiry recovery: inject an already-expiring lease and advance clock.
	_, err = st.TryAcquireCoordinationLease(ctx, store.CoordinationLeaseRequest{
		Scope:             "subprocess",
		LeaseKey:          "crashed-pod-1",
		HolderID:          "dead-pod",
		Tier:              string(BudgetSlotBackground),
		Total:             3,
		MaxBackground:     2,
		MaxBackgroundPoll: 1,
		TTL:               10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("inject stale lease failed: %v", err)
	}
	st.advance(50 * time.Millisecond)
	inTot, _, _, _ = bA.Stats()
	if inTot != 0 {
		t.Fatalf("expected expired lease to be pruned, got inTot=%d", inTot)
	}
}

func TestSubprocessBudgetCoordinatorPluggability(t *testing.T) {
	b := NewSubprocessBudget(4, 1)
	if _, ok := b.Coordinator().(*inMemoryBudgetCoordinator); !ok {
		t.Fatalf("expected default inMemoryBudgetCoordinator, got %T", b.Coordinator())
	}
	st := newFakeBudgetLeaseStore()
	custom := NewStoreBudgetCoordinator(st, StoreBudgetCoordinatorOptions{Total: 4, ReservedInteractive: 1})
	b.SetCoordinator(custom)
	if b.Coordinator() != custom {
		t.Fatal("expected SetCoordinator to replace coordinator")
	}
	b.SetCoordinator(nil)
	if _, ok := b.Coordinator().(*inMemoryBudgetCoordinator); !ok {
		t.Fatalf("expected SetCoordinator(nil) to restore inMemoryBudgetCoordinator, got %T", b.Coordinator())
	}
}
