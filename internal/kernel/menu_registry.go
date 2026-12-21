package kernel

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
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
	// MenuIntentApprovals opens the filterable, paginated approval list view.
	MenuIntentApprovals = "approvals"

	menuTargetApproval        = "approval"
	menuTargetApprovalApprove = "approval_approve"
	menuTargetApprovalReject  = "approval_reject"
	menuTargetScheduleCancel  = "schedule_cancel"
	menuTargetGate            = "gate"
	menuTargetRadar           = "radar"
	menuTargetAgentMode       = "agent_mode"
	menuTargetAgentAutoReply  = "agent_auto_reply"

	menuAgentModeActive   = "active"
	menuAgentModeObserve  = config.AdmissionModeObserve
	menuAutoReplyLabelON  = "ON"
	menuAutoReplyLabelOFF = "OFF"
)

// StreamStatusChannel is an alias for sdk.StreamStatusChannel preserved for internal callers.
type StreamStatusChannel = sdk.StreamStatusChannel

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
			Context:        map[string]string{sdk.MetaKeyMenuIntentID: b.IntentID},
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
