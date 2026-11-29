package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/builtin"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func runCLIForTest(t *testing.T, args ...string) (string, error) {
	t.Helper()
	origStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w

	cmd := NewRootCmd()
	cmd.SetArgs(args)
	execErr := cmd.Execute()

	_ = w.Close()
	os.Stdout = origStdout

	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	_ = r.Close()
	return buf.String(), execErr
}

func TestInitDoctorChatAuditFlow(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "my-twin")

	out, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws, "--request-id", "req-init-1")
	if err != nil {
		t.Fatalf("init failed: %v\nout=%s", err, out)
	}
	var initObj map[string]any
	if err := json.Unmarshal([]byte(out), &initObj); err != nil {
		t.Fatalf("invalid init JSON: %v\nout=%s", err, out)
	}
	if initObj["ok"] != true || initObj["request_id"] != "req-init-1" {
		t.Fatalf("unexpected init response: %#v", initObj)
	}

	docOut, err := runCLIForTest(t, "doctor", "--workspace", ws)
	if err != nil {
		t.Fatalf("doctor failed: %v\nout=%s", err, docOut)
	}
	var docObj map[string]any
	if err := json.Unmarshal([]byte(docOut), &docObj); err != nil {
		t.Fatalf("invalid doctor JSON: %v", err)
	}
	if docObj["ok"] != true || docObj["overall_state"] != "healthy" {
		t.Fatalf("unexpected doctor response: %#v", docObj)
	}

	chatOut, err := runCLIForTest(t, "chat", "--workspace", ws, "--request-id", "req-chat-1", "hello xtwin")
	if err != nil {
		t.Fatalf("chat failed: %v\nout=%s", err, chatOut)
	}
	var chatObj map[string]any
	if err := json.Unmarshal([]byte(chatOut), &chatObj); err != nil {
		t.Fatalf("invalid chat JSON: %v", err)
	}
	if chatObj["ok"] != true || chatObj["status"] != "ok" {
		t.Fatalf("unexpected chat response: %#v", chatObj)
	}

	auditOut, err := runCLIForTest(t, "audit", "list", "--workspace", ws)
	if err != nil {
		t.Fatalf("audit list failed: %v\nout=%s", err, auditOut)
	}
	var auditObj map[string]any
	if err := json.Unmarshal([]byte(auditOut), &auditObj); err != nil {
		t.Fatalf("invalid audit JSON: %v", err)
	}
	if auditObj["count"] != float64(1) {
		t.Fatalf("expected 1 audit record, got %#v", auditObj)
	}

	taskOut, err := runCLIForTest(t, "task", "create", "--workspace", ws, "--title", "Verify Phase 2")
	if err != nil {
		t.Fatalf("task create failed: %v\nout=%s", err, taskOut)
	}
	var taskObj map[string]any
	if err := json.Unmarshal([]byte(taskOut), &taskObj); err != nil {
		t.Fatalf("invalid task create JSON: %v", err)
	}
	if taskObj["ok"] != true {
		t.Fatalf("unexpected task create output: %#v", taskObj)
	}

	listOut, err := runCLIForTest(t, "task", "list", "--workspace", ws)
	if err != nil {
		t.Fatalf("task list failed: %v\nout=%s", err, listOut)
	}
	var listObj map[string]any
	if err := json.Unmarshal([]byte(listOut), &listObj); err != nil {
		t.Fatalf("invalid task list JSON: %v", err)
	}
	if listObj["count"] != float64(1) {
		t.Fatalf("expected 1 task, got %#v", listObj)
	}
}

type mockServeProgressChannel struct {
	name          string
	startCalls    int
	finishCalls   int
	sentTexts     []string
	lastStartChan string
}

