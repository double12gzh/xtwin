package dingtalk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/builtin"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestDingTalkHealthSendAndListenArgs(t *testing.T) {
	var (
		calledArgs []string
		allCalls   []string
	)
	ch := NewChannel(config.DingTalkChannelConfig{
		Enabled:       true,
		Profile:       "corp1:u1",
		ListenKind:    "at-me",
		DefaultChatID: "cid_default",
	})
	ch.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		calledArgs = args
		allCalls = append(allCalls, strings.Join(args, " "))
		if len(args) > 0 && args[0] == "auth" {
			return `{"success":true,"authenticated":true}`, "", nil
		}
		if len(args) > 1 && args[0] == "event" && args[1] == "status" {
			return `{"success":true,"consumers":[]}`, "", nil
		}
		return `{"success":true,"messageId":"msg_out_1"}`, "", nil
	}

	rep := ch.Health(context.Background())
	if rep.State != sdk.HealthHealthy || !strings.Contains(rep.Detail, "corp1:u1") {
		t.Fatalf("expected healthy dws channel, got %#v", rep)
	}
	if !strings.Contains(strings.Join(allCalls, "\n"), "auth status --readonly --format json --profile corp1:u1") {
		t.Fatalf("unexpected auth status args: %v", allCalls)
	}

	// Unauthenticated dws should report warning with login hint.
	ch.execFn = func(_ context.Context, _ string, _ []string) (string, string, error) {
		return `{"success":true,"authenticated":false,"message":"未登录"}`, "", nil
	}
	repWarn := ch.Health(context.Background())
	if repWarn.State != sdk.HealthWarning || !strings.Contains(repWarn.ActionHint, "dws auth login") {
		t.Fatalf("expected warning for unauthenticated dws, got %#v", repWarn)
	}

	// Quote reply in group chat should invoke `dws chat +messages-reply`.
	ch.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		calledArgs = args
		return `{"success":true,"messageId":"msg_reply_1"}`, "", nil
	}
	if err := ch.Send(context.Background(), "cid_grp", "收到，正在排查", map[string]string{
		"reply_to":   "msg_in_1",
		"event_type": "user_im_message_receive_at_me",
	}); err != nil {
		t.Fatalf("Send quote reply failed: %v", err)
	}
	joined := strings.Join(calledArgs, " ")
	if !strings.Contains(joined, "chat +messages-reply") || !strings.Contains(joined, "--message-id msg_in_1") || !strings.Contains(joined, "--group cid_grp") {
		t.Fatalf("unexpected quote reply args: %s", joined)
	}

	// DM proactive send should use `--open-dingtalk-id`.
	if err := ch.Send(context.Background(), "dm:odt_alice", "Daily summary ready", nil); err != nil {
		t.Fatalf("Send DM failed: %v", err)
	}
	joinedDM := strings.Join(calledArgs, " ")
	if !strings.Contains(joinedDM, "chat +messages-send") || !strings.Contains(joinedDM, "--open-dingtalk-id odt_alice") {
		t.Fatalf("unexpected DM send args: %s", joinedDM)
	}

	// Listen args: default / at-me subscribes to 3 unified stream topics; explicit ListenKind / Events stay backward-compatible.
	listenArgs, err := BuildListenArgs(config.DingTalkChannelConfig{ListenKind: "at-me", Profile: "corp1:u1"})
	if err != nil || !strings.Contains(strings.Join(listenArgs, " "), "event consume user_im_message_receive_at user_im_message_receive_o2o_all user_card_action_triggered --flatten -f ndjson --profile corp1:u1") {
		t.Fatalf("unexpected unified stream args: %v err=%v", listenArgs, err)
	}
	explicitKindArgs, err := BuildListenArgs(config.DingTalkChannelConfig{ListenKind: "all-direct", Profile: "corp1:u1"})
	if err != nil || !strings.Contains(strings.Join(explicitKindArgs, " "), "event +listen-im --kind all-direct --events message -f ndjson --profile corp1:u1") {
		t.Fatalf("unexpected explicit listen-im args: %v err=%v", explicitKindArgs, err)
	}
	consumeArgs, err := BuildListenArgs(config.DingTalkChannelConfig{
		Events: []string{"user_im_message_receive_at_me", "user_card_action_triggered"},
	})
	if err != nil || !strings.Contains(strings.Join(consumeArgs, " "), "event consume user_im_message_receive_at_me user_card_action_triggered --flatten -f ndjson") {
		t.Fatalf("unexpected consume args: %v err=%v", consumeArgs, err)
	}
}

func TestDingTalkParseInboundEvents(t *testing.T) {
	imLine := `{"type":"user_im_message_receive_at_me","event_id":"evt_1","subscribe_id":"sub_1","message_id":"msg_1","conversation_id":"cid_grp","sender":"Alice","sender_open_dingtalk_id":"odt_alice","content":"@XTwin /status"}`
	ev, ok := ParseInboundEvent(imLine)
	if !ok || ev.Channel != "dingtalk" || ev.ActorID != "odt_alice" || ev.ThreadID != "cid_grp" || ev.Text != "/status" || ev.Metadata["message_id"] != "msg_1" {
		t.Fatalf("unexpected IM parse: ok=%v ev=%#v", ok, ev)
	}

	cardLine := `{"type":"user_card_action_triggered","event_id":"evt_card_1","subscribe_id":"sub_card","payload":{"body":{"actionData":{"context":{"action":"approve","approval_id":"APR-009"}},"bizInfoDTO":{"bizId":"biz_1"},"conversationContextDTO":{"cid":"cid_grp"},"operatorDTO":{"uid":10001}}}}`
	evCard, ok := ParseInboundEvent(cardLine)
	if !ok || evCard.Kind != "action" || evCard.ActorID != "10001" || evCard.ThreadID != "cid_grp" || evCard.Metadata["approval_id"] != "APR-009" {
		t.Fatalf("unexpected card parse: ok=%v ev=%#v", ok, evCard)
	}
}

type mockAuditRecorder struct {
	mu      sync.Mutex
	entries []store.AuditEntry
}

func (m *mockAuditRecorder) RecordAudit(_ context.Context, entry store.AuditEntry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries = append(m.entries, entry)
	return nil
}

func (m *mockAuditRecorder) list() []store.AuditEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]store.AuditEntry, len(m.entries))
	copy(out, m.entries)
	return out
}

func TestDWSEnvDisablesKeychainAndDeduplicates(t *testing.T) {
	t.Setenv("DWS_DISABLE_KEYCHAIN", "0")
	env := dwsEnv()
	count := 0
	for _, entry := range env {
		if strings.HasPrefix(entry, "DWS_DISABLE_KEYCHAIN=") {
			count++
			if entry != "DWS_DISABLE_KEYCHAIN=1" {
				t.Fatalf("expected deduplicated DWS_DISABLE_KEYCHAIN=1, got %q", entry)
			}
		}
	}
	if count != 1 {
		t.Fatalf("expected exactly 1 DWS_DISABLE_KEYCHAIN entry, got %d", count)
	}
}

func TestDingTalkSubprocessEnvAndNilStdin(t *testing.T) {
	dir := t.TempDir()
	fakeDWS := filepath.Join(dir, "dws")
	script := `#!/bin/sh
set -eu
if [ "${DWS_DISABLE_KEYCHAIN:-}" != "1" ]; then
  echo '{"error":"missing DWS_DISABLE_KEYCHAIN=1"}' >&2
  exit 1
fi
if [ -p /dev/fd/0 ]; then
  echo '{"error":"stdin must not be a pipe"}' >&2
  exit 1
fi
if [ "$1" = "auth" ]; then
  echo '{"success":true,"authenticated":true}'
  exit 0
fi
if [ "$1" = "event" ]; then
  echo '[event] ready sub_1' >&2
  echo '{"type":"user_im_message_receive_at_me","event_id":"evt_sub_1","message_id":"msg_sub_1","conversation_id":"cid_1","sender":"Alice","sender_open_dingtalk_id":"odt_1","content":"hello"}'
  exec sleep 10
fi
echo '{"success":true,"messageId":"msg_out_real"}'
`
	if err := os.WriteFile(fakeDWS, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DWS_DISABLE_KEYCHAIN", "0")

	ch := NewChannel(config.DingTalkChannelConfig{
		Enabled:       true,
		CLIBin:        fakeDWS,
		DefaultChatID: "cid_1",
	})

	rep := ch.Health(context.Background())
	if rep.State != sdk.HealthHealthy {
		t.Fatalf("expected healthy subprocess check (DWS_DISABLE_KEYCHAIN=1, Stdin=nil), got %#v", rep)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	gotCh := make(chan sdk.Event, 1)
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- ch.Listen(ctx, func(_ context.Context, ev sdk.Event) {
			gotCh <- ev
			cancel()
		})
	}()

	select {
	case ev := <-gotCh:
		if ev.ID != "evt_sub_1" || ev.Text != "hello" {
			t.Fatalf("unexpected subprocess event: %#v", ev)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for fake dws consumer event")
	}
	select {
	case err := <-doneCh:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("expected clean context cancel from Listen, got %v", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("Listen did not exit cleanly after context cancel")
	}
}

func TestDingTalkScanner2MiBLimitAccepts1_5MiBAndDropsOver2MiBWithoutHang(t *testing.T) {
	dir := t.TempDir()

	// 1) ~1.5 MiB single NDJSON line must be accepted.
	scriptOK := filepath.Join(dir, "dws-ok")
	bodyOK := `#!/bin/sh
echo '[event] ready sub_ok' >&2
printf '{"type":"user_im_message_receive_at_me","event_id":"evt_15m","message_id":"msg_15m","conversation_id":"cid_1","sender":"Alice","sender_open_dingtalk_id":"odt_1","content":"%s"}\n' "$(head -c 1536000 /dev/zero | tr '\0' 'a')"
`
	if err := os.WriteFile(scriptOK, []byte(bodyOK), 0o700); err != nil {
		t.Fatal(err)
	}
	chOK := NewChannel(config.DingTalkChannelConfig{Enabled: true, CLIBin: scriptOK})
	args, err := BuildListenArgs(chOK.cfg)
	if err != nil {
		t.Fatal(err)
	}

	var gotEvents []sdk.Event
	var mu sync.Mutex
	ctxOK, cancelOK := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelOK()
	sawReady := chOK.runConsumerOnce(ctxOK, args, func(_ context.Context, ev sdk.Event) {
		mu.Lock()
		gotEvents = append(gotEvents, ev)
		mu.Unlock()
	})
	if !sawReady {
		t.Fatal("expected sawReady=true for 1.5 MiB stream")
	}
	mu.Lock()
	if len(gotEvents) != 1 || len(gotEvents[0].Text) != 1536000 {
		t.Fatalf("expected 1 event with 1.5 MiB text, got count=%d", len(gotEvents))
	}
	mu.Unlock()

	// 2) >2 MiB single NDJSON line must be dropped on scanner ErrTooLong and terminate child without hanging.
	scriptBig := filepath.Join(dir, "dws-big")
	bodyBig := `#!/bin/sh
echo '[event] ready sub_big' >&2
printf '{"type":"user_im_message_receive_at_me","event_id":"evt_big","message_id":"msg_big","conversation_id":"cid_1","sender":"Alice","sender_open_dingtalk_id":"odt_1","content":"%s"}\n' "$(head -c 2252800 /dev/zero | tr '\0' 'b')"
sleep 30
`
	if err := os.WriteFile(scriptBig, []byte(bodyBig), 0o700); err != nil {
		t.Fatal(err)
	}
	chBig := NewChannel(config.DingTalkChannelConfig{Enabled: true, CLIBin: scriptBig})
	ctxBig, cancelBig := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelBig()

	start := time.Now()
	var bigDelivered int
	sawReadyBig := chBig.runConsumerOnce(ctxBig, args, func(_ context.Context, _ sdk.Event) {
		bigDelivered++
	})
	elapsed := time.Since(start)
	if !sawReadyBig {
		t.Fatal("expected sawReady=true before oversized frame")
	}
	if bigDelivered != 0 {
		t.Fatalf("expected oversized >2 MiB frame to be dropped, got %d events", bigDelivered)
	}
	if elapsed >= 3*time.Second {
		t.Fatalf("expected oversized frame recovery via SIGTERM without hanging, took %v", elapsed)
	}
}

func TestDingTalkTimestampParsingFormats(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want time.Time
	}{
		{
			name: "rfc3339",
			raw:  `{"type":"user_im_message_receive_at_me","event_id":"e1","message_id":"m1","conversation_id":"c1","sender":"A","sender_open_dingtalk_id":"u1","content":"hi","timestamp":"2026-11-29T10:00:00Z"}`,
			want: time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC),
		},
		{
			name: "rfc3339_offset",
			raw:  `{"type":"user_im_message_receive_at_me","event_id":"e2","message_id":"m2","conversation_id":"c1","sender":"A","sender_open_dingtalk_id":"u1","content":"hi","send_time":"2026-11-29T18:00:00+08:00"}`,
			want: time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC),
		},
		{
			name: "epoch_seconds_int",
			raw:  `{"type":"user_im_message_receive_at_me","event_id":"e3","message_id":"m3","conversation_id":"c1","sender":"A","sender_open_dingtalk_id":"u1","content":"hi","create_at":1700000000}`,
			want: time.Unix(1700000000, 0).UTC(),
		},
		{
			name: "epoch_millis_string",
			raw:  `{"type":"user_im_message_receive_at_me","event_id":"e4","message_id":"m4","conversation_id":"c1","sender":"A","sender_open_dingtalk_id":"u1","content":"hi","createAt":"1700000000123"}`,
			want: time.UnixMilli(1700000000123).UTC(),
		},
		{
			name: "epoch_micros",
			raw:  `{"type":"user_im_message_receive_at_me","event_id":"e5","message_id":"m5","conversation_id":"c1","sender":"A","sender_open_dingtalk_id":"u1","content":"hi","event_time":1700000000123456}`,
			want: time.UnixMicro(1700000000123456).UTC(),
		},
		{
			name: "epoch_nanos",
			raw:  `{"type":"user_im_message_receive_at_me","event_id":"e6","message_id":"m6","conversation_id":"c1","sender":"A","sender_open_dingtalk_id":"u1","content":"hi","time":1700000000123456789}`,
			want: time.Unix(0, 1700000000123456789).UTC(),
		},
		{
			name: "nested_payload_body_timestamp",
			raw:  `{"type":"user_card_action_triggered","event_id":"ec1","payload":{"body":{"createAt":1700000000000,"actionData":{"context":{"action":"approve","approval_id":"APR-1"}},"bizInfoDTO":{"bizId":"b1"},"conversationContextDTO":{"cid":"c1"},"operatorDTO":{"uid":"u1"}}}}`,
			want: time.UnixMilli(1700000000000).UTC(),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev, ok := ParseInboundEvent(tc.raw)
			if !ok {
				t.Fatalf("expected event to parse")
			}
			if !ev.Timestamp.Equal(tc.want) {
				t.Fatalf("expected timestamp %s, got %s", tc.want.Format(time.RFC3339Nano), ev.Timestamp.Format(time.RFC3339Nano))
			}
		})
	}
}

func TestDingTalkCommandFreshnessAndAudit(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	audit := &mockAuditRecorder{}
	ch := NewChannel(config.DingTalkChannelConfig{
		Enabled:       true,
		MaxCommandAge: "90s",
	})
	ch.nowFn = func() time.Time { return now }
	ch.SetAuditStore(audit)

	ctx, _ := logger.EnsureRequestID(context.Background(), "dt")

	// Stale /pause (-5m) must be rejected and audited.
	staleLine := fmt.Sprintf(`{"type":"user_im_message_receive_at_me","event_id":"e_stale","message_id":"m_stale","conversation_id":"cid_1","sender":"Alice","sender_open_dingtalk_id":"odt_alice","content":"@XTwin /pause","timestamp":%q}`, now.Add(-5*time.Minute).Format(time.RFC3339))
	if _, ok := ch.AcceptInboundEvent(ctx, staleLine); ok {
		t.Fatal("expected stale /pause command to be rejected")
	}

	// Future clock-skewed /pause (+1h) must be rejected and audited.
	skewLine := fmt.Sprintf(`{"type":"user_im_message_receive_at_me","event_id":"e_skew","message_id":"m_skew","conversation_id":"cid_1","sender":"Alice","sender_open_dingtalk_id":"odt_alice","content":"/pause","timestamp":%q}`, now.Add(1*time.Hour).Format(time.RFC3339))
	if _, ok := ch.AcceptInboundEvent(ctx, skewLine); ok {
		t.Fatal("expected future-skewed /pause command to be rejected")
	}

	// Stale card action event must also be rejected and audited.
	staleCard := fmt.Sprintf(`{"type":"user_card_action_triggered","event_id":"e_card_stale","timestamp":%q,"payload":{"body":{"actionData":{"context":{"action":"approve","approval_id":"APR-2"}},"bizInfoDTO":{"bizId":"b2"},"conversationContextDTO":{"cid":"cid_1"},"operatorDTO":{"uid":"odt_alice"}}}}`, now.Add(-5*time.Minute).Format(time.RFC3339))
	if _, ok := ch.AcceptInboundEvent(ctx, staleCard); ok {
		t.Fatal("expected stale card action to be rejected")
	}

	// Flattened card action event with stale createAt inside raw["body"] (without raw["payload"]) must also be rejected!
	staleFlatBodyCard := fmt.Sprintf(`{"type":"user_card_action_triggered","event_id":"e_card_flat_stale","body":{"createAt":%d,"a2uiEvent":{"action":{"context":{"action":"approve","approval_id":"APR-2B"}}},"bizInfoDTO":{"bizId":"b2b","openConversationId":"cid_1"},"operatorDTO":{"openDingTalkId":"odt_alice"}}}`, now.Add(-5*time.Minute).UnixMilli())
	if _, ok := ch.AcceptInboundEvent(ctx, staleFlatBodyCard); ok {
		t.Fatal("expected stale flattened raw.body card action to be rejected")
	}

	entries := audit.list()
	if len(entries) != 4 {
		t.Fatalf("expected 4 audit rejection entries, got %d: %#v", len(entries), entries)
	}
	for i, e := range entries {
		if e.Status != "rejected" || e.Actor != "odt_alice" || e.RequestID == "" {
			t.Fatalf("unexpected audit entry[%d]: %#v", i, e)
		}
	}
	if entries[0].Action != "dingtalk.command_stale" || !strings.Contains(entries[0].Summary, "stale") {
		t.Fatalf("unexpected stale audit entry: %#v", entries[0])
	}
	if entries[1].Action != "dingtalk.command_skew" || !strings.Contains(entries[1].Summary, "skew") {
		t.Fatalf("unexpected skew audit entry: %#v", entries[1])
	}

	// Fresh /pause (-10s) and small positive drift (+30s <= 60s) must be accepted.
	freshLine := fmt.Sprintf(`{"type":"user_im_message_receive_at_me","event_id":"e_fresh","message_id":"m_fresh","conversation_id":"cid_1","sender":"Alice","sender_open_dingtalk_id":"odt_alice","content":"/pause","timestamp":%q}`, now.Add(-10*time.Second).Format(time.RFC3339))
	if ev, ok := ch.AcceptInboundEvent(ctx, freshLine); !ok || ev.Text != "/pause" {
		t.Fatalf("expected fresh /pause to be accepted, ok=%v ev=%#v", ok, ev)
	}
	driftLine := fmt.Sprintf(`{"type":"user_im_message_receive_at_me","event_id":"e_drift","message_id":"m_drift","conversation_id":"cid_1","sender":"Alice","sender_open_dingtalk_id":"odt_alice","content":"/status","timestamp":%q}`, now.Add(30*time.Second).Format(time.RFC3339))
	if ev, ok := ch.AcceptInboundEvent(ctx, driftLine); !ok || ev.Text != "/status" {
		t.Fatalf("expected minor positive clock drift within 60s to be accepted, ok=%v ev=%#v", ok, ev)
	}

	// Non-command message even if old is not rejected by command age filter.
	oldChat := fmt.Sprintf(`{"type":"user_im_message_receive_at_me","event_id":"e_chat","message_id":"m_chat","conversation_id":"cid_1","sender":"Alice","sender_open_dingtalk_id":"odt_alice","content":"summarize today notes","timestamp":%q}`, now.Add(-5*time.Minute).Format(time.RFC3339))
	if ev, ok := ch.AcceptInboundEvent(ctx, oldChat); !ok || ev.Text != "summarize today notes" {
		t.Fatalf("expected non-command message to pass freshness guard, ok=%v ev=%#v", ok, ev)
	}

	// Missing timestamp preserves backward compatibility for legacy IM & card payloads.
	legacyCmd := `{"type":"user_im_message_receive_at_me","event_id":"e_leg","message_id":"m_leg","conversation_id":"cid_1","sender":"Alice","sender_open_dingtalk_id":"odt_alice","content":"/status"}`
	if _, ok := ch.AcceptInboundEvent(ctx, legacyCmd); !ok {
		t.Fatal("expected legacy command without timestamp to be accepted")
	}
	legacyCard := `{"type":"user_card_action_triggered","event_id":"e_card_leg","payload":{"body":{"actionData":{"context":{"action":"approve","approval_id":"APR-3"}},"bizInfoDTO":{"bizId":"b3"},"conversationContextDTO":{"cid":"cid_1"},"operatorDTO":{"uid":"odt_alice"}}}}`
	if _, ok := ch.AcceptInboundEvent(ctx, legacyCard); !ok {
		t.Fatal("expected legacy card action without timestamp to be accepted")
	}

	// Custom MaxCommandAge=5s rejects -10s and +10s.
	chShort := NewChannel(config.DingTalkChannelConfig{
		Enabled:       true,
		MaxCommandAge: "5s",
	})
	chShort.nowFn = func() time.Time { return now }
	chShort.SetAuditStore(audit)
	shortStale := fmt.Sprintf(`{"type":"user_im_message_receive_at_me","event_id":"e_ss","message_id":"m_ss","conversation_id":"cid_1","sender":"Alice","sender_open_dingtalk_id":"odt_alice","content":"/pause","timestamp":%q}`, now.Add(-10*time.Second).Format(time.RFC3339))
	if _, ok := chShort.AcceptInboundEvent(ctx, shortStale); ok {
		t.Fatal("expected -10s command to be rejected under 5s max_command_age")
	}
	shortSkew := fmt.Sprintf(`{"type":"user_im_message_receive_at_me","event_id":"e_sk","message_id":"m_sk","conversation_id":"cid_1","sender":"Alice","sender_open_dingtalk_id":"odt_alice","content":"/pause","timestamp":%q}`, now.Add(10*time.Second).Format(time.RFC3339))
	if _, ok := chShort.AcceptInboundEvent(ctx, shortSkew); ok {
		t.Fatal("expected +10s future-skewed command to be rejected under 5s max_command_age")
	}
}

