package executil

import (
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestKeyLockerBasicAndReclaim(t *testing.T) {
	kl := NewKeyLocker()
	if kl.Len() != 0 {
		t.Fatalf("expected initial Len() == 0, got %d", kl.Len())
	}

	for _, key := range []string{"a", "b", "c"} {
		unlock := kl.Lock(key)
		if kl.Len() != 1 {
			t.Fatalf("expected active Len() == 1 for %q, got %d", key, kl.Len())
		}
		unlock()
		// Second unlock call must be a safe no-op.
		unlock()
	}

	if kl.Len() != 0 {
		t.Fatalf("expected idle locks reclaimed, got Len() == %d", kl.Len())
	}
}

func TestKeyLockerZeroValueAndNil(t *testing.T) {
	var zero KeyLocker
	unlock := zero.Lock("k1")
	if zero.Len() != 1 {
		t.Fatalf("expected zero-value KeyLocker Len() == 1 while locked, got %d", zero.Len())
	}
	unlock()
	if zero.Len() != 0 {
		t.Fatalf("expected zero-value KeyLocker Len() == 0 after unlock, got %d", zero.Len())
	}

	var nilLocker *KeyLocker
	if nilLocker.Len() != 0 {
		t.Fatalf("expected nil KeyLocker Len() == 0, got %d", nilLocker.Len())
	}
	nilUnlock := nilLocker.Lock("k1")
	nilUnlock()
}

func TestKeyLockerMutualExclusionSameKey(t *testing.T) {
	kl := NewKeyLocker()
	const workers = 16
	const iterations = 25

	var active atomic.Int32
	var maxActive atomic.Int32
	var counter int

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				unlock := kl.Lock("shared-session")
				cur := active.Add(1)
				if cur > 1 {
					maxActive.Store(cur)
				}
				counter++
				active.Add(-1)
				unlock()
			}
		}()
	}
	wg.Wait()

	if maxActive.Load() > 1 {
		t.Fatalf("expected mutual exclusion on same key, observed %d concurrent holders", maxActive.Load())
	}
	if counter != workers*iterations {
		t.Fatalf("expected counter %d, got %d", workers*iterations, counter)
	}
	if kl.Len() != 0 {
		t.Fatalf("expected all locks reclaimed after contention, got %d", kl.Len())
	}
}

func TestKeyLockerParallelDistinctKeys(t *testing.T) {
	kl := NewKeyLocker()

	enteredFirst := make(chan struct{})
	releaseFirst := make(chan struct{})
	secondDone := make(chan struct{})

	go func() {
		unlock := kl.Lock("key-1")
		close(enteredFirst)
		<-releaseFirst
		unlock()
	}()

	<-enteredFirst

	go func() {
		unlock := kl.Lock("key-2")
		unlock()
		close(secondDone)
	}()

	select {
	case <-secondDone:
	case <-time.After(2 * time.Second):
		close(releaseFirst)
		t.Fatal("distinct key lock blocked while key-1 was held")
	}

	close(releaseFirst)
	// Wait briefly until goroutine 1 releases key-1.
	deadline := time.Now().Add(2 * time.Second)
	for kl.Len() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if kl.Len() != 0 {
		t.Fatalf("expected Len() == 0 after both keys released, got %d", kl.Len())
	}
}

func TestKeyLockerWaiterKeepsEntryAliveUntilLastUnlocks(t *testing.T) {
	kl := NewKeyLocker()
	unlock1 := kl.Lock("shared")
	waiterAcquired := make(chan func(), 1)
	go func() {
		waiterAcquired <- kl.Lock("shared")
	}()

	// Wait until goroutine 2 has registered its ref on "shared".
	// We verify by polling Lock+Len isn't racy: just give goroutine 2 a moment or synchronize via a third Lock.
	time.Sleep(20 * time.Millisecond)
	unlock1()

	unlock2 := <-waiterAcquired
	if kl.Len() != 1 {
		t.Fatalf("expected entry retained while second holder holds lock, got Len() == %d", kl.Len())
	}
	unlock2()
	if kl.Len() != 0 {
		t.Fatalf("expected entry reclaimed after final holder unlocks, got Len() == %d", kl.Len())
	}
}

func TestKeyLockerHighConcurrencyRace(t *testing.T) {
	kl := NewKeyLocker()
	var wg sync.WaitGroup
	for g := 0; g < 32; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				key := fmt.Sprintf("key-%d", (id+i)%5)
				unlock := kl.Lock(key)
				_ = kl.Len()
				unlock()
			}
		}(g)
	}
	wg.Wait()
	if kl.Len() != 0 {
		t.Fatalf("expected Len() == 0 after high concurrency test, got %d", kl.Len())
	}
}

func TestCleanNonEmpty(t *testing.T) {
	tests := []struct {
		name string
		in   []string
		want []string
	}{
		{name: "nil slice", in: nil, want: []string{}},
		{name: "empty slice", in: []string{}, want: []string{}},
		{name: "only whitespace", in: []string{"", " ", "\t\n"}, want: []string{}},
		{
			name: "trims and preserves order",
			in:   []string{"  alpha ", "", "\tbeta\n", "  ", "gamma"},
			want: []string{"alpha", "beta", "gamma"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := CleanNonEmpty(tc.in)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("CleanNonEmpty(%v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestUniqueStrings(t *testing.T) {
	tests := []struct {
		name string
		in   []string
		want []string
	}{
		{name: "nil slice", in: nil, want: []string{}},
		{name: "empty slice", in: []string{}, want: []string{}},
		{
			name: "dedup preserves first-seen order",
			in:   []string{"b", "a", "b", "c", "a", "d"},
			want: []string{"b", "a", "c", "d"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := UniqueStrings(tc.in)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("UniqueStrings(%v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestFirstNonEmpty(t *testing.T) {
	tests := []struct {
		name string
		vals []string
		want string
	}{
		{name: "no args", vals: nil, want: ""},
		{name: "all blank", vals: []string{"", "   ", "\t"}, want: ""},
		{name: "returns trimmed first non-empty", vals: []string{"", "  \n", " first ", "second"}, want: "first"},
		{name: "first value valid", vals: []string{"primary", "fallback"}, want: "primary"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := FirstNonEmpty(tc.vals...)
			if got != tc.want {
				t.Fatalf("FirstNonEmpty(%v) = %q, want %q", tc.vals, got, tc.want)
			}
		})
	}
}
