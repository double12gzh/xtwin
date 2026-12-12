package kernel

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/double12gzh/xtwin/internal/builtin"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestEngineOpenAIMultiTurnSoloResetAndNew(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	soulPath := filepath.Join(ws, "agents", "assistant", "SOUL.md")
	if err := os.MkdirAll(filepath.Dir(soulPath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(soulPath, []byte("You are a helpful personal twin."), 0o600); err != nil {
		t.Fatal(err)
	}

	type llmMsg struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}
	var (
		mu       sync.Mutex
		captured [][]llmMsg
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Messages []llmMsg `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		mu.Lock()
		captured = append(captured, payload.Messages)
		n := len(captured)
		mu.Unlock()

		reply := "noted"
		if n == 2 {
			reply = "your token is SKY-99"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "cmpl-solo-" + string(rune('0'+n)),
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": reply}},
			},
			"usage": map[string]any{"prompt_tokens": 12, "completion_tokens": 6, "total_tokens": 18},
		})
	}))
	defer srv.Close()

	cfg := &config.Config{
		Preset:        config.PresetSolo,
		WorkspaceRoot: ws,
		Workspace: config.WorkspaceConfig{
			Name:         "solo-test",
			TaskIDPrefix: "T",
			DataDir:      filepath.Join(ws, "data"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents: map[string]config.AgentConfig{
			"assistant": {
				RoutePrefix: "/ask",
				SoulFile:    soulPath,
			},
		},
		Executor: config.ExecutorConfig{
			Type:       "openai",
			Model:      "gpt-4o-mini",
			BaseURL:    srv.URL,
			Timeout:    "5s",
			RenderMode: "markdown",
		},
	}

	st, err := store.Open(ctx, cfg.Workspace.DataDir, "T", config.GateAuto, "openai")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	host, err := pluginhost.Load(cfg, sdk.NewRegistry(), builtin.DefaultExecutorsWithSessions(cfg, nil, st)...)
	if err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(cfg, st, host)

	// 1. Multi-turn conversation in solo mode (zero extra session config required).
	r1, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-1",
		Channel:  "cli",
		ThreadID: "th-solo-1",
		ActorID:  "owner-1",
		Text:     "Remember token SKY-99",
	})
	if err != nil || r1.Status != "ok" || r1.Reply != "noted" {
		t.Fatalf("turn 1 failed: res=%+v err=%v", r1, err)
	}

	r2, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-2",
		Channel:  "cli",
		ThreadID: "th-solo-1",
		ActorID:  "owner-1",
		Text:     "Repeat my token",
	})
	if err != nil || r2.Status != "ok" || r2.Reply != "your token is SKY-99" {
		t.Fatalf("turn 2 failed: res=%+v err=%v", r2, err)
	}

	// 2. /new clears OpenAIExecutor multi-turn history and session metadata cleanly.
	newRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-new",
		Channel:  "cli",
		ThreadID: "th-solo-1",
		ActorID:  "owner-1",
		Text:     "/new",
	})
	if err != nil || newRes.Status != "control" || !strings.Contains(newRes.Reply, "cleared 1 active session") {
		t.Fatalf("unexpected /new result: %+v err=%v", newRes, err)
	}
	memAfterNew, err := st.GetSessionMemory(ctx, "openai:cli:th-solo-1:assistant", 20)
	if err != nil || len(memAfterNew.Messages) != 0 || memAfterNew.Summary != "" {
		t.Fatalf("expected OpenAI session memory cleared after /new, got %+v err=%v", memAfterNew, err)
	}

	// 3. Turn 3 starts fresh, then /reset clears again.
	r3, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-3",
		Channel:  "cli",
		ThreadID: "th-solo-1",
		ActorID:  "owner-1",
		Text:     "Fresh question",
	})
	if err != nil || r3.Status != "ok" {
		t.Fatalf("turn 3 failed: res=%+v err=%v", r3, err)
	}
	resetRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-reset",
		Channel:  "cli",
		ThreadID: "th-solo-1",
		ActorID:  "owner-1",
		Text:     "/reset",
	})
	if err != nil || resetRes.Status != "control" || !strings.Contains(resetRes.Reply, "cleared 1 active session") {
		t.Fatalf("unexpected /reset result: %+v err=%v", resetRes, err)
	}

	// 4. Turn 4 starts fresh, then SOUL.md edit invalidates via instructions_hash.
	if _, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-4",
		Channel:  "cli",
		ThreadID: "th-solo-1",
		ActorID:  "owner-1",
		Text:     "Before soul change",
	}); err != nil {
		t.Fatalf("turn 4 failed: %v", err)
	}
	if err := os.WriteFile(soulPath, []byte("Updated personal twin instructions v2."), 0o600); err != nil {
		t.Fatal(err)
	}
	r5, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-5",
		Channel:  "cli",
		ThreadID: "th-solo-1",
		ActorID:  "owner-1",
		Text:     "After soul change",
	})
	if err != nil || r5.Dispatch == nil || r5.Dispatch.Metadata["session_rotated"] != "true" {
		t.Fatalf("expected session_rotated=true after SOUL.md change, got %+v err=%v", r5, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 5 {
		t.Fatalf("expected 5 LLM calls, got %d", len(captured))
	}
	// Turn 2 should contain [system, user1, assistant1, user2].
	if len(captured[1]) != 4 || !strings.Contains(captured[1][1].Content, "Remember token SKY-99") || captured[1][2].Content != "noted" {
		t.Fatalf("expected turn 2 to carry turn 1 context, got %#v", captured[1])
	}
	// Turn 3 (after /new) should have only [system, user3].
	if len(captured[2]) != 2 || !strings.Contains(captured[2][1].Content, "Fresh question") {
		t.Fatalf("expected turn 3 after /new to start fresh, got %#v", captured[2])
	}
	// Turn 5 (after SOUL.md edit) should have only [updated_system, user5].
	if len(captured[4]) != 2 || !strings.Contains(captured[4][0].Content, "Updated personal twin instructions v2.") {
		t.Fatalf("expected turn 5 after SOUL.md change to start fresh with new system prompt, got %#v", captured[4])
	}
}