func TestDingTalkSelfEchoAndReplyPrefixFiltering(t *testing.T) {
	ch := NewChannel(config.DingTalkChannelConfig{
		Enabled:   true,
		SendAs:    "bot",
		RobotCode: "bot_code_123",
	})
	ch.execFn = func(_ context.Context, _ string, _ []string) (string, string, error) {
		return `{"success":true,"data":{"messageId":"msg_sent_42"}}`, "", nil
	}
	if err := ch.Send(context.Background(), "cid_1", "ok", nil); err != nil {
		t.Fatalf("Send failed: %v", err)
	}
	ch.SetReplyPrefix("[CustomTwin]")
	ch.SetOwnerIDs([]string{"u_owner"})

	ctx := context.Background()
	rejected := []struct {
		name string
		raw  string
	}{
		{
			name: "sender_type_bot",
			raw:  `{"type":"user_im_message_receive_at_me","event_id":"e1","message_id":"m1","conversation_id":"c1","sender":"Bot","sender_type":"bot","sender_open_dingtalk_id":"u_bot","content":"hello"}`,
		},
		{
			name: "sender_type_app",
			raw:  `{"type":"user_im_message_receive_at_me","event_id":"e2","message_id":"m2","conversation_id":"c1","sender":"App","sender_type":"APP","sender_open_dingtalk_id":"u_app","content":"hello"}`,
		},
		{
			name: "is_self_true",
			raw:  `{"type":"user_im_message_receive_at_me","event_id":"e3","message_id":"m3","conversation_id":"c1","sender":"Self","is_self":true,"sender_open_dingtalk_id":"u_self","content":"hello"}`,
		},
		{
			name: "is_bot_true",
			raw:  `{"type":"user_im_message_receive_at_me","event_id":"e4","message_id":"m4","conversation_id":"c1","sender":"Bot","is_bot":true,"sender_open_dingtalk_id":"u_bot","content":"hello"}`,
		},
		{
			name: "sender_is_bot_true",
			raw:  `{"type":"user_im_message_receive_at_me","event_id":"e5","message_id":"m5","conversation_id":"c1","sender":"Bot","sender_is_bot":true,"sender_open_dingtalk_id":"u_bot","content":"hello"}`,
		},
		{
			name: "robot_code_sender_match",
			raw:  `{"type":"user_im_message_receive_at_me","event_id":"e6","message_id":"m6","conversation_id":"c1","sender":"Bot","sender_chatbot_user_id":"bot_code_123","sender_open_dingtalk_id":"u_other","content":"hello"}`,
		},
		{
			name: "tracked_outbound_message_id",
			raw:  `{"type":"user_im_message_receive_at_me","event_id":"e7","message_id":"msg_sent_42","conversation_id":"c1","sender":"User","sender_open_dingtalk_id":"u_1","content":"echo"}`,
		},
		{
			name: "configured_reply_prefix",
			raw:  `{"type":"user_im_message_receive_at_me","event_id":"e8","message_id":"m8","conversation_id":"c1","sender":"XTwin","sender_open_dingtalk_id":"u_1","content":"@XTwin [CustomTwin] already replied earlier"}`,
		},
	}

	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			if _, ok := ch.AcceptInboundEvent(ctx, tc.raw); ok {
				t.Fatalf("expected %s to be filtered as self-echo", tc.name)
			}
		})
	}

	// Verify "[XTwin]" is NOT hardcoded when replyPrefix is "[CustomTwin]" or empty.
	notHardcoded := `{"type":"user_im_message_receive_at_me","event_id":"e9","message_id":"m9","conversation_id":"c1","sender":"Alice","sender_open_dingtalk_id":"u_alice","content":"[XTwin] quoted question"}`
	if ev, ok := ch.AcceptInboundEvent(ctx, notHardcoded); !ok || ev.ID != "e9" {
		t.Fatalf("expected unconfigured prefix '[XTwin]' not to be hardcoded-filtered, ok=%v ev=%#v", ok, ev)
	}

	// Normal human message with recipient robotCode field must still pass.
	humanMsg := `{"type":"user_im_message_receive_at_me","event_id":"e10","message_id":"m10","conversation_id":"c1","sender":"Alice","sender_open_dingtalk_id":"u_alice","robotCode":"bot_code_123","content":"@XTwin help"}`
	if ev, ok := ch.AcceptInboundEvent(ctx, humanMsg); !ok || ev.Text != "help" {
		t.Fatalf("expected human message mentioning bot to be accepted, ok=%v ev=%#v", ok, ev)
	}
}

func TestDingTalkA2UICardCallbacksAndEnvelopeUnwrapping(t *testing.T) {
	cases := []struct {
		name           string
		rawLine        string
		wantID         string
		wantKind       string
		wantActorID    string
		wantActorName  string
		wantThreadID   string
		wantText       string
		wantApprovalID string
		wantAction     string
		wantBizID      string
		wantOpenID     string
		wantUserID     string
		wantSubID      string
	}{
		{
			name: "a2uiEvent_action_context_with_openDingTalkId_and_openConversationId",
			rawLine: `{
				"type": "user_card_action_triggered",
				"subscribe_id": "sub_a2ui_1",
				"payload": {
					"body": {
						"callbackId": "cb_a2ui_101",
						"a2uiEvent": {
							"action": {
								"name": "approve_btn",
								"context": {
									"approval_id": "APR-101",
									"action": "approve"
								}
							}
						},
						"bizInfoDTO": {
							"bizId": "biz_card_101",
							"openConversationId": "cid_open_grp_1"
						},
						"operatorDTO": {
							"openDingTalkId": "DdOwnerOpenID01",
							"userId": "staff_001",
							"uid": 90001,
							"nick": "Ops Lead"
						}
					}
				}
			}`,
			wantID:         "cb_a2ui_101",
			wantKind:       "action",
			wantActorID:    "DdOwnerOpenID01",
			wantActorName:  "Ops Lead",
			wantThreadID:   "cid_open_grp_1",
			wantText:       "approve",
			wantApprovalID: "APR-101",
			wantAction:     "approve",
			wantBizID:      "biz_card_101",
			wantOpenID:     "DdOwnerOpenID01",
			wantUserID:     "staff_001",
			wantSubID:      "sub_a2ui_1",
		},
		{
			name: "a2uiEvent_direct_action_fields_and_nested_string_data_envelope",
			rawLine: `{
				"event_id": "evt_outer_202",
				"subscribe_id": "sub_outer_202",
				"data": "{\"event_type\":\"user_card_action_triggered\",\"payload\":{\"body\":{\"a2uiEvent\":{\"action\":{\"approval_id\":\"APR-202\",\"action\":\"reject\"}},\"bizInfoDTO\":{\"bizId\":\"biz_202\",\"conversationId\":\"cid_conv_202\"},\"operatorDTO\":{\"open_dingtalk_id\":\"DdOwnerOpenID02\",\"staffId\":\"emp_202\",\"name\":\"Reviewer\"}}}}"
			}`,
			wantID:         "evt_outer_202",
			wantKind:       "action",
			wantActorID:    "DdOwnerOpenID02",
			wantActorName:  "Reviewer",
			wantThreadID:   "cid_conv_202",
			wantText:       "reject",
			wantApprovalID: "APR-202",
			wantAction:     "reject",
			wantBizID:      "biz_202",
			wantOpenID:     "DdOwnerOpenID02",
			wantUserID:     "emp_202",
			wantSubID:      "sub_outer_202",
		},
		{
			name: "legacy_actionData_context_fallback_and_deterministic_id",
			rawLine: `{
				"type": "user_card_action_triggered",
				"payload": {
					"body": {
						"actionData": {
							"context": {
								"approval_id": "APR-303",
								"action": "defer"
							}
						},
						"bizInfoDTO": {
							"bizId": "biz_303"
						},
						"conversationContextDTO": {
							"cid": "cid_legacy_303"
						},
						"operatorDTO": {
							"uid": 30303
						}
					}
				}
			}`,
			wantID:         "dt:card:biz_303:APR-303:defer",
			wantKind:       "action",
			wantActorID:    "30303",
			wantActorName:  "",
			wantThreadID:   "cid_legacy_303",
			wantText:       "defer",
			wantApprovalID: "APR-303",
			wantAction:     "defer",
			wantBizID:      "biz_303",
			wantOpenID:     "",
			wantUserID:     "30303",
			wantSubID:      "",
		},
		{
			name: "nested_string_data_envelope_for_im_message",
			rawLine: `{
				"event_id": "evt_im_wrap_1",
				"subscribe_id": "sub_im_wrap_1",
				"data": "{\"event_type\":\"user_im_message_receive_at_me\",\"message_id\":\"m_wrap_1\",\"conversation_id\":\"cid_wrap_1\",\"sender\":\"Ops Lead\",\"sender_open_dingtalk_id\":\"DdOwnerOpenID01\",\"content\":\"@XTwin /status\"}"
			}`,
			wantID:        "evt_im_wrap_1",
			wantKind:      "user_im_message_receive_at_me",
			wantActorID:   "DdOwnerOpenID01",
			wantActorName: "Ops Lead",
			wantThreadID:  "cid_wrap_1",
			wantText:      "/status",
			wantOpenID:    "DdOwnerOpenID01",
			wantSubID:     "sub_im_wrap_1",
		},
		{
			name: "a2uiEvent_outcome_only_card_and_empty_inner_event_id_preserves_outer",
			rawLine: `{
				"event_id": "evt_outer_keep",
				"data": "{\"type\":\"user_card_action_triggered\",\"event_id\":\"\",\"payload\":{\"body\":{\"a2uiEvent\":{\"action\":{\"context\":{\"outcome\":\"acknowledged\"}}},\"bizInfoDTO\":{\"bizId\":\"biz_out_1\",\"openConversationId\":\"cid_out_1\"},\"operatorDTO\":{\"openDingTalkId\":\"DdUserOut1\"}}}}"
			}`,
			wantID:       "evt_outer_keep",
			wantKind:     "card",
			wantActorID:  "DdUserOut1",
			wantThreadID: "cid_out_1",
			wantText:     "acknowledged",
			wantBizID:    "biz_out_1",
			wantOpenID:   "DdUserOut1",
		},
		{
			name: "non_approval_a2uiEvent_with_action_field_and_outcome_stays_card_not_action",
			rawLine: `{
				"type": "user_card_action_triggered",
				"event_id": "evt_non_apr_out",
				"payload": {
					"body": {
						"a2uiEvent": {
							"action": {
								"action": "ack_btn",
								"context": {
									"outcome": "acknowledged"
								}
							}
						},
						"bizInfoDTO": {
							"bizId": "biz_out_2",
							"openConversationId": "cid_out_2"
						},
						"operatorDTO": {
							"openDingTalkId": "DdUserOut2"
						}
					}
				}
			}`,
			wantID:       "evt_non_apr_out",
			wantKind:     "card",
			wantActorID:  "DdUserOut2",
			wantThreadID: "cid_out_2",
			wantText:     "acknowledged",
			wantBizID:    "biz_out_2",
			wantOpenID:   "DdUserOut2",
		},
		{
			name: "a2uiEvent_string_action_with_top_level_context_and_map_data_envelope",
			rawLine: `{
				"event_id": "evt_map_env_404",
				"subscribe_id": "sub_map_404",
				"data": {
					"event_type": "user_card_action_triggered",
					"payload": {
						"body": {
							"a2uiEvent": {
								"action": "approve",
								"context": {
									"approval_id": "APR-404"
								}
							},
							"bizInfoDTO": {
								"bizId": "biz_404",
								"openConversationId": "cid_404"
							},
							"operatorDTO": {
								"openDingTalkId": "DdOwner404",
								"nick": "Approver 404"
							}
						}
					}
				}
			}`,
			wantID:         "evt_map_env_404",
			wantKind:       "action",
			wantActorID:    "DdOwner404",
			wantActorName:  "Approver 404",
			wantThreadID:   "cid_404",
			wantText:       "approve",
			wantApprovalID: "APR-404",
			wantAction:     "approve",
			wantBizID:      "biz_404",
			wantOpenID:     "DdOwner404",
			wantSubID:      "sub_map_404",
		},
		{
			name: "a2uiEvent_action_name_fallback_when_approval_id_present",
			rawLine: `{
				"type": "user_card_action_triggered",
				"event_id": "evt_name_405",
				"payload": {
					"body": {
						"a2uiEvent": {
							"action": {
								"name": "approve",
								"context": {
									"approval_id": "APR-405"
								}
							}
						},
						"bizInfoDTO": {
							"bizId": "biz_405",
							"openConversationId": "cid_405"
						},
						"operatorDTO": {
							"openDingTalkId": "DdOwner405"
						}
					}
				}
			}`,
			wantID:         "evt_name_405",
			wantKind:       "action",
			wantActorID:    "DdOwner405",
			wantThreadID:   "cid_405",
			wantText:       "approve",
			wantApprovalID: "APR-405",
			wantAction:     "approve",
			wantBizID:      "biz_405",
			wantOpenID:     "DdOwner405",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev, ok := ParseInboundEvent(tc.rawLine)
			if !ok {
				t.Fatalf("expected ParseInboundEvent to succeed for %s", tc.name)
			}
			if ev.ID != tc.wantID || ev.Kind != tc.wantKind || ev.ActorID != tc.wantActorID ||
				ev.ActorName != tc.wantActorName || ev.ThreadID != tc.wantThreadID || ev.Text != tc.wantText {
				t.Fatalf("unexpected parsed Event: %#v", ev)
			}
			if tc.wantApprovalID != "" && ev.Metadata["approval_id"] != tc.wantApprovalID {
				t.Fatalf("approval_id = %q, want %q", ev.Metadata["approval_id"], tc.wantApprovalID)
			}
			if tc.wantAction != "" && ev.Metadata["action"] != tc.wantAction {
				t.Fatalf("action = %q, want %q", ev.Metadata["action"], tc.wantAction)
			}
			if tc.wantBizID != "" && (ev.Metadata["biz_id"] != tc.wantBizID || ev.Metadata["callback_token"] != tc.wantBizID) {
				t.Fatalf("biz_id/callback_token = %q/%q, want %q", ev.Metadata["biz_id"], ev.Metadata["callback_token"], tc.wantBizID)
			}
			if ev.Metadata["sender_open_dingtalk_id"] != tc.wantOpenID {
				t.Fatalf("sender_open_dingtalk_id = %q, want %q", ev.Metadata["sender_open_dingtalk_id"], tc.wantOpenID)
			}
			if ev.Metadata["sender_user_id"] != tc.wantUserID {
				t.Fatalf("sender_user_id = %q, want %q", ev.Metadata["sender_user_id"], tc.wantUserID)
			}
			if tc.wantSubID != "" && ev.Metadata["subscribe_id"] != tc.wantSubID {
				t.Fatalf("subscribe_id = %q, want %q", ev.Metadata["subscribe_id"], tc.wantSubID)
			}
		})
	}

	// Malformed or non-object data strings must not panic and must reject empty/incomplete action context cleanly.
	for _, bad := range []string{
		`{"type":"user_card_action_triggered","data":"not-json"}`,
		`{"type":"user_card_action_triggered","data":"[1,2,3]"}`,
		`{"type":"user_card_action_triggered","payload":{"body":{"a2uiEvent":{"action":{"context":{}}}}}}`,
		`{"type":"user_card_action_triggered","payload":{"body":{"a2uiEvent":{"action":{"action":"open_url","context":{}}}}}}`,
		`{"type":"user_card_action_triggered","payload":{"body":{"a2uiEvent":{"action":{"context":{"approval_id":"APR-MISSING-ACTION"}}}}}}`,
	} {
		if _, ok := ParseInboundEvent(bad); ok {
			t.Fatalf("expected invalid/incomplete card payload to return ok=false: %s", bad)
		}
	}
}

