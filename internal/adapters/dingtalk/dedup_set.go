package dingtalk

import "sync"

// boundedDedupSet is a thread-safe bounded set with FIFO ring-buffer eviction.
type boundedDedupSet struct {
	mu    sync.RWMutex
	max   int
	ring  []string
	head  int
	items map[string]struct{}
}

func newBoundedDedupSet(maxEntries int) *boundedDedupSet {
	if maxEntries <= 0 {
		maxEntries = maxTrackedSentMessages
	}
	return &boundedDedupSet{
		max:   maxEntries,
		items: make(map[string]struct{}),
	}
}

func (s *boundedDedupSet) ensureInitLocked() {
	if s.max <= 0 {
		s.max = maxTrackedSentMessages
	}
	if s.items == nil {
		s.items = make(map[string]struct{})
	}
}

// Add inserts key into the set, evicting the oldest entry if at capacity.
// Returns true if key was newly added, or false if key is empty or already present.
func (s *boundedDedupSet) Add(key string) bool {
	if s == nil || key == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureInitLocked()
	if _, exists := s.items[key]; exists {
		return false
	}
	if len(s.ring) < s.max {
		s.ring = append(s.ring, key)
	} else {
		oldest := s.ring[s.head]
		delete(s.items, oldest)
		s.ring[s.head] = key
		s.head = (s.head + 1) % s.max
	}
	s.items[key] = struct{}{}
	return true
}

// Has reports whether key is currently in the set.
func (s *boundedDedupSet) Has(key string) bool {
	if s == nil || key == "" {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.items[key]
	return ok
}

// ContainsOrAny returns true if exact is present in the set or if pred returns true
// for any stored entry, evaluated under a single read lock.
func (s *boundedDedupSet) ContainsOrAny(exact string, pred func(string) bool) bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.items) == 0 {
		return false
	}
	if exact != "" {
		if _, ok := s.items[exact]; ok {
			return true
		}
	}
	if pred == nil {
		return false
	}
	for k := range s.items {
		if pred(k) {
			return true
		}
	}
	return false
}
