package intake

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestResolveThreadSubscriptionBoundaries(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"), "S", config.GateAuto, "echo")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	cfg := &config.Config{
		Roles: config.RolesConfig{Default: "assistant"},
		Router: config.RouterConfig{
			DropUnmatchedGroupEvents: true,
		},
		Agents: map[string]config.AgentConfig{
			"triage": {
				RoutePrefix:    "/triage",
				MentionAliases: []string{"oncall"},
			},
			"dba": {
				RoutePrefix:    "/dba",
				MentionAliases: []string{"dba-bot"},
			},
		},
	}
	router := NewRouter(cfg)

	activeTask, err := st.CreateTask(ctx, "Investigate 502", "triage", store.TaskStatusInProgress, "feishu", "ISS-1", "req-1")
	if err != nil {
		t.Fatal(err)
	}
	endedTask, err := st.CreateTask(ctx, "Old resolved incident", "triage", store.TaskStatusClosed, "feishu", "ISS-2", "req-2")
	if err != nil {
		t.Fatal(err)
	}
	cancelledTask, err := st.CreateTask(ctx, "Cancelled task", "triage", store.ScheduledActionStatusCancelled, "feishu", "ISS-3", "req-3")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Unsubscribed public group thread must return none.
	if res := ResolveThreadSubscription(ctx, st, st, router, sdk.Event{
		Channel:  "feishu",
		ThreadID: "oc_unsubscribed_pub",
		ActorID:  "u1",
		Kind:     "message",
		Text:     "any update?",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	}); res.Kind != SubscriptionMatchNone {
		t.Fatalf("expected SubscriptionMatchNone on unsubscribed group thread, got %+v", res)
	}

	// 2. Owner subscription on active task matches unaddressed follow-up, skips DM/control/other-agent.
	if _, err := st.UpsertThreadSubscription(ctx, store.ThreadSubscription{
		Channel:   "feishu",
		ThreadID:  "oc_owner_active",
		TaskID:    activeTask.ID,
		Role:      store.ThreadSubscriptionRoleOwner,
		AgentName: "triage",
	}); err != nil {
		t.Fatal(err)
	}
	resOwner := ResolveThreadSubscription(ctx, st, st, router, sdk.Event{
		Channel:  "feishu",
		ThreadID: "oc_owner_active",
		ActorID:  "u1",
		Kind:     "message",
		Text:     "port 8081 also failing",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if resOwner.Kind != SubscriptionMatchOwner || resOwner.Task.ID != activeTask.ID {
		t.Fatalf("expected SubscriptionMatchOwner for active task, got %+v", resOwner)
	}

	// Control commands (/stop, /unsubscribe, /status) must never be claimed as follow-ups.
	for _, cmd := range []string{"/stop", "/unsubscribe", "/status"} {
		if resCtrl := ResolveThreadSubscription(ctx, st, st, router, sdk.Event{
			Channel:  "feishu",
			ThreadID: "oc_owner_active",
			ActorID:  "u1",
			Kind:     "message",
			Text:     cmd,
			Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
		}); resCtrl.Kind != SubscriptionMatchNone {
			t.Fatalf("expected control command %q to bypass subscription match, got %+v", cmd, resCtrl)
		}
	}

	// Direct message pass-through must never match thread subscriptions.
	if resDM := ResolveThreadSubscription(ctx, st, st, router, sdk.Event{
		Channel:  "feishu",
		ThreadID: "oc_owner_active",
		ActorID:  "u1",
		Kind:     "message",
		Text:     "hello in DM",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeDirect},
	}); resDM.Kind != SubscriptionMatchNone {
		t.Fatalf("expected DM event not to match thread subscription, got %+v", resDM)
	}

	// Explicit @mention or /prefix for a different agent must not be hijacked by owner subscription.
	if resOther := ResolveThreadSubscription(ctx, st, st, router, sdk.Event{
		Channel:  "feishu",
		ThreadID: "oc_owner_active",
		ActorID:  "u1",
		Kind:     "message",
		Text:     "@dba-bot check postgres",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	}); resOther.Kind != SubscriptionMatchNone {
		t.Fatalf("expected explicit different-agent mention not to hijack, got %+v", resOther)
	}

	// 3. Owner subscription on ended (closed) task is resumable; cancelled task is not.
	if _, err := st.UpsertThreadSubscription(ctx, store.ThreadSubscription{
		Channel:   "feishu",
		ThreadID:  "oc_owner_ended",
		TaskID:    endedTask.ID,
		Role:      store.ThreadSubscriptionRoleOwner,
		AgentName: "triage",
	}); err != nil {
		t.Fatal(err)
	}
	if resEnded := ResolveThreadSubscription(ctx, st, st, router, sdk.Event{
		Channel:  "feishu",
		ThreadID: "oc_owner_ended",
		ActorID:  "u1",
		Kind:     "message",
		Text:     "it happened again",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	}); resEnded.Kind != SubscriptionMatchOwner || resEnded.Task.ID != endedTask.ID {
		t.Fatalf("expected ended owner task to be resumable, got %+v", resEnded)
	}

	if _, err := st.UpsertThreadSubscription(ctx, store.ThreadSubscription{
		Channel:   "feishu",
		ThreadID:  "oc_owner_cancelled",
		TaskID:    cancelledTask.ID,
		Role:      store.ThreadSubscriptionRoleOwner,
		AgentName: "triage",
	}); err != nil {
		t.Fatal(err)
	}
	if resCan := ResolveThreadSubscription(ctx, st, st, router, sdk.Event{
		Channel:  "feishu",
		ThreadID: "oc_owner_cancelled",
		ActorID:  "u1",
		Kind:     "message",
		Text:     "hello?",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	}); resCan.Kind != SubscriptionMatchNone {
		t.Fatalf("expected cancelled task not to auto-resume, got %+v", resCan)
	}

	// 4. context_only matches active task for background context, but never resumes ended task.
	if _, err := st.UpsertThreadSubscription(ctx, store.ThreadSubscription{
		Channel:   "feishu",
		ThreadID:  "oc_ctx_active",
		TaskID:    activeTask.ID,
		Role:      store.ThreadSubscriptionRoleContextOnly,
		AgentName: "triage",
	}); err != nil {
		t.Fatal(err)
	}
	if resCtx := ResolveThreadSubscription(ctx, st, st, router, sdk.Event{
		Channel:  "feishu",
		ThreadID: "oc_ctx_active",
		ActorID:  "u2",
		Kind:     "message",
		Text:     "fyi redis restarted",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	}); resCtx.Kind != SubscriptionMatchContextOnly || resCtx.Task.ID != activeTask.ID {
		t.Fatalf("expected SubscriptionMatchContextOnly for active task, got %+v", resCtx)
	}

	if _, err := st.UpsertThreadSubscription(ctx, store.ThreadSubscription{
		Channel:   "feishu",
		ThreadID:  "oc_ctx_ended",
		TaskID:    endedTask.ID,
		Role:      store.ThreadSubscriptionRoleContextOnly,
		AgentName: "triage",
	}); err != nil {
		t.Fatal(err)
	}
	if resCtxEnd := ResolveThreadSubscription(ctx, st, st, router, sdk.Event{
		Channel:  "feishu",
		ThreadID: "oc_ctx_ended",
		ActorID:  "u2",
		Kind:     "message",
		Text:     "follow-up note",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	}); resCtxEnd.Kind != SubscriptionMatchNone {
		t.Fatalf("expected context_only NOT to match ended task, got %+v", resCtxEnd)
	}

	// 5. Stopped thread returns SubscriptionMatchStopped.
	if _, err := st.StopThreadSubscriptions(ctx, "feishu", "oc_owner_active", ""); err != nil {
		t.Fatal(err)
	}
	if resStopped := ResolveThreadSubscription(ctx, st, st, router, sdk.Event{
		Channel:  "feishu",
		ThreadID: "oc_owner_active",
		ActorID:  "u1",
		Kind:     "message",
		Text:     "another follow-up",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	}); resStopped.Kind != SubscriptionMatchStopped {
		t.Fatalf("expected SubscriptionMatchStopped after /stop, got %+v", resStopped)
	}
}