func TestDingTalkA2UICardOwnerAlignmentEndToEnd(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetSolo,
		Workspace: config.WorkspaceConfig{
			Name:         "dt-e2e-align",
			TaskIDPrefix: "D",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAllManual, OwnerIDs: []string{"DdOwnerOpenID01"}},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents:   map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
		Executor: config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
	}

	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	host, err := pluginhost.Load(cfg, sdk.NewRegistry(), builtin.DefaultExecutors(cfg)...)
	if err != nil {
		t.Fatal(err)
	}
	eng := kernel.NewEngine(cfg, st, host)
	ch := NewChannel(config.DingTalkChannelConfig{Enabled: true})

	apr, err := eng.RequestApproval(ctx, "task_dispatch", "assistant", "Run check", kernel.ApprovalPayload{Prompt: "echo aligned"}, "dingtalk", "cid_open_grp_1")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Intruder A2UI card callback inside stringified `data` envelope is rejected by gate.owner_ids.
	intruderRaw := fmt.Sprintf(`{"event_id":"evt_dt_bad","data":%q}`, fmt.Sprintf(
		`{"type":"user_card_action_triggered","payload":{"body":{"a2uiEvent":{"action":{"context":{"approval_id":%q,"action":"approve"}}},"bizInfoDTO":{"bizId":"biz_intruder","openConversationId":"cid_open_grp_1"},"operatorDTO":{"openDingTalkId":"DdIntruder99","uid":88888,"nick":"Intruder"}}}}`,
		apr.ID,
	))
	badEv, ok := ch.AcceptInboundEvent(ctx, intruderRaw)
	if !ok {
		t.Fatal("expected intruder card event to parse")
	}
	_, badErr := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID:    badEv.Metadata["approval_id"],
		Action:        badEv.Metadata["action"],
		ActorID:       badEv.ActorID,
		CallbackToken: badEv.Metadata["callback_token"],
		Channel:       ch.Name(),
		ThreadID:      badEv.ThreadID,
		Metadata:      badEv.Metadata,
	})
	if !errors.Is(badErr, errcode.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for non-owner openDingTalkId, got %v", badErr)
	}

	// 2. Owner A2UI card callback with matching openDingTalkId (even though uid differs!) authorizes cleanly.
	ownerRaw := fmt.Sprintf(`{"event_id":"evt_dt_ok","data":%q}`, fmt.Sprintf(
		`{"type":"user_card_action_triggered","payload":{"body":{"a2uiEvent":{"action":{"context":{"approval_id":%q,"action":"approve"}}},"bizInfoDTO":{"bizId":"biz_owner","openConversationId":"cid_open_grp_1"},"operatorDTO":{"openDingTalkId":"DdOwnerOpenID01","uid":12345,"nick":"Ops Lead"}}}}`,
		apr.ID,
	))
	okEv, ok := ch.AcceptInboundEvent(ctx, ownerRaw)
	if !ok {
		t.Fatal("expected owner card event to parse")
	}
	outcome, err := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID:    okEv.Metadata["approval_id"],
		Action:        okEv.Metadata["action"],
		ActorID:       okEv.ActorID,
		CallbackToken: okEv.Metadata["callback_token"],
		Channel:       ch.Name(),
		ThreadID:      okEv.ThreadID,
		Metadata:      okEv.Metadata,
	})
	if err != nil || outcome.Status != store.ApprovalApproved {
		t.Fatalf("expected owner A2UI card approval to succeed, outcome=%#v err=%v", outcome, err)
	}
	storedApr, err := st.GetApproval(ctx, apr.ID)
	if err != nil {
		t.Fatal(err)
	}
	if storedApr.DecidedBy != "DdOwnerOpenID01" {
		t.Fatalf("expected decided_by='DdOwnerOpenID01', got %q", storedApr.DecidedBy)
	}
}

func TestDingTalkChatTypeNormalizationAndThreadActivityReader(t *testing.T) {
	ctx := context.Background()

	grpEv, ok := ParseInboundEvent(`{"event_id":"ev_grp_1","message_id":"msg_g1","conversation_id":"cid_support_01","conversation_type":"2","sender_open_dingtalk_id":"DdUser1","content":"@ops-bot check order-api"}`)
	if !ok || grpEv.Metadata["chat_type"] != "group" || grpEv.Metadata["bot_addressed"] != "true" {
		t.Fatalf("expected group chat_type and bot_addressed=true, got ok=%v meta=%#v", ok, grpEv.Metadata)
	}
	if !strings.Contains(grpEv.Metadata[sdk.MetaKeyMentionedNames], "@ops-bot") {
		t.Fatalf("expected stripped @ops-bot preserved in MetaKeyMentionedNames for Layer 3 routing, got %#v", grpEv.Metadata)
	}

	// Leading multi-@ pure CC preserves mention_count >= 4, and explicit isInAtList=false marks bot_addressed=false!
	ccEv, ok := ParseInboundEvent(`{"event_id":"ev_cc_1","message_id":"msg_cc1","conversation_id":"cid_support_01","conversation_type":"2","isInAtList":false,"sender_open_dingtalk_id":"DdOwner01","content":"@XTwin @Alice @Bob @Charlie cc 请知悉"}`)
	if !ok || ccEv.Metadata["mention_count"] != "4" || ccEv.Metadata["bot_addressed"] != "false" {
		t.Fatalf("expected mention_count=4 and bot_addressed=false when isInAtList=false, got %#v", ccEv.Metadata)
	}

	dmEv, ok := ParseInboundEvent(`{"event_id":"ev_dm_1","type":"im_o2o_message","message_id":"msg_d1","conversation_id":"cid_dm_01","sender_open_dingtalk_id":"DdUser1","content":"hello"}`)
	if !ok || dmEv.Metadata["chat_type"] != "direct" {
		t.Fatalf("expected direct chat_type for o2o event, got ok=%v meta=%#v", ok, dmEv.Metadata)
	}

	// Explicit DisableAutoRadarPoll=true (or non-at-me stream with RadarPollHistory=false) must be a 0-call no-op.
	disableAuto := true
	disabledCh := NewChannel(config.DingTalkChannelConfig{Enabled: true, DisableAutoRadarPoll: &disableAuto})
	var reader sdk.ThreadActivityReader = disabledCh
	called := 0
	disabledCh.execFn = func(_ context.Context, _ string, _ []string) (string, string, error) {
		called++
		return `{}`, "", nil
	}
	active, actor, err := reader.HasActorActivitySince(ctx, "cid_support_01", "msg_g1", time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), []string{"DdOwner01"})
	if err != nil || active || actor != "" || called != 0 {
		t.Fatalf("expected DisableAutoRadarPoll=true to skip CLI call, got active=%v actor=%q called=%d err=%v", active, actor, called, err)
	}
	allGroupCh := NewChannel(config.DingTalkChannelConfig{Enabled: true, ListenKind: "all-group"})
	allGroupCh.execFn = disabledCh.execFn
	if activeAG, _, errAG := allGroupCh.HasActorActivitySince(ctx, "cid_support_01", "msg_g1", time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), []string{"DdOwner01"}); errAG != nil || activeAG || called != 0 {
		t.Fatalf("expected ListenKind=all-group with RadarPollHistory=false to skip CLI call, got active=%v called=%d err=%v", activeAG, called, errAG)
	}

	// RadarPollHistory=true queries dws chat +chat-messages and matches owner activity after reference time.
	pollCh := NewChannel(config.DingTalkChannelConfig{
		Enabled:          true,
		Profile:          "work",
		RadarPollHistory: true,
	})
	var capturedArgs []string
	pollCh.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		capturedArgs = append([]string(nil), args...)
		return `{
			"items": [
				{"message_id":"msg_g1","sender_open_dingtalk_id":"DdUser1","created_at":"2026-12-01T10:00:00Z"},
				{"message_id":"msg_g2","sender_open_dingtalk_id":"DdOwner01","created_at":"2026-12-01T10:02:00Z","reply_to_message_id":"msg_g1"}
			]
		}`, "", nil
	}
	active, actor, err = pollCh.HasActorActivitySince(ctx, "cid_support_01", "msg_g1", time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), []string{"DdOwner01"})
	if err != nil || !active || actor != "DdOwner01" {
		t.Fatalf("expected owner activity detected, got active=%v actor=%q err=%v", active, actor, err)
	}
	joined := strings.Join(capturedArgs, " ")
	if !strings.Contains(joined, "chat +chat-messages") || !strings.Contains(joined, "--open-conversation-id cid_support_01") || !strings.Contains(joined, "--profile work") {
		t.Fatalf("unexpected dws history poll args: %v", capturedArgs)
	}

	// Unquoted history item missing timestamp must NOT falsely auto-resolve when afterTime is set!
	pollCh.execFn = func(_ context.Context, _ string, _ []string) (string, string, error) {
		return `{"items":[{"message_id":"msg_old_notime","sender_open_dingtalk_id":"DdOwner01"}]}`, "", nil
	}
	activeNoTS, _, err := pollCh.HasActorActivitySince(ctx, "cid_support_01", "msg_g1", time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), []string{"DdOwner01"})
	if err != nil || activeNoTS {
		t.Fatalf("expected unquoted item without timestamp NOT to falsely auto-resolve, got active=%v err=%v", activeNoTS, err)
	}
}

func TestDingTalkImageAttachmentExtraction(t *testing.T) {
	// 1. Screenshot-only picture message sets Text="[image attachment]" and extracts AttachmentRef.
	picEv, ok := ParseInboundEvent(`{"event_id":"ev_pic_1","message_id":"msg_pic_1","conversation_id":"cid_ops_01","conversation_type":"2","sender_open_dingtalk_id":"DdUser1","content":{"downloadCode":"dl_code_123","picURL":"https://cdn.example.com/shot.png"}}`)
	if !ok || picEv.Text != "[image attachment]" || len(picEv.Attachments) != 1 {
		t.Fatalf("expected screenshot-only dingtalk message accepted with 1 attachment, got ok=%v text=%q atts=%#v", ok, picEv.Text, picEv.Attachments)
	}
	if picEv.Attachments[0].Kind != "image" || picEv.Attachments[0].FileID != "dl_code_123" || picEv.Attachments[0].URL != "https://cdn.example.com/shot.png" {
		t.Fatalf("unexpected dingtalk picture AttachmentRef: %#v", picEv.Attachments[0])
	}

	// 2. richText message containing both text and inline picture extracts both cleanly.
	richEv, ok := ParseInboundEvent(`{"event_id":"ev_rich_1","message_id":"msg_rich_1","conversation_id":"cid_ops_01","conversation_type":"2","sender_open_dingtalk_id":"DdUser1","content":{"richText":[{"text":"@ops-bot see error below"},{"type":"picture","downloadCode":"dl_rich_99","mediaId":"@lAD_media_99"}]}}`)
	if !ok || richEv.Text != "see error below" || len(richEv.Attachments) != 1 || richEv.Attachments[0].FileID != "dl_rich_99" {
		t.Fatalf("unexpected dingtalk richText parse: ok=%v text=%q atts=%#v", ok, richEv.Text, richEv.Attachments)
	}

	// 3. DownloadAttachment executes dws chat +messages-resource-download inside temporary CWD.
	mockDWS := filepath.Join(t.TempDir(), "mock-dws.sh")
	script := "#!/bin/sh\nprintf '\\211PNG\\r\\n\\032\\ndingtalk-img' > attachment.bin\nprintf '{\"success\":true}'\n"
	if err := os.WriteFile(mockDWS, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	dlCh := NewChannel(config.DingTalkChannelConfig{Enabled: true, CLIBin: mockDWS})
	data, mime, err := dlCh.DownloadAttachment(context.Background(), richEv, richEv.Attachments[0], 1024*1024)
	if err != nil || mime != "image/png" || !strings.Contains(string(data), "dingtalk-img") {
		t.Fatalf("expected DingTalk DownloadAttachment PNG bytes, got len=%d mime=%q err=%v", len(data), mime, err)
	}

	// 4. Populate MetaKeyRootMessageID from DingTalk quoted/reply message_id.
	quoteEv, ok := ParseInboundEvent(`{"event_id":"ev_qt_1","message_id":"msg_child_9","conversation_id":"cid_ops_01","conversation_type":"2","sender_open_dingtalk_id":"DdUser1","originalMsgId":"msg_root_7","content":{"text":"@ops-bot following up","quoteMsgId":"msg_root_7"}}`)
	if !ok || quoteEv.Metadata[sdk.MetaKeyRootMessageID] != "msg_root_7" || quoteEv.Metadata[sdk.MetaKeyReplyTo] != "msg_root_7" {
		t.Fatalf("expected DingTalk root_message_id=msg_root_7 and reply_to=msg_root_7, got ok=%v meta=%#v", ok, quoteEv.Metadata)
	}
}

func TestDingTalkA2UIInteractiveProgress20CardPoolAndAdaptiveLayout(t *testing.T) {
	ctx := context.Background()

	// 1. DisplayWidth & adaptive button layout (<=17 side-by-side 2-column Row; >17 stacked single-column).
	if got := DisplayWidth("Approve"); got != 7 {
		t.Fatalf("expected DisplayWidth('Approve')=7, got %d", got)
	}
	if got := DisplayWidth("批准并立即发布到生产环境"); got != 24 {
		t.Fatalf("expected CJK DisplayWidth=24, got %d", got)
	}

	shortComponents, shortChildren := LayoutActionButtons("act", []CardButtonSpec{
		{Label: "Approve", Action: "approve", Primary: true, Context: map[string]any{"approval_id": "APR-1", "action": "approve"}},
		{Label: "Reject", Action: "reject", Context: map[string]any{"approval_id": "APR-1", "action": "reject"}},
	})
	if len(shortChildren) != 1 || !strings.Contains(shortChildren[0], "row") {
		t.Fatalf("expected 2 short buttons (<=17 width) placed side-by-side in 1 Row, got children=%v comps=%+v", shortChildren, shortComponents)
	}

	wideComponents, wideChildren := LayoutActionButtons("act", []CardButtonSpec{
		{Label: "批准并立即执行高风险发布任务", Action: "approve", Primary: true, Context: map[string]any{"approval_id": "APR-1", "action": "approve"}},
		{Label: "拒绝并归档当前待办请求条目", Action: "reject", Context: map[string]any{"approval_id": "APR-1", "action": "reject"}},
	})
	if len(wideChildren) != 2 {
		t.Fatalf("expected wide buttons (>17 width) stacked single-column, got children=%v comps=%+v", wideChildren, wideComponents)
	}

	// 2. InteractiveChannel (group + DM openDingTalkId) + ProgressChannel + 20-card active LRU eviction.
	var (
		mu      sync.Mutex
		calls   [][]string
		cardSeq int
	)
	ch := NewChannel(config.DingTalkChannelConfig{
		Enabled:       true,
		Profile:       "corp1:u1",
		DefaultChatID: "cid_default",
	})
	ch.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		mu.Lock()
		defer mu.Unlock()
		cp := append([]string(nil), args...)
		calls = append(calls, cp)
		if len(args) >= 3 && args[0] == "chat" && args[1] == "message" && args[2] == "send-a2ui-card" {
			cardSeq++
			return fmt.Sprintf(`{"success":true,"data":{"bizId":"biz_%d"}}`, cardSeq), "", nil
		}
		return `{"success":true}`, "", nil
	}

	var ic sdk.InteractiveChannel = ch
	var pc sdk.ProgressChannel = ch

	// DM target via dm:<openDingTalkId> uses --open-dingtalk-id.
	dmBiz, err := ic.SendApprovalCard(ctx, "dm:DdOwner01", sdk.ApprovalCard{
		ApprovalID: "APR-DM-1",
		Kind:       sdk.ApprovalKindDraftReply,
		Subject:    "Reply to order-api thread",
		AgentName:  "ops-bot",
		Summary:    "We rolled back v1.4.2.",
	})
	if err != nil || dmBiz != "biz_1" {
		t.Fatalf("SendApprovalCard DM failed: biz=%q err=%v", dmBiz, err)
	}
	mu.Lock()
	firstCall := strings.Join(calls[0], " ")
	mu.Unlock()
	if !strings.Contains(firstCall, "chat message send-a2ui-card") || !strings.Contains(firstCall, "--open-dingtalk-id DdOwner01") || strings.Contains(firstCall, "--conversation-id") {
		t.Fatalf("expected --open-dingtalk-id for DM card, got: %s", firstCall)
	}

	// Finalize biz_1 via UpdateCallbackCard so active PROCESSING count goes back to 0.
	if err := ic.UpdateCallbackCard(ctx, dmBiz, sdk.ActionOutcome{
		ApprovalID: "APR-DM-1",
		Status:     "approved",
		Title:      "Sent | APR-DM-1",
		Body:       "Draft reply delivered.",
	}, "DdOwner01"); err != nil {
		t.Fatalf("UpdateCallbackCard failed: %v", err)
	}
	if ch.ActiveCardCount() != 0 {
		t.Fatalf("expected 0 active PROCESSING cards after UpdateCallbackCard FINISH, got %d", ch.ActiveCardCount())
	}

	// Open 20 active PROCESSING progress cards in group conversation.
	refs := make([]string, 0, 21)
	for i := 1; i <= 20; i++ {
		ref, startErr := pc.StartProgress(ctx, sdk.Event{
			ID:        fmt.Sprintf("ev_%d", i),
			RequestID: fmt.Sprintf("req_%d", i),
			ThreadID:  "cid_grp_pool",
		}, "ops-bot", fmt.Sprintf("Checking shard %d", i))
		if startErr != nil {
			t.Fatalf("StartProgress #%d failed: %v", i, startErr)
		}
		refs = append(refs, ref)
	}
	if ch.ActiveCardCount() != 20 {
		t.Fatalf("expected 20 active PROCESSING cards, got %d", ch.ActiveCardCount())
	}

	// Opening the 21st active PROCESSING card must evict & finalize the oldest (refs[0] == "biz_2") with --flow-status FINISH!
	ref21, err := pc.StartProgress(ctx, sdk.Event{
		ID:        "ev_21",
		RequestID: "req_21",
		ThreadID:  "cid_grp_pool",
	}, "ops-bot", "Checking shard 21")
	if err != nil || ref21 == "" {
		t.Fatalf("StartProgress #21 failed: ref=%q err=%v", ref21, err)
	}
	if ch.ActiveCardCount() != 20 {
		t.Fatalf("expected active PROCESSING card pool capped at 20 after eviction, got %d", ch.ActiveCardCount())
	}

	mu.Lock()
	sawEvictFinish := false
	for _, call := range calls {
		joined := strings.Join(call, " ")
		if strings.Contains(joined, "chat message update-a2ui-card") &&
			strings.Contains(joined, "--biz-id "+refs[0]) &&
			strings.Contains(joined, "--flow-status FINISH") {
			sawEvictFinish = true
		}
	}
	mu.Unlock()
	if !sawEvictFinish {
		t.Fatalf("expected oldest PROCESSING card %s finalized with --flow-status FINISH upon 21st card creation", refs[0])
	}

	// UpdateProgress emits an INPUTTING A2UI update without finalizing the active card.
	if err := ch.UpdateProgress(ctx, sdk.Event{ThreadID: "cid_grp_pool"}, ref21, "ops-bot", "Round 1: running tool kb__search"); err != nil {
		t.Fatalf("UpdateProgress failed: %v", err)
	}
	mu.Lock()
	sawUpdateInputting := false
	for _, call := range calls {
		joined := strings.Join(call, " ")
		if strings.Contains(joined, "chat message update-a2ui-card") &&
			strings.Contains(joined, "--biz-id "+ref21) &&
			strings.Contains(joined, "--flow-status INPUTTING") {
			sawUpdateInputting = true
		}
	}
	mu.Unlock()
	if !sawUpdateInputting {
		t.Fatalf("expected UpdateProgress to send --flow-status INPUTTING for %s", ref21)
	}

	// FinishProgress with error sends --flow-status ERROR.
	if err := pc.FinishProgress(ctx, sdk.Event{ThreadID: "cid_grp_pool"}, ref21, "ops-bot", sdk.DispatchResult{}, errors.New("upstream timeout")); err != nil {
		t.Fatalf("FinishProgress error path failed: %v", err)
	}
	if ch.ActiveCardCount() != 19 {
		t.Fatalf("expected 19 active cards after FinishProgress on #21, got %d", ch.ActiveCardCount())
	}
}

