package kernel_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/adapters/rdpolicy"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/scheduler"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type recordedCard struct {
	threadID string
	card     sdk.ApprovalCard
}

type recordedSend struct {
	threadID string
	text     string
	meta     map[string]string
}

type recordedSync struct {
	taskID string
	status string
	fields map[string]any
}

type asyncInteractiveChannel struct {
	mu             sync.Mutex
	name           string
	sends          []recordedSend
	cards          []recordedCard
	updates        []sdk.ActionOutcome
	ownerPreempted bool
	preemptedActor string
	failGroupSends bool
}

func (c *asyncInteractiveChannel) Name() string { return c.name }

func (c *asyncInteractiveChannel) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: c.name, Kind: string(sdk.PluginKindChannel), State: sdk.HealthHealthy}
}

func (c *asyncInteractiveChannel) Send(_ context.Context, threadID, text string, meta map[string]string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failGroupSends && !strings.HasPrefix(threadID, "dm:") {
		return errors.New("simulated group send failure")
	}
	c.sends = append(c.sends, recordedSend{threadID: threadID, text: text, meta: meta})
	return nil
}

func (c *asyncInteractiveChannel) HasActorActivitySince(_ context.Context, _ string, _ string, _ time.Time, _ []string) (bool, string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ownerPreempted, c.preemptedActor, nil
}

func (c *asyncInteractiveChannel) SendApprovalCard(_ context.Context, threadID string, card sdk.ApprovalCard) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cards = append(c.cards, recordedCard{threadID: threadID, card: card})
	return "card-biz-" + card.ApprovalID, nil
}

func (c *asyncInteractiveChannel) UpdateCallbackCard(_ context.Context, _ string, outcome sdk.ActionOutcome, _ string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.updates = append(c.updates, outcome)
	return nil
}

func (c *asyncInteractiveChannel) OwnerDMThreadID(ownerID string) (string, bool) {
	id := strings.TrimSpace(ownerID)
	if id == "" {
		return "", false
	}
	return "dm:" + strings.TrimPrefix(id, "dm:"), true
}

func (c *asyncInteractiveChannel) DefaultThreadID() string { return "" }

func (c *asyncInteractiveChannel) ResolveCallbackRef(externalRef, _ string) string {
	return strings.TrimSpace(externalRef)
}

func (c *asyncInteractiveChannel) ChannelCapabilities() sdk.ChannelCapabilities {
	return sdk.ChannelCapabilities{
		SupportsOwnerDM:          true,
		SupportsInteractiveCards: true,
		SupportsCardRef:          true,
	}
}

func (c *asyncInteractiveChannel) snapshotCards() []recordedCard {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]recordedCard(nil), c.cards...)
}

func (c *asyncInteractiveChannel) snapshotSends() []recordedSend {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]recordedSend(nil), c.sends...)
}

type asyncOrchestratorBackend struct {
	mu           sync.Mutex
	name         string
	dispatchReqs []sdk.DispatchRequest
	followups    []sdk.FollowupRequest
	followupErr  error
	handoffs     []sdk.HandoffRequest
	pollRecords  []sdk.TrackerRecord
	syncs        []recordedSync
}

func (b *asyncOrchestratorBackend) Name() string { return b.name }

func (b *asyncOrchestratorBackend) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: b.name, Kind: string(sdk.PluginKindExecutor), State: sdk.HealthHealthy}
}

func (b *asyncOrchestratorBackend) Execute(_ context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.dispatchReqs = append(b.dispatchReqs, req)
	extID := fmt.Sprintf("ISS-%d", 41+len(b.dispatchReqs))
	return sdk.DispatchResult{
		Executor:     b.name,
		AgentName:    req.AgentName,
		Output:       fmt.Sprintf("dispatched ticket %s (receipt)", extID),
		ExternalID:   extID,
		AsyncPending: true,
		Metadata: map[string]string{
			sdk.MetaKeyHandoffTarget: "coder-bot",
		},
		DurationMS: 12,
	}, nil
}

func (b *asyncOrchestratorBackend) AppendFollowup(_ context.Context, req sdk.FollowupRequest) (sdk.FollowupResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.followupErr != nil {
		return sdk.FollowupResult{}, b.followupErr
	}
	b.followups = append(b.followups, req)
	return sdk.FollowupResult{
		ExternalID: req.ExternalID,
		Status:     "queued",
		Output:     "followup queued",
		Woke:       req.Wake,
		DurationMS: 5,
	}, nil
}

func (b *asyncOrchestratorBackend) HandoffTask(_ context.Context, req sdk.HandoffRequest) (sdk.HandoffResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.handoffs = append(b.handoffs, req)
	return sdk.HandoffResult{
		ExternalID: req.ExternalID,
		ToAgent:    req.ToAgent,
		Status:     "assigned",
		Output:     "reassigned to " + req.ToAgent,
		DurationMS: 6,
	}, nil
}

func (b *asyncOrchestratorBackend) PollRecords(_ context.Context, _ int) ([]sdk.TrackerRecord, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]sdk.TrackerRecord(nil), b.pollRecords...), nil
}

func (b *asyncOrchestratorBackend) setPollRecords(recs []sdk.TrackerRecord) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pollRecords = append([]sdk.TrackerRecord(nil), recs...)
}

func (b *asyncOrchestratorBackend) SyncTask(_ context.Context, taskID, status string, fields map[string]any) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	cp := make(map[string]any, len(fields))
	for k, v := range fields {
		cp[k] = v
	}
	b.syncs = append(b.syncs, recordedSync{taskID: taskID, status: status, fields: cp})
	return nil
}

type asyncPluginResolver struct {
	executors map[string]sdk.Executor
	channels  []sdk.Channel
	trackers  []sdk.Tracker
}

func (r *asyncPluginResolver) ResolveExecutor(name string) (sdk.Executor, bool) {
	ex, ok := r.executors[strings.ToLower(strings.TrimSpace(name))]
	return ex, ok
}

func (r *asyncPluginResolver) EvaluateHooks(_ context.Context, _ sdk.HookStage, _ sdk.HookPayload) (sdk.HookDecision, error) {
	return sdk.HookDecision{Allow: true}, nil
}

func (r *asyncPluginResolver) Channels() []sdk.Channel { return r.channels }
func (r *asyncPluginResolver) Trackers() []sdk.Tracker { return r.trackers }

