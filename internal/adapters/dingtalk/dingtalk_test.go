package dingtalk

import (
	"context"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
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
