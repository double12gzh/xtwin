package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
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

	if updErr := ch.UpdateProgress(ctx, progressEv, cardRef, "worker", "Round 1: running tool kb__search"); updErr != nil {
		t.Fatalf("UpdateProgress failed: %v", updErr)
	}
	if !strings.Contains(calls[1], "PATCH /open-apis/im/v1/messages/om_card_1") || !strings.Contains(payloads[1], "kb__search") {
		t.Fatalf("unexpected UpdateProgress call=%q payload=%q", calls[1], payloads[1])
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
	if !strings.Contains(calls[2], "PATCH /open-apis/im/v1/messages/om_card_1") || !strings.Contains(payloads[2], `\"template\":\"green\"`) || !strings.Contains(payloads[2], "ACME-9") {
		t.Fatalf("unexpected FinishProgress success call=%q payload=%q", calls[2], payloads[2])
	}

	err = ch.FinishProgress(ctx, progressEv, cardRef, "worker", sdk.DispatchResult{}, errors.New("gate blocked"))
	if err != nil {
		t.Fatalf("FinishProgress error failed: %v", err)
	}
	if !strings.Contains(calls[3], "PATCH /open-apis/im/v1/messages/om_card_1") || !strings.Contains(payloads[3], `\"template\":\"red\"`) || !strings.Contains(payloads[3], "gate blocked") {
		t.Fatalf("unexpected FinishProgress error call=%q payload=%q", calls[3], payloads[3])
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

func TestBaseTrackerSyncTaskFieldMappingSelectFieldsAndRecordID(t *testing.T) {
	ctx := context.Background()

	// 1. Explicit record_id: skips +record-list, passes --record-id, formats select_fields as arrays,
	// omits unmapped pr_number, combines head+pr_url, and does NOT clobber 关联工单 on update.
	var calls [][]string
	tr := NewBaseTracker(config.FeishuBaseTrackerConfig{
		Enabled:   true,
		BaseToken: "base_tok",
		TableID:   "tbl_123",
		StatusMapping: map[string]string{
			"pr_open": "PR待合并",
			"merged":  "已合并",
		},
		FieldMapping: map[string]string{
			"task_id":  "关联工单",
			"status":   "状态",
			"repo":     "目标仓库",
			"pr_url":   "分支与PR",
			"progress": "最近进展",
			"title":    "需求标题",
		},
		SelectFields: []string{"状态", "目标仓库"},
	})
	tr.execFn = func(_ context.Context, _ string, args []string, _ string) (string, string, error) {
		copied := append([]string(nil), args...)
		calls = append(calls, copied)
		return `{"ok":true}`, "", nil
	}

	err := tr.SyncTask(ctx, "RD-001", "merged", map[string]any{
		"record_id": "rec_existing_1",
		"repo":      "demo-service",
		"pr_number": 4,
		"pr_url":    "https://gitcode.com/org/repo/merge_requests/4",
		"head":      "feat/rd-001",
		"progress":  "PR #4 merged",
	})
	if err != nil {
		t.Fatalf("SyncTask with explicit record_id failed: %v", err)
	}
	if len(calls) != 1 {
		t.Fatalf("expected exactly 1 lark-cli call when record_id supplied, got %d: %#v", len(calls), calls)
	}
	joined := strings.Join(calls[0], " ")
	if !strings.Contains(joined, "+record-upsert") || !strings.Contains(joined, "--record-id rec_existing_1") {
		t.Fatalf("expected +record-upsert with --record-id rec_existing_1, got %v", calls[0])
	}
	var payload map[string]any
	for i := 0; i < len(calls[0])-1; i++ {
		if calls[0][i] == "--json" {
			if jErr := json.Unmarshal([]byte(calls[0][i+1]), &payload); jErr != nil {
				t.Fatalf("invalid --json payload: %v", jErr)
			}
		}
	}
	if _, clobbered := payload["关联工单"]; clobbered {
		t.Fatalf("expected existing 关联工单 not to be overwritten on update, got %#v", payload)
	}
	if _, leaked := payload["pr_number"]; leaked {
		t.Fatalf("expected unmapped pr_number omitted, got %#v", payload)
	}
	statusArr, _ := payload["状态"].([]any)
	if len(statusArr) != 1 || statusArr[0] != "已合并" {
		t.Fatalf("expected select array [已合并] for 状态, got %#v", payload["状态"])
	}
	repoArr, _ := payload["目标仓库"].([]any)
	if len(repoArr) != 1 || repoArr[0] != "demo-service" {
		t.Fatalf("expected select array [demo-service] for 目标仓库, got %#v", payload["目标仓库"])
	}
	if payload["分支与PR"] != "feat/rd-001\nhttps://gitcode.com/org/repo/merge_requests/4" {
		t.Fatalf("unexpected 分支与PR value: %#v", payload["分支与PR"])
	}
	if payload["最近进展"] != "PR #4 merged" {
		t.Fatalf("unexpected 最近进展 value: %#v", payload["最近进展"])
	}

	// 2. Missing record_id: looks up via +record-list, skips blank rows, avoids false RD-0010 match,
	// resolves exact RD-001 row rec_real_1, and updates with --record-id rec_real_1.
	calls = nil
	tr.execFn = func(_ context.Context, _ string, args []string, _ string) (string, string, error) {
		copied := append([]string(nil), args...)
		calls = append(calls, copied)
		if strings.Contains(strings.Join(args, " "), "+record-list") {
			return `{"ok":true,"data":{"record_id_list":["rec_blank","rec_10","rec_real_1"],"fields":["需求标题","关联工单","状态"],"data":[[null,null,null],["Task 10","RD-0010 / issue:x",["PR待合并"]],["Task 1","RD-001 / issue:y",["PR待合并"]]]}}`, "", nil
		}
		return `{"ok":true}`, "", nil
	}
	if err := tr.SyncTask(ctx, "RD-001", "merged", map[string]any{"repo": "demo-service"}); err != nil {
		t.Fatalf("SyncTask lookup fallback failed: %v", err)
	}
	if len(calls) != 2 || !strings.Contains(strings.Join(calls[1], " "), "--record-id rec_real_1") {
		t.Fatalf("expected +record-list then +record-upsert --record-id rec_real_1, got %#v", calls)
	}

	// 3. PollRecords skips completely blank rows.
	recs, err := tr.PollRecords(ctx, 20)
	if err != nil || len(recs) != 2 || recs[0].RecordID != "rec_10" || recs[1].RecordID != "rec_real_1" {
		t.Fatalf("expected 2 non-blank records, got %#v err=%v", recs, err)
	}

	// 4. Lookup miss creates a new row with 关联工单 set and no --record-id flag.
	calls = nil
	if err := tr.SyncTask(ctx, "RD-099", "pr_open", map[string]any{"title": "Brand New", "repo": "demo-service"}); err != nil {
		t.Fatalf("SyncTask create path failed: %v", err)
	}
	if len(calls) != 2 || strings.Contains(strings.Join(calls[1], " "), "--record-id") {
		t.Fatalf("expected create without --record-id, got %#v", calls)
	}
	var createPayload map[string]any
	for i := 0; i < len(calls[1])-1; i++ {
		if calls[1][i] == "--json" {
			_ = json.Unmarshal([]byte(calls[1][i+1]), &createPayload)
		}
	}
	if createPayload["关联工单"] != "RD-099" || createPayload["需求标题"] != "Brand New" {
		t.Fatalf("expected 关联工单 and 需求标题 on create, got %#v", createPayload)
	}

	// 5. Token boundary matching handles CJK neighbors and rejects prefix/suffix collisions.
	if !matchesTaskIDToken("工单RD-001已合并", "RD-001") {
		t.Fatalf("expected CJK-adjacent token match")
	}
	if matchesTaskIDToken("RD-0010 / issue", "RD-001") || matchesTaskIDToken("ARD-001", "RD-001") {
		t.Fatalf("expected partial identifier not to match")
	}

	// 6. PollRecords lookup error must propagate rather than silently creating duplicate rows.
	tr.execFn = func(_ context.Context, _ string, _ []string, _ string) (string, string, error) {
		return `{"ok":false,"error":"network down"}`, "", errors.New("network down")
	}
	if err := tr.SyncTask(ctx, "RD-001", "merged", nil); err == nil {
		t.Fatalf("expected SyncTask to fail when lookup fails")
	}

	// 7. Blank rows containing empty select arrays [] or whitespace strings are skipped by PollRecords.
	tr.execFn = func(_ context.Context, _ string, _ []string, _ string) (string, string, error) {
		return `{"ok":true,"data":{"record_id_list":["rec_empty_arr","rec_ws","rec_valid"],"fields":["需求标题","关联工单","状态"],"data":[["",null,[]],["   ","",[]],["Real Task","RD-007",["待分析"]]]}}`, "", nil
	}
	recs, err = tr.PollRecords(ctx, 20)
	if err != nil || len(recs) != 1 || recs[0].RecordID != "rec_valid" {
		t.Fatalf("expected empty-array and whitespace rows skipped, got %#v err=%v", recs, err)
	}

	// 8. FieldMapping omitting "status" does not leak raw "status" key; canonical select_fields
	// wraps direct mapped-column input; explicit mapped column deterministically beats canonical key.
	partialTr := NewBaseTracker(config.FeishuBaseTrackerConfig{
		Enabled:   true,
		BaseToken: "base_tok",
		TableID:   "tbl_123",
		FieldMapping: map[string]string{
			"repo": "目标仓库",
		},
		SelectFields: []string{"repo"},
	})
	var partialPayload map[string]any
	partialTr.execFn = func(_ context.Context, _ string, args []string, _ string) (string, string, error) {
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "--json" {
				_ = json.Unmarshal([]byte(args[i+1]), &partialPayload)
			}
		}
		return `{"ok":true}`, "", nil
	}
	for iter := 0; iter < 10; iter++ {
		partialPayload = nil
		if err := partialTr.SyncTask(ctx, "RD-001", "merged", map[string]any{
			"record_id": "rec_1",
			"repo":      "canonical_repo",
			"目标仓库":      "explicit_repo",
		}); err != nil {
			t.Fatalf("partialTr SyncTask failed: %v", err)
		}
		if _, leakedStatus := partialPayload["status"]; leakedStatus {
			t.Fatalf("expected unmapped status key omitted, got %#v", partialPayload)
		}
		repoSel, _ := partialPayload["目标仓库"].([]any)
		if len(repoSel) != 1 || repoSel[0] != "explicit_repo" {
			t.Fatalf("iter %d: expected explicit 目标仓库 formatted as select array [explicit_repo], got %#v", iter, partialPayload["目标仓库"])
		}
	}
}

func TestFeishuChatTypeOwnerPassiveParseAndThreadActivityReader(t *testing.T) {
	ctx := context.Background()

	// P2P message chat_type normalizes to "direct".
	p2pRaw := `{"event_id":"ev_p2p_1","message_id":"om_p1","chat_id":"oc_p2p_1","chat_type":"p2p","sender_id":"ou_user1","sender_type":"user","content":"hello"}`
	evP2P, ok := ParseInboundEventWithBot("im.message.receive_v1", p2pRaw, "ou_bot")
	if !ok || evP2P.Metadata["chat_type"] != "direct" {
		t.Fatalf("expected p2p chat_type normalized to direct, got ok=%v meta=%#v", ok, evP2P.Metadata)
	}

	// Owner unmentioned group reply is emitted with bot_addressed=false when ownerIDs is configured,
	// whereas non-owner unmentioned group chatter remains ignored.
	ownerReplyRaw := `{"event_id":"ev_own_1","message_id":"om_r2","parent_id":"om_q1","chat_id":"oc_grp_1","chat_type":"group","sender_id":"ou_owner","sender_type":"user","content":"handled in release v1.2","mentions":[]}`
	evOwner, ok := ParseInboundEventWithBotAndOwners("im.message.receive_v1", ownerReplyRaw, "ou_bot", map[string]struct{}{"ou_owner": {}})
	if !ok || evOwner.Metadata["chat_type"] != "group" || evOwner.Metadata["bot_addressed"] != "false" || evOwner.Metadata[sdk.MetaKeyReplyTo] != "om_q1" {
		t.Fatalf("expected owner group reply emitted with bot_addressed=false and reply_to=om_q1, got ok=%v meta=%#v", ok, evOwner.Metadata)
	}
	nonOwnerRaw := `{"event_id":"ev_non_1","message_id":"om_r3","chat_id":"oc_grp_1","chat_type":"group","sender_id":"ou_colleague","sender_type":"user","content":"random chatter","mentions":[]}`
	if _, ok := ParseInboundEventWithBotAndOwners("im.message.receive_v1", nonOwnerRaw, "ou_bot", map[string]struct{}{"ou_owner": {}}); ok {
		t.Fatal("expected non-owner unmentioned group chatter to stay ignored")
	}

	// Default RadarPollHistory=false does zero CLI calls.
	disabled := NewChannel(config.FeishuChannelConfig{Enabled: true})
	var reader sdk.ThreadActivityReader = disabled
	calls := 0
	disabled.execFn = func(_ context.Context, _ string, _ []string, _ string) (string, string, error) {
		calls++
		return `{"ok":true}`, "", nil
	}
	active, actor, err := reader.HasActorActivitySince(ctx, "oc_grp_1", "om_q1", time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), []string{"ou_owner"})
	if err != nil || active || actor != "" || calls != 0 {
		t.Fatalf("expected RadarPollHistory=false to skip lark-cli call, got active=%v actor=%q calls=%d err=%v", active, actor, calls, err)
	}

	// RadarPollHistory=true invokes lark-cli im +chat-messages-list and detects owner activity.
	pollCh := NewChannel(config.FeishuChannelConfig{
		Enabled:          true,
		RadarPollHistory: true,
	})
	var capturedArgs []string
	pollCh.execFn = func(_ context.Context, _ string, args []string, _ string) (string, string, error) {
		capturedArgs = append([]string(nil), args...)
		return `{"ok":true,"data":{"items":[{"message_id":"om_r2","parent_id":"om_q1","create_time":"1796119320000","sender":{"id":"ou_owner","sender_type":"user"}}]}}`, "", nil
	}
	active, actor, err = pollCh.HasActorActivitySince(ctx, "oc_grp_1", "om_q1", time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), []string{"ou_owner"})
	if err != nil || !active || actor != "ou_owner" {
		t.Fatalf("expected Feishu owner activity detected, got active=%v actor=%q err=%v", active, actor, err)
	}
	if !strings.Contains(strings.Join(capturedArgs, " "), "im +chat-messages-list") {
		t.Fatalf("unexpected Feishu history poll args: %v", capturedArgs)
	}

	// Stripped @mention names are preserved in MetaKeyMentionedNames for Layer 3 specialist routing,
	// and unquoted history items missing create_time do NOT falsely auto-resolve!
	aliasRaw := `{"event_id":"ev_alias_1","message_id":"om_a1","chat_id":"oc_grp_1","chat_type":"group","sender_id":"ou_user1","sender_type":"user","content":"{\"text\":\"@_user_1 @_user_2 inspect order-api\"}","mentions":[{"id":"ou_bot","name":"XTwin"},{"id":"ou_sre","name":"oncall"}]}`
	evAlias, ok := ParseInboundEventWithBot("im.message.receive_v1", aliasRaw, "ou_bot")
	if !ok || !strings.Contains(evAlias.Metadata[sdk.MetaKeyMentionedNames], "@oncall") {
		t.Fatalf("expected Feishu mentions preserved in MetaKeyMentionedNames, got ok=%v meta=%#v", ok, evAlias.Metadata)
	}

	pollCh.execFn = func(_ context.Context, _ string, _ []string, _ string) (string, string, error) {
		return `{"ok":true,"data":{"items":[{"message_id":"om_notime","sender":{"id":"ou_owner","sender_type":"user"}}]}}`, "", nil
	}
	activeNoTS, _, err := pollCh.HasActorActivitySince(ctx, "oc_grp_1", "om_q1", time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), []string{"ou_owner"})
	if err != nil || activeNoTS {
		t.Fatalf("expected Feishu unquoted item without timestamp NOT to falsely auto-resolve, got active=%v err=%v", activeNoTS, err)
	}
}