func TestDingTalkBusForeignConsumerWarningAndStreamLeaseRotation(t *testing.T) {
	ctx := context.Background()

	// 1. Config defaults & 5m minimum floor for StreamIdleTimeout / StreamMaxAge.
	defCfg := config.DingTalkChannelConfig{}
	if defCfg.StreamIdleTimeoutDuration() != 30*time.Minute || defCfg.StreamMaxAgeDuration() != 2*time.Hour {
		t.Fatalf("unexpected default stream rotation durations: idle=%v age=%v", defCfg.StreamIdleTimeoutDuration(), defCfg.StreamMaxAgeDuration())
	}
	clampedCfg := config.DingTalkChannelConfig{StreamIdleTimeout: "30s", StreamMaxAge: "1m"}
	if clampedCfg.StreamIdleTimeoutDuration() != 5*time.Minute || clampedCfg.StreamMaxAgeDuration() != 5*time.Minute {
		t.Fatalf("expected stream rotation durations clamped to >=5m, got idle=%v age=%v", clampedCfg.StreamIdleTimeoutDuration(), clampedCfg.StreamMaxAgeDuration())
	}

	// 2. Foreign consumer PID on bus surfaces sdk.HealthWarning with remediation hint when CheckEventBus or WithEventBusProbe is active,
	// while default readonly Health avoids live event-bus control-plane calls.
	chWarn := NewChannel(config.DingTalkChannelConfig{Enabled: true, Profile: "corp1:u1"})
	var eventStatusCalls int
	chWarn.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		if len(args) > 0 && args[0] == "auth" {
			return `{"success":true,"authenticated":true}`, "", nil
		}
		if len(args) > 1 && args[0] == "event" && args[1] == "status" {
			eventStatusCalls++
			return `{"success":true,"consumers":[{"pid":999999,"event_key":"user_im_message_receive_at","subscribe_id":"sub_foreign"}]}`, "", nil
		}
		return `{"success":true}`, "", nil
	}
	repReadonly := chWarn.Health(ctx)
	if repReadonly.State != sdk.HealthHealthy || eventStatusCalls != 0 {
		t.Fatalf("expected default readonly Health to skip event status, got rep=%#v calls=%d", repReadonly, eventStatusCalls)
	}
	repProbe := chWarn.Health(WithEventBusProbe(ctx))
	if repProbe.State != sdk.HealthWarning || !strings.Contains(repProbe.Detail, "foreign_consumer_on_bus") || repProbe.ActionHint == "" {
		t.Fatalf("expected WithEventBusProbe to surface foreign_consumer_on_bus HealthWarning, got %#v", repProbe)
	}
	chWarnCfg := NewChannel(config.DingTalkChannelConfig{Enabled: true, Profile: "corp1:u1", CheckEventBus: true})
	chWarnCfg.execFn = chWarn.execFn
	rep := chWarnCfg.Health(ctx)
	if rep.State != sdk.HealthWarning || !strings.Contains(rep.Detail, "foreign_consumer_on_bus") || rep.ActionHint == "" {
		t.Fatalf("expected CheckEventBus=true foreign_consumer_on_bus HealthWarning, got %#v", rep)
	}

	// 3. Stream lease rotation sends SIGTERM (never SIGKILL first) on idle expiry and reconnects seamlessly.
	dir := t.TempDir()
	termLog := filepath.Join(dir, "signals.log")
	fakeDWS := filepath.Join(dir, "dws-rotate.sh")
	script := fmt.Sprintf(`#!/bin/sh
trap 'echo SIGTERM >> %q; exit 0' TERM
echo '[event] ready event_count=3 bus_pid=12345' >&2
echo '{"type":"user_im_message_receive_at","event_id":"evt_rot_1","message_id":"msg_rot_1","conversation_id":"cid_rot","sender":"Alice","sender_open_dingtalk_id":"odt_1","content":"@ops-bot ping"}'
while true; do
  sleep 1
done
`, termLog)
	if err := os.WriteFile(fakeDWS, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	chRot := NewChannel(config.DingTalkChannelConfig{
		Enabled: true,
		CLIBin:  fakeDWS,
	})
	chRot.setLeaseTimingForTest(80*time.Millisecond, 500*time.Millisecond, 20*time.Millisecond)

	listenCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	var deliveries int
	var mu sync.Mutex
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- chRot.Listen(listenCtx, func(_ context.Context, _ sdk.Event) {
			mu.Lock()
			deliveries++
			n := deliveries
			mu.Unlock()
			if n >= 2 {
				cancel()
			}
		})
	}()

	select {
	case <-doneCh:
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for stream lease rotation and seamless reconnect")
	}

	mu.Lock()
	gotDeliveries := deliveries
	mu.Unlock()
	if gotDeliveries < 2 {
		t.Fatalf("expected >= 2 deliveries across stream rotation reconnect, got %d", gotDeliveries)
	}
	sigBytes, err := os.ReadFile(termLog)
	if err != nil || !strings.Contains(string(sigBytes), "SIGTERM") {
		t.Fatalf("expected child consumer rotated cleanly via SIGTERM, log=%q err=%v", string(sigBytes), err)
	}
}

func TestDingTalkA2UICardOfflineLintWithRealDWSIfInstalled(t *testing.T) {
	dwsBin := ResolveDWSBinary("")
	if dwsBin == "dws" {
		if _, err := os.Stat("/opt/homebrew/bin/dws"); err != nil {
			t.Skip("dws CLI not installed locally; skipping offline aicard schema check")
		}
	}
	msgs := BuildNewA2UICardMessages("xtwin-apr-test", "Approval Required | APR-001", "**Subject**: Deploy order-api", []CardButtonSpec{
		{Label: "Approve", Action: "approve", Primary: true, Context: map[string]any{"approval_id": "APR-001", "action": "approve"}},
		{Label: "Reject", Action: "reject", Context: map[string]any{"approval_id": "APR-001", "action": "reject"}},
	})
	rawBytes, err := jsonMarshalForTest(msgs)
	if err != nil {
		t.Fatal(err)
	}
	cardPath := filepath.Join(t.TempDir(), "card.a2ui.json")
	if err := os.WriteFile(cardPath, rawBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	ch := NewChannel(config.DingTalkChannelConfig{Enabled: true})
	res, lintErr := ch.runJSON(context.Background(), []string{"aicard", "lint", "--file", cardPath, "--preflight", "new-card", "--format", "json"})
	if lintErr != nil {
		if strings.Contains(lintErr.Error(), "schema.") || strings.Contains(lintErr.Error(), "A2UI syntax") {
			t.Fatalf("dws aicard lint rejected generated A2UI v1.0 card: %v", lintErr)
		}
		t.Skipf("dws aicard lint subcommand not available: %v", lintErr)
	}
	data := asJSONMap(res["data"])
	if valid, ok := data["valid"].(bool); ok && !valid {
		t.Fatalf("dws aicard lint rejected generated A2UI v1.0 card: %#v", res)
	}
}

func jsonMarshalForTest(v any) ([]byte, error) {
	return json.Marshal(v)
}

func TestDingTalkDirectMessageCardTargetMenuSurfaceIDAndSIGTERMGraceEscalation(t *testing.T) {
	ctx := context.Background()
	ch := NewChannel(config.DingTalkChannelConfig{Enabled: true})

	var recordedArgs [][]string
	var mu sync.Mutex
	ch.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		mu.Lock()
		cp := append([]string(nil), args...)
		recordedArgs = append(recordedArgs, cp)
		n := len(recordedArgs)
		mu.Unlock()
		return fmt.Sprintf(`{"success":true,"bizId":"biz_dm_%d","messageId":"m_dm_%d"}`, n, n), "", nil
	}

	// 1. O2O Direct message with non-empty 1:1 conversation_id MUST use --open-dingtalk-id (never --conversation-id)!
	dmEv := sdk.Event{
		ID:       "ev_dm_1",
		Channel:  "dingtalk",
		ActorID:  "DdUserDM1",
		ThreadID: "cid_o2o_pair_1",
		Kind:     "user_im_message_receive_o2o_all",
		Text:     "hello",
		Metadata: map[string]string{
			sdk.MetaKeyChatType: "direct",
			"conversation_id":   "cid_o2o_pair_1",
			metaKeySenderOpenID: "DdUserDM1",
			metaKeyEventType:    "user_im_message_receive_o2o_all",
		},
	}
	if _, err := ch.StartProgress(ctx, dmEv, "ops-bot", "running"); err != nil {
		t.Fatalf("StartProgress on DM failed: %v", err)
	}
	if !slices.Contains(recordedArgs[0], "--open-dingtalk-id") || slices.Contains(recordedArgs[0], "--conversation-id") {
		t.Fatalf("expected --open-dingtalk-id (not --conversation-id) for single-chat A2UI card, got %v", recordedArgs[0])
	}

	// 2. /menu initial SendApprovalCard(Kind="menu") and subsequent delta update MUST share deterministic surfaceId "xtwin-menu"
	// even if evicted from CardPool, and must NOT prepend "**ID**: `MENU`"!
	menuBiz, err := ch.SendApprovalCard(ctx, "cid_o2o_pair_1", sdk.ApprovalCard{
		ApprovalID: "MENU",
		Kind:       "menu",
		Title:      "XTwin Control Menu (1/2)",
		Subject:    "Control Menu",
		Summary:    "**Gate**: `AUTO`",
		Metadata: map[string]string{
			sdk.MetaKeyChatType: "direct",
			metaKeySenderOpenID: "DdUserDM1",
		},
	})
	if err != nil {
		t.Fatalf("SendApprovalCard(menu) failed: %v", err)
	}
	initMenuCmd := strings.Join(recordedArgs[1], " ")
	if !strings.Contains(initMenuCmd, "--open-dingtalk-id DdUserDM1") {
		t.Fatalf("expected /menu DM card to target --open-dingtalk-id DdUserDM1, got %s", initMenuCmd)
	}
	if strings.Contains(initMenuCmd, "**ID**:") || !strings.Contains(initMenuCmd, "xtwin-menu") {
		t.Fatalf("expected clean menu card with deterministic surfaceId xtwin-menu, got %s", initMenuCmd)
	}

	// Simulate daemon restart / fresh CardPool, then update existing_biz_id -> surfaceId must STILL match initial card!
	ch.cards.pool = NewCardPool(maxActiveCards)
	if _, err := ch.SendApprovalCard(ctx, "cid_grp", sdk.ApprovalCard{
		ApprovalID: "MENU",
		Kind:       "menu",
		Title:      "XTwin Control Menu (2/2)",
		Summary:    "**Page**: 2/2",
		Metadata:   map[string]string{"existing_biz_id": menuBiz},
	}); err != nil {
		t.Fatalf("SendApprovalCard(menu update) failed: %v", err)
	}
	deltaCmd := strings.Join(recordedArgs[2], " ")
	if !strings.Contains(deltaCmd, `\"surfaceId\":\"xtwin-menu\"`) || strings.Contains(deltaCmd, `"approval_id":"MENU"`) {
		t.Fatalf("expected post-restart menu delta update to target surfaceId xtwin-menu without approval buttons, got %v", recordedArgs[2])
	}

	// 3. Wedged child ignoring SIGTERM (`trap '' TERM`) must receive SIGTERM first and still rotate cleanly after grace window!
	dir := t.TempDir()
	wedgedScript := filepath.Join(dir, "dws-wedged.sh")
	body := `#!/bin/sh
trap '' TERM
echo '[event] ready event_count=3 bus_pid=22222' >&2
echo '{"type":"user_im_message_receive_at","event_id":"evt_wedged_1","message_id":"msg_wedged_1","conversation_id":"cid_w","sender":"Bob","sender_open_dingtalk_id":"odt_2","content":"@ops-bot ping"}'
while true; do
  sleep 1
done
`
	if err := os.WriteFile(wedgedScript, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	chWedged := NewChannel(config.DingTalkChannelConfig{Enabled: true, CLIBin: wedgedScript})
	chWedged.setLeaseTimingForTest(50*time.Millisecond, 500*time.Millisecond, 15*time.Millisecond)
	chWedged.stream.graceOverride = 40 * time.Millisecond

	wCtx, wCancel := context.WithTimeout(ctx, 4*time.Second)
	defer wCancel()
	var wCount int
	wDone := make(chan error, 1)
	go func() {
		wDone <- chWedged.Listen(wCtx, func(_ context.Context, _ sdk.Event) {
			mu.Lock()
			wCount++
			cur := wCount
			mu.Unlock()
			if cur >= 2 {
				wCancel()
			}
		})
	}()
	select {
	case <-wDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Listen hung when wedged child ignored SIGTERM")
	}
}

func TestDingTalkSubprocessBudgetProtectsInteractiveCardAndDMFromBackgroundSaturation(t *testing.T) {
	// Bounded semaphore: total=3, reservedInteractive=1 -> maxBackground=2.
	var (
		mu        sync.Mutex
		inTotal   int
		inBg      int
		notify    = make(chan struct{})
		maxSeenBg atomic.Int32
	)
	broadcast := func() {
		close(notify)
		notify = make(chan struct{})
	}
	limiter := func(ctx context.Context, interactive bool) (func(), error) {
		mu.Lock()
		for {
			canAcquire := (interactive && inTotal < 3) || (!interactive && inBg < 2 && inTotal < 3)
			if canAcquire {
				break
			}
			waitCh := notify
			mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-waitCh:
				mu.Lock()
			}
		}
		inTotal++
		if !interactive {
			inBg++
			if int32(inBg) > maxSeenBg.Load() {
				maxSeenBg.Store(int32(inBg))
			}
		}
		mu.Unlock()
		return func() {
			mu.Lock()
			inTotal--
			if !interactive {
				inBg--
			}
			broadcast()
			mu.Unlock()
		}, nil
	}

	// Real short-lived helper script acting as `dws`: background calls block until releaseGate file exists;
	// interactive card/DM calls return immediately.
	tmp := t.TempDir()
	releaseFile := filepath.Join(tmp, "release-bg")
	fakeDWS := filepath.Join(tmp, "dws-budget.sh")
	script := fmt.Sprintf(`#!/bin/sh
case "$*" in
  *"cid_bg"*|*"+messages-resource-download"*)
    if [ "$2" = "+messages-resource-download" ]; then
      printf '\211PNG\r\n\032\nbg' > resource.bin
    fi
    while [ ! -f %q ]; do
      sleep 0.02
    done
    printf '{"success":true,"messages":[]}'
    ;;
  *)
    printf '{"success":true,"bizId":"biz_fast_1","messageId":"m_fast_1"}'
    ;;
esac
`, releaseFile)
	if err := os.WriteFile(fakeDWS, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	ch := NewChannel(config.DingTalkChannelConfig{
		Enabled:          true,
		CLIBin:           fakeDWS,
		SendAs:           "bot",
		RobotCode:        "ding_robot_1",
		ReplyMode:        "send",
		RadarPollHistory: true,
	})

	bgCtx := sdk.WithSubprocessLimiter(sdk.WithInteractiveExecution(context.Background(), false), limiter)
	intCtx := sdk.WithSubprocessLimiter(sdk.WithInteractiveExecution(context.Background(), true), limiter)

	// Launch 3 background dws subprocess calls (2 group polling/sends + 1 attachment download).
	// Only 2 may enter concurrently; the 3rd must wait on the background semaphore.
	var bgWG sync.WaitGroup
	bgErrs := make(chan error, 3)
	for i := 0; i < 2; i++ {
		bgWG.Add(1)
		go func(idx int) {
			defer bgWG.Done()
			_, _, err := ch.HasActorActivitySince(bgCtx, "cid_bg", "m_bg_0", time.Now().Add(-time.Minute), []string{"DdOwner1"})
			bgErrs <- err
			_ = idx
		}(i)
	}
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		_, _, err := ch.DownloadAttachment(bgCtx, sdk.Event{
			ID:       "ev_bg_dl",
			ThreadID: "cid_bg",
			Metadata: map[string]string{"message_id": "m_bg_1", "conversation_id": "cid_bg"},
		}, sdk.AttachmentRef{Kind: "image", FileID: "media_bg_1"}, 1024*1024)
		bgErrs <- err
	}()

	// Wait until both background slots are saturated.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		saturated := inBg == 2
		mu.Unlock()
		if saturated {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)

	mu.Lock()
	gotBg := inBg
	gotTot := inTotal
	mu.Unlock()
	if gotBg != 2 || gotTot != 2 || maxSeenBg.Load() > 2 {
		_ = os.WriteFile(releaseFile, []byte("go"), 0o600)
		bgWG.Wait()
		t.Fatalf("expected background dws subprocesses capped at 2 (leaving 1 reserved interactive slot), got inBg=%d inTotal=%d maxSeenBg=%d", gotBg, gotTot, maxSeenBg.Load())
	}

	// While background is 100% saturated (2 running + 1 queued), interactive card + DM dws calls MUST succeed immediately!
	fastCardCtx, cardCancel := context.WithTimeout(intCtx, 1500*time.Millisecond)
	defer cardCancel()
	bizID, err := ch.SendApprovalCard(fastCardCtx, "dm:DdOwner1", sdk.ApprovalCard{
		ApprovalID: "APR-URGENT-1",
		Title:      "Urgent Approval",
		Subject:    "Approve hotfix",
		Summary:    "Ready",
	})
	if err != nil || bizID == "" {
		_ = os.WriteFile(releaseFile, []byte("go"), 0o600)
		bgWG.Wait()
		t.Fatalf("interactive SendApprovalCard starved under background saturation: bizID=%q err=%v", bizID, err)
	}

	fastDMCtx, dmCancel := context.WithTimeout(intCtx, 1500*time.Millisecond)
	defer dmCancel()
	if err := ch.Send(fastDMCtx, "dm:DdOwner1", "interactive DM reply", map[string]string{
		sdk.MetaKeyChatType: "direct",
		metaKeySenderOpenID: "DdOwner1",
	}); err != nil {
		_ = os.WriteFile(releaseFile, []byte("go"), 0o600)
		bgWG.Wait()
		t.Fatalf("interactive DM Send starved under background saturation: %v", err)
	}

	// Release background gate and verify all 3 background calls finish cleanly with 0 leaked slots.
	if err := os.WriteFile(releaseFile, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	bgWG.Wait()
	close(bgErrs)
	for e := range bgErrs {
		if e != nil {
			t.Fatalf("background dws call failed after release: %v", e)
		}
	}
	mu.Lock()
	finalTot, finalBg := inTotal, inBg
	mu.Unlock()
	if finalTot != 0 || finalBg != 0 || maxSeenBg.Load() > 2 {
		t.Fatalf("expected 0 leaked slots and maxSeenBg<=2, got total=%d bg=%d maxSeenBg=%d", finalTot, finalBg, maxSeenBg.Load())
	}
}

func TestDingTalkMultiOptionCardConfirmLinkAndSelectedOptionCallback(t *testing.T) {
	ctx := context.Background()
	var sentArgs []string
	var ackArgs []string
	ch := NewChannel(config.DingTalkChannelConfig{Enabled: true, DefaultChatID: "cid_opt_1"})
	ch.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		if len(args) >= 3 && args[2] == "send-a2ui-card" {
			sentArgs = append([]string(nil), args...)
			return `{"success":true,"result":{"bizId":"biz_opt_1"}}`, "", nil
		}
		ackArgs = append([]string(nil), args...)
		return `{"success":true}`, "", nil
	}

	_, err := ch.SendApprovalCard(ctx, "dm:DdOwner1", sdk.ApprovalCard{
		ApprovalID: "APR-OPT-1",
		Kind:       sdk.ApprovalKindTaskDispatch,
		Subject:    "Database migration rollout",
		AgentName:  "ops-bot",
		Question:   "Select rollout strategy",
		Options:    []string{"Canary 10%", "Blue-Green"},
		Metadata: map[string]string{
			"confirm_url": "https://console.internal.test/act/tok_dt_1",
		},
	})
	if err != nil {
		t.Fatalf("SendApprovalCard with options failed: %v", err)
	}
	joined := strings.Join(sentArgs, " ")
	if !strings.Contains(joined, "[Open Confirm / Edit Page](https://console.internal.test/act/tok_dt_1)") ||
		!strings.Contains(joined, "Select rollout strategy") ||
		!strings.Contains(joined, "Canary 10%") ||
		!strings.Contains(joined, "Blue-Green") ||
		!strings.Contains(joined, "Reject") {
		t.Fatalf("expected confirm_url link, question, option buttons, and Reject in DingTalk A2UI card, got: %s", joined)
	}
	if !strings.Contains(strings.Join(ackArgs, " "), "update-a2ui-card --biz-id biz_opt_1") ||
		!strings.Contains(strings.Join(ackArgs, " "), "--flow-status INPUTTING") {
		t.Fatalf("expected immediate INPUTTING transition after send-a2ui-card, got: %v", ackArgs)
	}

	cbLine := `{
		"type": "user_card_action_triggered",
		"event_id": "evt_opt_cb_1",
		"payload": {
			"body": {
				"a2uiEvent": {
					"action": {
						"name": "approve",
						"context": {
							"approval_id": "APR-OPT-1",
							"action": "approve",
							"selected_option": "Canary 10%"
						}
					}
				},
				"bizInfoDTO": {"bizId": "biz_opt_1", "openConversationId": "cid_opt_1"},
				"operatorDTO": {"openDingTalkId": "DdOwner1"}
			}
		}
	}`
	ev, ok := ParseInboundEvent(cbLine)
	if !ok || ev.Kind != "action" || ev.Metadata["selected_option"] != "Canary 10%" {
		t.Fatalf("expected DingTalk callback to extract selected_option='Canary 10%%', got ok=%v ev=%#v", ok, ev)
	}
}