func TestAdmissionFilterSubscriptionNoiseBypassAndHandbackRelease(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"), "H", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	router := NewRouter(&config.Config{
		Agents: map[string]config.AgentConfig{
			"sre": {
				MatchThreads:    []string{"oc_excl"},
				MatchKeywords:   []string{`panic`},
				ExclusiveThread: true,
			},
		},
	})
	minLen20 := 20
	filter, err := NewAdmissionFilter(config.AdmissionConfig{
		Enabled:        true,
		MinLength:      &minLen20,
		MaxInlineChars: 64,
		IgnorePatterns: []string{`(?i)ignore_me`},
	}, router)
	if err != nil {
		t.Fatal(err)
	}

	shortEv := sdk.Event{
		Channel:  "feishu",
		ThreadID: "oc_excl",
		Text:     "port 8081",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	}
	if res := filter.EvaluateEventForSubscription(shortEv, false); res.Decision != AdmissionDecisionIgnore {
		t.Fatalf("expected unsubscribed exclusive/short event ignored, got %+v", res)
	}
	if res := filter.EvaluateEventForSubscription(shortEv, true); res.Decision != AdmissionDecisionAllow {
		t.Fatalf("expected subscribed follow-up to bypass Stage-1 noise filters, got %+v", res)
	}
	// Empty messages still drop and oversized messages still truncate.
	if res := filter.EvaluateEventForSubscription(sdk.Event{ThreadID: "oc_excl", Text: "   "}, true); res.Decision != AdmissionDecisionIgnore {
		t.Fatalf("expected empty message still ignored, got %+v", res)
	}
	longRes := filter.EvaluateEventForSubscription(sdk.Event{ThreadID: "oc_excl", Text: strings.Repeat("x", 120)}, true)
	if longRes.Decision != AdmissionDecisionAllow || !longRes.Truncated {
		t.Fatalf("expected max_inline_chars truncation still enforced, got %+v", longRes)
	}

	// Verify TaskHandbackToolProvider releases owner thread subscription.
	parent, err := st.CreateTask(ctx, "Parent incident", "sre", store.TaskStatusInProgress, "feishu", "ISS-9", "req-9")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertThreadSubscription(ctx, store.ThreadSubscription{
		Channel:   "feishu",
		ThreadID:  "oc_hb_1",
		TaskID:    parent.ID,
		Role:      store.ThreadSubscriptionRoleOwner,
		AgentName: "sre",
	}); err != nil {
		t.Fatal(err)
	}
	hb := NewTaskHandbackToolProvider(st, "sre", st)
	out, err := hb.CallTool(ctx, ToolNameTaskHandbackFollowup, `{"parent_task_id":"`+parent.ID+`","followup_text":"unrelated billing topic","reason":"off_topic"}`)
	if err != nil {
		t.Fatalf("handback CallTool failed: %v", err)
	}
	var parsed handbackFollowupOutput
	if err := json.Unmarshal([]byte(out.Content), &parsed); err != nil {
		t.Fatalf("unmarshal handback output: %v", err)
	}
	if parsed.ReleasedSubscriptions != 1 {
		t.Fatalf("expected ReleasedSubscriptions=1, got %+v", parsed)
	}
	subs, err := st.ListThreadSubscriptions(ctx, "feishu", "oc_hb_1")
	if err != nil || len(subs) != 0 {
		t.Fatalf("expected owner subscription released after handback, got subs=%+v err=%v", subs, err)
	}
}
