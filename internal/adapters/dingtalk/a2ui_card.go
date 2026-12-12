package dingtalk

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// Adapter aliases Channel so callers may reference either *dingtalk.Channel or *dingtalk.Adapter.
type Adapter = Channel

var (
	_ sdk.ServeableChannel      = (*Channel)(nil)
	_ sdk.InteractiveChannel    = (*Channel)(nil)
	_ sdk.ProgressChannel       = (*Channel)(nil)
	_ sdk.ProgressUpdateChannel = (*Channel)(nil)
	_ sdk.EventEnricher         = (*Channel)(nil)
)

const (
	a2uiProtocolVersion    = "v1.0"
	a2uiPublicCatalogURL   = "https://dingtalk.com/card/a2ui/catalogs/public/catalog.json"
	flowStatusProcessing   = "PROCESSING"
	flowStatusInputting    = "INPUTTING"
	flowStatusFinish       = "FINISH"
	flowStatusError        = "ERROR"
	maxActiveCards         = 20
	maxCardHistoryEntries  = 256
	maxSideBySideWidth     = 17
	numActionSlots         = 4
	tileBGDefaultColor     = "common_fg_z1_color"
	tileBorderDefaultColor = "common_line_light_color"
	tileTextDefaultColor   = "common_level1_base_color"
	tileTextSecondaryColor = "common_level2_base_color"
	tileTextPrimaryColor   = "common_link_color"
	tileTextRedColor       = "common_red1_color"
	tileTextOrangeColor    = "common_orange1_color"
	tileTextGreenColor     = "common_green1_color"
	menuSurfaceID          = "xtwin-menu"
)

// CardButtonSpec describes one interactive tile or footer link rendered inside an A2UI v1.0 card.
type CardButtonSpec struct {
	Label          string         `json:"label"`
	Action         string         `json:"action"`
	Primary        bool           `json:"primary,omitempty"`
	CollectInput   bool           `json:"collect_input,omitempty"`
	Badge          string         `json:"badge,omitempty"`
	BadgeTheme     string         `json:"badge_theme,omitempty"`
	PrefixTag      string         `json:"prefix_tag,omitempty"`
	PrefixTagTheme string         `json:"prefix_tag_theme,omitempty"`
	Footer         bool           `json:"footer,omitempty"`
	Context        map[string]any `json:"context,omitempty"`
}

type a2uiFieldSpec struct {
	Label        string
	InitialValue string
	LongText     bool
}

type activeCardState struct {
	BizID      string    `json:"biz_id"`
	SurfaceID  string    `json:"surface_id"`
	ApprovalID string    `json:"approval_id,omitempty"`
	Title      string    `json:"title,omitempty"`
	FlowStatus string    `json:"flow_status"`
	UpdatedAt  time.Time `json:"updated_at"`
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
	c.sentMu.Lock()
	c.cardPoolPath = cleaned
	if c.cardPool == nil {
		c.cardPool = NewCardPool(maxActiveCards)
	}
	pool := c.cardPool
	c.sentMu.Unlock()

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

// ActiveCardCount returns the number of currently active PROCESSING A2UI cards on c.
func (c *Channel) ActiveCardCount() int {
	if c == nil || c.cardPool == nil {
		return 0
	}
	return c.cardPool.ActiveCount()
}

// DisplayWidth measures terminal/button display width (CJK & full-width runes = 2, ASCII = 1).
func DisplayWidth(s string) int {
	width := 0
	for _, r := range s {
		if isWideRune(r) {
			width += 2
		} else {
			width++
		}
	}
	return width
}

func isWideRune(r rune) bool {
	if unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hangul, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) {
		return true
	}
	return (r >= 0x1100 && r <= 0x115F) ||
		(r >= 0x2E80 && r <= 0xA4CF) ||
		(r >= 0xF900 && r <= 0xFAFF) ||
		(r >= 0xFE10 && r <= 0xFE6F) ||
		(r >= 0xFF01 && r <= 0xFF60) ||
		(r >= 0xFFE0 && r <= 0xFFE6)
}