func newAsyncTestSetup(t *testing.T) (*kernel.Engine, *store.Store, *config.Config, *asyncOrchestratorBackend, *asyncInteractiveChannel) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "AS", config.GateAuto, "mock-async")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := &config.Config{
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate: config.GateConfig{
			Mode:     config.GateAuto,
			OwnerIDs: []string{"owner-1"},
		},
		Roles: config.RolesConfig{
			Default:     "triage",
			Coordinator: "coordinator",
		},
		Agents: map[string]config.AgentConfig{
			"triage": {
				RoutePrefix: "/triage",
				Executor:    "mock-async",
				OrchestratorTarget: map[string]string{
					"project": "demo-project",
					"queue":   "rd",
				},
			},
			"coder-bot": {
				Executor: "mock-async",
			},
		},
		Executor: config.ExecutorConfig{
			Type:       "mock-async",
			RenderMode: "markdown",
		},
	}

	backend := &asyncOrchestratorBackend{name: "mock-async"}
	ch := &asyncInteractiveChannel{name: "dingtalk"}
	resolver := &asyncPluginResolver{
		executors: map[string]sdk.Executor{"mock-async": backend},
		channels:  []sdk.Channel{ch},
		trackers:  []sdk.Tracker{backend},
	}
	eng := kernel.NewEngine(cfg, st, resolver)
	eng.SetDispatchPolicies(rdpolicy.NewPolicy(cfg))
	eng.SetApprovalHandlers(rdpolicy.NewApprovalHandler())
	return eng, st, cfg, backend, ch
}

