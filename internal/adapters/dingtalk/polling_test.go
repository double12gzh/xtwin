package dingtalk

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestPollAliasGroupsCapturesPlainTextAliasAndPrecedingAlertCard(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)

	tmpDir := t.TempDir()
	mockDWS := filepath.Join(tmpDir, "dws")
	outFile := filepath.Join(tmpDir, "messages.json")
	argsLog := filepath.Join(tmpDir, "args.log")

	payload := map[string]any{
		"messages": []map[string]any{
			{
				"messageId":    "msg_chatter_1",
				"senderNick":   "ColleagueA",
				"senderOpenId": "odt_col_a",
				"sender_type":  "user",
				"createTime":   now.Add(-10 * time.Minute).Format(time.RFC3339),
				"content":      "早上好，今天发布窗口在晚上",
			},
			{
				"messageId":   "msg_alert_1",
				"senderNick":  "AlertBot",
				"sender_type": "bot",
				"msgType":     "interactiveCard",
				"createTime":  now.Add(-4 * time.Minute).Format(time.RFC3339),
				"cardData": map[string]any{
					"title":    "HTTP 502 Alert",
					"markdown": "order-api upstream timeout trace_id=tr_9981",
				},
			},
			{
				"messageId":            "msg_alias_1",
				"senderNick":           "ColleagueB",
				"senderOpenDingtalkId": "odt_col_b",
				"sender_type":          "user",
				"createTime":           now.Add(-2 * time.Minute).Format(time.RFC3339),
				"content":              "@sre-bot 请帮看下上面这个告警的原因",
			},
		},
	}
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outFile, rawPayload, 0o600); err != nil {
		t.Fatal(err)
	}

	script := fmt.Sprintf(`#!/bin/sh
set -eu
echo "$*" >> %q
if [ "$1" = "chat" ] && [ "$2" = "+chat-messages" ]; then
  cat %q
  exit 0
fi
echo '{"success":true}'
`, argsLog, outFile)
	if err := os.WriteFile(mockDWS, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	dataDir := filepath.Join(tmpDir, "data")
	st, err := store.Open(ctx, dataDir, "XT", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	ch := NewChannel(config.DingTalkChannelConfig{
		Enabled: true,
		CLIBin:  mockDWS,
		Profile: "work:u1",
	})
	ch.nowFn = func() time.Time { return now }
	ch.SetAuditStore(st)
	ch.SetPollStatePath(filepath.Join(dataDir, pollStateFileName))
	ch.SetAgents(map[string]config.AgentConfig{
		"sre": {
			MatchChannels:  []string{"dingtalk"},
			MatchThreads:   []string{"cid_ops_alert"},
			MentionAliases: []string{"sre-bot", "@oncall"},
		},
		"feishu_only": {
			MatchChannels:  []string{"feishu"},
			MatchThreads:   []string{"oc_feishu_1"},
			MentionAliases: []string{"feishu-bot"},
		},
	})

	var got []sdk.Event
	res := ch.PollAliasGroupsOnce(ctx, func(_ context.Context, ev sdk.Event) {
		got = append(got, ev)
	})
	if res.GroupsChecked != 1 || res.Emitted != 1 || res.Errors != 0 {
		t.Fatalf("unexpected PollAliasGroupsOnce result: %#v", res)
	}
	if len(got) != 1 {
		t.Fatalf("expected 1 emitted event, got %d", len(got))
	}

	ev := got[0]
	if ev.ID != "msg_alias_1" || ev.ThreadID != "cid_ops_alert" {
		t.Fatalf("unexpected event identity: %#v", ev)
	}
	if ev.Metadata[sdk.MetaKeyChatType] != sdk.ChatTypeGroup || ev.Metadata[sdk.MetaKeyBotAddressed] != "true" {
		t.Fatalf("expected group + bot_addressed=true metadata, got %#v", ev.Metadata)
	}
	if !strings.Contains(ev.Metadata[sdk.MetaKeyMentionedNames], "@sre-bot") {
		t.Fatalf("expected @sre-bot preserved in MetaKeyMentionedNames, got %#v", ev.Metadata)
	}
	ctxWin := ev.Metadata[sdk.MetaKeyContextWindow]
	if !strings.Contains(ctxWin, "HTTP 502 Alert") || !strings.Contains(ctxWin, "trace_id=tr_9981") {
		t.Fatalf("expected immediately preceding bot alert card in MetaKeyContextWindow, got %q", ctxWin)
	}
	if ev.Metadata["preceding_alert_message_id"] != "msg_alert_1" {
		t.Fatalf("expected preceding_alert_message_id=msg_alert_1, got %q", ev.Metadata["preceding_alert_message_id"])
	}

	// Verify router routes the emitted event to "sre" via Layer 3 @MentionAliases.
	rt := intake.NewRouter(&config.Config{
		Roles: config.RolesConfig{Default: "assistant"},
		Agents: map[string]config.AgentConfig{
			"assistant": {},
			"sre": {
				MatchChannels:  []string{"dingtalk"},
				MatchThreads:   []string{"cid_ops_alert"},
				MentionAliases: []string{"sre-bot"},
			},
		},
	})
	routeRes := rt.RouteEvent(ev)
	if routeRes.AgentName != "sre" || routeRes.Mode != intake.RouteModeDirect {
		t.Fatalf("expected alias-polled event to route to sre, got %#v", routeRes)
	}

	// Verify EnrichEvent preserves already-populated MetaKeyContextWindow without extra dws calls.
	enriched, keep := ch.EnrichEvent(ctx, ev)
	if !keep || enriched.Metadata[sdk.MetaKeyContextWindow] != ctxWin {
		t.Fatalf("expected EnrichEvent to preserve captured bot alert context, got keep=%v ctx=%q", keep, enriched.Metadata[sdk.MetaKeyContextWindow])
	}

	// Second poll on identical history must skip both seen and dropped messages with zero re-emissions.
	var got2 []sdk.Event
	res2 := ch.PollAliasGroupsOnce(ctx, func(_ context.Context, e sdk.Event) {
		got2 = append(got2, e)
	})
	if len(got2) != 0 || res2.Emitted != 0 || res2.SkippedDedup < 2 {
		t.Fatalf("expected second poll to deduplicate seen and dropped messages, got res2=%#v got2=%d", res2, len(got2))
	}

	// Verify sync_cursors updated for dingtalk:poll_alias_groups.
	cursors, err := st.ListCursors(ctx)
	if err != nil {
		t.Fatal(err)
	}
	foundCursor := false
	for _, cur := range cursors {
		if cur.Key == cursorKeyAliasGroups && cur.CursorID == "msg_alias_1" {
			foundCursor = true
		}
	}
	if !foundCursor {
		t.Fatalf("expected sync_cursors entry for %s with msg_alias_1, got %#v", cursorKeyAliasGroups, cursors)
	}
}

func TestPollAliasGroupsYieldsDuringActiveMenuWindow(t *testing.T) {
	ctx := context.Background()
	curNow := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)

	dwsCalls := 0
	ch := NewChannel(config.DingTalkChannelConfig{
		Enabled:      true,
		MenuCooldown: "25s",
		AliasGroups: map[string][]string{
			"cid_grp_1": {"ops-bot"},
		},
	})
	ch.nowFn = func() time.Time { return curNow }
	ch.execFn = func(_ context.Context, _ string, _ []string) (string, string, error) {
		dwsCalls++
		return `{"messages":[{"messageId":"m1","senderNick":"Bob","createTime":"2026-12-07T09:59:30Z","content":"@ops-bot status?"}]}`, "", nil
	}

	// 1. Accepting an interactive menu callback activates the cooldown window.
	menuCallback := `{"type":"user_card_action_triggered","event_id":"ev_mc_1","timestamp":"2026-12-07T09:59:55Z","payload":{"body":{"actionData":{"context":{"menu_intent_id":"mnu_abc123456789"}},"bizInfoDTO":{"bizId":"biz_menu_1"},"conversationContextDTO":{"cid":"cid_dm_1"},"operatorDTO":{"openDingTalkId":"DdOwner1"}}}}`
	if _, ok := ch.AcceptInboundEvent(ctx, menuCallback); !ok {
		t.Fatal("expected menu card callback to be accepted")
	}

	resYield := ch.PollAliasGroupsOnce(ctx, nil)
	if !resYield.YieldedMenuActive || dwsCalls != 0 {
		t.Fatalf("expected alias poll to yield with 0 dws calls during menu active window, got res=%#v calls=%d", resYield, dwsCalls)
	}

	// 2. Advancing clock 20s (<25s) still yields.
	curNow = curNow.Add(20 * time.Second)
	resStillYield := ch.PollAliasGroupsOnce(ctx, nil)
	if !resStillYield.YieldedMenuActive || dwsCalls != 0 {
		t.Fatalf("expected alias poll to still yield at +20s, got res=%#v calls=%d", resStillYield, dwsCalls)
	}

	// 3. Advancing clock past 25s resumes polling.
	curNow = curNow.Add(10 * time.Second)
	var emitted []sdk.Event
	resActive := ch.PollAliasGroupsOnce(ctx, func(_ context.Context, ev sdk.Event) {
		emitted = append(emitted, ev)
	})
	if resActive.YieldedMenuActive || dwsCalls != 1 || len(emitted) != 1 {
		t.Fatalf("expected alias poll to resume after cooldown, got res=%#v calls=%d emitted=%d", resActive, dwsCalls, len(emitted))
	}

	// 4. External command-menu.json last_nav.at also triggers menu cooldown yield.
	stateDir := t.TempDir()
	chFile := NewChannel(config.DingTalkChannelConfig{
		Enabled:      true,
		MenuCooldown: "25s",
		AliasGroups:  map[string][]string{"cid_grp_2": {"ops-bot"}},
	})
	chFile.nowFn = func() time.Time { return curNow }
	chFile.SetPollStatePath(filepath.Join(stateDir, pollStateFileName))
	menuJSON := fmt.Sprintf(`{"card":{"last_nav":{"source":"callback","at":%d}}}`, curNow.Add(-5*time.Second).Unix())
	if err := os.WriteFile(filepath.Join(stateDir, menuStateFileName), []byte(menuJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	fileCalls := 0
	chFile.execFn = func(_ context.Context, _ string, _ []string) (string, string, error) {
		fileCalls++
		return `{"messages":[]}`, "", nil
	}
	resFileYield := chFile.PollAliasGroupsOnce(ctx, nil)
	if !resFileYield.YieldedMenuActive || fileCalls != 0 {
		t.Fatalf("expected command-menu.json recent nav to yield alias poll, got res=%#v calls=%d", resFileYield, fileCalls)
	}
}

func TestDroppedMessagesCacheBoundsAndPersistence(t *testing.T) {
	ctx := context.Background()
	curNow := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)

	cache := newDroppedMessageCache(24*time.Hour, 2000)
	for i := 0; i < 2050; i++ {
		cache.Record(fmt.Sprintf("msg_%04d", i), curNow.Add(time.Duration(i)*time.Second))
	}
	checkNow := curNow.Add(2050 * time.Second)
	if gotLen := cache.Len(checkNow); gotLen != 2000 {
		t.Fatalf("expected dropped_messages capped at 2000 entries, got %d", gotLen)
	}
	if cache.Has("msg_0000", checkNow) || cache.Has("msg_0049", checkNow) {
		t.Fatal("expected oldest 50 entries evicted from dropped_messages")
	}
	if !cache.Has("msg_0050", checkNow) || !cache.Has("msg_2049", checkNow) {
		t.Fatal("expected newest 2000 entries retained in dropped_messages")
	}

	// Verify 24h TTL expiration.
	expiredAt := curNow.Add(24*time.Hour + 2050*time.Second)
	if cache.Has("msg_2049", expiredAt) {
		t.Fatal("expected entry older than 24h TTL to expire")
	}

	// Verify RecordDroppedMessage persists across Channel restarts and blocks re-evaluation in PollAliasGroupsOnce.
	statePath := filepath.Join(t.TempDir(), pollStateFileName)
	ch1 := NewChannel(config.DingTalkChannelConfig{
		Enabled:     true,
		AliasGroups: map[string][]string{"cid_1": {"ops-bot"}},
	})
	ch1.nowFn = func() time.Time { return curNow }
	ch1.SetPollStatePath(statePath)
	ch1.RecordDroppedMessage("msg_dropped_adm")

	ch2 := NewChannel(config.DingTalkChannelConfig{
		Enabled:     true,
		AliasGroups: map[string][]string{"cid_1": {"ops-bot"}},
	})
	ch2.nowFn = func() time.Time { return curNow.Add(1 * time.Hour) }
	ch2.SetPollStatePath(statePath)
	ch2.execFn = func(_ context.Context, _ string, _ []string) (string, string, error) {
		return `{
			"messages": [
				{"messageId":"msg_dropped_adm","senderNick":"Bob","createTime":"2026-12-07T10:55:00Z","content":"@ops-bot ok"},
				{"messageId":"msg_fresh_1","senderNick":"Bob","createTime":"2026-12-07T10:56:00Z","content":"@ops-bot please check latency"}
			]
		}`, "", nil
	}
	var emitted []sdk.Event
	res := ch2.PollAliasGroupsOnce(ctx, func(_ context.Context, ev sdk.Event) {
		emitted = append(emitted, ev)
	})
	if res.Emitted != 1 || res.SkippedDedup != 1 || len(emitted) != 1 || emitted[0].ID != "msg_fresh_1" {
		t.Fatalf("expected persisted dropped message skipped and only fresh message emitted, got res=%#v emitted=%#v", res, emitted)
	}
}

func TestPollOwnerDMCursorOnlyAdvancesWhenCompleteAndNotHasMore(t *testing.T) {
	ctx := context.Background()
	curNow := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)

	tmpDir := t.TempDir()
	respFile := filepath.Join(tmpDir, "dm_resp.json")
	modeFile := filepath.Join(tmpDir, "dm_mode.txt")
	mockDWS := filepath.Join(tmpDir, "dws")

	script := fmt.Sprintf(`#!/bin/sh
set -eu
mode=$(cat %q 2>/dev/null || echo ok)
if [ "$1" = "auth" ] && [ "$2" = "status" ]; then
  echo '{"success":true,"authenticated":true,"userId":"staff_owner_7","openDingTalkId":"DdOwner7"}'
  exit 0
fi
if [ "$1" = "chat" ] && [ "$2" = "+conversation-info" ]; then
  echo '{"success":true,"conversationInfo":{"openConversationId":"cid_owner_self_dm"}}'
  exit 0
fi
if [ "$1" = "chat" ] && [ "$2" = "message" ] && [ "$3" = "list" ]; then
  if [ "$mode" = "error" ]; then
    echo '{"error":"upstream timeout token=sk-supersecret123"}' >&2
    exit 1
  fi
  cat %q
  exit 0
fi
echo '{"success":true}'
`, modeFile, respFile)
	if err := os.WriteFile(mockDWS, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	dataDir := filepath.Join(tmpDir, "data")
	st, err := store.Open(ctx, dataDir, "XT", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	statePath := filepath.Join(dataDir, pollStateFileName)

	ch := NewChannel(config.DingTalkChannelConfig{
		Enabled: true,
		CLIBin:  mockDWS,
	})
	ch.nowFn = func() time.Time { return curNow }
	ch.SetReplyPrefix("[XTwin]")
	ch.SetAuditStore(st)
	ch.SetPollStatePath(statePath)
	ch.recordSentMessageID("msg_gw_sent_echo")

	// 1. Startup auth status aligns Owner userId + openDingTalkId.
	uid, oid := ch.AlignOwnerIDs(ctx)
	if uid != "staff_owner_7" || oid != "DdOwner7" {
		t.Fatalf("expected aligned owner IDs (staff_owner_7, DdOwner7), got (%q, %q)", uid, oid)
	}

	// 2. Exit branch: error during chat message list -> persists error summary, cursor/watermark do NOT advance.
	if err := os.WriteFile(modeFile, []byte("error"), 0o600); err != nil {
		t.Fatal(err)
	}
	resErr := ch.PollOwnerDMOnce(ctx, nil)
	if !resErr.Error || resErr.WatermarkAdvanced || resErr.OwnerDMCID != "cid_owner_self_dm" {
		t.Fatalf("expected error exit branch with resolved cid and non-advanced watermark, got %#v", resErr)
	}
	if strings.Contains(resErr.Summary.ErrorDetail, "sk-supersecret123") {
		t.Fatalf("expected secret redacted in ErrorDetail, got %q", resErr.Summary.ErrorDetail)
	}
	initialScanFrom := resErr.ScanFrom
	persistedAfterErr := readPollStateForTest(t, statePath)
	if persistedAfterErr.LastOwnerDMScan.ReadError != 1 || persistedAfterErr.ScanFrom != initialScanFrom {
		t.Fatalf("expected persisted error summary and unchanged scan_from=%q, got %#v", initialScanFrom, persistedAfterErr)
	}

	// 3. Exit branch: complete=true, hasMore=true -> emits messages, filters echoes, persists seen IDs, does NOT advance watermark!
	curNow = curNow.Add(10 * time.Second)
	if err := os.WriteFile(modeFile, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	hasMorePayload := map[string]any{
		"complete": true,
		"hasMore":  true,
		"messages": []map[string]any{
			{
				"messageId":            "msg_echo_prefix",
				"is_self":              true,
				"senderOpenDingtalkId": "DdOwner7",
				"createTime":           curNow.Add(-5 * time.Second).Format(time.RFC3339),
				"text":                 "[XTwin] status ok",
			},
			{
				"messageId":            "msg_echo_receipt_1",
				"is_self":              true,
				"senderOpenDingtalkId": "DdOwner7",
				"createTime":           curNow.Add(-4 * time.Second).Format(time.RFC3339),
				"text":                 "已收到 /menu 指令",
			},
			{
				"messageId":            "msg_echo_receipt_2",
				"is_self":              true,
				"senderOpenDingtalkId": "DdOwner7",
				"createTime":           curNow.Add(-3 * time.Second).Format(time.RFC3339),
				"text":                 "/deploy 未确认完成，请核对：timeout",
			},
			{
				"messageId":            "msg_gw_sent_echo",
				"is_self":              true,
				"senderOpenDingtalkId": "DdOwner7",
				"createTime":           curNow.Add(-2 * time.Second).Format(time.RFC3339),
				"text":                 "outbound reply",
			},
			{
				"messageId":            "msg_owner_quote_1",
				"is_self":              true,
				"senderOpenDingtalkId": "DdOwner7",
				"createTime":           curNow.Add(-1 * time.Second).Format(time.RFC3339),
				"text":                 "批准发送给客户",
				"replyToMessageId":     "msg_card_9",
				"quoteContent":         "📌 【待拍板/决策提醒】dec_102",
			},
		},
	}
	writeJSONFileForTest(t, respFile, hasMorePayload)

	var dmEvents []sdk.Event
	resHasMore := ch.PollOwnerDMOnce(ctx, func(_ context.Context, ev sdk.Event) {
		dmEvents = append(dmEvents, ev)
	})
	if resHasMore.Complete || resHasMore.WatermarkAdvanced || !resHasMore.Error {
		t.Fatalf("expected hasMore=true to block watermark advancement, got %#v", resHasMore)
	}
	if len(dmEvents) != 1 || dmEvents[0].ID != "msg_owner_quote_1" || dmEvents[0].Metadata[sdk.MetaKeyReplyTo] != "msg_card_9" {
		t.Fatalf("expected only owner quote reply emitted and echoes filtered, got %#v", dmEvents)
	}
	if resHasMore.Summary.BlockedByEcho != 4 {
		t.Fatalf("expected 4 echoes blocked, got %#v", resHasMore.Summary)
	}
	if resHasMore.ScanFrom != initialScanFrom {
		t.Fatalf("expected scan_from unchanged (%q) when hasMore=true, got %q", initialScanFrom, resHasMore.ScanFrom)
	}
	if hasCursor(ctx, t, st, cursorKeyOwnerDM) {
		t.Fatal("expected sync_cursors NOT to advance when hasMore=true")
	}

	// 4. Exit branch: complete=false, hasMore=false -> watermark STILL must not advance!
	curNow = curNow.Add(10 * time.Second)
	writeJSONFileForTest(t, respFile, map[string]any{
		"complete": false,
		"hasMore":  false,
		"messages": []map[string]any{},
	})
	resIncomplete := ch.PollOwnerDMOnce(ctx, nil)
	if resIncomplete.Complete || resIncomplete.WatermarkAdvanced || resIncomplete.ScanFrom != initialScanFrom {
		t.Fatalf("expected complete=false not to advance watermark, got %#v", resIncomplete)
	}
	if hasCursor(ctx, t, st, cursorKeyOwnerDM) {
		t.Fatal("expected sync_cursors NOT to advance when complete=false")
	}

	// 5. Exit branch: complete=true, hasMore=false -> emits /menu self-DM AND advances watermark + sync_cursors!
	curNow = curNow.Add(10 * time.Second)
	writeJSONFileForTest(t, respFile, map[string]any{
		"complete": true,
		"hasMore":  false,
		"messages": []map[string]any{
			{
				"messageId":            "msg_owner_quote_1",
				"is_self":              true,
				"senderOpenDingtalkId": "DdOwner7",
				"createTime":           curNow.Add(-21 * time.Second).Format(time.RFC3339),
				"text":                 "批准发送给客户",
			},
			{
				"messageId":            "msg_owner_dm_menu",
				"is_self":              true,
				"senderOpenDingtalkId": "DdOwner7",
				"createTime":           curNow.Add(-2 * time.Second).Format(time.RFC3339),
				"text":                 "/menu",
			},
		},
	})
	var dmEvents2 []sdk.Event
	resComplete := ch.PollOwnerDMOnce(ctx, func(_ context.Context, ev sdk.Event) {
		dmEvents2 = append(dmEvents2, ev)
	})
	if !resComplete.Complete || !resComplete.WatermarkAdvanced || resComplete.Error {
		t.Fatalf("expected complete && !hasMore to advance watermark cleanly, got %#v", resComplete)
	}
	if len(dmEvents2) != 1 || dmEvents2[0].ID != "msg_owner_dm_menu" || dmEvents2[0].Text != "/menu" {
		t.Fatalf("expected only unseen /menu self-DM emitted, got %#v", dmEvents2)
	}
	if resComplete.ScanFrom <= initialScanFrom {
		t.Fatalf("expected scan_from to advance past %q, got %q", initialScanFrom, resComplete.ScanFrom)
	}
	persistedFinal := readPollStateForTest(t, statePath)
	if !persistedFinal.LastOwnerDMScan.CompleteRead || persistedFinal.ScanFrom != resComplete.ScanFrom {
		t.Fatalf("expected persisted complete scan_from=%q, got %#v", resComplete.ScanFrom, persistedFinal)
	}
	if !hasCursor(ctx, t, st, cursorKeyOwnerDM) {
		t.Fatal("expected sync_cursors to advance when complete && !hasMore")
	}
}

func TestOwnerDMBackoffAndStartupAuthUnavailable(t *testing.T) {
	ctx := context.Background()

	// 1. 1s-3s adaptive backoff behavior.
	b := NewOwnerDMBackoff(1*time.Second, 3*time.Second)
	if d := b.NextDelay(false, false); d != 1*time.Second {
		t.Fatalf("expected initial delay 1s, got %v", d)
	}
	if d := b.NextDelay(false, false); d != 2*time.Second {
		t.Fatalf("expected 1st idle backoff 2s, got %v", d)
	}
	if d := b.NextDelay(false, false); d != 3*time.Second {
		t.Fatalf("expected 2nd idle backoff capped at 3s, got %v", d)
	}
	if d := b.NextDelay(true, false); d != 1*time.Second {
		t.Fatalf("expected active poll to reset backoff to 1s, got %v", d)
	}
	if d := b.NextDelay(false, true); d != 2*time.Second {
		t.Fatalf("expected error after 1s to back off to 2s, got %v", d)
	}
	if d := b.NextDelay(false, false); d != 1*time.Second {
		t.Fatalf("expected recovery after error to reset to 1s, got %v", d)
	}

	// 2. Startup AlignOwnerIDs never fails when dws binary is missing or returns an error.
	chMissing := NewChannel(config.DingTalkChannelConfig{
		Enabled: true,
		CLIBin:  filepath.Join(t.TempDir(), "nonexistent-dws"),
	})
	uid, oid := chMissing.AlignOwnerIDs(ctx)
	if uid != "" || oid != "" {
		t.Fatalf("expected empty IDs when dws unavailable, got (%q, %q)", uid, oid)
	}

	// 3. Missing owner target exit branch in PollOwnerDMOnce still persists scan state.
	statePath := filepath.Join(t.TempDir(), pollStateFileName)
	chMissing.SetPollStatePath(statePath)
	resNoTarget := chMissing.PollOwnerDMOnce(ctx, nil)
	if !resNoTarget.SkippedNoTarget || resNoTarget.WatermarkAdvanced {
		t.Fatalf("expected SkippedNoTarget=true and WatermarkAdvanced=false, got %#v", resNoTarget)
	}
	if _, statErr := os.Stat(statePath); statErr != nil {
		t.Fatalf("expected poll state persisted even on no-target exit branch: %v", statErr)
	}

	// 4. SetOwnerDMConversationID ignores dm: thread labels so auto-resolution still kicks in.
	chResolve := NewChannel(config.DingTalkChannelConfig{CLIBin: "dws"})
	chResolve.SetOwnerIDs([]string{"DdOwner01"})
	chResolve.SetOwnerDMConversationID("dm:DdOwner01")
	chResolve.SetOwnerDMConversationID("${DINGTALK_OWNER_DM_CONVERSATION_ID}")
	var seenCmds [][]string
	chResolve.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		seenCmds = append(seenCmds, append([]string(nil), args...))
		if len(args) >= 2 && args[0] == "chat" && args[1] == "+conversation-info" {
			return `{"success":true,"conversationInfo":{"openConversationId":"cidResolvedDM"}}`, "", nil
		}
		if len(args) >= 3 && args[0] == "chat" && args[1] == "message" && args[2] == "list" {
			return `{"complete":true,"hasMore":false,"messages":[]}`, "", nil
		}
		return `{}`, "", nil
	}
	resResolved := chResolve.PollOwnerDMOnce(ctx, nil)
	if resResolved.Error || resResolved.OwnerDMCID != "cidResolvedDM" {
		t.Fatalf("expected dm: prefix ignored and resolved to cidResolvedDM, got %#v (cmds=%v)", resResolved, seenCmds)
	}
}

func writeJSONFileForTest(t *testing.T, path string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readPollStateForTest(t *testing.T, path string) pollPersistentState {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var st pollPersistentState
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

func hasCursor(ctx context.Context, t *testing.T, st *store.Store, key string) bool {
	t.Helper()
	cursors, err := st.ListCursors(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cursors {
		if c.Key == key {
			return true
		}
	}
	return false
}
