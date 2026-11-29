package feishu

import (
	"context"
	"strings"
	"testing"
	"time"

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

	// Verify InteractiveChannel card parsing, WatchableTracker polling, status_mapping, and OAuth expiry.
	cardEvent := `{"event":{"token":"tok-1","operator":{"open_id":"ou_owner"},"context":{"open_chat_id":"oc_1"},"action":{"value":{"action":"approve","approval_id":"APR-001"}}}}`
	act, ok := ParseCardActionEvent(cardEvent)
	if !ok || act.ApprovalID != "APR-001" || act.Action != "approve" || act.ActorID != "ou_owner" {
		t.Fatalf("unexpected parsed card action: ok=%v act=%#v", ok, act)
	}

	trMapped := NewBaseTracker(config.FeishuBaseTrackerConfig{
		Enabled:       true,
		BaseToken:     "b_1",
		TableID:       "tbl_1",
		StatusMapping: map[string]string{"merged": "已合并"},
	})
	trMapped.execFn = func(_ context.Context, _ string, _ []string, _ string) (string, string, error) {
		return `{"ok":true,"data":{"record_id_list":["rec1"],"fields":["title","status"],"data":[["Demo","pending"]]}}`, "", nil
	}
	if trMapped.mapStatus("merged") != "已合并" {
		t.Fatalf("expected status_mapping applied, got %q", trMapped.mapStatus("merged"))
	}
	recs, err := trMapped.PollRecords(context.Background(), 10)
	if err != nil || len(recs) != 1 || recs[0].RecordID != "rec1" || recs[0].Title != "Demo" || recs[0].Hash == "" {
		t.Fatalf("unexpected polled records: %#v err=%v", recs, err)
	}

	oauthPayload := map[string]any{
		"identities": map[string]any{
			"user": map[string]any{
				"available":        true,
				"tokenStatus":      "valid",
				"refreshExpiresAt": "2026-11-30T10:00:00Z",
			},
		},
	}
	state, detail, _ := EvaluateOAuthHealth(oauthPayload, 48, parseMustTime(t, "2026-11-29T12:00:00Z"))
	if state != sdk.HealthWarning || !strings.Contains(detail, "expiring") {
		t.Fatalf("expected OAuth warning within 48h, got state=%s detail=%q", state, detail)
	}

	// Verify flattened native lark-cli NDJSON parsing, bot self-filter, and group mention guard.
	flatIM := `{"event_id":"ev-flat-1","message_id":"om_flat","chat_id":"oc_grp","chat_type":"group","sender_id":"ou_alice","sender_type":"user","content":"@XTwin /status","mentions":[{"id":"ou_bot","name":"XTwin"}]}`
	evFlat, ok := ParseInboundEventWithBot("im.message.receive_v1", flatIM, "ou_bot")
	if !ok || evFlat.ActorID != "ou_alice" || evFlat.Text != "/status" || evFlat.ThreadID != "oc_grp" {
		t.Fatalf("unexpected flattened IM parse: ok=%v ev=%#v", ok, evFlat)
	}
	flatUnmentioned := `{"event_id":"ev-flat-2","message_id":"om_flat2","chat_id":"oc_grp","chat_type":"group","sender_id":"ou_alice","sender_type":"user","content":"casual chatter","mentions":[]}`
	if _, ok := ParseInboundEventWithBot("im.message.receive_v1", flatUnmentioned, "ou_bot"); ok {
		t.Fatalf("expected unmentioned group message to be ignored")
	}
	flatBotSelf := `{"event_id":"ev-flat-3","message_id":"om_flat3","chat_id":"oc_p2p","chat_type":"p2p","sender_id":"ou_bot","sender_type":"bot","content":"echo"}`
	if _, ok := ParseInboundEventWithBot("im.message.receive_v1", flatBotSelf, "ou_bot"); ok {
		t.Fatalf("expected bot self-message to be ignored")
	}
	flatCard := `{"operator_id":"ou_owner","token":"tok-flat","chat_id":"oc_1","action_value":{"action":"approve","approval_id":"APR-002"}}`
	actFlat, ok := ParseCardActionEvent(flatCard)
	if !ok || actFlat.ApprovalID != "APR-002" || actFlat.Action != "approve" || actFlat.ActorID != "ou_owner" {
		t.Fatalf("unexpected flattened card action: ok=%v act=%#v", ok, actFlat)
	}
}

func parseMustTime(t *testing.T, s string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}
