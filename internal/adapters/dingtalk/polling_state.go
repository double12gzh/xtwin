package dingtalk

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type pollPersistentState struct {
	Version         int                `json:"version"`
	OwnerDMCID      string             `json:"owner_dm_cid,omitempty"`
	ScanFrom        string             `json:"scan_from,omitempty"`
	OwnerDMSeenIDs  []string           `json:"owner_dm_seen_ids,omitempty"`
	LastOwnerDMScan OwnerDMScanSummary `json:"last_owner_dm_scan,omitempty"`
	LastOwnerDMAt   string             `json:"last_owner_dm_at,omitempty"`
	AliasSeenIDs    []string           `json:"alias_seen_ids,omitempty"`
	DroppedMessages map[string]int64   `json:"dropped_messages,omitempty"`
}

type recentAlertItem struct {
	MessageID string
	Sender    string
	Text      string
}

type droppedMessageCache struct {
	mu         sync.Mutex
	ttl        time.Duration
	maxEntries int
	entries    map[string]time.Time
	order      []string
}

func newDroppedMessageCache(ttl time.Duration, maxEntries int) *droppedMessageCache {
	if ttl <= 0 {
		ttl = defaultDroppedMessageTTL
	}
	if maxEntries <= 0 {
		maxEntries = defaultDroppedMessageMax
	}
	return &droppedMessageCache{
		ttl:        ttl,
		maxEntries: maxEntries,
		entries:    make(map[string]time.Time),
	}
}

func (d *droppedMessageCache) pruneExpiredLocked(now time.Time) {
	if len(d.order) == 0 {
		return
	}
	kept := d.order[:0]
	for _, id := range d.order {
		ts, ok := d.entries[id]
		if !ok {
			continue
		}
		if !now.Before(ts.Add(d.ttl)) {
			delete(d.entries, id)
			continue
		}
		kept = append(kept, id)
	}
	d.order = kept
}

func (d *droppedMessageCache) Record(msgID string, now time.Time) {
	id := strings.TrimSpace(msgID)
	if d == nil || id == "" {
		return
	}
	nowUTC := now.UTC()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pruneExpiredLocked(nowUTC)
	if _, exists := d.entries[id]; !exists {
		d.order = append(d.order, id)
	}
	d.entries[id] = nowUTC
	for len(d.entries) > d.maxEntries && len(d.order) > 0 {
		oldest := d.order[0]
		d.order = d.order[1:]
		delete(d.entries, oldest)
	}
}

func (d *droppedMessageCache) Has(msgID string, now time.Time) bool {
	id := strings.TrimSpace(msgID)
	if d == nil || id == "" {
		return false
	}
	nowUTC := now.UTC()
	d.mu.Lock()
	defer d.mu.Unlock()
	ts, exists := d.entries[id]
	if !exists {
		return false
	}
	if !nowUTC.Before(ts.Add(d.ttl)) {
		delete(d.entries, id)
		return false
	}
	return true
}

func (d *droppedMessageCache) Len(now time.Time) int {
	if d == nil {
		return 0
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pruneExpiredLocked(now.UTC())
	return len(d.entries)
}

func (d *droppedMessageCache) Snapshot(now time.Time) map[string]int64 {
	if d == nil {
		return nil
	}
	nowUTC := now.UTC()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pruneExpiredLocked(nowUTC)
	if len(d.entries) == 0 {
		return nil
	}
	out := make(map[string]int64, len(d.entries))
	for id, ts := range d.entries {
		out[id] = ts.Unix()
	}
	return out
}

func (d *droppedMessageCache) Load(saved map[string]int64, now time.Time) {
	if d == nil || len(saved) == 0 {
		return
	}
	nowUTC := now.UTC()
	type pair struct {
		id string
		ts time.Time
	}
	items := make([]pair, 0, len(saved))
	for rawID, epochSec := range saved {
		id := strings.TrimSpace(rawID)
		if id == "" || epochSec <= 0 {
			continue
		}
		ts := time.Unix(epochSec, 0).UTC()
		if !nowUTC.Before(ts.Add(d.ttl)) {
			continue
		}
		items = append(items, pair{id: id, ts: ts})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].ts.Equal(items[j].ts) {
			return items[i].id < items[j].id
		}
		return items[i].ts.Before(items[j].ts)
	})
	if len(items) > d.maxEntries {
		items = items[len(items)-d.maxEntries:]
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, it := range items {
		if _, exists := d.entries[it.id]; !exists {
			d.order = append(d.order, it.id)
		}
		d.entries[it.id] = it.ts
	}
	for len(d.entries) > d.maxEntries && len(d.order) > 0 {
		oldest := d.order[0]
		d.order = d.order[1:]
		delete(d.entries, oldest)
	}
}

