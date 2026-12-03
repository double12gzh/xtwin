package dingtalk

import (
	"context"
	"encoding/json"
	"fmt"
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
	_ sdk.ServeableChannel   = (*Channel)(nil)
	_ sdk.InteractiveChannel = (*Channel)(nil)
	_ sdk.ProgressChannel    = (*Channel)(nil)
	_ sdk.EventEnricher      = (*Channel)(nil)
)

const (
	a2uiProtocolVersion   = "v1.0"
	a2uiPublicCatalogURL  = "https://dingtalk.com/card/a2ui/catalogs/public/catalog.json"
	flowStatusProcessing  = "PROCESSING"
	flowStatusFinish      = "FINISH"
	flowStatusError       = "ERROR"
	maxActiveCards        = 20
	maxCardHistoryEntries = 256
	maxSideBySideWidth    = 17
	menuSurfaceID         = "xtwin-menu"
)

// CardButtonSpec describes one interactive button rendered inside an A2UI v1.0 card.
type CardButtonSpec struct {
	Label   string         `json:"label"`
	Action  string         `json:"action"`
	Primary bool           `json:"primary,omitempty"`
	Context map[string]any `json:"context,omitempty"`
}

type activeCardState struct {
	BizID      string
	SurfaceID  string
	ApprovalID string
	Title      string
	FlowStatus string
	UpdatedAt  time.Time
}

// CardPool maintains a concurrency-safe 20-card active LRU pool of PROCESSING A2UI cards
// plus a bounded lookup table mapping approvalID / bizId to surface metadata.
type CardPool struct {
	mu            sync.Mutex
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

// ActiveCount returns the current number of active PROCESSING cards in the pool.
func (p *CardPool) ActiveCount() int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.activeOrder)
}

func (p *CardPool) registerProcessing(state activeCardState) (evicted *activeCardState) {
	p.mu.Lock()
	defer p.mu.Unlock()

	bizID := strings.TrimSpace(state.BizID)
	if bizID == "" {
		return nil
	}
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
			delete(p.byBizID, drop)
		}
		p.historyOrder = append(p.historyOrder, bizID)
	}
	p.byBizID[bizID] = &cp
	if apr := strings.TrimSpace(state.ApprovalID); apr != "" {
		p.byApprovalRef[apr] = bizID
	}
	return evicted
}

