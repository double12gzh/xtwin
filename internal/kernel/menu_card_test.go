package kernel

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/builtin"
	"github.com/double12gzh/xtwin/internal/config"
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
	if route.Mode != RouteModeControl || route.Action != ControlMenu {
		t.Fatalf("expected /menu routed to ControlMenu, got %+v", route)
	}
	if lane := ClassifyEventLane(eng.Router(), sdk.Event{Text: "/menu"}); lane != LaneControlRO {
		t.Fatalf("expected /menu classified as LaneControlRO, got %s", lane)
	}
	if lane := ClassifyEventLane(eng.Router(), sdk.Event{Kind: "card", Metadata: map[string]string{"menu_intent_id": "mnu_abcdef123456"}}); lane != LaneInteractive {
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
			"menu_intent_id": page2Token,
			"page":           "99",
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
			"menu_intent_id": gateAutoToken,
			"gate_mode":      "ALL_MANUAL",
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
			"menu_intent_id": radarOffToken,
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
			"menu_intent_id": approveFirstToken,
			"approval_id":    secondAprID,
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
	eng.ensureMenuRegistry().nowFn = func() time.Time { return now }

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
	if err != nil || !strings.Contains(resAfterGate.MenuCard.Markdown, "**Gate**: `AUTO`") {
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
	if err != nil || !strings.Contains(resAfterRadar.MenuCard.Markdown, "**Radar**: `OFF`") {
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

func TestMenuChannelHealthWarningAndDangerBannerWithTimeout(t *testing.T) {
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

	// 1. Healthy channel -> no warning banner.
	healthyCh := &stubMenuHealthChannel{name: "dingtalk", state: sdk.HealthHealthy, detail: "dws ready"}
	resOK, err := eng.HandleEvent(WithSourceChannel(ctx, healthyCh), sdk.Event{
		ID:      "ev-hlth-ok",
		Channel: "dingtalk",
		ActorID: "u_owner",
		Text:    "/menu",
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(resOK.MenuCard.Markdown, "Channel Notice") {
		t.Fatalf("unexpected Channel Notice on healthy channel: %s", resOK.MenuCard.Markdown)
	}

	// 2. Warning channel (e.g. foreign_consumer_on_bus) -> prepends `> ⚠️ **Channel Notice**: <detail>` at top!
	warnCh := &stubMenuHealthChannel{
		name:   "dingtalk",
		state:  sdk.HealthWarning,
		detail: "foreign_consumer_on_bus (pid=9876, event=user_im_message_receive_at)",
	}
	resWarn, err := eng.HandleEvent(WithSourceChannel(ctx, warnCh), sdk.Event{
		ID:      "ev-hlth-warn",
		Channel: "dingtalk",
		ActorID: "u_owner",
		Text:    "/menu",
	})
	if err != nil {
		t.Fatal(err)
	}
	wantWarnPrefix := "> ⚠️ **Channel Notice**: foreign_consumer_on_bus (pid=9876, event=user_im_message_receive_at)"
	if !strings.HasPrefix(resWarn.MenuCard.Markdown, wantWarnPrefix) {
		t.Fatalf("expected MenuCard.Markdown to start with %q, got:\n%s", wantWarnPrefix, resWarn.MenuCard.Markdown)
	}

	// 3. Danger channel -> prepends `> ⚠️ **Channel Notice**: <detail>`, and enforces <=1.5s timeout on slow Health(ctx)!
	slowCh := &stubMenuHealthChannel{
		name:   "feishu",
		state:  sdk.HealthDanger,
		detail: "lark-cli binary not found",
		delay:  5 * time.Second,
	}
	start := time.Now()
	resSlow, err := eng.HandleEvent(WithSourceChannel(ctx, slowCh), sdk.Event{
		ID:      "ev-hlth-slow",
		Channel: "feishu",
		ActorID: "u_owner",
		Text:    "/menu",
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed > 2500*time.Millisecond {
		t.Fatalf("expected channel Health(ctx) bounded by 1.5s timeout, took %v", elapsed)
	}
	if !strings.HasPrefix(resSlow.MenuCard.Markdown, "> ⚠️ **Channel Notice**:") {
		t.Fatalf("expected timeout fallback Channel Notice at top of Markdown, got:\n%s", resSlow.MenuCard.Markdown)
	}
}
