package dingtalk

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestDingTalkHealthSendAndListenArgs(t *testing.T) {
	var calledArgs []string
	ch := NewChannel(config.DingTalkChannelConfig{
		Enabled:       true,
		Profile:       "corp1:u1",
		ListenKind:    "at-me",
		DefaultChatID: "cid_default",
	})
	ch.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		calledArgs = args
		if len(args) > 0 && args[0] == "auth" {
			return `{"success":true,"authenticated":true}`, "", nil
		}
		return `{"success":true,"messageId":"msg_out_1"}`, "", nil
	}

	rep := ch.Health(context.Background())
	if rep.State != sdk.HealthHealthy || !strings.Contains(rep.Detail, "corp1:u1") {
		t.Fatalf("expected healthy dws channel, got %#v", rep)
	}
	if !strings.Contains(strings.Join(calledArgs, " "), "auth status --readonly --format json --profile corp1:u1") {
		t.Fatalf("unexpected auth status args: %v", calledArgs)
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

	// Listen args for Golden Route vs explicit EventKey consume.
	listenArgs, err := BuildListenArgs(config.DingTalkChannelConfig{ListenKind: "at-me", Profile: "corp1:u1"})
	if err != nil || !strings.Contains(strings.Join(listenArgs, " "), "event +listen-im --kind at-me --events message -f ndjson --profile corp1:u1") {
		t.Fatalf("unexpected listen-im args: %v err=%v", listenArgs, err)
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

	entries := audit.list()
	if len(entries) != 3 {
		t.Fatalf("expected 3 audit rejection entries, got %d: %#v", len(entries), entries)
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
