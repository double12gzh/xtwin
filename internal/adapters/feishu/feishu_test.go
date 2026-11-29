package feishu

import (
	"context"
	"encoding/json"
	"errors"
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

func TestFeishuCommentNoticeDocEnrichmentAndProgressCards(t *testing.T) {
	ctx := context.Background()

	// 1. Parse drive.notice.comment_add_v1 events.
	rawComment := `{"event_id":"ev-cmt-1","file_token":"dox_123","file_type":"docx","comment_id":"cmt_1","reply_id":"rep_2","from_open_id":"ou_alice","to_open_id":"ou_owner","is_mentioned":true}`
	ev, ok := ParseInboundEventWithBot("drive.notice.comment_add_v1", rawComment, "ou_bot")
	if !ok || ev.Kind != "comment_mention" || ev.ActorID != "ou_alice" || ev.Metadata["file_token"] != "dox_123" || ev.Metadata["reply_id"] != "rep_2" {
		t.Fatalf("unexpected parsed comment notice: ok=%v ev=%#v", ok, ev)
	}
	unmentionedComment := `{"event_id":"ev-cmt-2","file_token":"dox_123","file_type":"docx","comment_id":"cmt_2","is_mentioned":false}`
	if _, ok := ParseInboundEventWithBot("drive.notice.comment_add_v1", unmentionedComment, "ou_bot"); ok {
		t.Fatalf("expected non-mentioned comment notice to be ignored")
	}

	// 2. Enrich comment event: fetch comment text + linked docx Markdown + source_url.
	ch := NewChannel(config.FeishuChannelConfig{
		Enabled:       true,
		AppID:         "cli_demo",
		DefaultChatID: "oc_demo",
		TenantDomain:  "demo.feishu.cn",
	})
	ch.SetReplyPrefix("[XTwin]")
	ch.execFn = func(_ context.Context, _ string, args []string, _ string) (string, string, error) {
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "+batch-query-comments"):
			return `{"data":{"items":[{"reply_list":{"replies":[{"reply_id":"rep_2","content":{"elements":[{"text_run":{"text":"please check this API contract"}}]}}]}}]}}`, "", nil
		case strings.Contains(joined, "docs +fetch"):
			return `{"data":{"markdown":"# API Spec\nGET /v1/healthz"}}`, "", nil
		default:
			return `{"ok":true}`, "", nil
		}
	}

	enriched, keep := ch.EnrichEvent(ctx, ev)
	if !keep {
		t.Fatalf("expected comment event to be kept")
	}
	if enriched.Text != "please check this API contract" || enriched.ThreadID != "oc_demo" {
		t.Fatalf("unexpected enriched comment text/thread: %#v", enriched)
	}
	if enriched.Metadata["source_url"] != "https://demo.feishu.cn/docx/dox_123" {
		t.Fatalf("unexpected source_url: %#v", enriched.Metadata)
	}
	if !strings.Contains(enriched.UntrustedPayload, "[Linked Feishu Doc (dox_123)]") || !strings.Contains(enriched.UntrustedPayload, "GET /v1/healthz") {
		t.Fatalf("expected linked doc markdown in UntrustedPayload, got:\n%s", enriched.UntrustedPayload)
	}

	// 3. Self-reply loop breaker on comment starting with replyPrefix.
	ch.execFn = func(_ context.Context, _ string, args []string, _ string) (string, string, error) {
		if strings.Contains(strings.Join(args, " "), "+batch-query-comments") {
			return `{"data":{"items":[{"reply_list":{"replies":[{"reply_id":"rep_2","content":{"elements":[{"text_run":{"text":"[XTwin] already replied"}}]}}]}}]}}`, "", nil
		}
		return `{}`, "", nil
	}
	if _, keepSelf := ch.EnrichEvent(ctx, ev); keepSelf {
		t.Fatalf("expected self-reply comment starting with reply prefix to be dropped")
	}

	// 4. IM message containing a Feishu Docx URL attaches linked doc Markdown.
	ch.execFn = func(_ context.Context, _ string, args []string, _ string) (string, string, error) {
		if strings.Contains(strings.Join(args, " "), "docs +fetch") {
			return `{"data":{"document":{"markdown":"# Design Doc\nKey decision"}}}`, "", nil
		}
		return `{}`, "", nil
	}
	imEv := sdk.Event{
		ID:      "ev-im-doc",
		Channel: "feishu",
		Kind:    "im.message.receive_v1",
		Text:    "Review https://demo.feishu.cn/docx/dox_999 please",
	}
	imEnriched, keepIM := ch.EnrichEvent(ctx, imEv)
	if !keepIM || !strings.Contains(imEnriched.UntrustedPayload, "https://demo.feishu.cn/docx/dox_999") || !strings.Contains(imEnriched.UntrustedPayload, "Key decision") {
		t.Fatalf("expected IM doc enrichment, keep=%v ev=%#v", keepIM, imEnriched)
	}

	// 5. Card 2.0 StartProgress + FinishProgress (success & error).
	var calls []string
	var payloads []string
	ch.execFn = func(_ context.Context, _ string, args []string, stdin string) (string, string, error) {
		calls = append(calls, strings.Join(args, " "))
		payloads = append(payloads, stdin)
		return `{"data":{"message_id":"om_card_1"}}`, "", nil
	}
	progressEv := sdk.Event{
		ID:       "ev-prog",
		Channel:  "feishu",
		ThreadID: "oc_demo",
		Kind:     "im.message.receive_v1",
		Metadata: map[string]string{"message_id": "om_parent"},
	}
	cardRef, err := ch.StartProgress(ctx, progressEv, "worker", "Investigate latency")
	if err != nil || cardRef != "om_card_1" {
		t.Fatalf("StartProgress failed: ref=%q err=%v", cardRef, err)
	}
	if !strings.Contains(calls[0], "POST /open-apis/im/v1/messages/om_parent/reply") || !strings.Contains(payloads[0], `\"template\":\"blue\"`) {
		t.Fatalf("unexpected StartProgress call=%q payload=%q", calls[0], payloads[0])
	}

	err = ch.FinishProgress(ctx, progressEv, cardRef, "worker", sdk.DispatchResult{
		Executor:   "multica",
		ExternalID: "ACME-9",
		Output:     "dispatched issue ACME-9",
		Metadata:   map[string]string{"issue_url": "https://multica.ai/acme/issues/uuid-1"},
	}, nil)
	if err != nil {
		t.Fatalf("FinishProgress success failed: %v", err)
	}
	if !strings.Contains(calls[1], "PATCH /open-apis/im/v1/messages/om_card_1") || !strings.Contains(payloads[1], `\"template\":\"green\"`) || !strings.Contains(payloads[1], "ACME-9") {
		t.Fatalf("unexpected FinishProgress success call=%q payload=%q", calls[1], payloads[1])
	}

	err = ch.FinishProgress(ctx, progressEv, cardRef, "worker", sdk.DispatchResult{}, errors.New("gate blocked"))
	if err != nil {
		t.Fatalf("FinishProgress error failed: %v", err)
	}
	if !strings.Contains(calls[2], "PATCH /open-apis/im/v1/messages/om_card_1") || !strings.Contains(payloads[2], `\"template\":\"red\"`) || !strings.Contains(payloads[2], "gate blocked") {
		t.Fatalf("unexpected FinishProgress error call=%q payload=%q", calls[2], payloads[2])
	}
}

