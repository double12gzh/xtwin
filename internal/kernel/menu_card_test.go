package kernel

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/builtin"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestMenuRouterLaneAndOwnerAuthorization(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{DataDir: filepath.Join(ws, "data"), TaskIDPrefix: "T"},
		Identity:  config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:      config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"u_owner"}},
		Roles:     config.RolesConfig{Default: "assistant"},
		Agents:    map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
		Executor:  config.ExecutorConfig{Type: "echo"},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	eng := NewEngine(cfg, st, nil)

	route := eng.ParseRoute("/menu")
	if route.Mode != intake.RouteModeControl || route.Action != intake.ControlMenu {
		t.Fatalf("expected /menu routed to ControlMenu, got %+v", route)
	}
	if lane := execrt.ClassifyEventLane(eng.Router(), sdk.Event{Text: "/menu"}); lane != execrt.LaneControlRO {
		t.Fatalf("expected /menu classified as LaneControlRO, got %s", lane)
	}
	if lane := execrt.ClassifyEventLane(eng.Router(), sdk.Event{Kind: "card", Metadata: map[string]string{"menu_intent_id": "mnu_abcdef123456"}}); lane != execrt.LaneInteractive {
		t.Fatalf("expected menu card callback classified as LaneInteractive, got %s", lane)
	}

	// Non-owner must be rejected when gate.owner_ids is configured.
	if _, unauthErr := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-menu-unauth",
		Channel: "dingtalk",
		ActorID: "u_intruder",
		Text:    "/menu",
	}); !errors.Is(unauthErr, errcode.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for non-owner /menu, got %v", unauthErr)
	}
}

func TestMenuPaginationAndOpaqueIntentHandles(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{DataDir: filepath.Join(ws, "data"), TaskIDPrefix: "T"},
		Identity:  config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:      config.GateConfig{Mode: config.GateAllManual, OwnerIDs: []string{"u_owner"}},
		Roles:     config.RolesConfig{Default: "assistant"},
		Agents:    map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
		Executor:  config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
		Admission: config.AdmissionConfig{Enabled: true},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, "T", config.GateAllManual, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	host, err := pluginhost.Load(cfg, sdk.NewRegistry(), builtin.DefaultExecutors(cfg)...)
	if err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(cfg, st, host)

	// Seed 4 pending approvals + 3 active tasks = 7 items -> 2 pages (pageSize = 5).
	var firstAprID, secondAprID string
	for i := 1; i <= 4; i++ {
		apr, aprErr := eng.RequestApproval(ctx, store.ApprovalKindTaskDispatch, "assistant", fmt.Sprintf("Deploy service-%d", i), ApprovalPayload{
			Prompt: fmt.Sprintf("deploy-%d", i),
		}, "dingtalk", "cid_1")
		if aprErr != nil {
			t.Fatal(aprErr)
		}
		if i == 1 {
			firstAprID = apr.ID
		}
		if i == 2 {
			secondAprID = apr.ID
		}
	}
	for i := 1; i <= 3; i++ {
		if _, tErr := st.CreateTask(ctx, fmt.Sprintf("Investigate worker-%d", i), "assistant", "in_progress", "dingtalk", "", fmt.Sprintf("r_%d", i)); tErr != nil {
			t.Fatal(tErr)
		}
	}

	// Page 1 via `/menu`
	res1, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-menu-1",
		Channel:  "dingtalk",
		ActorID:  "u_owner",
		ThreadID: "cid_1",
		Text:     "/menu",
	})
	if err != nil {
		t.Fatalf("/menu page 1 failed: %v", err)
	}
	if !strings.Contains(res1.Reply, "1/2") || res1.MenuCard == nil {
		t.Fatalf("expected page 1/2 reply and non-nil MenuCard, got reply=%q card=%+v", res1.Reply, res1.MenuCard)
	}

	var page2Token, gateAutoToken, radarOffToken, approveFirstToken string
	for _, btn := range res1.MenuCard.Buttons {
		if !strings.HasPrefix(btn.IntentID, "mnu_") || len(btn.IntentID) != 16 {
			t.Fatalf("expected opaque mnu_<12chars> token, got %q on button %q", btn.IntentID, btn.Label)
		}
		switch {
		case strings.Contains(strings.ToLower(btn.Label), "next"):
			page2Token = btn.IntentID
		case strings.Contains(btn.Label, "AUTO") && !strings.Contains(btn.Label, "LOW"):
			gateAutoToken = btn.IntentID
		case strings.Contains(btn.Label, "OFF"):
			radarOffToken = btn.IntentID
		case strings.Contains(btn.Label, firstAprID):
			approveFirstToken = btn.IntentID
		}
	}
	if page2Token == "" || gateAutoToken == "" || radarOffToken == "" || approveFirstToken == "" {
		t.Fatalf("missing expected opaque intent buttons: page2=%q gateAuto=%q radarOff=%q approve=%q buttons=%+v",
			page2Token, gateAutoToken, radarOffToken, approveFirstToken, res1.MenuCard.Buttons)
	}

	// Text fallback `/menu 2` renders Page 2/2.
	resText2, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-menu-text-2",
		Channel:  "dingtalk",
		ActorID:  "u_owner",
		ThreadID: "cid_1",
		Text:     "/menu 2",
	})
	if err != nil || !strings.Contains(resText2.Reply, "2/2") {
		t.Fatalf("expected `/menu 2` to render page 2/2, got reply=%q err=%v", resText2.Reply, err)
	}

	// Card callback (`Kind: "card"`) with `menu_intent_id` navigates to page 2 while ignoring tampered client fields.
	resCard2, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-menu-card-p2",
		Channel:  "dingtalk",
		ActorID:  "u_owner",
		ThreadID: "cid_1",
		Kind:     "card",
		Text:     "next",
		Metadata: map[string]string{
			sdk.MetaKeyMenuIntentID: page2Token,
			"page":                  "99",
		},
	})
	if err != nil || !strings.Contains(resCard2.Reply, "2/2") {
		t.Fatalf("expected card callback page2Token to render page 2/2, got reply=%q err=%v", resCard2.Reply, err)
	}

	// Card callback (`Kind: "action"`) for gate:AUTO updates GateState while ignoring tampered gate_mode!
	if _, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-menu-card-gate",
		Channel:  "dingtalk",
		ActorID:  "u_owner",
		ThreadID: "cid_1",
		Kind:     "action",
		Metadata: map[string]string{
			sdk.MetaKeyMenuIntentID: gateAutoToken,
			"gate_mode":             "ALL_MANUAL",
		},
	}); err != nil {
		t.Fatalf("gateAutoToken callback failed: %v", err)
	}
	gs, _ := st.GetGateState(ctx)
	if gs.Mode != config.GateAuto {
		t.Fatalf("expected gate mode switched to AUTO via opaque intent, got %s", gs.Mode)
	}

	// Card callback for radar:OFF updates RadarMode.
	if _, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-menu-card-radar",
		Channel:  "dingtalk",
		ActorID:  "u_owner",
		ThreadID: "cid_1",
		Kind:     "card",
		Metadata: map[string]string{
			sdk.MetaKeyMenuIntentID: radarOffToken,
		},
	}); err != nil {
		t.Fatalf("radarOffToken callback failed: %v", err)
	}
	gs, _ = st.GetGateState(ctx)
	if gs.RadarMode != store.RadarModeOff {
		t.Fatalf("expected radar mode switched to OFF via opaque intent, got %s", gs.RadarMode)
	}

	// Card callback for approve:APR-001 approves ONLY firstAprID even if client tampers approval_id=secondAprID!
	if _, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-menu-card-apr",
		Channel:  "dingtalk",
		ActorID:  "u_owner",
		ThreadID: "cid_1",
		Kind:     "card",
		Metadata: map[string]string{
			sdk.MetaKeyMenuIntentID: approveFirstToken,
			sdk.MetaKeyApprovalID:   secondAprID,
		},
	}); err != nil {
		t.Fatalf("approveFirstToken callback failed: %v", err)
	}
	apr1, _ := st.GetApproval(ctx, firstAprID)
	apr2, _ := st.GetApproval(ctx, secondAprID)
	if apr1.Status != store.ApprovalApproved || apr2.Status != store.ApprovalPending {
		t.Fatalf("expected ONLY %s approved and %s still pending, got apr1=%s apr2=%s", firstAprID, secondAprID, apr1.Status, apr2.Status)
	}
}

