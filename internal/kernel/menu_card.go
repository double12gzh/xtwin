package kernel

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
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
	// DefaultMenuHealthRefreshInterval controls background SWR health snapshot refresh cadence.
	DefaultMenuHealthRefreshInterval = 30 * time.Second

	menuHealthCacheTTL     = 30 * time.Second
	menuHealthProbeTimeout = 1500 * time.Millisecond
	agentModesFilename     = "agent_modes.json"

	// MenuIntentPage navigates to a 1-based `/menu` page.
	MenuIntentPage = "page"
	// MenuIntentGate switches workspace GateMode.
	MenuIntentGate = "gate"
	// MenuIntentRadar switches workspace RadarMode.
	MenuIntentRadar = "radar"
	// MenuIntentApprove approves a specific pending approval ID stored server-side.
	MenuIntentApprove = "approve"
	// MenuIntentPreview renders a step-1 preview screen before a mutating confirmation.
	MenuIntentPreview = "preview"
	// MenuIntentConfirm executes a step-2 confirmed mutating menu action.
	MenuIntentConfirm = "confirm"
	// MenuIntentSchedules opens the scheduled-actions view/cancel subpage.
	MenuIntentSchedules = "schedules"
	// MenuIntentControls opens the 3-state Gate/Radar and per-agent observe/active controls subpage.
	MenuIntentControls = "controls"
	// MenuIntentHelp opens the interactive help & command reference view.
	MenuIntentHelp = "help"

	menuTargetApproval        = "approval"
	menuTargetApprovalApprove = "approval_approve"
	menuTargetApprovalReject  = "approval_reject"
	menuTargetScheduleCancel  = "schedule_cancel"
	menuTargetGate            = "gate"
	menuTargetRadar           = "radar"
	menuTargetAgentMode       = "agent_mode"

	menuAgentModeActive  = "active"
	menuAgentModeObserve = config.AdmissionModeObserve
)

// StreamStatusChannel is an optional Channel extension reporting live stream connectivity
// purely from in-memory atomic state without spawning a child subprocess.
type StreamStatusChannel interface {
	IsStreamConnected() bool
}

