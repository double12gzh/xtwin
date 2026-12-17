package telegram

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestTelegramChannelHealthSendApprovalAndCallback(t *testing.T) {
	t.Setenv("TEST_TG_TOKEN", "123456:mock-token")

	var (
		mu      sync.Mutex
		methods []string
		bodies  []map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		method := parts[len(parts)-1]
		var body map[string]any
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		mu.Lock()
		methods = append(methods, method)
		bodies = append(bodies, body)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch method {
		case "getMe":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":     true,
				"result": map[string]any{"id": 999, "is_bot": true, "first_name": "XTwin", "username": "xtwin_bot"},
			})
		case "sendMessage":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":     true,
				"result": map[string]any{"message_id": 42, "chat": map[string]any{"id": 1001, "type": "private"}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": true})
		}
	}))
	defer srv.Close()

	ch := NewChannel(config.TelegramChannelConfig{
		Enabled:       true,
		TokenEnv:      "TEST_TG_TOKEN",
		APIBase:       srv.URL,
		DefaultChatID: "1001",
	})

	rep := ch.Health(context.Background())
	if rep.State != sdk.HealthHealthy || !strings.Contains(rep.Detail, "@xtwin_bot") {
		t.Fatalf("expected healthy telegram bot, got %#v", rep)
	}

	if err := ch.Send(context.Background(), "1001", "hello twin", map[string]string{"reply_to": "7"}); err != nil {
		t.Fatalf("Send failed: %v", err)
	}

	msgID, err := ch.SendApprovalCard(context.Background(), "1001", sdk.ApprovalCard{
		ApprovalID: "APR-001",
		Subject:    "Deploy service",
		AgentName:  "ops",
	})
	if err != nil || msgID != "42" {
		t.Fatalf("SendApprovalCard failed: msgID=%q err=%v", msgID, err)
	}

	if err := ch.UpdateCallbackCard(context.Background(), "1001:42", sdk.ActionOutcome{
		ApprovalID: "APR-001",
		Status:     "approved",
		Title:      "Approved | APR-001",
		Body:       "Dispatched",
	}, "777"); err != nil {
		t.Fatalf("UpdateCallbackCard failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(methods, ",")
	if !strings.Contains(joined, "getMe") || !strings.Contains(joined, "sendMessage") || !strings.Contains(joined, "editMessageText") {
		t.Fatalf("unexpected telegram API calls: %s", joined)
	}
}

func TestTelegramParseUpdateGroupMentionSlashAndCallback(t *testing.T) {
	// Group @mention should pass and strip @xtwin_bot.
	ev, _, ok := ParseUpdate(tgUpdate{
		UpdateID: 1,
		Message: &tgMessage{
			MessageID: 10,
			From:      &tgUser{ID: 55, Username: "alice"},
			Chat:      tgChat{ID: -100, Type: "supergroup"},
			Text:      "@xtwin_bot summarize PR #12",
		},
	}, "xtwin_bot", nil)
	if !ok || ev.Text != "summarize PR #12" || ev.ActorID != "55" || ev.ThreadID != "-100" {
		t.Fatalf("unexpected group mention parse: ok=%v ev=%#v", ok, ev)
	}
	if ev.Metadata["chat_type"] != "group" || ev.Metadata["bot_addressed"] != "true" {
		t.Fatalf("expected normalized chat_type=group and bot_addressed=true, got %#v", ev.Metadata)
	}

	// Private DM chat_type must normalize to "direct".
	evDM, _, ok := ParseUpdate(tgUpdate{
		UpdateID: 10,
		Message: &tgMessage{
			MessageID: 99,
			From:      &tgUser{ID: 55, Username: "alice"},
			Chat:      tgChat{ID: 1001, Type: "private"},
			Text:      "ping",
		},
	}, "xtwin_bot", nil)
	if !ok || evDM.Metadata["chat_type"] != "direct" {
		t.Fatalf("expected private DM chat_type=direct, got ok=%v meta=%#v", ok, evDM.Metadata)
	}

	// Unmentioned owner group reply is emitted with bot_addressed=false via ParseUpdateWithOwners.
	evOwnerGrp, _, ok := ParseUpdateWithOwners(tgUpdate{
		UpdateID: 11,
		Message: &tgMessage{
			MessageID:      105,
			From:           &tgUser{ID: 777, Username: "lead"},
			Chat:           tgChat{ID: -100, Type: "supergroup"},
			ReplyToMessage: &tgMessage{MessageID: 10},
			Text:           "already rolled back example-service",
		},
	}, "xtwin_bot", nil, map[string]struct{}{"777": {}})
	if !ok || evOwnerGrp.Metadata["chat_type"] != "group" || evOwnerGrp.Metadata["bot_addressed"] != "false" || evOwnerGrp.Metadata[sdk.MetaKeyReplyTo] != "10" {
		t.Fatalf("expected owner group reply emitted with bot_addressed=false and reply_to=10, got ok=%v meta=%#v", ok, evOwnerGrp.Metadata)
	}

	// Photo message selects largest PhotoSize and preserves Caption (or sets "[image attachment]" when caption only mentions @bot!).
	evPhotoCaption, _, ok := ParseUpdate(tgUpdate{
		UpdateID: 12,
		Message: &tgMessage{
			MessageID: 106,
			From:      &tgUser{ID: 55, Username: "alice"},
			Chat:      tgChat{ID: -100, Type: "supergroup"},
			Caption:   "@xtwin_bot stack trace attached",
			Photo: []tgPhotoSize{
				{FileID: "small_id", Width: 90, Height: 90, FileSize: 1200},
				{FileID: "large_id", Width: 1280, Height: 720, FileSize: 84000},
			},
		},
	}, "xtwin_bot", nil)
	if !ok || evPhotoCaption.Text != "stack trace attached" || len(evPhotoCaption.Attachments) != 1 || evPhotoCaption.Attachments[0].FileID != "large_id" {
		t.Fatalf("expected largest Telegram PhotoSize + caption, got ok=%v text=%q atts=%#v", ok, evPhotoCaption.Text, evPhotoCaption.Attachments)
	}

	evPhotoOnlyMention, _, ok := ParseUpdate(tgUpdate{
		UpdateID: 13,
		Message: &tgMessage{
			MessageID: 107,
			From:      &tgUser{ID: 55, Username: "alice"},
			Chat:      tgChat{ID: -100, Type: "supergroup"},
			Caption:   "@xtwin_bot",
			Photo: []tgPhotoSize{
				{FileID: "only_img_id", Width: 800, Height: 600, FileSize: 32000},
			},
		},
	}, "xtwin_bot", nil)
	if !ok || evPhotoOnlyMention.Text != "[image attachment]" || len(evPhotoOnlyMention.Attachments) != 1 {
		t.Fatalf("expected @bot-only photo message to set '[image attachment]', got ok=%v text=%q atts=%#v", ok, evPhotoOnlyMention.Text, evPhotoOnlyMention.Attachments)
	}

	// Group slash command directed at our bot should normalize `/status@xtwin_bot` -> `/status`.
	evCmd, _, ok := ParseUpdate(tgUpdate{
		UpdateID: 2,
		Message: &tgMessage{
			MessageID: 11,
			From:      &tgUser{ID: 55, Username: "alice"},
			Chat:      tgChat{ID: -100, Type: "supergroup"},
			Text:      "/status@xtwin_bot",
		},
	}, "xtwin_bot", nil)
	if !ok || evCmd.Text != "/status" {
		t.Fatalf("unexpected slash normalize: ok=%v ev=%#v", ok, evCmd)
	}

	// Unmentioned group chatter must be ignored.
	if _, _, ok := ParseUpdate(tgUpdate{
		UpdateID: 3,
		Message: &tgMessage{
			MessageID: 12,
			From:      &tgUser{ID: 55},
			Chat:      tgChat{ID: -100, Type: "supergroup"},
			Text:      "casual team chatter",
		},
	}, "xtwin_bot", nil); ok {
		t.Fatalf("expected unmentioned group message to be ignored")
	}

	// Inline button callback query must map to canonical action event.
	evAct, cqID, ok := ParseUpdate(tgUpdate{
		UpdateID: 4,
		CallbackQuery: &tgCallbackQuery{
			ID:      "cq-1",
			From:    tgUser{ID: 55, Username: "alice"},
			Message: &tgMessage{MessageID: 42, Chat: tgChat{ID: 1001, Type: "private"}},
			Data:    "xtwin:approve:APR-007",
		},
	}, "xtwin_bot", nil)
	if !ok || cqID != "cq-1" || evAct.Kind != "action" || evAct.Metadata["approval_id"] != "APR-007" || evAct.Metadata["callback_token"] != "1001:42" {
		t.Fatalf("unexpected callback parse: ok=%v cqID=%q ev=%#v", ok, cqID, evAct)
	}
}

func TestTelegramListenOffsetCommitAfterOnEventAndCancelMidBatch(t *testing.T) {
	t.Setenv("TEST_TG_TOKEN", "123456:mock-token")

	listenCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		mu          sync.Mutex
		pollOffsets []int64
		seenTexts   []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		method := parts[len(parts)-1]
		w.Header().Set("Content-Type", "application/json")

		switch method {
		case "getMe":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":     true,
				"result": map[string]any{"id": 999, "is_bot": true, "first_name": "XTwin", "username": "xtwin_bot"},
			})
		case "getUpdates":
			var body struct {
				Offset int64 `json:"offset"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			pollNum := len(pollOffsets)
			pollOffsets = append(pollOffsets, body.Offset)
			seenCountAtPoll := len(seenTexts)
			mu.Unlock()

			switch pollNum {
			case 0:
				// First batch: updates 100 and 101 both complete synchronously before poll #1.
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok": true,
					"result": []map[string]any{
						{"update_id": 100, "message": map[string]any{"message_id": 1, "from": map[string]any{"id": 10, "first_name": "u"}, "chat": map[string]any{"id": 1001, "type": "private"}, "text": "msg-100"}},
						{"update_id": 101, "message": map[string]any{"message_id": 2, "from": map[string]any{"id": 10, "first_name": "u"}, "chat": map[string]any{"id": 1001, "type": "private"}, "text": "msg-101"}},
					},
				})
			case 1:
				if seenCountAtPoll != 2 {
					t.Errorf("expected both batch-0 onEvent calls to complete BEFORE poll #1, saw %d", seenCountAtPoll)
				}
				// Second batch: cancel listenCtx during msg-200 so msg-201 must NOT run or advance offset!
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok": true,
					"result": []map[string]any{
						{"update_id": 200, "message": map[string]any{"message_id": 3, "from": map[string]any{"id": 10, "first_name": "u"}, "chat": map[string]any{"id": 1001, "type": "private"}, "text": "msg-200"}},
						{"update_id": 201, "message": map[string]any{"message_id": 4, "from": map[string]any{"id": 10, "first_name": "u"}, "chat": map[string]any{"id": 1001, "type": "private"}, "text": "msg-201"}},
					},
				})
			default:
				cancel()
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": []any{}})
			}
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": true})
		}
	}))
	defer srv.Close()

	ch := NewChannel(config.TelegramChannelConfig{
		Enabled:        true,
		TokenEnv:       "TEST_TG_TOKEN",
		APIBase:        srv.URL,
		PollTimeoutSec: 1,
	})

	_ = ch.Listen(listenCtx, func(_ context.Context, ev sdk.Event) {
		mu.Lock()
		seenTexts = append(seenTexts, ev.Text)
		mu.Unlock()
		if ev.Text == "msg-200" {
			cancel()
		}
	})

	mu.Lock()
	defer mu.Unlock()
	if len(pollOffsets) < 2 || pollOffsets[0] != 0 || pollOffsets[1] != 102 {
		t.Fatalf("expected pollOffsets [0, 102], got %v", pollOffsets)
	}
	if len(seenTexts) != 3 || seenTexts[0] != "msg-100" || seenTexts[1] != "msg-101" || seenTexts[2] != "msg-200" {
		t.Fatalf("expected msg-201 NOT to run after ctx cancel during msg-200, got seenTexts=%v", seenTexts)
	}
}

func TestTelegramDownloadAttachmentAndSizeCap(t *testing.T) {
	t.Setenv("TEST_TG_TOKEN", "123456:mock-token")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getFile"):
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			w.Header().Set("Content-Type", "application/json")
			if body["file_id"] == "oversized_id" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok":     true,
					"result": map[string]any{"file_id": "oversized_id", "file_path": "photos/huge.png", "file_size": 99999},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":     true,
				"result": map[string]any{"file_id": "ok_id", "file_path": "photos/shot.png", "file_size": 22},
			})
		case strings.HasSuffix(r.URL.Path, "/file/bot123456:mock-token/photos/shot.png"):
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("\x89PNG\r\n\x1a\ntelegram-shot"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ch := NewChannel(config.TelegramChannelConfig{
		Enabled:  true,
		TokenEnv: "TEST_TG_TOKEN",
		APIBase:  srv.URL,
	})
	data, mime, err := ch.DownloadAttachment(context.Background(), sdk.Event{}, sdk.AttachmentRef{Kind: "image", FileID: "ok_id"}, 1024)
	if err != nil || mime != "image/png" || !strings.Contains(string(data), "telegram-shot") {
		t.Fatalf("expected Telegram DownloadAttachment success, got len=%d mime=%q err=%v", len(data), mime, err)
	}
	if _, _, err := ch.DownloadAttachment(context.Background(), sdk.Event{}, sdk.AttachmentRef{Kind: "image", FileID: "oversized_id"}, 1024); err == nil {
		t.Fatal("expected oversized Telegram file_size rejected before streaming")
	}

	// Stripped @bot mention in group caption is preserved in MetaKeyMentionedNames for Layer 3 routing.
	updAlias, _, okAlias := ParseUpdate(tgUpdate{
		UpdateID: 501,
		Message: &tgMessage{
			MessageID: 88,
			From:      &tgUser{ID: 77, FirstName: "Alice"},
			Chat:      tgChat{ID: -10055, Type: "supergroup", Title: "Ops Group"},
			Caption:   "@sre_bot check screenshot",
			Photo:     []tgPhotoSize{{FileID: "ph_1", Width: 800, Height: 600, FileSize: 500}},
		},
	}, "sre_bot", nil)
	if !okAlias || !strings.Contains(updAlias.Metadata[sdk.MetaKeyMentionedNames], "@sre_bot") {
		t.Fatalf("expected Telegram @sre_bot preserved in MetaKeyMentionedNames, got ok=%v meta=%#v", okAlias, updAlias.Metadata)
	}

	// Populate MetaKeyRootMessageID from reply_to_message chain.
	updReplyChain, _, okReply := ParseUpdate(tgUpdate{
		UpdateID: 502,
		Message: &tgMessage{
			MessageID: 95,
			From:      &tgUser{ID: 77, FirstName: "Alice"},
			Chat:      tgChat{ID: -10055, Type: "supergroup"},
			ReplyToMessage: &tgMessage{
				MessageID:      90,
				ReplyToMessage: &tgMessage{MessageID: 80},
				Text:           "intermediate reply",
			},
			Text: "@sre_bot any update?",
		},
	}, "sre_bot", nil)
	if !okReply || updReplyChain.Metadata[sdk.MetaKeyReplyTo] != "90" || updReplyChain.Metadata[sdk.MetaKeyRootMessageID] != "80" {
		t.Fatalf("expected reply_to=90 and root_message_id=80, got ok=%v meta=%#v", okReply, updReplyChain.Metadata)
	}
}

func TestTelegramMultiOptionCardConfirmLinkAndCompactCallbackData(t *testing.T) {
	t.Setenv("TEST_TG_TOKEN_OPT", "123456:mock-token")

	var sentPayload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&sentPayload)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":     true,
			"result": map[string]any{"message_id": 77, "chat": map[string]any{"id": 1001, "type": "private"}},
		})
	}))
	defer srv.Close()

	ch := NewChannel(config.TelegramChannelConfig{
		Enabled:       true,
		TokenEnv:      "TEST_TG_TOKEN_OPT",
		APIBase:       srv.URL,
		DefaultChatID: "1001",
	})

	longOption := "Approve progressive canary rollout with automatic error-budget rollback guard"
	if _, err := ch.SendApprovalCard(context.Background(), "1001", sdk.ApprovalCard{
		ApprovalID: "T-APR-009",
		Kind:       sdk.ApprovalKindTaskDispatch,
		Subject:    "Canary release",
		Question:   "Select release policy",
		Options:    []string{longOption, "Hold until Monday"},
		Metadata: map[string]string{
			"confirm_url": "https://console.internal.test/act/tok_tg_9",
		},
	}); err != nil {
		t.Fatalf("SendApprovalCard with options failed: %v", err)
	}

	text, _ := sentPayload["text"].(string)
	if !strings.Contains(text, "[Open Confirm / Edit Page](https://console.internal.test/act/tok_tg_9)") ||
		!strings.Contains(text, "Select release policy") {
		t.Fatalf("expected confirm_url link and Question in Telegram message text, got:\n%s", text)
	}

	rawMarkup, _ := json.Marshal(sentPayload["reply_markup"])
	var parsedMarkup tgInlineMarkup
	if err := json.Unmarshal(rawMarkup, &parsedMarkup); err != nil {
		t.Fatalf("failed unmarshaling reply_markup: %v", err)
	}
	var sawOpt0, sawOpt1, sawReject bool
	for _, row := range parsedMarkup.InlineKeyboard {
		for _, btn := range row {
			if len(btn.CallbackData) >= 64 {
				t.Fatalf("Telegram callback_data exceeds 64-byte limit (%d bytes): %q", len(btn.CallbackData), btn.CallbackData)
			}
			switch btn.CallbackData {
			case "opt:0:T-APR-009":
				sawOpt0 = true
			case "opt:1:T-APR-009":
				sawOpt1 = true
			case "xtwin:reject:T-APR-009":
				sawReject = true
			}
		}
	}
	if !sawOpt0 || !sawOpt1 || !sawReject {
		t.Fatalf("expected compact opt:0, opt:1, and reject inline buttons, got %+v", parsedMarkup)
	}

	ev, cqID, ok := ParseUpdate(tgUpdate{
		UpdateID: 700,
		CallbackQuery: &tgCallbackQuery{
			ID:      "cq-opt-1",
			From:    tgUser{ID: 55, Username: "alice"},
			Message: &tgMessage{MessageID: 77, Chat: tgChat{ID: 1001, Type: "private"}},
			Data:    "opt:1:T-APR-009",
		},
	}, "xtwin_bot", nil)
	if !ok || cqID != "cq-opt-1" || ev.Kind != "action" || ev.Metadata["action"] != "approve" ||
		ev.Metadata["approval_id"] != "T-APR-009" || ev.Metadata["selected_option_index"] != "1" {
		t.Fatalf("unexpected parsed Telegram option callback: ok=%v cqID=%q ev=%#v", ok, cqID, ev)
	}
}

func TestTelegramInteractiveMenuCardCallbackAndEditInPlace(t *testing.T) {
	t.Setenv("TEST_TG_TOKEN_MENU", "123456:mock-token")

	var (
		mu       sync.Mutex
		methods  []string
		payloads []map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		method := parts[len(parts)-1]
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		methods = append(methods, method)
		payloads = append(payloads, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":     true,
			"result": map[string]any{"message_id": 88, "chat": map[string]any{"id": 1001, "type": "private"}},
		})
	}))
	defer srv.Close()

	ch := NewChannel(config.TelegramChannelConfig{
		Enabled:       true,
		TokenEnv:      "TEST_TG_TOKEN_MENU",
		APIBase:       srv.URL,
		DefaultChatID: "1001",
	})

	buttonsJSON := `[
		{"label":"Gate: ALL_MANUAL","action":"menu_select","context":{"menu_intent_id":"mnu_000000000001"}},
		{"label":"Radar: OFF","action":"menu_select","context":{"menu_intent_id":"mnu_000000000002"}},
		{"label":"Next (2/2)","action":"menu_select","context":{"menu_intent_id":"mnu_000000000003"}}
	]`

	// 1. Initial SendApprovalCard(Kind="menu") sends message with mnu:<intent_id> inline keyboard buttons.
	msgID, err := ch.SendApprovalCard(context.Background(), "1001", sdk.ApprovalCard{
		ApprovalID: "MENU",
		Kind:       "menu",
		Title:      "XTwin Control Menu (1/2)",
		Subject:    "Control Menu",
		Summary:    "**Gate**: `AUTO` | **Pending Approvals**: 0",
		Metadata:   map[string]string{"menu_buttons_json": buttonsJSON},
	})
	if err != nil || msgID != "88" {
		t.Fatalf("SendApprovalCard(menu) failed: msgID=%q err=%v", msgID, err)
	}
	mu.Lock()
	initMethod := methods[0]
	initPayload := payloads[0]
	mu.Unlock()
	if initMethod != "sendMessage" {
		t.Fatalf("expected initial sendMessage, got %s", initMethod)
	}
	initText, _ := initPayload["text"].(string)
	if strings.Contains(initText, "Approval ID:") || !strings.Contains(initText, "XTwin Control Menu (1/2)") {
		t.Fatalf("unexpected Telegram menu message text:\n%s", initText)
	}
	rawMarkup, _ := json.Marshal(initPayload["reply_markup"])
	if !strings.Contains(string(rawMarkup), `"mnu:mnu_000000000001"`) || !strings.Contains(string(rawMarkup), `"mnu:mnu_000000000003"`) {
		t.Fatalf("expected mnu:<intent_id> callback_data in reply_markup, got %s", string(rawMarkup))
	}

	// 2. ParseUpdate extracts menu_intent_id and existing_message_id from mnu:<intent_id> callback_data!
	ev, cqID, ok := ParseUpdate(tgUpdate{
		UpdateID: 901,
		CallbackQuery: &tgCallbackQuery{
			ID:      "cq-menu-1",
			From:    tgUser{ID: 777, Username: "owner"},
			Message: &tgMessage{MessageID: 88, Chat: tgChat{ID: 1001, Type: "private"}},
			Data:    "mnu:mnu_000000000001",
		},
	}, "xtwin_bot", nil)
	if !ok || cqID != "cq-menu-1" || ev.Metadata["menu_intent_id"] != "mnu_000000000001" || ev.Metadata["existing_message_id"] == "" {
		t.Fatalf("expected Telegram mnu:<intent_id> callback parsed cleanly, got ok=%v cqID=%q ev=%#v", ok, cqID, ev)
	}

	// 3. SendApprovalCard(Kind="menu") with existing_message_id edits the message in-place via editMessageText!
	editedID, err := ch.SendApprovalCard(context.Background(), "1001", sdk.ApprovalCard{
		ApprovalID: "MENU",
		Kind:       "menu",
		Title:      "XTwin Control Menu (1/2)",
		Summary:    "**Gate**: `ALL_MANUAL` | **Pending Approvals**: 0",
		Metadata: map[string]string{
			"menu_buttons_json":   buttonsJSON,
			"existing_message_id": ev.Metadata["existing_message_id"],
		},
	})
	if err != nil || editedID != "88" {
		t.Fatalf("in-place Telegram menu editMessageText failed: id=%q err=%v", editedID, err)
	}
	mu.Lock()
	secondMethod := methods[1]
	secondPayload := payloads[1]
	mu.Unlock()
	if secondMethod != "editMessageText" {
		t.Fatalf("expected editMessageText when existing_message_id is set, got %s", secondMethod)
	}
	if secondPayload["chat_id"] != "1001" || int64(secondPayload["message_id"].(float64)) != 88 {
		t.Fatalf("unexpected editMessageText target: %#v", secondPayload)
	}
}

func TestTelegramChannelSeams(t *testing.T) {
	ch := NewChannel(config.TelegramChannelConfig{DefaultChatID: "777"})

	if got := ch.ResolveCallbackRef("42", ""); got != "777:42" {
		t.Fatalf("expected default-chat prefix, got %q", got)
	}
	if got := ch.ResolveCallbackRef("42", "999"); got != "999:42" {
		t.Fatalf("expected thread prefix, got %q", got)
	}
	if got := ch.ResolveCallbackRef("1:2", "999"); got != "1:2" {
		t.Fatalf("expected already-qualified ref preserved, got %q", got)
	}
	if ch.DefaultThreadID() != "777" {
		t.Fatalf("unexpected default thread %q", ch.DefaultThreadID())
	}
	ev := sdk.Event{Kind: "action", Metadata: map[string]string{sdk.MetaKeyCallbackToken: "1:2"}}
	if got := ch.MenuCardContext(ev)["existing_message_id"]; got != "1:2" {
		t.Fatalf("expected callback token as existing message, got %q", got)
	}
	if got := ch.MenuCardContext(sdk.Event{Kind: "message", Metadata: map[string]string{sdk.MetaKeyCallbackToken: "1:2"}}); len(got) != 0 {
		t.Fatalf("expected no context for plain messages, got %#v", got)
	}
}

func TestTelegramChannelCapabilitiesContract(t *testing.T) {
	ch := NewChannel(config.TelegramChannelConfig{Enabled: true})
	got := sdk.ResolveChannelCapabilities(ch)
	want := sdk.ChannelCapabilities{
		SupportsInboundListen:    true,
		SupportsOwnerDM:          true,
		SupportsInteractiveCards: true,
		SupportsMenuCardContext:  true,
		SupportsCardRef:          true,
		SupportsAttachments:      true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Telegram ChannelCapabilities mismatch:\ngot:  %#v\nwant: %#v", got, want)
	}
	if _, ok := any(ch).(sdk.MessagingChannel); !ok {
		t.Fatal("expected telegram Channel to satisfy sdk.MessagingChannel")
	}
	if _, ok := any(ch).(sdk.InteractiveCardChannel); !ok {
		t.Fatal("expected telegram Channel to satisfy sdk.InteractiveCardChannel")
	}
	if _, ok := any(ch).(sdk.AttachmentDownloader); !ok {
		t.Fatal("expected telegram Channel to satisfy sdk.AttachmentDownloader")
	}
	if _, ok := any(ch).(sdk.MediaEnrichmentChannel); ok {
		t.Fatal("expected telegram Channel not to claim EventEnricher / MediaEnrichmentChannel")
	}
}

func TestTelegramApprovalCardAllowSimilarButtonAndCallbackParsing(t *testing.T) {
	var sentPayloads []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		sentPayloads = append(sentPayloads, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":77}}`))
	}))
	defer srv.Close()

	t.Setenv("TEST_TG_ALLOW_TOKEN", "test-bot-token")
	ch := NewChannel(config.TelegramChannelConfig{
		Enabled:       true,
		TokenEnv:      "TEST_TG_ALLOW_TOKEN",
		DefaultChatID: "1001",
		APIBase:       srv.URL,
	})

	// 1. Eligible low-risk card renders "Approve & Allow Similar" button with xtwin:approve_similar:<id>.
	if _, err := ch.SendApprovalCard(context.Background(), "1001", sdk.ApprovalCard{
		ApprovalID:           "APR-TG-1",
		Kind:                 sdk.ApprovalKindToolApproval,
		Subject:              "Tool approval: node__git_fetch",
		AgentName:            "ops",
		AllowSimilarEligible: true,
		Metadata: map[string]string{
			sdk.MetaKeyToolName:  "node__git_fetch",
			sdk.MetaKeyRiskLevel: sdk.ApprovalRiskLow,
		},
	}); err != nil {
		t.Fatalf("SendApprovalCard(low-risk) failed: %v", err)
	}
	rawLow, _ := json.Marshal(sentPayloads[0])
	if !strings.Contains(string(rawLow), "xtwin:approve_similar:APR-TG-1") {
		t.Fatalf("expected approve_similar button in low-risk Telegram card, got %s", string(rawLow))
	}

	// 2. High-risk card NEVER renders approve_similar even if AllowSimilarEligible=true.
	if _, err := ch.SendApprovalCard(context.Background(), "1001", sdk.ApprovalCard{
		ApprovalID:           "APR-TG-HIGH",
		Kind:                 sdk.ApprovalKindTaskDispatch,
		Subject:              "Deploy production service",
		AgentName:            "ops",
		AllowSimilarEligible: true,
		Metadata: map[string]string{
			sdk.MetaKeyRiskLevel: sdk.ApprovalRiskHigh,
		},
	}); err != nil {
		t.Fatalf("SendApprovalCard(high-risk) failed: %v", err)
	}
	rawHigh, _ := json.Marshal(sentPayloads[1])
	if strings.Contains(string(rawHigh), "approve_similar") {
		t.Fatalf("high-risk Telegram card must NEVER render approve_similar, got %s", string(rawHigh))
	}

	// 3. Callback query parses xtwin:approve_similar:APR-TG-1 into canonical action event.
	ev, cqID, ok := ParseUpdate(tgUpdate{
		UpdateID: 901,
		CallbackQuery: &tgCallbackQuery{
			ID:   "cq-allow-1",
			From: tgUser{ID: 42, Username: "owner"},
			Data: "xtwin:approve_similar:APR-TG-1",
			Message: &tgMessage{
				MessageID: 77,
				Chat:      tgChat{ID: 1001, Type: "private"},
			},
		},
	}, "xtwin_bot", nil)
	if !ok || cqID != "cq-allow-1" || ev.Kind != "action" ||
		ev.Metadata["action"] != sdk.ApprovalActionApproveSimilar ||
		ev.Metadata[sdk.MetaKeyApprovalID] != "APR-TG-1" {
		t.Fatalf("unexpected parsed approve_similar callback: ok=%v cqID=%q ev=%+v", ok, cqID, ev)
	}
}
