package kernel_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/adapters/rdpolicy"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type countingIntentClassifier struct {
	mu      sync.Mutex
	calls   int
	verdict intake.IntentClassification
}

func (c *countingIntentClassifier) Enabled() bool { return true }

func (c *countingIntentClassifier) Threshold() float64 { return 0.7 }

func (c *countingIntentClassifier) Classify(_ context.Context, _ string, _ bool) intake.IntentClassification {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	return c.verdict
}

func (c *countingIntentClassifier) ClassifyWithInput(_ context.Context, _ intake.IntentClassifyInput) intake.IntentClassification {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	return c.verdict
}

func (c *countingIntentClassifier) CallCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

type subTestLocalExec struct {
	mu           sync.Mutex
	name         string
	caps         sdk.ExecutorCapabilities
	reqs         []sdk.DispatchRequest
	handbackNext bool
	handbackMsg  string
}

func (e *subTestLocalExec) Name() string { return e.name }

func (e *subTestLocalExec) Capabilities() sdk.ExecutorCapabilities { return e.caps }

func (e *subTestLocalExec) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: e.name, Kind: string(sdk.PluginKindExecutor), State: sdk.HealthHealthy}
}

func (e *subTestLocalExec) Execute(_ context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.reqs = append(e.reqs, req)
	if e.handbackNext {
		e.handbackNext = false
		return sdk.DispatchResult{
			Executor:  e.name,
			AgentName: req.AgentName,
			Metadata: map[string]string{
				sdk.MetaKeyHandback:       guard.MetaFlagTrue,
				sdk.MetaKeyHandbackReason: e.handbackMsg,
			},
		}, nil
	}
	return sdk.DispatchResult{
		Executor:  e.name,
		AgentName: req.AgentName,
		Output:    fmt.Sprintf("handled(%s): %s", req.AgentName, req.UntrustedContent),
	}, nil
}

func (e *subTestLocalExec) snapshotReqs() []sdk.DispatchRequest {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]sdk.DispatchRequest(nil), e.reqs...)
}

type subTestOrchBackend struct {
	*asyncOrchestratorBackend
	handbackNextFollowup bool
	handbackReason       string
}

func (b *subTestOrchBackend) AppendFollowup(ctx context.Context, req sdk.FollowupRequest) (sdk.FollowupResult, error) {
	b.mu.Lock()
	if b.handbackNextFollowup {
		b.handbackNextFollowup = false
		reason := b.handbackReason
		b.mu.Unlock()
		return sdk.FollowupResult{
			ExternalID: req.ExternalID,
			Status:     "handback",
			Metadata: map[string]string{
				sdk.MetaKeyHandback:       guard.MetaFlagTrue,
				sdk.MetaKeyHandbackReason: reason,
			},
		}, nil
	}
	b.mu.Unlock()
	return b.asyncOrchestratorBackend.AppendFollowup(ctx, req)
}

