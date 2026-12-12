package runtime

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type fakeChannelLockRegistry struct {
	mu      sync.Mutex
	holders map[string]string
	verErr  map[string]error
}

func newFakeChannelLockRegistry() *fakeChannelLockRegistry {
	return &fakeChannelLockRegistry{
		holders: make(map[string]string),
		verErr:  make(map[string]error),
	}
}

func (r *fakeChannelLockRegistry) setVerifyErr(channelName string, err error) {
	r.mu.Lock()
	if err == nil {
		delete(r.verErr, channelName)
	} else {
		r.verErr[channelName] = err
	}
	r.mu.Unlock()
}

func (r *fakeChannelLockRegistry) holderOf(channelName string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.holders[channelName]
}

type fakeHAStore struct {
	store.Repository
	replicaID string
	reg       *fakeChannelLockRegistry
	leaseMu   sync.Mutex
	leases    map[string]store.CoordinationLeaseRequest
}

var (
	_ store.DistributedChannelLocker       = (*fakeHAStore)(nil)
	_ store.DistributedChannelLockVerifier = (*fakeHAStore)(nil)
	_ store.BudgetLeaseStore               = (*fakeHAStore)(nil)
)

func (s *fakeHAStore) TryAcquireChannelLock(_ context.Context, channelName string) (func(context.Context) error, bool, error) {
	s.reg.mu.Lock()
	if cur, held := s.reg.holders[channelName]; held && cur != "" {
		s.reg.mu.Unlock()
		return nil, false, nil
	}
	s.reg.holders[channelName] = s.replicaID
	s.reg.mu.Unlock()

	var once sync.Once
	release := func(context.Context) error {
		once.Do(func() {
			s.reg.mu.Lock()
			if s.reg.holders[channelName] == s.replicaID {
				delete(s.reg.holders, channelName)
			}
			s.reg.mu.Unlock()
		})
		return nil
	}
	return release, true, nil
}

func (s *fakeHAStore) VerifyChannelLock(_ context.Context, channelName string) error {
	s.reg.mu.Lock()
	defer s.reg.mu.Unlock()
	if err := s.reg.verErr[channelName]; err != nil {
		return err
	}
	if s.reg.holders[channelName] != s.replicaID {
		return errors.New("lease lost")
	}
	return nil
}

func (s *fakeHAStore) TryAcquireCoordinationLease(_ context.Context, req store.CoordinationLeaseRequest) (bool, error) {
	s.leaseMu.Lock()
	defer s.leaseMu.Unlock()
	if s.leases == nil {
		s.leases = make(map[string]store.CoordinationLeaseRequest)
	}
	s.leases[req.LeaseKey] = req
	return true, nil
}

func (s *fakeHAStore) RenewCoordinationLease(context.Context, string, string, time.Duration) (bool, error) {
	return true, nil
}

func (s *fakeHAStore) ReleaseCoordinationLease(_ context.Context, _ string, leaseKey string) error {
	s.leaseMu.Lock()
	delete(s.leases, leaseKey)
	s.leaseMu.Unlock()
	return nil
}

func (s *fakeHAStore) CountCoordinationLeases(context.Context, string) (store.CoordinationLeaseCounts, error) {
	s.leaseMu.Lock()
	defer s.leaseMu.Unlock()
	return store.CoordinationLeaseCounts{Total: len(s.leases)}, nil
}

type haCountingChannel struct {
	name          string
	active        atomic.Int32
	maxConcurrent atomic.Int32
	listenCalls   atomic.Int32
	startedCh     chan string
	replicaTag    string
}

func (c *haCountingChannel) Name() string { return c.name }
func (c *haCountingChannel) Send(context.Context, string, string, map[string]string) error {
	return nil
}
func (c *haCountingChannel) Health(context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: c.name, Kind: string(sdk.PluginKindChannel), State: sdk.HealthHealthy}
}
func (c *haCountingChannel) Listen(ctx context.Context, _ func(context.Context, sdk.Event)) error {
	c.listenCalls.Add(1)
	cur := c.active.Add(1)
	for {
		prev := c.maxConcurrent.Load()
		if cur <= prev || c.maxConcurrent.CompareAndSwap(prev, cur) {
			break
		}
	}
	if c.startedCh != nil {
		select {
		case c.startedCh <- c.replicaTag:
		default:
		}
	}
	<-ctx.Done()
	c.active.Add(-1)
	return ctx.Err()
}