func TestFeishuImageAndPostAttachmentExtraction(t *testing.T) {
	// 1. Direct msg_type="image" without text sets Text="[image attachment]" and extracts image_key.
	imgRaw := `{"event_id":"ev_img_1","message_id":"om_img_1","chat_id":"oc_p2p_1","chat_type":"p2p","msg_type":"image","sender_id":"ou_user1","sender_type":"user","content":"{\"image_key\":\"img_v3_001\"}"}`
	evImg, ok := ParseInboundEventWithBot("im.message.receive_v1", imgRaw, "ou_bot")
	if !ok || evImg.Text != "[image attachment]" || len(evImg.Attachments) != 1 || evImg.Attachments[0].FileID != "img_v3_001" {
		t.Fatalf("expected Feishu image message extracted cleanly, got ok=%v text=%q atts=%#v", ok, evImg.Text, evImg.Attachments)
	}

	// 2. Group `post` message with @bot mention + embedded image extracts text + AttachmentRef!
	postRaw := `{"event_id":"ev_post_1","message_id":"om_post_1","chat_id":"oc_grp_1","chat_type":"group","msg_type":"post","sender_id":"ou_user1","sender_type":"user","mentions":[{"id":"ou_bot","name":"XTwin"}],"content":"{\"title\":\"Alert\",\"content\":[[{\"tag\":\"at\",\"user_id\":\"ou_bot\"},{\"tag\":\"text\",\"text\":\"gateway 502 screenshot\"},{\"tag\":\"img\",\"image_key\":\"img_v3_post_2\"}]]}"}`
	evPost, ok := ParseInboundEventWithBot("im.message.receive_v1", postRaw, "ou_bot")
	if !ok || !strings.Contains(evPost.Text, "gateway 502 screenshot") || len(evPost.Attachments) != 1 || evPost.Attachments[0].FileID != "img_v3_post_2" {
		t.Fatalf("expected Feishu post text + embedded image extracted, got ok=%v text=%q atts=%#v", ok, evPost.Text, evPost.Attachments)
	}

	// 3. DownloadAttachment runs inside temporary CWD with relative --output (macOS lark-cli allowlist safe).
	mockBin := filepath.Join(t.TempDir(), "mock-lark-cli.sh")
	script := "#!/bin/sh\nprintf '\\211PNG\\r\\n\\032\\nfeishu-img' > resource.bin\nprintf '{\"ok\":true}'\n"
	if err := os.WriteFile(mockBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	dlCh := NewChannel(config.FeishuChannelConfig{Enabled: true, CLIBin: mockBin})
	dlCh.bin = mockBin
	data, mime, err := dlCh.DownloadAttachment(context.Background(), evImg, evImg.Attachments[0], 1024*1024)
	if err != nil || mime != "image/png" || !strings.Contains(string(data), "feishu-img") {
		t.Fatalf("expected Feishu DownloadAttachment PNG bytes, got len=%d mime=%q err=%v", len(data), mime, err)
	}

	// 4. Populate MetaKeyRootMessageID from Feishu root_id (falling back to parent_id).
	rootNested := `{"header":{"event_id":"ev_root_1"},"event":{"sender":{"sender_id":{"open_id":"ou_alice"}},"message":{"chat_id":"oc_grp_1","chat_type":"group","message_id":"om_reply_3","parent_id":"om_reply_2","root_id":"om_root_1","mentions":[{"id":{"open_id":"ou_bot"},"name":"XTwin"}],"content":"{\"text\":\"@_user_1 follow up\"}"}}}`
	evRoot, ok := ParseInboundEventWithBot("im.message.receive_v1", rootNested, "ou_bot")
	if !ok || evRoot.Metadata[sdk.MetaKeyRootMessageID] != "om_root_1" || evRoot.Metadata[sdk.MetaKeyReplyTo] != "om_reply_2" {
		t.Fatalf("expected root_message_id=om_root_1 and reply_to=om_reply_2, got ok=%v meta=%#v", ok, evRoot.Metadata)
	}
	parentOnlyFlat := `{"event_id":"ev_root_2","message_id":"om_reply_4","parent_id":"om_root_only","chat_id":"oc_grp_1","chat_type":"group","sender_id":"ou_alice","sender_type":"user","content":"@XTwin second reply","mentions":[{"id":"ou_bot","name":"XTwin"}]}`
	evParentOnly, ok := ParseInboundEventWithBot("im.message.receive_v1", parentOnlyFlat, "ou_bot")
	if !ok || evParentOnly.Metadata[sdk.MetaKeyRootMessageID] != "om_root_only" {
		t.Fatalf("expected fallback root_message_id=om_root_only from parent_id, got ok=%v meta=%#v", ok, evParentOnly.Metadata)
	}
}

func TestFeishuSubprocessLimiterWrapsCommandsAndDownload(t *testing.T) {
	mockBin := filepath.Join(t.TempDir(), "mock-lark.sh")
	script := "#!/bin/sh\nif [ \"$2\" = \"+messages-resources-download\" ]; then\n  printf '\\211PNG\\r\\n\\032\\nimg' > resource.bin\nfi\nprintf '{\"ok\":true}'\n"
	if err := os.WriteFile(mockBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	ch := NewChannel(config.FeishuChannelConfig{Enabled: true, CLIBin: mockBin, DefaultChatID: "oc_test"})
	ch.bin = mockBin

	var acquires, releases int
	ctx := sdk.WithSubprocessLimiter(sdk.WithInteractiveExecution(context.Background(), true), func(_ context.Context, interactive bool) (func(), error) {
		if !interactive {
			t.Error("expected interactive=true")
		}
		acquires++
		return func() { releases++ }, nil
	})
	if err := ch.Send(ctx, "oc_test", "hello", nil); err != nil {
		t.Fatalf("Send failed: %v", err)
	}
	if _, _, err := ch.DownloadAttachment(ctx, sdk.Event{ID: "om_1"}, sdk.AttachmentRef{Kind: "image", FileID: "img_1"}, 4096); err != nil {
		t.Fatalf("DownloadAttachment failed: %v", err)
	}
	if acquires != 2 || releases != 2 {
		t.Fatalf("expected 2 subprocess acquires & releases across Send and DownloadAttachment, got acquires=%d releases=%d", acquires, releases)
	}
}

func TestFeishuMultiOptionCardConfirmLinkAndSelectedOptionCallback(t *testing.T) {
	card := BuildApprovalCard(sdk.ApprovalCard{
		ApprovalID: "APR-FS-OPT-1",
		Kind:       sdk.ApprovalKindTaskDispatch,
		Subject:    "Scale worker pool",
		AgentName:  "ops",
		Question:   "Which cluster tier?",
		Options:    []string{"tier-small", "tier-large"},
		Metadata: map[string]string{
			"confirm_url": "https://console.internal.test/act/tok_fs_1",
		},
	})
	rawBytes, err := json.Marshal(card)
	if err != nil {
		t.Fatal(err)
	}
	rawStr := string(rawBytes)
	if !strings.Contains(rawStr, "[Open Confirm / Edit Page](https://console.internal.test/act/tok_fs_1)") ||
		!strings.Contains(rawStr, "Which cluster tier?") ||
		!strings.Contains(rawStr, `"selected_option":"tier-small"`) ||
		!strings.Contains(rawStr, `"selected_option":"tier-large"`) ||
		!strings.Contains(rawStr, `"action":"reject"`) {
		t.Fatalf("expected confirm_url link, question, option buttons, and Reject in Feishu card, got: %s", rawStr)
	}

	cbJSON := `{"event":{"token":"tok_fs_opt","operator":{"open_id":"ou_owner"},"context":{"open_chat_id":"oc_1"},"action":{"value":{"action":"approve","approval_id":"APR-FS-OPT-1","selected_option":"tier-large"}}}}`
	act, ok := ParseCardActionEvent(cbJSON)
	if !ok || act.SelectedOption != "tier-large" {
		t.Fatalf("expected ParseCardActionEvent SelectedOption='tier-large', got ok=%v act=%#v", ok, act)
	}
	ev, ok := ParseInboundEventWithBot("card.action.trigger", cbJSON, "ou_bot")
	if !ok || ev.Metadata["selected_option"] != "tier-large" {
		t.Fatalf("expected ParseInboundEventWithBot metadata selected_option='tier-large', got ok=%v ev=%#v", ok, ev)
	}
}

func TestFeishuReactionAutoResolveAndGroupContextWindow(t *testing.T) {
	ctx := context.Background()

	// 1. HasActorActivitySince detects Owner reaction on target message om_q1 (ignoring non-owner and bot reactions).
	pollCh := NewChannel(config.FeishuChannelConfig{
		Enabled:               true,
		BotOpenID:             "ou_bot",
		RadarPollHistory:      true,
		ContextWindowMessages: 3,
	})
	var pollArgs []string
	pollCh.execFn = func(_ context.Context, _ string, args []string, _ string) (string, string, error) {
		pollArgs = append([]string(nil), args...)
		return `{
			"ok": true,
			"data": {
				"items": [
					{
						"message_id": "om_q1",
						"create_time": "1764755990000",
						"sender": {"id": "ou_colleague", "sender_type": "user"},
						"reactions": [
							{"reaction_type": {"emoji_type": "DONE"}, "operator": {"operator_id": "ou_bot", "operator_type": "app"}},
							{"reaction_type": {"emoji_type": "THUMBSUP"}, "operator": {"operator_id": "ou_owner", "operator_type": "user"}}
						]
					}
				]
			}
		}`, "", nil
	}
	active, actor, err := pollCh.HasActorActivitySince(ctx, "oc_grp_rx", "om_q1", time.UnixMilli(1764756000000).UTC(), []string{"ou_owner"})
	if err != nil || !active || actor != "ou_owner" {
		t.Fatalf("expected Feishu HasActorActivitySince to detect Owner reaction on om_q1, got active=%v actor=%q err=%v", active, actor, err)
	}
	for _, a := range pollArgs {
		if a == "--no-reactions" {
			t.Fatalf("expected Feishu HasActorActivitySince NOT to pass --no-reactions, got %v", pollArgs)
		}
	}

	// 2. Inbound im.message.reaction.created_v1 from Owner emits Kind="reaction" with reaction_target_id; non-owner is ignored.
	ownerRxJSON := `{"header":{"event_id":"ev_fs_rx_1"},"event":{"message_id":"om_q1","reaction_type":{"emoji_type":"OK"},"operator_type":"user","user_id":{"open_id":"ou_owner"}}}`
	rxEv, ok := ParseInboundEventWithBotAndOwners("im.message.reaction.created_v1", ownerRxJSON, "ou_bot", map[string]struct{}{"ou_owner": {}})
	if !ok || rxEv.Kind != "reaction" || rxEv.Metadata["reaction_target_id"] != "om_q1" || rxEv.ActorID != "ou_owner" {
		t.Fatalf("expected Owner reaction event parsed cleanly, got ok=%v ev=%#v", ok, rxEv)
	}
	otherRxJSON := `{"header":{"event_id":"ev_fs_rx_2"},"event":{"message_id":"om_q1","reaction_type":{"emoji_type":"OK"},"operator_type":"user","user_id":{"open_id":"ou_stranger"}}}`
	if _, ok := ParseInboundEventWithBotAndOwners("im.message.reaction.created_v1", otherRxJSON, "ou_bot", map[string]struct{}{"ou_owner": {}}); ok {
		t.Fatal("expected non-owner reaction event ignored")
	}

	// 3. EnrichEvent populates context_window for group messages while excluding current message_id!
	pollCh.execFn = func(_ context.Context, _ string, _ []string, _ string) (string, string, error) {
		return `{
			"ok": true,
			"data": {
				"items": [
					{"message_id": "om_1", "create_time": "1764756010000", "sender": {"id": "ou_alice", "sender_type": "user"}, "body": {"content": "{\"text\":\"billing webhook returned 504\"}"}},
					{"message_id": "om_2", "create_time": "1764756020000", "sender": {"id": "ou_bob", "sender_type": "user"}, "body": {"content": "{\"text\":\"trace_id=trc-9988\"}"}},
					{"message_id": "om_3", "create_time": "1764756030000", "sender": {"id": "ou_bob", "sender_type": "user"}, "body": {"content": "{\"text\":\"@XTwin take a look\"}"}}
				]
			}
		}`, "", nil
	}
	enriched, keep := pollCh.EnrichEvent(ctx, sdk.Event{
		ID:       "ev_fs_3",
		Channel:  "feishu",
		ActorID:  "ou_bob",
		ThreadID: "oc_grp_rx",
		Kind:     "im.message.receive_v1",
		Text:     "take a look",
		Metadata: map[string]string{
			sdk.MetaKeyChatType: sdk.ChatTypeGroup,
			"message_id":        "om_3",
		},
	})
	if !keep {
		t.Fatal("expected Feishu EnrichEvent keep=true")
	}
	cw := enriched.Metadata["context_window"]
	if !strings.Contains(cw, "billing webhook returned 504") ||
		!strings.Contains(cw, "trace_id=trc-9988") ||
		strings.Contains(cw, "take a look") {
		t.Fatalf("unexpected Feishu context_window: %q", cw)
	}
}

func TestFeishuInteractiveMenuCardCallbackAndInPlaceUpdate(t *testing.T) {
	ctx := context.Background()
	buttonsJSON := `[
		{"label":"Gate: ALL_MANUAL","action":"menu_select","context":{"menu_intent_id":"mnu_000000000001"}},
		{"label":"Approve T-001","action":"menu_select","primary":true,"context":{"menu_intent_id":"mnu_000000000002"}}
	]`

	var calls []struct {
		args  []string
		stdin string
	}
	ch := NewChannel(config.FeishuChannelConfig{Enabled: true, DefaultChatID: "oc_menu_1"})
	ch.execFn = func(_ context.Context, _ string, args []string, stdin string) (string, string, error) {
		calls = append(calls, struct {
			args  []string
			stdin string
		}{args: append([]string(nil), args...), stdin: stdin})
		return `{"ok":true,"data":{"message_id":"om_menu_card_1"}}`, "", nil
	}

	// 1. Initial Kind="menu" SendApprovalCard sends interactive menu card with menu_intent_id button values (no Approval ID clutter).
	msgID, err := ch.SendApprovalCard(ctx, "oc_menu_1", sdk.ApprovalCard{
		ApprovalID: "MENU",
		Kind:       "menu",
		Title:      "XTwin Control Menu (1/2)",
		Subject:    "Control Menu",
		Summary:    "**Gate**: `AUTO` | **Pending Approvals**: 1",
		Metadata: map[string]string{
			"menu_buttons_json": buttonsJSON,
		},
	})
	if err != nil || msgID != "om_menu_card_1" {
		t.Fatalf("SendApprovalCard(menu) failed: msgID=%q err=%v", msgID, err)
	}
	if len(calls) != 1 || !strings.Contains(strings.Join(calls[0].args, " "), "POST /open-apis/im/v1/messages") {
		t.Fatalf("expected initial POST /open-apis/im/v1/messages, got %+v", calls)
	}
	if strings.Contains(calls[0].stdin, "Approval ID") || !strings.Contains(calls[0].stdin, "mnu_000000000001") || !strings.Contains(calls[0].stdin, "mnu_000000000002") {
		t.Fatalf("expected clean menu card with opaque menu_intent_id buttons, got stdin=%s", calls[0].stdin)
	}

	// 2. Callback parsing (both nested Event v2 and flat lark-cli) extracts menu_intent_id + open_message_id / existing_message_id!
	cbNested := `{"header":{"event_id":"ev_fs_menu_1"},"event":{"token":"c-tok-menu-1","operator":{"open_id":"ou_owner"},"context":{"open_chat_id":"oc_menu_1","open_message_id":"om_menu_card_1"},"action":{"value":{"action":"menu_select","menu_intent_id":"mnu_000000000001"}}}}`
	evNested, ok := ParseInboundEventWithBot("card.action.trigger", cbNested, "ou_bot")
	if !ok || evNested.Metadata["menu_intent_id"] != "mnu_000000000001" || evNested.Metadata["existing_message_id"] != "om_menu_card_1" {
		t.Fatalf("expected nested Feishu menu callback parsed with menu_intent_id & existing_message_id, got ok=%v ev=%#v", ok, evNested)
	}
	cbFlat := `{"event_id":"ev_fs_menu_2","token":"c-tok-menu-2","operator_id":"ou_owner","open_chat_id":"oc_menu_1","open_message_id":"om_menu_card_1","action_value":{"action":"menu_select","menu_intent_id":"mnu_000000000002"}}`
	evFlat, ok := ParseInboundEventWithBot("card.action.trigger", cbFlat, "ou_bot")
	if !ok || evFlat.Metadata["menu_intent_id"] != "mnu_000000000002" || evFlat.Metadata["existing_message_id"] != "om_menu_card_1" {
		t.Fatalf("expected flat Feishu menu callback parsed with menu_intent_id & existing_message_id, got ok=%v ev=%#v", ok, evFlat)
	}

	// 3. SendApprovalCard(Kind="menu") with existing_message_id="om_menu_card_1" patches the existing card in-place via PATCH!
	patchedID, err := ch.SendApprovalCard(ctx, "oc_menu_1", sdk.ApprovalCard{
		ApprovalID: "MENU",
		Kind:       "menu",
		Title:      "XTwin Control Menu (1/2)",
		Summary:    "**Gate**: `ALL_MANUAL` | **Pending Approvals**: 1",
		Metadata: map[string]string{
			"menu_buttons_json":   buttonsJSON,
			"existing_message_id": "om_menu_card_1",
		},
	})
	if err != nil || patchedID != "om_menu_card_1" {
		t.Fatalf("in-place menu card PATCH failed: id=%q err=%v", patchedID, err)
	}
	if len(calls) != 2 || !strings.Contains(strings.Join(calls[1].args, " "), "PATCH /open-apis/im/v1/messages/om_menu_card_1") {
		t.Fatalf("expected PATCH /open-apis/im/v1/messages/om_menu_card_1, got %v", calls[1].args)
	}
}

func TestFeishuChannelSeams(t *testing.T) {
	ch := NewChannel(config.FeishuChannelConfig{DefaultChatID: "oc_default"})

	menuEv := sdk.Event{Kind: "action", Metadata: map[string]string{
		sdk.MetaKeyMessageID:     "om_msg_1",
		sdk.MetaKeyCallbackToken: "c_tok",
	}}
	if got := ch.MenuCardContext(menuEv)["existing_message_id"]; got != "om_msg_1" {
		t.Fatalf("expected om_ message id preferred, got %q", got)
	}
	tokEv := sdk.Event{Kind: "action", Metadata: map[string]string{sdk.MetaKeyCallbackToken: "c_tok"}}
	if got := ch.MenuCardContext(tokEv)["existing_message_id"]; got != "c_tok" {
		t.Fatalf("expected callback token fallback, got %q", got)
	}
	plainEv := sdk.Event{Kind: "message", Metadata: map[string]string{sdk.MetaKeyMessageID: "om_msg_1"}}
	if got := ch.MenuCardContext(plainEv); len(got) != 0 {
		t.Fatalf("expected no existing message for plain messages, got %#v", got)
	}
	if tid, ok := ch.OwnerDMThreadID(" ou_1 "); !ok || tid != "ou_1" {
		t.Fatalf("expected identity owner DM mapping, got %q ok=%v", tid, ok)
	}
	if _, ok := ch.OwnerDMThreadID(""); ok {
		t.Fatal("expected empty owner ID to be unsupported")
	}
	if ch.DefaultThreadID() != "oc_default" {
		t.Fatalf("unexpected default thread %q", ch.DefaultThreadID())
	}
	if got := ch.ResolveCallbackRef(" ref ", "thread"); got != "ref" {
		t.Fatalf("expected identity callback ref, got %q", got)
	}
}

func TestFeishuChannelCapabilitiesContract(t *testing.T) {
	ch := NewChannel(config.FeishuChannelConfig{Enabled: true})
	got := sdk.ResolveChannelCapabilities(ch)
	want := sdk.ChannelCapabilities{
		SupportsInboundListen:    true,
		SupportsOwnerDM:          true,
		SupportsInteractiveCards: true,
		SupportsMenuCardContext:  true,
		SupportsCardRef:          true,
		SupportsProgressCards:    true,
		SupportsEventEnrichment:  true,
		SupportsAttachments:      true,
		SupportsCommentReplies:   true,
		SupportsThreadActivity:   true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Feishu ChannelCapabilities mismatch:\ngot:  %#v\nwant: %#v", got, want)
	}
	if _, ok := any(ch).(sdk.MessagingChannel); !ok {
		t.Fatal("expected feishu Channel to satisfy sdk.MessagingChannel")
	}
	if _, ok := any(ch).(sdk.InteractiveCardChannel); !ok {
		t.Fatal("expected feishu Channel to satisfy sdk.InteractiveCardChannel")
	}
	if _, ok := any(ch).(sdk.MediaEnrichmentChannel); !ok {
		t.Fatal("expected feishu Channel to satisfy sdk.MediaEnrichmentChannel")
	}
	if _, ok := any(ch).(sdk.ThreadContextChannel); !ok {
		t.Fatal("expected feishu Channel to satisfy sdk.ThreadContextChannel")
	}
}

func TestFeishuApprovalCardAllowSimilarButtonAndCallbackParsing(t *testing.T) {
	// 1. Eligible low-risk card renders approve_similar button.
	lowCard := BuildApprovalCard(sdk.ApprovalCard{
		ApprovalID:           "APR-FS-LOW",
		Kind:                 sdk.ApprovalKindToolApproval,
		Subject:              "Tool approval: node__git_status",
		AgentName:            "ops",
		AllowSimilarEligible: true,
		Metadata: map[string]string{
			sdk.MetaKeyToolName:  "node__git_status",
			sdk.MetaKeyRiskLevel: sdk.ApprovalRiskLow,
		},
	})
	rawLow, _ := json.Marshal(lowCard)
	if !strings.Contains(string(rawLow), `"action":"approve_similar"`) || !strings.Contains(string(rawLow), `Allow Similar`) {
		t.Fatalf("expected approve_similar button in low-risk Feishu card, got %s", string(rawLow))
	}

	// 2. High-risk / draft_reply cards NEVER render approve_similar button.
	highCard := BuildApprovalCard(sdk.ApprovalCard{
		ApprovalID:           "APR-FS-HIGH",
		Kind:                 sdk.ApprovalKindTaskDispatch,
		Subject:              "Deploy release to production",
		AllowSimilarEligible: true,
		Metadata:             map[string]string{sdk.MetaKeyRiskLevel: sdk.ApprovalRiskHigh},
	})
	rawHigh, _ := json.Marshal(highCard)
	if strings.Contains(string(rawHigh), "approve_similar") {
		t.Fatalf("high-risk Feishu card must NEVER render approve_similar, got %s", string(rawHigh))
	}
	draftCard := BuildApprovalCard(sdk.ApprovalCard{
		ApprovalID:           "APR-FS-DRF",
		Kind:                 sdk.ApprovalKindDraftReply,
		Subject:              "Reply to group",
		Summary:              "Draft text",
		AllowSimilarEligible: true,
	})
	rawDraft, _ := json.Marshal(draftCard)
	if strings.Contains(string(rawDraft), "approve_similar") {
		t.Fatalf("draft_reply Feishu card must NEVER render approve_similar, got %s", string(rawDraft))
	}

	// 3. ParseCardActionEvent extracts approve_similar cleanly.
	rawCB := `{"event":{"token":"tok-allow","operator":{"open_id":"ou_owner"},"context":{"open_chat_id":"oc_1"},"action":{"value":{"action":"approve_similar","approval_id":"APR-FS-LOW"}}}}`
	act, ok := ParseCardActionEvent(rawCB)
	if !ok || act.Action != sdk.ApprovalActionApproveSimilar || act.ApprovalID != "APR-FS-LOW" || act.ActorID != "ou_owner" {
		t.Fatalf("unexpected parsed Feishu approve_similar action: ok=%v act=%+v", ok, act)
	}
}