// OwnerDMBackoff implements 1s–3s adaptive polling backoff for `poll-owner-dm`.
type OwnerDMBackoff struct {
	min     time.Duration
	max     time.Duration
	delay   time.Duration
	failed  bool
	started bool
}

// NewOwnerDMBackoff constructs an adaptive backoff bounded to [minDelay, maxDelay] (default 1s..3s).
func NewOwnerDMBackoff(minDelay, maxDelay time.Duration) *OwnerDMBackoff {
	if minDelay <= 0 {
		minDelay = defaultOwnerDMMinBackoff
	}
	if maxDelay < minDelay {
		maxDelay = defaultOwnerDMMaxBackoff
		if maxDelay < minDelay {
			maxDelay = minDelay
		}
	}
	return &OwnerDMBackoff{
		min:   minDelay,
		max:   maxDelay,
		delay: minDelay,
	}
}

// NextDelay computes the next wait duration based on whether the latest poll observed activity or an error.
func (b *OwnerDMBackoff) NextDelay(active, hasErr bool) time.Duration {
	if b == nil {
		return defaultOwnerDMMinBackoff
	}
	if !hasErr && (active || b.failed) {
		b.delay = b.min
	} else if hasErr || b.started {
		b.delay *= 2
		if b.delay > b.max {
			b.delay = b.max
		}
		if b.delay < b.min {
			b.delay = b.min
		}
	}
	b.failed = hasErr
	b.started = true
	return b.delay
}

func isUnexpandedEnvPlaceholder(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	return strings.HasPrefix(trimmed, "${") && strings.HasSuffix(trimmed, "}")
}

// RecordMenuInteraction marks the current channel timestamp as an active menu interaction.
func (c *Channel) RecordMenuInteraction() {
	if c == nil {
		return
	}
	c.RecordMenuInteractionAt(c.now())
}

// RecordMenuInteractionAt records a menu interaction timestamp used for cooldown yielding.
func (c *Channel) RecordMenuInteractionAt(at time.Time) {
	if c == nil || at.IsZero() {
		return
	}
	ns := at.UTC().UnixNano()
	for {
		prev := c.lastMenuActiveNano.Load()
		if ns <= prev {
			return
		}
		if c.lastMenuActiveNano.CompareAndSwap(prev, ns) {
			return
		}
	}
}

// IsMenuRecentlyActive reports whether an interactive menu session is currently within its cooldown window.
func (c *Channel) IsMenuRecentlyActive() bool {
	if c == nil {
		return false
	}
	return c.isMenuRecentlyActiveAt(c.now())
}

func (c *Channel) isMenuRecentlyActiveAt(now time.Time) bool {
	cooldown := c.cfg.MenuCooldownDuration()
	if cooldown <= 0 {
		return false
	}
	nowUTC := now.UTC()
	if lastNS := c.lastMenuActiveNano.Load(); lastNS > 0 {
		lastAt := time.Unix(0, lastNS).UTC()
		if !nowUTC.Before(lastAt) && nowUTC.Sub(lastAt) < cooldown {
			return true
		}
	}
	statePath := c.effectivePollStatePath()
	if statePath == "" {
		return false
	}
	menuFile := filepath.Join(filepath.Dir(statePath), menuStateFileName)
	return checkMenuStateFileActive(menuFile, nowUTC, cooldown)
}