func TestAsyncOrchestratorFullLoop(t *testing.T) {
	ctx := context.Background()
	eng, st, cfg, backend, ch := newAsyncTestSetup(t)

	// 1. Inbound dispatch -> OrchestratorTarget metadata propagated, AsyncPending suspends task without fake draft.
	dispRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:        "evt-in-1",
		Channel:   "dingtalk",
		ActorID:   "colleague-1",
		ThreadID:  "cid_group_1",
		Kind:      "message",
		Text:      "/triage API returns 502 on checkout",
		Timestamp: time.Now().UTC(),
		Metadata: map[string]string{
			sdk.MetaKeyChatType:  sdk.ChatTypeGroup,
			sdk.MetaKeyMessageID: "msg-100",
			sdk.MetaKeySourceURL: "https://chat.example/msg-100",
		},
	})
	if err != nil {
		t.Fatalf("inbound HandleEvent failed: %v", err)
	}
	if dispRes.Status != kernel.TaskStatusDispatched || !dispRes.SuppressSourceReply || dispRes.Reply != "" || dispRes.Approval != nil {
		t.Fatalf("expected suspended dispatched result with suppressed reply and no approval, got %+v", dispRes)
	}
	if len(ch.snapshotCards()) != 0 || len(ch.snapshotSends()) != 0 {
		t.Fatalf("receipt must not be sent as DM draft or group reply; cards=%d sends=%d", len(ch.cards), len(ch.sends))
	}

	// Verify OrchestratorTarget propagated to DispatchRequest.Metadata.
	if len(backend.dispatchReqs) != 1 {
		t.Fatalf("expected 1 Execute call, got %d", len(backend.dispatchReqs))
	}
	reqMeta := backend.dispatchReqs[0].Metadata
	if reqMeta[sdk.MetaKeyOrchestratorTargetPrefix+"project"] != "demo-project" ||
		reqMeta[sdk.MetaKeyOrchestratorTargetPrefix+"queue"] != "rd" {
		t.Fatalf("expected orchestrator_target_* metadata propagated, got %#v", reqMeta)
	}
	var parsedTarget map[string]string
	if jErr := json.Unmarshal([]byte(reqMeta[sdk.MetaKeyOrchestratorTarget]), &parsedTarget); jErr != nil || parsedTarget["project"] != "demo-project" {
		t.Fatalf("expected JSON orchestrator_target metadata, got %q err=%v", reqMeta[sdk.MetaKeyOrchestratorTarget], jErr)
	}

	// Verify persisted dispatched task.
	taskID := dispRes.Dispatch.Metadata[sdk.MetaKeyTaskID]
	if taskID == "" {
		t.Fatalf("expected task_id recorded in DispatchResult.Metadata, got %#v", dispRes.Dispatch.Metadata)
	}
	task, err := st.GetTask(ctx, taskID)
	if err != nil || task.Status != kernel.TaskStatusDispatched || task.ExternalID != "ISS-42" || task.Channel != "dingtalk" || task.AgentName != "triage" {
		t.Fatalf("unexpected persisted dispatched task: %+v err=%v", task, err)
	}

	// 2. TrackerWatcherJob polls in-progress -> skipped, failure alert -> operator AlertNotice, completion report -> DM A2UI draft card.
	watchJob := scheduler.NewTrackerWatcherJob(cfg, st, []sdk.WatchableTracker{backend}, func(sCtx context.Context, ev sdk.Event) error {
		_, hErr := eng.HandleEvent(sdk.WithInteractiveExecution(sCtx, false), ev)
		return hErr
	})
	runner := scheduler.NewRunner(st, []sdk.Channel{ch}, cfg.Gate.OwnerIDs, time.Hour)
	runner.Register(watchJob)

	backend.setPollRecords([]sdk.TrackerRecord{
		{RecordID: "rec-42", ExternalID: "ISS-42", Title: "Checkout 502", Status: "in_progress", Hash: "h1"},
	})
	r1, err := runner.RunOnce(ctx, watchJob.Name(), false)
	if err != nil || r1.Changed != 0 {
		t.Fatalf("expected in-progress poll to change 0 items, got %+v err=%v", r1, err)
	}

	// Failure alert delivered as operator alert notice.
	backend.setPollRecords([]sdk.TrackerRecord{
		{
			RecordID:   "rec-alert-1",
			ExternalID: "ISS-99",
			Title:      "Autopilot check failed",
			Status:     "failed",
			Alert: &sdk.AlertNotice{
				Severity: sdk.HealthDanger,
				Title:    "Autopilot failure on ISS-99",
				Body:     "worker exited with status 2",
			},
			Hash: "h-alert-1",
		},
	})
	r2, err := runner.RunOnce(ctx, watchJob.Name(), false)
	if err != nil || r2.Changed != 1 || len(r2.Alerts) != 1 {
		t.Fatalf("expected 1 failure alert in JobResult, got %+v err=%v", r2, err)
	}
	if sends := ch.snapshotSends(); len(sends) != 1 || sends[0].threadID != "owner-1" || !strings.Contains(sends[0].text, "Autopilot failure on ISS-99") {
		t.Fatalf("expected operator alert delivered to owner-1, got %+v", sends)
	}

	// Structured completion report routed into kernel approval pipeline -> owner DM A2UI draft_reply card.
	backend.setPollRecords([]sdk.TrackerRecord{
		{
			RecordID:   "rec-42",
			ExternalID: "ISS-42",
			Title:      "Checkout 502 investigation",
			Status:     "completed",
			URL:        "https://orch.example/issues/ISS-42",
			Report: &sdk.TrackerCompletionReport{
				Summary:       "Found connection pool exhaustion on checkout-api.",
				DraftReply:    "Checkout 502 was caused by connection pool exhaustion; patch ready.",
				AgentName:     "triage",
				HandoffTarget: "coder-bot",
			},
			Hash: "h-done-42",
		},
	})
	r3, err := runner.RunOnce(ctx, watchJob.Name(), false)
	if err != nil || r3.Changed != 1 {
		t.Fatalf("expected completion report poll to trigger 1 change, got %+v err=%v", r3, err)
	}

	cards := ch.snapshotCards()
	if len(cards) != 1 {
		t.Fatalf("expected 1 owner DM A2UI approval card generated, got %d", len(cards))
	}
	dmCard := cards[0]
	if dmCard.threadID != "dm:owner-1" || dmCard.card.Kind != sdk.ApprovalKindDraftReply {
		t.Fatalf("unexpected DM card destination/kind: %+v", dmCard)
	}
	if !slices.Equal(dmCard.card.Options, []string{sdk.ApprovalOptionSendReply, sdk.ApprovalOptionHandoffFix}) {
		t.Fatalf("expected [%q, %q] options on draft card, got %#v", sdk.ApprovalOptionSendReply, sdk.ApprovalOptionHandoffFix, dmCard.card.Options)
	}
	view := sdk.BuildApprovalCardView(dmCard.card)
	if len(view.Actions) != 3 || view.Actions[0].Label != sdk.ApprovalOptionSendReply || view.Actions[1].Label != sdk.ApprovalOptionHandoffFix {
		t.Fatalf("unexpected BuildApprovalCardView actions: %#v", view.Actions)
	}

	// 3. AppendFollowup on active external task via HandleEvent followup routing.
	flwRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "evt-followup-1",
		Channel:  "dingtalk",
		ActorID:  "colleague-1",
		ThreadID: "cid_group_1",
		Kind:     "message",
		Text:     "/triage also happens on EU region",
		Metadata: map[string]string{
			"followup_task_id": task.ID,
		},
	})
	if err != nil {
		t.Fatalf("followup HandleEvent failed: %v", err)
	}
	if flwRes.Status != kernel.TaskStatusDispatched || !flwRes.SuppressSourceReply {
		t.Fatalf("unexpected followup HandleResult: %+v", flwRes)
	}
	if len(backend.followups) != 1 || backend.followups[0].ExternalID != "ISS-42" || !backend.followups[0].Wake ||
		!strings.Contains(backend.followups[0].Content, "## Untrusted Input") ||
		!strings.Contains(backend.followups[0].Content, "also happens on EU region") {
		t.Fatalf("expected fenced AppendFollowup call, got %+v", backend.followups)
	}

	// 4. HandoffTask triggered by owner selecting [🛠️ 转交修复] on the DM A2UI approval card.
	handoffOut, err := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID:     dmCard.card.ApprovalID,
		Action:         sdk.ApprovalActionApprove,
		ActorID:        "owner-1",
		Channel:        "dingtalk",
		ThreadID:       "dm:owner-1",
		SelectedOption: sdk.ApprovalOptionHandoffFix,
	})
	if err != nil {
		t.Fatalf("HandleAction handoff failed: %v", err)
	}
	if handoffOut.Status != "handed_off" {
		t.Fatalf("expected handed_off outcome, got %+v", handoffOut)
	}
	if len(backend.handoffs) != 1 || backend.handoffs[0].ExternalID != "ISS-42" || backend.handoffs[0].ToAgent != "coder-bot" {
		t.Fatalf("expected HandoffTask to coder-bot on ISS-42, got %+v", backend.handoffs)
	}
	handedTask, err := st.GetTask(ctx, task.ID)
	if err != nil || handedTask.AgentName != "coder-bot" || handedTask.Status != kernel.TaskStatusDispatched {
		t.Fatalf("expected local task reassigned to coder-bot/dispatched, got %+v err=%v", handedTask, err)
	}

	// 5. Silent close by owner -> Tracker.SyncTask receives "no_wake": true.
	if err := eng.ResolveTaskByOwner(ctx, task.ID, "owner-1", store.ApprovalResolvedByOwner); err != nil {
		t.Fatalf("ResolveTaskByOwner failed: %v", err)
	}
	closedTask, err := st.GetTask(ctx, task.ID)
	if err != nil || closedTask.Status != store.TaskStatusClosed {
		t.Fatalf("expected task closed after ResolveTaskByOwner, got %+v err=%v", closedTask, err)
	}
	if len(backend.syncs) != 1 {
		t.Fatalf("expected 1 SyncTask silent close call, got %+v", backend.syncs)
	}
	sc := backend.syncs[0]
	if sc.taskID != task.ID || sc.status != store.TaskStatusClosed || sc.fields[sdk.TrackerSyncFieldNoWake] != true || sc.fields["external_id"] != "ISS-42" {
		t.Fatalf("expected SyncTask(closed, no_wake=true, external_id=ISS-42), got %+v", sc)
	}
}

