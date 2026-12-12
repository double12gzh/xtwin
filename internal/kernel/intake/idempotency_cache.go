package intake

import "sync"

// IdempotencyCache is a concurrency-safe bounded FIFO deduplication cache.
type IdempotencyCache struct {
	mu      sync.Mutex
	maxSize int
	order   []string
	seen    map[string]struct{}
}

// NewIdempotencyCache creates a bounded deduplication cache.
func NewIdempotencyCache(maxSize int) *IdempotencyCache {
	if maxSize <= 0 {
		maxSize = 2000
	}
	return &IdempotencyCache{
		maxSize: maxSize,
		order:   make([]string, 0, maxSize),
		seen:    make(map[string]struct{}, maxSize),
	}
}

// Has returns true if key was already recorded without mutating the cache.
func (c *IdempotencyCache) Has(key string) bool {
	if key == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.seen[key]
	return ok
}

// HasOrAdd returns true if key was already seen; otherwise records key and returns false.
func (c *IdempotencyCache) HasOrAdd(key string) bool {
	if key == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.seen[key]; ok {
		return true
	}
	c.seen[key] = struct{}{}
	c.order = append(c.order, key)
	if len(c.order) > c.maxSize {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.seen, oldest)
	}
	return false
}

// Delete removes key from the cache if present.
func (c *IdempotencyCache) Delete(key string) {
	if c == nil || key == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.seen[key]; !ok {
		return
	}
	delete(c.seen, key)
	for i, k := range c.order {
		if k == key {
			c.order = append(c.order[:i], c.order[i+1:]...)
			break
		}
	}
}