func checkMenuStateFileActive(menuFile string, now time.Time, cooldown time.Duration) bool {
	raw, err := readConfinedRegularFile(menuFile, 1024*1024)
	if err != nil || len(raw) == 0 {
		return false
	}
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil || len(data) == 0 {
		return false
	}
	var cards []map[string]any
	if card := asJSONMap(data["card"]); len(card) > 0 {
		cards = append(cards, card)
	}
	if cardMap := asJSONMap(data["cards"]); len(cardMap) > 0 {
		for _, v := range cardMap {
			if cm := asJSONMap(v); len(cm) > 0 {
				cards = append(cards, cm)
			}
		}
	}
	for _, card := range cards {
		lastNav := asJSONMap(card["last_nav"])
		if len(lastNav) == 0 {
			continue
		}
		if ts, ok := parseTimestampValue(lastNav["at"]); ok {
			if !now.Before(ts) && now.Sub(ts) < cooldown {
				return true
			}
		}
	}
	return false
}

func isMenuInteractionEvent(ev sdk.Event) bool {
	if ev.Kind == eventKindAction || ev.Kind == eventKindCard {
		return true
	}
	if ev.Metadata != nil {
		if strings.TrimSpace(ev.Metadata[sdk.MetaKeyMenuIntentID]) != "" || strings.TrimSpace(ev.Metadata[sdk.MetaKeyIntentID]) != "" {
			return true
		}
	}
	trimmed := strings.TrimSpace(ev.Text)
	return trimmed == menuCommandPrefix || strings.HasPrefix(trimmed, menuCommandPrefix+" ")
}

// RecordDroppedMessage adds msgID to the bounded 24h/2000-entry `dropped_messages` dedup cache.
func (c *Channel) RecordDroppedMessage(msgID string) {
	if c == nil {
		return
	}
	now := c.now()
	c.recordDroppedMessageAt(msgID, now)
	c.poll.mu.Lock()
	st := c.ensurePollStateLocked()
	c.savePollStateLocked(st, now)
	c.poll.mu.Unlock()
}

// IsDroppedMessage reports whether msgID is active in the `dropped_messages` dedup cache.
func (c *Channel) IsDroppedMessage(msgID string) bool {
	if c == nil || c.poll.droppedCache == nil {
		return false
	}
	return c.poll.droppedCache.Has(msgID, c.now())
}

func (c *Channel) recordDroppedMessageAt(msgID string, now time.Time) {
	if c == nil || c.poll.droppedCache == nil {
		return
	}
	c.poll.droppedCache.Record(msgID, now)
}

func (c *Channel) persistOwnerDMExitState(now time.Time, ownerDMCID, scanFrom string, seenIDs []string, summary OwnerDMScanSummary) {
	c.poll.mu.Lock()
	st := c.ensurePollStateLocked()
	if ownerDMCID != "" {
		st.OwnerDMCID = ownerDMCID
	}
	if scanFrom != "" {
		st.ScanFrom = scanFrom
	}
	if len(seenIDs) > maxSeenPollMessageIDs {
		seenIDs = seenIDs[len(seenIDs)-maxSeenPollMessageIDs:]
	}
	st.OwnerDMSeenIDs = append([]string(nil), seenIDs...)
	st.LastOwnerDMScan = summary
	st.LastOwnerDMAt = now.UTC().Format(time.RFC3339Nano)
	c.savePollStateLocked(st, now)
	c.poll.mu.Unlock()
}

func (c *Channel) advancePollCursor(ctx context.Context, key, cursorTime, cursorID string) {
	c.poll.mu.Lock()
	cs := c.poll.cursorStore
	c.poll.mu.Unlock()
	if cs == nil || strings.TrimSpace(cursorTime) == "" {
		return
	}
	if _, err := cs.AdvanceCursor(ctx, key, cursorTime, cursorID); err != nil {
		logger.Warn(ctx, "failed advancing dingtalk poll sync cursor",
			zap.String("cursor_key", key),
			zap.String("error", logger.RedactSecrets(err.Error())),
		)
	}
}

func (c *Channel) effectivePollStatePath() string {
	if c == nil {
		return ""
	}
	c.poll.mu.Lock()
	p := c.poll.statePath
	c.poll.mu.Unlock()
	if p != "" {
		return p
	}
	c.cards.mu.Lock()
	cardPath := c.cards.poolPath
	c.cards.mu.Unlock()
	if strings.TrimSpace(cardPath) != "" {
		return filepath.Join(filepath.Dir(cardPath), pollStateFileName)
	}
	return ""
}

