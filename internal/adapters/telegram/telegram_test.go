package telegram

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