func TestMenuIntentRegistryTTLExpiryAndMax512Bounds(t *testing.T) {
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	reg := NewMenuIntentRegistry()
	reg.nowFn = func() time.Time { return now }

	firstTok := reg.Register(MenuIntent{Kind: MenuIntentPage, Page: 2})
	if !strings.HasPrefix(firstTok, "mnu_") || len(firstTok) != 16 {
		t.Fatalf("unexpected opaque token format: %q", firstTok)
	}

	// Insert 519 more entries (total 520 > 512 max) -> oldest 8 entries evicted, size capped at 512.
	var lastTok string
	for i := 0; i < 519; i++ {
		lastTok = reg.Register(MenuIntent{Kind: MenuIntentPage, Page: i + 3})
	}
	if reg.Len() != 512 {
		t.Fatalf("expected registry capped at 512 entries, got %d", reg.Len())
	}
	if _, ok := reg.Resolve(firstTok); ok {
		t.Fatal("expected oldest entry evicted once 512 limit exceeded")
	}
	if got, ok := reg.Resolve(lastTok); !ok || got.Page != 521 {
		t.Fatalf("expected newest entry retained, got %+v ok=%v", got, ok)
	}

	// Advance clock > 15m TTL -> all entries expire cleanly.
	now = now.Add(16 * time.Minute)
	if _, ok := reg.Resolve(lastTok); ok {
		t.Fatal("expected token expired after 15m TTL")
	}
}

type countingMenuEngineStore struct {
	store.Repository
	gateReads     atomic.Int64
	approvalReads atomic.Int64
	taskReads     atomic.Int64
}

func (s *countingMenuEngineStore) GetGateState(ctx context.Context) (store.GateState, error) {
	s.gateReads.Add(1)
	return s.Repository.GetGateState(ctx)
}

func (s *countingMenuEngineStore) ListApprovals(ctx context.Context, status string, limit int) ([]store.Approval, error) {
	s.approvalReads.Add(1)
	return s.Repository.ListApprovals(ctx, status, limit)
}

func (s *countingMenuEngineStore) ListTasks(ctx context.Context, limit int) ([]store.Task, error) {
	s.taskReads.Add(1)
	return s.Repository.ListTasks(ctx, limit)
}

type stubMenuHealthChannel struct {
	name   string
	state  sdk.HealthState
	detail string
	delay  time.Duration
}

func (c *stubMenuHealthChannel) Name() string { return c.name }
func (c *stubMenuHealthChannel) Send(context.Context, string, string, map[string]string) error {
	return nil
}
func (c *stubMenuHealthChannel) Health(ctx context.Context) sdk.HealthReport {
	if c.delay > 0 {
		select {
		case <-time.After(c.delay):
		case <-ctx.Done():
			return sdk.HealthReport{
				Name:   c.name,
				Kind:   string(sdk.PluginKindChannel),
				State:  sdk.HealthWarning,
				Detail: "health probe timed out",
			}
		}
	}
	return sdk.HealthReport{
		Name:   c.name,
		Kind:   string(sdk.PluginKindChannel),
		State:  c.state,
		Detail: c.detail,
	}
}

