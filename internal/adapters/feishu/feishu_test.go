package feishu

import (
	"context"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestFeishuChannelSendParseAndDynamicCommands(t *testing.T) {
	var calledArgs []string
	ch := NewChannel(config.FeishuChannelConfig{
		Enabled:       true,
		AppID:         "cli_demo",
		DefaultChatID: "oc_demo",
	})
	ch.execFn = func(_ context.Context, _ string, args []string, _ string) (string, string, error) {
		calledArgs = args
		return `{"ok":true,"data":{"message_id":"om_1"}}`, "", nil
	}

	if err := ch.Send(context.Background(), "oc_demo", "hello", map[string]string{"reply_to": "om_parent"}); err != nil {
		t.Fatalf("Send reply failed: %v", err)
	}
	if !strings.Contains(strings.Join(calledArgs, " "), "/open-apis/im/v1/messages/om_parent/reply") {
		t.Fatalf("unexpected lark-cli args: %v", calledArgs)
	}

	rawEv := `{"header":{"event_id":"ev-1"},"event":{"sender":{"sender_id":{"open_id":"ou_alice"}},"message":{"chat_id":"oc_1","message_id":"om_2","content":"{\"text\":\"@_user_1 /ops check status\"}"}}}`
	ev, ok := ParseInboundEvent("im.message.receive_v1", rawEv)
	if !ok || ev.ActorID != "ou_alice" || ev.Text != "/ops check status" {
		t.Fatalf("unexpected parsed event: ok=%v ev=%#v", ok, ev)
	}

	cfg := &config.Config{
		Agents: map[string]config.AgentConfig{
			"ops": {Description: "Ops helper", RoutePrefix: "/ops"},
		},
	}
	cmds := DynamicSlashCommands(cfg)
	foundOps := false
	for _, cmd := range cmds {
		if cmd.Command == "ops" {
			foundOps = true
		}
	}
	if !foundOps {
		t.Fatalf("expected /ops in dynamic slash commands: %#v", cmds)
	}

	card := BuildProgressCard(ProgressCardOpts{
		Title:       "Done",
		Agent:       "ops",
		StatusLabel: "Completed",
		Template:    "green",
		Body:        "All checks passed.",
	})
	if card["schema"] != "2.0" {
		t.Fatalf("expected Card 2.0 schema, got %#v", card)
	}

	tr := NewBaseTracker(config.FeishuBaseTrackerConfig{Enabled: true, BaseToken: "b_1", TableID: "tbl_1"})
	tr.execFn = func(_ context.Context, _ string, _ []string, _ string) (string, string, error) {
		return `{"ok":true}`, "", nil
	}
	if err := tr.SyncTask(context.Background(), "T-001", "done", map[string]any{"title": "Test"}); err != nil {
		t.Fatalf("SyncTask failed: %v", err)
	}
	if rep := tr.Health(context.Background()); rep.State != sdk.HealthHealthy {
		t.Fatalf("expected healthy tracker, got %#v", rep)
	}
}