// MenuIntent captures a server-side action bound to an opaque `mnu_<random12>` token.
type MenuIntent struct {
	Kind       string    `json:"kind"`
	TargetKind string    `json:"target_kind,omitempty"`
	Page       int       `json:"page,omitempty"`
	Value      string    `json:"value,omitempty"`
	SubValue   string    `json:"sub_value,omitempty"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// MenuInputField describes an optional inline text input field rendered on a `/menu` card.
type MenuInputField struct {
	Label        string `json:"label"`
	DefaultValue string `json:"default_value,omitempty"`
	LongText     bool   `json:"long_text,omitempty"`
}

// MenuButton describes one interactive button on a `/menu` card carrying ONLY an opaque IntentID.
type MenuButton struct {
	Label          string `json:"label"`
	IntentID       string `json:"intent_id"`
	Primary        bool   `json:"primary,omitempty"`
	CollectInput   bool   `json:"collect_input,omitempty"`
	Badge          string `json:"badge,omitempty"`
	BadgeTheme     string `json:"badge_theme,omitempty"`
	PrefixTag      string `json:"prefix_tag,omitempty"`
	PrefixTagTheme string `json:"prefix_tag_theme,omitempty"`
	Footer         bool   `json:"footer,omitempty"`
}

// MenuCardView holds the structured UI projection for `/menu`.
type MenuCardView struct {
	Revision   uint64          `json:"revision,omitempty"`
	Page       int             `json:"page"`
	TotalPages int             `json:"total_pages"`
	Title      string          `json:"title"`
	Markdown   string          `json:"markdown"`
	InputField *MenuInputField `json:"input_field,omitempty"`
	Buttons    []MenuButton    `json:"buttons,omitempty"`
}

// ButtonsPayloadJSON serializes MenuCardView buttons into the generic CardButtonSpec JSON array
// consumed by interactive A2UI channels, carrying ONLY `menu_intent_id` in event context.
func (v *MenuCardView) ButtonsPayloadJSON() string {
	if v == nil || len(v.Buttons) == 0 {
		return ""
	}
	type wireSpec struct {
		Label          string            `json:"label"`
		Action         string            `json:"action"`
		Primary        bool              `json:"primary,omitempty"`
		CollectInput   bool              `json:"collect_input,omitempty"`
		Badge          string            `json:"badge,omitempty"`
		BadgeTheme     string            `json:"badge_theme,omitempty"`
		PrefixTag      string            `json:"prefix_tag,omitempty"`
		PrefixTagTheme string            `json:"prefix_tag_theme,omitempty"`
		Footer         bool              `json:"footer,omitempty"`
		Context        map[string]string `json:"context"`
	}
	out := make([]wireSpec, 0, len(v.Buttons))
	for _, b := range v.Buttons {
		out = append(out, wireSpec{
			Label:          b.Label,
			Action:         "menu_select",
			Primary:        b.Primary,
			CollectInput:   b.CollectInput,
			Badge:          b.Badge,
			BadgeTheme:     b.BadgeTheme,
			PrefixTag:      b.PrefixTag,
			PrefixTagTheme: b.PrefixTagTheme,
			Footer:         b.Footer,
			Context:        map[string]string{"menu_intent_id": b.IntentID},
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

type menuHealthSnapshot struct {
	report    sdk.HealthReport
	updatedAt time.Time
	hasValue  bool
}

type agentModesDisk struct {
	Version int               `json:"version"`
	Modes   map[string]string `json:"modes"`
}

// MenuIntentRegistry stores bounded, short-lived opaque `mnu_<random12>` handles in memory
// alongside a short-TTL (`3s`) store projection snapshot, SWR channel health snapshots, and
// RWMutex-guarded per-agent admission mode overrides.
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

	healthMu         sync.RWMutex
	healthTTL        time.Duration
	healthByChannel  map[string]menuHealthSnapshot
	healthRefreshing map[string]bool

	agentModeMu        sync.RWMutex
	agentModePersistMu sync.Mutex
	agentModesPath     string
	agentModes         map[string]string
}

// NewMenuIntentRegistry constructs a concurrency-safe MenuIntentRegistry (TTL 15m, max 512 entries, 3s snapshot cache).
func NewMenuIntentRegistry() *MenuIntentRegistry {
	return &MenuIntentRegistry{
		maxSize:          MaxMenuIntents,
		ttl:              MenuIntentTTL,
		snapshotTTL:      MenuSnapshotTTL,
		healthTTL:        menuHealthCacheTTL,
		nowFn:            func() time.Time { return time.Now().UTC() },
		order:            make([]string, 0, 64),
		items:            make(map[string]MenuIntent, 64),
		healthByChannel:  make(map[string]menuHealthSnapshot),
		healthRefreshing: make(map[string]bool),
		agentModes:       make(map[string]string),
	}
}

func (r *MenuIntentRegistry) setAgentModesDir(dataDir string) {
	if r == nil {
		return
	}
	clean := strings.TrimSpace(dataDir)
	if clean == "" {
		return
	}
	target := filepath.Join(filepath.Clean(clean), agentModesFilename)

	r.agentModeMu.Lock()
	if r.agentModesPath == target {
		r.agentModeMu.Unlock()
		return
	}
	r.agentModesPath = target
	r.agentModeMu.Unlock()

	r.loadAgentModesFromDisk(target)
}

func (r *MenuIntentRegistry) loadAgentModesFromDisk(target string) {
	dir := filepath.Dir(target)
	if di, err := os.Lstat(dir); err == nil && di.Mode()&os.ModeSymlink != 0 {
		return
	}
	lstatInfo, err := os.Lstat(target)
	if err != nil || lstatInfo.Mode()&os.ModeSymlink != 0 || !lstatInfo.Mode().IsRegular() {
		return
	}
	f, err := os.Open(target) // #nosec G304 -- workspace-confined DataDir agent_modes.json verified via Lstat
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	fstatInfo, err := f.Stat()
	if err != nil || !fstatInfo.Mode().IsRegular() || !os.SameFile(lstatInfo, fstatInfo) {
		return
	}
	raw, err := io.ReadAll(io.LimitReader(f, 512*1024))
	if err != nil || len(raw) == 0 {
		return
	}
	var disk agentModesDisk
	if err := json.Unmarshal(raw, &disk); err != nil || len(disk.Modes) == 0 {
		return
	}
	r.agentModeMu.Lock()
	if r.agentModes == nil {
		r.agentModes = make(map[string]string, len(disk.Modes))
	}
	for k, v := range disk.Modes {
		normKey := strings.ToLower(strings.TrimSpace(k))
		if normKey == "" {
			continue
		}
		if normMode, ok := normalizeAgentAdmissionModeInput(v); ok {
			r.agentModes[normKey] = normMode
		}
	}
	r.agentModeMu.Unlock()
}

func (r *MenuIntentRegistry) saveAgentModesToDisk(target string, snapshot map[string]string) {
	if target == "" {
		return
	}
	r.agentModePersistMu.Lock()
	defer r.agentModePersistMu.Unlock()

	dir := filepath.Dir(target)
	if di, err := os.Lstat(dir); err == nil && di.Mode()&os.ModeSymlink != 0 {
		return
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return
	}
	if fi, err := os.Lstat(target); err == nil && (fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular()) {
		return
	}
	raw, err := json.MarshalIndent(agentModesDisk{Version: 1, Modes: snapshot}, "", "  ")
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".agent_modes.*.tmp")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	if err := os.Rename(tmpPath, target); err != nil {
		_ = os.Remove(tmpPath)
	}
}

func normalizeAgentAdmissionModeInput(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case menuAgentModeObserve:
		return config.AdmissionModeObserve, true
	case config.AdmissionModeAuto, menuAgentModeActive:
		return config.AdmissionModeAuto, true
	default:
		return "", false
	}
}

// AgentAdmissionMode returns any runtime override (`observe` or `auto`) for agentName, or "".
func (r *MenuIntentRegistry) AgentAdmissionMode(agentName string) string {
	if r == nil {
		return ""
	}
	key := strings.ToLower(strings.TrimSpace(agentName))
	if key == "" {
		return ""
	}
	r.agentModeMu.RLock()
	defer r.agentModeMu.RUnlock()
	return r.agentModes[key]
}

// SetAgentAdmissionMode updates the runtime admission mode override for agentName (`observe` or `active`/`auto`).
func (r *MenuIntentRegistry) SetAgentAdmissionMode(agentName, mode string) (string, error) {
	if r == nil {
		return "", errcode.ErrInternal.WithMsg("menu registry is nil")
	}
	key := strings.ToLower(strings.TrimSpace(agentName))
	if key == "" {
		return "", errcode.ErrParamMissing.WithMsg("agent name is required")
	}
	normMode, ok := normalizeAgentAdmissionModeInput(mode)
	if !ok {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported agent admission mode %q (expected observe or active)", mode))
	}

	r.agentModeMu.Lock()
	if r.agentModes == nil {
		r.agentModes = make(map[string]string)
	}
	r.agentModes[key] = normMode
	target := r.agentModesPath
	var snap map[string]string
	if target != "" {
		snap = make(map[string]string, len(r.agentModes))
		for k, v := range r.agentModes {
			snap[k] = v
		}
	}
	r.agentModeMu.Unlock()

	if target != "" {
		r.saveAgentModesToDisk(target, snap)
	}
	return normMode, nil
}

func (r *MenuIntentRegistry) healthSnapshot(channelKey string) (snap menuHealthSnapshot, stale bool) {
	if r == nil {
		return menuHealthSnapshot{}, true
	}
	key := strings.ToLower(strings.TrimSpace(channelKey))
	if key == "" {
		return menuHealthSnapshot{}, true
	}
	now := r.now()
	ttl := r.healthTTL
	if ttl <= 0 {
		ttl = menuHealthCacheTTL
	}

	r.healthMu.RLock()
	snap = r.healthByChannel[key]
	r.healthMu.RUnlock()

	if !snap.hasValue {
		return menuHealthSnapshot{}, true
	}
	return snap, now.Sub(snap.updatedAt) >= ttl
}

func (r *MenuIntentRegistry) setHealthSnapshot(channelKey string, rep sdk.HealthReport) {
	if r == nil {
		return
	}
	key := strings.ToLower(strings.TrimSpace(channelKey))
	if key == "" {
		return
	}
	now := r.now()
	r.healthMu.Lock()
	if r.healthByChannel == nil {
		r.healthByChannel = make(map[string]menuHealthSnapshot)
	}
	r.healthByChannel[key] = menuHealthSnapshot{
		report:    rep,
		updatedAt: now,
		hasValue:  true,
	}
	r.healthMu.Unlock()
}

func (r *MenuIntentRegistry) tryBeginHealthRefresh(channelKey string) bool {
	if r == nil {
		return false
	}
	key := strings.ToLower(strings.TrimSpace(channelKey))
	if key == "" {
		return false
	}
	r.healthMu.Lock()
	defer r.healthMu.Unlock()
	if r.healthRefreshing == nil {
		r.healthRefreshing = make(map[string]bool)
	}
	if r.healthRefreshing[key] {
		return false
	}
	r.healthRefreshing[key] = true
	return true
}

func (r *MenuIntentRegistry) endHealthRefresh(channelKey string) {
	if r == nil {
		return
	}
	key := strings.ToLower(strings.TrimSpace(channelKey))
	r.healthMu.Lock()
	delete(r.healthRefreshing, key)
	r.healthMu.Unlock()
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

func (e *Engine) handleHelpCard(ctx context.Context, ev sdk.Event, route RouteResult, start time.Time) (HandleResult, error) {
	reg := e.ensureMenuRegistry()
	var agentPrefixes []string
	for _, agent := range e.cfg.Agents {
		if p := strings.TrimSpace(agent.RoutePrefix); p != "" {
			agentPrefixes = append(agentPrefixes, p)
		}
	}
	sort.Strings(agentPrefixes)

	mdLines := []string{
		"点击下方入口即可操作，私聊直接发 /智能体前缀 + 内容 即可派发任务。",
		"控制命令：/menu 控制面板 · /status 运行状态 · /digest 待审批汇总",
		"策略切换：/gate 门禁 · /radar 雷达 · /engine 执行器 · /pause · /resume",
		"审批处理：/approve 编号 · /reject 编号 · /reply 编号 内容",
	}
	if len(agentPrefixes) > 0 {
		mdLines = append(mdLines,
			"可用智能体："+strings.Join(agentPrefixes, " · "),
		)
	}
	md := strings.Join(mdLines, "\n")
	title := fmt.Sprintf("%s 使用帮助", nonEmpty(e.cfg.Identity.DisplayName, "XTwin"))
	buttons := []MenuButton{
		{
			Label:    "打开控制面板",
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentPage, Page: 1}),
			Primary:  true,
		},
		{
			Label:    "控制与智能体",
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentControls, Page: 1}),
		},
		{
			Label:    "定时与预约",
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentSchedules, Page: 1}),
		},
		{
			Label:    "返回菜单",
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentPage, Page: 1}),
			Footer:   true,
		},
	}
	view := &MenuCardView{
		Revision:   e.MenuRevision(),
		Page:       1,
		TotalPages: 1,
		Title:      title,
		Markdown:   md,
		Buttons:    buttons,
	}
	return HandleResult{
		RequestID:  ev.RequestID,
		Status:     RouteModeControl,
		Route:      route,
		Reply:      fmt.Sprintf("%s Help\n%s", e.cfg.Identity.ReplyPrefix, md),
		MenuCard:   view,
		DurationMS: time.Since(start).Milliseconds(),
	}, nil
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
			recoveryView, recoveryReply := e.buildExpiredMenuRecoveryView(ctx, ev.Channel)
			return HandleResult{
				RequestID:  ev.RequestID,
				Status:     RouteModeControl,
				Route:      route,
				Reply:      recoveryReply,
				MenuCard:   recoveryView,
				DurationMS: time.Since(start).Milliseconds(),
			}, errcode.ErrParamInvalid.WithMsg("menu action expired or invalid; run /menu to refresh")
		}
		if intent.Page > 0 {
			page = intent.Page
		}
		switch intent.Kind {
		case MenuIntentHelp:
			return e.handleHelpCard(ctx, ev, route, start)
		case MenuIntentPreview:
			view, reply, pErr := e.buildMenuPreviewProjection(ctx, ev.Channel, intent)
			if pErr != nil {
				return e.buildMenuErrorResult(ctx, ev, route, page, pErr, start)
			}
			return HandleResult{
				RequestID:  ev.RequestID,
				Status:     RouteModeControl,
				Route:      route,
				Reply:      reply,
				MenuCard:   view,
				DurationMS: time.Since(start).Milliseconds(),
			}, nil
		case MenuIntentSchedules:
			view, reply, sErr := e.buildMenuSchedulesProjection(ctx, ev.Channel, page, statusBanner)
			if sErr != nil {
				return e.buildMenuErrorResult(ctx, ev, route, page, sErr, start)
			}
			return HandleResult{
				RequestID:  ev.RequestID,
				Status:     RouteModeControl,
				Route:      route,
				Reply:      reply,
				MenuCard:   view,
				DurationMS: time.Since(start).Milliseconds(),
			}, nil
		case MenuIntentControls:
			view, reply, cErr := e.buildMenuControlsProjection(ctx, ev.Channel, page, statusBanner)
			if cErr != nil {
				return e.buildMenuErrorResult(ctx, ev, route, page, cErr, start)
			}
			return HandleResult{
				RequestID:  ev.RequestID,
				Status:     RouteModeControl,
				Route:      route,
				Reply:      reply,
				MenuCard:   view,
				DurationMS: time.Since(start).Milliseconds(),
			}, nil
		default:
			var execErr error
			statusBanner, execErr = e.executeMenuIntent(ctx, ev, intent, start)
			if execErr != nil {
				return e.buildMenuErrorResult(ctx, ev, route, page, execErr, start)
			}
			if intent.Kind == MenuIntentConfirm {
				switch intent.TargetKind {
				case menuTargetScheduleCancel:
					view, reply, sErr := e.buildMenuSchedulesProjection(ctx, ev.Channel, page, statusBanner)
					if sErr == nil {
						return HandleResult{
							RequestID:  ev.RequestID,
							Status:     RouteModeControl,
							Route:      route,
							Reply:      reply,
							MenuCard:   view,
							DurationMS: time.Since(start).Milliseconds(),
						}, nil
					}
				case menuTargetAgentMode, menuTargetGate, menuTargetRadar:
					if intent.SubValue == "controls" {
						view, reply, cErr := e.buildMenuControlsProjection(ctx, ev.Channel, page, statusBanner)
						if cErr == nil {
							return HandleResult{
								RequestID:  ev.RequestID,
								Status:     RouteModeControl,
								Route:      route,
								Reply:      reply,
								MenuCard:   view,
								DurationMS: time.Since(start).Milliseconds(),
							}, nil
						}
					}
				}
			}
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

func (e *Engine) buildMenuErrorResult(ctx context.Context, ev sdk.Event, route RouteResult, page int, execErr error, start time.Time) (HandleResult, error) {
	detail := strings.TrimSpace(logger.RedactSecrets(execErr.Error()))
	if detail == "" {
		detail = "callback execution failed"
	}
	banner := "⚠️ **Action Failed**: " + detail
	gate, view, reply, buildErr := e.buildMenuProjection(ctx, ev.Channel, page, banner)
	if buildErr != nil {
		return HandleResult{}, execErr
	}
	return HandleResult{
		RequestID:  ev.RequestID,
		Status:     RouteModeControl,
		Route:      route,
		Reply:      reply,
		GateState:  &gate,
		MenuCard:   view,
		DurationMS: time.Since(start).Milliseconds(),
	}, execErr
}

func (e *Engine) buildExpiredMenuRecoveryView(ctx context.Context, channelName string) (*MenuCardView, string) {
	reg := e.ensureMenuRegistry()
	refreshTok := reg.Register(MenuIntent{Kind: MenuIntentPage, Page: 1})
	channelNotice := e.probeMenuChannelNotice(ctx, channelName)

	var mdLines []string
	if channelNotice != "" {
		mdLines = append(mdLines, channelNotice, "")
	}
	mdLines = append(mdLines,
		"⚠️ **菜单已过期 (Menu Expired)**",
		"",
		"当前菜单按钮已失效或服务已重启，请点击下方「🔄 刷新菜单」按钮或重新发送 `/menu`。",
	)
	md := strings.Join(mdLines, "\n")
	title := fmt.Sprintf("%s Control Menu (Expired)", nonEmpty(e.cfg.Identity.DisplayName, "XTwin"))
	view := &MenuCardView{
		Revision:   reg.Revision(),
		Page:       1,
		TotalPages: 1,
		Title:      title,
		Markdown:   md,
		Buttons: []MenuButton{
			{
				Label:    "🔄 刷新菜单",
				IntentID: refreshTok,
				Primary:  true,
			},
		},
	}
	reply := fmt.Sprintf("%s Control Menu (Expired)\n%s", e.cfg.Identity.ReplyPrefix, md)
	return view, reply
}

func resolveMenuApproveActionVerb(apr store.Approval, editedReply string) (string, error) {
	if !strings.EqualFold(strings.TrimSpace(apr.Kind), store.ApprovalKindDraftReply) {
		return sdk.ApprovalActionApprove, nil
	}
	var payload ApprovalPayload
	if strings.TrimSpace(apr.PayloadJSON) != "" {
		_ = json.Unmarshal([]byte(apr.PayloadJSON), &payload)
	}
	if strings.TrimSpace(editedReply) != "" || strings.TrimSpace(payload.DraftReply) != "" {
		return actionSendDraftReply, nil
	}
	return actionConvertDraftToTask, nil
}

func extractEditedDraftFromEvent(ev sdk.Event) string {
	if ev.Metadata == nil {
		return ""
	}
	return strings.TrimSpace(nonEmpty(ev.Metadata["edited_draft_reply"], ev.Metadata["context_value"]))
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
		editedReply := extractEditedDraftFromEvent(ev)
		actName, err := resolveMenuApproveActionVerb(apr, editedReply)
		if err != nil {
			return "", err
		}
		outcome, err := e.HandleAction(ctx, sdk.ActionEvent{
			ApprovalID:       intent.Value,
			Action:           actName,
			ActorID:          ev.ActorID,
			Channel:          ev.Channel,
			ThreadID:         ev.ThreadID,
			EditedDraftReply: editedReply,
		})
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Approval %s: %s.", intent.Value, outcome.Status), nil
	case MenuIntentConfirm:
		return e.executeMenuConfirmIntent(ctx, ev, intent, start)
	default:
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported menu intent %q", intent.Kind))
	}
}

func (e *Engine) executeMenuConfirmIntent(ctx context.Context, ev sdk.Event, intent MenuIntent, start time.Time) (string, error) {
	switch intent.TargetKind {
	case menuTargetApprovalApprove:
		apr, err := e.store.GetApproval(ctx, intent.Value)
		if err != nil {
			return "", err
		}
		editedReply := extractEditedDraftFromEvent(ev)
		actName, err := resolveMenuApproveActionVerb(apr, editedReply)
		if err != nil {
			return "", err
		}
		outcome, err := e.HandleAction(ctx, sdk.ActionEvent{
			ApprovalID:       intent.Value,
			Action:           actName,
			ActorID:          ev.ActorID,
			Channel:          ev.Channel,
			ThreadID:         ev.ThreadID,
			EditedDraftReply: editedReply,
		})
		if err != nil {
			return "", err
		}
		e.updateExternalApprovalCard(ctx, apr, ev.Channel, outcome, ev.ActorID)
		return fmt.Sprintf("Approval %s: %s.", intent.Value, outcome.Status), nil

	case menuTargetApprovalReject:
		apr, err := e.store.GetApproval(ctx, intent.Value)
		if err != nil {
			return "", err
		}
		outcome, err := e.HandleAction(ctx, sdk.ActionEvent{
			ApprovalID: intent.Value,
			Action:     sdk.ApprovalActionReject,
			ActorID:    ev.ActorID,
			Channel:    ev.Channel,
			ThreadID:   ev.ThreadID,
		})
		if err != nil {
			return "", err
		}
		e.updateExternalApprovalCard(ctx, apr, ev.Channel, outcome, ev.ActorID)
		return fmt.Sprintf("Approval %s: %s.", intent.Value, outcome.Status), nil

	case menuTargetScheduleCancel:
		schedStore, ok := e.store.(store.ScheduledActionStore)
		if !ok || schedStore == nil {
			return "", errcode.ErrConfigInvalid.WithMsg("scheduled actions store is unavailable")
		}
		cancelled, err := schedStore.CancelScheduledAction(ctx, intent.Value, ev.ActorID)
		if err != nil {
			return "", err
		}
		e.InvalidateMenuCache()
		msg := fmt.Sprintf("Scheduled action %s cancelled (%s).", cancelled.ID, cancelled.TargetAgent)
		e.recordAudit(ctx, ev.ActorID, "menu.cancel_schedule", cancelled.ID, "ok", msg, time.Since(start).Milliseconds())
		return msg, nil

	case menuTargetGate:
		gs, err := e.store.SetGateMode(ctx, intent.Value, ev.ActorID)
		if err != nil {
			return "", err
		}
		e.InvalidateMenuCache()
		msg := fmt.Sprintf("Gate updated to %s.", gs.Mode)
		e.recordAudit(ctx, ev.ActorID, "menu.set_gate", gs.Mode, "ok", msg, time.Since(start).Milliseconds())
		return msg, nil

	case menuTargetRadar:
		gs, err := e.store.SetRadarMode(ctx, intent.Value, ev.ActorID)
		if err != nil {
			return "", err
		}
		e.InvalidateMenuCache()
		msg := fmt.Sprintf("Radar updated to %s.", gs.RadarMode)
		e.recordAudit(ctx, ev.ActorID, "menu.set_radar", gs.RadarMode, "ok", msg, time.Since(start).Milliseconds())
		return msg, nil

	case menuTargetAgentMode:
		agentName := strings.TrimSpace(intent.Value)
		canonical, _, ok := e.resolveKnownAgent(agentName)
		if ok {
			agentName = canonical
		}
		if agentName == "" {
			return "", errcode.ErrParamMissing.WithMsg("agent name is required")
		}
		nextMode := config.AdmissionModeObserve
		if strings.EqualFold(e.resolveAgentAdmissionMode(agentName), config.AdmissionModeObserve) {
			nextMode = config.AdmissionModeAuto
		}
		applied, err := e.ensureMenuRegistry().SetAgentAdmissionMode(agentName, nextMode)
		if err != nil {
			return "", err
		}
		e.InvalidateMenuCache()
		displayMode := menuAgentModeActive
		if applied == config.AdmissionModeObserve {
			displayMode = menuAgentModeObserve
		}
		msg := fmt.Sprintf("Agent %s switched to %s (%s).", agentName, displayMode, applied)
		e.recordAudit(ctx, ev.ActorID, "menu.set_agent_mode", agentName, "ok", msg, time.Since(start).Milliseconds())
		return msg, nil

	default:
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported menu confirm target %q", intent.TargetKind))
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

// RefreshMenuHealth probes each channel's Health(ctx) under menuHealthProbeTimeout and updates
// Engine's in-memory SWR health snapshot cache. Intended to run from background daemon loops,
// never synchronously on the `/menu` render hot path.
func (e *Engine) RefreshMenuHealth(ctx context.Context, channels ...sdk.Channel) {
	if e == nil {
		return
	}
	if len(channels) == 0 {
		if cp, ok := e.plugins.(ChannelProvider); ok && cp != nil {
			channels = cp.Channels()
		}
	}
	reg := e.ensureMenuRegistry()
	for _, ch := range channels {
		if ch == nil {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(ch.Name()))
		if name == "" {
			continue
		}
		hCtx, cancel := context.WithTimeout(ctx, menuHealthProbeTimeout)
		rep := ch.Health(hCtx)
		cancel()
		reg.setHealthSnapshot(name, rep)
	}
}

// StartMenuHealthRefresher runs an immediate background channel health refresh and continues
// refreshing every interval until ctx is canceled.
func (e *Engine) StartMenuHealthRefresher(ctx context.Context, channels []sdk.Channel, interval time.Duration) {
	if e == nil || ctx == nil {
		return
	}
	if interval <= 0 {
		interval = DefaultMenuHealthRefreshInterval
	}
	e.RefreshMenuHealth(ctx, channels...)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.RefreshMenuHealth(ctx, channels...)
		}
	}
}

func (e *Engine) triggerAsyncMenuHealthRefresh(ctx context.Context, channelKey string, ch sdk.Channel) {
	if e == nil || ch == nil {
		return
	}
	reg := e.ensureMenuRegistry()
	if !reg.tryBeginHealthRefresh(channelKey) {
		return
	}
	baseCtx := context.WithoutCancel(ctx)
	go func() {
		defer reg.endHealthRefresh(channelKey)
		probeCtx, cancel := context.WithTimeout(baseCtx, menuHealthProbeTimeout)
		defer cancel()
		rep := ch.Health(probeCtx)
		reg.setHealthSnapshot(channelKey, rep)
	}()
}

// probeMenuChannelNotice reads ONLY in-memory SWR health snapshots and atomic Stream connectivity
// without ever blocking `/menu` rendering on a synchronous ch.Health(ctx) child subprocess.
func (e *Engine) probeMenuChannelNotice(ctx context.Context, channelName string) string {
	ch := e.resolveOriginatingMenuChannel(ctx, channelName)
	reg := e.ensureMenuRegistry()

	var notices []string
	if ssc, ok := ch.(StreamStatusChannel); ok && !ssc.IsStreamConnected() {
		notices = append(notices, "stream disconnected (card callbacks may be delayed; use /status, /approve, /reject, /reply)")
	}

	key := strings.ToLower(strings.TrimSpace(channelName))
	if key == "" && ch != nil {
		key = strings.ToLower(strings.TrimSpace(ch.Name()))
	}
	if key != "" {
		snap, stale := reg.healthSnapshot(key)
		if snap.hasValue && (snap.report.State == sdk.HealthWarning || snap.report.State == sdk.HealthDanger) {
			detail := strings.TrimSpace(logger.RedactSecrets(snap.report.Detail))
			if detail == "" {
				detail = string(snap.report.State)
			}
			notices = append(notices, detail)
		}
		if stale && ch != nil {
			e.triggerAsyncMenuHealthRefresh(ctx, key, ch)
		}
	}

	if len(notices) == 0 {
		return ""
	}
	return "> ⚠️ **Channel Notice**: " + strings.Join(notices, " | ")
}

func nextMenuGateMode(current string) string {
	switch strings.ToUpper(strings.TrimSpace(current)) {
	case config.GateAllManual:
		return config.GateAuto
	case config.GateAuto:
		return config.GateAutoLowRisk
	default:
		return config.GateAllManual
	}
}

func nextMenuRadarMode(current string) string {
	switch strings.ToUpper(strings.TrimSpace(current)) {
	case store.RadarModeDMDraft:
		return store.RadarModeOff
	case store.RadarModeOff:
		return store.RadarModeAutoLowRisk
	default:
		return store.RadarModeDMDraft
	}
}

func (e *Engine) buildMenuProjection(ctx context.Context, channelName string, requestedPage int, banner string) (store.GateState, *MenuCardView, string, error) {
	gate, approvals, tasks, revision, err := e.loadOrFetchMenuSnapshot(ctx)
	if err != nil {
		return store.GateState{}, nil, "", err
	}
	channelNotice := e.probeMenuChannelNotice(ctx, channelName)

	items := make([]menuListItem, 0, len(approvals)+len(tasks))
	for _, apr := range approvals {
		agentLabel := formatMenuAgentLabel(apr.TargetAgent)
		line := fmt.Sprintf("- **%s** · %s", apr.ID, truncateRunes(apr.Subject, 56))
		if agentLabel != "" {
			line += " · " + agentLabel
		}
		items = append(items, menuListItem{
			kind:       "approval",
			approvalID: apr.ID,
			line:       line,
		})
	}
	for _, t := range tasks {
		st := strings.ToLower(strings.TrimSpace(t.Status))
		if st == "done" || st == "merged" || st == "closed" || st == "cancelled" || st == "rejected" {
			continue
		}
		agentLabel := formatMenuAgentLabel(t.AgentName)
		line := fmt.Sprintf("- **%s** (%s) · %s", t.ID, t.Status, truncateRunes(t.Title, 52))
		if agentLabel != "" {
			line += " · " + agentLabel
		}
		items = append(items, menuListItem{
			kind: "task",
			line: line,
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
	statusParts := []string{
		fmt.Sprintf("**Gate**: %s", gate.Mode),
		fmt.Sprintf("**Radar**: %s", radar),
		fmt.Sprintf("**Executor**: %s", activeExec),
	}
	if gate.Paused {
		statusParts = append(statusParts, "**Paused**: true")
	}
	mdLines = append(mdLines,
		strings.Join(statusParts, " · "),
		fmt.Sprintf("**Pending Approvals**: %d · **Page**: %d/%d", len(approvals), page, totalPages),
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
	buttons := make([]MenuButton, 0, 12)

	// 3-state Gate & Radar cycle buttons (Buttons[0], Buttons[1]) + Subpage entries
	nextGate := nextMenuGateMode(gate.Mode)
	nextRadar := nextMenuRadarMode(radar)
	buttons = append(buttons,
		MenuButton{
			Label:    "Gate: " + nextGate,
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentGate, Page: page, Value: nextGate}),
		},
		MenuButton{
			Label:    "Radar: " + nextRadar,
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentRadar, Page: page, Value: nextRadar}),
		},
		MenuButton{
			Label:    "Controls & Agents",
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentControls, Page: page}),
		},
		MenuButton{
			Label:    "Schedules",
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentSchedules, Page: 1}),
		},
	)

	// Per-approval quick-approve & 2-step preview/edit buttons on current page
	aprIdx := 0
	for _, item := range pageSlice {
		if item.kind != "approval" || item.approvalID == "" {
			continue
		}
		aprIdx++
		buttons = append(buttons,
			MenuButton{
				Label:          fmt.Sprintf("Preview #%d", aprIdx),
				IntentID:       reg.Register(MenuIntent{Kind: MenuIntentPreview, TargetKind: menuTargetApproval, Page: page, Value: item.approvalID}),
				PrefixTag:      item.approvalID,
				PrefixTagTheme: "orange",
			},
			MenuButton{
				Label:    "Approve " + item.approvalID,
				IntentID: reg.Register(MenuIntent{Kind: MenuIntentApprove, Page: page, Value: item.approvalID}),
				Primary:  true,
			},
		)
	}

	// Pagination & Help footer links
	if page > 1 {
		buttons = append(buttons, MenuButton{
			Label:    fmt.Sprintf("Prev (%d/%d)", page-1, totalPages),
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentPage, Page: page - 1}),
			Footer:   true,
		})
	}
	if page < totalPages {
		buttons = append(buttons, MenuButton{
			Label:    fmt.Sprintf("Next (%d/%d)", page+1, totalPages),
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentPage, Page: page + 1}),
			Footer:   true,
		})
	}
	buttons = append(buttons, MenuButton{
		Label:    "使用帮助",
		IntentID: reg.Register(MenuIntent{Kind: MenuIntentHelp}),
		Footer:   true,
	})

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

func formatMenuAgentLabel(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || looksLikeUUID(s) {
		return ""
	}
	return s
}

func looksLikeUUID(s string) bool {
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return false
	}
	for i := 0; i < len(s); i++ {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func (e *Engine) buildMenuPreviewProjection(ctx context.Context, channelName string, intent MenuIntent) (*MenuCardView, string, error) {
	reg := e.ensureMenuRegistry()
	channelNotice := e.probeMenuChannelNotice(ctx, channelName)
	backPage := intent.Page
	if backPage < 1 {
		backPage = 1
	}

	var (
		title      string
		mdLines    []string
		inputField *MenuInputField
		buttons    []MenuButton
	)
	if channelNotice != "" {
		mdLines = append(mdLines, channelNotice, "")
	}

	switch intent.TargetKind {
	case menuTargetApproval:
		apr, err := e.store.GetApproval(ctx, intent.Value)
		if err != nil {
			return nil, "", err
		}
		var payload ApprovalPayload
		if strings.TrimSpace(apr.PayloadJSON) != "" {
			_ = json.Unmarshal([]byte(apr.PayloadJSON), &payload)
		}
		title = fmt.Sprintf("Preview Approval | %s", apr.ID)
		mdLines = append(mdLines,
			fmt.Sprintf("**Approval**: `%s` (`%s`)", apr.ID, apr.Kind),
			fmt.Sprintf("**Target Agent**: `%s` | **Status**: `%s`", apr.TargetAgent, apr.Status),
			fmt.Sprintf("**Subject**: %s", apr.Subject),
		)
		if strings.TrimSpace(payload.OriginalText) != "" {
			mdLines = append(mdLines, "", "**Original Message**:", "> "+truncateRunes(payload.OriginalText, 300))
		}
		isDraft := strings.EqualFold(strings.TrimSpace(apr.Kind), store.ApprovalKindDraftReply)
		if isDraft && strings.TrimSpace(payload.DraftReply) != "" {
			mdLines = append(mdLines, "", "**Draft Reply**:", truncateRunes(payload.DraftReply, 600))
			inputField = &MenuInputField{
				Label:        "Edit Draft Reply",
				DefaultValue: payload.DraftReply,
				LongText:     true,
			}
		} else if strings.TrimSpace(payload.Prompt) != "" {
			mdLines = append(mdLines, "", "**Payload**:", truncateRunes(payload.Prompt, 400))
		}
		confirmLabel := "Confirm Approve"
		if isDraft && strings.TrimSpace(payload.DraftReply) != "" {
			confirmLabel = "Confirm Send"
		}
		buttons = []MenuButton{
			{
				Label:        confirmLabel,
				IntentID:     reg.Register(MenuIntent{Kind: MenuIntentConfirm, TargetKind: menuTargetApprovalApprove, Page: backPage, Value: apr.ID}),
				Primary:      true,
				CollectInput: inputField != nil,
			},
			{
				Label:    "Confirm Reject",
				IntentID: reg.Register(MenuIntent{Kind: MenuIntentConfirm, TargetKind: menuTargetApprovalReject, Page: backPage, Value: apr.ID}),
			},
			{
				Label:    "Back to Menu",
				IntentID: reg.Register(MenuIntent{Kind: MenuIntentPage, Page: backPage}),
			},
		}

	case menuTargetScheduleCancel:
		schedStore, ok := e.store.(store.ScheduledActionStore)
		if !ok || schedStore == nil {
			return nil, "", errcode.ErrConfigInvalid.WithMsg("scheduled actions store is unavailable")
		}
		act, err := schedStore.GetScheduledAction(ctx, intent.Value)
		if err != nil {
			return nil, "", err
		}
		title = fmt.Sprintf("Preview Cancel Schedule | %s", act.ID)
		mdLines = append(mdLines,
			fmt.Sprintf("**Schedule ID**: `%s` (`%s`)", act.ID, act.Status),
			fmt.Sprintf("**Target Agent**: `%s` | **Run At**: `%s`", act.TargetAgent, act.RunAt),
			fmt.Sprintf("**Prompt**: %s", truncateRunes(act.Prompt, 300)),
			"",
			"Confirm cancelling this pending scheduled action?",
		)
		buttons = []MenuButton{
			{
				Label:    "Confirm Cancel " + act.ID,
				IntentID: reg.Register(MenuIntent{Kind: MenuIntentConfirm, TargetKind: menuTargetScheduleCancel, Page: backPage, Value: act.ID}),
				Primary:  true,
			},
			{
				Label:    "Back to Schedules",
				IntentID: reg.Register(MenuIntent{Kind: MenuIntentSchedules, Page: backPage}),
			},
		}

	case menuTargetGate:
		gs, err := e.store.GetGateState(ctx)
		if err != nil {
			return nil, "", err
		}
		title = "Preview Gate Change"
		mdLines = append(mdLines,
			fmt.Sprintf("**Current Gate**: `%s` -> **Target**: `%s`", gs.Mode, intent.Value),
			"",
			"Confirm switching workspace approval gate mode?",
		)
		buttons = []MenuButton{
			{
				Label:    "Confirm Gate: " + intent.Value,
				IntentID: reg.Register(MenuIntent{Kind: MenuIntentConfirm, TargetKind: menuTargetGate, Page: backPage, Value: intent.Value, SubValue: intent.SubValue}),
				Primary:  true,
			},
			{
				Label:    "Back to Controls",
				IntentID: reg.Register(MenuIntent{Kind: MenuIntentControls, Page: backPage}),
			},
		}

	case menuTargetRadar:
		gs, err := e.store.GetGateState(ctx)
		if err != nil {
			return nil, "", err
		}
		title = "Preview Radar Change"
		mdLines = append(mdLines,
			fmt.Sprintf("**Current Radar**: `%s` -> **Target**: `%s`", nonEmpty(gs.RadarMode, store.RadarModeDMDraft), intent.Value),
			"",
			"Confirm switching mention radar mode?",
		)
		buttons = []MenuButton{
			{
				Label:    "Confirm Radar: " + intent.Value,
				IntentID: reg.Register(MenuIntent{Kind: MenuIntentConfirm, TargetKind: menuTargetRadar, Page: backPage, Value: intent.Value, SubValue: intent.SubValue}),
				Primary:  true,
			},
			{
				Label:    "Back to Controls",
				IntentID: reg.Register(MenuIntent{Kind: MenuIntentControls, Page: backPage}),
			},
		}

	case menuTargetAgentMode:
		agentName := strings.TrimSpace(intent.Value)
		curMode := e.resolveAgentAdmissionMode(agentName)
		curLabel := menuAgentModeActive
		nextLabel := menuAgentModeObserve
		if curMode == config.AdmissionModeObserve {
			curLabel = menuAgentModeObserve
			nextLabel = menuAgentModeActive
		}
		title = fmt.Sprintf("Preview Agent Mode | %s", agentName)
		mdLines = append(mdLines,
			fmt.Sprintf("**Agent**: `%s`", agentName),
			fmt.Sprintf("**Admission Mode**: `%s` -> `%s`", curLabel, nextLabel),
			"",
			"Confirm updating per-agent admission mode?",
		)
		buttons = []MenuButton{
			{
				Label:    fmt.Sprintf("Confirm %s: %s", agentName, nextLabel),
				IntentID: reg.Register(MenuIntent{Kind: MenuIntentConfirm, TargetKind: menuTargetAgentMode, Page: backPage, Value: agentName, SubValue: "controls"}),
				Primary:  true,
			},
			{
				Label:    "Back to Controls",
				IntentID: reg.Register(MenuIntent{Kind: MenuIntentControls, Page: backPage}),
			},
		}

	default:
		return nil, "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported menu preview target %q", intent.TargetKind))
	}

	md := strings.Join(mdLines, "\n")
	view := &MenuCardView{
		Revision:   reg.Revision(),
		Page:       1,
		TotalPages: 1,
		Title:      title,
		Markdown:   md,
		InputField: inputField,
		Buttons:    buttons,
	}
	reply := fmt.Sprintf("%s %s\n%s", e.cfg.Identity.ReplyPrefix, title, md)
	return view, reply, nil
}

func (e *Engine) buildMenuSchedulesProjection(ctx context.Context, channelName string, requestedPage int, banner string) (*MenuCardView, string, error) {
	reg := e.ensureMenuRegistry()
	channelNotice := e.probeMenuChannelNotice(ctx, channelName)

	var actions []store.ScheduledAction
	if schedStore, ok := e.store.(store.ScheduledActionStore); ok && schedStore != nil {
		list, err := schedStore.ListScheduledActions(ctx, "", 20)
		if err != nil {
			return nil, "", err
		}
		actions = list
	}

	totalPages := (len(actions) + MenuPageSize - 1) / MenuPageSize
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
	if endIdx > len(actions) {
		endIdx = len(actions)
	}
	slice := actions[startIdx:endIdx]

	var mdLines []string
	if channelNotice != "" {
		mdLines = append(mdLines, channelNotice, "")
	}
	if strings.TrimSpace(banner) != "" {
		mdLines = append(mdLines, "**Update**: "+strings.TrimSpace(banner), "")
	}
	mdLines = append(mdLines, fmt.Sprintf("**Scheduled Actions**: %d | **Page**: %d/%d", len(actions), page, totalPages))
	if len(slice) == 0 {
		mdLines = append(mdLines, "", "_No scheduled actions found._")
	} else {
		mdLines = append(mdLines, "")
		for _, act := range slice {
			mdLines = append(mdLines, fmt.Sprintf("- [`%s` | %s] `%s` @ `%s` — %s",
				act.ID, act.Status, act.TargetAgent, act.RunAt, truncateRunes(act.Prompt, 48)))
		}
	}

	buttons := make([]MenuButton, 0, len(slice)+4)
	for _, act := range slice {
		if act.Status != store.ScheduledActionStatusPending {
			continue
		}
		buttons = append(buttons, MenuButton{
			Label:    "Cancel " + act.ID,
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentPreview, TargetKind: menuTargetScheduleCancel, Page: page, Value: act.ID}),
		})
	}
	if page > 1 {
		buttons = append(buttons, MenuButton{
			Label:    fmt.Sprintf("Prev (%d/%d)", page-1, totalPages),
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentSchedules, Page: page - 1}),
		})
	}
	if page < totalPages {
		buttons = append(buttons, MenuButton{
			Label:    fmt.Sprintf("Next (%d/%d)", page+1, totalPages),
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentSchedules, Page: page + 1}),
		})
	}
	buttons = append(buttons, MenuButton{
		Label:    "Back to Menu",
		IntentID: reg.Register(MenuIntent{Kind: MenuIntentPage, Page: 1}),
	})

	title := fmt.Sprintf("%s Scheduled Actions (%d/%d)", nonEmpty(e.cfg.Identity.DisplayName, "XTwin"), page, totalPages)
	md := strings.Join(mdLines, "\n")
	view := &MenuCardView{
		Revision:   reg.Revision(),
		Page:       page,
		TotalPages: totalPages,
		Title:      title,
		Markdown:   md,
		Buttons:    buttons,
	}
	reply := fmt.Sprintf("%s Scheduled Actions (%d/%d)\n%s", e.cfg.Identity.ReplyPrefix, page, totalPages, md)
	return view, reply, nil
}

func (e *Engine) listKnownMenuAgents() []string {
	seen := make(map[string]struct{})
	var names []string
	add := func(name string) {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" {
			return
		}
		low := strings.ToLower(trimmed)
		if _, exists := seen[low]; exists {
			return
		}
		seen[low] = struct{}{}
		names = append(names, trimmed)
	}
	if e.cfg != nil {
		for k := range e.cfg.Agents {
			add(k)
		}
		add(e.cfg.Roles.Default)
		add(e.cfg.Roles.Coordinator)
	}
	if dp, ok := e.plugins.(DeclarativeProvider); ok && dp != nil {
		for k := range dp.DeclarativeAgents() {
			add(k)
		}
	}
	sort.Strings(names)
	return names
}

func (e *Engine) buildMenuControlsProjection(ctx context.Context, channelName string, backPage int, banner string) (*MenuCardView, string, error) {
	reg := e.ensureMenuRegistry()
	channelNotice := e.probeMenuChannelNotice(ctx, channelName)
	gs, err := e.store.GetGateState(ctx)
	if err != nil {
		return nil, "", err
	}
	radar := nonEmpty(gs.RadarMode, store.RadarModeDMDraft)
	agents := e.listKnownMenuAgents()

	var mdLines []string
	if channelNotice != "" {
		mdLines = append(mdLines, channelNotice, "")
	}
	if strings.TrimSpace(banner) != "" {
		mdLines = append(mdLines, "**Update**: "+strings.TrimSpace(banner), "")
	}
	mdLines = append(mdLines,
		fmt.Sprintf("**Gate**: `%s` | **Radar**: `%s`", gs.Mode, radar),
		"",
		"**Agent Admission Modes**:",
	)
	if len(agents) == 0 {
		mdLines = append(mdLines, "- _No agents configured._")
	} else {
		for _, ag := range agents {
			mode := e.resolveAgentAdmissionMode(ag)
			label := menuAgentModeActive
			if mode == config.AdmissionModeObserve {
				label = menuAgentModeObserve
			}
			mdLines = append(mdLines, fmt.Sprintf("- `%s`: `%s`", ag, label))
		}
	}

	buttons := make([]MenuButton, 0, 7+len(agents))
	for _, gMode := range []string{config.GateAuto, config.GateAutoLowRisk, config.GateAllManual} {
		buttons = append(buttons, MenuButton{
			Label:    "Set Gate: " + gMode,
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentPreview, TargetKind: menuTargetGate, Page: backPage, Value: gMode, SubValue: "controls"}),
			Primary:  gs.Mode == gMode,
		})
	}
	for _, rMode := range []string{store.RadarModeDMDraft, store.RadarModeAutoLowRisk, store.RadarModeOff} {
		buttons = append(buttons, MenuButton{
			Label:    "Set Radar: " + rMode,
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentPreview, TargetKind: menuTargetRadar, Page: backPage, Value: rMode, SubValue: "controls"}),
			Primary:  radar == rMode,
		})
	}
	for _, ag := range agents {
		nextLabel := menuAgentModeObserve
		if e.resolveAgentAdmissionMode(ag) == config.AdmissionModeObserve {
			nextLabel = menuAgentModeActive
		}
		buttons = append(buttons, MenuButton{
			Label:    fmt.Sprintf("%s -> %s", ag, nextLabel),
			IntentID: reg.Register(MenuIntent{Kind: MenuIntentPreview, TargetKind: menuTargetAgentMode, Page: backPage, Value: ag, SubValue: "controls"}),
		})
	}
	buttons = append(buttons, MenuButton{
		Label:    "Back to Menu",
		IntentID: reg.Register(MenuIntent{Kind: MenuIntentPage, Page: backPage}),
	})

	title := fmt.Sprintf("%s Controls & Agents", nonEmpty(e.cfg.Identity.DisplayName, "XTwin"))
	md := strings.Join(mdLines, "\n")
	view := &MenuCardView{
		Revision:   reg.Revision(),
		Page:       1,
		TotalPages: 1,
		Title:      title,
		Markdown:   md,
		Buttons:    buttons,
	}
	reply := fmt.Sprintf("%s Controls & Agents\n%s", e.cfg.Identity.ReplyPrefix, md)
	return view, reply, nil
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

func (e *Engine) menuRegistryIfInitialized() *MenuIntentRegistry {
	if e == nil {
		return nil
	}
	e.actions.mu.RLock()
	reg := e.actions.menu
	e.actions.mu.RUnlock()
	if reg != nil && e.cfg != nil && strings.TrimSpace(e.cfg.Workspace.DataDir) != "" {
		reg.setAgentModesDir(e.cfg.Workspace.DataDir)
	}
	return reg
}

func (e *Engine) ensureMenuRegistry() *MenuIntentRegistry {
	e.actions.mu.Lock()
	defer e.actions.mu.Unlock()
	if e.actions.menu == nil {
		e.actions.menu = NewMenuIntentRegistry()
	}
	if e.cfg != nil && strings.TrimSpace(e.cfg.Workspace.DataDir) != "" {
		e.actions.menu.setAgentModesDir(e.cfg.Workspace.DataDir)
	}
	return e.actions.menu
}