func TestMenuSnapshotCacheMonotonicRevisionAndImmediateInvalidation(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{DataDir: filepath.Join(ws, "data"), TaskIDPrefix: "T"},
		Identity:  config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:      config.GateConfig{Mode: config.GateAllManual, OwnerIDs: []string{"u_owner"}},
		Roles:     config.RolesConfig{Default: "assistant"},
		Agents:    map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
		Executor:  config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
	}
	rawStore, err := store.Open(ctx, cfg.Workspace.DataDir, "T", config.GateAllManual, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rawStore.Close() }()

	counted := &countingMenuEngineStore{Repository: rawStore}
	host, err := pluginhost.Load(cfg, sdk.NewRegistry(), builtin.DefaultExecutors(cfg)...)
	if err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(cfg, counted, host)

	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	eng.Menu().Registry().nowFn = func() time.Time { return now }

	var firstAprID string
	for i := 1; i <= 6; i++ {
		apr, reqErr := eng.RequestApproval(ctx, store.ApprovalKindTaskDispatch, "assistant", fmt.Sprintf("Task %d", i), ApprovalPayload{
			Prompt: fmt.Sprintf("run-%d", i),
		}, "dingtalk", "cid_1")
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		if i == 1 {
			firstAprID = apr.ID
		}
	}

	counted.gateReads.Store(0)
	counted.approvalReads.Store(0)
	counted.taskReads.Store(0)
	revBeforeMenu := eng.MenuRevision()

	// 1. Initial /menu populates 3s snapshot cache.
	res1, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-cache-1",
		Channel: "dingtalk",
		ActorID: "u_owner",
		Text:    "/menu",
	})
	if err != nil || res1.MenuCard == nil {
		t.Fatalf("/menu #1 failed: %v", err)
	}
	if counted.gateReads.Load() != 1 || counted.approvalReads.Load() != 1 || counted.taskReads.Load() != 1 {
		t.Fatalf("expected 1 store snapshot read on cold cache, got gate=%d apr=%d task=%d",
			counted.gateReads.Load(), counted.approvalReads.Load(), counted.taskReads.Load())
	}

	// 2. Within 3s (+1s), /menu 2 hits snapshot cache with zero extra store reads and unchanged revision.
	now = now.Add(1 * time.Second)
	res2, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-cache-2",
		Channel: "dingtalk",
		ActorID: "u_owner",
		Text:    "/menu 2",
	})
	if err != nil || !strings.Contains(res2.Reply, "2/2") {
		t.Fatalf("/menu 2 failed: reply=%q err=%v", res2.Reply, err)
	}
	if counted.gateReads.Load() != 1 || counted.approvalReads.Load() != 1 || counted.taskReads.Load() != 1 {
		t.Fatalf("expected 3s snapshot cache hit on /menu 2, got gate=%d apr=%d task=%d",
			counted.gateReads.Load(), counted.approvalReads.Load(), counted.taskReads.Load())
	}
	if eng.MenuRevision() != revBeforeMenu {
		t.Fatalf("expected revision unchanged during read-only /menu calls, got %d != %d", eng.MenuRevision(), revBeforeMenu)
	}

	// 3. After >3s (+3s), cache expires naturally and refreshes from store.
	now = now.Add(3 * time.Second)
	if _, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-cache-3",
		Channel: "dingtalk",
		ActorID: "u_owner",
		Text:    "/menu",
	}); err != nil {
		t.Fatalf("/menu after 3s expiry failed: %v", err)
	}
	if counted.approvalReads.Load() != 2 || counted.taskReads.Load() != 2 {
		t.Fatalf("expected snapshot refresh after 3s TTL expiry, got apr=%d task=%d", counted.approvalReads.Load(), counted.taskReads.Load())
	}

	// 4. Gate transition (/gate AUTO) immediately bumps monotonic revision and invalidates snapshot within 0s!
	prevRev := eng.MenuRevision()
	if _, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-gate-auto",
		Channel: "dingtalk",
		ActorID: "u_owner",
		Text:    "/gate AUTO",
	}); err != nil {
		t.Fatalf("/gate AUTO failed: %v", err)
	}
	if eng.MenuRevision() <= prevRev {
		t.Fatalf("expected monotonic MenuRevision bump on /gate AUTO, prev=%d cur=%d", prevRev, eng.MenuRevision())
	}
	resAfterGate, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-cache-after-gate",
		Channel: "dingtalk",
		ActorID: "u_owner",
		Text:    "/menu",
	})
	if err != nil || !strings.Contains(resAfterGate.MenuCard.Markdown, "**Gate**: AUTO") {
		t.Fatalf("expected immediate fresh Gate=AUTO after invalidation, got md=%q err=%v", resAfterGate.MenuCard.Markdown, err)
	}

	// 5. Radar transition (/radar OFF) immediately bumps monotonic revision and invalidates snapshot!
	prevRev = eng.MenuRevision()
	if _, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-radar-off",
		Channel: "dingtalk",
		ActorID: "u_owner",
		Text:    "/radar OFF",
	}); err != nil {
		t.Fatalf("/radar OFF failed: %v", err)
	}
	if eng.MenuRevision() <= prevRev {
		t.Fatalf("expected monotonic MenuRevision bump on /radar OFF, prev=%d cur=%d", prevRev, eng.MenuRevision())
	}
	resAfterRadar, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-cache-after-radar",
		Channel: "dingtalk",
		ActorID: "u_owner",
		Text:    "/menu",
	})
	if err != nil || !strings.Contains(resAfterRadar.MenuCard.Markdown, "**Radar**: OFF") {
		t.Fatalf("expected immediate fresh Radar=OFF after invalidation, got md=%q err=%v", resAfterRadar.MenuCard.Markdown, err)
	}

	// 6. Approval state transition (HandleAction) immediately bumps monotonic revision and invalidates snapshot!
	prevRev = eng.MenuRevision()
	if _, err := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID: firstAprID,
		Action:     "approve",
		ActorID:    "u_owner",
		Channel:    "dingtalk",
		ThreadID:   "cid_1",
	}); err != nil {
		t.Fatalf("HandleAction approve failed: %v", err)
	}
	if eng.MenuRevision() <= prevRev {
		t.Fatalf("expected monotonic MenuRevision bump on approval transition, prev=%d cur=%d", prevRev, eng.MenuRevision())
	}
	resAfterApr, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-cache-after-apr",
		Channel: "dingtalk",
		ActorID: "u_owner",
		Text:    "/menu",
	})
	if err != nil || !strings.Contains(resAfterApr.MenuCard.Markdown, "**Pending Approvals**: 5") {
		t.Fatalf("expected immediate fresh Pending Approvals: 5 after HandleAction, got md=%q err=%v", resAfterApr.MenuCard.Markdown, err)
	}
}

type stubStreamStatusChannel struct {
	stubMenuHealthChannel
	connected atomic.Bool
}

func (c *stubStreamStatusChannel) IsStreamConnected() bool {
	return c.connected.Load()
}

func (c *stubStreamStatusChannel) ChannelCapabilities() sdk.ChannelCapabilities {
	return sdk.ChannelCapabilities{SupportsStreamStatus: true}
}

type fakeMenuDraftChannel struct {
	mu           sync.Mutex
	sentThreads  []string
	sentTexts    []string
	updatedCards []sdk.ActionOutcome
}

func (f *fakeMenuDraftChannel) Name() string { return "dingtalk" }
func (f *fakeMenuDraftChannel) Send(_ context.Context, threadID, text string, _ map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sentThreads = append(f.sentThreads, threadID)
	f.sentTexts = append(f.sentTexts, text)
	return nil
}
func (f *fakeMenuDraftChannel) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: "dingtalk", Kind: string(sdk.PluginKindChannel), State: sdk.HealthHealthy}
}
func (f *fakeMenuDraftChannel) SendApprovalCard(_ context.Context, _ string, _ sdk.ApprovalCard) (string, error) {
	return "biz_menu_draft_1", nil
}
func (f *fakeMenuDraftChannel) UpdateCallbackCard(_ context.Context, _ string, outcome sdk.ActionOutcome, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updatedCards = append(f.updatedCards, outcome)
	return nil
}
func (f *fakeMenuDraftChannel) ChannelCapabilities() sdk.ChannelCapabilities {
	return sdk.ChannelCapabilities{SupportsInteractiveCards: true}
}

