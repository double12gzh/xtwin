package dingtalk

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	maxActiveCards        = 20
	maxCardHistoryEntries = 256
)

type activeCardState struct {
	BizID      string    `json:"biz_id"`
	SurfaceID  string    `json:"surface_id"`
	ApprovalID string    `json:"approval_id,omitempty"`
	Title      string    `json:"title,omitempty"`
	FlowStatus string    `json:"flow_status"`
	UpdatedAt  time.Time `json:"updated_at"`
	Mutated    bool      `json:"-"`
}

type cardPoolDisk struct {
	Version       int                         `json:"version"`
	ActiveOrder   []string                    `json:"active_order,omitempty"`
	HistoryOrder  []string                    `json:"history_order,omitempty"`
	ByBizID       map[string]*activeCardState `json:"by_biz_id"`
	ByApprovalRef map[string]string           `json:"by_approval_ref,omitempty"`
}

// CardPool maintains a concurrency-safe 20-card active LRU pool of PROCESSING A2UI cards
// plus a bounded lookup table mapping approvalID / bizId to surface metadata.
type CardPool struct {
	mu            sync.Mutex
	persistMu     sync.Mutex
	persistPath   string
	maxActive     int
	activeOrder   []string
	byBizID       map[string]*activeCardState
	historyOrder  []string
	byApprovalRef map[string]string
}

// NewCardPool creates a CardPool capped at maxActive concurrent PROCESSING cards.
func NewCardPool(maxActive int) *CardPool {
	if maxActive <= 0 {
		maxActive = maxActiveCards
	}
	return &CardPool{
		maxActive:     maxActive,
		byBizID:       make(map[string]*activeCardState),
		byApprovalRef: make(map[string]string),
	}
}

// SetCardPoolPath configures atomic disk persistence (0600 + symlink guard) for c's A2UI CardPool
// and loads any existing persisted card state so card updates and callbacks survive restarts.
func (c *Channel) SetCardPoolPath(path string) {
	if c == nil {
		return
	}
	cleaned := strings.TrimSpace(path)
	if cleaned != "" {
		cleaned = filepath.Clean(cleaned)
	}
	c.cards.mu.Lock()
	c.cards.poolPath = cleaned
	if c.cards.pool == nil {
		c.cards.pool = NewCardPool(maxActiveCards)
	}
	pool := c.cards.pool
	c.cards.mu.Unlock()

	pool.setPersistPath(cleaned)
	pool.mu.Lock()
	var loadedTitles []string
	for _, st := range pool.byBizID {
		if st != nil && strings.TrimSpace(st.Title) != "" {
			loadedTitles = append(loadedTitles, st.Title)
		}
	}
	pool.mu.Unlock()
	for _, t := range loadedTitles {
		c.recordSentCardTitle(t)
	}
}

// ActiveCount returns the current number of active PROCESSING cards in the pool.
func (p *CardPool) ActiveCount() int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.activeOrder)
}

// ActiveCardCount returns the number of currently active PROCESSING A2UI cards on c.
func (c *Channel) ActiveCardCount() int {
	if c == nil {
		return 0
	}
	c.cards.mu.Lock()
	pool := c.cards.pool
	c.cards.mu.Unlock()
	if pool == nil {
		return 0
	}
	return pool.ActiveCount()
}

func (c *Channel) ensureCardPool() *CardPool {
	c.cards.mu.Lock()
	pool := c.cards.pool
	path := c.cards.poolPath
	if pool == nil {
		pool = NewCardPool(maxActiveCards)
		c.cards.pool = pool
		c.cards.mu.Unlock()
		if path != "" {
			pool.setPersistPath(path)
		}
		return pool
	}
	c.cards.mu.Unlock()
	return pool
}

func (p *CardPool) setPersistPath(path string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.persistPath = path
	if path != "" {
		p.loadFromDiskLocked(path)
	}
	p.mu.Unlock()
}

