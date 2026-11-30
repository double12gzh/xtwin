package kernel

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/store"
)

type memoryEffectStore struct {
	mu      sync.Mutex
	byKey   map[string]store.Effect
	byID    map[string]store.Effect
	nextSeq int
}

func newMemoryEffectStore() *memoryEffectStore {
	return &memoryEffectStore{
		byKey: make(map[string]store.Effect),
		byID:  make(map[string]store.Effect),
	}
}

func (m *memoryEffectStore) ReserveEffect(_ context.Context, kind, key, payloadJSON string, maxAttempts int, _ bool) (store.Effect, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	composite := kind + ":" + key
	if existing, ok := m.byKey[composite]; ok {
		return existing, existing.Status == store.EffectStatusSucceeded, nil
	}
	m.nextSeq++
	eff := store.Effect{
		ID:             fmt.Sprintf("eff-%d", m.nextSeq),
		EffectKind:     kind,
		IdempotencyKey: key,
		Status:         store.EffectStatusRunning,
		MaxAttempts:    maxAttempts,
		AttemptCount:   1,
		PayloadJSON:    payloadJSON,
	}
	m.byKey[composite] = eff
	m.byID[eff.ID] = eff
	return eff, false, nil
}

func (m *memoryEffectStore) FinalizeEffect(_ context.Context, id, newStatus, resultJSON string) (store.Effect, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	eff := m.byID[id]
	eff.Status = newStatus
	eff.ResultJSON = resultJSON
	m.byID[id] = eff
	m.byKey[eff.EffectKind+":"+eff.IdempotencyKey] = eff
	return eff, nil
}

func (m *memoryEffectStore) GetEffect(_ context.Context, id string) (store.Effect, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.byID[id], nil
}

func (m *memoryEffectStore) ListEffects(context.Context, string, int) ([]store.Effect, error) {
	return nil, nil
}

func (m *memoryEffectStore) ReconcileEffect(context.Context, string, string, string, string) (store.Effect, error) {
	return store.Effect{}, nil
}

func (m *memoryEffectStore) PruneTerminalEffects(context.Context, time.Duration) (int64, error) {
	return 0, nil
}

func TestEffectRunnerWithInMemoryFakeStoreAndTypedNilGuard(t *testing.T) {
	ctx := context.Background()

	// Typed-nil *store.Store must return a clean error rather than nil-pointer panicking.
	var typedNil *store.Store
	nilRunner := NewEffectRunner(typedNil)
	if _, err := nilRunner.Run(ctx, "notify", "k0", map[string]string{"x": "1"}, func(context.Context) (string, error) {
		return `{"ok":true}`, nil
	}); err == nil {
		t.Fatal("expected error from EffectRunner with typed-nil store")
	}

	fakeStore := newMemoryEffectStore()
	runner := NewEffectRunner(fakeStore)

	calls := 0
	const fakeResult = `{"delivered":true}`
	fn := func(context.Context) (string, error) {
		calls++
		return fakeResult, nil
	}

	out1, err := runner.Run(ctx, "notify", "key-1", map[string]string{"msg": "hi"}, fn)
	if err != nil {
		t.Fatalf("first Run failed: %v", err)
	}
	if out1.Cached || calls != 1 || out1.ResultJSON != fakeResult {
		t.Fatalf("unexpected first outcome: %+v calls=%d", out1, calls)
	}

	out2, err := runner.Run(ctx, "notify", "key-1", map[string]string{"msg": "hi"}, fn)
	if err != nil {
		t.Fatalf("second Run failed: %v", err)
	}
	if !out2.Cached || calls != 1 || out2.ResultJSON != fakeResult {
		t.Fatalf("expected cached replay without re-executing fn, got %+v calls=%d", out2, calls)
	}
}