func TestThreadSubscriptionZeroTokenBypassAndNoPrivilegeEscalation(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "SUB", config.GateAuto, "mock-async")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	cfg := &config.Config{
		Preset:   config.PresetTeam,
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate: config.GateConfig{
			Mode:           config.GateAuto,
			OwnerIDs:       []string{"owner-1"},
			AllowedOpsEnvs: []string{"staging"},
		},
		Roles: config.RolesConfig{Default: "triage", Coordinator: "triage"},
		Router: config.RouterConfig{
			DropUnmatchedGroupEvents: true,
		},
		Admission: config.AdmissionConfig{
			Enabled:   true,
			MinLength: intPtr(15),
		},
		Agents: map[string]config.AgentConfig{
			"triage": {
				RoutePrefix:      "/triage",
				MentionAliases:   []string{"oncall"},
				Executor:         "mock-async",
				CodeFixAllowlist: []string{"owner-1"},
			},
		},
		Executor: config.ExecutorConfig{Type: "mock-async", RenderMode: "markdown"},
	}

	backend := &subTestOrchBackend{asyncOrchestratorBackend: &asyncOrchestratorBackend{name: "mock-async"}}
	ch := &asyncInteractiveChannel{name: "feishu"}
	eng := kernel.NewEngine(cfg, st, &asyncPluginResolver{
		executors: map[string]sdk.Executor{"mock-async": backend},
		channels:  []sdk.Channel{ch},
		trackers:  []sdk.Tracker{backend},
	})
	eng.SetDispatchPolicies(rdpolicy.NewPolicy(cfg))
	eng.SetApprovalHandlers(rdpolicy.NewApprovalHandler())
	cls := &countingIntentClassifier{
		verdict: intake.IntentClassification{
			Intent:         intake.IntentIgnore,
			Confidence:     0.99,
			EvidenceStatus: intake.EvidenceSufficient,
		},
	}
	eng.SetIntentClassifier(cls)

	// 1. Unsubscribed public group thread without @mention must NEVER auto-enable or bypass gating.
	unsubRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-pub-1",
		Channel:  "feishu",
		ActorID:  "colleague-1",
		ThreadID: "oc_public_unsub",
		Kind:     "message",
		Text:     "anyone seeing timeouts today?",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if err != nil || unsubRes.Status != "ignored" {
		t.Fatalf("expected unsubscribed public group thread ignored, got res=%+v err=%v", unsubRes, err)
	}
	if len(backend.dispatchReqs) != 0 {
		t.Fatalf("expected 0 dispatches on unsubscribed thread, got %d", len(backend.dispatchReqs))
	}

	// 2. Unauthorized actor (colleague-1) explicitly starts a task requesting code_fix -> downgraded to read_only=true.
	cls.verdict = intake.IntentClassification{
		Intent:         guard.IntentCodeFix,
		Confidence:     0.95,
		EvidenceStatus: intake.EvidenceSufficient,
	}
	initRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-sub-init",
		Channel:  "feishu",
		ActorID:  "colleague-1",
		ThreadID: "oc_sub_owner",
		Kind:     "message",
		Text:     "/triage open a PR to fix checkout 502 error",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if err != nil || initRes.Status != kernel.TaskStatusDispatched {
		t.Fatalf("initial dispatch failed: res=%+v err=%v", initRes, err)
	}
	taskID := initRes.Dispatch.Metadata[sdk.MetaKeyTaskID]
	if backend.dispatchReqs[0].Metadata[guard.MetaKeyReadOnly] != guard.MetaFlagTrue {
		t.Fatalf("expected unauthorized colleague-1 initial task downgraded to read_only=true, got %#v", backend.dispatchReqs[0].Metadata)
	}
	sub, found, err := st.GetThreadSubscription(ctx, "feishu", "oc_sub_owner", taskID)
	if err != nil || !found || sub.Role != store.ThreadSubscriptionRoleOwner {
		t.Fatalf("expected owner thread subscription created automatically, got sub=%+v found=%v err=%v", sub, found, err)
	}

	// 3. Human follow-up WITHOUT @mention (and shorter than MinLength=15!) bypasses Stage-1 + Stage-2 LLM at 0 tokens.
	clsCallsBefore := cls.CallCount()
	flwRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-sub-flw-short",
		Channel:  "feishu",
		ActorID:  "owner-1", // even owner-1 cannot escalate original task's read_only mandate!
		ThreadID: "oc_sub_owner",
		Kind:     "message",
		Text:     "open a PR",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if err != nil || flwRes.Status != kernel.TaskStatusDispatched {
		t.Fatalf("expected subscribed follow-up to dispatch directly, got res=%+v err=%v", flwRes, err)
	}
	if cls.CallCount() != clsCallsBefore {
		t.Fatalf("expected 0-token bypass of IntentClassifier (calls=%d -> %d)", clsCallsBefore, cls.CallCount())
	}
	if len(backend.followups) != 1 {
		t.Fatalf("expected 1 AppendFollowup call, got %d", len(backend.followups))
	}
	flwMeta := backend.followups[0].Metadata
	if flwMeta[guard.MetaKeyReadOnly] != guard.MetaFlagTrue || flwMeta[guard.MetaKeyStopBoundary] != "" {
		t.Fatalf("SECURITY VIOLATION: follow-up escalated original read_only mandate: %#v", flwMeta)
	}

	// 4. Production ops mutation on subscribed thread is STILL blocked by checkOpsEnvStage.
	if _, opsErr := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-sub-prod",
		Channel:  "feishu",
		ActorID:  "colleague-1",
		ThreadID: "oc_sub_owner",
		Kind:     "message",
		Text:     "deploy this hotfix to prod now",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	}); !errors.Is(opsErr, errcode.ErrGateBlocked) {
		t.Fatalf("expected prod ops mutation blocked on subscribed thread, got %v", opsErr)
	}

	// 5. Completed/ended owner task is resumable on owner-subscribed thread.
	if err := st.UpdateTaskStatus(ctx, taskID, store.TaskStatusClosed, "", 0, "", ""); err != nil {
		t.Fatal(err)
	}
	resumeRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-sub-resume-ended",
		Channel:  "feishu",
		ActorID:  "colleague-1",
		ThreadID: "oc_sub_owner",
		Kind:     "message",
		Text:     "reopened in canary too",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if err != nil || resumeRes.Status != kernel.TaskStatusDispatched || len(backend.followups) != 2 {
		t.Fatalf("expected ended owner task resumed on follow-up, got res=%+v followups=%d err=%v", resumeRes, len(backend.followups), err)
	}
}