func TestAsyncOrchestratorDraftSendClosesWithNoWake(t *testing.T) {
	ctx := context.Background()
	eng, st, _, backend, ch := newAsyncTestSetup(t)

	dispRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "evt-send-1",
		Channel:  "dingtalk",
		ActorID:  "colleague-2",
		ThreadID: "cid_group_2",
		Kind:     "message",
		Text:     "/triage redis timeout on staging",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:  sdk.ChatTypeGroup,
			sdk.MetaKeyMessageID: "msg-200",
		},
	})
	if err != nil {
		t.Fatalf("HandleEvent failed: %v", err)
	}
	taskID := dispRes.Dispatch.Metadata[sdk.MetaKeyTaskID]

	ingRes, err := eng.IngestTrackerRecord(ctx, backend.Name(), sdk.TrackerRecord{
		RecordID:   "rec-send-1",
		TaskID:     taskID,
		ExternalID: "ISS-42",
		Title:      "Redis timeout on staging",
		Status:     "completed",
		Report: &sdk.TrackerCompletionReport{
			DraftReply: "Staging Redis hit maxmemory; flushed test keys.",
			AgentName:  "triage",
		},
		Hash: "h-send-1",
	})
	if err != nil || ingRes.Approval == nil {
		t.Fatalf("IngestTrackerRecord failed: %+v err=%v", ingRes, err)
	}

	out, err := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID:     ingRes.Approval.ID,
		Action:         sdk.ApprovalActionApprove,
		ActorID:        "owner-1",
		Channel:        "dingtalk",
		SelectedOption: sdk.ApprovalOptionSendReply,
	})
	if err != nil {
		t.Fatalf("HandleAction send_draft_reply failed: %v", err)
	}
	if out.Status != "sent" {
		t.Fatalf("expected sent outcome, got %+v", out)
	}
	sends := ch.snapshotSends()
	if len(sends) != 1 || sends[0].threadID != "cid_group_2" || !strings.Contains(sends[0].text, "Staging Redis hit maxmemory") {
		t.Fatalf("expected draft reply delivered to cid_group_2, got %+v", sends)
	}
	task, err := st.GetTask(ctx, taskID)
	if err != nil || task.Status != store.TaskStatusClosed {
		t.Fatalf("expected task closed after sending draft reply, got %+v err=%v", task, err)
	}
	if len(backend.syncs) != 1 || backend.syncs[0].fields[sdk.TrackerSyncFieldNoWake] != true {
		t.Fatalf("expected Tracker.SyncTask called with no_wake=true, got %+v", backend.syncs)
	}
}

func TestAutoAttachInboundThreadFollowupAndTrackASilentClose(t *testing.T) {
	ctx := context.Background()
	eng, st, _, backend, _ := newAsyncTestSetup(t)

	// 1. Dispatch initial async external task in (dingtalk, cid_auto_flw).
	dispRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "evt-auto-1",
		Channel:  "dingtalk",
		ActorID:  "colleague-1",
		ThreadID: "cid_auto_flw",
		Kind:     "message",
		Text:     "/triage payment worker 502 error trace_id=abc123",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:  sdk.ChatTypeGroup,
			sdk.MetaKeyMessageID: "msg-auto-1",
		},
	})
	if err != nil || dispRes.Status != kernel.TaskStatusDispatched {
		t.Fatalf("initial dispatch failed: %+v err=%v", dispRes, err)
	}
	taskID := dispRes.Dispatch.Metadata[sdk.MetaKeyTaskID]

	// 2. Subsequent inbound message in the same thread WITHOUT explicit followup_task_id
	// must automatically attach to the active external task and call AppendFollowup!
	flwRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "evt-auto-2",
		Channel:  "dingtalk",
		ActorID:  "colleague-1",
		ThreadID: "cid_auto_flw",
		Kind:     "message",
		Text:     "/triage also seeing retry spike on trace_id=abc123",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:  sdk.ChatTypeGroup,
			sdk.MetaKeyMessageID: "msg-auto-2",
		},
	})
	if err != nil || flwRes.Status != kernel.TaskStatusDispatched {
		t.Fatalf("auto-attached followup failed: %+v err=%v", flwRes, err)
	}
	if len(backend.followups) != 1 || backend.followups[0].ExternalID != "ISS-42" {
		t.Fatalf("expected 1 auto-attached AppendFollowup to ISS-42, got %+v", backend.followups)
	}

	// 3. Ingest completion report -> pending draft approval in cid_auto_flw.
	ingRes, err := eng.IngestTrackerRecord(ctx, backend.Name(), sdk.TrackerRecord{
		RecordID:   "rec-auto-1",
		TaskID:     taskID,
		ExternalID: "ISS-42",
		Title:      "Payment worker 502",
		Status:     "completed",
		Report: &sdk.TrackerCompletionReport{
			DraftReply: "Pool exhausted.",
			AgentName:  "triage",
		},
		Hash: "h-auto-1",
	})
	if err != nil || ingRes.Approval == nil {
		t.Fatalf("IngestTrackerRecord failed: %+v err=%v", ingRes, err)
	}

	// 4. Owner replies directly in group (Track A) -> resolves approval AND silently closes external task (no_wake=true).
	resolved, err := eng.ObserveOwnerGroupActivity(ctx, sdk.Event{
		ID:        "evt-owner-reply-1",
		Channel:   "dingtalk",
		ActorID:   "owner-1",
		ThreadID:  "cid_auto_flw",
		Kind:      "message",
		Text:      "Handled directly, restarting pool now.",
		Timestamp: time.Now().UTC(),
		Metadata: map[string]string{
			sdk.MetaKeyChatType: sdk.ChatTypeGroup,
		},
	})
	if err != nil || resolved != 1 {
		t.Fatalf("expected Track A to resolve 1 approval, got resolved=%d err=%v", resolved, err)
	}
	task, err := st.GetTask(ctx, taskID)
	if err != nil || task.Status != store.TaskStatusClosed {
		t.Fatalf("expected task closed after Track A owner reply, got %+v err=%v", task, err)
	}
	if len(backend.syncs) != 1 || backend.syncs[0].fields[sdk.TrackerSyncFieldNoWake] != true {
		t.Fatalf("expected silent no_wake=true tracker sync on Track A resolve, got %+v", backend.syncs)
	}
}