func (p *CardPool) markFinished(bizOrApprovalID, flowStatus string) (activeCardState, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	key := strings.TrimSpace(bizOrApprovalID)
	if key == "" {
		return activeCardState{}, false
	}
	bizID := key
	if mapped, ok := p.byApprovalRef[key]; ok {
		bizID = mapped
	}
	st, ok := p.byBizID[bizID]
	if !ok {
		return activeCardState{BizID: bizID}, false
	}
	p.removeActiveLocked(bizID)
	st.FlowStatus = flowStatus
	st.UpdatedAt = time.Now().UTC()
	return *st, true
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
		if len(spec.Context) > 0 {
			evObj["context"] = spec.Context
		}
		btnComp := map[string]any{
			"id":        btnID,
			"component": "Button",
			"child":     lblID,
			"action": map[string]any{
				"event": evObj,
			},
		}
		if spec.Primary {
			btnComp["variant"] = "primary"
		}
		lblComp := map[string]any{
			"id":        lblID,
			"component": "Text",
			"text":      label,
		}
		components = append(components, btnComp, lblComp)

		if DisplayWidth(label) <= maxSideBySideWidth {
			if pendingShortBtnID == "" {
				pendingShortBtnID = btnID
			} else {
				rowIdx++
				rowID := fmt.Sprintf("%s-row%d", pfx, rowIdx)
				components = append(components, map[string]any{
					"id":        rowID,
					"component": "Row",
					"gap":       8,
					"children":  []string{pendingShortBtnID, btnID},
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

// BuildNewA2UICardMessages constructs a complete 3-message A2UI v1.0 card initialization array.
func BuildNewA2UICardMessages(surfaceID, title, markdownBody string, buttons []CardButtonSpec) []map[string]any {
	sid := sanitizeSurfaceID(nonEmpty(surfaceID, "xtwin-card"))
	children := []string{"title", "body"}
	comps := []map[string]any{
		{
			"id":        "title",
			"component": "Text",
			"text":      nonEmpty(title, "XTwin"),
		},
		{
			"id":        "body",
			"component": "Markdown",
			"content":   nonEmpty(markdownBody, "-"),
		},
	}
	if len(buttons) > 0 {
		btnComps, btnChildren := LayoutActionButtons("act", buttons)
		comps = append(comps, btnComps...)
		children = append(children, btnChildren...)
	}
	root := map[string]any{
		"id":        "root",
		"component": "Column",
		"children":  children,
	}
	allComps := append([]map[string]any{root}, comps...)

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
				"value":     map[string]any{},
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
	sid := sanitizeSurfaceID(nonEmpty(surfaceID, "xtwin-card"))
	children := []string{"title", "body"}
	comps := []map[string]any{
		{
			"id":        "title",
			"component": "Text",
			"text":      nonEmpty(title, "XTwin"),
		},
		{
			"id":        "body",
			"component": "Markdown",
			"content":   nonEmpty(markdownBody, "-"),
		},
	}
	if len(buttons) > 0 {
		btnComps, btnChildren := LayoutActionButtons("act", buttons)
		comps = append(comps, btnComps...)
		children = append(children, btnChildren...)
	}
	root := map[string]any{
		"id":        "root",
		"component": "Column",
		"children":  children,
	}
	allComps := append([]map[string]any{root}, comps...)

	return []map[string]any{
		{
			"version": a2uiProtocolVersion,
			"updateComponents": map[string]any{
				"surfaceId":  sid,
				"components": allComps,
			},
		},
	}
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
		existingBiz := ""
		if card.Metadata != nil {
			existingBiz = strings.TrimSpace(card.Metadata["existing_biz_id"])
		}
		return c.SendMenuCard(ctx, target, existingBiz, title, strings.TrimSpace(card.Summary), buttons)
	}
	md := buildApprovalMarkdown(card)
	return c.sendAndTrackA2UICard(ctx, target, surfaceID, card.ApprovalID, title, md, buttons)
}

// UpdateCallbackCard implements sdk.InteractiveChannel via `dws chat message update-a2ui-card`.
func (c *Channel) UpdateCallbackCard(ctx context.Context, callbackToken string, outcome sdk.ActionOutcome, _ string) error {
	lookup := nonEmpty(callbackToken, outcome.ApprovalID)
	if lookup == "" {
		return nil
	}
	flowStatus := flowStatusFinish
	if strings.EqualFold(outcome.Status, "error") {
		flowStatus = flowStatusError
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
	contentJSON, err := EncodeA2UIMessages(BuildDeltaA2UICardMessages(surfaceID, title, nonEmpty(outcome.Body, outcome.Status), nil))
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
	body := fmt.Sprintf("Processing request: %s", nonEmpty(summary, "running..."))
	return c.sendAndTrackA2UICard(ctx, target, surfaceID, "", title, body, nil)
}

// FinishProgress implements sdk.ProgressChannel via `dws chat message update-a2ui-card` with FINISH or ERROR.
func (c *Channel) FinishProgress(ctx context.Context, _ sdk.Event, cardRef, agentName string, res sdk.DispatchResult, dispatchErr error) error {
	bizID := strings.TrimSpace(cardRef)
	if bizID == "" {
		return nil
	}
	flowStatus := flowStatusFinish
	title := fmt.Sprintf("Completed | %s", nonEmpty(agentName, res.AgentName))
	body := strings.TrimSpace(res.Output)
	if dispatchErr != nil {
		flowStatus = flowStatusError
		title = fmt.Sprintf("Failed | %s", nonEmpty(agentName, "agent"))
		if body == "" {
			body = logger.RedactSecrets(dispatchErr.Error())
		}
	}
	if body == "" {
		body = "Done."
	}

	state, found := c.ensureCardPool().markFinished(bizID, flowStatus)
	surfaceID := state.SurfaceID
	if !found || surfaceID == "" {
		surfaceID = "xtwin-prog-" + sanitizeSurfaceID(bizID)
	}
	contentJSON, err := EncodeA2UIMessages(BuildDeltaA2UICardMessages(surfaceID, title, body, nil))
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
	if biz := strings.TrimSpace(existingBizID); biz != "" {
		surfaceID := c.ensureCardPool().lookupSurfaceID(biz, menuSurfaceID)
		contentJSON, err := EncodeA2UIMessages(BuildDeltaA2UICardMessages(surfaceID, title, markdownBody, buttons))
		if err != nil {
			return "", err
		}
		args, err := BuildUpdateA2UICardArgs(c.cfg, biz, contentJSON, flowStatusProcessing)
		if err != nil {
			return "", err
		}
		if _, err := c.runJSON(ctx, args); err != nil {
			return "", err
		}
		c.trackNewProcessingCard(ctx, activeCardState{
			BizID:     biz,
			SurfaceID: surfaceID,
			Title:     title,
			UpdatedAt: c.now(),
		})
		return biz, nil
	}
	return c.sendAndTrackA2UICard(ctx, threadID, menuSurfaceID, "", title, markdownBody, buttons)
}

func (c *Channel) sendAndTrackA2UICard(ctx context.Context, threadID, surfaceID, approvalID, title, markdownBody string, buttons []CardButtonSpec) (string, error) {
	contentJSON, err := EncodeA2UIMessages(BuildNewA2UICardMessages(surfaceID, title, markdownBody, buttons))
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
		c.trackNewProcessingCard(ctx, activeCardState{
			BizID:      bizID,
			SurfaceID:  sanitizeSurfaceID(surfaceID),
			ApprovalID: strings.TrimSpace(approvalID),
			Title:      title,
			UpdatedAt:  c.now(),
		})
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
	defer c.sentMu.Unlock()
	if c.cardPool == nil {
		c.cardPool = NewCardPool(maxActiveCards)
	}
	return c.cardPool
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
	for _, key := range []string{"bizId", metaKeyBizID, "cardBizId", "outTrackId"} {
		if id := anyToString(res[key]); id != "" {
			return id
		}
	}
	if data := asJSONMap(res["data"]); len(data) > 0 {
		for _, key := range []string{"bizId", metaKeyBizID, "cardBizId", "outTrackId"} {
			if id := anyToString(data[key]); id != "" {
				return id
			}
		}
	}
	return ""
}

func buildApprovalMarkdown(card sdk.ApprovalCard) string {
	lines := []string{
		fmt.Sprintf("**ID**: `%s`", card.ApprovalID),
		fmt.Sprintf("**Subject**: %s", card.Subject),
	}
	if card.AgentName != "" {
		lines = append(lines, fmt.Sprintf("**Agent**: `%s`", card.AgentName))
	}
	question := strings.TrimSpace(card.Question)
	if question == "" && card.Metadata != nil {
		question = strings.TrimSpace(card.Metadata["question"])
	}
	if question != "" {
		lines = append(lines, "", "**Question**: "+question)
	}
	if strings.TrimSpace(card.Summary) != "" {
		lines = append(lines, "", strings.TrimSpace(card.Summary))
	}
	if card.Metadata != nil {
		if confirmURL := strings.TrimSpace(card.Metadata["confirm_url"]); confirmURL != "" {
			lines = append(lines, "", fmt.Sprintf("[Open Confirm / Edit Page](%s)", confirmURL))
		}
	}
	return strings.Join(lines, "\n")
}

func cleanCardOptions(raw []string) []string {
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if t := strings.TrimSpace(item); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func buildApprovalButtons(card sdk.ApprovalCard) []CardButtonSpec {
	if card.Metadata != nil {
		if rawMenu := strings.TrimSpace(card.Metadata["menu_buttons_json"]); rawMenu != "" {
			var custom []CardButtonSpec
			if json.Unmarshal([]byte(rawMenu), &custom) == nil && len(custom) > 0 {
				return custom
			}
		}
	}
	if strings.EqualFold(strings.TrimSpace(card.Kind), "menu") {
		return nil
	}
	if opts := cleanCardOptions(card.Options); len(opts) > 0 {
		out := make([]CardButtonSpec, 0, len(opts)+1)
		for i, opt := range opts {
			out = append(out, CardButtonSpec{
				Label:   opt,
				Action:  "approve",
				Primary: i == 0,
				Context: map[string]any{
					"approval_id":     card.ApprovalID,
					"action":          "approve",
					"selected_option": opt,
				},
			})
		}
		out = append(out, CardButtonSpec{
			Label:   "Reject",
			Action:  "reject",
			Context: map[string]any{"approval_id": card.ApprovalID, "action": "reject"},
		})
		return out
	}
	if strings.EqualFold(strings.TrimSpace(card.Kind), sdk.ApprovalKindDraftReply) {
		out := make([]CardButtonSpec, 0, 3)
		if strings.TrimSpace(card.Summary) != "" {
			out = append(out, CardButtonSpec{
				Label:   "Send Reply",
				Action:  "send_draft_reply",
				Primary: true,
				Context: map[string]any{"approval_id": card.ApprovalID, "action": "send_draft_reply"},
			})
		}
		out = append(out,
			CardButtonSpec{
				Label:   "Convert to Task",
				Action:  "convert_draft_to_task",
				Context: map[string]any{"approval_id": card.ApprovalID, "action": "convert_draft_to_task"},
			},
			CardButtonSpec{
				Label:   "Ignore",
				Action:  "ignore_draft",
				Context: map[string]any{"approval_id": card.ApprovalID, "action": "ignore_draft"},
			},
		)
		return out
	}
	return []CardButtonSpec{
		{
			Label:   "Approve",
			Action:  "approve",
			Primary: true,
			Context: map[string]any{"approval_id": card.ApprovalID, "action": "approve"},
		},
		{
			Label:   "Defer",
			Action:  "defer",
			Context: map[string]any{"approval_id": card.ApprovalID, "action": "defer"},
		},
		{
			Label:   "Reject",
			Action:  "reject",
			Context: map[string]any{"approval_id": card.ApprovalID, "action": "reject"},
		},
	}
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
