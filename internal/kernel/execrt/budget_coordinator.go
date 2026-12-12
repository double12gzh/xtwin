package execrt

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/double12gzh/xtwin/internal/store"
)

const (
	defaultStoreBudgetScope        = "subprocess"
	defaultStoreBudgetLeaseTTL     = 45 * time.Second
	defaultStoreBudgetPollInterval = 25 * time.Millisecond
)

// StoreBudgetCoordinatorOptions configures a store-backed distributed BudgetCoordinator.
type StoreBudgetCoordinatorOptions struct {
	Scope               string
	HolderID            string
	Total               int
	ReservedInteractive int
	LeaseTTL            time.Duration
	PollInterval        time.Duration
}

// StoreBudgetCoordinator enforces cluster-wide subprocess concurrency caps across
// horizontally scaled daemon replicas via a shared store.BudgetLeaseStore.
type StoreBudgetCoordinator struct {
	store               store.BudgetLeaseStore
	scope               string
	holderID            string
	total               int
	reservedInteractive int
	maxBackground       int
	maxBackgroundPoll   int
	leaseTTL            time.Duration
	pollInterval        time.Duration
	seq                 atomic.Uint64
}

// NewStoreBudgetCoordinator constructs a StoreBudgetCoordinator using st and opts.
func NewStoreBudgetCoordinator(st store.BudgetLeaseStore, opts StoreBudgetCoordinatorOptions) *StoreBudgetCoordinator {
	total, reserved, maxBg, maxBgPoll := normalizeBudgetLimits(opts.Total, opts.ReservedInteractive)
	scope := strings.TrimSpace(opts.Scope)
	if scope == "" {
		scope = defaultStoreBudgetScope
	}
	holder := strings.TrimSpace(opts.HolderID)
	if holder == "" {
		host, _ := os.Hostname()
		if host == "" {
			host = "node"
		}
		holder = fmt.Sprintf("%s-%d-%s", host, os.Getpid(), randomBudgetHex(4))
	}
	ttl := opts.LeaseTTL
	if ttl <= 0 {
		ttl = defaultStoreBudgetLeaseTTL
	}
	poll := opts.PollInterval
	if poll <= 0 {
		poll = defaultStoreBudgetPollInterval
	}
	return &StoreBudgetCoordinator{
		store:               st,
		scope:               scope,
		holderID:            holder,
		total:               total,
		reservedInteractive: reserved,
		maxBackground:       maxBg,
		maxBackgroundPoll:   maxBgPoll,
		leaseTTL:            ttl,
		pollInterval:        poll,
	}
}

// Acquire claims a TTL-backed distributed slot lease for kind, renewing it until the returned
// release function is invoked or ctx is canceled.
func (c *StoreBudgetCoordinator) Acquire(ctx context.Context, kind BudgetSlotKind) (func(), error) {
	if c == nil || store.IsNil(c.store) {
		return func() {}, nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	tier := string(kind)
	if tier == "" {
		tier = string(BudgetSlotBackground)
	}
	leaseKey := fmt.Sprintf("%s-%d", c.holderID, c.seq.Add(1))
	req := store.CoordinationLeaseRequest{
		Scope:             c.scope,
		LeaseKey:          leaseKey,
		HolderID:          c.holderID,
		Tier:              tier,
		Total:             c.total,
		MaxBackground:     c.maxBackground,
		MaxBackgroundPoll: c.maxBackgroundPoll,
		TTL:               c.leaseTTL,
	}

	var doneCh <-chan struct{}
	if ctx != nil {
		doneCh = ctx.Done()
	}

	for {
		acquired, err := c.store.TryAcquireCoordinationLease(ctx, req)
		if err != nil {
			return nil, err
		}
		if acquired {
			baseCtx := detachBudgetContext(ctx)
			stopRenew := make(chan struct{})
			renewDone := make(chan struct{})
			go c.renewLoop(baseCtx, leaseKey, stopRenew, renewDone)

			return sync.OnceFunc(func() {
				close(stopRenew)
				<-renewDone
				relCtx, cancel := context.WithTimeout(baseCtx, 3*time.Second)
				defer cancel()
				_ = c.store.ReleaseCoordinationLease(relCtx, c.scope, leaseKey)
			}), nil
		}

		timer := time.NewTimer(c.pollInterval)
		select {
		case <-doneCh:
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func (c *StoreBudgetCoordinator) renewLoop(baseCtx context.Context, leaseKey string, stopCh <-chan struct{}, doneCh chan<- struct{}) {
	defer close(doneCh)
	interval := c.leaseTTL / 3
	if interval < 5*time.Millisecond {
		interval = 5 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			renewCtx, cancel := context.WithTimeout(baseCtx, 2*time.Second)
			ok, err := c.store.RenewCoordinationLease(renewCtx, c.scope, leaseKey, c.leaseTTL)
			cancel()
			if err == nil && !ok {
				return
			}
		}
	}
}

// Stats returns current cluster-wide active lease occupancy and configured limits.
func (c *StoreBudgetCoordinator) Stats() BudgetStats {
	if c == nil {
		return BudgetStats{}
	}
	base := BudgetStats{
		Total:               c.total,
		ReservedInteractive: c.reservedInteractive,
		MaxBackground:       c.maxBackground,
		MaxBackgroundPoll:   c.maxBackgroundPoll,
	}
	if store.IsNil(c.store) {
		return base
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	counts, err := c.store.CountCoordinationLeases(ctx, c.scope)
	if err != nil {
		return base
	}
	base.InUseTotal = counts.Total
	base.InUseBackground = counts.Background
	base.InUseBackgroundPoll = counts.BackgroundPoll
	return base
}

func detachBudgetContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return context.WithoutCancel(ctx)
}

func randomBudgetHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "0"
	}
	return hex.EncodeToString(b)
}