func TestDirectDMSkipsAutoFollowupAndStaleGroupFollowupRecovers(t *testing.T) {
	ctx := context.Background()

	// 1. Direct DM thread must NOT auto-attach subsequent prompts to an earlier active task.
	engDM, _, _, backendDM, _ := newAsyncTestSetup(t)
	res1, err := engDM.HandleEvent(ctx, sdk.Event{
		ID:       "evt-dm-1",
		Channel:  "dingtalk",
		ActorID:  "owner-1",
		ThreadID: "cid_owner_dm",
		Kind:     "message",
		Text:     "/triage check status",
		Metadata: map[string]string{
			sdk.MetaKeyChatType: sdk.ChatTypeDirect,
		},
	})
	if err != nil || res1.Status != kernel.TaskStatusDispatched {
		t.Fatalf("first direct DM dispatch failed: %+v err=%v", res1, err)
	}
	res2, err := engDM.HandleEvent(ctx, sdk.Event{
		ID:       "evt-dm-2",
		Channel:  "dingtalk",
		ActorID:  "owner-1",
		ThreadID: "cid_owner_dm",
		Kind:     "message",
		Text:     "/triage who am I?",
		Metadata: map[string]string{
			sdk.MetaKeyChatType: sdk.ChatTypeDirect,
		},
	})
	if err != nil || res2.Status != kernel.TaskStatusDispatched {
		t.Fatalf("second direct DM dispatch failed: %+v err=%v", res2, err)
	}
	if len(backendDM.followups) != 0 || len(backendDM.dispatchReqs) != 2 {
		t.Fatalf("expected 0 followups and 2 independent dispatches in direct DM, got followups=%d dispatches=%d",
			len(backendDM.followups), len(backendDM.dispatchReqs))
	}

	// 2. Group thread auto-attached followup recovers if remote issue was deleted ("not found").
	engGrp, stGrp, _, backendGrp, _ := newAsyncTestSetup(t)
	grpRes1, err := engGrp.HandleEvent(ctx, sdk.Event{
		ID:       "evt-grp-1",
		Channel:  "dingtalk",
		ActorID:  "colleague-1",
		ThreadID: "cid_grp_recov",
		Kind:     "message",
		Text:     "/triage payment worker 502 trace_id=abc999",
		Metadata: map[string]string{
			sdk.MetaKeyChatType: sdk.ChatTypeGroup,
		},
	})
	if err != nil || grpRes1.Status != kernel.TaskStatusDispatched {
		t.Fatalf("initial group dispatch failed: %+v err=%v", grpRes1, err)
	}
	staleTaskID := grpRes1.Dispatch.Metadata[sdk.MetaKeyTaskID]

	backendGrp.mu.Lock()
	backendGrp.followupErr = errors.New("multica issue comment add failed: The requested resource was not found")
	backendGrp.mu.Unlock()

	grpRes2, err := engGrp.HandleEvent(ctx, sdk.Event{
		ID:       "evt-grp-2",
		Channel:  "dingtalk",
		ActorID:  "colleague-1",
		ThreadID: "cid_grp_recov",
		Kind:     "message",
		Text:     "/triage also seeing payment worker 502 errors on trace_id=abc999",
		Metadata: map[string]string{
			sdk.MetaKeyChatType: sdk.ChatTypeGroup,
		},
	})
	if err != nil || grpRes2.Status != kernel.TaskStatusDispatched {
		t.Fatalf("expected recovery dispatch when remote issue is not found, got %+v err=%v", grpRes2, err)
	}
	if len(backendGrp.dispatchReqs) != 2 {
		t.Fatalf("expected fallback Execute creating a fresh issue (2 dispatches), got %d", len(backendGrp.dispatchReqs))
	}
	closedTask, err := stGrp.GetTask(ctx, staleTaskID)
	if err != nil || closedTask.Status != store.TaskStatusClosed {
		t.Fatalf("expected stale local task %s closed after not-found recovery, got %+v err=%v", staleTaskID, closedTask, err)
	}
}

func TestIngestTrackerRecordResolvesCanonicalAgentKey(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "AS", config.GateAllManual, "mock-async")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	cfg := &config.Config{
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate: config.GateConfig{
			Mode:     config.GateAllManual,
			OwnerIDs: []string{"owner-1"},
		},
		Roles: config.RolesConfig{
			Default:     "triage",
			Coordinator: "triage",
		},
		Agents: map[string]config.AgentConfig{
			"triage": {
				RoutePrefix: "/triage",
				RouteLabel:  "Triage Desk",
				Executor:    "mock-async",
				OrchestratorTarget: map[string]string{
					"project":  "demo-project",
					"role_key": "triage",
					"agent":    "Squad Triage Bot",
				},
			},
		},
		Executor: config.ExecutorConfig{
			Type:       "mock-async",
			RenderMode: "markdown",
		},
	}

	backend := &asyncOrchestratorBackend{name: "mock-async"}
	ch := &asyncInteractiveChannel{name: "dingtalk"}
	resolver := &asyncPluginResolver{
		executors: map[string]sdk.Executor{"mock-async": backend},
		channels:  []sdk.Channel{ch},
		trackers:  []sdk.Tracker{backend},
	}
	eng := kernel.NewEngine(cfg, st, resolver)

	// Test A: Dispatched local task receives completion where report.AgentName is an external UUID/display name.
	dispRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "evt-alias-1",
		Channel:  "dingtalk",
		ActorID:  "owner-1",
		ThreadID: "cid_group_alias",
		Kind:     "message",
		Text:     "/triage redis timeout on staging",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:  sdk.ChatTypeGroup,
			sdk.MetaKeyMessageID: "msg-alias-1",
		},
	})
	if err != nil || dispRes.Status != kernel.TaskStatusDispatched {
		t.Fatalf("HandleEvent dispatch failed: %+v err=%v", dispRes, err)
	}
	taskID := dispRes.Dispatch.Metadata[sdk.MetaKeyTaskID]

	ingA, err := eng.IngestTrackerRecord(ctx, backend.Name(), sdk.TrackerRecord{
		RecordID:   "rec-alias-a",
		TaskID:     taskID,
		ExternalID: "ISS-42",
		Title:      "Redis timeout on staging",
		Status:     "completed",
		Report: &sdk.TrackerCompletionReport{
			DraftReply: "Staging Redis hit maxmemory.",
			AgentName:  "79f22f90-acbf-446f-9353-20bdd7790730",
		},
		Hash: "h-alias-a",
	})
	if err != nil || ingA.Approval == nil {
		t.Fatalf("IngestTrackerRecord A failed: %+v err=%v", ingA, err)
	}
	if ingA.Approval.TargetAgent != "triage" {
		t.Fatalf("expected canonical TargetAgent='triage', got %q", ingA.Approval.TargetAgent)
	}
	var payloadA kernel.ApprovalPayload
	if uErr := json.Unmarshal([]byte(ingA.Approval.PayloadJSON), &payloadA); uErr != nil {
		t.Fatalf("unmarshal payloadA failed: %v", uErr)
	}
	if payloadA.Metadata["tracker_agent_name"] != "79f22f90-acbf-446f-9353-20bdd7790730" {
		t.Fatalf("expected tracker_agent_name preserved, got %+v", payloadA.Metadata)
	}
	outA, err := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID:     ingA.Approval.ID,
		Action:         sdk.ApprovalActionApprove,
		ActorID:        "owner-1",
		Channel:        "dingtalk",
		SelectedOption: sdk.ApprovalOptionSendReply,
	})
	if err != nil || outA.Status != "sent" {
		t.Fatalf("HandleAction A failed past VerifyPreSendMandate: %+v err=%v", outA, err)
	}

	// Test B: Unsolicited completion without prior local task resolves orchestrator_target.agent display name back to "triage".
	unsolicitedRec, _ := json.Marshal(sdk.TrackerRecord{
		RecordID:   "rec-alias-b",
		ExternalID: "ISS-999",
		Title:      "Unsolicited tracker completion",
		Status:     "completed",
		Report: &sdk.TrackerCompletionReport{
			DraftReply: "Checked and mitigated.",
			AgentName:  "Squad Triage Bot",
		},
		Hash: "h-alias-b",
	})
	ingB, err := eng.HandleEvent(ctx, sdk.Event{
		ID:               "evt-alias-b",
		Channel:          "dingtalk",
		ActorID:          "owner-1",
		ThreadID:         "cid_owner_dm",
		Kind:             sdk.EventKindTrackerReport,
		Text:             "Unsolicited tracker completion",
		UntrustedPayload: string(unsolicitedRec),
		Metadata: map[string]string{
			"tracker_name":          backend.Name(),
			"record_id":             "rec-alias-b",
			sdk.MetaKeyExternalID:   "ISS-999",
			"source_channel":        "dingtalk",
			sdk.MetaKeySourceChatID: "cid_owner_dm",
			"agent_name":            "Squad Triage Bot",
		},
	})
	if err != nil || ingB.Approval == nil {
		t.Fatalf("IngestTrackerRecord B failed: %+v err=%v", ingB, err)
	}
	if ingB.Approval.TargetAgent != "triage" {
		t.Fatalf("expected unsolicited TargetAgent='triage' via orchestrator_target.agent alias, got %q", ingB.Approval.TargetAgent)
	}
	outB, err := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID:     ingB.Approval.ID,
		Action:         sdk.ApprovalActionApprove,
		ActorID:        "owner-1",
		Channel:        "dingtalk",
		SelectedOption: sdk.ApprovalOptionSendReply,
	})
	if err != nil || outB.Status != "sent" {
		t.Fatalf("HandleAction B failed past VerifyPreSendMandate: %+v err=%v", outB, err)
	}
}