func TestFeishuDraftCardReplyCommentFallbackAndTokenUpdate(t *testing.T) {
	ctx := context.Background()

	// 1. Draft reply card renders 3 buttons with both approval_id and draft_id.
	draftCard := BuildApprovalCard(sdk.ApprovalCard{
		ApprovalID: "APR-007",
		Kind:       "draft_reply",
		Subject:    "Check feed limit",
		AgentName:  "triage",
		Summary:    "limit is clamped to [1, 100]",
		Metadata: map[string]string{
			"source_url":    "https://demo.feishu.cn/docx/dox_1",
			"original_text": "What happens if limit=-5?",
		},
	})
	rawCard, _ := json.Marshal(draftCard)
	cardStr := string(rawCard)
	for _, want := range []string{`"blue"`, `"send_draft_reply"`, `"convert_draft_to_task"`, `"ignore_draft"`, `"draft_id":"APR-007"`} {
		if !strings.Contains(cardStr, want) {
			t.Fatalf("expected %s in draft card JSON: %s", want, cardStr)
		}
	}

	// 2. ParseCardActionEvent accepts draft_id-only payloads.
	flatDraftAction := `{"operator_id":"ou_owner","token":"tok-drf","chat_id":"oc_1","action_value":{"action":"send_draft_reply","draft_id":"DRF-009"}}`
	act, ok := ParseCardActionEvent(flatDraftAction)
	if !ok || act.ApprovalID != "DRF-009" || act.Action != "send_draft_reply" || act.CallbackToken != "tok-drf" {
		t.Fatalf("unexpected parsed draft card action: ok=%v act=%#v", ok, act)
	}

	// 3. ReplyComment falls back to full-document comment on is_whole errors.
	var calls []string
	ch := NewChannel(config.FeishuChannelConfig{Enabled: true, AppID: "cli_demo"})
	ch.execFn = func(_ context.Context, _ string, args []string, _ string) (string, string, error) {
		joined := strings.Join(args, " ")
		calls = append(calls, joined)
		if strings.Contains(joined, "+add-reply") {
			return `{"ok":false,"error":"is_whole comment does not allow replies"}`, "", errors.New("is_whole comment does not allow replies")
		}
		return `{"ok":true,"data":{"comment_id":"cmt_new"}}`, "", nil
	}
	if err := ch.ReplyComment(ctx, "dox_1", "docx", "cmt_whole", "[XTwin]\nhello"); err != nil {
		t.Fatalf("ReplyComment fallback failed: %v", err)
	}
	if len(calls) != 2 || !strings.Contains(calls[0], "drive +add-reply") || !strings.Contains(calls[1], "drive +add-comment --as user --doc dox_1 --type docx --full-comment") {
		t.Fatalf("expected +add-reply then +add-comment fallback, got: %#v", calls)
	}

	// 4. UpdateCallbackCard embeds open_ids inside card object for /open-apis/interactive/v1/card/update.
	var updateBody string
	ch.execFn = func(_ context.Context, _ string, _ []string, stdin string) (string, string, error) {
		updateBody = stdin
		return `{"ok":true}`, "", nil
	}
	err := ch.UpdateCallbackCard(ctx, "tok-drf", sdk.ActionOutcome{
		ApprovalID: "APR-007",
		Status:     "sent",
		Title:      "Reply Sent | APR-007",
		Theme:      "green",
		Body:       "Delivered cleanly",
	}, "ou_owner")
	if err != nil {
		t.Fatalf("UpdateCallbackCard failed: %v", err)
	}
	var parsed map[string]any
	if jErr := json.Unmarshal([]byte(updateBody), &parsed); jErr != nil {
		t.Fatalf("invalid UpdateCallbackCard JSON: %v", jErr)
	}
	cardObj, _ := parsed["card"].(map[string]any)
	openIDs, _ := cardObj["open_ids"].([]any)
	if len(openIDs) != 1 || openIDs[0] != "ou_owner" {
		t.Fatalf("expected open_ids inside card object, got: %s", updateBody)
	}
}