func TestDingTalkAutoPollReactionResolveAndContextWindow(t *testing.T) {
	ctx := context.Background()

	// 1. Default ListenKind="at-me" automatically polls on HasActorActivitySince and detects Owner emoji reaction on target message!
	autoCh := NewChannel(config.DingTalkChannelConfig{
		Enabled:               true,
		Profile:               "work",
		ContextWindowMessages: 25, // clamped to <= 10
	})
	var pollArgs []string
	autoCh.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		pollArgs = append([]string(nil), args...)
		return `{
			"items": [
				{
					"message_id": "msg_q1",
					"sender_open_dingtalk_id": "DdColleague1",
					"created_at": "2026-12-03T09:59:55Z",
					"reactions": [
						{"emoji": "THUMBSUP", "users": [{"openDingTalkId": "DdColleague2"}, {"openDingTalkId": "DdOwner01"}]}
					]
				}
			]
		}`, "", nil
	}
	active, actor, err := autoCh.HasActorActivitySince(ctx, "cid_grp_c4", "msg_q1", time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC), []string{"DdOwner01"})
	if err != nil || !active || actor != "DdOwner01" {
		t.Fatalf("expected default at-me auto-poll to detect Owner reaction on msg_q1, got active=%v actor=%q err=%v", active, actor, err)
	}
	if slices.Contains(pollArgs, "--no-reactions") {
		t.Fatalf("expected HasActorActivitySince NOT to pass --no-reactions so emoji acks are visible, got %v", pollArgs)
	}

	// 2. Inbound group reaction event from Owner parses as Kind="reaction" with bot_addressed="false" and reaction_target_id!
	rxLine := `{"type":"im_message_reaction_created","event_id":"ev_rx_1","conversation_id":"cid_grp_c4","conversation_type":"2","target_message_id":"msg_q1","sender_open_dingtalk_id":"DdOwner01","emoji":"👍"}`
	rxEv, ok := autoCh.AcceptInboundEvent(ctx, rxLine)
	if !ok || rxEv.Kind != "reaction" || rxEv.Metadata["reaction_target_id"] != "msg_q1" || rxEv.Metadata[sdk.MetaKeyBotAddressed] != "false" {
		t.Fatalf("expected inbound DingTalk reaction parsed with Kind=reaction and bot_addressed=false, got ok=%v ev=%#v", ok, rxEv)
	}

	// 3. EnrichEvent fetches preceding group context window (capped <= 10 + 1 current) and excludes current message_id!
	var enrichArgs []string
	autoCh.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		enrichArgs = append([]string(nil), args...)
		return `{
			"items": [
				{"message_id":"m_prev_1","sender":"Alice","created_at":"2026-12-03T10:01:00Z","content":"deploying order-api v2.3.1"},
				{"message_id":"m_prev_2","sender":"Bob","created_at":"2026-12-03T10:01:20Z","content":{"text":"pods started crashing with OOMKilled"}},
				{"message_id":"m_cur_3","sender":"Bob","created_at":"2026-12-03T10:01:30Z","content":"@ops-bot please check"}
			]
		}`, "", nil
	}
	var enricher sdk.EventEnricher = autoCh
	enriched, keep := enricher.EnrichEvent(ctx, sdk.Event{
		ID:       "ev_cur_3",
		Channel:  "dingtalk",
		ActorID:  "DdBob",
		ThreadID: "cid_grp_c4",
		Kind:     "message",
		Text:     "please check",
		Metadata: map[string]string{
			sdk.MetaKeyChatType: sdk.ChatTypeGroup,
			"message_id":        "m_cur_3",
		},
	})
	if !keep {
		t.Fatal("expected EnrichEvent keep=true")
	}
	cw := enriched.Metadata["context_window"]
	if !strings.Contains(cw, "[Alice]: deploying order-api v2.3.1") ||
		!strings.Contains(cw, "[Bob]: pods started crashing with OOMKilled") ||
		strings.Contains(cw, "please check") {
		t.Fatalf("unexpected DingTalk context_window (must include preceding msgs and exclude current): %q", cw)
	}
	if !slices.Contains(enrichArgs, "11") {
		t.Fatalf("expected ContextWindowMessages=25 clamped to 10 (+1 current = --limit 11), got %v", enrichArgs)
	}
}

func TestDingTalkA2UIFixedActionSlotsAndExplicitButtonVariant(t *testing.T) {
	// 1. New card with 7 buttons (4 side-by-side rows / single buttons) populates act-slot-1..act-slot-4
	// and explicitly sets "variant": "primary" or "default" on every Button.
	page1Buttons := []CardButtonSpec{
		{Label: "Gate: ALL_MANUAL", Action: "menu_select", Context: map[string]any{"menu_intent_id": "mnu_000000000001"}},
		{Label: "Radar: OFF", Action: "menu_select", Context: map[string]any{"menu_intent_id": "mnu_000000000002"}},
		{Label: "Approve APR-001", Action: "menu_select", Primary: true, Context: map[string]any{"menu_intent_id": "mnu_000000000003"}},
		{Label: "Approve APR-002", Action: "menu_select", Primary: true, Context: map[string]any{"menu_intent_id": "mnu_000000000004"}},
		{Label: "Approve APR-003", Action: "menu_select", Primary: true, Context: map[string]any{"menu_intent_id": "mnu_000000000005"}},
		{Label: "Prev (1/2)", Action: "menu_select", Context: map[string]any{"menu_intent_id": "mnu_000000000006"}},
		{Label: "Next (2/2)", Action: "menu_select", Context: map[string]any{"menu_intent_id": "mnu_000000000007"}},
	}
	newMsgs := BuildNewA2UICardMessages("xtwin-menu", "Control Menu (1/2)", "**Page**: 1/2", page1Buttons)
	if len(newMsgs) != 3 {
		t.Fatalf("expected 3 A2UI init messages, got %d", len(newMsgs))
	}
	updNew := asJSONMap(newMsgs[2]["updateComponents"])
	newComps, _ := updNew["components"].([]map[string]any)
	byID := make(map[string]map[string]any, len(newComps))
	buttonCount := 0
	for _, comp := range newComps {
		id, _ := comp["id"].(string)
		byID[id] = comp
		if strings.HasPrefix(id, "act-b") {
			buttonCount++
			if comp["component"] != "Row" {
				t.Fatalf("expected styled clickable Row tile for %s, got %+v", id, comp)
			}
			bg, _ := comp["backgroundColorToken"].(string)
			if bg != tileBGDefaultColor {
				t.Fatalf("expected clean white tile backgroundColorToken %q, got %q on %+v", tileBGDefaultColor, bg, comp)
			}
		}
	}
	if buttonCount != len(page1Buttons) {
		t.Fatalf("expected %d action tile components, got %d", len(page1Buttons), buttonCount)
	}
	rootChildren, _ := byID["root"]["children"].([]string)
	wantRoot := []string{"title", "body", "act-slot-1", "act-slot-2", "act-slot-3", "act-slot-4", "footer"}
	if !slices.Equal(rootChildren, wantRoot) {
		t.Fatalf("expected root.children=%v, got %v", wantRoot, rootChildren)
	}
	for i := 1; i <= 4; i++ {
		slotID := fmt.Sprintf("act-slot-%d", i)
		slot := byID[slotID]
		if slot == nil || slot["component"] != "Column" {
			t.Fatalf("expected %s Column slot, got %+v", slotID, slot)
		}
		children, ok := slot["children"].([]string)
		if !ok || len(children) == 0 {
			t.Fatalf("expected populated %s on page 1, got %+v", slotID, slot)
		}
	}

	// 2. Delta update to page 2 with only 3 buttons (2 rows: Gate+Radar row, Prev button) MUST emit empty children: []
	// on act-slot-3 and act-slot-4 so DingTalk mobile clients clear page 1's residual approval rows!
	page2Buttons := []CardButtonSpec{
		{Label: "Gate: ALL_MANUAL", Action: "menu_select", Context: map[string]any{"menu_intent_id": "mnu_000000000011"}},
		{Label: "Radar: OFF", Action: "menu_select", Context: map[string]any{"menu_intent_id": "mnu_000000000012"}},
		{Label: "Prev (1/2)", Action: "menu_select", Context: map[string]any{"menu_intent_id": "mnu_000000000013"}},
	}
	deltaMsgs := BuildDeltaA2UICardMessages("xtwin-menu", "Control Menu (2/2)", "**Page**: 2/2", page2Buttons)
	if len(deltaMsgs) != 1 {
		t.Fatalf("expected 1 delta message, got %d", len(deltaMsgs))
	}
	rawDeltaBytes, err := json.Marshal(deltaMsgs)
	if err != nil {
		t.Fatal(err)
	}
	rawDeltaStr := string(rawDeltaBytes)
	if strings.Contains(rawDeltaStr, `"children":null`) {
		t.Fatalf("delta slots must serialize empty array [] (never null): %s", rawDeltaStr)
	}
	updDelta := asJSONMap(deltaMsgs[0]["updateComponents"])
	deltaComps, _ := updDelta["components"].([]map[string]any)
	deltaByID := make(map[string]map[string]any, len(deltaComps))
	for _, comp := range deltaComps {
		id, _ := comp["id"].(string)
		deltaByID[id] = comp
	}
	// act-l3 was Primary (common_link_color + bold) on page 1, and is non-primary ("Prev (1/2)") on page 2 -> must explicitly overwrite text colorToken!
	if c3, _ := deltaByID["act-l3"]["colorToken"].(string); c3 != tileTextDefaultColor {
		t.Fatalf("expected act-l3 colorToken explicitly reset to %q on page 2 delta, got %q (%+v)", tileTextDefaultColor, c3, deltaByID["act-l3"])
	}
	for _, emptySlotID := range []string{"act-slot-3", "act-slot-4"} {
		slot := deltaByID[emptySlotID]
		children, ok := slot["children"].([]string)
		if !ok || children == nil || len(children) != 0 {
			t.Fatalf("expected %s to have explicit empty []string{} children on page 2 delta, got %+v", emptySlotID, slot)
		}
	}
}

func TestDingTalkPersistentCardPoolAcrossRestartAndSymlinkGuard(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	poolPath := filepath.Join(dataDir, "dingtalk_cards.json")

	ch1 := NewChannel(config.DingTalkChannelConfig{Enabled: true, DefaultChatID: "cid_persist_1"})
	ch1.SetCardPoolPath(poolPath)
	ch1.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "APR-PERSIST-1") {
			return `{"success":true,"bizId":"biz_apr_persist_1"}`, "", nil
		}
		return `{"success":true,"bizId":"biz_menu_persist_1"}`, "", nil
	}

	aprBiz, err := ch1.SendApprovalCard(ctx, "dm:DdOwner1", sdk.ApprovalCard{
		ApprovalID: "APR-PERSIST-1",
		Subject:    "Persist across serve restart",
	})
	if err != nil || aprBiz != "biz_apr_persist_1" {
		t.Fatalf("SendApprovalCard failed: biz=%q err=%v", aprBiz, err)
	}
	fi, err := os.Lstat(poolPath)
	if err != nil {
		t.Fatalf("expected persisted card pool file at %s: %v", poolPath, err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected 0600 permissions on %s, got %04o", poolPath, perm)
	}

	// Simulate xtwin serve restart: construct a brand-new Channel and load from poolPath.
	var restartedCalls [][]string
	ch2 := NewChannel(config.DingTalkChannelConfig{Enabled: true, DefaultChatID: "cid_persist_1"})
	ch2.SetCardPoolPath(poolPath)
	ch2.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		restartedCalls = append(restartedCalls, append([]string(nil), args...))
		return `{"success":true}`, "", nil
	}
	if ch2.ActiveCardCount() != 1 {
		t.Fatalf("expected 1 active PROCESSING card restored after restart, got %d", ch2.ActiveCardCount())
	}

	// Resolve by approvalID alone (empty callbackToken) -> must map APR-PERSIST-1 -> biz_apr_persist_1 & surface xtwin-apr-APR-PERSIST-1!
	if err := ch2.UpdateCallbackCard(ctx, "", sdk.ActionOutcome{
		ApprovalID: "APR-PERSIST-1",
		Status:     "approved",
		Title:      "Approved | APR-PERSIST-1",
		Body:       "Executed after restart.",
	}, "DdOwner1"); err != nil {
		t.Fatalf("UpdateCallbackCard after restart failed: %v", err)
	}
	if len(restartedCalls) != 1 {
		t.Fatalf("expected 1 update-a2ui-card call after restart, got %d", len(restartedCalls))
	}
	updJoined := strings.Join(restartedCalls[0], " ")
	if !strings.Contains(updJoined, "--biz-id biz_apr_persist_1") || !strings.Contains(updJoined, "xtwin-apr-APR-PERSIST-1") {
		t.Fatalf("expected persisted approval->bizId & surfaceId mapping used after restart, got: %s", updJoined)
	}
	if ch2.ActiveCardCount() != 0 {
		t.Fatalf("expected 0 active cards after UpdateCallbackCard FINISH, got %d", ch2.ActiveCardCount())
	}

	// Symlink guard: replacing dingtalk_cards.json with a symlink must NOT overwrite the symlink target!
	victimPath := filepath.Join(t.TempDir(), "secret_victim.json")
	if err := os.WriteFile(victimPath, []byte("DO_NOT_TOUCH"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkPoolPath := filepath.Join(t.TempDir(), "symlink_cards.json")
	if err := os.Symlink(victimPath, symlinkPoolPath); err != nil {
		t.Fatal(err)
	}
	chSym := NewChannel(config.DingTalkChannelConfig{Enabled: true, DefaultChatID: "cid_sym"})
	chSym.SetCardPoolPath(symlinkPoolPath)
	chSym.execFn = func(_ context.Context, _ string, _ []string) (string, string, error) {
		return `{"success":true,"bizId":"biz_sym_1"}`, "", nil
	}
	_, _ = chSym.SendApprovalCard(ctx, "cid_sym", sdk.ApprovalCard{ApprovalID: "APR-SYM-1", Subject: "Symlink test"})
	victimAfter, err := os.ReadFile(victimPath)
	if err != nil || string(victimAfter) != "DO_NOT_TOUCH" {
		t.Fatalf("symlink guard violated! victim file contents=%q err=%v", string(victimAfter), err)
	}
}

func TestAllowedDingTalkMediaURLRejectsSSRFTargets(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{"https://down.dingtalk.com/media/a.png", true},
		{"https://img.alicdn.com/x.png", true},
		{"https://oss.aliyuncs.com/x.png", true},
		{"http://down.dingtalk.com/media/a.png", false},
		{"https://127.0.0.1/a.png", false},
		{"https://169.254.169.254/latest/meta-data", false},
		{"https://10.0.0.5/a.png", false},
		{"https://evil.example.com/a.png", false},
		{"https://dingtalk.com.evil.com/a.png", false},
		{"https://user:pass@down.dingtalk.com/a.png", false},
		{"https://down.dingtalk.com:8443/a.png", false},
		{"ftp://down.dingtalk.com/a.png", false},
		{"not a url", false},
	}
	for _, tc := range cases {
		if got := allowedDingTalkMediaURL(tc.raw); got != tc.want {
			t.Fatalf("allowedDingTalkMediaURL(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}

func TestDownloadAttachmentRejectsNonVendorURL(t *testing.T) {
	ch := NewChannel(config.DingTalkChannelConfig{Enabled: true})
	_, _, err := ch.DownloadAttachment(context.Background(), sdk.Event{}, sdk.AttachmentRef{
		Kind: "image",
		URL:  "http://169.254.169.254/latest/meta-data",
	}, 1024)
	if !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for non-vendor attachment URL, got %v", err)
	}
}

func TestDingTalkChannelSeams(t *testing.T) {
	ch := NewChannel(config.DingTalkChannelConfig{DefaultChatID: "cid_default"})

	menuEv := sdk.Event{Kind: "action", Metadata: map[string]string{
		"biz_id":                  "biz_1",
		"sender_open_dingtalk_id": "DdSender",
		"event_type":              "card_action",
	}}
	ctx := ch.MenuCardContext(menuEv)
	if ctx["existing_biz_id"] != "biz_1" || ctx["biz_id"] != "biz_1" {
		t.Fatalf("expected biz identifiers, got %#v", ctx)
	}
	if ctx["sender_open_dingtalk_id"] != "DdSender" || ctx["event_type"] != "card_action" {
		t.Fatalf("expected sender/event passthrough, got %#v", ctx)
	}
	if tid, ok := ch.OwnerDMThreadID("DdOwner"); !ok || tid != "dm:DdOwner" {
		t.Fatalf("expected dm: prefix, got %q ok=%v", tid, ok)
	}
	if tid, ok := ch.OwnerDMThreadID("dm:DdOwner"); !ok || tid != "dm:DdOwner" {
		t.Fatalf("expected existing dm: preserved, got %q ok=%v", tid, ok)
	}
	if tid, ok := ch.OwnerDMThreadID("cid_group"); ok || tid != "" {
		t.Fatalf("expected cid conversation rejected for OwnerDMThreadID, got %q ok=%v", tid, ok)
	}
	if tid, ok := ch.OwnerDMThreadID("dm:cid_group"); ok || tid != "" {
		t.Fatalf("expected dm:cid rejected for OwnerDMThreadID, got %q ok=%v", tid, ok)
	}
	if _, err := BuildSendA2UICardArgs(config.DingTalkChannelConfig{}, "dm:cid_group", "[]"); err == nil {
		t.Fatalf("expected BuildSendA2UICardArgs to reject dm:cid_group")
	}
	badCh := NewChannel(config.DingTalkChannelConfig{
		Enabled:       true,
		DefaultChatID: "dm:cid_group",
	})
	badCh.execFn = func(_ context.Context, _ string, _ []string) (string, string, error) {
		return `{"success":true,"authenticated":true}`, "", nil
	}
	if badRep := badCh.Health(context.Background()); badRep.State != sdk.HealthWarning || !strings.Contains(badRep.Detail, "group cid") {
		t.Fatalf("expected Health warning for dm:cid default_chat_id, got %#v", badRep)
	}
	if ch.DefaultThreadID() != "cid_default" {
		t.Fatalf("unexpected default thread %q", ch.DefaultThreadID())
	}
	if got := ch.ResolveCallbackRef(" biz ", "cid_x"); got != "biz" {
		t.Fatalf("expected identity callback ref, got %q", got)
	}
}

func TestDingTalkNaiveLocalTimestampNoFutureSkew(t *testing.T) {
	cst := time.FixedZone("CST", 8*3600)
	nowUTC := time.Date(2026, 12, 7, 2, 0, 5, 0, time.UTC) // 10:00:05 CST

	// 1. All 4 naive timestamp formats parse in local timezone and convert cleanly to UTC;
	// explicit-offset formats remain anchored to their explicit offset via time.Parse.
	formatCases := []struct {
		name string
		raw  any
		want time.Time
	}{
		{
			name: "naive_t_nanos",
			raw:  "2026-12-07T10:00:00.123456789",
			want: time.Date(2026, 12, 7, 2, 0, 0, 123456789, time.UTC),
		},
		{
			name: "naive_t_secs",
			raw:  "2026-12-07T10:00:00",
			want: time.Date(2026, 12, 7, 2, 0, 0, 0, time.UTC),
		},
		{
			name: "naive_space_nanos",
			raw:  "2026-12-07 10:00:00.123456789",
			want: time.Date(2026, 12, 7, 2, 0, 0, 123456789, time.UTC),
		},
		{
			name: "naive_space_secs",
			raw:  "2026-12-07 10:00:00",
			want: time.Date(2026, 12, 7, 2, 0, 0, 0, time.UTC),
		},
		{
			name: "explicit_utc_rfc3339",
			raw:  "2026-12-07T02:00:00Z",
			want: time.Date(2026, 12, 7, 2, 0, 0, 0, time.UTC),
		},
		{
			name: "explicit_offset_space",
			raw:  "2026-12-07 10:00:00+08:00",
			want: time.Date(2026, 12, 7, 2, 0, 0, 0, time.UTC),
		},
	}
	for _, tc := range formatCases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseTimestampValueInLocation(tc.raw, cst)
			if !ok {
				t.Fatalf("expected %v to parse", tc.raw)
			}
			if !got.Equal(tc.want) {
				t.Fatalf("got %s, want %s", got.Format(time.RFC3339Nano), tc.want.Format(time.RFC3339Nano))
			}
		})
	}

	// 2. End-to-end AcceptInboundEvent under UTC+8 local timezone does not reject /menu with -8h command_skew.
	audit := &mockAuditRecorder{}
	ch := NewChannel(config.DingTalkChannelConfig{
		Enabled:       true,
		MaxCommandAge: "90s",
	})
	ch.nowFn = func() time.Time { return nowUTC }
	ch.localLocation = cst
	ch.SetAuditStore(audit)

	ctx, _ := logger.EnsureRequestID(context.Background(), "dt")
	for _, rawTS := range []string{
		"2026-12-07T10:00:00.500000000",
		"2026-12-07T10:00:00",
		"2026-12-07 10:00:00.500000000",
		"2026-12-07 10:00:00",
	} {
		line := fmt.Sprintf(`{"type":"im_o2o_message","event_id":"ev_cst_%s","message_id":"msg_cst_%s","conversation_id":"cid_dm_1","sender":"Owner","is_self":true,"sender_open_dingtalk_id":"DdOwner01","content":"/menu","timestamp":%q}`, rawTS, rawTS, rawTS)
		ev, ok := ch.AcceptInboundEvent(ctx, line)
		if !ok || ev.Text != "/menu" {
			t.Fatalf("expected CST naive timestamp %q to be accepted without -8h skew, ok=%v ev=%#v", rawTS, ok, ev)
		}
	}
	if entries := audit.list(); len(entries) != 0 {
		t.Fatalf("expected zero skew rejections, got %#v", entries)
	}

	// 3. Genuinely future-skewed naive local timestamp (+5m ahead of local now) is still rejected as dingtalk.command_skew.
	futureLine := `{"type":"im_o2o_message","event_id":"ev_cst_future","message_id":"msg_cst_future","conversation_id":"cid_dm_1","sender":"Owner","is_self":true,"sender_open_dingtalk_id":"DdOwner01","content":"/menu","timestamp":"2026-12-07 10:05:00"}`
	if _, ok := ch.AcceptInboundEvent(ctx, futureLine); ok {
		t.Fatal("expected genuinely future naive local timestamp to be rejected as command_skew")
	}
	if entries := audit.list(); len(entries) != 1 || entries[0].Action != "dingtalk.command_skew" {
		t.Fatalf("expected dingtalk.command_skew audit entry, got %#v", entries)
	}
}

