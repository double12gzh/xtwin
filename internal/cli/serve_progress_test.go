package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/builtin"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type mockServeLiveProgressChannel struct {
	mockServeProgressChannel
	mu            sync.Mutex
	updateCalls   int
	updateHistory []string
}

func (m *mockServeLiveProgressChannel) UpdateProgress(_ context.Context, _ sdk.Event, _, _, status string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.updateCalls++
	m.updateHistory = append(m.updateHistory, status)
	return nil
}

func TestServeProgressChannelThrottlingWithOpenAISSE(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		emit := func(content string) {
			b, _ := json.Marshal(map[string]any{
				"id": "cmpl-serve-sse",
				"choices": []map[string]any{{
					"index": 0,
					"delta": map[string]any{"role": "assistant", "content": content},
				}},
			})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
			if fl != nil {
				fl.Flush()
			}
		}

		// Think block must never trigger UpdateProgress.
		emit("<think>hidden serve thought</think>")
		// Burst of chunks inside throttle window.
		for i := 1; i <= 8; i++ {
			emit(fmt.Sprintf("chunk%d ", i))
			time.Sleep(5 * time.Millisecond)
		}
		// Wait past serve throttle window (60ms) so at least one more live update passes through.
		time.Sleep(75 * time.Millisecond)
		emit("final part")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		if fl != nil {
			fl.Flush()
		}
	}))
	defer llmSrv.Close()

	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetSolo,
		Workspace: config.WorkspaceConfig{
			Name:         "test-serve-progress-throttle",
			TaskIDPrefix: "S",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents:   map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
		Executor: config.ExecutorConfig{
			Type:    "openai",
			Model:   "gpt-4o-mini",
			BaseURL: llmSrv.URL,
			Timeout: "5s",
		},
	}

	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	host, err := pluginhost.Load(cfg, sdk.NewRegistry(), builtin.DefaultExecutors(cfg)...)
	if err != nil {
		t.Fatal(err)
	}
	eng := kernel.NewEngine(cfg, st, host)

	ch := &mockServeLiveProgressChannel{
		mockServeProgressChannel: mockServeProgressChannel{name: "feishu"},
	}
	handleServeChannelEventWithProgressInterval(ctx, 5*time.Second, eng, ch, sdk.Event{
		ID:       "ev-serve-throttle-1",
		Channel:  "feishu",
		ActorID:  "owner-1",
		ThreadID: "oc_dm_1",
		Kind:     "message",
		Text:     "/ask status",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:  sdk.ChatTypeDirect,
			sdk.MetaKeyMessageID: "om_1",
		},
	}, 60*time.Millisecond)

	if ch.startCalls != 1 || ch.finishCalls != 1 {
		t.Fatalf("expected StartProgress=1 and FinishProgress=1, got start=%d finish=%d", ch.startCalls, ch.finishCalls)
	}
	ch.mu.Lock()
	defer ch.mu.Unlock()
	if ch.updateCalls < 2 || ch.updateCalls >= 8 {
		t.Fatalf("expected throttled UpdateProgress calls (>=2 and <8), got %d (%#v)", ch.updateCalls, ch.updateHistory)
	}
	for _, upd := range ch.updateHistory {
		if strings.Contains(upd, "hidden serve thought") || strings.Contains(upd, "<think") {
			t.Fatalf("think content leaked into UpdateProgress: %q", upd)
		}
	}
	if !strings.Contains(ch.lastFinishRes.Output, "final part") {
		t.Fatalf("expected FinishProgress final output to contain 'final part', got %q", ch.lastFinishRes.Output)
	}
}

type burstProgressExecutor struct{}

func (burstProgressExecutor) Name() string { return "burst-stream" }
func (burstProgressExecutor) Capabilities() sdk.ExecutorCapabilities {
	return sdk.ExecutorCapabilities{SupportsStreaming: true}
}
func (burstProgressExecutor) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: "burst-stream", Kind: string(sdk.PluginKindExecutor), State: sdk.HealthHealthy}
}
func (burstProgressExecutor) Execute(ctx context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	// Burst 1: 10 rapid updates within throttle window (only 1 should reach UpdateProgress).
	for i := 1; i <= 10; i++ {
		sdk.ReportProgress(ctx, fmt.Sprintf("step %d", i))
	}
	// Wait past throttle interval, then duplicate same status (should be deduped), then new status.
	time.Sleep(55 * time.Millisecond)
	sdk.ReportProgress(ctx, "step 1")
	sdk.ReportProgress(ctx, "step final")
	return sdk.DispatchResult{Executor: "burst-stream", AgentName: req.AgentName, Output: "burst done"}, nil
}

func TestServeProgressChannelDeduplicatesAndThrottlesBursts(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetSolo,
		Workspace: config.WorkspaceConfig{
			Name:         "test-serve-burst",
			TaskIDPrefix: "S",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents:   map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask", Executor: "burst-stream"}},
		Executor: config.ExecutorConfig{Type: "burst-stream"},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	reg := sdk.NewRegistry()
	if err := reg.RegisterExecutor(burstProgressExecutor{}); err != nil {
		t.Fatal(err)
	}
	host, err := pluginhost.Load(cfg, reg)
	if err != nil {
		t.Fatal(err)
	}
	eng := kernel.NewEngine(cfg, st, host)

	ch := &mockServeLiveProgressChannel{
		mockServeProgressChannel: mockServeProgressChannel{name: "dingtalk"},
	}
	handleServeChannelEventWithProgressInterval(ctx, 5*time.Second, eng, ch, sdk.Event{
		ID:       "ev-burst-1",
		Channel:  "dingtalk",
		ActorID:  "owner-1",
		ThreadID: "cid_owner_dm",
		Kind:     "message",
		Text:     "/ask burst",
	}, 40*time.Millisecond)

	ch.mu.Lock()
	defer ch.mu.Unlock()
	if ch.updateCalls != 2 || ch.updateHistory[0] != "step 1" || ch.updateHistory[1] != "step final" {
		t.Fatalf("expected exactly 2 throttled/deduped UpdateProgress calls [step 1, step final], got %d: %#v", ch.updateCalls, ch.updateHistory)
	}
}