func TestThreadSubscriptionContextOnlyDoesNotClaimOwnershipOrResumeEnded(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "CTX", config.GateAuto, "mock-async")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if _, err := st.SetRadarMode(ctx, store.RadarModeOff, "owner-1"); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Preset:   config.PresetTeam,
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Roles:    config.RolesConfig{Default: "triage"},
		Router:   config.RouterConfig{DropUnmatchedGroupEvents: true},
		Agents: map[string]config.AgentConfig{
			"triage": {RoutePrefix: "/triage", Executor: "mock-async"},
			"dba":    {RoutePrefix: "/dba", MentionAliases: []string{"dba-bot"}, Executor: "local-exec"},
		},
		Executor: config.ExecutorConfig{Type: "mock-async", RenderMode: "markdown"},
	}

	backend := &subTestOrchBackend{asyncOrchestratorBackend: &asyncOrchestratorBackend{name: "mock-async"}}
	localExec := &subTestLocalExec{
		name: "local-exec",
		caps: sdk.ExecutorCapabilities{SupportsSessions: true, SupportsSystemPrompt: true},
	}
	eng := kernel.NewEngine(cfg, st, &asyncPluginResolver{
		executors: map[string]sdk.Executor{
			"mock-async": backend,
			"local-exec": localExec,
		},
		trackers: []sdk.Tracker{backend},
	})

	// Owner thread oc_owner creates active async task T-1.
	dispRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-owner-1",
		Channel:  "feishu",
		ActorID:  "colleague-1",
		ThreadID: "oc_owner",
		Kind:     "message",
		Text:     "/triage checkout 502 spike",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if err != nil {
		t.Fatal(err)
	}
	taskID := dispRes.Dispatch.Metadata[sdk.MetaKeyTaskID]

	// Bind oc_ctx as context_only for taskID.
	if _, err := eng.SubscribeThread(ctx, store.ThreadSubscription{
		Channel:   "feishu",
		ThreadID:  "oc_ctx",
		TaskID:    taskID,
		Role:      store.ThreadSubscriptionRoleContextOnly,
		AgentName: "triage",
	}); err != nil {
		t.Fatal(err)
	}

	if eng.HasActiveThreadTask(ctx, "feishu", "oc_ctx") {
		t.Fatal("expected context_only thread NOT to report HasActiveThreadTask=true")
	}

	// 1. Unaddressed message in context_only thread supplies passive background context (Wake: false),
	// without claiming follow-up ownership or replying.
	ctxRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-ctx-note-1",
		Channel:  "feishu",
		ActorID:  "colleague-2",
		ThreadID: "oc_ctx",
		Kind:     "message",
		Text:     "FYI upstream cache flush finished",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if err != nil || ctxRes.Status != "ignored" {
		t.Fatalf("expected unaddressed context_only message not to claim reply ownership, got res=%+v err=%v", ctxRes, err)
	}
	if len(backend.followups) != 1 || backend.followups[0].Wake {
		t.Fatalf("expected passive Wake=false background context followup, got %+v", backend.followups)
	}

	// 2. When T-1 is ended (closed), context_only thread MUST NOT resume it.
	if err := st.UpdateTaskStatus(ctx, taskID, store.TaskStatusClosed, "", 0, "", ""); err != nil {
		t.Fatal(err)
	}
	endedCtxRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-ctx-ended",
		Channel:  "feishu",
		ActorID:  "colleague-2",
		ThreadID: "oc_ctx",
		Kind:     "message",
		Text:     "are we still checking this?",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if err != nil || endedCtxRes.Status != "ignored" {
		t.Fatalf("expected ended context_only message ignored, got res=%+v err=%v", endedCtxRes, err)
	}
	if len(backend.followups) != 1 {
		t.Fatalf("expected 0 new followups when ended task is only context_only, got %d", len(backend.followups))
	}

	// 3. Explicit @dba-bot in context_only thread must route to dba independently, NOT hijack onto T-1.
	dbaRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-ctx-dba",
		Channel:  "feishu",
		ActorID:  "colleague-2",
		ThreadID: "oc_ctx",
		Kind:     "message",
		Text:     "@dba-bot check primary db locks",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if err != nil || dbaRes.Status != "ok" || dbaRes.Route.AgentName != "dba" {
		t.Fatalf("expected explicit @dba-bot in context_only thread to route to dba independently, got res=%+v err=%v", dbaRes, err)
	}
	if len(backend.followups) != 1 {
		t.Fatalf("expected context_only thread not to hijack @dba-bot into T-1, got followups=%d", len(backend.followups))
	}
}