func (c *Channel) ensurePollStateLocked() *pollPersistentState {
	if c.poll.state != nil {
		return c.poll.state
	}
	st := &pollPersistentState{Version: 1}
	targetPath := c.poll.statePath
	if targetPath == "" {
		c.cards.mu.Lock()
		cardPath := c.cards.poolPath
		c.cards.mu.Unlock()
		if strings.TrimSpace(cardPath) != "" {
			targetPath = filepath.Join(filepath.Dir(cardPath), pollStateFileName)
			c.poll.statePath = targetPath
		}
	}
	if targetPath != "" {
		if raw, err := readConfinedRegularFile(targetPath, 4*1024*1024); err == nil && len(raw) > 0 {
			var loaded pollPersistentState
			if json.Unmarshal(raw, &loaded) == nil {
				st = &loaded
				if st.Version == 0 {
					st.Version = 1
				}
				if c.poll.droppedCache != nil && len(st.DroppedMessages) > 0 {
					c.poll.droppedCache.Load(st.DroppedMessages, c.now())
				}
			}
		}
	}
	c.poll.state = st
	return c.poll.state
}

func (c *Channel) savePollStateLocked(st *pollPersistentState, now time.Time) {
	if st == nil {
		return
	}
	if c.poll.droppedCache != nil {
		st.DroppedMessages = c.poll.droppedCache.Snapshot(now)
	}
	targetPath := c.poll.statePath
	if targetPath == "" {
		c.cards.mu.Lock()
		cardPath := c.cards.poolPath
		c.cards.mu.Unlock()
		if strings.TrimSpace(cardPath) != "" {
			targetPath = filepath.Join(filepath.Dir(cardPath), pollStateFileName)
			c.poll.statePath = targetPath
		}
	}
	if targetPath == "" {
		return
	}
	snap := *st
	snap.OwnerDMSeenIDs = append([]string(nil), st.OwnerDMSeenIDs...)
	snap.AliasSeenIDs = append([]string(nil), st.AliasSeenIDs...)
	if len(st.DroppedMessages) > 0 {
		snap.DroppedMessages = make(map[string]int64, len(st.DroppedMessages))
		for k, v := range st.DroppedMessages {
			snap.DroppedMessages[k] = v
		}
	}

	c.poll.persistMu.Lock()
	defer c.poll.persistMu.Unlock()
	writeConfinedJSONAtomic(targetPath, ".dingtalk_poll_state.*.tmp", snap)
}

func readConfinedRegularFile(targetPath string, maxBytes int64) ([]byte, error) {
	dir := filepath.Dir(targetPath)
	if dirInfo, err := os.Lstat(dir); err == nil && dirInfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("refusing symlink directory")
	}
	lstatInfo, err := os.Lstat(targetPath)
	if err != nil {
		return nil, err
	}
	if lstatInfo.Mode()&os.ModeSymlink != 0 || !lstatInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("refusing non-regular or symlink file")
	}
	f, err := os.Open(targetPath) // #nosec G304 -- verified regular non-symlink file inside workspace data dir
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fstatInfo, err := f.Stat()
	if err != nil || !fstatInfo.Mode().IsRegular() || !os.SameFile(lstatInfo, fstatInfo) {
		return nil, fmt.Errorf("file changed during open")
	}
	return io.ReadAll(io.LimitReader(f, maxBytes))
}

func writeConfinedJSONAtomic(targetPath, tmpPattern string, payload any) {
	dir := filepath.Dir(targetPath)
	if dirInfo, err := os.Lstat(dir); err == nil && dirInfo.Mode()&os.ModeSymlink != 0 {
		return
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return
	}
	if fi, err := os.Lstat(targetPath); err == nil && (fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular()) {
		return
	}
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return
	}
	tmpFile, err := os.CreateTemp(dir, tmpPattern)
	if err != nil {
		return
	}
	tmpPath := tmpFile.Name()
	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if _, err := tmpFile.Write(raw); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		_ = os.Remove(tmpPath)
	}
}