func TestDualReplicaServeableChannelLeaderElectionAndFailover(t *testing.T) {
	reg := newFakeChannelLockRegistry()
	baseStoreA, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "a"), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = baseStoreA.Close() }()
	baseStoreB, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "b"), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = baseStoreB.Close() }()

	stA := &fakeHAStore{Repository: baseStoreA, replicaID: "replica-a", reg: reg}
	stB := &fakeHAStore{Repository: baseStoreB, replicaID: "replica-b", reg: reg}

	startedCh := make(chan string, 8)
	chA := &haCountingChannel{name: "feishu", startedCh: startedCh, replicaTag: "replica-a"}
	chB := &haCountingChannel{name: "feishu", startedCh: startedCh, replicaTag: "replica-b"}

	mkContainer := func(st store.Repository, ch sdk.Channel) *Container {
		ws := t.TempDir()
		cfgPath := writeTestWorkspaceConfig(t, ws, "scheduler:\n  enabled: false\n")
		cfg, cfgErr := config.Load(ws, cfgPath)
		if cfgErr != nil {
			t.Fatalf("config.Load: %v", cfgErr)
		}
		regSDK := sdk.NewRegistry()
		_ = regSDK.RegisterExecutor(testEchoExecutor{})
		_ = regSDK.RegisterChannel(ch)
		host, hErr := pluginhost.Load(cfg, regSDK)
		if hErr != nil {
			t.Fatalf("pluginhost.Load: %v", hErr)
		}
		return &Container{
			Config:   cfg,
			Store:    st,
			Host:     host,
			registry: regSDK,
		}
	}

	cA := mkContainer(stA, chA)
	cB := mkContainer(stB, chB)

	haOpts := HAOptions{
		StandbyPollInterval: 15 * time.Millisecond,
		LeaseVerifyInterval: 15 * time.Millisecond,
		RetryInterval:       15 * time.Millisecond,
	}

	ctxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()
	ctxB, cancelB := context.WithCancel(context.Background())
	defer cancelB()

	errChA := make(chan error, 1)
	errChB := make(chan error, 1)
	go func() { errChA <- cA.Serve(ctxA, ServeOptions{HA: haOpts}) }()
	go func() { errChB <- cB.Serve(ctxB, ServeOptions{HA: haOpts}) }()

	// Exactly one replica must acquire leadership and start Listen.
	var firstLeader string
	select {
	case firstLeader = <-startedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial channel leader")
	}

	// Standby must remain inactive while leader holds the lease.
	select {
	case second := <-startedCh:
		t.Fatalf("expected only one active leader at a time, got second start from %q while %q active", second, firstLeader)
	case <-time.After(80 * time.Millisecond):
	}

	// Cancel whichever replica won first -> the standby replica must automatically take over!
	var (
		standbyTag string
		standbyErr chan error
		leaderErr  chan error
	)
	if firstLeader == "replica-a" {
		cancelA()
		leaderErr = errChA
		standbyTag = "replica-b"
		standbyErr = errChB
	} else {
		cancelB()
		leaderErr = errChB
		standbyTag = "replica-a"
		standbyErr = errChA
	}

	if err := <-leaderErr; err != nil {
		t.Fatalf("leader Serve returned error: %v", err)
	}
	select {
	case takenOver := <-startedCh:
		if takenOver != standbyTag {
			t.Fatalf("expected standby %q to take over, got %q", standbyTag, takenOver)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for standby %q failover takeover", standbyTag)
	}

	cancelA()
	cancelB()
	if err := <-standbyErr; err != nil {
		t.Fatalf("standby Serve returned error: %v", err)
	}

	if reg.holderOf("feishu") != "" {
		t.Fatalf("expected channel lease released on shutdown, still held by %q", reg.holderOf("feishu"))
	}
}

func TestLeaderStepsDownOnLeaseVerificationFailureAndStandbyTakesOver(t *testing.T) {
	reg := newFakeChannelLockRegistry()
	stA := &fakeHAStore{replicaID: "replica-a", reg: reg}
	stB := &fakeHAStore{replicaID: "replica-b", reg: reg}

	startedA := make(chan string, 4)
	startedB := make(chan string, 4)
	chA := &haCountingChannel{name: "dingtalk", startedCh: startedA, replicaTag: "replica-a"}
	chB := &haCountingChannel{name: "dingtalk", startedCh: startedB, replicaTag: "replica-b"}

	opts := HAOptions{
		StandbyPollInterval: 10 * time.Millisecond,
		LeaseVerifyInterval: 10 * time.Millisecond,
		RetryInterval:       150 * time.Millisecond,
	}

	ctxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()
	ctxB, cancelB := context.WithCancel(context.Background())
	defer cancelB()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		runServeableChannelWithHA(ctxA, stA, chA, nil, opts)
	}()

	select {
	case <-startedA:
	case <-time.After(time.Second):
		t.Fatal("replica A failed to acquire initial lease")
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		runServeableChannelWithHA(ctxB, stB, chB, nil, opts)
	}()

	// Simulate Postgres session disconnect on the held lease -> A steps down, B takes over.
	reg.setVerifyErr("dingtalk", errors.New("connection reset by peer"))
	select {
	case <-startedB:
	case <-time.After(2 * time.Second):
		t.Fatal("expected replica B to take over after replica A lease verification failed")
	}
	reg.setVerifyErr("dingtalk", nil)

	cancelA()
	cancelB()
	wg.Wait()
}

func TestContainerNewSubprocessBudgetLocalVsDistributed(t *testing.T) {
	sqlSt, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "solo"), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sqlSt.Close() }()

	solo := &Container{Store: sqlSt}
	if got := solo.NewSubprocessBudget(); got != execrt.DefaultSubprocessBudget() {
		t.Fatal("expected SQLite solo container to use DefaultSubprocessBudget singleton")
	}

	ha := &Container{Store: &fakeHAStore{Repository: sqlSt, replicaID: "node-1", reg: newFakeChannelLockRegistry()}}
	dist := ha.NewSubprocessBudget()
	if dist == execrt.DefaultSubprocessBudget() {
		t.Fatal("expected distributed store container to construct a store-backed SubprocessBudget")
	}
	if _, ok := dist.Coordinator().(*execrt.StoreBudgetCoordinator); !ok {
		t.Fatalf("expected StoreBudgetCoordinator, got %T", dist.Coordinator())
	}
}