func (p *CardPool) loadFromDiskLocked(targetPath string) {
	dir := filepath.Dir(targetPath)
	if dirInfo, dErr := os.Lstat(dir); dErr == nil && dirInfo.Mode()&os.ModeSymlink != 0 {
		return
	}
	lstatInfo, err := os.Lstat(targetPath)
	if err != nil || lstatInfo.Mode()&os.ModeSymlink != 0 || !lstatInfo.Mode().IsRegular() {
		return
	}
	f, err := os.Open(targetPath) // #nosec G304 -- workspace-confined dingtalk_cards.json verified regular via Lstat
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	fstatInfo, err := f.Stat()
	if err != nil || !fstatInfo.Mode().IsRegular() || !os.SameFile(lstatInfo, fstatInfo) {
		return
	}
	raw, err := io.ReadAll(io.LimitReader(f, 2*1024*1024))
	if err != nil {
		return
	}
	var disk cardPoolDisk
	if err := json.Unmarshal(raw, &disk); err != nil {
		return
	}
	if p.byBizID == nil {
		p.byBizID = make(map[string]*activeCardState)
	}
	if p.byApprovalRef == nil {
		p.byApprovalRef = make(map[string]string)
	}
	seenHist := make(map[string]struct{}, len(disk.ByBizID))
	p.historyOrder = p.historyOrder[:0]
	for _, id := range disk.HistoryOrder {
		trimmed := strings.TrimSpace(id)
		st := disk.ByBizID[trimmed]
		if trimmed == "" || st == nil {
			continue
		}
		if _, dup := seenHist[trimmed]; dup {
			continue
		}
		cp := *st
		cp.BizID = trimmed
		p.byBizID[trimmed] = &cp
		p.historyOrder = append(p.historyOrder, trimmed)
		seenHist[trimmed] = struct{}{}
	}
	for id, st := range disk.ByBizID {
		trimmed := strings.TrimSpace(id)
		if trimmed == "" || st == nil {
			continue
		}
		if _, dup := seenHist[trimmed]; dup {
			continue
		}
		cp := *st
		cp.BizID = trimmed
		p.byBizID[trimmed] = &cp
		p.historyOrder = append(p.historyOrder, trimmed)
		seenHist[trimmed] = struct{}{}
	}
	for len(p.historyOrder) > maxCardHistoryEntries {
		drop := p.historyOrder[0]
		p.historyOrder = p.historyOrder[1:]
		delete(p.byBizID, drop)
	}
	for apr, biz := range disk.ByApprovalRef {
		cleanApr := strings.TrimSpace(apr)
		cleanBiz := strings.TrimSpace(biz)
		if cleanApr != "" && cleanBiz != "" {
			if _, ok := p.byBizID[cleanBiz]; ok {
				p.byApprovalRef[cleanApr] = cleanBiz
			}
		}
	}
	for biz, st := range p.byBizID {
		if apr := strings.TrimSpace(st.ApprovalID); apr != "" {
			if _, exists := p.byApprovalRef[apr]; !exists {
				p.byApprovalRef[apr] = biz
			}
		}
	}

	seenActive := make(map[string]struct{}, p.maxActive)
	p.activeOrder = p.activeOrder[:0]
	for _, id := range disk.ActiveOrder {
		trimmed := strings.TrimSpace(id)
		st, ok := p.byBizID[trimmed]
		if !ok || st.FlowStatus != flowStatusProcessing {
			continue
		}
		if _, dup := seenActive[trimmed]; dup {
			continue
		}
		p.activeOrder = append(p.activeOrder, trimmed)
		seenActive[trimmed] = struct{}{}
	}
	for _, id := range p.historyOrder {
		if _, dup := seenActive[id]; dup {
			continue
		}
		if st, ok := p.byBizID[id]; ok && st.FlowStatus == flowStatusProcessing {
			p.activeOrder = append(p.activeOrder, id)
			seenActive[id] = struct{}{}
		}
	}
	for len(p.activeOrder) > p.maxActive {
		oldest := p.activeOrder[0]
		p.activeOrder = p.activeOrder[1:]
		if old, ok := p.byBizID[oldest]; ok {
			old.FlowStatus = flowStatusFinish
		}
	}
}

func (p *CardPool) snapshotLocked() (string, cardPoolDisk) {
	if p.persistPath == "" {
		return "", cardPoolDisk{}
	}
	byBiz := make(map[string]*activeCardState, len(p.byBizID))
	for k, v := range p.byBizID {
		if v == nil {
			continue
		}
		cp := *v
		byBiz[k] = &cp
	}
	byApr := make(map[string]string, len(p.byApprovalRef))
	for k, v := range p.byApprovalRef {
		byApr[k] = v
	}
	return p.persistPath, cardPoolDisk{
		Version:       1,
		ActiveOrder:   append([]string(nil), p.activeOrder...),
		HistoryOrder:  append([]string(nil), p.historyOrder...),
		ByBizID:       byBiz,
		ByApprovalRef: byApr,
	}
}

