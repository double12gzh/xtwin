package kernel

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode"

	"github.com/double12gzh/xtwin/pkg/sdk"
)

const directoryCacheFilename = "directory_cache.json"

type directoryCacheDisk struct {
	Version int               `json:"version"`
	Entries map[string]string `json:"entries"`
}

// DirectoryCache persists a concurrency-safe (channel, threadID) <-> threadName mapping
// at <DataDir>/directory_cache.json (0600) so MatchThreadNames routes resolve even when
// subsequent events omit the conversation title.
type DirectoryCache struct {
	mu        sync.RWMutex
	persistMu sync.Mutex
	path      string
	entries   map[string]string
}

// NewDirectoryCache loads or initializes the workspace group directory cache at <dataDir>/directory_cache.json.
func NewDirectoryCache(dataDir string) *DirectoryCache {
	dc := &DirectoryCache{
		entries: make(map[string]string),
	}
	cleanDir := strings.TrimSpace(dataDir)
	if cleanDir != "" {
		dc.path = filepath.Join(filepath.Clean(cleanDir), directoryCacheFilename)
		dc.loadFromDisk()
	}
	return dc
}

func makeDirectoryKey(channel, threadID string) string {
	ch := strings.ToLower(strings.TrimSpace(channel))
	if ch == "" {
		ch = RouteModeDefault
	}
	return ch + ":" + strings.TrimSpace(threadID)
}

func extractEventThreadTitle(ev sdk.Event) string {
	if len(ev.Metadata) == 0 {
		return ""
	}
	for _, k := range []string{sdk.MetaKeyThreadName, "chat_name", "conversation_title"} {
		if v := strings.TrimSpace(ev.Metadata[k]); v != "" {
			return v
		}
	}
	return ""
}

// ResolveEventTitle returns ev's explicit conversation title or falls back to LookupTitle without mutating disk.
func (d *DirectoryCache) ResolveEventTitle(ev sdk.Event) string {
	if title := extractEventThreadTitle(ev); title != "" {
		return title
	}
	if d == nil {
		return ""
	}
	return d.LookupTitle(ev.Channel, ev.ThreadID)
}

// ObserveEvent records any conversation title carried in ev.Metadata under (ev.Channel, ev.ThreadID).
func (d *DirectoryCache) ObserveEvent(ev sdk.Event) string {
	if d == nil {
		return extractEventThreadTitle(ev)
	}
	title := extractEventThreadTitle(ev)
	threadID := strings.TrimSpace(ev.ThreadID)
	if threadID == "" {
		return title
	}
	if title != "" {
		d.Observe(ev.Channel, threadID, title)
		return title
	}
	return d.LookupTitle(ev.Channel, threadID)
}

// Observe records (channel, threadID) -> title and persists <DataDir>/directory_cache.json when changed.
func (d *DirectoryCache) Observe(channel, threadID, title string) {
	if d == nil {
		return
	}
	tid := strings.TrimSpace(threadID)
	cleanTitle := strings.TrimSpace(title)
	if tid == "" || cleanTitle == "" {
		return
	}
	key := makeDirectoryKey(channel, tid)

	d.mu.Lock()
	prev, exists := d.entries[key]
	if exists && prev == cleanTitle {
		d.mu.Unlock()
		return
	}
	d.entries[key] = cleanTitle
	targetPath := d.path
	d.mu.Unlock()

	if targetPath != "" {
		d.persistMu.Lock()
		d.mu.RLock()
		snapshot := make(map[string]string, len(d.entries))
		for k, v := range d.entries {
			snapshot[k] = v
		}
		d.mu.RUnlock()
		saveDirectorySnapshot(targetPath, snapshot)
		d.persistMu.Unlock()
	}
}

// LookupTitle returns the cached conversation title for (channel, threadID), or "" if unknown.
func (d *DirectoryCache) LookupTitle(channel, threadID string) string {
	if d == nil || strings.TrimSpace(threadID) == "" {
		return ""
	}
	key := makeDirectoryKey(channel, threadID)
	d.mu.RLock()
	title := d.entries[key]
	d.mu.RUnlock()
	return title
}

func (d *DirectoryCache) loadFromDisk() {
	if d.path == "" {
		return
	}
	fi, err := os.Lstat(d.path)
	if err != nil {
		return
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return
	}
	raw, err := os.ReadFile(d.path) // #nosec G304 -- workspace-confined directory_cache.json verified via Lstat
	if err != nil {
		return
	}
	var disk directoryCacheDisk
	if err := json.Unmarshal(raw, &disk); err != nil {
		return
	}
	for k, v := range disk.Entries {
		if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			d.entries[k] = strings.TrimSpace(v)
		}
	}
}

func saveDirectorySnapshot(targetPath string, entries map[string]string) {
	dir := filepath.Dir(targetPath)
	if dirInfo, err := os.Lstat(dir); err == nil && dirInfo.Mode()&os.ModeSymlink != 0 {
		return
	}
	if mkErr := os.MkdirAll(dir, 0o750); mkErr != nil {
		return
	}
	if fi, statErr := os.Lstat(targetPath); statErr == nil && (fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular()) {
		return
	}
	raw, err := json.MarshalIndent(directoryCacheDisk{
		Version: 1,
		Entries: entries,
	}, "", "  ")
	if err != nil {
		return
	}
	tmpFile, err := os.CreateTemp(dir, ".directory_cache.*.tmp")
	if err != nil {
		return
	}
	tmpPath := tmpFile.Name()
	if chmodErr := tmpFile.Chmod(0o600); chmodErr != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if _, writeErr := tmpFile.Write(raw); writeErr != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if closeErr := tmpFile.Close(); closeErr != nil {
		_ = os.Remove(tmpPath)
		return
	}
	if renErr := os.Rename(tmpPath, targetPath); renErr != nil {
		_ = os.Remove(tmpPath)
	}
}

// MatchesThreadName checks whether candidateTitle matches pattern case-insensitively
// (exact or normalized substring match across spaces/hyphens/underscores).
func MatchesThreadName(candidateTitle, pattern string) bool {
	normTitle := normalizeThreadNameForMatch(candidateTitle)
	normPat := normalizeThreadNameForMatch(pattern)
	if normTitle == "" || normPat == "" {
		return false
	}
	return normTitle == normPat || strings.Contains(normTitle, normPat)
}

func normalizeThreadNameForMatch(raw string) string {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	lastSep := false
	for _, r := range trimmed {
		if unicode.IsSpace(r) || r == '-' || r == '_' || r == '/' {
			if !lastSep && b.Len() > 0 {
				b.WriteByte(' ')
				lastSep = true
			}
			continue
		}
		b.WriteRune(r)
		lastSep = false
	}
	return strings.TrimSpace(b.String())
}