// LayoutActionButtons builds A2UI Button/Text/Row component definitions and returns (components, rootChildIDs).
// Adjacent buttons with DisplayWidth(label) <= 17 are placed side-by-side in 2-column Rows; wider labels stack single-column.
func LayoutActionButtons(idPrefix string, specs []CardButtonSpec) (components []map[string]any, rootChildren []string) {
	pfx := sanitizeSurfaceID(nonEmpty(idPrefix, "btn"))
	components = make([]map[string]any, 0, len(specs)*2+len(specs)/2)
	rootChildren = make([]string, 0, len(specs))

	var pendingShortBtnID string
	rowIdx := 0

	flushPending := func() {
		if pendingShortBtnID != "" {
			rootChildren = append(rootChildren, pendingShortBtnID)
			pendingShortBtnID = ""
		}
	}

	for i, spec := range specs {
		label := strings.TrimSpace(spec.Label)
		if label == "" {
			continue
		}
		btnID := fmt.Sprintf("%s-b%d", pfx, i+1)
		lblID := fmt.Sprintf("%s-l%d", pfx, i+1)
		actName := nonEmpty(spec.Action, fmt.Sprintf("act_%d", i+1))

		evObj := map[string]any{
			"name": actName,
		}
		if len(spec.Context) > 0 || spec.CollectInput {
			ctxCopy := make(map[string]any, len(spec.Context)+1)
			for k, v := range spec.Context {
				ctxCopy[k] = v
			}
			if spec.CollectInput {
				ctxCopy["value"] = map[string]any{"path": "/value"}
			}
			evObj["context"] = ctxCopy
		}
		textColor := tileTextDefaultColor
		if spec.Primary {
			textColor = tileTextPrimaryColor
		}
		a11y := map[string]any{
			"label":       label,
			"description": label,
		}
		rowChildren := make([]string, 0, 3)
		extraW := 0
		if pTag := strings.TrimSpace(spec.PrefixTag); pTag != "" {
			tagID := fmt.Sprintf("%s-ptag%d", pfx, i+1)
			components = append(components, map[string]any{
				"id":        tagID,
				"component": "Tag",
				"text":      pTag,
				"theme":     nonEmpty(spec.PrefixTagTheme, "gray"),
			})
			rowChildren = append(rowChildren, tagID)
			extraW += DisplayWidth(pTag) + 3
		}
		w := DisplayWidth(label) + extraW
		maxLines := 1
		if w > 42 {
			maxLines = 2
		}
		lblComp := map[string]any{
			"id":            lblID,
			"component":     "Text",
			"text":          label,
			"variant":       "caption",
			"bold":          spec.Primary,
			"maxLine":       maxLines,
			"colorToken":    textColor,
			"accessibility": a11y,
		}
		components = append(components, lblComp)
		rowChildren = append(rowChildren, lblID)
		if bTag := strings.TrimSpace(spec.Badge); bTag != "" {
			badgeID := fmt.Sprintf("%s-badge%d", pfx, i+1)
			components = append(components, map[string]any{
				"id":        badgeID,
				"component": "Tag",
				"text":      bTag,
				"theme":     nonEmpty(spec.BadgeTheme, "blue"),
			})
			rowChildren = append(rowChildren, badgeID)
			extraW += DisplayWidth(bTag) + 3
		}
		btnComp := map[string]any{
			"id":                   btnID,
			"component":            "Row",
			"children":             rowChildren,
			"align":                "center",
			"gap":                  6,
			"padding":              8,
			"cornerRadius":         6,
			"backgroundColorToken": tileBGDefaultColor,
			"borderColorToken":     tileBorderDefaultColor,
			"borderWidth":          0.5,
			"accessibility":        a11y,
			"action": map[string]any{
				"event": evObj,
			},
		}
		components = append(components, btnComp)

		if DisplayWidth(label)+extraW <= maxSideBySideWidth && !spec.CollectInput {
			if pendingShortBtnID == "" {
				pendingShortBtnID = btnID
			} else {
				rowIdx++
				rowID := fmt.Sprintf("%s-row%d", pfx, rowIdx)
				components = append(components, map[string]any{
					"id":           rowID,
					"component":    "ColumnLayout",
					"columns":      2,
					"columnWidths": []int{1, 1},
					"responsive":   false,
					"gap":          8,
					"children":     []string{pendingShortBtnID, btnID},
				})
				rootChildren = append(rootChildren, rowID)
				pendingShortBtnID = ""
			}
		} else {
			flushPending()
			rootChildren = append(rootChildren, btnID)
		}
	}
	flushPending()
	return components, rootChildren
}

// EncodeA2UIMessages serializes an ordered slice of A2UI v1.0 message maps into the
// JSON string array format required by `dws chat message send-a2ui-card --content`.
func EncodeA2UIMessages(msgs []map[string]any) (string, error) {
	encoded := make([]string, 0, len(msgs))
	for _, msg := range msgs {
		b, err := json.Marshal(msg)
		if err != nil {
			return "", errcode.ErrInternal.Wrap(err)
		}
		encoded = append(encoded, string(b))
	}
	outer, err := json.Marshal(encoded)
	if err != nil {
		return "", errcode.ErrInternal.Wrap(err)
	}
	return string(outer), nil
}

// normalizeDingTalkMarkdown preserves intended single-newline breaks in DingTalk's
// Markdown renderer, which otherwise collapses consecutive plain lines into one paragraph.
func normalizeDingTalkMarkdown(raw string) string {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	if len(lines) <= 1 {
		return normalized
	}
	inFence := false
	out := make([]string, len(lines))
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
			out[i] = line
			continue
		}
		if inFence || trimmed == "" || i == len(lines)-1 {
			out[i] = line
			continue
		}
		nextTrimmed := strings.TrimSpace(lines[i+1])
		if nextTrimmed == "" ||
			strings.HasPrefix(trimmed, "#") ||
			strings.HasPrefix(trimmed, "- ") ||
			strings.HasPrefix(trimmed, "* ") ||
			strings.HasPrefix(trimmed, "> ") ||
			strings.HasPrefix(trimmed, "|") ||
			strings.HasPrefix(nextTrimmed, "```") ||
			strings.HasPrefix(nextTrimmed, "#") ||
			strings.HasPrefix(nextTrimmed, "- ") ||
			strings.HasPrefix(nextTrimmed, "* ") ||
			strings.HasPrefix(nextTrimmed, "> ") ||
			strings.HasPrefix(nextTrimmed, "|") {
			out[i] = line
			continue
		}
		if strings.HasSuffix(line, "  ") {
			out[i] = line
		} else {
			out[i] = line + "  "
		}
	}
	return strings.Join(out, "\n")
}