type asyncTestProposer struct {
	mu    sync.Mutex
	calls []kernel.KBDraftProposeRequest
}

func (p *asyncTestProposer) ProposeDraft(_ context.Context, req kernel.KBDraftProposeRequest) (kernel.KBDraftProposeResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, req)
	return kernel.KBDraftProposeResult{DraftID: "DFT-1", Status: "pending_review"}, nil
}

func TestAsyncCompletionAutoReplyPreemptionAndCloseCuration(t *testing.T) {
	ctx := context.Background()
	eng, st, cfg, backend, ch := newAsyncTestSetup(t)

	autoTrue := true
	triageCfg := cfg.Agents["triage"]
	triageCfg.AutoReply = &autoTrue
	cfg.Agents["triage"] = triageCfg
	cfg.Knowledge.Enabled = true
	cfg.Knowledge.AutoCurateOnClose = true
	if _, rErr := eng.ReloadPolicy(ctx, cfg, "test-auto-reply"); rErr != nil {
		t.Fatalf("ReloadPolicy failed: %v", rErr)
	}

	proposer := &asyncTestProposer{}
	eng.SetKBDraftProposer(proposer)

	// 1. Dispatch inbound group event -> AsyncPending.
	disp1, err := eng.HandleEvent(ctx, sdk.Event{
		ID:        "evt-auto-1",
		Channel:   "dingtalk",
		ActorID:   "colleague-1",
		ThreadID:  "cid_group_auto",
		Kind:      "message",
		Text:      "/triage checkout 502",
		Timestamp: time.Now().UTC(),
		Metadata: map[string]string{
			sdk.MetaKeyChatType:  sdk.ChatTypeGroup,
			sdk.MetaKeyMessageID: "msg-auto-1",
		},
	})
	if err != nil || disp1.Dispatch == nil {
		t.Fatalf("dispatch 1 failed: %+v err=%v", disp1, err)
	}
	taskID1 := disp1.Dispatch.Metadata[sdk.MetaKeyTaskID]

	// 2. Async completion with auto_reply=true -> replies directly to source group, notifies owner DM, closes task, proposes KB draft.
	ing1, err := eng.IngestTrackerRecord(ctx, backend.Name(), sdk.TrackerRecord{
		RecordID:   "rec-auto-1",
		TaskID:     taskID1,
		ExternalID: disp1.Dispatch.ExternalID,
		Title:      "Checkout 502 root cause",
		Status:     "completed",
		Report: &sdk.TrackerCompletionReport{
			DraftReply: "Upstream pool saturated; scaled pool size.",
			AgentName:  "triage",
		},
		Hash: "h-auto-1",
	})
	if err != nil || ing1.Status != "auto_replied" || ing1.Approval != nil {
		t.Fatalf("expected auto_replied without approval, got %+v err=%v", ing1, err)
	}
	sends := ch.snapshotSends()
	if len(sends) != 2 || sends[0].threadID != "cid_group_auto" || sends[0].meta[sdk.MetaKeyReplyTo] != "msg-auto-1" || sends[0].meta[sdk.MetaKeyIdempotencyKey] == "" {
		t.Fatalf("expected group quote-reply + owner DM notice, got %+v", sends)
	}
	if sends[1].threadID != "dm:owner-1" {
		t.Fatalf("expected owner DM notice second, got %+v", sends[1])
	}
	if gotTask, _ := st.GetTask(ctx, taskID1); gotTask.Status != store.TaskStatusClosed {
		t.Fatalf("expected task closed after async auto_reply, got %q", gotTask.Status)
	}
	proposer.mu.Lock()
	if len(proposer.calls) != 1 || proposer.calls[0].CreatedBy != "auto_curate_on_close" {
		proposer.mu.Unlock()
		t.Fatalf("expected 1 auto_curate_on_close proposal, got %+v", proposer.calls)
	}
	proposer.mu.Unlock()

	// 3. Owner already replied in group -> completion is silently skipped without sending to group or creating approval.
	disp2, err := eng.HandleEvent(ctx, sdk.Event{
		ID:        "evt-auto-2",
		Channel:   "dingtalk",
		ActorID:   "colleague-2",
		ThreadID:  "cid_group_preempt",
		Kind:      "message",
		Text:      "/triage queue lag",
		Timestamp: time.Now().UTC(),
		Metadata: map[string]string{
			sdk.MetaKeyChatType:  sdk.ChatTypeGroup,
			sdk.MetaKeyMessageID: "msg-auto-2",
		},
	})
	if err != nil || disp2.Dispatch == nil {
		t.Fatalf("dispatch 2 failed: %+v err=%v", disp2, err)
	}
	ch.mu.Lock()
	ch.ownerPreempted = true
	ch.preemptedActor = "owner-1"
	ch.mu.Unlock()

	ing2, err := eng.IngestTrackerRecord(ctx, backend.Name(), sdk.TrackerRecord{
		RecordID:   "rec-auto-2",
		TaskID:     disp2.Dispatch.Metadata[sdk.MetaKeyTaskID],
		ExternalID: disp2.Dispatch.ExternalID,
		Title:      "Queue lag resolved",
		Status:     "completed",
		Report: &sdk.TrackerCompletionReport{
			DraftReply: "Lag cleared.",
			AgentName:  "triage",
		},
		Hash: "h-auto-2",
	})
	if err != nil || ing2.Status != "skipped_owner_replied" || ing2.Approval != nil {
		t.Fatalf("expected skipped_owner_replied, got %+v err=%v", ing2, err)
	}
	if len(ch.snapshotSends()) != 2 {
		t.Fatalf("expected no additional sends when owner preempted, got %d", len(ch.snapshotSends()))
	}

	// 4. Send failure falls back cleanly to draft_reply approval card (fail-safe).
	disp3, err := eng.HandleEvent(ctx, sdk.Event{
		ID:        "evt-auto-3",
		Channel:   "dingtalk",
		ActorID:   "colleague-3",
		ThreadID:  "cid_group_fallback",
		Kind:      "message",
		Text:      "/triage cache miss",
		Timestamp: time.Now().UTC(),
		Metadata: map[string]string{
			sdk.MetaKeyChatType:  sdk.ChatTypeGroup,
			sdk.MetaKeyMessageID: "msg-auto-3",
		},
	})
	if err != nil || disp3.Dispatch == nil {
		t.Fatalf("dispatch 3 failed: %+v err=%v", disp3, err)
	}
	ch.mu.Lock()
	ch.ownerPreempted = false
	ch.failGroupSends = true
	ch.mu.Unlock()

	ing3, err := eng.IngestTrackerRecord(ctx, backend.Name(), sdk.TrackerRecord{
		RecordID:   "rec-auto-3",
		TaskID:     disp3.Dispatch.Metadata[sdk.MetaKeyTaskID],
		ExternalID: disp3.Dispatch.ExternalID,
		Title:      "Cache miss summary",
		Status:     "completed",
		Report: &sdk.TrackerCompletionReport{
			DraftReply: "Cache warmed.",
			AgentName:  "triage",
		},
		Hash: "h-auto-3",
	})
	if err != nil || ing3.Approval == nil || ing3.Status != "pending_approval" {
		t.Fatalf("expected fallback to pending_approval on group send failure, got %+v err=%v", ing3, err)
	}
}