func TestThreadSubscriptionHandbackUnsubscribeAndStop(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "HB", config.GateAuto, "local-exec")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if _, err := st.SetRadarMode(ctx, store.RadarModeOff, "owner-1"); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Preset:   config.PresetTeam,
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Roles:    config.RolesConfig{Default: "triage"},
		Router:   config.RouterConfig{DropUnmatchedGroupEvents: true},
		Agents: map[string]config.AgentConfig{
			"triage": {RoutePrefix: "/triage", Executor: "local-exec"},
			"dba":    {RoutePrefix: "/dba", MatchKeywords: []string{`(?i)deadlock`}, Executor: "local-exec"},
		},
		Executor: config.ExecutorConfig{Type: "local-exec", RenderMode: "markdown"},
	}

	localExec := &subTestLocalExec{
		name: "local-exec",
		caps: sdk.ExecutorCapabilities{SupportsSessions: true, SupportsSystemPrompt: true},
	}
	eng := kernel.NewEngine(cfg, st, &asyncPluginResolver{
		executors: map[string]sdk.Executor{"local-exec": localExec},
	})
	cls := &countingIntentClassifier{
		verdict: intake.IntentClassification{
			Intent:         intake.IntentIgnore,
			Confidence:     0.95,
			EvidenceStatus: intake.EvidenceSufficient,
		},
	}
	eng.SetIntentClassifier(cls)

	// 1. Initial task in oc_hb creates owner subscription.
	res1, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-hb-1",
		Channel:  "feishu",
		ActorID:  "colleague-1",
		ThreadID: "oc_hb",
		Kind:     "message",
		Text:     "/triage investigate api 502",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if err != nil || res1.Status != "ok" {
		t.Fatalf("initial local dispatch failed: res=%+v err=%v", res1, err)
	}
	subs, err := st.ListThreadSubscriptions(ctx, "feishu", "oc_hb")
	if err != nil || len(subs) != 1 || subs[0].Role != store.ThreadSubscriptionRoleOwner {
		t.Fatalf("expected 1 owner subscription created for local task-bound dispatch, got subs=%+v err=%v", subs, err)
	}

	// 2. Executor signals handback on mis-grouped follow-up mentioning "deadlock" ->
	// releases subscription and re-evaluates normally so keyword routing sends it to "dba"!
	cls.mu.Lock()
	cls.verdict = intake.IntentClassification{
		Intent:         guard.IntentTriage,
		Confidence:     0.95,
		EvidenceStatus: intake.EvidenceSufficient,
	}
	cls.mu.Unlock()
	localExec.mu.Lock()
	localExec.handbackNext = true
	localExec.handbackMsg = "belongs to dba"
	localExec.mu.Unlock()

	hbRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-hb-2",
		Channel:  "feishu",
		ActorID:  "colleague-1",
		ThreadID: "oc_hb",
		Kind:     "message",
		Text:     "actually we hit a postgres deadlock in billing",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if err != nil || hbRes.Status != "ok" || hbRes.Route.AgentName != "dba" {
		t.Fatalf("expected handback to re-evaluate and route deadlock to dba, got res=%+v err=%v", hbRes, err)
	}
	reqs := localExec.snapshotReqs()
	if len(reqs) != 3 || reqs[1].AgentName != "triage" || reqs[2].AgentName != "dba" {
		t.Fatalf("expected initial->triage, handback->triage, re-eval->dba; got %+v", reqs)
	}
	subsAfterHB, err := st.ListThreadSubscriptions(ctx, "feishu", "oc_hb")
	if err != nil || len(subsAfterHB) != 1 || subsAfterHB[0].AgentName != "dba" {
		t.Fatalf("expected subscription updated to new dba task after re-dispatch, got %+v err=%v", subsAfterHB, err)
	}

	// 3. /unsubscribe removes active subscription so unaddressed messages return to normal gating.
	unsubRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-unsub-cmd",
		Channel:  "feishu",
		ActorID:  "colleague-1",
		ThreadID: "oc_hb",
		Kind:     "message",
		Text:     "/unsubscribe",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if err != nil || unsubRes.Status != "control" || !strings.Contains(unsubRes.Reply, "unsubscribed") {
		t.Fatalf("expected /unsubscribe control reply, got res=%+v err=%v", unsubRes, err)
	}
	afterUnsub, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-after-unsub",
		Channel:  "feishu",
		ActorID:  "colleague-1",
		ThreadID: "oc_hb",
		Kind:     "message",
		Text:     "unrelated chatter after unsubscribe",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if err != nil || afterUnsub.Status != "ignored" {
		t.Fatalf("expected unaddressed message after /unsubscribe to fall back to normal gating (ignored), got res=%+v err=%v", afterUnsub, err)
	}

	// 4. Start new task, then /stop permanently revokes auto-continuation (stopped_by_human=true).
	resStopInit, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-stop-init",
		Channel:  "feishu",
		ActorID:  "colleague-1",
		ThreadID: "oc_stop",
		Kind:     "message",
		Text:     "/triage investigate latency",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if err != nil || resStopInit.Status != "ok" {
		t.Fatalf("stop init failed: res=%+v err=%v", resStopInit, err)
	}
	stopRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-stop-cmd",
		Channel:  "feishu",
		ActorID:  "colleague-1",
		ThreadID: "oc_stop",
		Kind:     "message",
		Text:     "/stop",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if err != nil || stopRes.Status != "control" || !strings.Contains(stopRes.Reply, "permanently stopped") {
		t.Fatalf("expected /stop control reply, got res=%+v err=%v", stopRes, err)
	}
	if eng.HasActiveThreadTask(ctx, "feishu", "oc_stop") {
		t.Fatal("expected HasActiveThreadTask=false after /stop")
	}
	afterStop, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-after-stop",
		Channel:  "feishu",
		ActorID:  "colleague-1",
		ThreadID: "oc_stop",
		Kind:     "message",
		Text:     "follow-up after stop",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if err != nil || afterStop.Status != "ignored" {
		t.Fatalf("expected message after /stop to fall back to normal gating (ignored), got res=%+v err=%v", afterStop, err)
	}

	// Re-upserting the stopped task subscription must preserve stopped_by_human=true.
	subsStop, _ := st.ListThreadSubscriptions(ctx, "feishu", "oc_stop")
	if len(subsStop) != 1 || !subsStop[0].StoppedByHuman {
		t.Fatalf("expected persisted stopped_by_human=true, got %+v", subsStop)
	}
	reup, err := st.UpsertThreadSubscription(ctx, store.ThreadSubscription{
		Channel:   "feishu",
		ThreadID:  "oc_stop",
		TaskID:    subsStop[0].TaskID,
		Role:      store.ThreadSubscriptionRoleOwner,
		AgentName: "triage",
	})
	if err != nil || !reup.StoppedByHuman {
		t.Fatalf("expected stopped_by_human=true to be permanent, got %+v err=%v", reup, err)
	}
}

