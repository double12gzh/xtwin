package dingtalk

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestBoundedDedupSetFIFOEvictionAndContainsOrAny(t *testing.T) {
	s := newBoundedDedupSet(3)

	if s.Add("") {
		t.Fatalf("expected empty key add to return false")
	}
	if !s.Add("a") || !s.Add("b") || !s.Add("c") {
		t.Fatalf("expected initial adds to succeed")
	}
	if s.Add("b") {
		t.Fatalf("expected duplicate add to return false")
	}

	// Adding "d" must evict "a" (FIFO), leaving b, c, d.
	if !s.Add("d") {
		t.Fatalf("expected add 'd' to succeed")
	}
	if s.Has("a") {
		t.Fatalf("expected oldest key 'a' to be evicted")
	}
	for _, want := range []string{"b", "c", "d"} {
		if !s.Has(want) {
			t.Fatalf("expected key %q to remain in set", want)
		}
	}

	// Adding "e" and "f" wraps the ring buffer around cleanly.
	s.Add("e")
	s.Add("f")
	if s.Has("b") || s.Has("c") {
		t.Fatalf("expected 'b' and 'c' to be evicted after wraparound")
	}
	for _, want := range []string{"d", "e", "f"} {
		if !s.Has(want) {
			t.Fatalf("expected key %q to remain after wraparound", want)
		}
	}

	if !s.ContainsOrAny("e", nil) {
		t.Fatalf("expected exact match on 'e'")
	}
	if !s.ContainsOrAny("missing", func(k string) bool { return strings.HasPrefix(k, "f") }) {
		t.Fatalf("expected predicate match on 'f'")
	}
	if s.ContainsOrAny("missing", func(k string) bool { return k == "nope" }) {
		t.Fatalf("expected non-matching predicate to return false")
	}
}

func TestBoundedDedupSetConcurrentAccess(t *testing.T) {
	s := newBoundedDedupSet(16)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				key := fmt.Sprintf("g%d-k%d", gid, i)
				s.Add(key)
				_ = s.Has(key)
				_ = s.ContainsOrAny(key, func(k string) bool { return len(k) > 0 })
			}
		}(g)
	}
	wg.Wait()
}