func TestMenuSWRHealthSnapshotStreamDisconnectedAndZeroSubprocessBlocking(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{DataDir: filepath.Join(ws, "data"), TaskIDPrefix: "T"},
		Identity:  config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:      config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"u_owner"}},
		Roles:     config.RolesConfig{Default: "assistant"},
		Agents:    map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
		Executor:  config.ExecutorConfig{Type: "echo"},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	eng := NewEngine(cfg, st, nil)

	// 1. Slow channel (5s Health delay) MUST NOT block `/menu` rendering (zero synchronous subprocess blocking).
	slowCh := &stubMenuHealthChannel{
		name:   "feishu",
		state:  sdk.HealthDanger,
		detail: "lark-cli binary not found",
		delay:  5 * time.Second,
	}
	start := time.Now()
	resSlow, err := eng.HandleEvent(WithSourceChannel(ctx, slowCh), sdk.Event{
		ID:      "ev-hlth-slow-swr",
		Channel: "feishu",
		ActorID: "u_owner",
		Text:    "/menu",
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed > 300*time.Millisecond {
		t.Fatalf("expected zero subprocess blocking on /menu, took %v", elapsed)
	}
	if resSlow.MenuCard == nil {
		t.Fatal("expected non-nil MenuCard")
	}

	// 2. Background SWR refresh populates warning snapshot (with secret redaction); `/menu` renders top `⚠️` banner.
	warnCh := &stubMenuHealthChannel{
		name:   "dingtalk",
		state:  sdk.HealthWarning,
		detail: "foreign_consumer_on_bus (pid=9876, token=sk-secret-token-123456)",
	}
	eng.RefreshMenuHealth(ctx, warnCh)
	resWarn, err := eng.HandleEvent(WithSourceChannel(ctx, warnCh), sdk.Event{
		ID:      "ev-hlth-warn-swr",
		Channel: "dingtalk",
		ActorID: "u_owner",
		Text:    "/menu",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(resWarn.MenuCard.Markdown, "> ⚠️ **Channel Notice**: foreign_consumer_on_bus (pid=9876") {
		t.Fatalf("expected SWR warning Channel Notice at top of Markdown, got:\n%s", resWarn.MenuCard.Markdown)
	}
	if strings.Contains(resWarn.MenuCard.Markdown, "sk-secret-token-123456") {
		t.Fatalf("expected secret redacted from Channel Notice, got:\n%s", resWarn.MenuCard.Markdown)
	}

	// 3. StreamStatusChannel disconnected -> renders top `⚠️` degraded banner even when SWR health snapshot is healthy!
	streamCh := &stubStreamStatusChannel{
		stubMenuHealthChannel: stubMenuHealthChannel{name: "dingtalk", state: sdk.HealthHealthy, detail: "dws ready"},
	}
	streamCh.connected.Store(false)
	eng.RefreshMenuHealth(ctx, streamCh)
	resDisc, err := eng.HandleEvent(WithSourceChannel(ctx, streamCh), sdk.Event{
		ID:      "ev-hlth-stream-disc",
		Channel: "dingtalk",
		ActorID: "u_owner",
		Text:    "/menu",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(resDisc.MenuCard.Markdown, "> ⚠️ **Channel Notice**: stream disconnected") {
		t.Fatalf("expected stream disconnected warning banner at top, got:\n%s", resDisc.MenuCard.Markdown)
	}

	// 4. StreamStatusChannel connected + healthy SWR snapshot -> no Channel Notice banner.
	streamCh.connected.Store(true)
	resOK, err := eng.HandleEvent(WithSourceChannel(ctx, streamCh), sdk.Event{
		ID:      "ev-hlth-stream-ok",
		Channel: "dingtalk",
		ActorID: "u_owner",
		Text:    "/menu",
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(resOK.MenuCard.Markdown, "Channel Notice") {
		t.Fatalf("unexpected Channel Notice when stream connected & SWR healthy: %s", resOK.MenuCard.Markdown)
	}
}

func TestMenuExpiredAndPostRestartRecoveryAndRedactedCallbackError(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{DataDir: filepath.Join(ws, "data"), TaskIDPrefix: "T"},
		Identity:  config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:      config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"u_owner"}},
		Roles:     config.RolesConfig{Default: "assistant"},
		Agents:    map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
		Executor:  config.ExecutorConfig{Type: "echo"},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	eng := NewEngine(cfg, st, nil)

	// 1. Expired/post-restart mnu_* token produces recovery MenuCard with `🔄 刷新菜单` button!
	resExpired, expErr := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-menu-expired-1",
		Channel:  "dingtalk",
		ActorID:  "u_owner",
		ThreadID: "dm:u_owner",
		Kind:     "card",
		Metadata: map[string]string{
			sdk.MetaKeyMenuIntentID: "mnu_deadbeef1234",
		},
	})
	if !errors.Is(expErr, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for expired mnu_* token, got %v", expErr)
	}
	if resExpired.MenuCard == nil || len(resExpired.MenuCard.Buttons) != 1 || resExpired.MenuCard.Buttons[0].Label != "🔄 刷新菜单" {
		t.Fatalf("expected in-place recovery MenuCard with 🔄 刷新菜单 button, got %+v", resExpired.MenuCard)
	}
	if !strings.Contains(resExpired.MenuCard.Markdown, "菜单已过期") {
		t.Fatalf("expected expired menu prompt in Markdown, got %s", resExpired.MenuCard.Markdown)
	}

	// Clicking the recovery button reloads the live `/menu` page cleanly.
	refreshTok := resExpired.MenuCard.Buttons[0].IntentID
	resReloaded, reloadErr := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-menu-reload-1",
		Channel:  "dingtalk",
		ActorID:  "u_owner",
		ThreadID: "dm:u_owner",
		Kind:     "card",
		Metadata: map[string]string{
			sdk.MetaKeyMenuIntentID: refreshTok,
		},
	})
	if reloadErr != nil || resReloaded.MenuCard == nil || !strings.Contains(resReloaded.MenuCard.Title, "Control Menu") {
		t.Fatalf("expected recovery refresh button to restore live /menu, got res=%+v err=%v", resReloaded, reloadErr)
	}

	// 2. Callback execution error surfaces redacted reason onto the returned MenuCard status area.
	badTok := eng.Menu().Registry().Register(MenuIntent{
		Kind:  MenuIntentApprove,
		Page:  1,
		Value: "T-APR-MISSING-sk-secret-999999",
	})
	resFail, failErr := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-menu-fail-1",
		Channel:  "dingtalk",
		ActorID:  "u_owner",
		ThreadID: "dm:u_owner",
		Kind:     "card",
		Metadata: map[string]string{
			sdk.MetaKeyMenuIntentID: badTok,
		},
	})
	if failErr == nil || resFail.MenuCard == nil {
		t.Fatalf("expected error + status MenuCard on failed callback, got res=%+v err=%v", resFail, failErr)
	}
	if !strings.Contains(resFail.MenuCard.Markdown, "⚠️ **Action Failed**:") {
		t.Fatalf("expected Action Failed banner on MenuCard, got:\n%s", resFail.MenuCard.Markdown)
	}
	if strings.Contains(resFail.MenuCard.Markdown, "sk-secret-999999") {
		t.Fatalf("expected secret token redacted on MenuCard failure banner, got:\n%s", resFail.MenuCard.Markdown)
	}
}

