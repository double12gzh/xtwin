package scheduler

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type panicJob struct{ name string }

func (j panicJob) Name() string            { return j.name }
func (j panicJob) Interval() time.Duration { return time.Minute }
func (j panicJob) Run(context.Context, bool) (sdk.JobResult, error) {
	panic("boom token=super-secret")
}

func TestRunOnceRecoversJobPanicWithRedactedError(t *testing.T) {
	r := NewRunner(&fakeDistributedRunnerStore{}, nil, nil, time.Hour)
	r.Register(panicJob{name: "panicky"})

	res, err := r.RunOnce(context.Background(), "panicky", false)
	if !errors.Is(err, errcode.ErrInternal) {
		t.Fatalf("expected ErrInternal from recovered panic, got %v", err)
	}
	if got := res.JobName; got != "panicky" {
		t.Fatalf("expected result to be labeled with the job name, got %q", got)
	}
	if strings.Contains(err.Error(), "super-secret") {
		t.Fatalf("expected panic text to be redacted, got %q", err.Error())
	}
}

type cancelOnRunJob struct{ cancel context.CancelFunc }

func (j cancelOnRunJob) Name() string            { return "cancel_on_run" }
func (j cancelOnRunJob) Interval() time.Duration { return time.Minute }
func (j cancelOnRunJob) Run(context.Context, bool) (sdk.JobResult, error) {
	j.cancel()
	return sdk.JobResult{Summary: "ok"}, nil
}

type recordingLockStore struct {
	fakeDistributedRunnerStore
	mu         sync.Mutex
	releases   int
	releaseErr error
}

func (s *recordingLockStore) TryAcquireJobLock(context.Context, string) (func(context.Context) error, bool, error) {
	return func(ctx context.Context) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.releases++
		s.releaseErr = ctx.Err()
		return nil
	}, true, nil
}

func TestRunOnceReleasesDistributedLockWithUncancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	st := &recordingLockStore{}
	r := NewRunner(st, nil, nil, time.Hour)
	r.Register(cancelOnRunJob{cancel: cancel})

	if _, err := r.RunOnce(ctx, "cancel_on_run", false); err != nil {
		t.Fatalf("unexpected run error: %v", err)
	}
	if st.releases != 1 {
		t.Fatalf("expected exactly one release call, got %d", st.releases)
	}
	if st.releaseErr != nil {
		t.Fatalf("expected release to receive a non-canceled context, got %v", st.releaseErr)
	}
}

var _ store.DistributedJobLocker = (*recordingLockStore)(nil)