func stripInlineMarkdownForCaption(raw string) string {
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		cleaned := strings.ReplaceAll(line, "**", "")
		cleaned = strings.ReplaceAll(cleaned, "`", "")
		trimmed := strings.TrimSpace(cleaned)
		if strings.HasPrefix(trimmed, "- ") {
			cleaned = "• " + strings.TrimSpace(strings.TrimPrefix(trimmed, "- "))
		}
		if strings.HasPrefix(trimmed, "_") && strings.HasSuffix(trimmed, "_") && len(trimmed) > 2 {
			cleaned = strings.Trim(trimmed, "_")
		}
		out = append(out, cleaned)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func buildCaptionBodyComponent(rawText string) map[string]any {
	txt := stripInlineMarkdownForCaption(nonEmpty(rawText, "-"))
	isError := strings.HasPrefix(txt, "⚠️")
	isProgress := strings.HasPrefix(txt, "⏳")
	isSuccess := strings.HasPrefix(txt, "✅")
	isInfo := strings.HasPrefix(txt, "ℹ️")
	prominent := isError || isProgress || isSuccess || isInfo
	bodyColor := tileTextSecondaryColor
	switch {
	case isError:
		bodyColor = tileTextRedColor
	case isProgress || isInfo:
		bodyColor = tileTextOrangeColor
	case isSuccess:
		bodyColor = tileTextGreenColor
	}
	variant := "caption"
	if prominent {
		variant = "body"
	}
	return map[string]any{
		"id":         "body",
		"component":  "Text",
		"text":       txt,
		"maxLine":    60,
		"variant":    variant,
		"bold":       prominent,
		"colorToken": bodyColor,
	}
}

func buildFooterComponents(specs []CardButtonSpec) (components []map[string]any, childIDs []string) {
	components = make([]map[string]any, 0, len(specs)*2)
	childIDs = make([]string, 0, len(specs))
	for i, spec := range specs {
		label := strings.TrimSpace(spec.Label)
		if label == "" {
			continue
		}
		btnID := fmt.Sprintf("ft-b%d", i+1)
		lblID := fmt.Sprintf("ft-l%d", i+1)
		actName := nonEmpty(spec.Action, fmt.Sprintf("ft_%d", i+1))
		evObj := map[string]any{"name": actName}
		if len(spec.Context) > 0 {
			ctxCopy := make(map[string]any, len(spec.Context))
			for k, v := range spec.Context {
				ctxCopy[k] = v
			}
			evObj["context"] = ctxCopy
		}
		a11y := map[string]any{"label": label, "description": label}
		components = append(components,
			map[string]any{
				"id":            lblID,
				"component":     "Text",
				"text":          label,
				"variant":       "caption",
				"bold":          false,
				"colorToken":    tileTextPrimaryColor,
				"maxLine":       1,
				"accessibility": a11y,
			},
			map[string]any{
				"id":            btnID,
				"component":     "Row",
				"align":         "center",
				"padding":       4,
				"children":      []string{lblID},
				"accessibility": a11y,
				"action":        map[string]any{"event": evObj},
			},
		)
		childIDs = append(childIDs, btnID)
	}
	return components, childIDs
}

func buildA2UICardComponentsWithField(title, markdownBody string, buttons []CardButtonSpec, field *a2uiFieldSpec, captionBody bool) []map[string]any {
	children := make([]string, 0, 4+numActionSlots)
	children = append(children, "title", "body")

	var bodyComp map[string]any
	if captionBody {
		bodyComp = buildCaptionBodyComponent(markdownBody)
	} else {
		bodyComp = map[string]any{
			"id":        "body",
			"component": "Markdown",
			"content":   normalizeDingTalkMarkdown(nonEmpty(markdownBody, "-")),
		}
	}

	comps := []map[string]any{
		{
			"id":         "title",
			"component":  "Text",
			"text":       nonEmpty(title, "XTwin"),
			"bold":       true,
			"colorToken": tileTextDefaultColor,
		},
		bodyComp,
	}

	if field != nil {
		variant := "shortText"
		if field.LongText {
			variant = "longText"
		}
		children = append(children, "input")
		comps = append(comps, map[string]any{
			"id":        "input",
			"component": "TextField",
			"label":     nonEmpty(field.Label, "Edit Reply"),
			"value":     map[string]any{"path": "/value"},
			"variant":   variant,
		})
	}

	var mainBtns, footerBtns []CardButtonSpec
	for _, b := range buttons {
		if b.Footer {
			footerBtns = append(footerBtns, b)
		} else {
			mainBtns = append(mainBtns, b)
		}
	}

	var btnChildren []string
	if len(mainBtns) > 0 {
		var btnComps []map[string]any
		btnComps, btnChildren = LayoutActionButtons("act", mainBtns)
		comps = append(comps, btnComps...)
	}

	for i := 0; i < numActionSlots; i++ {
		slotID := fmt.Sprintf("act-slot-%d", i+1)
		children = append(children, slotID)
		slotChildren := []string{}
		if i < len(btnChildren) {
			if i == numActionSlots-1 && len(btnChildren) > numActionSlots {
				slotChildren = append(slotChildren, btnChildren[i:]...)
			} else {
				slotChildren = []string{btnChildren[i]}
			}
		}
		slotComp := map[string]any{
			"id":        slotID,
			"component": "Column",
			"children":  slotChildren,
		}
		if len(slotChildren) > 1 {
			slotComp["gap"] = 8
		}
		comps = append(comps, slotComp)
	}

	footerChildren := []string{}
	if len(footerBtns) > 0 {
		var ftComps []map[string]any
		ftComps, footerChildren = buildFooterComponents(footerBtns)
		comps = append(comps, ftComps...)
	}
	children = append(children, "footer")
	comps = append(comps, map[string]any{
		"id":        "footer",
		"component": "Row",
		"align":     "center",
		"gap":       16,
		"children":  footerChildren,
	})

	root := map[string]any{
		"id":        "root",
		"component": "Column",
		"gap":       8,
		"children":  children,
	}
	return append([]map[string]any{root}, comps...)
}

// BuildNewA2UICardMessages constructs a complete 3-message A2UI v1.0 card initialization array.
func BuildNewA2UICardMessages(surfaceID, title, markdownBody string, buttons []CardButtonSpec) []map[string]any {
	return buildNewA2UICardMessagesWithField(surfaceID, title, markdownBody, buttons, nil, false)
}

func buildNewA2UICardMessagesWithField(surfaceID, title, markdownBody string, buttons []CardButtonSpec, field *a2uiFieldSpec, captionBody bool) []map[string]any {
	sid := sanitizeSurfaceID(nonEmpty(surfaceID, "xtwin-card"))
	allComps := buildA2UICardComponentsWithField(title, markdownBody, buttons, field, captionBody)
	model := map[string]any{}
	if field != nil {
		model["value"] = field.InitialValue
	}

	return []map[string]any{
		{
			"version": a2uiProtocolVersion,
			"createSurface": map[string]any{
				"surfaceId": sid,
				"catalogId": a2uiPublicCatalogURL,
			},
		},
		{
			"version": a2uiProtocolVersion,
			"updateDataModel": map[string]any{
				"surfaceId": sid,
				"path":      "/",
				"value":     model,
			},
		},
		{
			"version": a2uiProtocolVersion,
			"updateComponents": map[string]any{
				"surfaceId":  sid,
				"components": allComps,
			},
		},
	}
}

// BuildDeltaA2UICardMessages constructs an in-place A2UI v1.0 delta update (`updateComponents` only, no `createSurface`).
func BuildDeltaA2UICardMessages(surfaceID, title, markdownBody string, buttons []CardButtonSpec) []map[string]any {
	return buildDeltaA2UICardMessagesWithField(surfaceID, title, markdownBody, buttons, nil, false)
}

func buildDeltaA2UICardMessagesWithField(surfaceID, title, markdownBody string, buttons []CardButtonSpec, field *a2uiFieldSpec, captionBody bool) []map[string]any {
	sid := sanitizeSurfaceID(nonEmpty(surfaceID, "xtwin-card"))
	allComps := buildA2UICardComponentsWithField(title, markdownBody, buttons, field, captionBody)
	msgs := make([]map[string]any, 0, 2)
	if field != nil {
		msgs = append(msgs, map[string]any{
			"version": a2uiProtocolVersion,
			"updateDataModel": map[string]any{
				"surfaceId": sid,
				"path":      "/",
				"value":     map[string]any{"value": field.InitialValue},
			},
		})
	}
	msgs = append(msgs, map[string]any{
		"version": a2uiProtocolVersion,
		"updateComponents": map[string]any{
			"surfaceId":  sid,
			"components": allComps,
		},
	})
	return msgs
}

// BuildSendA2UICardArgs builds `dws chat message send-a2ui-card` arguments for either a group conversation or direct openDingTalkId.
func BuildSendA2UICardArgs(cfg config.DingTalkChannelConfig, threadID, contentJSON string) ([]string, error) {
	target := strings.TrimSpace(threadID)
	if target == "" {
		target = strings.TrimSpace(cfg.DefaultChatID)
	}
	if target == "" {
		return nil, errcode.ErrParamMissing.WithMsg("dingtalk send-a2ui-card requires threadID or channels.dingtalk.default_chat_id")
	}

	args := []string{"chat", "message", "send-a2ui-card"}
	if dmID, isDM := resolveOpenDingTalkDMTarget(target); isDM {
		if dmID == "" {
			return nil, errcode.ErrParamMissing.WithMsg("empty dm: openDingTalkId target for send-a2ui-card")
		}
		args = append(args, "--open-dingtalk-id", dmID)
	} else {
		args = append(args, "--conversation-id", target)
	}
	args = append(args, "--content", contentJSON, "-y", "-f", "json")
	args = appendProfileFlag(args, cfg.Profile)
	return args, nil
}

// BuildUpdateA2UICardArgs builds `dws chat message update-a2ui-card` arguments.
func BuildUpdateA2UICardArgs(cfg config.DingTalkChannelConfig, bizID, contentJSON, flowStatus string) ([]string, error) {
	id := strings.TrimSpace(bizID)
	if id == "" {
		return nil, errcode.ErrParamMissing.WithMsg("dingtalk update-a2ui-card requires biz_id")
	}
	status := strings.ToUpper(strings.TrimSpace(flowStatus))
	if status == "" {
		status = flowStatusFinish
	}
	args := []string{
		"chat", "message", "update-a2ui-card",
		"--biz-id", id,
		"--content", contentJSON,
		"--flow-status", status,
		"-y", "-f", "json",
	}
	args = appendProfileFlag(args, cfg.Profile)
	return args, nil
}

func resolveOpenDingTalkDMTarget(target string) (string, bool) {
	t := strings.TrimSpace(target)
	if strings.HasPrefix(t, "dm:") {
		return strings.TrimSpace(strings.TrimPrefix(t, "dm:")), true
	}
	if !strings.HasPrefix(t, "cid") && (strings.HasPrefix(t, "Dd") || strings.HasPrefix(t, "odt_") || strings.HasPrefix(t, "$:")) {
		return t, true
	}
	return "", false
}

// SendApprovalCard implements sdk.InteractiveChannel via `dws chat message send-a2ui-card`.
func (c *Channel) SendApprovalCard(ctx context.Context, threadID string, card sdk.ApprovalCard) (string, error) {
	target := resolveCardTargetFromMeta(threadID, c.cfg.DefaultChatID, card.Metadata, "")
	surfaceID := "xtwin-apr-" + sanitizeSurfaceID(nonEmpty(card.ApprovalID, "card"))
	title := nonEmpty(card.Title, fmt.Sprintf("Approval Required | %s", card.ApprovalID))
	buttons := buildApprovalButtons(card)
	if strings.EqualFold(card.Kind, "menu") {
		var (
			existingBiz string
			rev         uint64
			field       *a2uiFieldSpec
		)
		if card.Metadata != nil {
			existingBiz = nonEmpty(card.Metadata["existing_biz_id"], card.Metadata[sdk.MetaKeyExistingMessageID])
			if rawRev := strings.TrimSpace(card.Metadata["menu_revision"]); rawRev != "" {
				if parsed, pErr := strconv.ParseUint(rawRev, 10, 64); pErr == nil {
					rev = parsed
				}
			}
			if lbl := strings.TrimSpace(card.Metadata["menu_input_label"]); lbl != "" {
				field = &a2uiFieldSpec{
					Label:        lbl,
					InitialValue: card.Metadata["menu_input_value"],
					LongText:     strings.EqualFold(strings.TrimSpace(card.Metadata["menu_input_long"]), strTrue),
				}
			}
		}
		return c.sendMenuCardWithOptions(ctx, target, existingBiz, title, strings.TrimSpace(card.Summary), buttons, rev, field)
	}
	var field *a2uiFieldSpec
	if strings.EqualFold(strings.TrimSpace(card.Kind), sdk.ApprovalKindDraftReply) && strings.TrimSpace(card.Summary) != "" {
		field = &a2uiFieldSpec{
			Label:        "Edit Draft Reply",
			InitialValue: strings.TrimSpace(card.Summary),
			LongText:     true,
		}
	}
	body := buildApprovalCaptionBody(card)
	return c.sendAndTrackA2UICardWithField(ctx, target, surfaceID, card.ApprovalID, title, body, buttons, field, true, true)
}

// UpdateCallbackCard implements sdk.InteractiveChannel via `dws chat message update-a2ui-card`.
func (c *Channel) UpdateCallbackCard(ctx context.Context, callbackToken string, outcome sdk.ActionOutcome, _ string) error {
	lookup := nonEmpty(callbackToken, outcome.ApprovalID)
	if lookup == "" {
		return nil
	}
	flowStatus := flowStatusFinish
	statusEmoji := "✅"
	if strings.EqualFold(outcome.Status, "error") {
		flowStatus = flowStatusError
		statusEmoji = "⚠️"
	}
	state, found := c.ensureCardPool().markFinished(lookup, flowStatus)
	bizID := nonEmpty(state.BizID, strings.TrimSpace(callbackToken))
	if bizID == "" {
		return nil
	}
	surfaceID := state.SurfaceID
	if !found || surfaceID == "" {
		surfaceID = "xtwin-apr-" + sanitizeSurfaceID(nonEmpty(outcome.ApprovalID, bizID))
	}
	title := nonEmpty(outcome.Title, fmt.Sprintf("Resolved | %s", outcome.ApprovalID))
	c.recordSentCardTitle(title)
	rawBody := strings.TrimSpace(nonEmpty(outcome.Body, outcome.Status))
	if rawBody != "" && !strings.HasPrefix(rawBody, statusEmoji) && !strings.HasPrefix(rawBody, "✅") && !strings.HasPrefix(rawBody, "⚠️") {
		rawBody = statusEmoji + " " + rawBody
	}
	contentJSON, err := EncodeA2UIMessages(buildDeltaA2UICardMessagesWithField(surfaceID, title, rawBody, nil, nil, true))
	if err != nil {
		return err
	}
	args, err := BuildUpdateA2UICardArgs(c.cfg, bizID, contentJSON, flowStatus)
	if err != nil {
		return err
	}
	_, err = c.runJSON(ctx, args)
	return err
}

// StartProgress implements sdk.ProgressChannel via `dws chat message send-a2ui-card` in PROCESSING state.
func (c *Channel) StartProgress(ctx context.Context, ev sdk.Event, agentName, summary string) (string, error) {
	target := resolveEventCardTarget(ev, c.cfg.DefaultChatID)
	if target == "" {
		return "", errcode.ErrParamMissing.WithMsg("dingtalk StartProgress requires conversation_id or sender_open_dingtalk_id")
	}
	surfaceID := "xtwin-prog-" + sanitizeSurfaceID(nonEmpty(ev.RequestID, ev.ID))
	title := fmt.Sprintf("Working | %s", nonEmpty(agentName, "agent"))
	body := fmt.Sprintf("⏳ Processing request: %s", nonEmpty(summary, "running..."))
	return c.sendAndTrackA2UICardWithField(ctx, target, surfaceID, "", title, body, nil, nil, false, true)
}

// UpdateProgress implements sdk.ProgressUpdateChannel via `dws chat message update-a2ui-card` in INPUTTING state.
func (c *Channel) UpdateProgress(ctx context.Context, _ sdk.Event, cardRef, agentName, status string) error {
	bizID := strings.TrimSpace(cardRef)
	body := strings.TrimSpace(status)
	if bizID == "" || body == "" {
		return nil
	}
	title := fmt.Sprintf("Working | %s", nonEmpty(agentName, "agent"))
	c.recordSentCardTitle(title)
	surfaceID := c.ensureCardPool().lookupSurfaceID(bizID, "xtwin-prog-"+sanitizeSurfaceID(bizID))
	if !strings.HasPrefix(body, "⏳") {
		body = "⏳ " + body
	}
	contentJSON, err := EncodeA2UIMessages(buildDeltaA2UICardMessagesWithField(surfaceID, title, body, nil, nil, true))
	if err != nil {
		return err
	}
	args, err := BuildUpdateA2UICardArgs(c.cfg, bizID, contentJSON, flowStatusInputting)
	if err != nil {
		return err
	}
	_, err = c.runJSON(ctx, args)
	return err
}

// FinishProgress implements sdk.ProgressChannel via `dws chat message update-a2ui-card` with FINISH or ERROR.
func (c *Channel) FinishProgress(ctx context.Context, _ sdk.Event, cardRef, agentName string, res sdk.DispatchResult, dispatchErr error) error {
	bizID := strings.TrimSpace(cardRef)
	if bizID == "" {
		return nil
	}
	flowStatus := flowStatusFinish
	statusEmoji := "✅"
	title := fmt.Sprintf("Completed | %s", nonEmpty(agentName, res.AgentName))
	body := strings.TrimSpace(res.Output)
	if dispatchErr != nil {
		flowStatus = flowStatusError
		statusEmoji = "⚠️"
		title = fmt.Sprintf("Failed | %s", nonEmpty(agentName, "agent"))
		if body == "" {
			body = logger.RedactSecrets(dispatchErr.Error())
		}
	}
	if body == "" {
		body = "Done."
	}
	if !strings.HasPrefix(body, "✅") && !strings.HasPrefix(body, "⚠️") && !strings.HasPrefix(body, "⏳") && !strings.HasPrefix(body, "ℹ️") {
		body = statusEmoji + " " + body
	}
	c.recordSentCardTitle(title)

	state, found := c.ensureCardPool().markFinished(bizID, flowStatus)
	surfaceID := state.SurfaceID
	if !found || surfaceID == "" {
		surfaceID = "xtwin-prog-" + sanitizeSurfaceID(bizID)
	}
	contentJSON, err := EncodeA2UIMessages(buildDeltaA2UICardMessagesWithField(surfaceID, title, body, nil, nil, true))
	if err != nil {
		return err
	}
	args, err := BuildUpdateA2UICardArgs(c.cfg, bizID, contentJSON, flowStatus)
	if err != nil {
		return err
	}
	_, err = c.runJSON(ctx, args)
	return err
}

// SendMenuCard delivers or updates an in-chat `/menu` A2UI card with opaque server-side intent buttons.
func (c *Channel) SendMenuCard(ctx context.Context, threadID, existingBizID, title, markdownBody string, buttons []CardButtonSpec) (string, error) {
	return c.sendMenuCardWithOptions(ctx, threadID, existingBizID, title, markdownBody, buttons, 0, nil)
}

func (c *Channel) lockMenuBiz(key string) func() {
	if c == nil {
		return func() {}
	}
	k := strings.TrimSpace(key)
	if k == "" {
		k = "_default"
	}
	c.menuLockMu.Lock()
	if c.menuBizLocks == nil {
		c.menuBizLocks = make(map[string]*sync.Mutex)
	}
	mu, ok := c.menuBizLocks[k]
	if !ok {
		mu = &sync.Mutex{}
		c.menuBizLocks[k] = mu
	}
	c.menuLockMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

func (c *Channel) shouldSkipMenuRevision(bizID string, revision uint64) bool {
	if c == nil || revision == 0 || strings.TrimSpace(bizID) == "" {
		return false
	}
	c.menuRevMu.Lock()
	defer c.menuRevMu.Unlock()
	if c.menuLastRev == nil {
		return false
	}
	prev, ok := c.menuLastRev[bizID]
	return ok && revision < prev
}

func (c *Channel) recordMenuRevision(bizID string, revision uint64) {
	if c == nil || revision == 0 || strings.TrimSpace(bizID) == "" {
		return
	}
	c.menuRevMu.Lock()
	defer c.menuRevMu.Unlock()
	if c.menuLastRev == nil {
		c.menuLastRev = make(map[string]uint64)
	}
	if prev, ok := c.menuLastRev[bizID]; !ok || revision > prev {
		c.menuLastRev[bizID] = revision
	}
}

func (c *Channel) sendMenuCardWithOptions(ctx context.Context, threadID, existingBizID, title, markdownBody string, buttons []CardButtonSpec, revision uint64, field *a2uiFieldSpec) (string, error) {
	if biz := strings.TrimSpace(existingBizID); biz != "" {
		unlock := c.lockMenuBiz(biz)
		defer unlock()

		if c.shouldSkipMenuRevision(biz, revision) {
			return biz, nil
		}
		surfaceID := c.ensureCardPool().lookupSurfaceID(biz, menuSurfaceID)
		contentJSON, err := EncodeA2UIMessages(buildDeltaA2UICardMessagesWithField(surfaceID, title, markdownBody, buttons, field, true))
		if err != nil {
			return "", err
		}
		args, err := BuildUpdateA2UICardArgs(c.cfg, biz, contentJSON, flowStatusInputting)
		if err != nil {
			return "", err
		}
		if _, err := c.runJSON(ctx, args); err != nil {
			return "", err
		}
		c.recordSentCardTitle(title)
		c.recordMenuRevision(biz, revision)
		c.trackNewProcessingCard(ctx, activeCardState{
			BizID:     biz,
			SurfaceID: surfaceID,
			Title:     title,
			UpdatedAt: c.now(),
		})
		return biz, nil
	}
	unlock := c.lockMenuBiz("new:" + strings.TrimSpace(threadID))
	defer unlock()
	bizID, err := c.sendAndTrackA2UICardWithField(ctx, threadID, menuSurfaceID, "", title, markdownBody, buttons, field, true, true)
	if err == nil && bizID != "" {
		c.recordMenuRevision(bizID, revision)
	}
	return bizID, err
}

func buildInitialAckDeltaMessages(surfaceID, title string) []map[string]any {
	sid := sanitizeSurfaceID(nonEmpty(surfaceID, "xtwin-card"))
	return []map[string]any{
		{
			"version": a2uiProtocolVersion,
			"updateComponents": map[string]any{
				"surfaceId": sid,
				"components": []map[string]any{
					{
						"id":         "title",
						"component":  "Text",
						"text":       nonEmpty(title, "XTwin"),
						"bold":       true,
						"colorToken": tileTextDefaultColor,
					},
				},
			},
		},
	}
}

func (c *Channel) sendAndTrackA2UICardWithField(ctx context.Context, threadID, surfaceID, approvalID, title, markdownBody string, buttons []CardButtonSpec, field *a2uiFieldSpec, activateInputting, captionBody bool) (string, error) {
	c.recordSentCardTitle(title)
	contentJSON, err := EncodeA2UIMessages(buildNewA2UICardMessagesWithField(surfaceID, title, markdownBody, buttons, field, captionBody))
	if err != nil {
		return "", err
	}
	args, err := BuildSendA2UICardArgs(c.cfg, threadID, contentJSON)
	if err != nil {
		return "", err
	}
	res, err := c.runJSON(ctx, args)
	if err != nil {
		return "", err
	}
	if sentID := extractSentMessageID(res); sentID != "" {
		c.recordSentMessageID(sentID)
	}
	bizID := extractA2UIBizID(res)
	if bizID != "" {
		cleanSurface := sanitizeSurfaceID(surfaceID)
		c.trackNewProcessingCard(ctx, activeCardState{
			BizID:      bizID,
			SurfaceID:  cleanSurface,
			ApprovalID: strings.TrimSpace(approvalID),
			Title:      title,
			UpdatedAt:  c.now(),
		})
		if activateInputting {
			if ackJSON, ackErr := EncodeA2UIMessages(buildInitialAckDeltaMessages(cleanSurface, title)); ackErr == nil {
				if updArgs, argErr := BuildUpdateA2UICardArgs(c.cfg, bizID, ackJSON, flowStatusInputting); argErr == nil {
					if _, updErr := c.runJSON(ctx, updArgs); updErr != nil {
						logger.Warn(ctx, "failed transitioning dingtalk A2UI card to INPUTTING",
							zap.String("biz_id", bizID),
							zap.String("error", logger.RedactSecrets(updErr.Error())),
						)
					}
				}
			}
		}
	}
	return bizID, nil
}

func (c *Channel) trackNewProcessingCard(ctx context.Context, state activeCardState) {
	evicted := c.ensureCardPool().registerProcessing(state)
	if evicted == nil || strings.TrimSpace(evicted.BizID) == "" {
		return
	}
	evictBody := "Card streaming session closed automatically after active card limit was reached."
	contentJSON, err := EncodeA2UIMessages(BuildDeltaA2UICardMessages(evicted.SurfaceID, nonEmpty(evicted.Title, "XTwin"), evictBody, nil))
	if err != nil {
		return
	}
	args, err := BuildUpdateA2UICardArgs(c.cfg, evicted.BizID, contentJSON, flowStatusFinish)
	if err != nil {
		return
	}
	if _, updErr := c.runJSON(ctx, args); updErr != nil {
		logger.Warn(ctx, "failed finalizing evicted dingtalk A2UI card",
			zap.String("biz_id", evicted.BizID),
			zap.String("error", logger.RedactSecrets(updErr.Error())),
		)
	}
}

func (c *Channel) ensureCardPool() *CardPool {
	c.sentMu.Lock()
	pool := c.cardPool
	path := c.cardPoolPath
	if pool == nil {
		pool = NewCardPool(maxActiveCards)
		c.cardPool = pool
		c.sentMu.Unlock()
		if path != "" {
			pool.setPersistPath(path)
		}
		return pool
	}
	c.sentMu.Unlock()
	return pool
}

func (p *CardPool) lookupSurfaceID(bizID, fallback string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if st, ok := p.byBizID[strings.TrimSpace(bizID)]; ok && st.SurfaceID != "" {
		return st.SurfaceID
	}
	return fallback
}

func resolveEventCardTarget(ev sdk.Event, defaultChatID string) string {
	return resolveCardTargetFromMeta(ev.ThreadID, defaultChatID, ev.Metadata, ev.ActorID)
}

func resolveCardTargetFromMeta(threadID, defaultChatID string, meta map[string]string, actorID string) string {
	t := strings.TrimSpace(threadID)
	if strings.HasPrefix(t, "dm:") {
		return t
	}
	if meta != nil && (strings.EqualFold(strings.TrimSpace(meta[sdk.MetaKeyChatType]), sdk.ChatTypeDirect) || isDirectEventType(strings.TrimSpace(meta[metaKeyEventType]))) {
		oid := strings.TrimSpace(meta[metaKeySenderOpenID])
		if oid == "" {
			oid = strings.TrimSpace(actorID)
		}
		oid = strings.TrimSpace(strings.TrimPrefix(oid, "dm:"))
		if oid != "" && !strings.HasPrefix(oid, "cid") {
			return "dm:" + oid
		}
	}
	if t != "" {
		return t
	}
	if meta != nil {
		if oid := strings.TrimSpace(meta[metaKeySenderOpenID]); oid != "" {
			return "dm:" + strings.TrimSpace(strings.TrimPrefix(oid, "dm:"))
		}
	}
	return strings.TrimSpace(defaultChatID)
}

func extractA2UIBizID(res map[string]any) string {
	if len(res) == 0 {
		return ""
	}
	containers := []map[string]any{res}
	for _, key := range []string{"result", "data"} {
		if sub := asJSONMap(res[key]); len(sub) > 0 {
			containers = append(containers, sub)
			for _, nestedKey := range []string{"result", "data"} {
				if nested := asJSONMap(sub[nestedKey]); len(nested) > 0 {
					containers = append(containers, nested)
				}
			}
		}
	}
	return firstMapString(containers, "bizId", metaKeyBizID, "cardBizId", "outTrackId")
}

func buildApprovalCaptionBody(card sdk.ApprovalCard) string {
	view := sdk.BuildApprovalCardView(card)
	metaLine := fmt.Sprintf("%s: %s", view.IDLabel, view.IDValue)
	if view.AgentName != "" {
		metaLine += " · 智能体: " + view.AgentName
	}
	lines := []string{
		metaLine,
		"主题: " + view.Subject,
	}
	if view.SourceURL != "" {
		lines = append(lines, "来源: "+view.SourceURL)
	}
	if view.OriginalText != "" {
		lines = append(lines, "", "原消息: "+view.OriginalText)
	}
	if view.Question != "" {
		lines = append(lines, "", "问题: "+view.Question)
	}
	if view.Summary != "" {
		if view.IsDraftReply {
			lines = append(lines, "", "建议回复:", view.Summary)
		} else {
			lines = append(lines, "", view.Summary)
		}
	}
	if view.ConfirmURL != "" {
		lines = append(lines, "", fmt.Sprintf("[Open Confirm / Edit Page](%s)", view.ConfirmURL))
	}
	return strings.Join(lines, "\n")
}

func buildApprovalButtons(card sdk.ApprovalCard) []CardButtonSpec {
	if card.Metadata != nil {
		if rawMenu := strings.TrimSpace(card.Metadata[sdk.MetaKeyMenuButtonsJSON]); rawMenu != "" {
			var custom []CardButtonSpec
			if json.Unmarshal([]byte(rawMenu), &custom) == nil && len(custom) > 0 {
				return custom
			}
		}
	}
	if strings.EqualFold(strings.TrimSpace(card.Kind), "menu") {
		return nil
	}
	view := sdk.BuildApprovalCardView(card)
	out := make([]CardButtonSpec, 0, len(view.Actions))
	for _, act := range view.Actions {
		ctx := map[string]any{
			sdk.MetaKeyApprovalID: card.ApprovalID,
			"action":              act.ID,
		}
		for k, v := range act.Metadata {
			ctx[k] = v
		}
		out = append(out, CardButtonSpec{
			Label:        act.Label,
			Action:       act.ID,
			Primary:      act.Style == sdk.ApprovalCardStylePrimary,
			CollectInput: act.ID == sdk.ApprovalActionSendDraftReply && strings.EqualFold(strings.TrimSpace(card.Kind), sdk.ApprovalKindDraftReply) && strings.TrimSpace(card.Summary) != "",
			Context:      ctx,
		})
	}
	return out
}

// Compile-time proof of the optional channel seams and capability families implemented by this adapter.
var (
	_ sdk.CapabilityChannel      = (*Channel)(nil)
	_ sdk.MessagingChannel       = (*Channel)(nil)
	_ sdk.InteractiveCardChannel = (*Channel)(nil)
	_ sdk.MediaEnrichmentChannel = (*Channel)(nil)
	_ sdk.StreamStatusChannel    = (*Channel)(nil)
	_ sdk.ThreadActivityReader   = (*Channel)(nil)
	_ sdk.MenuCardContextChannel = (*Channel)(nil)
	_ sdk.OwnerDMChannel         = (*Channel)(nil)
	_ sdk.CardRefChannel         = (*Channel)(nil)
)

// MenuCardContext implements sdk.MenuCardContextChannel with the DingTalk identifiers
// needed to update a previously delivered menu card in place.
func (c *Channel) MenuCardContext(ev sdk.Event) map[string]string {
	out := map[string]string{}
	if ev.Metadata == nil {
		return out
	}
	if biz := strings.TrimSpace(ev.Metadata["biz_id"]); biz != "" {
		out["existing_biz_id"] = biz
		out["biz_id"] = biz
	}
	if v := strings.TrimSpace(ev.Metadata["sender_open_dingtalk_id"]); v != "" {
		out["sender_open_dingtalk_id"] = v
	}
	if v := strings.TrimSpace(ev.Metadata["event_type"]); v != "" {
		out["event_type"] = v
	}
	return out
}

// OwnerDMThreadID implements sdk.OwnerDMChannel: bare openDingTalkIds become dm:<id> threads.
// Purely numeric staff userIds (not valid openDingTalkIds for send-a2ui-card) are skipped when
// another openDingTalkId is available in Gate.OwnerIDs.
func (c *Channel) OwnerDMThreadID(ownerID string) (string, bool) {
	id := strings.TrimSpace(ownerID)
	if id == "" {
		return "", false
	}
	if strings.HasPrefix(id, "dm:") || strings.HasPrefix(id, "cid") {
		return id, true
	}
	if isAllASCIIUnsignedDigits(id) {
		return "", false
	}
	return "dm:" + id, true
}

func isAllASCIIUnsignedDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// DefaultThreadID implements sdk.OwnerDMChannel.
func (c *Channel) DefaultThreadID() string { return strings.TrimSpace(c.cfg.DefaultChatID) }

// ResolveCallbackRef implements sdk.CardRefChannel: DingTalk tracks cards by biz ID.
func (c *Channel) ResolveCallbackRef(externalRef, _ string) string {
	return strings.TrimSpace(externalRef)
}

func sanitizeSurfaceID(raw string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "surface"
	}
	return out
}