func TestMenuExpandedFlowsPreviewConfirmSchedulesControlsAndAgentModes(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{DataDir: filepath.Join(ws, "data"), TaskIDPrefix: "T"},
		Identity:  config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:      config.GateConfig{Mode: config.GateAllManual, OwnerIDs: []string{"u_owner"}},
		Roles:     config.RolesConfig{Default: "assistant"},
		Agents: map[string]config.AgentConfig{
			"assistant": {RoutePrefix: "/ask", AdmissionMode: config.AdmissionModeAuto},
		},
		Executor: config.ExecutorConfig{Type: "echo"},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, "T", config.GateAllManual, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	draftCh := &fakeMenuDraftChannel{}
	reg := sdk.NewRegistry()
	_ = reg.RegisterChannel(draftCh)
	for _, ex := range builtin.DefaultExecutors(cfg) {
		_ = reg.RegisterExecutor(ex)
	}
	host, err := pluginhost.Load(cfg, reg)
	if err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(cfg, st, host)

	// Seed draft_reply approval and pending scheduled action.
	apr, err := eng.RequestApproval(ctx, store.ApprovalKindDraftReply, "assistant", "Check latency spike", ApprovalPayload{
		SourceKind:   sdk.SourceKindIMGroup,
		SourceChatID: "cid_src_1",
		DraftReply:   "initial proposed draft",
	}, "dingtalk", "dm:u_owner")
	if err != nil {
		t.Fatal(err)
	}
	sched, err := st.CreateScheduledAction(ctx, store.ScheduledAction{
		TargetAgent: "assistant",
		Channel:     "dingtalk",
		ThreadID:    "cid_src_1",
		Prompt:      "follow up on deployment",
		RunAt:       time.Now().UTC().Add(1 * time.Hour).Format(time.RFC3339),
		CreatedBy:   "u_owner",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Root menu -> open Preview #1 -> InputField prefilled & Confirm Send passes edited_draft_reply!
	rootRes, err := eng.HandleEvent(ctx, sdk.Event{ID: "ev-exp-root", Channel: "dingtalk", ActorID: "u_owner", Text: "/menu"})
	if err != nil || rootRes.MenuCard == nil {
		t.Fatalf("/menu failed: %v", err)
	}
	var previewAprTok, controlsTok, schedulesTok string
	for _, b := range rootRes.MenuCard.Buttons {
		switch b.Label {
		case "Preview #1":
			previewAprTok = b.IntentID
		case "Controls & Agents":
			controlsTok = b.IntentID
		case "Schedules":
			schedulesTok = b.IntentID
		}
	}
	if previewAprTok == "" || controlsTok == "" || schedulesTok == "" {
		t.Fatalf("missing expanded menu buttons: %+v", rootRes.MenuCard.Buttons)
	}

	prevRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID: "ev-exp-prev-apr", Channel: "dingtalk", ActorID: "u_owner", Kind: "card",
		Metadata: map[string]string{sdk.MetaKeyMenuIntentID: previewAprTok},
	})
	if err != nil || prevRes.MenuCard == nil || prevRes.MenuCard.InputField == nil || prevRes.MenuCard.InputField.DefaultValue != "initial proposed draft" {
		t.Fatalf("expected approval preview with prefilled InputField, got %+v err=%v", prevRes.MenuCard, err)
	}
	var confirmSendTok string
	for _, b := range prevRes.MenuCard.Buttons {
		if b.Label == "Confirm Send" && b.CollectInput {
			confirmSendTok = b.IntentID
		}
	}
	if confirmSendTok == "" {
		t.Fatalf("expected Confirm Send button with CollectInput=true, got %+v", prevRes.MenuCard.Buttons)
	}

	if _, err := eng.HandleEvent(ctx, sdk.Event{
		ID: "ev-exp-confirm-apr", Channel: "dingtalk", ActorID: "u_owner", Kind: "card",
		Metadata: map[string]string{
			sdk.MetaKeyMenuIntentID:     confirmSendTok,
			sdk.MetaKeyEditedDraftReply: "edited inline reply via A2UI TextField",
		},
	}); err != nil {
		t.Fatalf("confirm send failed: %v", err)
	}
	draftCh.mu.Lock()
	gotTexts := append([]string(nil), draftCh.sentTexts...)
	draftCh.mu.Unlock()
	if len(gotTexts) != 1 || !strings.Contains(gotTexts[0], "edited inline reply via A2UI TextField") {
		t.Fatalf("expected edited inline draft delivered, got %+v", gotTexts)
	}

	// 2. Schedules subpage -> Preview -> Confirm Cancel!
	schedRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID: "ev-exp-sched-list", Channel: "dingtalk", ActorID: "u_owner", Kind: "card",
		Metadata: map[string]string{sdk.MetaKeyMenuIntentID: schedulesTok},
	})
	if err != nil || schedRes.MenuCard == nil || !strings.Contains(schedRes.MenuCard.Markdown, sched.ID) {
		t.Fatalf("expected schedule %s listed on Schedules subpage, got %+v err=%v", sched.ID, schedRes.MenuCard, err)
	}
	var cancelPrevTok string
	for _, b := range schedRes.MenuCard.Buttons {
		if b.Label == "Cancel "+sched.ID {
			cancelPrevTok = b.IntentID
		}
	}
	if cancelPrevTok == "" {
		t.Fatalf("expected Cancel %s button, got %+v", sched.ID, schedRes.MenuCard.Buttons)
	}
	schedPrevRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID: "ev-exp-sched-prev", Channel: "dingtalk", ActorID: "u_owner", Kind: "card",
		Metadata: map[string]string{sdk.MetaKeyMenuIntentID: cancelPrevTok},
	})
	if err != nil || schedPrevRes.MenuCard == nil {
		t.Fatalf("schedule cancel preview failed: %v", err)
	}
	var cancelConfirmTok string
	for _, b := range schedPrevRes.MenuCard.Buttons {
		if b.Label == "Confirm Cancel "+sched.ID {
			cancelConfirmTok = b.IntentID
		}
	}
	if cancelConfirmTok == "" {
		t.Fatalf("expected Confirm Cancel %s button, got %+v", sched.ID, schedPrevRes.MenuCard.Buttons)
	}
	if _, err := eng.HandleEvent(ctx, sdk.Event{
		ID: "ev-exp-sched-confirm", Channel: "dingtalk", ActorID: "u_owner", Kind: "card",
		Metadata: map[string]string{sdk.MetaKeyMenuIntentID: cancelConfirmTok},
	}); err != nil {
		t.Fatalf("schedule cancel confirm failed: %v", err)
	}
	updatedSched, _ := st.GetScheduledAction(ctx, sched.ID)
	if updatedSched.Status != store.ScheduledActionStatusCancelled {
		t.Fatalf("expected scheduled action cancelled, got %s", updatedSched.Status)
	}

	// 3. Controls & Agents subpage -> 3-state Gate (AUTO_LOW_RISK) & per-agent observe/active toggle!
	ctrlRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID: "ev-exp-ctrl", Channel: "dingtalk", ActorID: "u_owner", Kind: "card",
		Metadata: map[string]string{sdk.MetaKeyMenuIntentID: controlsTok},
	})
	if err != nil || ctrlRes.MenuCard == nil {
		t.Fatalf("controls subpage failed: %v", err)
	}
	var gateLowTok, agentObsTok string
	for _, b := range ctrlRes.MenuCard.Buttons {
		if b.Label == "Set Gate: AUTO_LOW_RISK" {
			gateLowTok = b.IntentID
		}
		if b.Label == "assistant -> observe" {
			agentObsTok = b.IntentID
		}
	}
	if gateLowTok == "" || agentObsTok == "" {
		t.Fatalf("missing 3-state gate or agent toggle buttons: %+v", ctrlRes.MenuCard.Buttons)
	}
	// Step 1 -> Step 2 for Gate AUTO_LOW_RISK
	gPrev, err := eng.HandleEvent(ctx, sdk.Event{
		ID: "ev-exp-g-prev", Channel: "dingtalk", ActorID: "u_owner", Kind: "card",
		Metadata: map[string]string{sdk.MetaKeyMenuIntentID: gateLowTok},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.HandleEvent(ctx, sdk.Event{
		ID: "ev-exp-g-conf", Channel: "dingtalk", ActorID: "u_owner", Kind: "card",
		Metadata: map[string]string{sdk.MetaKeyMenuIntentID: gPrev.MenuCard.Buttons[0].IntentID},
	}); err != nil {
		t.Fatal(err)
	}
	gs, _ := st.GetGateState(ctx)
	if gs.Mode != config.GateAutoLowRisk {
		t.Fatalf("expected GateMode=AUTO_LOW_RISK, got %s", gs.Mode)
	}

	// Step 1 -> Step 2 for assistant -> observe
	aPrev, err := eng.HandleEvent(ctx, sdk.Event{
		ID: "ev-exp-a-prev", Channel: "dingtalk", ActorID: "u_owner", Kind: "card",
		Metadata: map[string]string{sdk.MetaKeyMenuIntentID: agentObsTok},
	})
	if err != nil {
		t.Fatal(err)
	}
	aConfRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID: "ev-exp-a-conf", Channel: "dingtalk", ActorID: "u_owner", Kind: "card",
		Metadata: map[string]string{sdk.MetaKeyMenuIntentID: aPrev.MenuCard.Buttons[0].IntentID},
	})
	if err != nil {
		t.Fatal(err)
	}
	obsEvRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID: "ev-exp-obs-run", Channel: "dingtalk", ActorID: "u_owner", Text: "/ask ping",
	})
	if err != nil || obsEvRes.Status != "observe_shadow" {
		t.Fatalf("expected assistant in observe_shadow after toggle, got status=%s err=%v", obsEvRes.Status, err)
	}

	// Toggle back assistant -> active (persisted across NewEngine restart too!)
	engRestarted := NewEngine(cfg, st, host)
	if mode := engRestarted.resolveAgentAdmissionMode("assistant"); mode != config.AdmissionModeObserve {
		t.Fatalf("expected persisted observe mode after restart, got %s", mode)
	}
	var agentActTok string
	for _, b := range aConfRes.MenuCard.Buttons {
		if b.Label == "assistant -> active" {
			agentActTok = b.IntentID
		}
	}
	if agentActTok == "" {
		t.Fatalf("expected assistant -> active button after switching to observe, got %+v", aConfRes.MenuCard.Buttons)
	}
	aPrev2, _ := eng.HandleEvent(ctx, sdk.Event{
		ID: "ev-exp-a2-prev", Channel: "dingtalk", ActorID: "u_owner", Kind: "card",
		Metadata: map[string]string{sdk.MetaKeyMenuIntentID: agentActTok},
	})
	if _, err := eng.HandleEvent(ctx, sdk.Event{
		ID: "ev-exp-a2-conf", Channel: "dingtalk", ActorID: "u_owner", Kind: "card",
		Metadata: map[string]string{sdk.MetaKeyMenuIntentID: aPrev2.MenuCard.Buttons[0].IntentID},
	}); err != nil {
		t.Fatal(err)
	}
	actEvRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID: "ev-exp-act-run", Channel: "dingtalk", ActorID: "u_owner", Text: "/ask ping again",
	})
	if err != nil || actEvRes.Status != "ok" {
		t.Fatalf("expected assistant active after toggle back, got status=%s err=%v", actEvRes.Status, err)
	}
	_ = apr
}

