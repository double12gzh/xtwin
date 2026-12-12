package intake

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type fakeStormFlightStore struct {
	mu      sync.Mutex
	flights map[string]store.StormFlightRecord
	byBkt   map[string][]string
	failErr error
}

func newFakeStormFlightStore() *fakeStormFlightStore {
	return &fakeStormFlightStore{
		flights: make(map[string]store.StormFlightRecord),
		byBkt:   make(map[string][]string),
	}
}

func (f *fakeStormFlightStore) AcquireOrJoinStormFlight(
	_ context.Context,
	bucketKey string,
	now time.Time,
	candidate store.StormFlightRecord,
	participantJSON string,
	matchFn func(existingSignatureJSON string) bool,
) (store.StormFlightRecord, bool, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failErr != nil {
		return store.StormFlightRecord{}, false, false, f.failErr
	}

	var kept []string
	for _, id := range f.byBkt[bucketKey] {
		rec, ok := f.flights[id]
		if !ok || !rec.ExpiresAt.After(now) {
			delete(f.flights, id)
			continue
		}
		kept = append(kept, id)
		if !rec.Completed && matchFn != nil && matchFn(rec.SignatureJSON) {
			var parts []json.RawMessage
			_ = json.Unmarshal([]byte(rec.ParticipantsJSON), &parts)
			parts = append(parts, json.RawMessage(participantJSON))
			raw, _ := json.Marshal(parts)
			rec.ParticipantsJSON = string(raw)
			f.flights[id] = rec
			f.byBkt[bucketKey] = kept
			return rec, false, true, nil
		}
	}
	f.byBkt[bucketKey] = append(kept, candidate.FlightID)
	f.flights[candidate.FlightID] = candidate
	return candidate, true, false, nil
}

func (f *fakeStormFlightStore) CompleteStormFlight(
	_ context.Context,
	flightID string,
	_ string,
	finalizeFn func(participantsJSON string) (resultJSON, reply, errText string, err error),
) (store.StormFlightRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec, ok := f.flights[flightID]
	if !ok {
		return store.StormFlightRecord{}, errors.New("not found")
	}
	if rec.Completed {
		return rec, nil
	}
	resJSON, reply, errText, err := finalizeFn(rec.ParticipantsJSON)
	if err != nil {
		return store.StormFlightRecord{}, err
	}
	rec.Completed = true
	rec.ResultJSON = resJSON
	rec.Reply = reply
	rec.ErrorText = errText
	f.flights[flightID] = rec
	return rec, nil
}

func (f *fakeStormFlightStore) GetStormFlight(_ context.Context, flightID string) (store.StormFlightRecord, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec, ok := f.flights[flightID]
	return rec, ok, nil
}

func (f *fakeStormFlightStore) ListActiveStormFlights(_ context.Context, bucketKey string, now time.Time) ([]store.StormFlightRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.StormFlightRecord
	for _, rec := range f.flights {
		if bucketKey != "" && rec.BucketKey != bucketKey {
			continue
		}
		if !rec.Completed && rec.ExpiresAt.After(now) {
			out = append(out, rec)
		}
	}
	return out, nil
}