func TestDingTalkPreservesOwnerSelfDMAndDropsEchoes(t *testing.T) {
	ctx := context.Background()

	// 1. With SetOwnerIDs configured, owner self-DM /menu with is_self=true is preserved.
	ch := NewChannel(config.DingTalkChannelConfig{
		Enabled:   true,
		SendAs:    "user",
		RobotCode: "bot_code_99",
	})
	ch.SetReplyPrefix("[XTwin]")
	ch.SetOwnerIDs([]string{"DdOwner01"})
	ch.execFn = func(_ context.Context, _ string, _ []string) (string, string, error) {
		return `{"success":true,"data":{"messageId":"msg_sent_dm_1"}}`, "", nil
	}
	if err := ch.Send(ctx, "dm:DdOwner01", "ok", nil); err != nil {
		t.Fatalf("Send failed: %v", err)
	}

	ownerMenu := `{"type":"im_o2o_message","event_id":"ev_menu_1","message_id":"msg_owner_menu_1","conversation_id":"cid_dm_owner","sender":"Owner","is_self":true,"sender_open_dingtalk_id":"DdOwner01","content":"/menu"}`
	ev, ok := ch.AcceptInboundEvent(ctx, ownerMenu)
	if !ok || ev.Text != "/menu" || ev.ActorID != "DdOwner01" || ev.Metadata[sdk.MetaKeyChatType] != sdk.ChatTypeDirect {
		t.Fatalf("expected owner self-DM /menu with is_self=true to be preserved, got ok=%v ev=%#v", ok, ev)
	}

	// 2. Without SetOwnerIDs (default Channel wiring), non-bot is_self=true owner DM /menu is also preserved.
	chNoOwner := NewChannel(config.DingTalkChannelConfig{Enabled: true})
	chNoOwner.SetReplyPrefix("[XTwin]")
	if evNoOwner, okNoOwner := chNoOwner.AcceptInboundEvent(ctx, ownerMenu); !okNoOwner || evNoOwner.Text != "/menu" {
		t.Fatalf("expected owner self-DM /menu preserved when ownerSet is empty, got ok=%v ev=%#v", okNoOwner, evNoOwner)
	}

	// 3. TargetUserID-configured channel preserves matching owner is_self=true and drops non-owner is_self=true.
	chTarget := NewChannel(config.DingTalkChannelConfig{Enabled: true, TargetUserID: "DdOwner01"})
	if evTarget, okTarget := chTarget.AcceptInboundEvent(ctx, ownerMenu); !okTarget || evTarget.Text != "/menu" {
		t.Fatalf("expected TargetUserID owner self-DM preserved, got ok=%v ev=%#v", okTarget, evTarget)
	}

	// 4. Gateway-sent echoes, ReplyPrefix echoes, command-receipt echoes, non-owner is_self, and bots are dropped.
	droppedCases := []struct {
		name string
		raw  string
	}{
		{
			name: "sent_msg_id_echo",
			raw:  `{"type":"im_o2o_message","event_id":"ev_e1","message_id":"msg_sent_dm_1","conversation_id":"cid_dm_owner","sender":"Owner","is_self":true,"sender_open_dingtalk_id":"DdOwner01","content":"/menu"}`,
		},
		{
			name: "reply_prefix_echo",
			raw:  `{"type":"im_o2o_message","event_id":"ev_e2","message_id":"msg_e2","conversation_id":"cid_dm_owner","sender":"Owner","is_self":true,"sender_open_dingtalk_id":"DdOwner01","content":"[XTwin] commands: /status, /help, /menu"}`,
		},
		{
			name: "receipt_echo_received_slash",
			raw:  `{"type":"im_o2o_message","event_id":"ev_e3","message_id":"msg_e3","conversation_id":"cid_dm_owner","sender":"Owner","is_self":true,"sender_open_dingtalk_id":"DdOwner01","content":"已收到 /deploy 指令，正在执行"}`,
		},
		{
			name: "receipt_echo_unconfirmed",
			raw:  `{"type":"im_o2o_message","event_id":"ev_e4","message_id":"msg_e4","conversation_id":"cid_dm_owner","sender":"Owner","is_self":true,"sender_open_dingtalk_id":"DdOwner01","content":"/deploy 未确认完成，请核对：timeout"}`,
		},
		{
			name: "receipt_echo_command_running",
			raw:  `{"type":"im_o2o_message","event_id":"ev_e5","message_id":"msg_e5","conversation_id":"cid_dm_owner","sender":"Owner","is_self":true,"sender_open_dingtalk_id":"DdOwner01","content":"上次命令执行中，请稍候"}`,
		},
		{
			name: "non_owner_is_self_when_owners_configured",
			raw:  `{"type":"im_o2o_message","event_id":"ev_e6","message_id":"msg_e6","conversation_id":"cid_dm_other","sender":"Other","is_self":true,"sender_open_dingtalk_id":"DdOther99","content":"/menu"}`,
		},
		{
			name: "true_bot_sender_type",
			raw:  `{"type":"im_o2o_message","event_id":"ev_e7","message_id":"msg_e7","conversation_id":"cid_dm_owner","sender":"Bot","sender_type":"bot","sender_open_dingtalk_id":"DdOwner01","content":"/menu"}`,
		},
		{
			name: "true_bot_is_bot",
			raw:  `{"type":"im_o2o_message","event_id":"ev_e8","message_id":"msg_e8","conversation_id":"cid_dm_owner","sender":"Bot","is_bot":true,"sender_open_dingtalk_id":"DdOwner01","content":"/menu"}`,
		},
		{
			name: "true_bot_sender_is_bot",
			raw:  `{"type":"im_o2o_message","event_id":"ev_e9","message_id":"msg_e9","conversation_id":"cid_dm_owner","sender":"Bot","sender_is_bot":true,"sender_open_dingtalk_id":"DdOwner01","content":"/menu"}`,
		},
	}
	for _, tc := range droppedCases {
		t.Run(tc.name, func(t *testing.T) {
			if evDrop, okDrop := ch.AcceptInboundEvent(ctx, tc.raw); okDrop {
				t.Fatalf("expected %s to be dropped, got ev=%#v", tc.name, evDrop)
			}
		})
	}
}

func TestDingTalkHasActorActivitySincePreservesOwnerSelfReply(t *testing.T) {
	ctx := context.Background()
	cst := time.FixedZone("CST", 8*3600)
	afterTime := time.Date(2026, 12, 7, 2, 0, 0, 0, time.UTC) // 10:00:00 CST

	pollCh := NewChannel(config.DingTalkChannelConfig{
		Enabled:          true,
		RadarPollHistory: true,
		RobotCode:        "bot_code_poll",
	})
	pollCh.localLocation = cst
	pollCh.SetReplyPrefix("[XTwin]")
	pollCh.SetOwnerIDs([]string{"DdOwner01", "staff_owner_1"})
	pollCh.recordSentMessageID("msg_gw_sent_1")

	// 1. Gateway-sent sentMsgIDs, ReplyPrefix, receipt echoes, bot items, and pre-floor naive CST items are ignored.
	pollCh.execFn = func(_ context.Context, _ string, _ []string) (string, string, error) {
		return `{
			"items": [
				{"message_id":"msg_q1","sender_open_dingtalk_id":"DdColleague1","created_at":"2026-12-07 10:00:00"},
				{"message_id":"msg_gw_sent_1","is_self":true,"sender_open_dingtalk_id":"DdOwner01","created_at":"2026-12-07 10:01:00","content":"gateway sent body"},
				{"message_id":"msg_gw_prefix","is_self":true,"sender_open_dingtalk_id":"DdOwner01","created_at":"2026-12-07 10:01:30","content":"[XTwin] 已通知值班同学"},
				{"message_id":"msg_gw_receipt","is_self":true,"sender_open_dingtalk_id":"DdOwner01","created_at":"2026-12-07 10:02:00","content":"已收到 /reply 正在发送"},
				{"message_id":"msg_bot_item","sender_type":"bot","sender_open_dingtalk_id":"DdOwner01","created_at":"2026-12-07 10:02:30","content":"bot alert"},
				{"message_id":"msg_owner_old","is_self":true,"sender_open_dingtalk_id":"DdOwner01","created_at":"2026-12-07 09:50:00","content":"older message before ref"}
			]
		}`, "", nil
	}
	active, actor, err := pollCh.HasActorActivitySince(ctx, "cid_grp_self", "msg_q1", afterTime, []string{"DdOwner01", "staff_owner_1"})
	if err != nil || active || actor != "" {
		t.Fatalf("expected echoes, bots, and pre-floor CST item to be ignored, got active=%v actor=%q err=%v", active, actor, err)
	}

	// 2. Owner manual group reply with is_self=true (and naive local timestamp >= floor) resolves cleanly.
	pollCh.execFn = func(_ context.Context, _ string, _ []string) (string, string, error) {
		return `{
			"items": [
				{"message_id":"msg_gw_sent_1","is_self":true,"sender_open_dingtalk_id":"DdOwner01","created_at":"2026-12-07 10:01:00","content":"[XTwin] draft"},
				{"message_id":"msg_owner_manual","is_self":true,"sender_open_dingtalk_id":"DdOwner01","created_at":"2026-12-07 10:03:00","content":"这个问题我已经手动处理好了"}
			]
		}`, "", nil
	}
	active, actor, err = pollCh.HasActorActivitySince(ctx, "cid_grp_self", "msg_q1", afterTime, []string{"DdOwner01", "staff_owner_1"})
	if err != nil || !active || actor != "DdOwner01" {
		t.Fatalf("expected owner manual group reply with is_self=true to resolve, got active=%v actor=%q err=%v", active, actor, err)
	}

	// 3. Owner manual group reply matched via sender_user_id with is_self=true also resolves cleanly.
	pollCh.execFn = func(_ context.Context, _ string, _ []string) (string, string, error) {
		return `{
			"items": [
				{"message_id":"msg_owner_uid","is_self":true,"sender_user_id":"staff_owner_1","reply_to_message_id":"msg_q1","text":"已恢复，请验证"}
			]
		}`, "", nil
	}
	active, actor, err = pollCh.HasActorActivitySince(ctx, "cid_grp_self", "msg_q1", afterTime, []string{"DdOwner01", "staff_owner_1"})
	if err != nil || !active || actor != "staff_owner_1" {
		t.Fatalf("expected owner manual reply matched via sender_user_id to resolve, got active=%v actor=%q err=%v", active, actor, err)
	}
}

func TestDingTalkPersonalTwinDefaultAITagFalse(t *testing.T) {
	trueVal := true
	falseVal := false

	cases := []struct {
		name    string
		cfg     config.DingTalkChannelConfig
		meta    map[string]string
		wantTag string
	}{
		{
			name:    "default_empty_send_as_nil_ai_tag_send",
			cfg:     config.DingTalkChannelConfig{DefaultChatID: "cid_1"},
			wantTag: "--ai-tag=false",
		},
		{
			name:    "explicit_user_nil_ai_tag_reply",
			cfg:     config.DingTalkChannelConfig{SendAs: "user", DefaultChatID: "cid_1"},
			meta:    map[string]string{sdk.MetaKeyReplyTo: "msg_1"},
			wantTag: "--ai-tag=false",
		},
		{
			name:    "explicit_user_true_override",
			cfg:     config.DingTalkChannelConfig{SendAs: "user", AITag: &trueVal, DefaultChatID: "cid_1"},
			wantTag: "--ai-tag=true",
		},
		{
			name:    "bot_nil_ai_tag_defaults_true",
			cfg:     config.DingTalkChannelConfig{SendAs: "bot", RobotCode: "bot_1", DefaultChatID: "cid_1"},
			wantTag: "--ai-tag=true",
		},
		{
			name:    "bot_explicit_false_override",
			cfg:     config.DingTalkChannelConfig{SendAs: "bot", RobotCode: "bot_1", AITag: &falseVal, DefaultChatID: "cid_1"},
			meta:    map[string]string{sdk.MetaKeyReplyTo: "msg_2"},
			wantTag: "--ai-tag=false",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args, err := BuildSendArgs(tc.cfg, "cid_1", "hello", tc.meta)
			if err != nil {
				t.Fatalf("BuildSendArgs failed: %v", err)
			}
			if !slices.Contains(args, tc.wantTag) {
				t.Fatalf("expected %s in args %v", tc.wantTag, args)
			}
		})
	}
}

func TestDingTalkStreamConnectedAtomicState(t *testing.T) {
	dir := t.TempDir()
	fakeDWS := filepath.Join(dir, "dws-stream")
	script := `#!/bin/sh
echo '[event] ready sub_atomic_1' >&2
echo '{"type":"user_im_message_receive_at_me","event_id":"evt_sc_1","message_id":"msg_sc_1","conversation_id":"cid_1","sender":"Alice","sender_open_dingtalk_id":"odt_1","content":"ping"}'
sleep 0.2
`
	if err := os.WriteFile(fakeDWS, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	ch := NewChannel(config.DingTalkChannelConfig{Enabled: true, CLIBin: fakeDWS})
	if ch.IsStreamConnected() {
		t.Fatal("expected IsStreamConnected=false before consumer starts")
	}

	args, err := BuildListenArgs(ch.cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var connectedDuringEvent atomic.Bool
	sawReady := ch.runConsumerOnce(ctx, args, func(_ context.Context, _ sdk.Event) {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if ch.IsStreamConnected() {
				connectedDuringEvent.Store(true)
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	})
	if !sawReady {
		t.Fatal("expected sawReady=true")
	}
	if !connectedDuringEvent.Load() {
		t.Fatal("expected IsStreamConnected=true once [event] ready emitted")
	}
	if ch.IsStreamConnected() {
		t.Fatal("expected IsStreamConnected=false after stream consumer exits")
	}
}

func TestDingTalkSendMenuCardKeyedMutexRevisionFenceAndInputting(t *testing.T) {
	ctx := context.Background()
	ch := NewChannel(config.DingTalkChannelConfig{Enabled: true, DefaultChatID: "cid_menu_fence"})

	var (
		mu             sync.Mutex
		inFlight       int
		maxConcurrent  int
		updateCalls    int
		lastFlowStatus string
	)
	ch.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "update-a2ui-card") {
			mu.Lock()
			inFlight++
			if inFlight > maxConcurrent {
				maxConcurrent = inFlight
			}
			updateCalls++
			for i := 0; i+1 < len(args); i++ {
				if args[i] == "--flow-status" {
					lastFlowStatus = args[i+1]
				}
			}
			mu.Unlock()
			time.Sleep(15 * time.Millisecond)
			mu.Lock()
			inFlight--
			mu.Unlock()
		}
		return `{"success":true,"bizId":"biz_fence_1"}`, "", nil
	}

	// Revision 5 update succeeds with --flow-status INPUTTING.
	if _, err := ch.SendApprovalCard(ctx, "cid_menu_fence", sdk.ApprovalCard{
		ApprovalID: "MENU",
		Kind:       "menu",
		Title:      "Menu rev 5",
		Summary:    "rev 5",
		Metadata:   map[string]string{"existing_biz_id": "biz_fence_1", "menu_revision": "5"},
	}); err != nil {
		t.Fatalf("rev 5 SendApprovalCard failed: %v", err)
	}
	if lastFlowStatus != flowStatusInputting {
		t.Fatalf("expected --flow-status INPUTTING on menu card update, got %q", lastFlowStatus)
	}

	// Stale revision 3 < 5 must be dropped by monotonic revision fence.
	if _, err := ch.SendApprovalCard(ctx, "cid_menu_fence", sdk.ApprovalCard{
		ApprovalID: "MENU",
		Kind:       "menu",
		Title:      "Menu rev 3 (stale)",
		Summary:    "rev 3",
		Metadata:   map[string]string{"existing_biz_id": "biz_fence_1", "menu_revision": "3"},
	}); err != nil {
		t.Fatalf("stale rev 3 SendApprovalCard failed: %v", err)
	}
	mu.Lock()
	afterStaleCalls := updateCalls
	mu.Unlock()
	if afterStaleCalls != 1 {
		t.Fatalf("expected stale revision 3 skipped by monotonic fence (calls=%d)", afterStaleCalls)
	}

	// Concurrent updates for same biz_fence_1 must serialize via keyed mutex (maxConcurrent == 1).
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(rev int) {
			defer wg.Done()
			_, _ = ch.SendApprovalCard(ctx, "cid_menu_fence", sdk.ApprovalCard{
				ApprovalID: "MENU",
				Kind:       "menu",
				Title:      fmt.Sprintf("Menu rev %d", rev),
				Summary:    "concurrent",
				Metadata:   map[string]string{"existing_biz_id": "biz_fence_1", "menu_revision": fmt.Sprintf("%d", rev)},
			})
		}(6 + i)
	}
	wg.Wait()
	mu.Lock()
	gotMaxConc := maxConcurrent
	mu.Unlock()
	if gotMaxConc != 1 {
		t.Fatalf("expected per-bizId mutex to serialize concurrent SendMenuCard calls, maxConcurrent=%d", gotMaxConc)
	}
}