func TestIMControlCommandsApproveRejectReplyAndDMQuoteQuickApproval(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{DataDir: filepath.Join(ws, "data"), TaskIDPrefix: "T"},
		Identity:  config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:      config.GateConfig{Mode: config.GateAllManual, OwnerIDs: []string{"u_owner"}},
		Roles:     config.RolesConfig{Default: "assistant"},
		Agents:    map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
		Executor:  config.ExecutorConfig{Type: "echo"},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, "T", config.GateAllManual, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	draftCh := &fakeMenuDraftChannel{}
	reg := sdk.NewRegistry()
	_ = reg.RegisterChannel(draftCh)
	for _, ex := range builtin.DefaultExecutors(cfg) {
		_ = reg.RegisterExecutor(ex)
	}
	host, err := pluginhost.Load(cfg, reg)
	if err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(cfg, st, host)

	aprTask, _ := eng.RequestApproval(ctx, store.ApprovalKindTaskDispatch, "assistant", "Deploy patch", ApprovalPayload{Prompt: "deploy patch"}, "dingtalk", "dm:u_owner")
	aprReject, _ := eng.RequestApproval(ctx, store.ApprovalKindTaskDispatch, "assistant", "Drop table", ApprovalPayload{Prompt: "drop"}, "dingtalk", "dm:u_owner")
	aprReply, _ := eng.RequestApproval(ctx, store.ApprovalKindDraftReply, "assistant", "Answer group", ApprovalPayload{
		SourceKind:   sdk.SourceKindIMGroup,
		SourceChatID: "cid_grp_1",
		DraftReply:   "original draft",
	}, "dingtalk", "dm:u_owner")
	aprQuoteApprove, _ := eng.RequestApproval(ctx, store.ApprovalKindDraftReply, "assistant", "Quote approve", ApprovalPayload{
		SourceKind:   sdk.SourceKindIMGroup,
		SourceChatID: "cid_grp_2",
		DraftReply:   "quote-approved reply",
	}, "dingtalk", "dm:u_owner")
	aprQuoteReject, _ := eng.RequestApproval(ctx, store.ApprovalKindTaskDispatch, "assistant", "Quote reject", ApprovalPayload{Prompt: "noop"}, "dingtalk", "dm:u_owner")

	// 1. Non-owner /approve must be rejected with ErrUnauthorized.
	if _, err := eng.HandleEvent(ctx, sdk.Event{
		ID: "ev-im-unauth", Channel: "dingtalk", ActorID: "u_intruder", Text: "/approve " + aprTask.ID,
	}); !errors.Is(err, errcode.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for non-owner /approve, got %v", err)
	}

	// 2. Owner /approve <APR-ID> approves & dispatches task_dispatch approval.
	resApr, err := eng.HandleEvent(ctx, sdk.Event{
		ID: "ev-im-apr", Channel: "dingtalk", ActorID: "u_owner", Text: "/approve " + aprTask.ID,
	})
	if err != nil || !strings.Contains(resApr.Reply, "approved") {
		t.Fatalf("expected /approve success, got res=%+v err=%v", resApr, err)
	}
	gotApr, _ := st.GetApproval(ctx, aprTask.ID)
	if gotApr.Status != store.ApprovalApproved {
		t.Fatalf("expected %s approved, got %s", aprTask.ID, gotApr.Status)
	}

	// 3. Owner /reject <APR-ID> rejects approval.
	resRej, err := eng.HandleEvent(ctx, sdk.Event{
		ID: "ev-im-rej", Channel: "dingtalk", ActorID: "u_owner", Text: "/reject " + aprReject.ID + " risky",
	})
	if err != nil || !strings.Contains(resRej.Reply, "rejected") {
		t.Fatalf("expected /reject success, got res=%+v err=%v", resRej, err)
	}
	gotRej, _ := st.GetApproval(ctx, aprReject.ID)
	if gotRej.Status != store.ApprovalRejected {
		t.Fatalf("expected %s rejected, got %s", aprReject.ID, gotRej.Status)
	}

	// 4. Owner /reply <APR-ID> <text> sends edited draft reply to source thread.
	resRep, err := eng.HandleEvent(ctx, sdk.Event{
		ID: "ev-im-reply", Channel: "dingtalk", ActorID: "u_owner", Text: "/reply " + aprReply.ID + " Fixed in v2.1",
	})
	if err != nil || !strings.Contains(resRep.Reply, "sent") {
		t.Fatalf("expected /reply success, got res=%+v err=%v", resRep, err)
	}

	// 5. DM quote quick-approval ("通过") & quick-rejection ("拒绝").
	resQApr, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-dm-q-apr",
		Channel:  "dingtalk",
		ActorID:  "u_owner",
		ThreadID: "dm:u_owner",
		Text:     "通过",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:   sdk.ChatTypeDirect,
			sdk.MetaKeyQuotedText: "Draft Reply Confirmation | " + aprQuoteApprove.ID,
		},
	})
	if err != nil || !strings.Contains(resQApr.Reply, "sent") {
		t.Fatalf("expected DM quote quick-approval success, got res=%+v err=%v", resQApr, err)
	}
	gotQApr, _ := st.GetApproval(ctx, aprQuoteApprove.ID)
	if gotQApr.Status != store.ApprovalApproved {
		t.Fatalf("expected %s approved via DM quote, got %s", aprQuoteApprove.ID, gotQApr.Status)
	}

	resQRej, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-dm-q-rej",
		Channel:  "dingtalk",
		ActorID:  "u_owner",
		ThreadID: "dm:u_owner",
		Text:     "拒绝",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:   sdk.ChatTypeDirect,
			sdk.MetaKeyQuotedText: "Approval Required | " + aprQuoteReject.ID,
		},
	})
	if err != nil || !strings.Contains(resQRej.Reply, "rejected") {
		t.Fatalf("expected DM quote quick-rejection success, got res=%+v err=%v", resQRej, err)
	}
	gotQRej, _ := st.GetApproval(ctx, aprQuoteReject.ID)
	if gotQRej.Status != store.ApprovalRejected {
		t.Fatalf("expected %s rejected via DM quote, got %s", aprQuoteReject.ID, gotQRej.Status)
	}

	// 6. Normal DM quote without approval ID is NOT treated as an approval command.
	if route := eng.RouteEvent(sdk.Event{
		Channel:  "dingtalk",
		ActorID:  "u_owner",
		ThreadID: "dm:u_owner",
		Text:     "好的",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:   sdk.ChatTypeDirect,
			sdk.MetaKeyQuotedText: "Normal assistant answer without approval reference",
		},
	}); route.Mode == intake.RouteModeControl {
		t.Fatalf("expected non-approval DM quote NOT routed as control, got %+v", route)
	}
}

