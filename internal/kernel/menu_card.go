package kernel

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// MenuPageSize is the number of approvals/tasks shown per `/menu` page.
	MenuPageSize = 5
	// MenuIntentTTL bounds how long an opaque `mnu_<random12>` handle remains valid.
	MenuIntentTTL = 15 * time.Minute
	// MenuSnapshotTTL bounds how long a `/menu` store projection snapshot is reused before refresh.
	MenuSnapshotTTL = 3 * time.Second
	// MaxMenuIntents caps the in-memory menu intent handle table.
	MaxMenuIntents = 512

	menuHealthProbeTimeout = 1500 * time.Millisecond

	// MenuIntentPage navigates to a 1-based `/menu` page.
	MenuIntentPage = "page"
	// MenuIntentGate switches workspace GateMode.
	MenuIntentGate = "gate"
	// MenuIntentRadar switches workspace RadarMode.
	MenuIntentRadar = "radar"
	// MenuIntentApprove approves a specific pending approval ID stored server-side.
	MenuIntentApprove = "approve"
)

// MenuIntent captures a server-side action bound to an opaque `mnu_<random12>` token.
type MenuIntent struct {
	Kind      string    `json:"kind"`
	Page      int       `json:"page,omitempty"`
	Value     string    `json:"value,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
}

// MenuButton describes one interactive button on a `/menu` card carrying ONLY an opaque IntentID.
type MenuButton struct {
	Label    string `json:"label"`
	IntentID string `json:"intent_id"`
	Primary  bool   `json:"primary,omitempty"`
}

// MenuCardView holds the structured UI projection for `/menu`.
type MenuCardView struct {
	Revision   uint64       `json:"revision,omitempty"`
	Page       int          `json:"page"`
	TotalPages int          `json:"total_pages"`
	Title      string       `json:"title"`
	Markdown   string       `json:"markdown"`
	Buttons    []MenuButton `json:"buttons,omitempty"`
}

// ButtonsPayloadJSON serializes MenuCardView buttons into the generic CardButtonSpec JSON array
// consumed by interactive A2UI channels, carrying ONLY `menu_intent_id` in event context.
func (v *MenuCardView) ButtonsPayloadJSON() string {
	if v == nil || len(v.Buttons) == 0 {
		return ""
	}
	type wireSpec struct {
		Label   string            `json:"label"`
		Action  string            `json:"action"`
		Primary bool              `json:"primary,omitempty"`
		Context map[string]string `json:"context"`
	}
	out := make([]wireSpec, 0, len(v.Buttons))
	for _, b := range v.Buttons {
		out = append(out, wireSpec{
			Label:   b.Label,
			Action:  "menu_select",
			Primary: b.Primary,
			Context: map[string]string{"menu_intent_id": b.IntentID},
		})
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return ""
	}
	return string(raw)
}

type menuProjectionSnapshot struct {
	revision  uint64
	expiresAt time.Time
	gate      store.GateState
	approvals []store.Approval
	tasks     []store.Task
}

// MenuIntentRegistry stores bounded, short-lived opaque `mnu_<random12>` handles in memory
// alongside a short-TTL (`3s`) store projection snapshot guarded by a monotonic revision counter.
type MenuIntentRegistry struct {
	mu          sync.Mutex
	maxSize     int
	ttl         time.Duration
	snapshotTTL time.Duration
	nowFn       func() time.Time
	order       []string
	items       map[string]MenuIntent
	revision    uint64
	snapshot    *menuProjectionSnapshot
}

// NewMenuIntentRegistry constructs a concurrency-safe MenuIntentRegistry (TTL 15m, max 512 entries, 3s snapshot cache).
func NewMenuIntentRegistry() *MenuIntentRegistry {
	return &MenuIntentRegistry{
		maxSize:     MaxMenuIntents,
		ttl:         MenuIntentTTL,
		snapshotTTL: MenuSnapshotTTL,
		nowFn:       func() time.Time { return time.Now().UTC() },
		order:       make([]string, 0, 64),
		items:       make(map[string]MenuIntent, 64),
	}
}

// Revision returns the current monotonic state revision of the registry.
func (r *MenuIntentRegistry) Revision() uint64 {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.revision
}

// InvalidateSnapshot increments the monotonic revision counter and clears any cached `/menu` snapshot.
func (r *MenuIntentRegistry) InvalidateSnapshot() uint64 {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.revision++
	r.snapshot = nil
	return r.revision
}

func (r *MenuIntentRegistry) loadSnapshot() (menuProjectionSnapshot, uint64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	if r.snapshot == nil || r.snapshot.revision != r.revision || !now.Before(r.snapshot.expiresAt) {
		r.snapshot = nil
		return menuProjectionSnapshot{}, r.revision, false
	}
	cp := menuProjectionSnapshot{
		revision:  r.snapshot.revision,
		expiresAt: r.snapshot.expiresAt,
		gate:      r.snapshot.gate,
		approvals: append([]store.Approval(nil), r.snapshot.approvals...),
		tasks:     append([]store.Task(nil), r.snapshot.tasks...),
	}
	return cp, r.revision, true
}

func (r *MenuIntentRegistry) storeSnapshot(expectedRev uint64, gate store.GateState, approvals []store.Approval, tasks []store.Task) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.revision != expectedRev {
		return
	}
	ttl := r.snapshotTTL
	if ttl <= 0 {
		ttl = MenuSnapshotTTL
	}
	r.snapshot = &menuProjectionSnapshot{
		revision:  expectedRev,
		expiresAt: r.now().Add(ttl),
		gate:      gate,
		approvals: append([]store.Approval(nil), approvals...),
		tasks:     append([]store.Task(nil), tasks...),
	}
}

// Len returns the number of active (non-expired) intents currently stored.
func (r *MenuIntentRegistry) Len() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneExpiredLocked(r.now())
	return len(r.items)
}

// Register mints a fresh `mnu_<random12>` handle bound to intent, evicting expired/oldest entries as needed.
func (r *MenuIntentRegistry) Register(intent MenuIntent) string {
	if r == nil {
		return ""
	}
	now := r.now()
	intent.ExpiresAt = now.Add(r.ttl)

	r.mu.Lock()
	defer r.mu.Unlock()

	r.pruneExpiredLocked(now)
	for len(r.order) >= r.maxSize {
		oldest := r.order[0]
		r.order = r.order[1:]
		delete(r.items, oldest)
	}

	tok := generateOpaqueMenuToken()
	for _, exists := r.items[tok]; exists; _, exists = r.items[tok] {
		tok = generateOpaqueMenuToken()
	}
	r.items[tok] = intent
	r.order = append(r.order, tok)
	return tok
}

// Resolve looks up token and returns its server-side MenuIntent if present and unexpired.
func (r *MenuIntentRegistry) Resolve(token string) (MenuIntent, bool) {
	if r == nil {
		return MenuIntent{}, false
	}
	key := strings.TrimSpace(token)
	if !strings.HasPrefix(key, "mnu_") {
		return MenuIntent{}, false
	}
	now := r.now()

	r.mu.Lock()
	defer r.mu.Unlock()

	r.pruneExpiredLocked(now)
	it, ok := r.items[key]
	if !ok || !now.Before(it.ExpiresAt) {
		return MenuIntent{}, false
	}
	return it, true
}

func (r *MenuIntentRegistry) now() time.Time {
	if r.nowFn != nil {
		return r.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (r *MenuIntentRegistry) pruneExpiredLocked(now time.Time) {
	kept := r.order[:0]
	for _, k := range r.order {
		it, exists := r.items[k]
		if !exists {
			continue
		}
		if !now.Before(it.ExpiresAt) {
			delete(r.items, k)
			continue
		}
		kept = append(kept, k)
	}
	r.order = kept
}

func generateOpaqueMenuToken() string {
	var buf [6]byte
	if _, err := rand.Read(buf[:]); err != nil {
		ns := time.Now().UTC().UnixNano()
		return fmt.Sprintf("mnu_%012x", uint64(ns)&0xffffffffffff)
	}
	return "mnu_" + hex.EncodeToString(buf[:])
}

type menuListItem struct {
	kind       string // approval | task
	approvalID string
	line       string
}

func (e *Engine) handleMenu(ctx context.Context, ev sdk.Event, route RouteResult, start time.Time) (HandleResult, error) {
	if e.store == nil {
		return HandleResult{}, errcode.ErrConfigInvalid.WithMsg("workspace store is required for /menu")
	}

	arg := strings.TrimSpace(route.Arg)
	if ev.Metadata != nil {
		if metaTok := nonEmpty(ev.Metadata["menu_intent_id"], ev.Metadata["intent_id"]); metaTok != "" {
			arg = metaTok
		}
	}

	page := 1
	statusBanner := ""
	if strings.HasPrefix(arg, "mnu_") {
		intent, ok := e.ensureMenuRegistry().Resolve(arg)
		if !ok {
			return HandleResult{}, errcode.ErrParamInvalid.WithMsg("menu action expired or invalid; run /menu to refresh")
		}
		if intent.Page > 0 {
			page = intent.Page
		}
		var execErr error
		statusBanner, execErr = e.executeMenuIntent(ctx, ev, intent, start)
		if execErr != nil {
			return HandleResult{}, execErr
		}
	} else if arg != "" {
		parsedPage, convErr := strconv.Atoi(arg)
		if convErr != nil || parsedPage < 1 {
			return HandleResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid /menu page %q (expected positive integer)", arg))
		}
		page = parsedPage
	}

	gate, view, reply, err := e.buildMenuProjection(ctx, ev.Channel, page, statusBanner)
	if err != nil {
		return HandleResult{}, err
	}
	return HandleResult{
		RequestID:  ev.RequestID,
		Status:     RouteModeControl,
		Route:      route,
		Reply:      reply,
		GateState:  &gate,
		MenuCard:   view,
		DurationMS: time.Since(start).Milliseconds(),
	}, nil
}

func (e *Engine) executeMenuIntent(ctx context.Context, ev sdk.Event, intent MenuIntent, start time.Time) (string, error) {
	switch intent.Kind {
	case MenuIntentPage:
		return "", nil
	case MenuIntentGate:
		gs, err := e.store.SetGateMode(ctx, intent.Value, ev.ActorID)
		if err != nil {
			return "", err
		}
		e.InvalidateMenuCache()
		msg := fmt.Sprintf("Gate updated to %s.", gs.Mode)
		e.recordAudit(ctx, ev.ActorID, "menu.set_gate", gs.Mode, "ok", msg, time.Since(start).Milliseconds())
		return msg, nil
	case MenuIntentRadar:
		gs, err := e.store.SetRadarMode(ctx, intent.Value, ev.ActorID)
		if err != nil {
			return "", err
		}
		e.InvalidateMenuCache()
		msg := fmt.Sprintf("Radar updated to %s.", gs.RadarMode)
		e.recordAudit(ctx, ev.ActorID, "menu.set_radar", gs.RadarMode, "ok", msg, time.Since(start).Milliseconds())
		return msg, nil
	case MenuIntentApprove:
		apr, err := e.store.GetApproval(ctx, intent.Value)
		if err != nil {
			return "", err
		}
		actName := "approve"
		if apr.Kind == store.ApprovalKindDraftReply {
			var payload ApprovalPayload
			_ = json.Unmarshal([]byte(apr.PayloadJSON), &payload)
			if strings.TrimSpace(payload.DraftReply) != "" {
				actName = actionSendDraftReply
			} else {
				actName = actionConvertDraftToTask
			}
		}
		outcome, err := e.HandleAction(ctx, sdk.ActionEvent{
			ApprovalID: intent.Value,
			Action:     actName,
			ActorID:    ev.ActorID,
			Channel:    ev.Channel,
			ThreadID:   ev.ThreadID,
		})
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Approval %s: %s.", intent.Value, outcome.Status), nil
	default:
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported menu intent %q", intent.Kind))
	}
}

func (e *Engine) loadOrFetchMenuSnapshot(ctx context.Context) (store.GateState, []store.Approval, []store.Task, uint64, error) {
	reg := e.ensureMenuRegistry()
	if snap, rev, ok := reg.loadSnapshot(); ok {
		return snap.gate, snap.approvals, snap.tasks, rev, nil
	}
	_, startRev, _ := reg.loadSnapshot()
	gate, err := e.store.GetGateState(ctx)
	if err != nil {
		return store.GateState{}, nil, nil, 0, err
	}
	approvals, err := e.store.ListApprovals(ctx, store.ApprovalPending, 100)
	if err != nil {
		return store.GateState{}, nil, nil, 0, err
	}
	tasks, err := e.store.ListTasks(ctx, 100)
	if err != nil {
		return store.GateState{}, nil, nil, 0, err
	}
	reg.storeSnapshot(startRev, gate, approvals, tasks)
	return gate, approvals, tasks, reg.Revision(), nil
}

func (e *Engine) resolveOriginatingMenuChannel(ctx context.Context, channelName string) sdk.Channel {
	target := strings.TrimSpace(channelName)
	if ctxCh := sourceChannelFromContext(ctx); ctxCh != nil {
		if target == "" || strings.EqualFold(ctxCh.Name(), target) {
			return ctxCh
		}
	}
	if target == "" {
		return nil
	}
	cp, ok := e.plugins.(ChannelProvider)
	if !ok || cp == nil {
		return nil
	}
	for _, ch := range cp.Channels() {
		if ch != nil && strings.EqualFold(ch.Name(), target) {
			return ch
		}
	}
	return nil
}

func (e *Engine) probeMenuChannelNotice(ctx context.Context, channelName string) string {
	ch := e.resolveOriginatingMenuChannel(ctx, channelName)
	if ch == nil {
		return ""
	}
	hCtx, cancel := context.WithTimeout(ctx, menuHealthProbeTimeout)
	defer cancel()
	rep := ch.Health(hCtx)
	if rep.State != sdk.HealthWarning && rep.State != sdk.HealthDanger {
		return ""
	}
	detail := strings.TrimSpace(logger.RedactSecrets(rep.Detail))
	if detail == "" {
		detail = string(rep.State)
	}
	return "> ⚠️ **Channel Notice**: " + detail
}

func (e *Engine) buildMenuProjection(ctx context.Context, channelName string, requestedPage int, banner string) (store.GateState, *MenuCardView, string, error) {
	gate, approvals, tasks, revision, err := e.loadOrFetchMenuSnapshot(ctx)
	if err != nil {
		return store.GateState{}, nil, "", err
	}
	channelNotice := e.probeMenuChannelNotice(ctx, channelName)

	items := make([]menuListItem, 0, len(approvals)+len(tasks))
	for _, apr := range approvals {
		items = append(items, menuListItem{
			kind:       "approval",
			approvalID: apr.ID,
			line:       fmt.Sprintf("- [Approval `%s`] %s (%s)", apr.ID, truncateRunes(apr.Subject, 60), apr.TargetAgent),
		})
	}
	for _, t := range tasks {
		st := strings.ToLower(strings.TrimSpace(t.Status))
		if st == "done" || st == "merged" || st == "closed" || st == "cancelled" || st == "rejected" {
			continue
		}
		items = append(items, menuListItem{
			kind: "task",
			line: fmt.Sprintf("- [Task `%s` | %s] %s (%s)", t.ID, t.Status, truncateRunes(t.Title, 60), t.AgentName),
		})
	}

	totalPages := (len(items) + MenuPageSize - 1) / MenuPageSize
	if totalPages < 1 {
		totalPages = 1
	}
	page := requestedPage
	if page < 1 {
		page = 1
	}
	if page > totalPages {
		page = totalPages
	}

	startIdx := (page - 1) * MenuPageSize
	endIdx := startIdx + MenuPageSize
	if startIdx > len(items) {
		startIdx = len(items)
	}
	if endIdx > len(items) {
		endIdx = len(items)
	}
	pageSlice := items[startIdx:endIdx]

	activeExec := nonEmpty(gate.ExecutorType, e.cfg.Executor.Type)
	radar := nonEmpty(gate.RadarMode, store.RadarModeDMDraft)

	var mdLines []string
	if channelNotice != "" {
		mdLines = append(mdLines, channelNotice, "")
	}
	if strings.TrimSpace(banner) != "" {
		mdLines = append(mdLines, "**Update**: "+strings.TrimSpace(banner), "")
	}
	mdLines = append(mdLines,
		fmt.Sprintf("**Gate**: `%s` | **Paused**: `%v` | **Radar**: `%s` | **Executor**: `%s`", gate.Mode, gate.Paused, radar, activeExec),
		fmt.Sprintf("**Pending Approvals**: %d | **Page**: %d/%d", len(approvals), page, totalPages),
	)
	if len(pageSlice) == 0 {
		mdLines = append(mdLines, "", "_No pending approvals or active tasks._")
	} else {
		mdLines = append(mdLines, "")
		for _, item := range pageSlice {
			mdLines = append(mdLines, item.line)
		}
	}
	if totalPages > 1 {
		mdLines = append(mdLines, "", fmt.Sprintf("Tip: `/menu %d` for another page.", nextMenuPageHint(page, totalPages)))
	}

	reg := e.ensureMenuRegistry()
	buttons := make([]MenuButton, 0, 8)

	// Gate toggle button
	nextGate := config.GateAllManual
	if gate.Mode == config.GateAllManual {
		nextGate = config.GateAuto
	}
	buttons = append(buttons, MenuButton{
		Label:    "Gate: " + nextGate,
		IntentID: reg.Register(MenuIntent{Kind: MenuIntentGate, Page: page, Value: nextGate}),
	})

	// Radar toggle button
	nextRadar := store.RadarModeOff
	if radar == store.RadarModeOff {
		nextRadar = store.RadarModeDMDraft
	}
	buttons = append(buttons, MenuButton{
		Label:    "Radar: " + nextRadar,
		IntentID: reg.Register(MenuIntent{Kind: MenuIntentRadar, Page: page, Value: nextRadar}),
	})

	// Per-approval quick-approve buttons on current page
	for _, item := range pageSlice {
		if item.kind != "approval" || item.approvalID == "" {
			continue
		}
		buttons = append(buttons, MenuButton{
			Label:    "Approve " + item.approvalID,
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentApprove, Page: page, Value: item.approvalID}),
			Primary:  true,
		})
	}

	// Pagination buttons
	if page > 1 {
		buttons = append(buttons, MenuButton{
			Label:    fmt.Sprintf("Prev (%d/%d)", page-1, totalPages),
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentPage, Page: page - 1}),
		})
	}
	if page < totalPages {
		buttons = append(buttons, MenuButton{
			Label:    fmt.Sprintf("Next (%d/%d)", page+1, totalPages),
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentPage, Page: page + 1}),
		})
	}

	title := fmt.Sprintf("%s Control Menu (%d/%d)", nonEmpty(e.cfg.Identity.DisplayName, "XTwin"), page, totalPages)
	md := strings.Join(mdLines, "\n")
	view := &MenuCardView{
		Revision:   revision,
		Page:       page,
		TotalPages: totalPages,
		Title:      title,
		Markdown:   md,
		Buttons:    buttons,
	}
	reply := fmt.Sprintf("%s Control Menu (Page %d/%d)\n%s", e.cfg.Identity.ReplyPrefix, page, totalPages, md)
	return gate, view, reply, nil
}

func nextMenuPageHint(page, total int) int {
	if page < total {
		return page + 1
	}
	return 1
}

// MenuRevision returns the Engine's current monotonic `/menu` projection revision.
func (e *Engine) MenuRevision() uint64 {
	if e == nil {
		return 0
	}
	return e.ensureMenuRegistry().Revision()
}

// InvalidateMenuCache increments Engine's `/menu` revision and drops any cached snapshot immediately.
func (e *Engine) InvalidateMenuCache() uint64 {
	if e == nil {
		return 0
	}
	return e.ensureMenuRegistry().InvalidateSnapshot()
}

func (e *Engine) ensureMenuRegistry() *MenuIntentRegistry {
	e.actions.mu.Lock()
	defer e.actions.mu.Unlock()
	if e.actions.menu == nil {
		e.actions.menu = NewMenuIntentRegistry()
	}
	return e.actions.menu
}