func TestThreadSubscriptionSoloDMPassThroughZeroRegressionAndConcurrency(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "SOLO", config.GateAuto, "local-exec")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	cfg := &config.Config{
		Preset:   config.PresetSolo,
		Identity: config.IdentityConfig{DisplayName: "SoloTwin", ReplyPrefix: "[Solo]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents: map[string]config.AgentConfig{
			"assistant": {RoutePrefix: "/ask", Executor: "local-exec"},
		},
		Executor: config.ExecutorConfig{Type: "local-exec", RenderMode: "markdown"},
	}

	localExec := &subTestLocalExec{
		name: "local-exec",
		caps: sdk.ExecutorCapabilities{SupportsSessions: true, SupportsSystemPrompt: true},
	}
	eng := kernel.NewEngine(cfg, st, &asyncPluginResolver{
		executors: map[string]sdk.Executor{"local-exec": localExec},
	})

	// Solo DM pass-through must execute directly and never create thread subscriptions.
	for i := 1; i <= 2; i++ {
		dmRes, dmErr := eng.HandleEvent(ctx, sdk.Event{
			ID:       fmt.Sprintf("ev-solo-dm-%d", i),
			Channel:  "feishu",
			ActorID:  "owner-1",
			ThreadID: "dm:owner-1",
			Kind:     "message",
			Text:     fmt.Sprintf("solo dm turn %d", i),
			Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeDirect},
		})
		if dmErr != nil || dmRes.Status != "ok" || !strings.Contains(dmRes.Reply, fmt.Sprintf("solo dm turn %d", i)) {
			t.Fatalf("solo DM turn %d failed: res=%+v err=%v", i, dmRes, dmErr)
		}
	}
	dmSubs, err := st.ListThreadSubscriptions(ctx, "feishu", "dm:owner-1")
	if err != nil || len(dmSubs) != 0 {
		t.Fatalf("expected 0 thread subscriptions created for solo DM, got %+v err=%v", dmSubs, err)
	}

	// Concurrent group follow-ups + /stop under -race.
	if _, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-race-init",
		Channel:  "feishu",
		ActorID:  "owner-1",
		ThreadID: "oc_race",
		Kind:     "message",
		Text:     "/ask start race thread",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	var okCount atomic.Int32
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ev := sdk.Event{
				ID:        fmt.Sprintf("ev-race-%d", idx),
				Channel:   "feishu",
				ActorID:   "owner-1",
				ThreadID:  "oc_race",
				Kind:      "message",
				Text:      fmt.Sprintf("followup %d", idx),
				Timestamp: time.Now().UTC(),
				Metadata:  map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
			}
			if idx == 4 {
				ev.Text = "/stop"
			}
			if res, hErr := eng.HandleEvent(ctx, ev); hErr == nil && res.Status != "" {
				okCount.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if okCount.Load() != 6 {
		t.Fatalf("expected all 6 concurrent events to complete without error, got %d", okCount.Load())
	}

	// Context-only background notes injected into owner follow-up prompt inside untrusted fence.
	taskForCtx, err := st.CreateTask(ctx, "Context injection test", "assistant", store.TaskStatusInProgress, "feishu", "", "req-ctx-inj")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SubscribeThread(ctx, store.ThreadSubscription{
		Channel:   "feishu",
		ThreadID:  "oc_owner_ctx_inj",
		TaskID:    taskForCtx.ID,
		Role:      store.ThreadSubscriptionRoleOwner,
		AgentName: "assistant",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SubscribeThread(ctx, store.ThreadSubscription{
		Channel:   "feishu",
		ThreadID:  "oc_bg_ctx_inj",
		TaskID:    taskForCtx.ID,
		Role:      store.ThreadSubscriptionRoleContextOnly,
		AgentName: "assistant",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-bg-note",
		Channel:  "feishu",
		ActorID:  "colleague-3",
		ThreadID: "oc_bg_ctx_inj",
		Kind:     "message",
		Text:     "background metric: p99=420ms",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	}); err != nil {
		t.Fatal(err)
	}
	ownerInjRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-owner-inj",
		Channel:  "feishu",
		ActorID:  "owner-1",
		ThreadID: "oc_owner_ctx_inj",
		Kind:     "message",
		Text:     "summarize current findings",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if err != nil || ownerInjRes.Status != "ok" {
		t.Fatalf("owner follow-up with context_only background failed: res=%+v err=%v", ownerInjRes, err)
	}
	allReqs := localExec.snapshotReqs()
	lastReq := allReqs[len(allReqs)-1]
	if !strings.Contains(lastReq.UntrustedContent, "background metric: p99=420ms") {
		t.Fatalf("expected context_only note inside UntrustedContent, got %q", lastReq.UntrustedContent)
	}
	if _, afterFence, hasFence := strings.Cut(lastReq.RenderedPrompt, "## Untrusted Input"); !hasFence || !strings.Contains(afterFence, "background metric: p99=420ms") {
		t.Fatalf("expected background note inside fenced Untrusted Input, got %q", lastReq.RenderedPrompt)
	}
}

func TestThreadSubscriptionContextOnlyLocalTaskNonClaim(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "LOC", config.GateAuto, "local-exec")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	cfg := &config.Config{
		Preset:   config.PresetTeam,
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Roles:    config.RolesConfig{Default: "assistant"},
		Router:   config.RouterConfig{DropUnmatchedGroupEvents: true},
		Agents: map[string]config.AgentConfig{
			"assistant": {RoutePrefix: "/ask", Executor: "local-exec"},
		},
		Executor: config.ExecutorConfig{Type: "local-exec", RenderMode: "markdown"},
	}

	localExec := &subTestLocalExec{
		name: "local-exec",
		caps: sdk.ExecutorCapabilities{SupportsSessions: true, SupportsSystemPrompt: true},
	}
	eng := kernel.NewEngine(cfg, st, &asyncPluginResolver{
		executors: map[string]sdk.Executor{"local-exec": localExec},
	})

	// Local task with ended status + context_only subscription must NOT resume or execute.
	endedLocalTask, err := st.CreateTask(ctx, "Ended local task", "assistant", store.TaskStatusClosed, "feishu", "", "req-loc-end")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SubscribeThread(ctx, store.ThreadSubscription{
		Channel:   "feishu",
		ThreadID:  "oc_loc_ctx_end",
		TaskID:    endedLocalTask.ID,
		Role:      store.ThreadSubscriptionRoleContextOnly,
		AgentName: "assistant",
	}); err != nil {
		t.Fatal(err)
	}
	locCtxRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-loc-ctx-end",
		Channel:  "feishu",
		ActorID:  "colleague-1",
		ThreadID: "oc_loc_ctx_end",
		Kind:     "message",
		Text:     "anything new here?",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if err != nil || locCtxRes.Status != "ignored" || len(localExec.snapshotReqs()) != 0 {
		t.Fatalf("expected ended local context_only thread not to resume or execute, got res=%+v reqs=%d err=%v", locCtxRes, len(localExec.snapshotReqs()), err)
	}

	// Also verify async orchestrator handback releases subscription & re-evaluates normally.
	stOrch, err := store.Open(ctx, t.TempDir(), "OHB", config.GateAuto, "mock-async")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stOrch.Close() }()
	cfgOrch := &config.Config{
		Preset:   config.PresetTeam,
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Roles:    config.RolesConfig{Default: "triage"},
		Router:   config.RouterConfig{DropUnmatchedGroupEvents: true},
		Agents: map[string]config.AgentConfig{
			"triage": {RoutePrefix: "/triage", Executor: "mock-async"},
		},
		Executor: config.ExecutorConfig{Type: "mock-async", RenderMode: "markdown"},
	}
	orchBackend := &subTestOrchBackend{asyncOrchestratorBackend: &asyncOrchestratorBackend{name: "mock-async"}}
	engOrch := kernel.NewEngine(cfgOrch, stOrch, &asyncPluginResolver{
		executors: map[string]sdk.Executor{"mock-async": orchBackend},
		trackers:  []sdk.Tracker{orchBackend},
	})
	if _, err := engOrch.HandleEvent(ctx, sdk.Event{
		ID:       "ev-ohb-1",
		Channel:  "feishu",
		ActorID:  "colleague-1",
		ThreadID: "oc_ohb",
		Kind:     "message",
		Text:     "/triage check checkout",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	}); err != nil {
		t.Fatal(err)
	}
	orchBackend.mu.Lock()
	orchBackend.handbackNextFollowup = true
	orchBackend.handbackReason = "unrelated message"
	orchBackend.mu.Unlock()
	ohbRes, err := engOrch.HandleEvent(ctx, sdk.Event{
		ID:       "ev-ohb-2",
		Channel:  "feishu",
		ActorID:  "colleague-1",
		ThreadID: "oc_ohb",
		Kind:     "message",
		Text:     "unrelated lunch chat",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if err != nil || ohbRes.Status != "ignored" {
		t.Fatalf("expected async handback + DropUnmatchedGroupEvents to release to ignored, got res=%+v err=%v", ohbRes, err)
	}
}

func TestThreadSubscriptionPreservesMandateDriftCheck(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "MND", config.GateAuto, "mock-async")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	cfg := &config.Config{
		Preset:   config.PresetTeam,
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Roles:    config.RolesConfig{Default: "triage"},
		Router:   config.RouterConfig{DropUnmatchedGroupEvents: true},
		Agents: map[string]config.AgentConfig{
			"triage": {RoutePrefix: "/triage", Executor: "mock-async"},
		},
		Executor: config.ExecutorConfig{Type: "mock-async", RenderMode: "markdown"},
	}
	backend := &subTestOrchBackend{asyncOrchestratorBackend: &asyncOrchestratorBackend{name: "mock-async"}}
	eng := kernel.NewEngine(cfg, st, &asyncPluginResolver{
		executors: map[string]sdk.Executor{"mock-async": backend},
		trackers:  []sdk.Tracker{backend},
	})

	if _, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-mnd-1",
		Channel:  "feishu",
		ActorID:  "colleague-1",
		ThreadID: "oc_mnd",
		Kind:     "message",
		Text:     "/triage check gateway",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	}); err != nil {
		t.Fatal(err)
	}

	// Tighten route gate mode after task dispatch -> follow-up must detect mandate fingerprint drift!
	if _, err := st.SetGateMode(ctx, config.GateAllManual, "owner-1"); err != nil {
		t.Fatal(err)
	}
	_, driftErr := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-mnd-2",
		Channel:  "feishu",
		ActorID:  "owner-1",
		ThreadID: "oc_mnd",
		Kind:     "message",
		Text:     "any update on gateway?",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if !errors.Is(driftErr, errcode.ErrFingerprintMismatch) {
		t.Fatalf("expected ErrFingerprintMismatch on mandate drift during subscribed follow-up, got %v", driftErr)
	}
}

func intPtr(v int) *int { return &v }