func TestPerAgentAutoReplyRuntimeOverrideSlashAndMenuToggle(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	falseVal := false
	cfg := &config.Config{
		Preset: config.PresetTeam,
		Workspace: config.WorkspaceConfig{
			DataDir:      filepath.Join(ws, "data"),
			TaskIDPrefix: "T",
		},
		Gate:  config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"u_owner"}, OwnerDMThreadID: "dm:u_owner"},
		Roles: config.RolesConfig{Default: "triage"},
		Agents: map[string]config.AgentConfig{
			"triage": {Description: "Triage", RoutePrefix: "/triage", AutoReply: &falseVal},
		},
		Executor: config.ExecutorConfig{Type: "echo"},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	host, err := pluginhost.Load(cfg, sdk.NewRegistry(), builtin.DefaultExecutors(cfg)...)
	if err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(cfg, st, host)

	// 1. Unauthorized user cannot mutate /autoreply.
	if _, err := eng.HandleEvent(ctx, sdk.Event{
		ID: "ev-ar-unauth", Channel: "dingtalk", ActorID: "u_other", ThreadID: "dm:u_other", Text: "/autoreply triage on",
	}); !errors.Is(err, errcode.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for non-owner /autoreply, got %v", err)
	}

	// 2. Owner enables auto_reply via /autoreply triage on -> radar stops intercepting, async auto-reply allowed.
	resOn, err := eng.HandleEvent(ctx, sdk.Event{
		ID: "ev-ar-on", Channel: "dingtalk", ActorID: "u_owner", ThreadID: "dm:u_owner", Text: "/autoreply triage on",
	})
	if err != nil || !strings.Contains(resOn.Reply, "auto_reply set to true") {
		t.Fatalf("expected /autoreply triage on to succeed, res=%+v err=%v", resOn, err)
	}

	groupEv := sdk.Event{
		Channel: "dingtalk", ActorID: "u_colleague", ThreadID: "cid_grp",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	}
	gateDMDraft := store.GateState{Mode: config.GateAuto, RadarMode: store.RadarModeDMDraft}
	if eng.Radar().ShouldInterceptIntoDMDraft(groupEv, intake.RouteResult{AgentName: "triage"}, gateDMDraft, nil) {
		t.Fatal("expected ShouldInterceptIntoDMDraft=false when runtime auto_reply override is true")
	}
	if !eng.Radar().ShouldAutoReplyAsyncCompletion("triage", gateDMDraft, "cid_grp", sdk.SourceKindIMGroup, "") {
		t.Fatal("expected ShouldAutoReplyAsyncCompletion=true when runtime auto_reply override is true")
	}

	// Mandate fingerprint reflects the active runtime override consistently at both compute and verify time.
	fp, ok := eng.router.RouteMandateFingerprint("triage", gateDMDraft)
	if !ok || fp == "" {
		t.Fatal("expected RouteMandateFingerprint for triage")
	}
	ver, verErr := eng.router.VerifyPreSendMandate("triage", gateDMDraft, fp, true)
	if verErr != nil || !ver.OK {
		t.Fatalf("expected VerifyPreSendMandate with runtime override=true to pass, ver=%+v err=%v", ver, verErr)
	}

	// 3. Restart simulation: fresh Engine backed by the same store sees persisted override.
	engRestarted := NewEngine(cfg, st, host)
	if allowed, explicit, src := engRestarted.Radar().ResolveAgentAutoReplyPolicy(ctx, "triage"); !explicit || !allowed || src != "override" {
		t.Fatalf("expected persisted override=true after restart, got allowed=%v explicit=%v src=%s", allowed, explicit, src)
	}
	resStatus, err := engRestarted.HandleEvent(ctx, sdk.Event{
		ID: "ev-ar-status", Channel: "dingtalk", ActorID: "u_owner", ThreadID: "dm:u_owner", Text: "/autoreply status",
	})
	if err != nil || !strings.Contains(resStatus.Reply, "triage=on(override)") {
		t.Fatalf("unexpected /autoreply status reply: res=%+v err=%v", resStatus, err)
	}

	// 4. Controls & Agents menu toggle Preview -> Confirm flips AutoReply from ON -> OFF.
	menuRes, err := engRestarted.HandleEvent(ctx, sdk.Event{
		ID: "ev-ar-menu", Channel: "dingtalk", ActorID: "u_owner", ThreadID: "dm:u_owner", Text: "/menu",
	})
	if err != nil || menuRes.MenuCard == nil {
		t.Fatalf("failed opening /menu: %+v err=%v", menuRes, err)
	}
	var ctrlTok string
	for _, b := range menuRes.MenuCard.Buttons {
		if b.Label == "Controls & Agents" {
			ctrlTok = b.IntentID
		}
	}
	ctrlRes, err := engRestarted.HandleEvent(ctx, sdk.Event{
		ID: "ev-ar-ctrl", Channel: "dingtalk", ActorID: "u_owner", Kind: "card",
		Metadata: map[string]string{sdk.MetaKeyMenuIntentID: ctrlTok},
	})
	if err != nil || ctrlRes.MenuCard == nil {
		t.Fatalf("failed opening Controls & Agents: %v", err)
	}
	var arToggleTok string
	for _, b := range ctrlRes.MenuCard.Buttons {
		if b.Label == "triage AutoReply -> OFF" {
			arToggleTok = b.IntentID
		}
	}
	if arToggleTok == "" {
		t.Fatalf("expected 'triage AutoReply -> OFF' button in Controls & Agents, got %+v", ctrlRes.MenuCard.Buttons)
	}
	prevRes, err := engRestarted.HandleEvent(ctx, sdk.Event{
		ID: "ev-ar-prev", Channel: "dingtalk", ActorID: "u_owner", Kind: "card",
		Metadata: map[string]string{sdk.MetaKeyMenuIntentID: arToggleTok},
	})
	if err != nil || prevRes.MenuCard == nil || !strings.Contains(prevRes.MenuCard.Markdown, "`ON` (override) -> `OFF`") {
		t.Fatalf("unexpected preview card: res=%+v err=%v", prevRes, err)
	}
	confRes, err := engRestarted.HandleEvent(ctx, sdk.Event{
		ID: "ev-ar-conf", Channel: "dingtalk", ActorID: "u_owner", Kind: "card",
		Metadata: map[string]string{sdk.MetaKeyMenuIntentID: prevRes.MenuCard.Buttons[0].IntentID},
	})
	if err != nil || confRes.MenuCard == nil {
		t.Fatalf("failed confirming AutoReply toggle: %v", err)
	}
	if allowed, explicit, _ := engRestarted.Radar().ResolveAgentAutoReplyPolicy(ctx, "triage"); !explicit || allowed {
		t.Fatalf("expected override=false after menu confirm, got allowed=%v explicit=%v", allowed, explicit)
	}

	// 5. /autoreply triage reset restores config default (false from config.yaml).
	resReset, err := engRestarted.HandleEvent(ctx, sdk.Event{
		ID: "ev-ar-reset", Channel: "dingtalk", ActorID: "u_owner", ThreadID: "dm:u_owner", Text: "/autoreply triage reset",
	})
	if err != nil || !strings.Contains(resReset.Reply, "inherit(config)") {
		t.Fatalf("expected reset reply, got res=%+v err=%v", resReset, err)
	}
	if allowed, explicit, src := engRestarted.Radar().ResolveAgentAutoReplyPolicy(ctx, "triage"); !explicit || allowed || src != "config" {
		t.Fatalf("expected fallback to config false after reset, got allowed=%v explicit=%v src=%s", allowed, explicit, src)
	}
}