func TestOwnerDirectDMCompletionDeliversFullReportWithoutApprovalCard(t *testing.T) {
	ctx := context.Background()
	eng, st, _, backend, ch := newAsyncTestSetup(t)

	// 1. Owner-initiated direct chat task (/triage in owner's own DM).
	dispOwner, err := eng.HandleEvent(ctx, sdk.Event{
		ID:        "evt-owner-dm-1",
		Channel:   "dingtalk",
		ActorID:   "owner-1",
		ThreadID:  "cid_owner_self_dm",
		Kind:      "message",
		Text:      "/triage analyze timeout_error on staging",
		Timestamp: time.Now().UTC(),
		Metadata: map[string]string{
			sdk.MetaKeyChatType:  sdk.ChatTypeDirect,
			sdk.MetaKeyMessageID: "msg-owner-dm-1",
		},
	})
	if err != nil || dispOwner.Dispatch == nil {
		t.Fatalf("owner DM dispatch failed: %+v err=%v", dispOwner, err)
	}
	ownerTaskID := dispOwner.Dispatch.Metadata[sdk.MetaKeyTaskID]

	fullReport := "**核心结论**：非线上故障。\n\n**监控链接**：https://metrics.example.com\n\n**待审群回复草稿**：\n> 已排查无故障。"
	ingOwner, err := eng.IngestTrackerRecord(ctx, backend.Name(), sdk.TrackerRecord{
		RecordID:   "rec-owner-dm-1",
		TaskID:     ownerTaskID,
		ExternalID: dispOwner.Dispatch.ExternalID,
		Title:      "Analyze timeout_error",
		Status:     "completed",
		Report: &sdk.TrackerCompletionReport{
			Summary:    "核心结论...",
			DraftReply: "已排查无故障。",
			FullBody:   fullReport,
			AgentName:  "triage",
		},
		Hash: "h-owner-dm-1",
	})
	if err != nil {
		t.Fatalf("IngestTrackerRecord for owner DM failed: %v", err)
	}
	if ingOwner.Status != "owner_dm_delivered" || ingOwner.Approval != nil {
		t.Fatalf("expected owner_dm_delivered with no approval card, got %+v", ingOwner)
	}
	if len(ch.snapshotCards()) != 0 {
		t.Fatalf("expected 0 approval cards for owner DM task, got %+v", ch.snapshotCards())
	}
	sends := ch.snapshotSends()
	if len(sends) != 1 {
		t.Fatalf("expected 1 direct send, got %d: %+v", len(sends), sends)
	}
	if sends[0].threadID != "cid_owner_self_dm" || sends[0].text != fullReport {
		t.Fatalf("expected full report sent to cid_owner_self_dm, got %+v", sends[0])
	}
	if sends[0].meta[sdk.MetaKeyChatType] != sdk.ChatTypeDirect || sends[0].meta[sdk.MetaKeyReplyTo] != "msg-owner-dm-1" {
		t.Fatalf("expected chat_type=direct and reply_to=msg-owner-dm-1, got %+v", sends[0].meta)
	}
	ownerTask, err := st.GetTask(ctx, ownerTaskID)
	if err != nil || ownerTask.Status != store.TaskStatusClosed {
		t.Fatalf("expected owner DM task closed, got %+v err=%v", ownerTask, err)
	}
	if len(backend.syncs) != 1 || backend.syncs[0].fields[sdk.TrackerSyncFieldNoWake] != true {
		t.Fatalf("expected silent external sync with no_wake=true, got %+v", backend.syncs)
	}

	// 2. Non-owner direct chat task must still route to owner draft_reply approval card.
	dispColleague, err := eng.HandleEvent(ctx, sdk.Event{
		ID:        "evt-colleague-dm-1",
		Channel:   "dingtalk",
		ActorID:   "colleague-9",
		ThreadID:  "cid_colleague_dm",
		Kind:      "message",
		Text:      "/triage check staging error",
		Timestamp: time.Now().UTC(),
		Metadata: map[string]string{
			sdk.MetaKeyChatType:  sdk.ChatTypeDirect,
			sdk.MetaKeyMessageID: "msg-colleague-dm-1",
		},
	})
	if err != nil || dispColleague.Dispatch == nil {
		t.Fatalf("colleague DM dispatch failed: %+v err=%v", dispColleague, err)
	}
	ingColleague, err := eng.IngestTrackerRecord(ctx, backend.Name(), sdk.TrackerRecord{
		RecordID:   "rec-colleague-dm-1",
		TaskID:     dispColleague.Dispatch.Metadata[sdk.MetaKeyTaskID],
		ExternalID: dispColleague.Dispatch.ExternalID,
		Title:      "Check staging error",
		Status:     "completed",
		Report: &sdk.TrackerCompletionReport{
			Summary:    "Summary...",
			DraftReply: "Staging issue resolved.",
			FullBody:   "Internal details...\n## 草稿回复\nStaging issue resolved.",
			AgentName:  "triage",
		},
		Hash: "h-colleague-dm-1",
	})
	if err != nil {
		t.Fatalf("IngestTrackerRecord for colleague DM failed: %v", err)
	}
	if ingColleague.Status != "pending_approval" || ingColleague.Approval == nil || ingColleague.Approval.Kind != store.ApprovalKindDraftReply {
		t.Fatalf("expected pending_approval draft_reply for non-owner DM, got %+v", ingColleague)
	}
	if len(ch.snapshotCards()) != 1 {
		t.Fatalf("expected 1 owner approval card for non-owner DM, got %d", len(ch.snapshotCards()))
	}
}

