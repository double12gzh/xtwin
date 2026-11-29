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