func TestDingTalkA2UITextFieldAndContextValuePropagation(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()

	// 1. DraftReply SendApprovalCard renders TextField + updateDataModel value + {"path":"/value"} button context.
	ch := NewChannel(config.DingTalkChannelConfig{Enabled: true, DefaultChatID: "cid_grp_tf"})
	var capturedArgs []string
	ch.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		if len(args) >= 3 && args[2] == "send-a2ui-card" {
			capturedArgs = append([]string(nil), args...)
			return `{"success":true,"result":{"bizId":"biz_tf_1"}}`, "", nil
		}
		return `{"success":true}`, "", nil
	}
	if _, err := ch.SendApprovalCard(ctx, "dm:DdOwner01", sdk.ApprovalCard{
		ApprovalID: "T-APR-TF-1",
		Kind:       sdk.ApprovalKindDraftReply,
		Subject:    "Draft Reply",
		AgentName:  "assistant",
		Summary:    "Initial draft text",
	}); err != nil {
		t.Fatalf("SendApprovalCard(draft_reply) failed: %v", err)
	}
	joined := strings.Join(capturedArgs, " ")
	if !strings.Contains(joined, `\"component\":\"TextField\"`) || !strings.Contains(joined, `\"Initial draft text\"`) || !strings.Contains(joined, `\"path\":\"/value\"`) {
		t.Fatalf("expected TextField and /value binding in draft_reply card payload, got: %s", joined)
	}

	// 2. Callback parsing extracts context.value into edited_draft_reply / context_value and ignores unresolved path maps.
	cbLine := `{"type":"user_card_action_triggered","event_id":"ev_tf_cb_1","timestamp":"2026-12-07T10:00:00Z","payload":{"body":{"a2uiEvent":{"action":{"name":"send_draft_reply","context":{"approval_id":"T-APR-TF-1","action":"send_draft_reply","value":"Edited inline from DingTalk A2UI"}}},"bizInfoDTO":{"bizId":"biz_tf_1"},"conversationContextDTO":{"cid":"dm:DdOwner01"},"operatorDTO":{"openDingTalkId":"DdOwner01"}}}}`
	ev, ok := ParseInboundEvent(cbLine)
	if !ok {
		t.Fatal("expected A2UI TextField callback to parse")
	}
	if ev.Metadata["edited_draft_reply"] != "Edited inline from DingTalk A2UI" || ev.Metadata["context_value"] != "Edited inline from DingTalk A2UI" {
		t.Fatalf("expected context.value extracted into metadata, got %#v", ev.Metadata)
	}

	unresolvedMapLine := `{"type":"user_card_action_triggered","event_id":"ev_tf_cb_2","payload":{"body":{"a2uiEvent":{"action":{"context":{"approval_id":"T-APR-TF-1","action":"send_draft_reply","value":{"path":"/value"}}}},"bizInfoDTO":{"bizId":"biz_tf_1"},"conversationContextDTO":{"cid":"dm:DdOwner01"},"operatorDTO":{"openDingTalkId":"DdOwner01"}}}}`
	evUnres, ok := ParseInboundEvent(unresolvedMapLine)
	if !ok {
		t.Fatal("expected unresolved map callback to parse")
	}
	if evUnres.Metadata["edited_draft_reply"] != "" {
		t.Fatalf("expected unresolved /value map NOT treated as literal text, got %q", evUnres.Metadata["edited_draft_reply"])
	}

	// 3. Propagate extracted context.value cleanly into kernel HandleAction EditedDraftReply!
	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{DataDir: filepath.Join(ws, "data"), TaskIDPrefix: "T"},
		Identity:  config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:      config.GateConfig{Mode: config.GateAllManual, OwnerIDs: []string{"DdOwner01"}},
		Roles:     config.RolesConfig{Default: "assistant"},
		Agents:    map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
		Executor:  config.ExecutorConfig{Type: "echo"},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, "T", config.GateAllManual, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	var sentToGroup string
	ch.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		sentToGroup = strings.Join(args, " ")
		return `{"success":true,"messageId":"msg_edited_1"}`, "", nil
	}
	reg := sdk.NewRegistry()
	_ = reg.RegisterChannel(ch)
	for _, ex := range builtin.DefaultExecutors(cfg) {
		_ = reg.RegisterExecutor(ex)
	}
	host, err := pluginhost.Load(cfg, reg)
	if err != nil {
		t.Fatal(err)
	}
	eng := kernel.NewEngine(cfg, st, host)
	apr, err := eng.RequestApproval(ctx, store.ApprovalKindDraftReply, "assistant", "Inline edit test", kernel.ApprovalPayload{
		SourceKind:   sdk.SourceKindIMGroup,
		SourceChatID: "cid_src_edit",
		DraftReply:   "Initial draft text",
	}, "dingtalk", "dm:DdOwner01")
	if err != nil {
		t.Fatal(err)
	}

	outcome, err := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID:       apr.ID,
		Action:           ev.Metadata["action"],
		ActorID:          ev.ActorID,
		Channel:          ev.Channel,
		ThreadID:         ev.ThreadID,
		EditedDraftReply: ev.Metadata["edited_draft_reply"],
		Metadata:         ev.Metadata,
	})
	if err != nil || outcome.Status != "sent" {
		t.Fatalf("HandleAction with EditedDraftReply failed: outcome=%+v err=%v", outcome, err)
	}
	if !strings.Contains(sentToGroup, "Edited inline from DingTalk A2UI") {
		t.Fatalf("expected edited draft delivered via dingtalk Send, got args: %s", sentToGroup)
	}

	// 4. DraftReply with explicit delivery target renders 将发送到; sourceless report omits TextField and renders 投递目标/报告摘要.
	var withTargetArgs, noTargetArgs []string
	ch.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		if len(args) >= 3 && args[2] == "send-a2ui-card" {
			if len(withTargetArgs) == 0 {
				withTargetArgs = append([]string(nil), args...)
			} else {
				noTargetArgs = append([]string(nil), args...)
			}
			return `{"success":true,"result":{"bizId":"biz_tf_2"}}`, "", nil
		}
		return `{"success":true}`, "", nil
	}
	if _, err := ch.SendApprovalCard(ctx, "dm:DdOwner01", sdk.ApprovalCard{
		ApprovalID: "T-APR-TGT-1",
		Kind:       sdk.ApprovalKindDraftReply,
		Subject:    "Group reply",
		AgentName:  "assistant",
		Summary:    "Group draft body",
		Metadata: map[string]string{
			sdk.MetaKeySourceKind:             sdk.SourceKindIMGroup,
			sdk.MetaKeySourceChatID:           "cid_grp_1",
			"source_channel":                  "dingtalk",
			sdk.MetaKeyHasExternalReplyTarget: "true",
		},
	}); err != nil {
		t.Fatalf("SendApprovalCard(with target) failed: %v", err)
	}
	if _, err := ch.SendApprovalCard(ctx, "dm:DdOwner01", sdk.ApprovalCard{
		ApprovalID: "T-APR-TGT-2",
		Kind:       sdk.ApprovalKindDraftReply,
		Subject:    "Nightly report",
		AgentName:  "ops-bot",
		Summary:    "16/16 passed",
		Options:    []string{sdk.ApprovalOptionAckClose, sdk.ApprovalOptionHandoffFix},
		Metadata: map[string]string{
			sdk.MetaKeySourceKind:             sdk.SourceKindTrackerReport,
			sdk.MetaKeyHasExternalReplyTarget: "false",
		},
	}); err != nil {
		t.Fatalf("SendApprovalCard(no target) failed: %v", err)
	}
	joinedWith := strings.Join(withTargetArgs, " ")
	if !strings.Contains(joinedWith, "将发送到: dingtalk / cid_grp_1") || !strings.Contains(joinedWith, `\"component\":\"TextField\"`) {
		t.Fatalf("expected delivery target and TextField on targeted draft card, got: %s", joinedWith)
	}
	joinedNo := strings.Join(noTargetArgs, " ")
	if !strings.Contains(joinedNo, "投递目标: 仅确认结单（无外部会话，不重发消息）") || !strings.Contains(joinedNo, "报告摘要:") {
		t.Fatalf("expected no-target notice and report summary label on sourceless report card, got: %s", joinedNo)
	}
	if strings.Contains(joinedNo, `\"component\":\"TextField\"`) {
		t.Fatalf("expected NO Edit Draft Reply TextField on sourceless report card, got: %s", joinedNo)
	}
}

func TestDingTalkResultBizIDInputtingAndOwnerDMPollDedup(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 8, 0, 30, 0, 0, time.UTC)

	// 1. ParseInboundEvent must extract camelCase senderOpenDingTalkId (capital T) as returned by `dws chat message list`.
	ev, ok := ParseInboundEvent(`{"type":"user_im_message_receive_o2o_all","messageId":"msg_cap_1","openConversationId":"cidOwnerDM","senderOpenDingTalkId":"DdOwnerCap1","sender":"Owner","content":"/menu"}`)
	if !ok {
		t.Fatal("expected camelCase senderOpenDingTalkId message to parse")
	}
	if ev.ActorID != "DdOwnerCap1" || ev.Metadata[metaKeySenderOpenID] != "DdOwnerCap1" {
		t.Fatalf("expected ActorID and sender_open_dingtalk_id = DdOwnerCap1, got actor=%q meta=%#v", ev.ActorID, ev.Metadata)
	}

	// 2. BuildSendArgs must NEVER pass a cid* conversation ID to --open-dingtalk-id on quote-reply.
	args, err := BuildSendArgs(config.DingTalkChannelConfig{Enabled: true, SendAs: "user", ReplyMode: "quote"}, "cidOwnerDM", "hello", map[string]string{
		sdk.MetaKeyReplyTo: "msg_cap_1",
		metaKeyEventType:   "user_im_message_receive_o2o_all",
	})
	if err != nil {
		t.Fatalf("BuildSendArgs failed: %v", err)
	}
	joinedArgs := strings.Join(args, " ")
	if strings.Contains(joinedArgs, "--open-dingtalk-id cid") {
		t.Fatalf("BuildSendArgs must not pass cid* to --open-dingtalk-id: %s", joinedArgs)
	}

	// 3. Stream AcceptInboundEvent records message_id so PollOwnerDMOnce does not double-process the same message.
	ch := NewChannel(config.DingTalkChannelConfig{
		Enabled:               true,
		OwnerDMConversationID: "cidOwnerDM",
	})
	ch.nowFn = func() time.Time { return now }
	ch.SetOwnerIDs([]string{"DdOwnerCap1"})
	ch.SetPollStatePath(filepath.Join(t.TempDir(), "poll_state.json"))

	streamEv, streamOK := ch.AcceptInboundEvent(ctx, `{"event_id":"uuid-stream-1","type":"user_im_message_receive_o2o_all","message_id":"msg_dup_1","conversation_id":"cidOwnerDM","sender_open_dingtalk_id":"DdOwnerCap1","content":"/menu"}`)
	if !streamOK || streamEv.Metadata[sdk.MetaKeyMessageID] != "msg_dup_1" {
		t.Fatalf("expected stream event accepted, got ok=%v ev=%+v", streamOK, streamEv)
	}

	ch.execFn = func(_ context.Context, _ string, _ []string) (string, string, error) {
		return `{"complete":true,"messages":[{"messageId":"msg_dup_1","openConversationId":"cidOwnerDM","senderOpenDingTalkId":"DdOwnerCap1","content":"/menu","createTime":"2026-12-08 00:30:00"}]}`, "", nil
	}
	polledCount := 0
	pollRes := ch.PollOwnerDMOnce(ctx, func(_ context.Context, _ sdk.Event) {
		polledCount++
	})
	if polledCount != 0 || pollRes.Summary.Routed != 0 {
		t.Fatalf("expected PollOwnerDMOnce to skip message already handled by stream, got polledCount=%d res=%+v", polledCount, pollRes)
	}
}

func TestDingTalkDropsRobotSendTypeAndExternalO2ODirectMessages(t *testing.T) {
	ctx := context.Background()
	ch := NewChannel(config.DingTalkChannelConfig{
		Enabled:               true,
		OwnerDMConversationID: "cidOwnerSelfDM",
	})
	ch.SetOwnerIDs([]string{"DdOwner01"})

	// 1. Robot sendType="robot" payload (e.g. dev-ops O2O bot) must ALWAYS be dropped.
	robotLine := `{"event_id":"ev_robot_1","type":"user_im_message_receive_o2o_all","messageId":"msg_robot_1","openConversationId":"cidRobotDM","sendType":"robot","sender":"ops-bot","senderOpenDingTalkId":"DIEBot99","content":"对不起，我目前只看得懂文字喔~"}`
	if ev, ok := ch.AcceptInboundEvent(ctx, robotLine); ok {
		t.Fatalf("expected sendType=robot message dropped, got ev=%+v", ev)
	}

	// 2. Non-owner O2O direct message (even without sendType=robot) must be dropped when owners are configured.
	colleagueLine := `{"event_id":"ev_colleague_1","type":"user_im_message_receive_o2o_all","messageId":"msg_col_1","openConversationId":"cidColleagueDM","sender":"Alice","senderOpenDingTalkId":"DdAlice02","content":"明天开会吗？"}`
	if ev, ok := ch.AcceptInboundEvent(ctx, colleagueLine); ok {
		t.Fatalf("expected non-owner O2O DM dropped, got ev=%+v", ev)
	}

	// 3. Owner message sent inside a 1:1 DM with someone else (conversation_id != OwnerDMConversationID) must be dropped.
	ownerToColleague := `{"event_id":"ev_owner_other_dm","type":"user_im_message_receive_o2o_all","messageId":"msg_o2c_1","openConversationId":"cidColleagueDM","sender":"Owner","senderOpenDingTalkId":"DdOwner01","content":"好的"}`
	if ev, ok := ch.AcceptInboundEvent(ctx, ownerToColleague); ok {
		t.Fatalf("expected owner message in third-party 1:1 DM dropped, got ev=%+v", ev)
	}

	// 4. Owner message in OwnerDMConversationID is still accepted normally.
	ownerSelf := `{"event_id":"ev_owner_self_dm","type":"user_im_message_receive_o2o_all","messageId":"msg_self_1","openConversationId":"cidOwnerSelfDM","sender":"Owner","senderOpenDingTalkId":"DdOwner01","content":"/status"}`
	if ev, ok := ch.AcceptInboundEvent(ctx, ownerSelf); !ok || ev.ActorID != "DdOwner01" {
		t.Fatalf("expected owner self-DM accepted, got ok=%v ev=%+v", ok, ev)
	}

	// 5. Bidirectional Poll -> Stream dedup: when PollOwnerDMOnce handles a message first, Stream must drop the same message_id.
	ch.SetPollStatePath(filepath.Join(t.TempDir(), "poll_race.json"))
	ch.localLocation = time.UTC
	ch.nowFn = func() time.Time { return time.Date(2026, 12, 8, 1, 10, 0, 0, time.UTC) }
	ch.execFn = func(_ context.Context, _ string, _ []string) (string, string, error) {
		return `{"complete":true,"messages":[{"messageId":"msg_race_1","openConversationId":"cidOwnerSelfDM","senderOpenDingTalkId":"DdOwner01","content":"/menu","createTime":"2026-12-08 01:10:00"}]}`, "", nil
	}
	polled := 0
	ch.PollOwnerDMOnce(ctx, func(_ context.Context, _ sdk.Event) { polled++ })
	if polled != 1 {
		t.Fatalf("expected PollOwnerDMOnce to emit msg_race_1 once, got %d", polled)
	}
	streamDup := `{"event_id":"uuid-stream-late-1","type":"user_im_message_receive_o2o_all","message_id":"msg_race_1","conversation_id":"cidOwnerSelfDM","sender_open_dingtalk_id":"DdOwner01","content":"/menu"}`
	if ev, ok := ch.AcceptInboundEvent(ctx, streamDup); ok {
		t.Fatalf("expected late stream event for msg_race_1 dropped after poller claimed it, got ev=%+v", ev)
	}

	// 6. Bold-prefixed A2UI card fallback and flowStatus payloads must be dropped as self-echo.
	boldCardEcho := `{"event_id":"uuid-card-echo-1","type":"user_im_message_receive_o2o_all","message_id":"msg_card_echo_1","conversation_id":"cidOwnerSelfDM","sender_open_dingtalk_id":"DdOwner01","content":"**XTwin Control Menu (1/1)** **Gate**: ALL_MANUAL"}`
	if ev, ok := ch.AcceptInboundEvent(ctx, boldCardEcho); ok {
		t.Fatalf("expected bold-prefixed A2UI card fallback dropped as self-echo, got ev=%+v", ev)
	}
	flowCardEcho := `{"event_id":"uuid-card-echo-2","type":"user_im_message_receive_o2o_all","message_id":"msg_card_echo_2","conversation_id":"cidOwnerSelfDM","sender_open_dingtalk_id":"DdOwner01","flowStatus":"2","content":"Some custom card title"}`
	if ev, ok := ch.AcceptInboundEvent(ctx, flowCardEcho); ok {
		t.Fatalf("expected flowStatus A2UI card payload dropped as self-echo, got ev=%+v", ev)
	}

	// 7. Dynamically recorded sent A2UI card titles (any language/display name) suppress stream echoes without flowStatus.
	ch.recordSentCardTitle("CustomTwin 使用帮助")
	dynamicCardEcho := `{"event_id":"uuid-card-echo-3","type":"user_im_message_receive_o2o_all","message_id":"msg_card_echo_3","conversation_id":"cidOwnerSelfDM","sender_open_dingtalk_id":"DdOwner01","content":"**CustomTwin 使用帮助**\n点击下方入口即可操作"}`
	if ev, ok := ch.AcceptInboundEvent(ctx, dynamicCardEcho); ok {
		t.Fatalf("expected dynamic sent A2UI card title echo dropped, got ev=%+v", ev)
	}

	// 8. Unexpanded ${...} placeholder in OwnerDMConversationID must be ignored rather than dropping real DMs.
	chPlaceholder := NewChannel(config.DingTalkChannelConfig{
		Enabled:               true,
		OwnerDMConversationID: "${DINGTALK_OWNER_DM_CONVERSATION_ID}",
	})
	chPlaceholder.SetOwnerIDs([]string{"DdOwner01"})
	if ev, ok := chPlaceholder.AcceptInboundEvent(ctx, ownerSelf); !ok || ev.ActorID != "DdOwner01" {
		t.Fatalf("expected unexpanded OwnerDMConversationID placeholder to allow owner self-DM, got ok=%v ev=%+v", ok, ev)
	}
}

func TestDingTalkChannelCapabilitiesContract(t *testing.T) {
	ch := NewChannel(config.DingTalkChannelConfig{Enabled: true})
	got := sdk.ResolveChannelCapabilities(ch)
	want := sdk.ChannelCapabilities{
		SupportsInboundListen:    true,
		SupportsOwnerDM:          true,
		SupportsStreamStatus:     true,
		SupportsInteractiveCards: true,
		SupportsMenuCardContext:  true,
		SupportsCardRef:          true,
		SupportsProgressCards:    true,
		SupportsEventEnrichment:  true,
		SupportsAttachments:      true,
		SupportsThreadActivity:   true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("DingTalk ChannelCapabilities mismatch:\ngot:  %#v\nwant: %#v", got, want)
	}
	if _, ok := any(ch).(sdk.MessagingChannel); !ok {
		t.Fatal("expected dingtalk Channel to satisfy sdk.MessagingChannel")
	}
	if _, ok := any(ch).(sdk.InteractiveCardChannel); !ok {
		t.Fatal("expected dingtalk Channel to satisfy sdk.InteractiveCardChannel")
	}
	if _, ok := any(ch).(sdk.MediaEnrichmentChannel); !ok {
		t.Fatal("expected dingtalk Channel to satisfy sdk.MediaEnrichmentChannel")
	}
	if _, ok := any(ch).(sdk.StreamStatusChannel); !ok {
		t.Fatal("expected dingtalk Channel to satisfy sdk.StreamStatusChannel")
	}
	if _, ok := any(ch).(sdk.ThreadContextChannel); ok {
		t.Fatal("expected dingtalk Channel not to claim CommentReplyChannel / ThreadContextChannel")
	}
}