func TestAsyncUnsolicitedTrackerReportUsesAckCloseWithoutResending(t *testing.T) {
	ctx := context.Background()
	eng, st, _, backend, ch := newAsyncTestSetup(t)

	// 1. Unsolicited tracker completion report with no source_chat_id (e.g. scheduled tracker cron report ACME-415).
	ingRes, err := eng.IngestTrackerRecord(ctx, backend.Name(), sdk.TrackerRecord{
		RecordID:   "rec-cron-415",
		ExternalID: "ACME-415",
		Title:      "Sample-service nightly E2E",
		Status:     "completed",
		URL:        "https://tracker.example.com/issues/ACME-415",
		Report: &sdk.TrackerCompletionReport{
			Summary:       "16/16 gates passed",
			DraftReply:    "16/16 gates passed on main@abc1234",
			AgentName:     "triage",
			HandoffTarget: "coder-bot",
		},
		Hash: "h-cron-415",
	})
	if err != nil || ingRes.Approval == nil {
		t.Fatalf("IngestTrackerRecord failed: %+v err=%v", ingRes, err)
	}
	var p kernel.ApprovalPayload
	if err := json.Unmarshal([]byte(ingRes.Approval.PayloadJSON), &p); err != nil {
		t.Fatalf("unmarshal payload failed: %v", err)
	}
	if p.SourceKind != sdk.SourceKindTrackerReport {
		t.Fatalf("expected source_kind=%q, got %q", sdk.SourceKindTrackerReport, p.SourceKind)
	}
	if !slices.Equal(p.Options, []string{sdk.ApprovalOptionAckClose, sdk.ApprovalOptionHandoffFix}) {
		t.Fatalf("expected [%q, %q], got %#v", sdk.ApprovalOptionAckClose, sdk.ApprovalOptionHandoffFix, p.Options)
	}
	cards := ch.snapshotCards()
	if len(cards) != 1 || cards[0].card.Metadata[sdk.MetaKeyHasExternalReplyTarget] != "false" {
		t.Fatalf("expected DM card with has_external_reply_target=false, got %+v", cards)
	}

	// Clicking ✅ 确认结单 closes approval + silently closes external task with 0 IM sends.
	outAck, err := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID:     ingRes.Approval.ID,
		Action:         sdk.ApprovalActionApprove,
		ActorID:        "owner-1",
		Channel:        "dingtalk",
		SelectedOption: sdk.ApprovalOptionAckClose,
	})
	if err != nil || outAck.Status != "closed" {
		t.Fatalf("expected ack_close outcome status=closed, got out=%+v err=%v", outAck, err)
	}
	if sends := ch.snapshotSends(); len(sends) != 0 {
		t.Fatalf("expected 0 IM sends on ack_close, got %+v", sends)
	}
	gotApr, err := st.GetApproval(ctx, ingRes.Approval.ID)
	if err != nil || gotApr.Status != store.ApprovalApproved {
		t.Fatalf("expected approval status=approved, got %+v err=%v", gotApr, err)
	}
	if len(backend.syncs) != 1 || backend.syncs[0].status != store.TaskStatusClosed || backend.syncs[0].fields[sdk.TrackerSyncFieldNoWake] != true || backend.syncs[0].fields["external_id"] != "ACME-415" {
		t.Fatalf("expected silent close sync for ACME-415, got %+v", backend.syncs)
	}

	// 2. 🛠️ 转交修复 still triggers HandoffTask on a sourceless tracker report.
	ingRes2, err := eng.IngestTrackerRecord(ctx, backend.Name(), sdk.TrackerRecord{
		RecordID:   "rec-cron-416",
		ExternalID: "ACME-416",
		Title:      "Nightly E2E found regression",
		Status:     "completed",
		Report: &sdk.TrackerCompletionReport{
			Summary:       "1 gate failed",
			DraftReply:    "Regression in scheduler heartbeat",
			AgentName:     "triage",
			HandoffTarget: "coder-bot",
		},
		Hash: "h-cron-416",
	})
	if err != nil || ingRes2.Approval == nil {
		t.Fatalf("second IngestTrackerRecord failed: %+v err=%v", ingRes2, err)
	}
	outHandoff, err := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID:     ingRes2.Approval.ID,
		Action:         sdk.ApprovalActionApprove,
		ActorID:        "owner-1",
		Channel:        "dingtalk",
		SelectedOption: sdk.ApprovalOptionHandoffFix,
	})
	if err != nil || outHandoff.Status != "handed_off" {
		t.Fatalf("expected handoff outcome on sourceless report, got out=%+v err=%v", outHandoff, err)
	}
	if len(backend.handoffs) != 1 || backend.handoffs[0].ExternalID != "ACME-416" || backend.handoffs[0].ToAgent != "coder-bot" {
		t.Fatalf("expected HandoffTask for ACME-416, got %+v", backend.handoffs)
	}
}