func (m *mockServeProgressChannel) Name() string { return m.name }
func (m *mockServeProgressChannel) Send(_ context.Context, _ string, text string, _ map[string]string) error {
	m.sentTexts = append(m.sentTexts, text)
	return nil
}
func (m *mockServeProgressChannel) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: m.name, Kind: "channel", State: sdk.HealthHealthy}
}
func (m *mockServeProgressChannel) Listen(_ context.Context, _ func(context.Context, sdk.Event)) error {
	return nil
}
func (m *mockServeProgressChannel) StartProgress(_ context.Context, ev sdk.Event, _, _ string) (string, error) {
	m.startCalls++
	m.lastStartChan = ev.Channel
	return "card-progress-1", nil
}
func (m *mockServeProgressChannel) FinishProgress(_ context.Context, _ sdk.Event, _, _ string, _ sdk.DispatchResult, _ error) error {
	m.finishCalls++
	return nil
}

func TestServeChannelEventDedupNormalization(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetSolo,
		Workspace: config.WorkspaceConfig{
			Name:         "test-serve-dedup",
			TaskIDPrefix: "S",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents:   map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
		Executor: config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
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

	// 1. Feishu handles ev.ID="shared-ev-1".
	resFeishu, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "shared-ev-1",
		Channel:  "feishu",
		ThreadID: "oc_1",
		ActorID:  "owner-1",
		Text:     "hello feishu",
	})
	if err != nil || resFeishu.Status != "ok" {
		t.Fatalf("feishu HandleEvent failed: %#v err=%v", resFeishu, err)
	}
	if eng.HasSeenEventFor(ctx, "default", "shared-ev-1") {
		t.Fatalf("expected HasSeenEventFor('default', 'shared-ev-1') to be false when only 'feishu' saw it")
	}
	if eng.HasSeenEventFor(ctx, "telegram", "shared-ev-1") {
		t.Fatalf("expected HasSeenEventFor('telegram', 'shared-ev-1') to be false when only 'feishu' saw it")
	}

	// 2. Unnamed ServeableChannel (normalizes to "default") with empty ev.Channel must NOT collide with "feishu".
	unnamedCh := &mockServeProgressChannel{name: ""}
	handleServeChannelEvent(ctx, 5*time.Second, eng, unnamedCh, sdk.Event{
		ID:       "shared-ev-1",
		Channel:  "",
		ThreadID: "th_default",
		ActorID:  "owner-1",
		Text:     "hello default",
	})
	if unnamedCh.startCalls != 1 || unnamedCh.finishCalls != 1 || unnamedCh.lastStartChan != "default" {
		t.Fatalf("expected 1 progress start/finish on normalized 'default' channel, got %#v", unnamedCh)
	}
	if !eng.HasSeenEventFor(ctx, "default", "shared-ev-1") {
		t.Fatalf("expected HasSeenEventFor('default', 'shared-ev-1') to be true after handling")
	}
	// Duplicate delivery with empty ev.Channel must skip StartProgress.
	handleServeChannelEvent(ctx, 5*time.Second, eng, unnamedCh, sdk.Event{
		ID:       "shared-ev-1",
		Channel:  "",
		ThreadID: "th_default",
		ActorID:  "owner-1",
		Text:     "hello default dup",
	})
	if unnamedCh.startCalls != 1 {
		t.Fatalf("expected duplicate on default channel to skip StartProgress, got startCalls=%d", unnamedCh.startCalls)
	}

	// 3. Named channel ("telegram") emitting empty ev.Channel normalizes to channel.Name() ("telegram").
	tgCh := &mockServeProgressChannel{name: "telegram"}
	handleServeChannelEvent(ctx, 5*time.Second, eng, tgCh, sdk.Event{
		ID:       "shared-ev-1",
		Channel:  "",
		ThreadID: "tg_1",
		ActorID:  "owner-1",
		Text:     "hello telegram",
	})
	if tgCh.startCalls != 1 || tgCh.finishCalls != 1 || tgCh.lastStartChan != "telegram" {
		t.Fatalf("expected 1 progress start/finish on 'telegram' channel, got %#v", tgCh)
	}
	handleServeChannelEvent(ctx, 5*time.Second, eng, tgCh, sdk.Event{
		ID:       "shared-ev-1",
		Channel:  "",
		ThreadID: "tg_1",
		ActorID:  "owner-1",
		Text:     "hello telegram dup",
	})
	if tgCh.startCalls != 1 {
		t.Fatalf("expected duplicate on telegram channel to skip StartProgress, got startCalls=%d", tgCh.startCalls)
	}
}