func (p *CardPool) saveSnapshot(targetPath string, snap cardPoolDisk) {
	if targetPath == "" {
		return
	}
	p.persistMu.Lock()
	defer p.persistMu.Unlock()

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
	raw, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return
	}
	tmpFile, err := os.CreateTemp(dir, ".dingtalk_cards.*.tmp")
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

func (p *CardPool) registerProcessing(state activeCardState) (evicted *activeCardState) {
	bizID := strings.TrimSpace(state.BizID)
	if bizID == "" {
		return nil
	}
	p.mu.Lock()
	state.BizID = bizID
	state.FlowStatus = flowStatusProcessing

	// Remove existing active occurrence if re-registered, then append as most-recently-used.
	p.removeActiveLocked(bizID)
	if len(p.activeOrder) >= p.maxActive {
		oldestID := p.activeOrder[0]
		p.activeOrder = p.activeOrder[1:]
		if old, ok := p.byBizID[oldestID]; ok {
			cp := *old
			evicted = &cp
			old.FlowStatus = flowStatusFinish
		}
	}
	p.activeOrder = append(p.activeOrder, bizID)

	cp := state
	if _, existed := p.byBizID[bizID]; !existed {
		if len(p.historyOrder) >= maxCardHistoryEntries {
			drop := p.historyOrder[0]
			p.historyOrder = p.historyOrder[1:]
			p.removeActiveLocked(drop)
			if droppedState, hasDrop := p.byBizID[drop]; hasDrop && droppedState.ApprovalID != "" {
				if p.byApprovalRef[droppedState.ApprovalID] == drop {
					delete(p.byApprovalRef, droppedState.ApprovalID)
				}
			}
			delete(p.byBizID, drop)
		}
		p.historyOrder = append(p.historyOrder, bizID)
	}
	p.byBizID[bizID] = &cp
	if apr := strings.TrimSpace(state.ApprovalID); apr != "" {
		p.byApprovalRef[apr] = bizID
	}
	targetPath, snap := p.snapshotLocked()
	p.mu.Unlock()

	p.saveSnapshot(targetPath, snap)
	return evicted
}

func (p *CardPool) markFinished(bizOrApprovalID, flowStatus string) (activeCardState, bool) {
	key := strings.TrimSpace(bizOrApprovalID)
	if key == "" {
		return activeCardState{}, false
	}
	p.mu.Lock()
	bizID := key
	if mapped, ok := p.byApprovalRef[key]; ok {
		bizID = mapped
	}
	st, ok := p.byBizID[bizID]
	if !ok {
		p.mu.Unlock()
		return activeCardState{BizID: bizID}, false
	}
	p.removeActiveLocked(bizID)
	st.FlowStatus = flowStatus
	st.UpdatedAt = time.Now().UTC()
	out := *st
	targetPath, snap := p.snapshotLocked()
	p.mu.Unlock()

	p.saveSnapshot(targetPath, snap)
	return out, true
}

func (p *CardPool) removeActiveLocked(bizID string) {
	for i, id := range p.activeOrder {
		if id == bizID {
			p.activeOrder = append(p.activeOrder[:i], p.activeOrder[i+1:]...)
			return
		}
	}
}

func (p *CardPool) lookupSurfaceID(bizID, fallback string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if st, ok := p.byBizID[strings.TrimSpace(bizID)]; ok && st.SurfaceID != "" {
		return st.SurfaceID
	}
	return fallback
}

func (p *CardPool) resolveBizID(bizOrApprovalID string) string {
	key := strings.TrimSpace(bizOrApprovalID)
	if key == "" {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if mapped, ok := p.byApprovalRef[key]; ok {
		return mapped
	}
	if st, ok := p.byBizID[key]; ok && st.BizID != "" {
		return st.BizID
	}
	return key
}

func (p *CardPool) markMutated(bizID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if st, ok := p.byBizID[strings.TrimSpace(bizID)]; ok {
		st.Mutated = true
	}
}

func (p *CardPool) canRunInitialInputting(bizID string) bool {
	target := strings.TrimSpace(bizID)
	if target == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	st, ok := p.byBizID[target]
	if !ok || st.Mutated {
		return false
	}
	for _, id := range p.activeOrder {
		if id == target {
			return true
		}
	}
	return false
}