func TestDingTalkIdempotencyKeyRetryAndReactionActivity(t *testing.T) {
	ctx := context.Background()

	// 1. +messages-reply propagates --idempotency-key from sdk.MetaKeyIdempotencyKey.
	args, err := BuildSendArgs(config.DingTalkChannelConfig{SendAs: "user"}, "cid_grp", "ack text", map[string]string{
		sdk.MetaKeyReplyTo:        "msg_in_99",
		sdk.MetaKeyIdempotencyKey: "auto_ack:dingtalk:cid_grp:msg_in_99",
	})
	if err != nil {
		t.Fatalf("BuildSendArgs failed: %v", err)
	}
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--idempotency-key auto_ack:dingtalk:cid_grp:msg_in_99") {
		t.Fatalf("expected --idempotency-key in args, got %s", joined)
	}

	// 2. Transient HSF/TIMEOUT_ERROR retries up to 3 attempts on read-only & idempotent writes,
	//    while never retrying unguarded plain writes.
	ch := NewChannel(config.DingTalkChannelConfig{Enabled: true, ListenKind: "at-me"})
	ch.sleepFn = func(context.Context, time.Duration) error { return nil }

	attempts := 0
	ch.execFn = func(_ context.Context, _ string, _ []string) (string, string, error) {
		attempts++
		if attempts < 3 {
			return `{"error":{"code":"TIMEOUT_ERROR","message":"HSFTimeOutException"}}`, "", nil
		}
		return `{"success":true,"messageId":"msg_ok_after_retry"}`, "", nil
	}
	if sendErr := ch.Send(ctx, "cid_grp", "retried reply", map[string]string{
		sdk.MetaKeyReplyTo:        "msg_in_99",
		sdk.MetaKeyIdempotencyKey: "idem-key-1",
	}); sendErr != nil || attempts != 3 {
		t.Fatalf("expected idempotent reply to succeed on 3rd attempt, attempts=%d err=%v", attempts, sendErr)
	}

	// Plain send without --idempotency-key must NOT retry on transient error (at-most-once).
	plainAttempts := 0
	ch.execFn = func(_ context.Context, _ string, _ []string) (string, string, error) {
		plainAttempts++
		return `{"error":{"code":"THREADPOOL_BUSY"}}`, "", nil
	}
	if plainErr := ch.Send(ctx, "cid_grp", "plain send", nil); plainErr == nil || plainAttempts != 1 {
		t.Fatalf("expected unguarded write not to retry, attempts=%d err=%v", plainAttempts, plainErr)
	}

	// Non-transient error on read-only query fails immediately in 1 attempt.
	nonTransAttempts := 0
	ch.execFn = func(_ context.Context, _ string, _ []string) (string, string, error) {
		nonTransAttempts++
		return `{"error":{"code":"PERMISSION_DENIED"}}`, "", nil
	}
	if _, qErr := ch.runJSON(ctx, []string{"auth", "status", "--readonly", "-f", "json"}); qErr == nil || nonTransAttempts != 1 {
		t.Fatalf("expected non-transient error not to retry, attempts=%d err=%v", nonTransAttempts, qErr)
	}

	// 3. Owner emoji reactions on either the source message OR the bot's own sent ack count as owner activity.
	ch.recordSentMessageID("msg_bot_ack_1")
	now := time.Now().UTC().Truncate(time.Second)
	ch.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		if len(args) >= 2 && args[0] == "chat" && args[1] == "+chat-messages" {
			return fmt.Sprintf(`{"items":[
				{"messageId":"msg_bot_ack_1","createTime":%d,"emojiReactions":[{"reactionUsers":[{"staffId":"owner-staff-1"}]}]}
			]}`, now.UnixMilli()), "", nil
		}
		return `{}`, "", nil
	}
	active, actor, actErr := ch.HasActorActivitySince(ctx, "cid_grp", "msg_in_99", now.Add(-1*time.Minute), []string{"owner-staff-1"})
	if actErr != nil || !active || actor != "owner-staff-1" {
		t.Fatalf("expected owner emoji reaction on sent bot ack to trigger preemption, active=%v actor=%q err=%v", active, actor, actErr)
	}
}

func TestDingTalkCardLifecycleChannelCreateAndUpdate(t *testing.T) {
	ctx := context.Background()
	var calls []string
	ch := NewChannel(config.DingTalkChannelConfig{
		Enabled:       true,
		DefaultChatID: "cid_default",
	})
	ch.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		calls = append(calls, strings.Join(args, " "))
		if len(args) >= 3 && args[2] == "send-a2ui-card" {
			return `{"success":true,"bizId":"biz_status_1","messageId":"msg_status_1"}`, "", nil
		}
		return `{"success":true}`, "", nil
	}

	var _ sdk.CardLifecycleChannel = ch
	cardID, err := ch.CreateStatusCard(ctx, sdk.StatusCardSpec{
		Target:         "cid_ops",
		Title:          "Deploy service-a",
		Body:           "Running build...",
		Status:         "processing",
		IdempotencyKey: "deploy-service-a-1",
	})
	if err != nil || cardID != "biz_status_1" {
		t.Fatalf("CreateStatusCard failed: cardID=%q err=%v", cardID, err)
	}
	if err := ch.UpdateStatusCard(ctx, cardID, sdk.StatusCardSpec{
		Title:  "Deploy service-a",
		Body:   "Succeeded on test.",
		Status: "finish",
	}); err != nil {
		t.Fatalf("UpdateStatusCard failed: %v", err)
	}
	joined := strings.Join(calls, "\n")
	if !strings.Contains(joined, "chat message send-a2ui-card --conversation-id cid_ops") {
		t.Fatalf("expected send-a2ui-card call, got:\n%s", joined)
	}
	if !strings.Contains(joined, "chat message update-a2ui-card --biz-id biz_status_1") || !strings.Contains(joined, "--flow-status FINISH") {
		t.Fatalf("expected update-a2ui-card FINISH call, got:\n%s", joined)
	}
}

func TestDingTalkStreamBotAndAlertFilter(t *testing.T) {
	ctx := context.Background()
	ch := NewChannel(config.DingTalkChannelConfig{
		Enabled:               true,
		ListenKind:            "at-me",
		SendAs:                "user",
		BotAlertSenderPattern: `(?i)(alert|monitor|\bbot\b)`,
	})
	ch.SetOwnerIDs([]string{"u_owner"})

	dropped := []struct {
		name string
		raw  string
		mid  string
	}{
		{
			name: "third_party_sender_chatbot_user_id",
			raw:  `{"type":"user_im_message_receive_at_me","event_id":"eb1","message_id":"mb1","conversation_id":"c1","sender":"Alert Hook","sender_open_dingtalk_id":"u_hook1","senderChatbotUserId":"chatbot_ext_99","content":"@Owner [WARN] CPU high"}`,
			mid:  "mb1",
		},
		{
			name: "third_party_sender_robot_code",
			raw:  `{"type":"user_im_message_receive_at_me","event_id":"eb2","message_id":"mb2","conversation_id":"c1","sender":"Deploy Notifier","sender_open_dingtalk_id":"u_hook2","sender_robot_code":"robot_ext_42","content":"@Owner build finished"}`,
			mid:  "mb2",
		},
		{
			name: "action_card_msgtype",
			raw:  `{"type":"user_im_message_receive_at_me","event_id":"eb3","message_id":"mb3","conversation_id":"c1","sender":"Service","sender_open_dingtalk_id":"u_hook3","msgtype":"actionCard","content":"@Owner alert card"}`,
			mid:  "mb3",
		},
		{
			name: "interactive_card_msgtype",
			raw:  `{"type":"user_im_message_receive_at_me","event_id":"eb4","message_id":"mb4","conversation_id":"c1","sender":"Notifier","sender_open_dingtalk_id":"u_hook4","msgType":"interactiveCard","content":"@Owner incident card"}`,
			mid:  "mb4",
		},
		{
			name: "markdown_msgtype",
			raw:  `{"type":"user_im_message_receive_at_me","event_id":"eb5","message_id":"mb5","conversation_id":"c1","sender":"Reporter","sender_open_dingtalk_id":"u_hook5","msgtype":"markdown","content":"@Owner daily metrics"}`,
			mid:  "mb5",
		},
		{
			name: "bot_alert_sender_pattern_match",
			raw:  `{"type":"user_im_message_receive_at_me","event_id":"eb6","message_id":"mb6","conversation_id":"c1","senderNick":"CI Monitor","sender_open_dingtalk_id":"u_hook6","content":"@Owner pipeline failed"}`,
			mid:  "mb6",
		},
		{
			name: "bot_alert_sender_pattern_alert_bot",
			raw:  `{"type":"user_im_message_receive_at_me","event_id":"eb7","message_id":"mb7","conversation_id":"c1","sender":"Alert-Bot","sender_open_dingtalk_id":"u_hook7","content":"@Owner 502 spike"}`,
			mid:  "mb7",
		},
	}

	for _, tc := range dropped {
		t.Run(tc.name, func(t *testing.T) {
			if ev, ok := ch.AcceptInboundEvent(ctx, tc.raw); ok {
				t.Fatalf("expected stream event %s to be dropped, got %#v", tc.name, ev)
			}
			if tc.name != "third_party_sender_chatbot_user_id" && tc.name != "third_party_sender_robot_code" {
				if !ch.hasStreamSeenMessageID(tc.mid) {
					t.Fatalf("expected dropped message_id %q recorded in streamSeen", tc.mid)
				}
			}
		})
	}

	accepted := []struct {
		name string
		raw  string
	}{
		{
			name: "human_with_recipient_robot_code_and_no_sender_nick",
			raw:  `{"type":"user_im_message_receive_at_me","event_id":"ea1","message_id":"ma1","conversation_id":"c1","sender_open_dingtalk_id":"u_alice","robotCode":"bot_target_123","content":"@Owner please check checkout"}`,
		},
		{
			name: "human_named_alice",
			raw:  `{"type":"user_im_message_receive_at_me","event_id":"ea2","message_id":"ma2","conversation_id":"c1","sender":"Alice","sender_open_dingtalk_id":"u_alice","content":"@Owner service error"}`,
		},
		{
			name: "configured_owner_exempt_from_pattern",
			raw:  `{"type":"user_im_message_receive_at_me","event_id":"ea3","message_id":"ma3","conversation_id":"c1","sender":"Owner Alert","sender_open_dingtalk_id":"u_owner","content":"@Owner check logs"}`,
		},
		{
			name: "card_callback_not_dropped_by_pattern",
			raw:  `{"type":"user_card_action_triggered","subscribe_id":"sub1","payload":{"body":{"callbackId":"cb_1","a2uiEvent":{"action":{"name":"approve_btn","context":{"approval_id":"APR-1","action":"approve"}}},"bizInfoDTO":{"bizId":"biz_1","openConversationId":"c1"},"operatorDTO":{"openDingTalkId":"u_owner","nick":"CI Monitor"}}}}`,
		},
		{
			name: "reaction_event_not_dropped_by_pattern",
			raw:  `{"type":"user_im_message_reaction","event_id":"ea5","conversation_id":"c1","sender":"CI Monitor","sender_open_dingtalk_id":"u_alice","message_id":"ma2","emoji":"👍"}`,
		},
	}

	for _, tc := range accepted {
		t.Run(tc.name, func(t *testing.T) {
			if _, ok := ch.AcceptInboundEvent(ctx, tc.raw); !ok {
				t.Fatalf("expected stream event %s to be accepted", tc.name)
			}
		})
	}
}

func TestDingTalkApprovalCardAllowSimilarButtonAndCallbackParsing(t *testing.T) {
	// 1. Eligible low-risk card renders approve_similar button in A2UI card buttons.
	lowBtns := buildApprovalButtons(sdk.ApprovalCard{
		ApprovalID:           "APR-DT-LOW",
		Kind:                 sdk.ApprovalKindToolApproval,
		Subject:              "Tool approval: node__git_fetch",
		AgentName:            "ops",
		AllowSimilarEligible: true,
		Metadata: map[string]string{
			sdk.MetaKeyToolName:  "node__git_fetch",
			sdk.MetaKeyRiskLevel: sdk.ApprovalRiskLow,
		},
	})
	foundAllowSimilar := false
	for _, b := range lowBtns {
		if b.Action == sdk.ApprovalActionApproveSimilar && b.Label == "Approve & Allow Similar" {
			if b.Context[sdk.MetaKeyApprovalID] == "APR-DT-LOW" && b.Context["action"] == sdk.ApprovalActionApproveSimilar {
				foundAllowSimilar = true
			}
		}
	}
	if !foundAllowSimilar {
		t.Fatalf("expected approve_similar button in low-risk DingTalk card, got %+v", lowBtns)
	}

	// 2. High-risk card NEVER renders approve_similar button.
	highBtns := buildApprovalButtons(sdk.ApprovalCard{
		ApprovalID:           "APR-DT-HIGH",
		Kind:                 sdk.ApprovalKindTaskDispatch,
		Subject:              "Rollback production release",
		AllowSimilarEligible: true,
		Metadata:             map[string]string{sdk.MetaKeyRiskLevel: sdk.ApprovalRiskHigh},
	})
	for _, b := range highBtns {
		if b.Action == sdk.ApprovalActionApproveSimilar {
			t.Fatalf("high-risk DingTalk card must NEVER render approve_similar, got %+v", highBtns)
		}
	}

	// 3. Inbound A2UI card callback parses approve_similar cleanly.
	rawCB := `{"type":"user_card_action_triggered","event_id":"ev_allow_1","subscribe_id":"sub1","payload":{"body":{"a2uiEvent":{"action":{"name":"approve_similar","context":{"approval_id":"APR-DT-LOW","action":"approve_similar"}}},"bizInfoDTO":{"bizId":"biz_allow_1","openConversationId":"dm:DdOwner01"},"operatorDTO":{"openDingTalkId":"DdOwner01"}}}}`
	ev, ok := ParseInboundEvent(rawCB)
	if !ok || ev.Kind != "action" || ev.Metadata["action"] != sdk.ApprovalActionApproveSimilar || ev.Metadata[sdk.MetaKeyApprovalID] != "APR-DT-LOW" {
		t.Fatalf("unexpected parsed DingTalk approve_similar callback: ok=%v ev=%+v", ok, ev)
	}
}

func TestDingTalkAsyncCardMaintenanceEvictionAndInputtingGuard(t *testing.T) {
	ctx := context.Background()

	// 1. SendApprovalCard returns immediately while initial INPUTTING update sleeps in background.
	ch := NewChannel(config.DingTalkChannelConfig{})
	ch.EnableAsyncCardMaintenance()
	var (
		mu             sync.Mutex
		inputtingCalls int
	)
	ch.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "send-a2ui-card") {
			return `{"result":{"bizId":"biz_async_1","messageId":"msg_async_1"}}`, "", nil
		}
		if strings.Contains(joined, "update-a2ui-card") && strings.Contains(joined, "--flow-status INPUTTING") {
			time.Sleep(220 * time.Millisecond)
			mu.Lock()
			inputtingCalls++
			mu.Unlock()
		}
		return `{"result":{"ok":true}}`, "", nil
	}

	start := time.Now()
	bizID, err := ch.SendApprovalCard(ctx, "dm:DdOwner01", sdk.ApprovalCard{
		ApprovalID: "APR-ASYNC-1",
		Kind:       sdk.ApprovalKindTaskDispatch,
		Title:      "Async Card",
		Summary:    "check",
	})
	if err != nil || bizID != "biz_async_1" {
		t.Fatalf("SendApprovalCard failed: biz=%q err=%v", bizID, err)
	}
	if elapsed := time.Since(start); elapsed >= 120*time.Millisecond {
		t.Fatalf("expected async SendApprovalCard to return before 220ms INPUTTING update, took %v", elapsed)
	}
	drainCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err = ch.DrainCardMaintenance(drainCtx); err != nil {
		t.Fatalf("DrainCardMaintenance failed: %v", err)
	}
	mu.Lock()
	gotInp := inputtingCalls
	mu.Unlock()
	if gotInp != 1 {
		t.Fatalf("expected 1 background INPUTTING call after drain, got %d", gotInp)
	}

	// 2. Ordering guard: UpdateCallbackCard FINISH supersedes pending async INPUTTING.
	chGuard := NewChannel(config.DingTalkChannelConfig{})
	chGuard.EnableAsyncCardMaintenance()
	var (
		guardMu     sync.Mutex
		guardSeq    []string
		sendCounter int
	)
	chGuard.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "send-a2ui-card") {
			guardMu.Lock()
			sendCounter++
			id := fmt.Sprintf("biz_g_%d", sendCounter)
			guardMu.Unlock()
			return fmt.Sprintf(`{"result":{"bizId":"%s","messageId":"m_%s"}}`, id, id), "", nil
		}
		if strings.Contains(joined, "update-a2ui-card") {
			status := "UNKNOWN"
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "--flow-status" {
					status = args[i+1]
				}
			}
			biz := ""
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "--biz-id" {
					biz = args[i+1]
				}
			}
			guardMu.Lock()
			guardSeq = append(guardSeq, biz+":"+status)
			guardMu.Unlock()
		}
		return `{"result":{"ok":true}}`, "", nil
	}
	// Pre-acquire biz lock so async INPUTTING waits until after FINISH marks CardPool finished.
	unlockG1 := chGuard.lockMenuBiz("biz_g_1")
	if _, err = chGuard.SendApprovalCard(ctx, "dm:DdOwner01", sdk.ApprovalCard{
		ApprovalID: "APR-G-1",
		Kind:       sdk.ApprovalKindTaskDispatch,
		Title:      "Guard 1",
		Summary:    "check",
	}); err != nil {
		unlockG1()
		t.Fatal(err)
	}
	// Mark card finished directly under lock (same state transition as UpdateCallbackCard) then release.
	chGuard.ensureCardPool().markFinished("biz_g_1", flowStatusFinish)
	unlockG1()
	if err = chGuard.DrainCardMaintenance(drainCtx); err != nil {
		t.Fatal(err)
	}
	guardMu.Lock()
	for _, entry := range guardSeq {
		if entry == "biz_g_1:INPUTTING" {
			guardMu.Unlock()
			t.Fatalf("stale async INPUTTING should have been skipped after FINISH, seq=%v", guardSeq)
		}
	}
	guardMu.Unlock()

	// 3. Ordering guard for menu card: existingBizID update marks Mutated and skips stale initial INPUTTING.
	unlockG2 := chGuard.lockMenuBiz("biz_g_2")
	if _, err = chGuard.SendMenuCard(ctx, "dm:DdOwner01", "", "Menu v1", "page 1", nil); err != nil {
		unlockG2()
		t.Fatal(err)
	}
	chGuard.ensureCardPool().markMutated("biz_g_2")
	unlockG2()
	if err = chGuard.DrainCardMaintenance(drainCtx); err != nil {
		t.Fatal(err)
	}
	guardMu.Lock()
	for _, entry := range guardSeq {
		if entry == "biz_g_2:INPUTTING" {
			guardMu.Unlock()
			t.Fatalf("stale async INPUTTING should have been skipped after menu mutation, seq=%v", guardSeq)
		}
	}
	guardMu.Unlock()

	// 4. 21st card eviction finalizes oldest card asynchronously with FINISH.
	chEv := NewChannel(config.DingTalkChannelConfig{})
	chEv.EnableAsyncCardMaintenance()
	var (
		evMu          sync.Mutex
		evSeq         int
		evictedFinish []string
	)
	chEv.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "send-a2ui-card") {
			evMu.Lock()
			evSeq++
			id := fmt.Sprintf("biz_ev_%d", evSeq)
			evMu.Unlock()
			return fmt.Sprintf(`{"result":{"bizId":"%s","messageId":"m_%s"}}`, id, id), "", nil
		}
		if strings.Contains(joined, "update-a2ui-card") && strings.Contains(joined, "--flow-status FINISH") {
			time.Sleep(150 * time.Millisecond)
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "--biz-id" {
					evMu.Lock()
					evictedFinish = append(evictedFinish, args[i+1])
					evMu.Unlock()
				}
			}
		}
		return `{"result":{"ok":true}}`, "", nil
	}
	for i := 1; i <= 20; i++ {
		if _, err = chEv.StartProgress(ctx, sdk.Event{ID: fmt.Sprintf("e%d", i), ThreadID: "cid_ev"}, "ops", "run"); err != nil {
			t.Fatal(err)
		}
	}
	evStart := time.Now()
	if _, err = chEv.StartProgress(ctx, sdk.Event{ID: "e21", ThreadID: "cid_ev"}, "ops", "run"); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(evStart); elapsed >= 100*time.Millisecond {
		t.Fatalf("expected 21st card eviction FINISH to run asynchronously, took %v", elapsed)
	}
	if err = chEv.DrainCardMaintenance(drainCtx); err != nil {
		t.Fatal(err)
	}
	evMu.Lock()
	gotEv := append([]string(nil), evictedFinish...)
	evMu.Unlock()
	if len(gotEv) != 1 || gotEv[0] != "biz_ev_1" {
		t.Fatalf("expected evicted oldest card biz_ev_1 finalized with FINISH, got %v", gotEv)
	}
}