func TestStoreStormCoordinatorCrossReplicaCoalescingAndFailOpen(t *testing.T) {
	st := newFakeStormFlightStore()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	coordA := NewStoreStormCoordinator(st, StoreStormCoordinatorOptions{
		PollInterval: 5 * time.Millisecond,
		NowFn:        func() time.Time { return now },
		InstanceID:   "rep-a",
	})
	coordB := NewStoreStormCoordinator(st, StoreStormCoordinatorOptions{
		PollInterval: 5 * time.Millisecond,
		NowFn:        func() time.Time { return now },
		InstanceID:   "rep-b",
	})

	coalA := NewStormCoalescerWithCoordinator(time.Minute, coordA)
	coalB := NewStormCoalescerWithCoordinator(time.Minute, coordB)
	coalA.nowFn = func() time.Time { return now }
	coalB.nowFn = func() time.Time { return now }

	evLeader := sdk.Event{
		ID:        "ev-1",
		Channel:   "feishu",
		ThreadID:  "th-shared",
		ActorID:   "u-leader",
		ActorName: "Alice",
		Text:      "order-api HTTP 502 gateway timeout trace_id=tr-100",
	}
	evFollower := sdk.Event{
		ID:        "ev-2",
		Channel:   "feishu",
		ThreadID:  "th-shared",
		ActorID:   "u-follower",
		ActorName: "Bob",
		Text:      "order-api 502 gateway timeout trace_id=tr-100",
	}
	evConflict := sdk.Event{
		ID:        "ev-3",
		Channel:   "feishu",
		ThreadID:  "th-other",
		ActorID:   "u-other",
		ActorName: "Carol",
		Text:      "order-api HTTP 502 gateway timeout trace_id=tr-999",
	}

	flA, isLeaderA, coalescedA := coalA.AcquireOrCoalesce(evLeader, "ops", evLeader.Text, nil)
	if !isLeaderA || coalescedA || flA == nil {
		t.Fatalf("replica A expected leader flight, got leader=%v coalesced=%v fl=%v", isLeaderA, coalescedA, flA)
	}

	if !coalB.MatchesActiveFlight(evFollower, "ops", evFollower.Text, nil) {
		t.Fatal("replica B expected MatchesActiveFlight=true for identical storm burst")
	}

	flB, isLeaderB, coalescedB := coalB.AcquireOrCoalesce(evFollower, "ops", evFollower.Text, nil)
	if isLeaderB || !coalescedB || flB == nil {
		t.Fatalf("replica B expected coalesced follower, got leader=%v coalesced=%v fl=%v", isLeaderB, coalescedB, flB)
	}
	if got := coalA.ActiveFollowerCount(); got != 1 {
		t.Fatalf("expected 1 active distributed follower, got %d", got)
	}

	// Conflicting trace_id on replica B must become an independent leader.
	flC, isLeaderC, coalescedC := coalB.AcquireOrCoalesce(evConflict, "ops", evConflict.Text, nil)
	if !isLeaderC || coalescedC || flC == nil {
		t.Fatalf("conflicting trace_id must not coalesce, got leader=%v coalesced=%v", isLeaderC, coalescedC)
	}
	_, _ = coalB.CompleteFlight(flC, sdk.DispatchResult{Output: "ok-c"}, "ok-c", nil)

	waitDone := make(chan error, 1)
	go func() {
		waitCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		waitDone <- flB.Wait(waitCtx)
	}()

	consolidated, followers := coalA.CompleteFlight(flA, sdk.DispatchResult{
		Executor: "openai",
		Output:   "Root cause identified",
	}, "Root cause identified", nil)
	if len(followers) != 1 || followers[0].ActorID != "u-follower" {
		t.Fatalf("expected follower u-follower from replica B, got %+v", followers)
	}
	if !strings.Contains(consolidated, "@Bob") {
		t.Fatalf("expected consolidated reply to mention @Bob, got %q", consolidated)
	}

	if err := <-waitDone; err != nil {
		t.Fatalf("follower Wait failed: %v", err)
	}
	disp, reply, leaderThread, outErr := flB.Outcome()
	if outErr != nil {
		t.Fatalf("unexpected follower outcome err: %v", outErr)
	}
	if leaderThread != "th-shared" || reply != consolidated || disp.Metadata["storm_coalesced_count"] != "1" {
		t.Fatalf("unexpected follower outcome: thread=%q reply=%q meta=%+v", leaderThread, reply, disp.Metadata)
	}

	// Fail-open when store returns an error.
	st.mu.Lock()
	st.failErr = errors.New("db unavailable")
	st.mu.Unlock()
	flErr, lErr, cErr := coalA.AcquireOrCoalesce(evLeader, "ops", evLeader.Text, nil)
	if flErr != nil || lErr || cErr {
		t.Fatalf("expected fail-open (nil, false, false) on store error, got fl=%v leader=%v coal=%v", flErr, lErr, cErr)
	}
}

func TestStormCoalescerSetCoordinatorPluggability(t *testing.T) {
	sc := NewStormCoalescer(time.Minute)
	if _, ok := sc.Coordinator().(*inMemoryStormCoordinator); !ok {
		t.Fatalf("expected default inMemoryStormCoordinator, got %T", sc.Coordinator())
	}
	st := newFakeStormFlightStore()
	storeCoord := NewStoreStormCoordinator(st)
	sc.SetCoordinator(storeCoord)
	if sc.Coordinator() != storeCoord {
		t.Fatal("expected SetCoordinator to swap active coordinator")
	}
	sc.SetCoordinator(nil)
	if _, ok := sc.Coordinator().(*inMemoryStormCoordinator); !ok {
		t.Fatalf("expected SetCoordinator(nil) to restore inMemoryStormCoordinator, got %T", sc.Coordinator())
	}
}
