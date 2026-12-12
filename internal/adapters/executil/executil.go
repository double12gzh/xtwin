// Package executil provides stdlib-only concurrency and string utilities
// shared across subprocess executor adapters.
package executil

import (
	"strings"
	"sync"
)

type keyLockEntry struct {
	mu   sync.Mutex
	refs int
}

// KeyLocker provides per-key mutual exclusion with automatic reference-counted
// cleanup so idle keys do not leak memory over long-running processes.
// The zero value is ready to use.
type KeyLocker struct {
	mu    sync.Mutex
	locks map[string]*keyLockEntry
}

// NewKeyLocker constructs an initialized KeyLocker.
func NewKeyLocker() *KeyLocker {
	return &KeyLocker{
		locks: make(map[string]*keyLockEntry),
	}
}

// Lock acquires the mutex associated with key and returns an idempotent unlock
// function that releases the lock and reclaims the entry when no waiters remain.
func (l *KeyLocker) Lock(key string) func() {
	if l == nil {
		return func() {}
	}
	l.mu.Lock()
	if l.locks == nil {
		l.locks = make(map[string]*keyLockEntry)
	}
	entry, ok := l.locks[key]
	if !ok {
		entry = &keyLockEntry{}
		l.locks[key] = entry
	}
	entry.refs++
	l.mu.Unlock()

	entry.mu.Lock()

	var once sync.Once
	return func() {
		once.Do(func() {
			entry.mu.Unlock()
			l.mu.Lock()
			entry.refs--
			if entry.refs == 0 {
				delete(l.locks, key)
			}
			l.mu.Unlock()
		})
	}
}

// Len returns the number of keys currently tracked by the locker.
func (l *KeyLocker) Len() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.locks)
}

// CleanNonEmpty trims each element in items and drops empty results while preserving order.
func CleanNonEmpty(items []string) []string {
	out := make([]string, 0, len(items))
	for _, s := range items {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// UniqueStrings returns items with duplicate values removed while preserving first-seen order.
func UniqueStrings(items []string) []string {
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, s := range items {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

// FirstNonEmpty returns the first trimmed non-empty string in vals, or "" if none is non-empty.
func FirstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
